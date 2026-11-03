#!/usr/bin/env bash
# Common settings sourced by the hack/ scripts.

set -o errexit
set -o nounset
set -o pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
DEV_DIR="${REPO_ROOT}/.dev"
BIN_DIR="${DEV_DIR}/bin"
LOG_DIR="${DEV_DIR}/logs"
PID_DIR="${DEV_DIR}/pids"

CLUSTER_NAME="${CLUSTER_NAME:-sda}"
KIND_IMAGE="${KIND_IMAGE:-kindest/node:v1.37.0}"
export KUBECONFIG="${DEV_DIR}/kubeconfig"

# kind, kwok and the code generators live in ~/go/bin by default.
export PATH="$(go env GOPATH)/bin:${PATH}"

# SDA_OFFLINE=1 serves Go modules from the local module cache instead of the
# network, which makes builds work without network access.
if [[ "${SDA_OFFLINE:-0}" == "1" ]]; then
  export GOPROXY="file://$(go env GOMODCACHE)/cache/download"
  export GOSUMDB=off
fi

log() {
  echo "+++ $*" >&2
}

die() {
  echo "!!! $*" >&2
  exit 1
}
