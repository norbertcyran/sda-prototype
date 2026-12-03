> [!CAUTION]
> This is an early version of the prototype. It's entirely vibecoded and is now
> undergoing human verification. Proceed with caution until it's unsloppified.

# Scheduler-Driven Autoscaling Prototype

A minimal prototype of **Scheduler-Driven Autoscaling (SDA)**. Today, Kubernetes node autoscalers (such as Cluster Autoscaler and Karpenter) run outside `kube-scheduler` and maintain their own scheduling simulators to decide which nodes to launch. In SDA, `kube-scheduler` itself sees potential capacity, orders nodes through `NodeClaim`s, and schedules Pods onto them using its real `Filter` plugins. A capacity provider publishes what it can provision and fulfills the claims—and **never simulates scheduling**.

The prototype is built to answer three questions:

1. Can `kube-scheduler` order capacity through a plugin, without framework changes, using its real `Filter` plugins as the only fit check?
2. Which API shape for potential capacity holds up better at scale: one fully rendered object per possible node (`expanded`, searched with a mirrored Karpenter solver), or a shared catalog of instance types plus pools that own their allocatable (`factorized`)?
3. Does `allocatable` work as a contract—a lower bound the provider guarantees—and what happens when the provider breaks it?

Everything runs locally on `kind` with `kwok` fake nodes; nothing talks to a cloud.

## Documentation

- **[API Overview](docs/0001-api.md)** — Why SDA exists, the `allocatable` lower-bound contract, `NodeClaim` lifecycle and fields, `expanded` (`Offering`) vs. `factorized` (`InstanceType` + `CapacityPool`) YAML and trade-offs, and explicit non-goals.
- **[Scheduler Implementation](docs/0002-scheduler.md)** — `PostFilter` and `PreEnqueue` integration, cycle-snapshot readiness, DaemonSet overhead, held claims and async creation, the three planning modes (`factorized` scan, `karpenter-pure`, `karpenter-verified`), and next-step indexing/packing designs on branch `design-experiments`.
- **[Provider Implementation](docs/0003-provider.md)** — Dual-model publisher, `NodeClaim` actuator lifecycle, offering resolution, `kwok` node creation, and `underDeliver` contract-violation testing.
- **[Benchmarks & Reproduction Guide](docs/0004-benchmarks.md)** — Verified footprint, search, in-process burst, and live `kind` + `kwok` burst tables, design-study baselines on branch `design-experiments`, and exact copy-paste reproduction commands.

## How It Works

```mermaid
flowchart TD
  U["Pod fits no existing Node"] --> PF["PostFilter: PotentialCapacity"]
  PF --> W{"Already on a claim?"}
  W -->|"yes, Node not ready"| WAIT["Keep waiting"]
  W -->|"yes, Node rejected it"| REL["Release the Pod"]
  W -->|"no"| PLAN["Join or open a claim"]
  REL --> PLAN
  PLAN --> NOM["Nominate the claim's name"]
  NOM --> CRE["Write the NodeClaim"]
  CRE --> ACT["Provider creates the Node"]
  ACT --> PE["Node Ready: Pod binds"]
```

1. A Pod fits no existing Node and `DefaultPreemption` cannot help, so `PostFilter` reaches the `PotentialCapacity` plugin.
2. If the Pod is already planned on a claim whose Node is not ready, it is nominated to the same claim again and keeps waiting. If that Node is `Ready` but `Filter` rejected it, the Pod is released from the claim and planned again.
3. The planner finds room on an in-flight claim or opens a new claim, and `pod.status.nominatedNodeName` is set to the claim's name.
4. The `NodeClaim` is written. In the `expanded` model this is asynchronous: a new claim is held in memory until no Pod has joined it for 150 ms, at most 1.5 s, and Pods that join later are patched in.
5. The provider picks the cheapest matching offering and creates a `Node` with the claim's name.
6. `PreEnqueue` keeps the Pod out of the active queue until the Node is `Ready`; then the Pod is woken and binds.

