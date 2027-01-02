#!/bin/bash
# The proof of concept, one function per test, in the order of the run on 2027-01-02.
# Each test starts from the state that the test before it left, so run them in order.
#   ./steps.sh              run all tests, output to results/<name>.txt
#   ./steps.sh <name>...    run some tests, for example ./steps.sh setup 04a-migration
set -uo pipefail
. "$(dirname "$0")/lib.sh"

STEPS="setup 04a-migration 01-ephemeral-metadata 01d-promote 02-step-rewrite 02e-canary-size-151
06-abort 07-stop-start 05-envfrom-restartat 05d-inline-env 03-keda 04b-way-back 04d-way-back-fixed
05e-env-precedence 04e-conversion-failure-path 04f-conversion-failure-path-fixed"

# set_version <n>: the Deployment template gets version n (what a tsuru deploy changes).
set_version() {
  k patch deploy app-web --type=json -p "[
   {\"op\":\"replace\",\"path\":\"/spec/template/metadata/labels/tsuru.io~1app-version\",\"value\":\"$1\"},
   {\"op\":\"replace\",\"path\":\"/spec/template/metadata/labels/version\",\"value\":\"v$1\"},
   {\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/env/0/value\",\"value\":\"$1\"}]"
}
promote_full() { k patch rollout app-web --subresource=status --type=merge -p '{"status":{"promoteFull":true}}'; }
steps() { k patch rollout app-web --type=merge -p "{\"spec\":{\"strategy\":{\"canary\":{\"steps\":[{\"setWeight\":$1},{\"pause\":{}}]}}}}"; }
rs_active() { k get rs -l tsuru.io/app-name=app -o custom-columns='RS:.metadata.name,DESIRED:.spec.replicas,READY:.status.readyReplicas,OWNER:.metadata.ownerReferences[0].kind' --no-headers | awk '$2>0'; }
scale_events() { k get events --sort-by=.lastTimestamp -o custom-columns='TIME:.lastTimestamp,OBJ:.involvedObject.name,REASON:.reason,MSG:.message' | grep -E "ScalingReplicaSet" | tail -"${1:-6}"; }

s_setup() {
  kind create cluster --name argo-poc --kubeconfig "$KUBECONFIG" --wait 180s
  kubectl create namespace argo-rollouts
  kubectl apply --server-side -n argo-rollouts -f https://github.com/argoproj/argo-rollouts/releases/download/v1.11.0/install.yaml
  helm repo add kedacore https://kedacore.github.io/charts && helm repo update kedacore
  helm install keda kedacore/keda --version 2.21.2 -n keda --create-namespace
  kubectl apply -f "$POC_DIR/01-app.yaml"
  kubectl -n argo-rollouts rollout status deploy/argo-rollouts --timeout=180s
  kubectl -n keda wait --for=condition=Available deploy --all --timeout=240s
  k rollout status deploy/app-web --timeout=180s
  k wait --for=condition=Ready pod/client --timeout=120s
  pods; dist 100
}

s_04a_migration() {
  echo "## 4a. Deployment app-web to a Rollout with workloadRef and scaleDown: progressively"
  probe_start; sleep 3
  kubectl apply -f "$POC_DIR/02-rollout.yaml"
  wait_for .status.phase Healthy 240; sleep 10
  ro; echo "deployment replicas: $(k get deploy app-web -o jsonpath='{.spec.replicas}/{.status.replicas}')"
  pods; probe_count; probe_stop; dist 100
  k get rollout app-web -o jsonpath='{.status.conditions[*].type}={.status.conditions[*].status}{"\n"}'
}

s_01_ephemeral_metadata() {
  echo "## 1a. New template v2 in the Deployment (phase 3 of the conversion): canary starts, not routable"
  k patch deploy app-web --type=json -p '[
   {"op":"replace","path":"/spec/template/metadata/labels/tsuru.io~1app-version","value":"2"},
   {"op":"replace","path":"/spec/template/metadata/labels/version","value":"v2"},
   {"op":"remove","path":"/spec/template/metadata/labels/tsuru.io~1is-routable"},
   {"op":"replace","path":"/spec/template/spec/containers/0/env/0/value","value":"2"}]'
  wait_for .status.phase Paused 180; sleep 5
  ro; pods; echo "traffic:"; dist 200
  echo; echo "## 1b. canaryMetadata is-routable=true (router version add <canary>)"
  k patch rollout app-web --type=merge -p '{"spec":{"strategy":{"canary":{"canaryMetadata":{"labels":{"tsuru.io/is-routable":"true"}}}}}}'
  sleep 8; ro; pods; echo "traffic:"; dist 200
  echo; echo "## 1c. stableMetadata is-routable=false (router version remove <stable>)"
  k patch rollout app-web --type=merge -p '{"spec":{"strategy":{"canary":{"stableMetadata":{"labels":{"tsuru.io/is-routable":"false"}}}}}}'
  sleep 8; ro; pods; echo "traffic:"; dist 200
  echo "rs templates (is-routable in pod template of each RS):"
  k get rs -l tsuru.io/app-name=app -o jsonpath='{range .items[*]}{.metadata.name} replicas={.spec.replicas} template-is-routable={.spec.template.metadata.labels.tsuru\.io/is-routable} injected={.metadata.annotations.rollout\.argoproj\.io/ephemeral-metadata}{"\n"}{end}'
}

s_01d_promote() {
  echo "## 1d. app version remove <stable> (v1) while stable is unroutable and the canary (v2, 1 unit) is routable"
  echo "before:"; pods; probe_start; sleep 2
  echo "step 1: steps=[setWeight 100, pause {}], replicas=1 (the canary keeps its 1 unit)"
  k patch rollout app-web --type=merge -p '{"spec":{"replicas":1,"strategy":{"canary":{"steps":[{"setWeight":100},{"pause":{}}]}}}}'
  local stable i=0
  stable=$(k get rollout app-web -o jsonpath='{.status.stableRS}')
  while [ "$(k get rs "app-web-$stable" -o jsonpath='{.status.replicas}')" != "0" ] && [ $i -lt 120 ]; do sleep 1; i=$((i+1)); done
  echo "old stable RS pods=0 after ${i}s"
  echo "step 2: stableMetadata is-routable=true (no stable pods exist now)"
  k patch rollout app-web --type=merge -p '{"spec":{"strategy":{"canary":{"stableMetadata":{"labels":{"tsuru.io/is-routable":"true"}}}}}}'
  echo "step 3: promote full"
  promote_full
  wait_for .status.phase Healthy 120; sleep 5
  ro; pods; probe_count; probe_stop; echo "traffic:"; dist 100
}

s_02_step_rewrite() {
  echo "## 2a. back to 4 units on v2 (steps restored on a promoted Rollout start nothing)"
  k patch rollout app-web --type=merge -p '{"spec":{"replicas":4,"strategy":{"canary":{"steps":[{"setWeight":25},{"pause":{}}]}}}}'
  sleep 15; ro
  echo; echo "## 2b. new canary v3"
  set_version 3
  wait_for .status.phase Paused 180; sleep 5; ro; pods
  echo; echo "## 2c. rewrite steps to [setWeight 50, pause {}] (unit add --version <canary>)"
  probe_start; sleep 1
  steps 50
  sleep 3; ro; wait_for .status.phase Paused 120; sleep 8; ro; pods
  echo; echo "## 2d. rewrite steps to [setWeight 0, pause {}] (app stop --version <canary>)"
  steps 0
  wait_for .status.phase Paused 120; sleep 10; ro; pods; probe_count; probe_stop
}

s_02e_canary_size_151() {
  s() { kubectl -n poc-size "$@"; }
  rs() { s get rs -o jsonpath='{range .items[*]}{.metadata.name}={.spec.replicas} {end}{"\n"}'; }
  echo "## 2e. canary size at spec.replicas=151 (default maxSurge 25%)"
  kubectl apply -f "$POC_DIR/03-size-test.yaml" >/dev/null; sleep 8; echo "first revision: $(rs)"
  s patch rollout size-test --type=merge -p '{"spec":{"template":{"metadata":{"annotations":{"revision":"2"}}}}}' >/dev/null
  for w in 1 2 3 50; do
    s patch rollout size-test --type=merge -p "{\"spec\":{\"strategy\":{\"canary\":{\"steps\":[{\"setWeight\":$w},{\"pause\":{}}]}}}}" >/dev/null
    sleep 6; echo "setWeight $w: $(rs) status.canary.weight=$(s get rollout size-test -o jsonpath='{.status.canary.weights.canary.weight}')"
  done
  # weight 50 does not settle: no pod of this Rollout can schedule, so the stable side cannot scale down.
  sleep 40; echo "## 2e (settled, 40s later): $(rs)"
  kubectl delete ns poc-size --wait=false >/dev/null
}

s_06_abort() {
  echo "## 6a. canary v3 at 25% (1 unit), then abort (app version remove <canary>)"
  steps 25
  wait_for .status.phase Paused 120; sleep 5; ro; pods
  probe_start; sleep 1
  k patch rollout app-web --subresource=status --type=merge -p '{"status":{"abort":true}}'
  sleep 15; ro; pods
  echo; echo "## 6b. Deployment template back to v2 (the stable template)"
  set_version 2
  wait_for .status.phase Healthy 120; sleep 5; ro; pods; probe_count; probe_stop
}

s_07_stop_start() {
  echo "## 7a. new canary v3, not routable, paused at 25%"
  k patch rollout app-web --type=merge -p '{"spec":{"strategy":{"canary":{"canaryMetadata":{"labels":{"tsuru.io/is-routable":"false"}}}}}}'
  set_version 3
  wait_for .status.phase Paused 120; sleep 5; ro; pods
  echo; echo "## 7b. app stop: Rollout replicas=0"
  k patch rollout app-web --type=merge -p '{"spec":{"replicas":0}}'
  sleep 20; ro; pods
  echo; echo "## 7c. app start: Rollout replicas=4"
  k patch rollout app-web --type=merge -p '{"spec":{"replicas":4}}'
  sleep 25; ro; pods
}

envs() { for p in $(k get pods -l tsuru.io/app-name=app -o name); do echo "  $p hash=$(k get "$p" -o jsonpath='{.metadata.labels.rollouts-pod-template-hash}') $(k exec "${p#pod/}" -- sh -c 'echo FOO=$FOO BAR=$BAR TSURU_APPVERSION=$TSURU_APPVERSION' 2>&1)"; done; }

s_05_envfrom_restartat() {
  echo "## 5a. setup: stable v3 with envFrom ConfigMap app-web-env (FOO=one); each new revision promoted at once"
  k create configmap app-web-env --from-literal=FOO=one
  promote_full; wait_for .status.phase Healthy 120
  k patch deploy app-web --type=json -p '[{"op":"add","path":"/spec/template/spec/containers/0/envFrom","value":[{"configMapRef":{"name":"app-web-env"}}]}]'
  sleep 3; promote_full; wait_for .status.phase Healthy 120; sleep 3
  echo "## 5b. canary v4 paused at 25%"
  set_version 4
  wait_for .status.phase Paused 120; sleep 5; ro; pods; envs
  echo; echo "## 5c. env-set FOO=two in the ConfigMap, then spec.restartAt=now (no template change)"
  k patch configmap app-web-env --type=merge -p '{"data":{"FOO":"two"}}'
  probe_start; sleep 1
  k patch rollout app-web --type=merge -p "{\"spec\":{\"restartAt\":\"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"}}"
  local r i=0
  while [ $i -lt 180 ]; do
    r=$(k get rollout app-web -o jsonpath='{.status.restartedAt}'); [ -n "$r" ] && break; sleep 1; i=$((i+1)); done
  echo "status.restartedAt=$r after ${i}s"; sleep 10
  ro; pods; envs; probe_count; probe_stop
}

s_05d_inline_env() {
  echo "## 5d. inline env change in the template during the paused canary (today's env-set path)"
  probe_start; sleep 1
  k patch deploy app-web --type=json -p '[{"op":"add","path":"/spec/template/spec/containers/0/env/-","value":{"name":"BAR","value":"1"}}]'
  sleep 5; ro; wait_for .status.phase Paused 120; sleep 5; ro; pods; envs
  probe_count; probe_stop
}

s_03_keda() {
  hpa() { k get hpa -o jsonpath='{range .items[*]}hpa={.metadata.name} min={.spec.minReplicas} max={.spec.maxReplicas} current={.status.currentReplicas} desired={.status.desiredReplicas} conds={range .status.conditions[*]}{.type}={.status}/{.reason} {end}{"\n"}{end}'; }
  rsl() { k get rs -l tsuru.io/app-name=app -o jsonpath='{range .items[?(@.spec.replicas>0)]}{.metadata.name}={.spec.replicas} {end}'; }
  scale_to() {
    local i=0
    k scale deploy load --replicas="$1" >/dev/null
    while [ "$(k get rollout app-web -o jsonpath='{.spec.replicas}')" != "$2" ] && [ $i -lt 120 ]; do sleep 1; i=$((i+1)); done; sleep 20
    echo "load=$1 -> rollout spec.replicas=$(k get rollout app-web -o jsonpath='{.spec.replicas}') after ${i}s | $(rsl)| phase=$(k get rollout app-web -o jsonpath='{.status.phase}') step=$(k get rollout app-web -o jsonpath='{.status.currentStepIndex}')"
  }
  echo "## 3a. progressDeadlineSeconds=30 (stands in for hours), KEDA ScaledObject on the Rollout, canary paused at 25%"
  k patch rollout app-web --type=merge -p '{"spec":{"progressDeadlineSeconds":30}}'
  kubectl apply -f "$POC_DIR/04-keda.yaml"; sleep 30; hpa
  echo "rollout status.selector=$(k get rollout app-web -o jsonpath='{.status.selector}') status.HPAReplicas=$(k get rollout app-web -o jsonpath='{.status.HPAReplicas}')"
  echo "## 3b. paused for 150s, 5x the progress deadline"; sleep 150
  ro; k get rollout app-web -o jsonpath='{range .status.conditions[*]}  {.type}={.status} {.reason}: {.message}{"\n"}{end}'
  echo "## 3c. scale through KEDA while paused"
  scale_to 8 8; scale_to 12 12; scale_to 0 4
  hpa
}

s_04b_way_back() {
  echo "## 4b. way back to a Deployment, first try. Finalizers on the Rollout: [$(k get rollout app-web -o jsonpath='{.metadata.finalizers}')]"
  echo "step 1: remove the ScaledObject (tsuru would point it to the Deployment), promote the canary"
  k delete scaledobject app-web; k delete deploy load
  promote_full; wait_for .status.phase Healthy 120; sleep 5; pods
  probe_start; sleep 2
  echo "step 2: delete the Rollout with --cascade=orphan (its ReplicaSets and pods stay)"
  k delete rollout app-web --cascade=orphan; sleep 3
  rs_active
  echo "step 3: Deployment replicas=4 and is-routable=true back in the template"
  k patch deploy app-web --type=json -p '[{"op":"replace","path":"/spec/replicas","value":4},{"op":"add","path":"/spec/template/metadata/labels/tsuru.io~1is-routable","value":"true"}]'
  k rollout status deploy/app-web --timeout=180s; sleep 10
  rs_active; pods; probe_count; probe_stop; echo "traffic:"; dist 100
  echo "scale events (the Deployment at 0 replicas adopted the orphaned ReplicaSet and scaled it to 0):"
  scale_events 2
}

s_04d_way_back_fixed() {
  echo "## 4c. setup again: Rollout over the Deployment, then one promoted deploy (v5) so the template has no is-routable label"
  kubectl apply -f "$POC_DIR/02-rollout.yaml"; wait_for .status.phase Healthy 240; sleep 5
  k patch deploy app-web --type=json -p '[
   {"op":"remove","path":"/spec/template/metadata/labels/tsuru.io~1is-routable"},
   {"op":"replace","path":"/spec/template/metadata/labels/tsuru.io~1app-version","value":"5"},
   {"op":"replace","path":"/spec/template/metadata/labels/version","value":"v5"},
   {"op":"replace","path":"/spec/template/spec/containers/0/env/0/value","value":"5"}]'
  wait_for .status.phase Paused 120; promote_full; wait_for .status.phase Healthy 180; sleep 5
  ro; echo "deployment replicas=$(k get deploy app-web -o jsonpath='{.spec.replicas}')"; pods
  echo; echo "## 4d. way back, fixed order"
  probe_start; sleep 2
  echo "step 1: stop the Argo controller $(date +%T)"
  kubectl -n argo-rollouts scale deploy argo-rollouts --replicas=0 >/dev/null
  kubectl -n argo-rollouts wait --for=delete pod -l app.kubernetes.io/name=argo-rollouts --timeout=60s >/dev/null
  echo "step 2: Deployment replicas=4 and is-routable=true in the template $(date +%T)"
  k patch deploy app-web --type=json -p '[{"op":"replace","path":"/spec/replicas","value":4},{"op":"add","path":"/spec/template/metadata/labels/tsuru.io~1is-routable","value":"true"}]'
  k rollout status deploy/app-web --timeout=180s >/dev/null; echo "deployment ready $(date +%T)"; pods; echo "traffic with both:"; dist 100
  echo "step 3: delete the Rollout (background cascade deletes its ReplicaSets) $(date +%T)"
  k delete rollout app-web; sleep 30
  rs_active; pods; probe_count; probe_stop; echo "traffic:"; dist 100
  echo "step 4: start the Argo controller again (in a real removal, uninstall it instead)"
  kubectl -n argo-rollouts scale deploy argo-rollouts --replicas=1 >/dev/null
  echo "scale events:"; scale_events 6
}

s_05e_env_precedence() {
  echo "## 5e. env precedence and \$(VAR) expansion: env vs envFrom"
  kubectl apply -f "$POC_DIR/05-envtest.yaml" >/dev/null
  k wait --for=jsonpath='{.status.phase}'=Succeeded pod/envtest --timeout=60s >/dev/null
  k logs envtest
}

s_04e_conversion_failure_path() {
  echo "## 4e. failure path of the conversion: the Deployment template still has is-routable=true, Argo controller running"
  kubectl -n argo-rollouts rollout status deploy/argo-rollouts --timeout=120s >/dev/null
  kubectl apply -f "$POC_DIR/02-rollout.yaml"; wait_for .status.phase Healthy 240; sleep 3
  echo "rollout healthy, deployment replicas=$(k get deploy app-web -o jsonpath='{.spec.replicas}')"
  probe_start; sleep 2
  echo "step 1: scale the Deployment to 4 $(date +%T)"
  k scale deploy app-web --replicas=4; k rollout status deploy/app-web --timeout=120s >/dev/null; echo "deployment ready $(date +%T)"
  sleep 30; echo "30s later: deployment replicas=$(k get deploy app-web -o jsonpath='{.spec.replicas}') ready=$(k get deploy app-web -o jsonpath='{.status.readyReplicas}')"
  echo "step 2: delete the Rollout (background cascade) $(date +%T)"
  k delete rollout app-web; sleep 30
  rs_active; probe_count; probe_stop; echo "traffic:"; dist 100
  echo "scale events:"; scale_events 5
}

s_04f_conversion_failure_path_fixed() {
  echo "## 4f. restore, then the failure path with scaleDown: never first"
  k scale deploy app-web --replicas=4 >/dev/null; k rollout status deploy/app-web --timeout=120s >/dev/null
  echo "restored: $(k get deploy app-web -o jsonpath='{.status.readyReplicas}') ready"
  kubectl apply -f "$POC_DIR/02-rollout.yaml"; wait_for .status.phase Healthy 240; sleep 3
  echo "rollout healthy, deployment replicas=$(k get deploy app-web -o jsonpath='{.spec.replicas}')"
  probe_start; sleep 2
  echo "step 1: workloadRef.scaleDown=never $(date +%T)"
  k patch rollout app-web --type=merge -p '{"spec":{"workloadRef":{"scaleDown":"never"}}}'; sleep 3
  echo "rollout phase=$(k get rollout app-web -o jsonpath='{.status.phase}') rs: $(k get rs -l tsuru.io/app-name=app -o jsonpath='{range .items[?(@.spec.replicas>0)]}{.metadata.name}={.spec.replicas} {end}')"
  echo "step 2: scale the Deployment to 4 $(date +%T)"
  k scale deploy app-web --replicas=4; k rollout status deploy/app-web --timeout=120s >/dev/null; echo "deployment ready $(date +%T)"
  sleep 30; echo "30s later: deployment replicas=$(k get deploy app-web -o jsonpath='{.spec.replicas}') ready=$(k get deploy app-web -o jsonpath='{.status.readyReplicas}')"
  echo "step 3: delete the Rollout (background cascade) $(date +%T)"
  k delete rollout app-web; sleep 30
  rs_active; probe_count; probe_stop; echo "traffic:"; dist 100
}

run() {
  local name=$1 fn="s_$(echo "$1" | tr - _)"
  if ! declare -F "$fn" >/dev/null; then echo "unknown test: $name" >&2; return 1; fi
  echo "=== $name"
  if [ "$name" = setup ]; then "$fn"; else "$fn" 2>&1 | tee "$POC_DIR/results/$name.txt"; fi
}

for name in ${@:-$STEPS}; do run "$name" || exit 1; done
