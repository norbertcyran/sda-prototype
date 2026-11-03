# Scheduler-driven autoscaling prototype

A minimal prototype of scheduler-driven autoscaling (SDA): kube-scheduler sees
potential capacity, orders nodes through `NodeClaim`s and schedules pods onto
them; a capacity provider fulfills the claims.

```
pod doesn't fit any node
  → PotentialCapacity (PostFilter, after DefaultPreemption)
      1. pod already nominated to a claim whose node isn't ready yet → keep waiting
      2. an in-flight claim has room → nominate the pod to it
      3. otherwise create a NodeClaim for the cheapest potential node the pod fits
  → pod.status.nominatedNodeName = <claim name>
  → provider creates a kwok Node named after the claim
  → pod binds to it
```

Every candidate is checked by running the real Filter plugins against a virtual
node: the node the candidate would produce, including the pods of the
DaemonSets that would run on it.

## Layout

| Path | What |
|---|---|
| `api/sda/v1alpha1` | `NodeClaim` (shared by all capacity models) and well-known labels |
| `api/expanded/v1alpha1` | Expanded capacity model: one `InstanceType` per (pool, instance type) |
| `pkg/client` | Generated clientset, listers and informers (`make generate`) |
| `config/crd` | Generated CRDs |
| `scheduler/` | kube-scheduler v1.37 with the `PotentialCapacity` PostFilter plugin |
| `provider/` | kwok provider: publishes capacity from `provider/config/demo.yaml`, turns claims into kwok nodes |
| `hack/` | Codegen, local cluster, local processes, demo scenarios |

The scheduler only sees potential capacity through the `CandidateSource`
interface (`scheduler/pkg/potentialcapacity/candidates.go`), so other capacity
models can be added without touching the rest of the plugin.

## Running

Needs Go, Docker, kind, kubectl and kwok (`go install sigs.k8s.io/kwok/cmd/kwok@v0.7.0`).

```sh
make up      # kind cluster (k8s v1.37) + CRDs; kubeconfig in .dev/kubeconfig
make run     # build and start kwok, the provider and the scheduler locally
make demo    # run the scenarios below with checks
make down    # stop everything and delete the cluster
```

Logs are in `.dev/logs`. To look around:

```sh
export KUBECONFIG=$PWD/.dev/kubeconfig
kubectl get instancetypes.expanded.sda.x-k8s.io
kubectl get nodeclaims,nodes
kubectl -n sda-demo get pods -o wide
```

Set `SDA_OFFLINE=1` to build from the local Go module cache without network access.

## Scenarios (`hack/demo.sh`)

| | Scenario | Expected |
|---|---|---|
| S1/S2 | A 3 CPU pod, no node fits; types with 2/4/8 CPUs; the cheaper `batch` pool is tainted | One claim for `general`/`s-4`; the node is named after the claim; the pod runs on it |
| S3 | A 500m pod while S1's node has room | Lands on the existing node, no new claim |
| S4 | Three 500m pods created back to back | All packed onto one in-flight `s-2` claim |
| S7 | S1 plus a DaemonSet requesting 1 CPU | Claim for `s-8`; the DaemonSet pod runs next to the pod |

## Not in this milestone

Availability and stockouts, priorities, fallback instance types, open zones,
config variants, NAP-style generative pools, learned allocatable bounds,
CapacityQuota, CapacityBuffer, DRA (pods with resource claims are rejected
with a clear message).
