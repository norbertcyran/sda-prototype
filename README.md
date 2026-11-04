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
| `api/factorized/v1alpha1` | Factorized capacity model: shared `InstanceType` catalog, `CapacityPool`s, `ShapeProfile`s |
| `pkg/client` | Generated clientset, listers and informers (`make generate`) |
| `config/crd` | Generated CRDs |
| `scheduler/` | kube-scheduler v1.37 with the `PotentialCapacity` PostFilter plugin |
| `provider/` | kwok provider: publishes capacity from `provider/config/demo.yaml`, turns claims into kwok nodes |
| `hack/` | Codegen, local cluster, local processes, demo scenarios |

## Capacity models

The scheduler only sees potential capacity through the `CandidateSource`
interface (`scheduler/pkg/potentialcapacity/candidates.go`): a list of
candidates, each a pool, instance type, zone and capacity type with the labels,
taints, capacity, allocatable and price of the node it would produce. Two
capacity models implement it. The provider publishes either one from the same
config, and the rest of the plugin doesn't know which one runs.

| | Expanded (`expanded.sda.x-k8s.io`) | Factorized (`factorized.sda.x-k8s.io`) |
|---|---|---|
| Objects | `InstanceType` (`eit`): one per (pool, instance type), fully rendered: labels, taints, capacity, allocatable, and offerings (zone × capacity type → price) | `InstanceType` (`fit`): hardware catalog shared by all pools: capacity, hardware labels, base price<br>`CapacityPool` (`fcp`): instance type selector, allowed zones and capacity types, template labels and taints, price modifiers, and in its status the `ShapeProfile` it uses<br>`ShapeProfile` (`fsp`): allocatable per instance type under one node configuration |
| Same type in two pools | Two objects | One catalog entry; one profile if the pools' node configuration is the same |
| Price | Published per offering | Base price × the pool's matching modifiers (spot × 0.3 in the demo), computed by the scheduler |
| Scheduler side | Every offering is a candidate | Joins each pool with the catalog entries its selector matches, their allocatable from the pool's profile, and every allowed zone × capacity type |

A `ShapeProfile` is named after a hash of a pool's node configuration. In the
kwok provider that's every pool field except the ones known not to affect
allocatable (name, instance types, zones, capacity types, labels, taints,
provisioning delay), which today leaves `reserved`. Pools that reserve the same
resources share a profile. The provider writes profiles before the pools that
reference them, and the scheduler skips a pool whose profile doesn't exist (yet)
instead of guessing its allocatable.

Objects published for `provider/config/demo.yaml` (3 instance types; `general`
offers all of them in 2 zones on-demand, `batch` in 1 zone on-demand or spot;
both reserve the same resources):

| Model | Objects | Grows with |
|---|---|---|
| Expanded | 6 `InstanceType`s, 2 offerings each | instance types per pool, summed over pools; each lists zones × capacity types |
| Factorized | 3 `InstanceType`s + 2 `CapacityPool`s + 1 `ShapeProfile` = 6 | instance types + pools + distinct node configurations |

Both give the same 12 candidates; `TestModelsAreEquivalent` compares them field
by field. At this size the counts tie. Each further pool adds an object per
instance type to the expanded model but a single `CapacityPool` to the
factorized one (plus a profile if its node configuration is new), and a price
change rewrites every affected offering instead of one base price or modifier.

## Running

Needs Go, Docker, kind, kubectl and kwok (`go install sigs.k8s.io/kwok/cmd/kwok@v0.7.0`).

```sh
make up      # kind cluster (k8s v1.37) + CRDs; kubeconfig in .dev/kubeconfig
make run     # build and start kwok, the provider and the scheduler locally
make demo    # run the scenarios below with checks
make down    # stop everything and delete the cluster
```

`CAPACITY_MODEL` selects the capacity model for both the scheduler (the
`capacityModel` plugin argument) and the provider (`--capacity-model`). The
default is `expanded`:

```sh
CAPACITY_MODEL=factorized make run                   # or, if already running:
CAPACITY_MODEL=factorized hack/run-local.sh restart
```

After a switch, the other model's objects stay in the cluster; nothing reads them.

Logs are in `.dev/logs`. To look around:

```sh
export KUBECONFIG=$PWD/.dev/kubeconfig
kubectl get eit           # expanded: instancetypes.expanded.sda.x-k8s.io
kubectl get fit,fcp,fsp   # factorized: catalog, pools, shape profiles
kubectl get nodeclaims,nodes
kubectl -n sda-demo get pods -o wide
```

Set `SDA_OFFLINE=1` to build from the local Go module cache without network access.

## Scenarios (`hack/demo.sh`)

They pass with either capacity model.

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
