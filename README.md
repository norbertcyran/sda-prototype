# Scheduler-driven autoscaling prototype

A minimal prototype of scheduler-driven autoscaling (SDA). kube-scheduler sees
potential capacity, orders nodes through `NodeClaim`s and schedules pods onto
them. A capacity provider publishes what it can provision and fulfills the
claims. The provider never simulates scheduling.

The prototype is meant to answer three questions:

1. Can kube-scheduler order capacity through a plugin, without framework
   changes, using its real Filter plugins as the only fit check?
2. Which API shape for potential capacity holds up better: one fully rendered
   object per pool and instance type (expanded), or a shared catalog with
   pools and shared allocatable profiles (factorized)?
3. Does allocatable work as a contract, a lower bound the provider guarantees?
   What happens when the provider breaks it?

Everything runs on kind with kwok nodes; nothing talks to a cloud.

## How it works

```
pod fits no existing node, and preemption doesn't help
  → PotentialCapacity (PostFilter plugin, after DefaultPreemption)
      1. pod already nominated to a claim whose node isn't ready yet → keep waiting
      2. an in-flight claim has room for the pod → nominate the pod to it
      3. otherwise create a NodeClaim for the cheapest potential node the pod fits
  → pod.status.nominatedNodeName = <claim name>
  → the provider creates a node named after the claim
  → once the node is ready, the plugin requeues the pod and it binds
```

## Design decisions

- **The scheduler decides, the provider supplies facts.** The scheduler owns
  placement and the cost choice. The provider owns the catalog, prices,
  allocatable and actuation. This removes the second scheduling simulation
  that autoscalers run today.
