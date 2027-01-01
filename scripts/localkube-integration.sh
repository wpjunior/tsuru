#!/usr/bin/env bash

# Copyright 2024 tsuru authors. All rights reserved.
# Use of this source code is governed by a BSD-style
# license that can be found in the LICENSE file.
set -eu -o pipefail

[[ -n ${DEBUG:-} ]] && set -x

readonly DOCKER=${DOCKER:-docker}
readonly HELM=${HELM:-helm}
readonly KIND=${KIND:-kind}
readonly KUBECTL=${KUBECTL:-kubectl}
readonly BINDIR=${BINDIR:-./bin}
readonly TSURU=${TSURU:-${BINDIR}/tsuru}
readonly MINIKUBE=${MINIKUBE:-minikube}

readonly CLUSTER_PROVIDER=${CLUSTER_PROVIDER:-kind}
readonly NAMESPACE=${NAMESPACE:-tsuru-system}

readonly CHART_VERSION_TSURU_STACK=${CHART_VERSION_TSURU_STACK:-0.8.9}
readonly CHART_VERSION_CONTOUR=${CHART_VERSION_CONTOUR:-0.10.0}
readonly CONTOUR_NAMESPACE=${CONTOUR_NAMESPACE:-projectcontour}
# kubernetes-router 0.26.1 uses Gateway API v1.5.1, and it needs the v1
# ListenerSet CRD, which only v1.5 or later has.
readonly GATEWAY_API_VERSION=${GATEWAY_API_VERSION:-v1.5.1}
readonly KUBERNETES_ROUTER_IMAGE_TAG=${KUBERNETES_ROUTER_IMAGE_TAG:-0.26.1}

function onerror() {
  set -e
  echo "TSURU API LOGS:"
  ${KUBECTL} logs -n ${NAMESPACE} deploy/tsuru-api || true
  echo
  ${KUBECTL} get pods -A -o wide
  while read -r pod_namespace pod_name pod_phase pod_ready; do
    if [[ "${pod_phase}" == "Succeeded" ]] ||
      [[ "${pod_phase}" == "Running" && "${pod_ready}" == "True" ]]; then
      continue
    fi

    echo
    echo "POD DESCRIPTION: ${pod_namespace}/${pod_name}"
    ${KUBECTL} describe pod -n "${pod_namespace}" "${pod_name}" || true
  done < <(
    ${KUBECTL} get pods -A --no-headers \
      -o 'custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,PHASE:.status.phase,READY:.status.conditions[?(@.type=="Ready")].status'
  )
  echo
  ${KUBECTL} get services -A -o wide
  [[ -n ${tsuru_api_port_forward_pid} ]] && kill ${tsuru_api_port_forward_pid}
  [[ -n ${ingress_port_forward_pid} ]] && kill ${ingress_port_forward_pid}
  [[ -n ${minikube_tunnel_pid} ]] && kill ${minikube_tunnel_pid}
  set +e
  exit 1
}

function check_kubectl_config() {
  if [[ -z "${INTEGRATION_KUBECONFIG:-}" ]]; then
    echo "INTEGRATION_KUBECONFIG is not set. Aborting." >&2
    exit 1
  fi
  if [[ "${INTEGRATION_KUBECONFIG}" == "${HOME}/.kube/config" ]]; then
    echo "INTEGRATION_KUBECONFIG cannot be equal to your default kubeconfig (${HOME}/.kube/config). Aborting." >&2
    exit 1
  fi
  if [[ ! -f "${INTEGRATION_KUBECONFIG}" ]]; then
    echo "INTEGRATION_KUBECONFIG file (${INTEGRATION_KUBECONFIG}) does not exist. Aborting." >&2
    exit 1
  fi
  export KUBECONFIG="${INTEGRATION_KUBECONFIG}"
  if ! ${KUBECTL} config get-contexts -o name | grep -qE '^(minikube|kind-kind)$'; then
    echo "INTEGRATION_KUBECONFIG must have 'minikube' or 'kind-kind' context. Aborting." >&2
    exit 1
  fi
  if [[ "$(${KUBECTL} config get-contexts -o name | wc -l)" -ne 1 ]]; then
    echo "INTEGRATION_KUBECONFIG must have only one context. Aborting." >&2
    exit 1
  fi
}

