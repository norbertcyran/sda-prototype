#!/usr/bin/env bash
# Creates the kind cluster (if needed), installs the CRDs and the demo namespace.
# The kubeconfig is written to .dev/kubeconfig.

source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

mkdir -p "${DEV_DIR}"
if kind get clusters 2>/dev/null | grep -qx "${CLUSTER_NAME}"; then
  log "kind cluster ${CLUSTER_NAME} exists"
  kind export kubeconfig --name "${CLUSTER_NAME}" --kubeconfig "${KUBECONFIG}"
else
  log "Creating kind cluster ${CLUSTER_NAME} (${KIND_IMAGE})"
  kind create cluster --name "${CLUSTER_NAME}" --image "${KIND_IMAGE}" --kubeconfig "${KUBECONFIG}" --wait 120s
fi

log "Installing CRDs"
kubectl apply --server-side -f "${REPO_ROOT}/config/crd"
kubectl wait --for condition=established --timeout=60s -f "${REPO_ROOT}/config/crd"
kubectl create namespace sda-demo --dry-run=client -o yaml | kubectl apply -f -

# kind untaints the control plane of single-node clusters. Taint it again, as in
# a real cluster, so workload pods need capacity from the provider.
kubectl taint nodes -l node-role.kubernetes.io/control-plane \
  node-role.kubernetes.io/control-plane:NoSchedule --overwrite
log "Done. export KUBECONFIG=${KUBECONFIG}"
