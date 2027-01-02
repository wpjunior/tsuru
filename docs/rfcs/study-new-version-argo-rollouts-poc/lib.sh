# Helpers for the PoC. Usage: source lib.sh
export KUBECONFIG=${KUBECONFIG:-$HOME/.kube/kind-argo-poc}
POC_DIR=$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)
k() { kubectl -n poc "$@"; }

# dist [n]: n requests through the base Service; counts answers per pod template hash.
# Each wget is a new TCP connection, so kube-proxy picks an endpoint per request.
dist() {
  local n=${1:-200}
  local pods
  pods=$(k get pods -l tsuru.io/app-name=app -o jsonpath='{range .items[*]}{.metadata.name}={.metadata.labels.rollouts-pod-template-hash}{.metadata.labels.pod-template-hash}/v{.metadata.labels.tsuru\.io/app-version};{end}')
  k exec client -- sh -c "for i in \$(seq $n); do wget -qO- -T 2 http://app-web:8888/hostname || echo FAIL; echo; done" |
    awk -v map="$pods" 'BEGIN{n=split(map,a,";"); for(i=1;i<=n;i++){split(a[i],b,"="); m[b[1]]=b[2]}}
      NF{c[($1 in m)?m[$1]:$1]++} END{for(x in c) printf "  %s: %d\n", x, c[x]}' | sort
}

# pods: one line per app pod with the labels that matter and identity (uid, restarts).
pods() {
  k get pods -l tsuru.io/app-name=app -o custom-columns='NAME:.metadata.name,HASH:.metadata.labels.rollouts-pod-template-hash,VER:.metadata.labels.tsuru\.io/app-version,ROUTABLE:.metadata.labels.tsuru\.io/is-routable,UID:.metadata.uid,RESTARTS:.status.containerStatuses[0].restartCount,READY:.status.containerStatuses[0].ready,PHASE:.status.phase' | (read -r h; echo "$h"; sort -k2)
}

# ro: Rollout status in one block.
ro() {
  k get rollout app-web -o jsonpath='phase={.status.phase} msg={.status.message} step={.status.currentStepIndex} paused={.spec.paused} pauseConds={.status.pauseConditions[*].reason} abort={.status.abort} stableRS={.status.stableRS} currentPodHash={.status.currentPodHash} replicas={.spec.replicas} ready={.status.readyReplicas} weight={.status.canary.weights.canary.weight}{"\n"}'
  k get rs -l tsuru.io/app-name=app -o custom-columns='RS:.metadata.name,DESIRED:.spec.replicas,READY:.status.readyReplicas,OWNER:.metadata.ownerReferences[0].kind' --no-headers
}

# probe_start / probe_count: continuous requests from the client, one every 100ms.
probe_start() {
  k exec client -- sh -c 'rm -f /tmp/probe.log; nohup sh -c "while true; do wget -qO- -T 1 http://app-web:8888/hostname >/dev/null 2>&1 && echo ok || echo FAIL; sleep 0.1; done" >/tmp/probe.log 2>&1 &'
}
probe_count() {
  k exec client -- sh -c 'echo "requests=$(wc -l </tmp/probe.log) failed=$(grep -c FAIL /tmp/probe.log)"'
}
probe_stop() {
  k exec client -- sh -c 'pkill -f "wget -qO- -T 1" ; pkill -f "while true" ; true'
}

# wait_for "<jsonpath>" "<value>" [timeout_s]: poll the Rollout until the field equals value.
wait_for() {
  local field=$1 want=$2 t=${3:-180} got i=0
  while [ "$i" -lt "$t" ]; do
    got=$(k get rollout app-web -o jsonpath="{$field}" 2>/dev/null)
    [ "$got" = "$want" ] && return 0
    sleep 1; i=$((i + 1))
  done
  echo "timeout: $field=$got, want $want" >&2; return 1
}