install_tsuru_stack() {
  trap onerror ERR

  ${HELM} repo add --force-update tsuru https://tsuru.github.io/charts

  # The apps use the kubernetes-ingress router with Contour, so the stack
  # does not install ingress-nginx, and no app uses the "ingress-router"
  # router. The gateway-api mode of kubernetes-router needs the image 0.26.0
  # or later, and the chart of this stack ships 0.25.2.
  ${HELM} install --create-namespace \
    --namespace ${NAMESPACE} --version ${CHART_VERSION_TSURU_STACK} \
    --set ingress-nginx.enabled=false \
    --set kubernetes-router.image.tag=${KUBERNETES_ROUTER_IMAGE_TAG} \
    --set 'kubernetes-router.controllerModes={ingress-nginx,gateway-api}' \
    --set tsuru-api.image.repository=localhost/tsuru/tsuru-api \
    --set tsuru-api.image.tag=integration \
    --set tsuru-api.image.pullPolicy=Never \
    --set tsuru-api.service.type=ClusterIP \
    --set tsuru-api.tsuruConfig.debug=true \
    --wait --timeout 10m \
    tsuru tsuru/tsuru-stack
}

install_contour() {
  trap onerror ERR

  ${HELM} repo add --force-update contour https://projectcontour.github.io/helm-charts/

  # Contour serves the Ingress objects and the static Gateway "contour".
  # Contour 1.34 stops if a CRD of its Gateway API features is missing, and the
  # standard channel of Gateway API has no TLSRoute, TCPRoute, or
  # BackendTLSPolicy of the versions that it reads.
  ${HELM} install contour contour/contour --create-namespace \
    --namespace ${CONTOUR_NAMESPACE} --version ${CHART_VERSION_CONTOUR} \
    --wait --timeout 10m \
    -f - <<EOF
configInline:
  gateway:
    gatewayRef:
      name: contour
      namespace: ${CONTOUR_NAMESPACE}
contour:
  extraArgs:
  - --disable-feature=tlsroutes
  - --disable-feature=tcproutes
  - --disable-feature=backendtlspolicies
EOF

  ${KUBECTL} apply -f - <<EOF
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: contour
spec:
  controllerName: projectcontour.io/gateway-controller
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: contour
  namespace: ${CONTOUR_NAMESPACE}
spec:
  gatewayClassName: contour
  listeners:
  - name: http
    protocol: HTTP
    port: 80
    allowedRoutes:
      namespaces:
        from: All
EOF
}

install_gateway_api_crds() {
  trap onerror ERR

  ${KUBECTL} apply --server-side \
    -f https://github.com/kubernetes-sigs/gateway-api/releases/download/${GATEWAY_API_VERSION}/standard-install.yaml
}

