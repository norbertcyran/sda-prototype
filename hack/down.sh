#!/usr/bin/env bash
# Deletes the kind cluster and stops the local processes.

source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

"${REPO_ROOT}/hack/run-local.sh" stop || true
kind delete cluster --name "${CLUSTER_NAME}"
rm -f "${KUBECONFIG}"