- **Fit is checked by the real Filter plugins** against a virtual node: the
  node a candidate would produce, including the pods of the DaemonSets that
  would run on it (decided by the DaemonSet controller's own predicate). Any
  Filter plugin, custom ones included, applies to potential capacity.
- **A PostFilter plugin that runs after DefaultPreemption.** No framework
  changes are needed, and preemption is tried first, as with Cluster
  Autoscaler today. The cost is that potential nodes never compete with
  existing nodes in Filter and Score.
- **One NodeClaim is one node, and a pod's `nominatedNodeName` is the claim
  name.** The scheduler's nominator then packs later pods onto in-flight
  claims and binds them once the node exists. Both survive a scheduler
  restart, because nominations and claims are persisted.
- **Allocatable is a lower bound the provider guarantees.** The provider
  renders what it advertises and the nodes it creates from the same config,
  so the two can't drift apart. Scenario S6 breaks this on purpose.
- **Two capacity models behind one interface** (`CandidateSource`), so they
  can be compared with identical scheduler code (see below).
- **Cheapest fit per pod.** Candidates are tried in price order, and the
  first one that passes Filter is ordered.
- **CRDs in our own API groups** (`*.sda.x-k8s.io`) for speed. Built-in types
  would come later.

## Capacity models

The provider publishes either model from the same config, and both give the
scheduler the same candidates (`TestModelsAreEquivalent` compares them field
by field). `CAPACITY_MODEL` selects one.

| | Expanded (`expanded.sda.x-k8s.io`) | Factorized (`factorized.sda.x-k8s.io`) |
|---|---|---|
| Objects | `InstanceType` (`eit`): one per pool and instance type, fully rendered: labels, taints, capacity, allocatable, and offerings (zone × capacity type → price) | `InstanceType` (`fit`): hardware catalog shared by all pools<br>`CapacityPool` (`fcp`): instance type selector, zones, capacity types, labels, taints, price modifiers; its status names the pool's `ShapeProfile`<br>`ShapeProfile` (`fsp`): allocatable per instance type for one node configuration |
| Same type in two pools | Two objects | One catalog entry; one shared profile if the pools' node configuration matches |
| Price | Published per offering | Base price × the pool's matching modifiers |

A `ShapeProfile` is named after a hash of the pool's node configuration: every
pool setting that can affect allocatable, which in the kwok provider is only
`reserved`. The provider writes a profile before the pools that reference it.
The scheduler skips a pool whose profile is missing rather than guess.

For the demo config (3 instance types, 5 pools), expanded publishes 12 objects
(7.8 KB) and factorized 10 (4.8 KB). Each additional pool adds one object per
instance type to the expanded model, but a single `CapacityPool` to the
factorized one.

## Limitations

The prototype covers the happy path and a few edge cases. Known gaps, roughly
by impact:

- **No candidate index or pruning.** Every PostFilter call expands all
  combinations of pool, instance type, zone and capacity type, copies them
  and sorts them. Cheapest-first order and early exit keep Filter calls low,
  but at NAP scale (about 1,000 instance types, many pools) the expansion
  alone would dominate scheduling latency.
- **Every choice in a NodeClaim is pinned:** pool, instance type, zone and
  capacity type. The provider can't pick another zone or a fallback type,
  e.g. to avoid a stockout. The design leaves those open; it was cut because
  availability isn't modeled yet. In the final form, `NodeClaim` will use
  selectors in order to allow the provider to pick the best instance type and zone.
- **Allocatable is static.** It comes from the provider config, with no
  learning from real nodes and no violation detection. If every node falls
  short, each retry orders another node of the same type without bound (S6).
- **Packing is per pod, in queue order.** That favors small nodes, and there's
  no batching or re-packing of pending claims.
- **Scheduling-path cost isn't optimized.** Pods waiting for a claim are
  retried on cluster events, and claims are created synchronously inside the
  scheduling cycle.
- **New capacity doesn't requeue pending pods.** A pool or instance type that
  appears after a pod was found unschedulable is seen only on the pod's next
  retry.
- **Some plugins see potential nodes only partially.** Plugins that
  precompute state over existing nodes (topology spread, inter-pod affinity)
  handle virtual nodes on a best-effort basis. Volume attach limits aren't
  modeled, and pods with resource claims (DRA) are rejected.
- **Not modeled at all:** availability and stockouts, priorities, NAP-style
  generative pools, config variants, CapacityQuota, CapacityBuffer,
  scale-down, and claim cancellation. Only one scheduler instance is
  supported.

## Next steps

- An informer-driven candidate index with pruning by pod requirements, plus
  open zones in NodeClaims. Both are prerequisites for NAP scale.
- Closing the allocatable loop: record what the scheduler planned with on the
  NodeClaim, and let the provider detect shortfalls and lower what it
  advertises.
- A scale comparison of the two models on a NAP-sized synthetic catalog:
  object count and bytes, writes and watch events per change, and PostFilter
  latency.
- Availability and priority tiers, the main sources of churn that comparison
  should include.

## Layout

| Path | What |
|---|---|
| `api/sda/v1alpha1` | `NodeClaim` (shared by all capacity models) and well-known labels |
| `api/expanded/v1alpha1` | Expanded capacity model |
| `api/factorized/v1alpha1` | Factorized capacity model |
| `pkg/client` | Generated clientset, listers and informers (`make generate`) |
| `config/crd` | Generated CRDs |
| `scheduler/` | kube-scheduler v1.37 with the `PotentialCapacity` PostFilter plugin |
| `provider/` | kwok provider: publishes capacity from `provider/config/demo.yaml` and turns claims into kwok nodes |
| `hack/` | Codegen, local cluster, local processes, demo scenarios |

## Running

Needs Go, Docker, kind, kubectl and kwok (`go install sigs.k8s.io/kwok/cmd/kwok@v0.7.0`).

```sh
make up      # kind cluster (k8s v1.37) + CRDs; kubeconfig in .dev/kubeconfig
make run     # build and start kwok, the provider and the scheduler locally
make demo    # run the scenarios below with checks
make down    # stop everything and delete the cluster
```

`CAPACITY_MODEL` (default `expanded`) selects the model for both the scheduler
and the provider:

```sh
CAPACITY_MODEL=factorized make run                   # or, if already running:
CAPACITY_MODEL=factorized hack/run-local.sh restart
```

After a switch, the other model's objects stay in the cluster, unused. Logs
are in `.dev/logs`. To look around:

```sh
export KUBECONFIG=$PWD/.dev/kubeconfig
kubectl get eit           # expanded model
kubectl get fit,fcp,fsp   # factorized model: catalog, pools, shape profiles
kubectl get nodeclaims,nodes
kubectl -n sda-demo get pods -o wide
```

Set `SDA_OFFLINE=1` to build from the local Go module cache without network access.

## Scenarios (`hack/demo.sh`)

All of them pass with either capacity model.

| | Scenario | Expected |
|---|---|---|
| S1/S2 | A 3 CPU pod, no node fits; types with 2/4/8 CPUs; the cheaper `batch` pool is tainted | One claim for `general`/`s-4`; the node is named after the claim; the pod runs on it |
| S3 | A 500m pod while S1's node has room | Lands on the existing node, no new claim |
| S4 | Three 500m pods created back to back | All packed onto one in-flight `s-2` claim |
| S7 | S1 plus a DaemonSet requesting 1 CPU | Claim for `s-8`; the DaemonSet pod runs next to the pod |
| S5 | A 13Gi pod selecting pool `cfg-a` and one selecting `cfg-b`; both offer `s-4` (16Gi) and `s-8`, but `cfg-b` reserves 4Gi of memory instead of 512Mi | `cfg-a` gets `s-4`; `cfg-b` gets `s-8`, because its `s-4` has only 12Gi allocatable; each node's allocatable equals what was advertised |
| S6 | A 14Gi pod in pool `underdeliver`, which advertises `s-4` with 15.5Gi allocatable memory but gives its first node 2Gi less | The first node is too small; once it's ready, the pod gets a second `s-4` claim and runs there |

The scenario pools (`cfg-a`, `cfg-b`, `underdeliver`) are tainted
`scenario=<name>:NoSchedule`, so only their scenario's pods use them.

For S6, `underDeliver` in the provider config breaks the allocatable contract
on purpose. The provider keeps advertising the full allocatable but gives a
pool's first nodes less (`nodes: 0` means every node). The scheduler recovers
when only some nodes are short. When every node is short, it keeps ordering
nodes that are too small (see Limitations).
