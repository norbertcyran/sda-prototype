#!/usr/bin/env bash
# Builds and runs the kwok controller, the provider and the scheduler as local
# processes against the kind cluster from hack/up.sh. Logs go to .dev/logs.
#
#   hack/run-local.sh start|stop|restart|status
#
# Environment:
#   CAPACITY_MODEL       capacity model for the scheduler and provider: expanded (default) or factorized
#   PROVIDER_CONFIG      provider config file (default: provider/config/demo.yaml)
#   SCHEDULER_VERBOSITY  scheduler log verbosity (default: 2)

source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

CAPACITY_MODEL="${CAPACITY_MODEL:-expanded}"
PROVIDER_CONFIG="${PROVIDER_CONFIG:-${REPO_ROOT}/provider/config/demo.yaml}"
SCHEDULER_VERBOSITY="${SCHEDULER_VERBOSITY:-2}"
COMPONENTS=(kwok provider scheduler)

is_running() {
  local pidfile="${PID_DIR}/$1.pid"
  [[ -f "${pidfile}" ]] && kill -0 "$(cat "${pidfile}")" 2>/dev/null
}

start_component() {
  local name="$1"
  shift
  if is_running "${name}"; then
    log "${name} is already running"
    return
  fi
  # setsid detaches the process from this script's session so it outlives it.
  setsid nohup "$@" >"${LOG_DIR}/${name}.log" 2>&1 </dev/null &
  echo $! >"${PID_DIR}/${name}.pid"
  log "Started ${name} (pid $!), log: ${LOG_DIR}/${name}.log"
}

start() {
  [[ -f "${KUBECONFIG}" ]] || die "no kubeconfig at ${KUBECONFIG}; run hack/up.sh first"
  mkdir -p "${BIN_DIR}" "${LOG_DIR}" "${PID_DIR}"

  log "Building the scheduler and the provider"
  (cd "${REPO_ROOT}" &&
    go build -o "${BIN_DIR}/sda-scheduler" ./scheduler/cmd/kube-scheduler &&
    go build -o "${BIN_DIR}/sda-provider" ./provider/cmd/provider)

  sed -e "s|__KUBECONFIG__|${KUBECONFIG}|" -e "s|__CAPACITY_MODEL__|${CAPACITY_MODEL}|" \
    "${REPO_ROOT}/scheduler/config/scheduler-config.yaml" >"${DEV_DIR}/scheduler-config.yaml"

  # kwok manages only nodes annotated by the provider; the lease keeps them Ready.
  start_component kwok kwok \
    --kubeconfig="${KUBECONFIG}" \
    --manage-all-nodes=false \
    --manage-nodes-with-annotation-selector=kwok.x-k8s.io/node=fake \
    --node-lease-duration-seconds=40
  start_component provider "${BIN_DIR}/sda-provider" \
    --kubeconfig="${KUBECONFIG}" \
    --config="${PROVIDER_CONFIG}" \
    --capacity-model="${CAPACITY_MODEL}"
  start_component scheduler "${BIN_DIR}/sda-scheduler" \
    --config="${DEV_DIR}/scheduler-config.yaml" \
    --secure-port=0 \
    -v="${SCHEDULER_VERBOSITY}"

  sleep 3
  status
}

stop() {
  for name in "${COMPONENTS[@]}"; do
    if is_running "${name}"; then
      kill "$(cat "${PID_DIR}/${name}.pid")"
      log "Stopped ${name}"
    fi
    rm -f "${PID_DIR}/${name}.pid"
  done
}

status() {
  local failed=0
  for name in "${COMPONENTS[@]}"; do
    if is_running "${name}"; then
      log "${name}: running (pid $(cat "${PID_DIR}/${name}.pid"))"
    else
      log "${name}: not running; last log lines:"
      tail -n 20 "${LOG_DIR}/${name}.log" 2>/dev/null >&2 || true
      failed=1
    fi
  done
  return "${failed}"
}

case "${1:-}" in
  start) start ;;
  stop) stop ;;
  restart) stop && start ;;
  status) status ;;
  *) die "usage: $0 start|stop|restart|status" ;;
esac
