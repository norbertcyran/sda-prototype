# Scheduler-driven autoscaling prototype

A minimal prototype of scheduler-driven autoscaling (SDA). kube-scheduler sees
potential capacity, orders nodes through `NodeClaim`s and schedules pods onto
them. A capacity provider publishes what it can provision and fulfills the
claims. The provider never simulates scheduling.

The prototype is meant to answer three questions:

1. Can kube-scheduler order capacity through a plugin, without framework
   changes, using its real Filter plugins as the only fit check?
2. Which API shape for potential capacity holds up better: one fully rendered
   object per pool and instance type (expanded), or a shared catalog of
   instance types plus pools that own their allocatable (factorized)?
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
  → the provider picks an offering that satisfies the claim's requirements,
    creates a node named after the claim and reports what it launched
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
- **A NodeClaim states requirements and a sizing contract.** `spec`: the
  pool, `resources.requests` (the pod's requests plus the DaemonSet pods that
  will run next to it), `requirements` on instance type, zone and capacity
  type (a key may list several values), and the pool template's labels and
  taints. `status`: phase (`Pending`, `Launched`, `Ready`, `Failed`), the
  offering the provider chose (`resolved`), the allocatable it guarantees,
  `observedGeneration`, node name and provider ID. The claim is `Ready` only
  once its node is `Ready` and the node's allocatable covers the requests.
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
| Objects | `InstanceType` (`eit`): one per pool and instance type, fully rendered: the type's labels and capacity, the pool template's labels and taints (kept apart), allocatable, and offerings (zone × capacity type → weight) | `InstanceType` (`fit`): hardware catalog shared by all pools: capacity, labels, and offerings (zone × capacity type → weight)<br>`CapacityPool` (`fcp`): requirements on instance type labels, zones and capacity types; template labels and taints; its status lists the allocatable of each instance type it can launch |
| Same type in two pools | Two objects | One catalog entry; one `status.instanceTypes` entry per pool |
| Price | Published per offering, copied into every pool's object | Published once per offering of the catalog entry |
| Unavailability | `status.unavailable` per offering | `InstanceType.status.unavailable` per offering, `CapacityPool.status.unavailable` by requirements |

A pool offers an instance type only when the type is in the catalog, the
pool's requirements select it, and the pool's status lists its allocatable.
Narrowing the requirements therefore takes effect at once; widening them, once
the provider publishes the allocatable of the new types. Nobody writes
`unavailable` yet, and the scheduler doesn't read it yet.

The scheduler folds either model into the same four lists (instance types,
places, offerings, pools; `Catalog` in `candidates.go`), which is what the
index will work on. For the expanded model that only works because copies
agree: a type and place must cost the same in every pool, and each object's
offerings must be its type's offerings at the places its pool allows. The
expanded source reports objects that break this instead of guessing.

For the demo config (3 instance types, 5 pools), expanded publishes 12 objects
and factorized 8. Each additional pool adds one object per instance type to
the expanded model, but a single `CapacityPool` to the factorized one.

## Limitations

The prototype covers the happy path and a few edge cases. Known gaps, roughly
by impact:

- **No candidate index or pruning.** Every PostFilter call expands all
  combinations of pool, instance type, zone and capacity type, copies them
  and sorts them. Cheapest-first order and early exit keep Filter calls low,
  but at NAP scale (about 1,000 instance types, many pools) the expansion
  alone would dominate scheduling latency.
- **The scheduler pins every choice in a NodeClaim.** The API lets
  requirements list several zones or instance types, and the provider picks
  the cheapest offering that satisfies them, but the scheduler still writes
  one value per key, and packs pods only onto claims that pin one or were
  resolved.
- **Packing onto an in-flight claim doesn't raise its requests.** The claim
  asks for room for the pod it was created for (and DaemonSets) only.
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
- **Not modeled at all:** availability and stockouts (the API fields exist), priorities, NAP-style
  generative pools, config variants, CapacityQuota, CapacityBuffer,
  scale-down, and claim cancellation. Only one scheduler instance is
  supported.

## Next steps

- The simple index over the four lists, plus the scheduler leaving zones
  open in NodeClaims. Both are prerequisites for NAP scale.
- Closing the allocatable loop: the NodeClaim now records what the scheduler
  planned with; let the provider detect shortfalls and lower what it
  advertises.
- A scale comparison of the two models on a NAP-sized synthetic catalog:
  object count and bytes, writes and watch events per change, and PostFilter
  latency.
- Availability and priority tiers, the main sources of churn that comparison
  should include.

## Layout

| Path | What |
|---|---|
| `api/sda/v1alpha1` | `NodeClaim` (shared by all capacity models), well-known labels, requirement helpers |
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
kubectl get fit,fcp       # factorized model: catalog, pools
kubectl get nodeclaims,nodes
kubectl -n sda-demo get pods -o wide
```

Set `SDA_OFFLINE=1` to build from the local Go module cache without network access.

## Scenarios (`hack/demo.sh`)

All of them pass with either capacity model.

| | Scenario | Expected |
|---|---|---|
| S1/S2 | A 3 CPU pod, no node fits; types with 2/4/8 CPUs; the cheaper `batch` pool is tainted | One claim for `general`/`s-4`, requesting what the pod and the DaemonSet pods on its node request; the node is named after the claim; the pod runs on it; the claim turns `Ready` with the resolved offering and the advertised allocatable |
| S3 | A 500m pod while S1's node has room | Lands on the existing node, no new claim |
| S4 | Three 500m pods created back to back | All packed onto one in-flight `s-2` claim |
| S7 | S1 plus a DaemonSet requesting 1 CPU | Claim for `s-8`, its requests including the DaemonSet pod; the DaemonSet pod runs next to the pod |
| S5 | A 13Gi pod selecting pool `cfg-a` and one selecting `cfg-b`; both offer `s-4` (16Gi) and `s-8`, but `cfg-b` reserves 4Gi of memory instead of 512Mi | `cfg-a` gets `s-4`; `cfg-b` gets `s-8`, because its `s-4` has only 12Gi allocatable; each node's allocatable equals what was advertised |
| S6 | A 14Gi pod in pool `underdeliver`, which advertises `s-4` with 15.5Gi allocatable memory but gives its first node 2Gi less | The first node is too small, so its claim stays `Launched`; once the node is ready, the pod gets a second `s-4` claim and runs there |

The scenario pools (`cfg-a`, `cfg-b`, `underdeliver`) are tainted
`scenario=<name>:NoSchedule`, so only their scenario's pods use them.

For S6, `underDeliver` in the provider config breaks the allocatable contract
on purpose. The provider keeps advertising the full allocatable but gives a
pool's first nodes less (`nodes: 0` means every node). The scheduler recovers
when only some nodes are short. When every node is short, it keeps ordering
nodes that are too small (see Limitations).
