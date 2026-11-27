#!/usr/bin/env bash
# Runs the demo scenarios against a running setup (hack/up.sh, then
# hack/run-local.sh start) and checks the results. The last scenario's pods,
# claims and nodes are left in place for inspection.
#
#   hack/demo.sh [s1 s3 s4 s7 s5 s6 ...]   # default: all, in that order
#
# Environment:
#   CAPACITY_MODEL  capacity model the provider publishes, which is where the
#                   advertised allocatable is read from (default: expanded)

source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

NS=sda-demo
TIMEOUT="${TIMEOUT:-120s}"
CAPACITY_MODEL="${CAPACITY_MODEL:-expanded}"

# pod NAME CPU [MEMORY [POOL]] creates a pod for the SDA scheduler. With POOL,
# the pod selects that pool and tolerates the taint that keeps other
# scenarios' pods off the scenario pools.
pod() {
  local name="$1" cpu="$2" memory="${3:-256Mi}" pool="${4:-}"
  local node_selector="{}" tolerations="[]"
  if [[ -n "${pool}" ]]; then
    node_selector="{sda.x-k8s.io/pool: ${pool}}"
    tolerations="[{key: scenario, operator: Exists, effect: NoSchedule}]"
  fi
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
  nodeSelector: ${node_selector}
  tolerations: ${tolerations}
  containers:
  - name: pause
    image: registry.k8s.io/pause:3.10
    resources:
      requests: {cpu: "${cpu}", memory: ${memory}}
EOF
  log "Created pod ${name} requesting ${cpu} CPU and ${memory} memory${pool:+ in pool ${pool}}"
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

# claim_field NAME PATH prints a field of a NodeClaim, e.g. spec.pool or
# status.resolved.zone.
claim_field() {
  kubectl get nodeclaim "$1" -o jsonpath="{.$2}"
}

# claim_type NAME prints the instance type the provider launched for a
# NodeClaim, waiting until it has. Under the expanded model a claim lists every
# instance type that still fits its pods; the provider launches the cheapest.
claim_type() {
  local type="" deadline=$((SECONDS + 60))
  until [[ -n "${type}" ]]; do
    ((SECONDS < deadline)) || die "NodeClaim $1 wasn't resolved"
    type="$(kubectl get nodeclaim "$1" -o jsonpath='{.status.resolved.instanceType}')"
    [[ -n "${type}" ]] || sleep 1
  done
  echo "${type}"
}

# claim_types NAME prints the instance types a NodeClaim's requirements allow.
claim_types() {
  kubectl get nodeclaim "$1" -o jsonpath='{.spec.requirements[?(@.key=="node.kubernetes.io/instance-type")].values[*]}'
}

# wait_claim_phase NAME PHASE waits until a NodeClaim reaches a phase.
wait_claim_phase() {
  if ! kubectl wait --for=jsonpath='{.status.phase}'="$2" "nodeclaim/$1" --timeout="${TIMEOUT}" >/dev/null; then
    kubectl get nodeclaim "$1" -o yaml >&2
    die "NodeClaim $1 isn't $2"
  fi
}

# claims_by_age prints the NodeClaim names, oldest first.
claims_by_age() {
  kubectl get nodeclaims --sort-by=.metadata.creationTimestamp -o jsonpath='{.items[*].metadata.name}'
}

# node_allocatable NODE [RESOURCE] prints a node's allocatable: one resource,
# or all of them as JSON.
node_allocatable() {
  kubectl get node "$1" -o jsonpath="{.status.allocatable${2:+.$2}}"
}

# advertised_allocatable POOL TYPE [RESOURCE] prints the allocatable the
# provider advertises for an instance type in a pool, in the same format as
# node_allocatable. Where to find it depends on the capacity model.
advertised_allocatable() {
  local pool="$1" type="$2" resource="${3:+.$3}"
  case "${CAPACITY_MODEL}" in
    expanded)
      # Every offering of a type in a pool has the same allocatable.
      local offering
      offering="$(kubectl get offerings.expanded.sda.x-k8s.io -l "sda.x-k8s.io/pool=${pool}" \
        -o jsonpath="{range .items[?(@.spec.instanceType==\"${type}\")]}{.metadata.name}{\"\\n\"}{end}" | sed -n 1p)"
      [[ -n "${offering}" ]] || die "no Offering of ${type} in pool ${pool}"
      kubectl get offerings.expanded.sda.x-k8s.io "${offering}" -o jsonpath="{.spec.allocatable${resource}}"
      ;;
    factorized)
      kubectl get capacitypools.factorized.sda.x-k8s.io "${pool}" \
        -o jsonpath="{.status.instanceTypes[?(@.name==\"${type}\")].allocatable${resource}}"
      ;;
    *) die "advertised_allocatable doesn't know capacity model ${CAPACITY_MODEL}" ;;
  esac
}