## Key Design Decisions

- **The scheduler decides, the provider supplies facts.** The scheduler owns placement and cost choice; the provider owns the catalog, prices, `allocatable`, and actuation. This removes the second scheduling simulation that external autoscalers run today.
- **Fit is checked by real `kube-scheduler` `Filter` plugins** against a virtual `Node` that includes the DaemonSet Pods that would run on it (computed with the DaemonSet controller's own predicate). Any `Filter` plugin—custom plugins included—applies automatically to potential capacity.
- **A `PostFilter` plugin ordered after `DefaultPreemption`, paired with a `PreEnqueue` gate.** No framework changes are needed, preemption is tried before scaling out, and `PreEnqueue` keeps Pods waiting on booting nodes out of the active scheduling queue until their node is Ready (or their claim fails).
- **One `NodeClaim` is one node, and `pod.status.nominatedNodeName` is the claim name.** `kube-scheduler`'s existing nominator packs later Pods onto in-flight claims and binds them once the node registers, surviving scheduler restarts.
- **`allocatable` is a guaranteed lower bound.** The provider renders advertised capacity and real `kwok` nodes from the same configuration so they stay in sync. Scenario `S6` breaks this contract deliberately to verify recovery.
- **Two capacity models behind one `planner` interface** so their API footprint, write fan-out, and search performance can be compared directly.

## Capacity Models & Solvers

The provider publishes either model from the same YAML config (`CAPACITY_MODEL` selects one):

| | `expanded` (`expanded.sda.x-k8s.io/v1alpha1`) | `factorized` (`factorized.sda.x-k8s.io/v1alpha1`) |
|---|---|---|
| **Objects** | `Offering` (`off`): one per `(pool, instanceType, zone, capacityType)`, named `<pool>.<type>.<zone>.<capacityType>` by the test provider (for readability only), carrying the type's labels/capacity, pool template labels/taints, `allocatable`, and `weight` | `InstanceType` (`fit`): shared hardware catalog (`capacity`, `labels`, `offerings` with `weight`). `CapacityPool` (`fcp`): pool `requirements`, `template` labels/taints, and `status.instanceTypes` listing guaranteed `allocatable` per type |
| **Same type in two pools** | Separate `Offering` objects per zone and capacity type in each pool | One shared `InstanceType`; one `status.instanceTypes` entry per pool |
| **Search** | `scheduler/pkg/karpentersolver`: Karpenter v1.14.1's solver mirrored natively onto flat `Offering`s (`karpenter-verified` or `karpenter-pure`) | Unindexed baseline scan over four internal lists (`candidates.go`); an indexed design is evaluated in `experiments/simpleindex/` on branch `design-experiments` |
| **Unavailability** | `status.unavailable` per `Offering` (read by the expanded solver) | `InstanceType.status.unavailable` and `CapacityPool.status.unavailable` (schema defined; not yet populated by demo provider) |

For the demo config (`3` instance types, `5` pools), `expanded` publishes `18` `Offering`s and `factorized` publishes `8` objects. `provider/config/burst.yaml` (`22` sizes, `4` zones, `2` capacity types, `10` pools) publishes `1,760` `Offering`s; `provider/config/burst-10xbroad.yaml` (`968` types) publishes `77,440`. The expanded publisher writes concurrently with `16` workers (`--kube-api-qps`, `--kube-api-burst`, default `200`/`400`).

### Solvers for the `expanded` Model

| | `karpenter-pure` | `karpenter-verified` *(default)* |
|---|---|---|
| **Requirements** | `nodeSelector`, first required `nodeAffinity` term, heaviest preferred term (relaxed if nothing fits) | Strict hard constraints; evaluates **every** required `OR` term |
| **Pools** | First pool in name order that fits | **All pools**; globally cheapest offering accepted by `Filter` |
| **Real `Filter` plugins** | Never called | Verified on the cheapest surviving offering (including when Pods join) |
| **DaemonSet overhead in `requests`** | Smallest across surviving offerings (matching Karpenter) | Largest across surviving offerings so every fallback has room |
| **Pod-to-pod rules** | Explicitly refused (no topology port) | Checked by real `Filter` against existing nodes and the claim's nominated Pods |

### Plugin Arguments

| Argument | Default | `hack/run-local.sh` Variable |
|---|---|---|
| `capacityModel` | `expanded` | `CAPACITY_MODEL` |
| `solver` | `karpenter-verified` | `SOLVER` |
| `preEnqueueGate` | `true` *(both models)* | `PRE_ENQUEUE_GATE` |
| `holdIdle`, `holdMax` | `150ms`, `1.5s` *(both `0` writes immediately)* | `HOLD_IDLE`, `HOLD_MAX` |

## Repository Layout

| Path | Contents |
|---|---|
| `api/sda/v1alpha1` | `NodeClaim` (shared by both models), well-known labels, requirement helpers |
| `api/expanded/v1alpha1` | Expanded capacity model (`Offering`) |
| `api/factorized/v1alpha1` | Factorized capacity model (`InstanceType`, `CapacityPool`) |
| `pkg/client` | Generated clientset, listers, and informers (`make generate`) |
| `config/crd` | Generated CRD manifests |
| `scheduler/` | `kube-scheduler` v1.37 with the `PotentialCapacity` `PostFilter` and `PreEnqueue` plugin |
| `scheduler/pkg/karpentersolver` | Native Go mirror of Karpenter v1.14.1's solver adapted to `Offering`s |
| `provider/` | `kwok` provider: publishes capacity from YAML configs and fulfills `NodeClaim`s |
| `hack/` | Code generation, local `kind` cluster lifecycle, demo scenarios, live burst harness |
| `docs/` | Detailed architecture, API, scheduler, provider, and benchmark documentation |

## Running Locally

Requires Go, Docker, `kind`, `kubectl`, and `kwok` (`go install sigs.k8s.io/kwok/cmd/kwok@v0.7.0`).

```sh
make up      # Create kind cluster (Kubernetes v1.37) + install CRDs; kubeconfig in .dev/kubeconfig
make run     # Build and start kwok, provider, and scheduler locally
make demo    # Run scenarios S1-S7 with automated assertions
make down    # Stop local processes and delete the kind cluster
```

`CAPACITY_MODEL` (default `expanded`) selects the capacity model for both the scheduler and the provider:

```sh
CAPACITY_MODEL=factorized make run                   # or, if already running:
CAPACITY_MODEL=factorized hack/run-local.sh restart
```

Logs are written to `.dev/logs/`. To inspect objects in the cluster:

```sh
export KUBECONFIG=$PWD/.dev/kubeconfig
kubectl get off               # expanded model Offerings
kubectl get fit,fcp           # factorized model InstanceTypes and CapacityPools
kubectl get nodeclaims,nodes
kubectl -n sda-demo get pods -o wide
```

Set `SDA_OFFLINE=1` to build from the local Go module cache without network access.

## Benchmarks

See [docs/benchmarks.md](docs/0004-benchmarks.md) for full measured results and analysis.

**In-process benchmarks** (skipped unless `SDA_BENCH=1`; `SDA_BENCH_MAX_GIB` defaults to `16` to avoid OOM on multi-million-offering catalogs):

```sh
SDA_BENCH=1 go test -run 'TestBench' -v -timeout 2h ./scheduler/pkg/potentialcapacity/
```

This runs `TestBenchFootprint` (objects, wire JSON, decoded informer heap), `TestBenchCatalog` (solver catalog build and incremental event cost), `TestBenchSearch` (17 test Pods across `karpenter-pure`, `karpenter-verified`, and the unindexed factorized scan), and `TestBenchBurst` (`4`, `30`, and `2,000` Pods). `TestKarpenterVerifiedCostsWhatScanFinds` runs during normal `go test ./...` and verifies that `karpenter-verified` matches the brute-force scan's price on randomized catalogs with real `Filter` plugins.

**Live `kind` + `kwok` bursts** (`hack/burst.sh` deploys `PODS` replicas—default `2,000`—of `500m CPU, 1Gi` against `CATALOG`, default `provider/config/burst.yaml`, with `10` full existing nodes, writing a summary table to `hack/out/`):

```sh
SOLVER=karpenter-verified PRE_ENQUEUE_GATE=true hack/burst.sh
SOLVER=karpenter-pure PRE_ENQUEUE_GATE=false PODS=30 hack/burst.sh
```

## Demo Scenarios (`hack/demo.sh`)

All scenarios pass under `CAPACITY_MODEL=factorized` and `CAPACITY_MODEL=expanded` (`SOLVER=karpenter-verified` or `karpenter-pure`).

| Scenario | Setup | Expected Outcome |
|---|---|---|
| **S1 / S2** | A `3` CPU Pod when no node fits; types have `2`/`4`/`8` CPUs; the cheaper `batch` pool is tainted | One `NodeClaim` for `general`/`s-4` requesting Pod + DaemonSet CPU/pods; `Node` named after the claim; Pod binds; claim turns `Ready` with `status.resolved` and advertised `allocatable` |
| **S3** | A `500m` Pod while S1's node still has room | Schedules onto the existing node; no new `NodeClaim` created |
| **S4** | Three `500m` Pods created back to back | All three pack onto one in-flight `s-2` `NodeClaim` |
| **S7** | S1 plus a DaemonSet requesting `1` CPU | `NodeClaim` sizes up to `s-8` with DaemonSet requests included; DaemonSet Pod runs alongside S7 |
| **S5** | `13Gi` Pods selecting `cfg-a` (`512Mi` reserved) vs. `cfg-b` (`4Gi` reserved); both offer `s-4` (`16Gi`) and `s-8` | `cfg-a` launches `s-4`; `cfg-b` launches `s-8` (since its `s-4` has only `12Gi` allocatable); each node matches advertised `allocatable` |
| **S6** | A `14Gi` Pod in pool `underdeliver`, which advertises `15.5Gi` on `s-4` but delivers `2Gi` less on its first node | First node is too small so its claim stays `Launched`; once that node is `Ready`, `Filter` rejects it and the scheduler orders a second `s-4` claim where the Pod binds |

## Known Limitations

- **No production search index on `main` yet:** The `factorized` planner scans all candidates per Pod, and the `expanded` solver scans every offering of every pool. An indexed `factorized` design is evaluated on branch `design-experiments` (see [docs/scheduler.md](docs/0002-scheduler.md#4-indexing-and-next-step-improvements-for-factorized) and [docs/benchmarks.md](docs/0004-benchmarks.md)).
- **`factorized` planner is an unindexed baseline:** Claims pin a single instance type/zone/capacity type, are written synchronously in `PostFilter`, and do not grow `requests` for bursts.
- **`karpenter-verified` verifies only the cheapest surviving offering per claim**, and Karpenter's cross-claim topology code is not ported.
- **Static `allocatable`:** Advertised `allocatable` comes from provider config with no dynamic shortfall learning; if *every* node in a pool under-delivers (`nodes: 0`), retries keep ordering undersized nodes.
- **Other out-of-scope features:** Stockout `unavailable` writers, pool priority tiers, dynamically generated node pools, DRA `ResourceClaim`s, CSI volume attach limits, gang/`PodGroup` scheduling, scale-down/consolidation, and multi-scheduler HA (see [docs/api.md](docs/0001-api.md#5-explicitly-out-of-scope-in-this-prototype)).
