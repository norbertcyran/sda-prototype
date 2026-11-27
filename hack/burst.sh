#!/usr/bin/env bash
# Runs a burst of pods against kind + kwok and records how long it takes to
# order nodes and bind the pods, how many nodes are ordered, how often pods
# are retried and how many API writes it costs (006 §4.2). Results go to
# hack/out/burst-<solver>-gate-<on|off>-<pods>.md as one markdown table.
#
#   hack/burst.sh
#
# Environment:
#   CAPACITY_MODEL    expanded (default) or factorized
#   SOLVER            karpenter-verified (default) or karpenter-pure
#   PRE_ENQUEUE_GATE  true (default) or false
#   PODS              number of pods (default 2000)
#   CATALOG           provider config (default provider/config/burst.yaml,
#                     1,760 Offerings; burst-10xbroad.yaml has 77,440)
#   EXISTING_NODES    full nodes in the cluster before the burst (default 10)
#   TIMEOUT_SECONDS   how long to wait for all pods to bind (default 1200)
#   KEEP_RUNNING      true leaves the processes running afterwards (default false)
# plus the hold, QPS and verbosity settings of hack/run-local.sh.

source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

export CAPACITY_MODEL="${CAPACITY_MODEL:-expanded}"
export SOLVER="${SOLVER:-karpenter-verified}"
export PRE_ENQUEUE_GATE="${PRE_ENQUEUE_GATE:-true}"
export PROVIDER_CONFIG="${CATALOG:-${REPO_ROOT}/provider/config/burst.yaml}"
export SCHEDULER_SECURE_PORT="${SCHEDULER_SECURE_PORT:-10259}"
PODS="${PODS:-2000}"
EXISTING_NODES="${EXISTING_NODES:-10}"
TIMEOUT_SECONDS="${TIMEOUT_SECONDS:-1200}"
KEEP_RUNNING="${KEEP_RUNNING:-false}"
NS=sda-burst
OUT_DIR="${REPO_ROOT}/hack/out"
gate_name="$([[ "${PRE_ENQUEUE_GATE}" == "true" ]] && echo on || echo off)"
run_name="${CAPACITY_MODEL}$([[ "${CAPACITY_MODEL}" == "expanded" ]] && echo "-${SOLVER}")-gate-${gate_name}-${PODS}"
OUT="${OUT_DIR}/burst-${run_name}.md"
mkdir -p "${OUT_DIR}"

# epoch_ms TIMESTAMP converts an RFC 3339 timestamp to milliseconds.
epoch_ms() {
  date -d "$1" +%s%3N
}

# scheduler_attempts prints the scheduler's scheduling attempts so far.
scheduler_attempts() {
  curl -sk "https://127.0.0.1:${SCHEDULER_SECURE_PORT}/metrics" |
    awk '/^scheduler_schedule_attempts_total\{/ { sum += $NF } END { printf "%d\n", sum }'
}

# api_writes prints "resource/subresource verb count" for the writes the
# API server served so far to the resources the burst touches.
api_writes() {
  kubectl get --raw /metrics |
    awk '/^apiserver_request_total\{/ && /verb="(POST|PUT|PATCH|DELETE)"/ {
        match($0, /resource="[^"]*"/); r = substr($0, RSTART + 10, RLENGTH - 11)
        match($0, /subresource="[^"]*"/); sr = substr($0, RSTART + 13, RLENGTH - 14)
        match($0, /verb="[^"]*"/); v = substr($0, RSTART + 6, RLENGTH - 7)
        if (r == "pods" || r == "nodeclaims" || r == "nodes" || r == "events") { key = r (sr != "" ? "/" sr : "") " " v; sum[key] += $NF }
      }
      END { for (k in sum) printf "%s %d\n", k, sum[k] }' | sort
}

