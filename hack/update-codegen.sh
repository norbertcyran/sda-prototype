#!/usr/bin/env bash
# Regenerates deepcopy functions, CRD manifests and the typed client
# (clientset, listers, informers) from api/. Never edit generated files by hand.

source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

CONTROLLER_TOOLS_VERSION="v0.20.1"
CODEGEN_VERSION="v0.37.1"
TOOLS_BIN="${DEV_DIR}/tools"
MODULE="$(cd "${REPO_ROOT}" && go list -m)"

mkdir -p "${TOOLS_BIN}"
cd "${REPO_ROOT}"

log "controller-gen ${CONTROLLER_TOOLS_VERSION}: deepcopy and CRDs"
GOBIN="${TOOLS_BIN}" go install "sigs.k8s.io/controller-tools/cmd/controller-gen@${CONTROLLER_TOOLS_VERSION}"
"${TOOLS_BIN}/controller-gen" object:headerFile=hack/boilerplate.go.txt paths=./api/...
"${TOOLS_BIN}/controller-gen" crd:crdVersions=v1 paths=./api/... output:crd:artifacts:config=config/crd

log "code-generator ${CODEGEN_VERSION}: clientset, listers, informers"
CODEGEN_PKG="$(go env GOMODCACHE)/k8s.io/code-generator@${CODEGEN_VERSION}"
if [[ ! -d "${CODEGEN_PKG}" ]]; then
  go mod download "k8s.io/code-generator@${CODEGEN_VERSION}"
fi
# kube_codegen.sh installs the generators into GOBIN; keep them out of ~/go/bin.
export GOBIN="${TOOLS_BIN}"
source "${CODEGEN_PKG}/kube_codegen.sh"
kube::codegen::gen_client \
  --with-watch \
  --output-dir "${REPO_ROOT}/pkg/client" \
  --output-pkg "${MODULE}/pkg/client" \
  --boilerplate "${REPO_ROOT}/hack/boilerplate.go.txt" \
  "${REPO_ROOT}/api"