# millicores QUANTITY converts a CPU quantity, as the API server prints it, to
# millicores.
millicores() {
  awk -v q="$1" 'BEGIN { if (q ~ /m$/) { sub(/m$/, "", q); print q + 0 } else { print q * 1000 } }'
}

# node_pod_requests NODE prints the number of pods bound to a node and the sum
# of their containers' CPU requests in millicores.
node_pod_requests() {
  kubectl get pods -A --field-selector "spec.nodeName=$1" \
    -o jsonpath='{range .items[*]}{"pod"}{range .spec.containers[*]}{" "}{.resources.requests.cpu}{end}{"\n"}{end}' |
    awk '{ pods++; for (i = 2; i <= NF; i++) { q = $i; if (q ~ /m$/) { sub(/m$/, "", q); m += q } else { m += q * 1000 } } }
      END { printf "%d %d\n", pods, m }'
}

# expect_requests_match_node_pods NODE checks that a node's claim requests
# what the pods on the node request: the pod it was ordered for and the
# DaemonSet pods, including the cluster's own (kindnet and kube-proxy on kind).
# DaemonSet pods can land after the pod, so it waits for them.
expect_requests_match_node_pods() {
  local node="$1" want_pods want_cpu got deadline=$((SECONDS + 60))
  want_pods="$(claim_field "${node}" spec.resources.requests.pods)"
  want_cpu="$(millicores "$(claim_field "${node}" spec.resources.requests.cpu)")"
  got="$(node_pod_requests "${node}")"
  while ((${got%% *} < want_pods && SECONDS < deadline)); do
    sleep 1
    got="$(node_pod_requests "${node}")"
  done
  expect "pods and CPU millicores on ${node}, as its claim requests" "${got}" "${want_pods} ${want_cpu}"
}

# bytes QUANTITY converts a memory quantity, as the API server prints it, to
# bytes, so that quantities can be compared.
bytes() {
  [[ "$1" =~ ^([0-9]+)(Ki|Mi|Gi|Ti)?$ ]] || die "can't convert memory quantity '$1' to bytes"
  local n="${BASH_REMATCH[1]}"
  case "${BASH_REMATCH[2]}" in
    Ki) echo $((n << 10)) ;;
    Mi) echo $((n << 20)) ;;
    Gi) echo $((n << 30)) ;;
    Ti) echo $((n << 40)) ;;
    *) echo "${n}" ;;
  esac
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
  expect "pool" "$(claim_field "${node}" spec.pool)" general
  expect "instance type for a 3 CPU pod (2/4/8 CPU types)" "$(claim_type "${node}")" s-4
  expect_requests_match_node_pods "${node}"
  wait_claim_phase "${node}" Ready
  expect "resolved offering" "$(claim_field "${node}" status.resolved)" '{"capacityType":"on-demand","instanceType":"s-4","zone":"zone-a"}'
  expect "observed generation" "$(claim_field "${node}" status.observedGeneration)" 1
  expect "claim allocatable, as advertised for general/s-4" "$(claim_field "${node}" status.allocatable)" "$(advertised_allocatable general s-4)"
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
  expect "instance type" "$(claim_type "${node}")" s-2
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
  expect "instance type" "$(claim_type "${node}")" s-8
  until [[ -n "${ds_pod}" ]]; do
    ((SECONDS < deadline)) || die "no DaemonSet pod on ${node}"
    sleep 1
    ds_pod="$(kubectl -n "${NS}" get pods -l app=overhead --field-selector "spec.nodeName=${node}" -o jsonpath='{.items[*].metadata.name}')"
  done
  wait_running "${ds_pod}"
  log "OK: DaemonSet pod ${ds_pod} runs next to s7 on ${node}"
  expect_requests_match_node_pods "${node}"
}