# rss_mib NAME prints the resident memory of a local component in MiB.
rss_mib() {
  local pid
  pid="$(cat "${PID_DIR}/$1.pid" 2>/dev/null)" || { echo "?"; return; }
  ps -o rss= -p "${pid}" | awk '{ printf "%.0f\n", $1 / 1024 }'
}

log "Burst ${run_name}: catalog ${PROVIDER_CONFIG}"
"${REPO_ROOT}/hack/up.sh"
"${REPO_ROOT}/hack/run-local.sh" stop
log "Clearing previous claims, nodes and pods"
kubectl delete namespace "${NS}" --ignore-not-found --wait=true --timeout=300s >/dev/null
kubectl delete nodeclaims --all --wait=true --timeout=300s >/dev/null
kubectl delete nodes -l sda.x-k8s.io/burst-existing --wait=true --timeout=120s >/dev/null
# Claims' nodes are garbage-collected after their claims.
deadline=$((SECONDS + 300))
until [[ -z "$(kubectl get nodes -l sda.x-k8s.io/pool -o name)" ]]; do
  ((SECONDS < deadline)) || die "nodes of deleted NodeClaims weren't garbage-collected"
  sleep 2
done
"${REPO_ROOT}/hack/run-local.sh" start

want="$(cd "${REPO_ROOT}" && go run ./provider/cmd/provider --config="${PROVIDER_CONFIG}" --capacity-model="${CAPACITY_MODEL}" --count-offerings)"
kind_plural="$([[ "${CAPACITY_MODEL}" == "expanded" ]] && echo offerings.expanded.sda.x-k8s.io || echo instancetypes.factorized.sda.x-k8s.io,capacitypools.factorized.sda.x-k8s.io)"
log "Waiting for ${want} published objects (${kind_plural})"
deadline=$((SECONDS + 1800))
until [[ "$(kubectl get "${kind_plural}" -l app.kubernetes.io/managed-by=sda-kwok-provider -o name | wc -l)" -ge "${want}" ]]; do
  ((SECONDS < deadline)) || die "the provider didn't publish ${want} objects"
  sleep 5
done

log "Creating ${EXISTING_NODES} full nodes"
for i in $(seq -w 1 "${EXISTING_NODES}"); do
  kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Node
metadata:
  name: burst-existing-${i}
  labels: {sda.x-k8s.io/burst-existing: "true", kubernetes.io/os: linux}
  annotations: {kwok.x-k8s.io/node: fake}
status:
  capacity: {cpu: 100m, memory: 1Gi, pods: "110"}
  allocatable: {cpu: 100m, memory: 1Gi, pods: "110"}
EOF
done
kubectl create namespace "${NS}" >/dev/null
# Let the scheduler see the catalog and the nodes before the burst.
sleep 10

attempts_before="$(scheduler_attempts)"
api_writes >"${OUT_DIR}/.writes-before"
log "Creating a Deployment of ${PODS} pods (500m CPU, 1Gi)"
kubectl apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: burst
  namespace: ${NS}
spec:
  replicas: ${PODS}
  selector:
    matchLabels: {app: burst}
  template:
    metadata:
      labels: {app: burst}
    spec:
      schedulerName: sda-scheduler
      terminationGracePeriodSeconds: 0
      containers:
      - name: pause
        image: registry.k8s.io/pause:3.10
        resources:
          requests: {cpu: 500m, memory: 1Gi}
EOF
start_ms="$(epoch_ms "$(kubectl -n "${NS}" get deployment burst -o jsonpath='{.metadata.creationTimestamp}')")"

deadline=$((SECONDS + TIMEOUT_SECONDS))
bound=0
while :; do
  bound="$(kubectl -n "${NS}" get pods -l app=burst -o jsonpath='{range .items[*]}{.spec.nodeName}{"\n"}{end}' | grep -c . || true)"
  ((bound >= PODS)) && break
  ((SECONDS < deadline)) || { log "Timed out with ${bound}/${PODS} pods bound"; break; }
  sleep 2
done

