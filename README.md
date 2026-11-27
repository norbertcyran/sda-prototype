# Scheduler-driven autoscaling prototype

A minimal prototype of scheduler-driven autoscaling (SDA). kube-scheduler sees
potential capacity, orders nodes through `NodeClaim`s and schedules pods onto
them. A capacity provider publishes what it can provision and fulfills the
claims. The provider never simulates scheduling.

The prototype is meant to answer three questions:

1. Can kube-scheduler order capacity through a plugin, without framework
   changes, using its real Filter plugins as the only fit check?
2. Which API shape for potential capacity holds up better: one fully rendered
   object per possible node (expanded, searched with Karpenter's solver), or
   a shared catalog of instance types plus pools that own their allocatable
   (factorized)?
3. Does allocatable work as a contract, a lower bound the provider guarantees?
   What happens when the provider breaks it?

Everything runs on kind with kwok nodes; nothing talks to a cloud.

## How it works

```
pod fits no existing node, and preemption doesn't help
  → PotentialCapacity (PostFilter plugin, after DefaultPreemption)
      1. pod already planned on a claim whose node isn't ready yet → keep waiting
         (its node is ready but rejected the pod → leave the claim, plan again)
      2. the planner finds room for the pod:
         expanded:   Karpenter's solver over Offerings; an unwritten (held) or
                     written claim with room, or a new held claim
         factorized: P1's scan; a written claim with room, or a new NodeClaim
  → pod.status.nominatedNodeName = <claim name>
  → expanded: the creator writes a held claim once no pod joined it for
    150 ms (at most 1.5 s after it opened), and patches the requests of
    written claims that pods join
  → the provider picks the cheapest offering that satisfies the claim's
    requirements and covers its requests, creates a node named after the
    claim and reports what it launched
  → PreEnqueue keeps the pod out of the queue until the node is ready; then
    the plugin requeues the pod and it binds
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
- **Two capacity models behind one interface** (`planner`), so their cost
  can be compared (see below).
- **Cheapest fit per pod.** Candidates are tried in price order, and the
  first one that passes Filter is ordered (`karpenter-pure` excepted).
- **CRDs in our own API groups** (`*.sda.x-k8s.io`) for speed. Built-in types
  would come later.

## Capacity models

The provider publishes either model from the same config. `CAPACITY_MODEL`
selects one.

| | Expanded (`expanded.sda.x-k8s.io`) | Factorized (`factorized.sda.x-k8s.io`) |
|---|---|---|
| Objects | `Offering` (`off`): one per pool, instance type, zone and capacity type, named `<pool>.<type>.<zone>.<capacity type>`, fully rendered: the type's labels and capacity, the pool template's labels and taints, allocatable, weight | `InstanceType` (`fit`): hardware catalog shared by all pools: capacity, labels, and offerings (zone × capacity type → weight)<br>`CapacityPool` (`fcp`): requirements on instance type labels, zones and capacity types; template labels and taints; its status lists the allocatable of each instance type it can launch |
| Same type in two pools | One object per zone and capacity type in each pool | One catalog entry; one `status.instanceTypes` entry per pool |
| Search | `scheduler/pkg/karpentersolver`: Karpenter v1.14.1's solver mirrored and adapted to a flat list of offerings (`doc.go` lists what changed) | P1's scan over the `Catalog` of four lists (`candidates.go`) |
| Unavailability | `status.unavailable` per Offering; the solver skips it until `until` | `InstanceType.status.unavailable`, `CapacityPool.status.unavailable`; not read yet |

For the demo config (3 instance types, 5 pools), expanded publishes 18
Offerings and factorized 8 objects. `provider/config/burst.yaml` (22 sizes,
4 zones, 2 capacity types, 10 pools) is 1,760 Offerings;
`burst-10xbroad.yaml` (968 types) is 77,440. The expanded publisher writes
with 16 workers and 200 requests per second (`--kube-api-qps`,
`--kube-api-burst`).

### Solvers of the expanded model

| | `karpenter-pure` | `karpenter-verified` (default) |
|---|---|---|
| Requirements | Node selector, the first required term, the heaviest preferred term (relaxed if nothing fits) | Strict; every alternative required term |
| Pools | The first in name order that fits | All; the cheapest offering Filter accepts |
| Filter | Never | On the offering the provider will launch, also when a pod joins |
| DaemonSet overhead in the requests | Smallest over the survivors, as Karpenter | Largest, so any survivor has room |
| Rules between pods | Refused: "pod-to-pod rules need the topology port" | Through Filter, with the claim's nominated pods only |

A claim narrows while it is held, as in Karpenter. Once written, its
requirements are immutable, so a pod joins only if it keeps every offering
that has room; the creator then raises the requests with a merge patch. If
the provider launched for an older generation and the node has no room for
the late joiners, they leave, newest first, and the requests are lowered.

### Plugin arguments

| Argument | Default | `hack/run-local.sh` variable |
|---|---|---|
| `capacityModel` | `expanded` | `CAPACITY_MODEL` |
| `solver` | `karpenter-verified` | `SOLVER` |
| `preEnqueueGate` | `true` (both models) | `PRE_ENQUEUE_GATE` |
| `holdIdle`, `holdMax` | `150ms`, `1.5s`; both zero write at once | `HOLD_IDLE`, `HOLD_MAX` |
| `memo` | `false`: run the label test once per distinct label set within a check | `MEMO` |

## Limitations

The prototype covers the happy path and a few edge cases. Known gaps, roughly
by impact:

- **No index.** The factorized scan expands every candidate per pod; the
  expanded solver walks every offering of every claim and pool. P6's
  benchmarks measure what that costs.
- **Factorized keeps P1's behaviour:** claims pin one value per key, are
  written inside the scheduling cycle, and packing onto one doesn't raise its
  requests.
- **`karpenter-verified` verifies one offering per claim**, the one the
  provider launches first; Karpenter's topology code (spread, pod affinity
  across unlaunched claims) isn't ported.
- **Allocatable is static.** It comes from the provider config, with no
  learning from real nodes and no violation detection. If every node falls
  short, each retry orders another node of the same type without bound (S6).
- **Packing is per pod, in queue order.** That favors small nodes, and there's
  no batching or re-packing of pending claims.
- **New capacity doesn't requeue pending pods.** A pool or instance type that
  appears after a pod was found unschedulable is seen only on the pod's next
  retry.
- **Some plugins see potential nodes only partially.** Plugins that
  precompute state over existing nodes (topology spread, inter-pod affinity)
  handle virtual nodes on a best-effort basis. Volume attach limits aren't
  modeled, and pods with resource claims (DRA) are rejected.
- **Held claims are lost on a scheduler restart**; their pods plan again.
  Written claims are rebuilt from the API.
- **Not modeled at all:** stock-outs (nothing writes `unavailable`), pool priorities, NAP-style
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
| `api/expanded/v1alpha1` | Expanded capacity model (`Offering`) |
| `api/factorized/v1alpha1` | Factorized capacity model |
| `pkg/client` | Generated clientset, listers and informers (`make generate`) |
| `config/crd` | Generated CRDs |
| `scheduler/` | kube-scheduler v1.37 with the `PotentialCapacity` PostFilter and PreEnqueue plugin |
| `scheduler/pkg/karpentersolver` | Karpenter's solver, mirrored and adapted to Offerings |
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
kubectl get off           # expanded model
kubectl get fit,fcp       # factorized model: catalog, pools
kubectl get nodeclaims,nodes
kubectl -n sda-demo get pods -o wide
```

Set `SDA_OFFLINE=1` to build from the local Go module cache without network access.

## Benchmarks

In process (P6), skipped unless `SDA_BENCH=1`; `SDA_BENCH_MAX_GIB` (default
16) skips catalogs whose estimated memory is larger:

```sh
SDA_BENCH=1 go test -run 'TestBench' -v -timeout 2h ./scheduler/pkg/potentialcapacity/
```

`TestBenchFootprint` (objects, JSON, decoded heap), `TestBenchCatalog` (the
solver's catalog: build, one Offering event, one DaemonSet event),
`TestBenchSearch` (the 17 test pods under `karpenter-pure`,
`karpenter-verified` with and without `memo`, and P1's scan) and
`TestBenchBurst` (4, 30 and 2,000 pods). `TestKarpenterVerifiedCostsWhatScanFinds`
runs by default: on random catalogs, with the real Filter plugins,
`karpenter-verified` orders a node at the scan's price.

On kind + kwok, `hack/burst.sh` runs a Deployment of `PODS` (default 2,000)
pods of 500m CPU and 1Gi against `CATALOG` (default
`provider/config/burst.yaml`) with 10 full nodes, and writes the time to the
first and last NodeClaim and the last bound pod, the claims and their types,
scheduling attempts per pod, process memory and API writes to
`hack/out/burst-<model>-<solver>-gate-<on|off>-<pods>.md`:

```sh
SOLVER=karpenter-verified PRE_ENQUEUE_GATE=true hack/burst.sh
SOLVER=karpenter-pure PRE_ENQUEUE_GATE=false PODS=30 hack/burst.sh
```

## Scenarios (`hack/demo.sh`)

They run under `CAPACITY_MODEL=factorized` and `CAPACITY_MODEL=expanded`
(`SOLVER=karpenter-verified` or `karpenter-pure`, set for `hack/run-local.sh`).
Instance types are checked as the provider resolved them: an expanded claim
lists every type that still fits its pods.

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