# S5: allocatable depends on the pool's node configuration, not only on the
# instance type. cfg-a and cfg-b offer the same types, but cfg-b reserves 4Gi
# of memory instead of 512Mi: a 13Gi pod fits the 16Gi s-4 in cfg-a, but needs
# s-8 in cfg-b. Each node gets exactly the allocatable that was advertised.
s5() {
  log "S5: same instance type, different allocatable"
  reset
  pod s5-a 500m 13Gi cfg-a
  pod s5-b 500m 13Gi cfg-b
  wait_running s5-a s5-b
  expect "NodeClaims" "$(claim_count)" 2
  local spec name pool type reserved node advertised
  for spec in "s5-a cfg-a s-4 512Mi" "s5-b cfg-b s-8 4Gi"; do
    read -r name pool type reserved <<<"${spec}"
    node="$(node_of "${name}")"
    expect "pool of ${name}'s claim" "$(claim_field "${node}" spec.pool)" "${pool}"
    expect "instance type for a 13Gi pod in ${pool} (${reserved} reserved)" "$(claim_type "${node}")" "${type}"
    advertised="$(advertised_allocatable "${pool}" "${type}")"
    expect "allocatable of ${node}, as advertised for ${pool}/${type}" "$(node_allocatable "${node}")" "${advertised}"
    expect "allocatable of ${node}'s claim, as advertised for ${pool}/${type}" "$(claim_field "${node}" status.allocatable)" "${advertised}"
  done
}

# S6: the provider breaks the allocatable contract. The underdeliver pool
# advertises the same s-4 as general, but its first node gets 2Gi less memory,
# so a 14Gi pod that fits the advertised allocatable doesn't fit the node. Once
# the node is ready, the scheduler orders another s-4, which gets the full
# allocatable, and the pod runs there. The first node stays, unused, and its
# claim never turns Ready: the node doesn't cover the claim's requests.
s6() {
  log "S6: the provider under-delivers allocatable"
  reset
  pod s6 500m 14Gi underdeliver
  wait_running s6
  expect "NodeClaims" "$(claim_count)" 2
  local first second advertised delivered
  read -r first second <<<"$(claims_by_age)"
  expect "node of s6" "$(node_of s6)" "${second}"
  expect "instance type of the first claim" "$(claim_type "${first}")" s-4
  expect "instance type of the second claim, ordered with the same advertised allocatable" "$(claim_type "${second}")" s-4
  wait_claim_phase "${second}" Ready
  expect "phase of the first claim, whose node is too small for its requests" "$(claim_field "${first}" status.phase)" Launched
  advertised="$(advertised_allocatable underdeliver s-4 memory)"
  delivered="$(node_allocatable "${first}" memory)"
  local advertised_bytes delivered_bytes
  advertised_bytes="$(bytes "${advertised}")"
  delivered_bytes="$(bytes "${delivered}")"
  ((delivered_bytes < advertised_bytes)) ||
    die "allocatable memory of the first node ${first}: got ${delivered}, want less than the advertised ${advertised}"
  log "OK: allocatable memory of the first node ${first} = ${delivered}, less than the advertised ${advertised}"
  expect "allocatable memory of the second node ${second}" "$(node_allocatable "${second}" memory)" "${advertised}"
}

scenarios=("$@")
if [[ ${#scenarios[@]} -eq 0 ]]; then
  scenarios=(s1 s3 s4 s7 s5 s6)
fi
for scenario in "${scenarios[@]}"; do
  "${scenario}"
done
log "Passed: ${scenarios[*]}"
