#!/usr/bin/env bash
# Runs the M0 scenarios against a running setup (hack/up.sh, then
# hack/run-local.sh start) and checks the results. The last scenario's pods,
# claims and nodes are left in place for inspection.
#
#   hack/demo.sh [s1 s3 s4 s7 ...]   # default: all, in that order

source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

NS=sda-demo
TIMEOUT="${TIMEOUT:-120s}"

# pod NAME CPU creates a pod for the SDA scheduler.
pod() {
  local name="$1" cpu="$2"
  kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: ${name}
  namespace: ${NS}
  labels: {app: demo}
spec:
  schedulerName: sda-scheduler
  terminationGracePeriodSeconds: 0
  containers:
  - name: pause
    image: registry.k8s.io/pause:3.10
    resources:
      requests: {cpu: "${cpu}", memory: 256Mi}
EOF
  log "Created pod ${name} requesting ${cpu} CPU"
}

wait_running() {
  local name
  for name in "$@"; do
    if ! kubectl -n "${NS}" wait --for=jsonpath='{.status.phase}'=Running "pod/${name}" --timeout="${TIMEOUT}" >/dev/null; then
      kubectl -n "${NS}" describe pod "${name}" | tail -n 25 >&2
      die "pod ${name} isn't Running"
    fi
  done
}

node_of() {
  kubectl -n "${NS}" get pod "$1" -o jsonpath='{.spec.nodeName}'
}

claim_count() {
  kubectl get nodeclaims -o name | wc -l | tr -d ' '
}

claim_field() {
  kubectl get nodeclaim "$1" -o jsonpath="{.spec.$2}"
}

expect() {
  local what="$1" got="$2" want="$3"
  [[ "${got}" == "${want}" ]] || die "${what}: got '${got}', want '${want}'"
  log "OK: ${what} = ${want}"
}

reset() {
  log "Resetting: deleting demo pods, DaemonSets and NodeClaims"
  kubectl -n "${NS}" delete pods,daemonsets --all --wait=true --timeout=60s >/dev/null
  kubectl delete nodeclaims --all --wait=true --timeout=60s >/dev/null
  # Nodes are owned by their claims and garbage-collected after them.
  local deadline=$((SECONDS + 60))
  until [[ -z "$(kubectl get nodes -l sda.x-k8s.io/pool -o name)" ]]; do
    ((SECONDS < deadline)) || die "nodes of deleted NodeClaims weren't garbage-collected"
    sleep 1
  done
}

# S1 + S2: a pod that fits no existing node gets one NodeClaim for the cheapest
# instance type it fits. The provider creates a node named after the claim and
# the pod runs there. The tainted batch pool is cheaper but must not be used.
s1() {
  log "S1/S2: basic flow, cheapest fit"
  reset
  pod s1 3
  wait_running s1
  local node
  node="$(node_of s1)"
  expect "NodeClaims" "$(claim_count)" 1
  expect "NodeClaim named like the node" "$(kubectl get nodeclaim "${node}" -o jsonpath='{.metadata.name}')" "${node}"
  expect "pool" "$(claim_field "${node}" pool)" general
  expect "instance type for a 3 CPU pod (2/4/8 CPU types)" "$(claim_field "${node}" instanceType)" s-4
}

# S3: a pod that fits an existing node goes there and no claim is created.
s3() {
  log "S3: existing capacity first"
  kubectl -n "${NS}" get pod s1 >/dev/null 2>&1 || s1
  local node
  node="$(node_of s1)"
  pod s3 500m
  wait_running s3
  expect "node of s3" "$(node_of s3)" "${node}"
  expect "NodeClaims" "$(claim_count)" 1
}

# S4: pods that arrive while a claim is in flight are packed onto it.
s4() {
  log "S4: packing onto an in-flight claim"
  reset
  pod s4-1 500m
  pod s4-2 500m
  pod s4-3 500m
  wait_running s4-1 s4-2 s4-3
  local node
  node="$(node_of s4-1)"
  expect "NodeClaims" "$(claim_count)" 1
  expect "node of s4-2" "$(node_of s4-2)" "${node}"
  expect "node of s4-3" "$(node_of s4-3)" "${node}"
  expect "instance type" "$(claim_field "${node}" instanceType)" s-2
}

# S7: DaemonSet pods count on potential nodes. With a 1 CPU DaemonSet, a 3 CPU
# pod no longer fits the 4 CPU type, so the claim is for the 8 CPU type.
s7() {
  log "S7: DaemonSet overhead"
  reset
  kubectl apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: overhead
  namespace: ${NS}
spec:
  selector:
    matchLabels: {app: overhead}
  template:
    metadata:
      labels: {app: overhead}
    spec:
      # Provider nodes only, not the kind control plane.
      affinity:
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            nodeSelectorTerms:
            - matchExpressions: [{key: sda.x-k8s.io/pool, operator: Exists}]
      tolerations: [{operator: Exists}]
      terminationGracePeriodSeconds: 0
      containers:
      - name: pause
        image: registry.k8s.io/pause:3.10
        resources:
          requests: {cpu: "1", memory: 128Mi}
EOF
  log "Created DaemonSet overhead requesting 1 CPU"
  pod s7 3
  wait_running s7
  local node ds_pod="" deadline=$((SECONDS + 60))
  node="$(node_of s7)"
  expect "instance type" "$(claim_field "${node}" instanceType)" s-8
  until [[ -n "${ds_pod}" ]]; do
    ((SECONDS < deadline)) || die "no DaemonSet pod on ${node}"
    sleep 1
    ds_pod="$(kubectl -n "${NS}" get pods -l app=overhead --field-selector "spec.nodeName=${node}" -o jsonpath='{.items[*].metadata.name}')"
  done
  wait_running "${ds_pod}"
  log "OK: DaemonSet pod ${ds_pod} runs next to s7 on ${node}"
}

scenarios=("$@")
if [[ ${#scenarios[@]} -eq 0 ]]; then
  scenarios=(s1 s3 s4 s7)
fi
for scenario in "${scenarios[@]}"; do
  "${scenario}"
done
log "Passed: ${scenarios[*]}"