attempts_after="$(scheduler_attempts)"
api_writes >"${OUT_DIR}/.writes-after"
scheduler_rss="$(rss_mib scheduler)"
provider_rss="$(rss_mib provider)"

# since_start TIMESTAMP prints the milliseconds from the Deployment's creation
# to TIMESTAMP, or "n/a" without one.
since_start() {
  if [[ -z "$1" ]]; then
    echo "n/a"
  else
    echo $(($(epoch_ms "$1") - start_ms))
  fi
}
claim_times="$(kubectl get nodeclaims -o jsonpath='{range .items[*]}{.metadata.creationTimestamp}{"\n"}{end}' | grep . | sort || true)"
claims="$(grep -c . <<<"${claim_times}" || true)"
first_claim_ms="$(since_start "$(head -n 1 <<<"${claim_times}")")"
last_claim_ms="$(since_start "$(tail -n 1 <<<"${claim_times}")")"
last_bound="$(kubectl -n "${NS}" get pods -l app=burst \
  -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="PodScheduled")].lastTransitionTime}{"\n"}{end}' | grep . | sort | tail -n 1 || true)"
last_bound_ms="$(since_start "${last_bound}")"
types="$(kubectl get nodeclaims -o jsonpath='{range .items[*]}{.status.resolved.instanceType}{"\n"}{end}' |
  sort | uniq -c | sort -k2 -V | awk '{ printf "%s%s×%s", (NR > 1 ? ", " : ""), $1, $2 }')"
zones="$(kubectl get nodeclaims -o json |
  jq -r '.items[] | [(.spec.requirements[] | select(.key=="topology.kubernetes.io/zone") | .values | length),
    (.spec.requirements[] | select(.key=="sda.x-k8s.io/capacity-type") | .values | length)] | map(tostring) | join("x")' |
  sort | uniq -c | awk '{ printf "%s%s claims list %s zones x capacity types", (NR > 1 ? "; " : ""), $1, $2 }')"
attempts=$((attempts_after - attempts_before))

{
  echo "# Burst ${run_name}"
  echo
  echo "Catalog \`$(basename "${PROVIDER_CONFIG}")\` (${want} objects), ${EXISTING_NODES} full nodes, $(date -u +%Y-%m-%dT%H:%M:%SZ)."
  echo
  echo "| Record | Value |"
  echo "|---|---|"
  echo "| Pods bound | ${bound} / ${PODS} |"
  echo "| Deployment created → first NodeClaim | ${first_claim_ms} ms |"
  echo "| Deployment created → last NodeClaim | ${last_claim_ms} ms |"
  echo "| Deployment created → last pod bound | ${last_bound_ms} ms |"
  echo "| NodeClaims | ${claims} |"
  echo "| Resolved instance types | ${types} |"
  echo "| Zones × capacity types listed per claim | ${zones} |"
  echo "| Scheduling attempts | ${attempts} ($(awk -v a="${attempts}" -v p="${PODS}" 'BEGIN { printf "%.2f", a / p }') per pod) |"
  echo "| Scheduler RSS | ${scheduler_rss} MiB |"
  echo "| Provider RSS | ${provider_rss} MiB |"
  join -a 2 -e 0 -o 0,1.2,2.2 <(awk '{ print $1 "_" $2, $3 }' "${OUT_DIR}/.writes-before" | sort) \
    <(awk '{ print $1 "_" $2, $3 }' "${OUT_DIR}/.writes-after" | sort) |
    awk '{ d = $3 - $2; if (d > 0) { sub("_", " ", $1); printf "| API writes: %s | %d |\n", $1, d } }'
} >"${OUT}"
rm -f "${OUT_DIR}/.writes-before" "${OUT_DIR}/.writes-after"
cat "${OUT}"
log "Wrote ${OUT}"

if [[ "${KEEP_RUNNING}" != "true" ]]; then
  "${REPO_ROOT}/hack/run-local.sh" stop
fi
((bound >= PODS)) || die "only ${bound}/${PODS} pods bound"