# The tsuru-api chart has no Ingress rules, and the kubernetes-ingress router
# uses the credentials of tsuru-api. The rules are the Ingress rules of
# router/kubernetes/README.md.
grant_ingress_permissions() {
  trap onerror ERR

  local service_account
  service_account=$(${KUBECTL} -n ${NAMESPACE} get deploy/tsuru-api -o jsonpath='{.spec.template.spec.serviceAccountName}')

  ${KUBECTL} apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: tsuru-api-kubernetes-ingress-router
rules:
- apiGroups: ["networking.k8s.io"]
  resources: ["ingresses"]
  verbs: ["get", "create", "update", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: tsuru-api-kubernetes-ingress-router
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: tsuru-api-kubernetes-ingress-router
subjects:
- kind: ServiceAccount
  name: ${service_account:-default}
  namespace: ${NAMESPACE}
EOF
}

# The kubernetes-router chart of the stack has no Gateway API rules. The rules
# are the ones of the kubernetes-router chart 0.2.0.
grant_gateway_permissions() {
  trap onerror ERR

  local service_account
  service_account=$(${KUBECTL} -n ${NAMESPACE} get deploy/tsuru-kubernetes-router -o jsonpath='{.spec.template.spec.serviceAccountName}')

  ${KUBECTL} apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: tsuru-kubernetes-router-gateway-api
rules:
- apiGroups: ["gateway.networking.k8s.io"]
  resources: ["gateways", "httproutes", "listenersets"]
  verbs: ["*"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: tsuru-kubernetes-router-gateway-api
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: tsuru-kubernetes-router-gateway-api
subjects:
- kind: ServiceAccount
  name: ${service_account:-default}
  namespace: ${NAMESPACE}
EOF
}

install_kedacore() {
  trap onerror ERR

  ${HELM} repo add --force-update kedacore https://kedacore.github.io/charts

  ${HELM} install keda kedacore/keda --namespace tsuru-system --version 2.11.1 \
    --wait --timeout 5m
}

build_tsuru_api_container_image() {
  ${DOCKER} build -t localhost/tsuru/tsuru-api:integration -f Dockerfile .

  case ${CLUSTER_PROVIDER} in
  minikube)
    ${DOCKER} save localhost/tsuru/tsuru-api:integration | ${MINIKUBE} image load -
    ;;

  kind)
    ${DOCKER} save "localhost/tsuru/tsuru-api:integration" -o "tsuru-api.tar"
    ${KIND} load image-archive "tsuru-api.tar"
    rm "tsuru-api.tar"
    ;;
  *)
    print "Invalid local cluster provider (got ${CLUSTER_PROVIDER}, supported: kind, minikube)" >&2
    exit 1
    ;;
  esac
}

set_initial_admin_password() {
  trap onerror ERR
  ${KUBECTL} exec -n ${NAMESPACE} deploy/tsuru-api -- \
    sh -c "echo $'123456\n123456' | /usr/local/bin/tsurud root user create admin@admin.com"
}

main() {
  trap onerror ERR

  check_kubectl_config

  ${KUBECTL} cluster-info
  ${KUBECTL} get all

  ${KUBECTL} get namespace ${NAMESPACE} >/dev/null 2>&1 ||
    ${KUBECTL} create namespace ${NAMESPACE}

  build_tsuru_api_container_image

  if [ "${CLUSTER_PROVIDER}" == "minikube" ]; then
    ${MINIKUBE} tunnel &
    minikube_tunnel_pid=${!}
  fi
  install_gateway_api_crds
  install_tsuru_stack
  install_contour
  install_kedacore
  grant_ingress_permissions
  grant_gateway_permissions

  # Both releases are installed with --wait, so everything should already be
  # ready here. This is a cheap backstop for objects the charts do not gate on,
  # and it fails with the name of the offending pod instead of surfacing later
  # as a connection refused from inside a test.
  ${KUBECTL} -n ${NAMESPACE} wait --for=condition=Ready pod --all --timeout=10m

  local_tsuru_api_port=8080
  DEBUG="" ${KUBECTL} -n ${NAMESPACE} port-forward svc/tsuru-api ${local_tsuru_api_port}:80 --address=127.0.0.1 &
  tsuru_api_port_forward_pid=${!}

  # The kubernetes-ingress router of the suite returns
  # <app>.cloud.127.0.0.1.nip.io:8890 as the app address.
  local_ingress_port=8890
  DEBUG="" ${KUBECTL} -n ${CONTOUR_NAMESPACE} port-forward svc/contour-envoy ${local_ingress_port}:80 --address=127.0.0.1 &
  ingress_port_forward_pid=${!}

  set_initial_admin_password

  if [ ! -d bin ]; then mkdir bin; fi
  curl -fsSL "https://tsuru.io/get" | bash -s -- -b ${BINDIR}

  export TSURU_TARGET="http://127.0.0.1:${local_tsuru_api_port}"
  echo "123456" | ${TSURU} login admin@admin.com

  PATH=$PATH:$PWD/bin make test-ci-integration

  [[ -n ${tsuru_api_port_forward_pid} ]] && kill ${tsuru_api_port_forward_pid}
  [[ -n ${ingress_port_forward_pid} ]] && kill ${ingress_port_forward_pid}
  [[ -n ${minikube_tunnel_pid} ]] && kill ${minikube_tunnel_pid}
}

main $@
