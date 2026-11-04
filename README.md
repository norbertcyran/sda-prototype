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
provisioning delay, and `underDeliver`, which simulates a broken contract and
must not show in what's advertised), which today leaves `reserved`. Pools that
reserve the same resources share a profile. The provider writes profiles before
the pools that reference them, and the scheduler skips a pool whose profile
doesn't exist (yet) instead of guessing its allocatable.

Objects published for `provider/config/demo.yaml` (3 instance types, 5 pools;
all pools but `cfg-b` reserve the same resources), measured on the demo cluster
(JSON size without server-set metadata):

| Model | Objects | Size | Grows with |
|---|---|---|---|
| Expanded | 12 `InstanceType`s with 18 offerings in total | 7.8 KB | instance types per pool, summed over pools; each lists zones × capacity types |
| Factorized | 3 `InstanceType`s + 5 `CapacityPool`s + 2 `ShapeProfile`s = 10 | 4.8 KB | instance types + pools + distinct node configurations |

Both give the same 18 candidates; `TestModelsAreEquivalent` compares them field
by field. Each further pool adds an object per instance type to the expanded
model but a single `CapacityPool` to the factorized one (plus a profile if its
node configuration is new), and a price change rewrites every affected offering
instead of one base price or modifier.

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
| S5 | A 13Gi pod selecting pool `cfg-a` and one selecting `cfg-b`; both pools offer `s-4` (16Gi) and `s-8`, but `cfg-b` reserves 4Gi of memory instead of 512Mi | `cfg-a` gets `s-4`; `cfg-b` gets `s-8`, because its `s-4` has only 12Gi allocatable; each node's allocatable equals what was advertised |
| S6 | A 14Gi pod in pool `underdeliver`, which advertises `s-4` with 15.5Gi allocatable memory but gives its first node 2Gi less | The first claim's node is too small; once it's ready, the pod gets a second `s-4` claim and runs there |

The scenario pools (`cfg-a`, `cfg-b`, `underdeliver`) are tainted
`scenario=<name>:NoSchedule`, so only their scenario's pods use them.

### When the provider under-delivers (S6)

The advertised allocatable is a contract: a lower bound for every node the
provider creates. The scheduler trusts it; only the real node can show it was
wrong. `underDeliver` in the provider config breaks the contract on purpose:

```yaml
underDeliver: {resources: {memory: 2Gi}, nodes: 1}   # nodes: 0 means every node
```

The publisher keeps advertising the full allocatable, while the actuator
subtracts `resources` from the allocatable of the pool's first `nodes` nodes.
It counts the claim-owned nodes the pool has when it creates one, which keeps
it stateless: the count survives provider restarts and starts over when the
demo deletes the claims.

The scheduler already recovers from a node that turns out too small: once a
claim's node is ready, the pods nominated to it are activated, and a pod that
doesn't fit falls through to ordering a new node. The small node stays, unused.

With `nodes: 0` this doesn't converge. The scheduler still trusts the
advertised allocatable, so every retry orders another node of the same type,
which is too small again: one pod adds a node per provisioning round trip,
without bound. With the demo's 5s provisioning delay, the S6 pod ordered 10
nodes in under a minute (a manual run;
`TestPostFilterReordersUnderDeliveredTypeWithoutBound` pins the behavior
down). That's why the design calls for violation detection and learning in
the provider: compare each new node with the bound it advertised and lower the
bound when a node falls short, so the next claim is for a type that really
fits. Neither is implemented yet.

## Not in this milestone

Availability and stockouts, priorities, fallback instance types, open zones,
config variants, NAP-style generative pools, violation detection and learned
allocatable bounds (see S6), CapacityQuota, CapacityBuffer, DRA (pods with
resource claims are rejected with a clear message).
