# Benchmarks & Reproduction Guide

This document lists every measurement behind the claims made in the other documents, says what each one shows, and gives the commands to repeat it.

> **Other documentation:** [API Overview](0001-api.md) · [Scheduler Implementation](0002-scheduler.md) · [Provider Implementation](0003-provider.md)

---

## How to read this document

**Two groups of measurements.**

- **(A) Benchmarks on `main`** (sections 1 to 5). They measure the code in this branch: the two capacity models, the two solvers of the `expanded` model, and the `PreEnqueue` gate. They can be repeated from this branch as it is.
- **(B) Design-study experiments on branch `design-experiments`** (section 6). They are self-contained Go tests under `experiments/` that measure designs which are **not part of the scheduler on `main`**: an index for the `factorized` model, alternative places to store allocatable, rules for growing a planned node during a burst, and a way to keep hard rules between Pods intact while nodes are still being created. They only exist on that branch.

**Where the numbers come from.** Every number in sections 1 to 5 is from one verification run of `main` at commit `457cbf0`; every number in section 6 is from one verification run of `design-experiments` at commit `9891d38`. The benchmarks were not run again after the three later commits on `main`: `50f0b26` changed comments and output labels, `e071f68` relaxed the validation of `Offering` objects and changed how the scheduler finds the `Offering` a launched claim resolved to, and `73a530c` removed an optional cache of label-test results from the solver. The verification run had measured that cache as an extra variant of both solvers and found it slower for most Pods at every catalog size. Its rows are left out below, but the run times quoted for the search benchmark include it. Both ran on the same machine: 64 CPUs, 117 GiB of memory, Linux on amd64, Go 1.27.4. The live runs used a [kind](https://kind.sigs.k8s.io/) cluster (Kubernetes in Docker) with node image `kindest/node:v1.37.0`, the default of the scripts in `hack/`.

**Measured and computed.** A number is *measured* unless it is marked *computed*. Computed numbers are arithmetic on measured ones, and the arithmetic is shown. These are single runs on one machine: expect other machines to differ in absolute terms and to agree on proportions.

**Units.** KiB, MiB and GiB are binary. A *weight* is the catalog's price figure; only its order matters.

### The synthetic catalog

All in-process benchmarks, and most experiments in section 6, use the same generated catalog. It is sized like a large cloud region:

- **968 instance types**: 44 families of 22 sizes, from 1 to 128 CPUs, with 2, 4, 6 or 8 GiB of memory per CPU depending on the family.
- **4 zones** and **2 capacity types** (on-demand, and spot at 0.3 times the price). An instance type can therefore be launched in 8 ways.
- **Pools.** A *broad* pool may launch every instance type (968 × 8 = 7,744 possible nodes per pool). A *narrow* pool may launch one family (22 × 8 = 176 possible nodes). Pools cycle through four node configurations with different reserved memory, so the same instance type has a different allocatable in different pools. The last fifth of the pools is tainted and labelled for dedicated workloads.
- **Two DaemonSets** (100m and 50m CPU) run on every node, so the DaemonSet accounting does real work.

| Catalog | Pools | Possible nodes = `Offering` objects in the `expanded` model |
|---|---|---|
| 10 narrow | 10 | 1,760 |
| 10 broad | 10 | 77,440 |
| 128 narrow | 128 | 22,528 |
| 1,000 narrow | 1,000 | 176,000 |
| 128 broad | 128 | 991,232 |
| 1,000 broad | 1,000 | 7,744,000 |

### What is measured where

```mermaid
flowchart TD
  CAT["Synthetic catalog"]
  CAT -->|"both publishers"| OBJ["Capacity objects"]
  OBJ --> F["Section 1: footprint"]
  OBJ --> SC["Solver catalog"]
  SC --> S["Section 2: one Pod"]
  SC --> B["Section 3: bursts"]
  LIVE["kind cluster with kwok"]
  LIVE --> L["Section 4: live bursts"]
  LIVE --> D["Section 5: scenarios"]
  EXP["Branch design-experiments"] --> X["Section 6: design studies"]
```

- **Sections 1 to 3** run in one process. The synthetic catalog is a provider config built in memory; both publishers render it into capacity objects, as JSON and as decoded Go objects. Section 1 measures those objects. Sections 2 and 3 measure decisions on the solver catalog built from them: one Pod that needs a new node, and bursts of 4, 30 and 2,000 Pods.
- **Sections 4 and 5** run the real provider and scheduler processes against a kind cluster whose nodes are played by kwok: a Deployment of 4, 30 or 2,000 Pods end to end, and the demo scenarios S1 to S7.
- **Section 6** is on another branch: an index, storage layouts, growth rules and a what-if for rules between Pods.

### Headline findings

1. **Footprint.** At 128 broad pools the `expanded` model is 991,232 objects, 499.3 MiB of JSON and 2.48 GiB of memory in every process that watches them. The `factorized` model describes the same capacity in 1,096 objects, 11.3 MiB and 92.8 MiB ([section 1](#1-api--informer-footprint-expanded-offering-vs-factorized)).
2. **Search.** `karpenter-verified` orders a node at the same price as the exhaustive `factorized` scan for every Pod on which both ran, and is several times faster than that scan. Its time grows with the number of Offerings: a median of 0.5 ms at 1,760 Offerings and 316 ms at 991,232. `karpenter-pure` is faster because it stops at the first pool that fits, and for the same reason it orders a dearer node, or a node the scheduler's Filter plugins reject, for 3 or 4 of the 17 test Pods ([section 2](#2-single-pod-search-performance-17-test-pods)).
3. **Bursts.** Both solvers pack 2,000 identical Pods onto 19 nodes. Deciding takes 3.3 s (`karpenter-pure`) or 4.1 s (`karpenter-verified`) in process ([section 3](#3-in-process-burst-packing-4-30-and-2000-pods)). On a live cluster all 2,000 Pods are bound after 102 to 104 s, a time set by how fast the Pods are created, not by the scheduler. The `PreEnqueue` gate brings scheduling attempts down from 2.91 to 3.18 per Pod to 2.00 ([section 4](#4-live-kind--kwok-end-to-end-bursts)).
4. **What an index changes** (branch `design-experiments`). An index over the `factorized` model's four lists answers the same 17 Pods on the same catalog in 14 µs to 1.95 ms at 128 broad pools, with 7.83 MiB of memory ([section 6](#6-design-study-baselines-branch-design-experiments)).

### Running the in-process benchmarks

The benchmarks of sections 1 to 3 are Go tests that are skipped unless `SDA_BENCH=1` is set, so that a plain `go test ./...` stays fast. All four together took 314 s in the verification run.

```sh
SDA_BENCH=1 go test -run 'TestBench' -v -timeout 2h ./scheduler/pkg/potentialcapacity/
```

| Variable | Default | Meaning |
|---|---|---|
| `SDA_BENCH` | unset | Set to `1` to run the benchmarks. |
| `SDA_BENCH_SIZES` | `10xnarrow,10xbroad,128xnarrow,1000xnarrow,128xbroad` | Which catalogs to run, as `<pools>x<narrow or broad>`. |
| `SDA_BENCH_MAX_GIB` | `16` | Catalogs whose estimated memory need is larger are skipped with a message. This is why 1,000 broad pools is not run by default. |
| `SDA_BENCH_BURST_POOLS` | `10` | Number of broad pools in the burst benchmark. |
| `SDA_OFFLINE` | unset | For the `hack/` scripts only: `1` builds from the local Go module cache without network access. |

The 128-broad catalog decodes to 2.48 GiB on its own and the tests keep derived structures next to it. Run it on a machine with plenty of free memory, or start with `SDA_BENCH_SIZES=10xnarrow,10xbroad`.

---

## 1. API & Informer Footprint (`expanded` `Offering` vs. `factorized`)

### What it measures and what it shows

`TestBenchFootprint` renders the catalog with both publishers and reports, for each capacity model:

- the **number of objects** the provider must create and keep up to date;
- their **JSON size**, which is what the API server sends on a list and, object by object, on every change. The prototype's objects are custom resources, which are served as JSON. Built-in API types would be served as protobuf, which is smaller and cheaper to parse; that was not measured;
- the **decoded size**: the growth of the Go heap when that JSON is decoded into typed objects. This is the memory an informer cache holds, in the scheduler and in every other component that watches the objects. `managedFields` are left out, as the scheduler's informer drops them.

`TestBenchCatalog` measures the `expanded` solver's own data structure on top of the decoded Offerings: time to build it, memory, and the cost of applying one changed Offering and one changed DaemonSet.

Findings:

- An `Offering` is about 0.52 KiB of JSON and 2.62 KiB decoded, at every scale. The totals follow the number of possible nodes: pools × instance types × zones × capacity types.
- The `factorized` model grows with instance types **plus** pools × instance types per pool, not with zones and capacity types. At 128 broad pools it needs 904 times fewer objects, 44 times less JSON and 27 times less memory.
- For narrow pools the gap is smaller (2.3 times less JSON at 10 narrow pools), because the shared instance type catalog dominates.
- One changed DaemonSet makes the `expanded` solver rebuild every pool: 3.3 s at 128 broad pools.
- A change that touches one pool rewrites one object in `factorized` and every Offering of the pool in `expanded`.

### Objects, JSON and decoded size

| Catalog | `expanded`: objects | JSON | Decoded | `factorized`: objects | JSON | Decoded | `expanded` / `factorized` (*computed*): objects, JSON, decoded |
|---|---|---|---|---|---|---|---|
| 10 narrow | 1,760 | 901.7 KiB | 4.5 MiB | 978 (968 + 10) | 392.9 KiB | 1.9 MiB | 1.8×, 2.3×, 2.4× |
| 10 broad | 77,440 | 38.7 MiB | 197.9 MiB | 978 (968 + 10) | 1.5 MiB | 9.1 MiB | 79×, 26×, 22× |
| 128 narrow | 22,528 | 11.3 MiB | 57.5 MiB | 1,096 (968 + 128) | 1.0 MiB | 4.3 MiB | 21×, 11×, 13× |
| 1,000 narrow | 176,000 | 89.1 MiB | 449.6 MiB | 1,968 (968 + 1,000) | 3.0 MiB | 19.6 MiB | 89×, 30×, 23× |
| 128 broad | 991,232 | 499.3 MiB | 2.48 GiB | 1,096 (968 + 128) | 11.3 MiB | 92.8 MiB | 904×, 44×, 27× |
| 1,000 broad | 7,744,000 | 3.81 GiB (*computed*) | 19.4 GiB (*computed*) | 1,968 (968 + 1,000) | 83.7 MiB (*computed*) | 711 MiB (*computed*) | 3,935×, 47×, 28× |

The `factorized` object counts are instance types + pools.

**How the 1,000-broad row is computed.** The benchmark does not build that catalog: its memory guard estimates the need at 29.2 GiB and skips it.

- `expanded`: 1,000 broad pools have 7.8125 times the Offerings of 128 broad pools (7,744,000 / 991,232), and the size per Offering is constant, so 499.3 MiB × 7.8125 = 3.81 GiB of JSON and 2.48 GiB × 7.8125 = 19.4 GiB decoded. The benchmark's own table prints a more cautious estimate from the constants of its memory guard (0.82 KiB and 2.7 KiB per object): 6.06 GiB and 19.94 GiB.
- `factorized`: going from 10 to 128 broad pools adds 118 pools and (11.3 − 1.5) MiB of JSON and (92.8 − 9.1) MiB decoded, that is about 85 KiB and 0.71 MiB per broad pool. Adding 872 more pools to the 128-broad figures gives 11.3 + 872 × 0.083 = 83.7 MiB and 92.8 + 872 × 0.709 = 711 MiB. The storage experiment in [section 6.2](#62-where-to-store-allocatable-experimentslayouts) measures a comparable layout at 1,000 broad pools directly: 109.6 MiB of JSON and 706 MiB decoded, with four resources per entry instead of three.

### The `expanded` solver's catalog

The solver ([scheduler/pkg/karpentersolver/catalog.go](../scheduler/pkg/karpentersolver/catalog.go)) keeps, per pool, the pool's Offerings sorted by price and grouped by the DaemonSets that would run on them. This is memory **in addition to** the decoded Offerings above.

| Catalog | Offerings | Build | Memory | Per Offering | One Offering changes | One DaemonSet changes |
|---|---|---|---|---|---|---|
| 10 narrow | 1,760 | 8.1 ms | 3.8 MiB | 2.2 KiB | 0.40 ms | 4.7 ms |
| 10 broad | 77,440 | 290 ms | 32.3 MiB | 0.43 KiB | 24.1 ms | 271 ms |
| 128 narrow | 22,528 | 80 ms | 19.6 MiB | 0.89 KiB | 0.51 ms | 68 ms |
| 1,000 narrow | 176,000 | 539 ms | 51.4 MiB | 0.30 KiB | 1.1 ms | 536 ms |
| 128 broad | 991,232 | 3.85 s | 262.4 MiB | 0.27 KiB | 24.5 ms | 3.30 s |

Why the two event columns differ: a changed Offering makes the solver rebuild that Offering's pool (sort and group 7,744 Offerings for a broad pool, about 24 ms). A changed DaemonSet can change the overhead on any node, so every pool is rebuilt. Rebuilding is done lazily, before the next Pod is planned.

### Writes per change (*computed*)

Each write is one request to the API server and one watch event to every watcher. The counts below follow from the structure of the catalog; they are exact, not measured.

| Change | 10 narrow | 10 broad | 128 narrow | 1,000 narrow | 128 broad | 1,000 broad |
|---|---|---|---|---|---|---|
| **One pool's node configuration changes** (the allocatable of each of its instance types) | 176 / 1 | 7,744 / 1 | 176 / 1 | 176 / 1 | 7,744 / 1 | 7,744 / 1 |
| **One instance type changes price, or runs out, in one zone and capacity type** | 1 / 1 | 10 / 1 | 2 or 3 / 1 | 22 or 23 / 1 | 128 / 1 | 1,000 / 1 |
| **The spot price of every instance type changes** | 880 / 220 | 38,720 / 968 | 11,264 / 968 | 88,000 / 968 | 495,616 / 968 | 3,872,000 / 968 |
| **A new instance type appears** in every pool that takes its family | 8 / 2 | 80 / 11 | 16 or 24 / 3 or 4 | 176 or 184 / 23 or 24 | 1,024 / 129 | 8,000 / 1,001 |
| **Every pool's node configuration changes** | 1,760 / 10 | 77,440 / 10 | 22,528 / 128 | 176,000 / 1,000 | 991,232 / 128 | 7,744,000 / 1,000 |

Each cell is writes in `expanded` / writes in `factorized`.

How the cells are derived:

- `expanded` writes one `Offering` per affected (pool, instance type, zone, capacity type). A pool has 176 (narrow) or 7,744 (broad) of them. One instance type in one zone and capacity type exists once per pool that offers the type: every pool for broad catalogs; for narrow catalogs the pools that share its family (1 of 10, 2 or 3 of 128, 22 or 23 of 1,000, since pools cycle through the 44 families). Spot Offerings are half of all Offerings.
- `factorized` writes the status of one `CapacityPool` when a pool's allocatable changes, and one `InstanceType` when a price or the availability of an instance type changes. With 10 narrow pools only 220 instance types are offered at all. A new instance type is one `InstanceType` plus the status of every pool that takes it.

The sizes of these writes differ too. A pool's worth of Offerings is about 90 KiB (narrow) or 3.9 MiB (broad) of JSON, from the totals above divided by the number of pools. A `CapacityPool` is about 2.3 KiB (narrow, from (3.0 − 1.0) MiB over the 872 pools between 128 and 1,000 narrow) or 85 KiB (broad).

One row goes against `factorized` in bytes: when a **new instance type** appears, every pool that takes it rewrites its whole status list. At 128 broad pools that is 128 objects of about 85 KiB (10.6 MiB) against 1,024 new Offerings of 0.52 KiB (0.5 MiB) in `expanded`. [Section 6.2](#62-where-to-store-allocatable-experimentslayouts) measures this event and shows a layout that avoids it.

### Reproduce

```sh
SDA_BENCH=1 go test -run 'TestBenchFootprint|TestBenchCatalog' -v -timeout 2h ./scheduler/pkg/potentialcapacity/
```

Verification run: `TestBenchFootprint` 33.8 s, `TestBenchCatalog` 23.9 s. Source: [karpenter_bench_test.go](../scheduler/pkg/potentialcapacity/karpenter_bench_test.go).

---

## 2. Single-Pod Search Performance (17 Test Pods)

### What it measures and what it shows

`TestBenchSearch` measures the core question of the scheduler plugin: **a Pod fits no existing node; which new node should be ordered?** It asks that for 17 Pods, one at a time, each against an empty cluster, with three methods:

| Method | What it does | Described in |
|---|---|---|
| `karpenter-pure` | The solver mirrored from Karpenter, run as Karpenter runs it: first pool in name order that has room, its own matching rules, no Filter plugins. | [scheduler.md](0002-scheduler.md#2-the-three-implemented-modes) |
| `karpenter-verified` | The same solver over every pool and every alternative node-affinity term; candidates are then tried cheapest first against the scheduler's real Filter plugins. | [scheduler.md](0002-scheduler.md#2-the-three-implemented-modes) |
| `factorized` scan | The `factorized` planner on `main`: lists every possible node, cheapest first, and runs the Filter plugins on each until one passes. It has no index and is the exhaustive reference. | [scheduler.md](0002-scheduler.md#2-the-three-implemented-modes) |

The Filter plugins are the real `TaintToleration`, `NodeAffinity` and `NodeResourcesFit`, plus a test-only plugin that restricts two of the Pods to one zone. That plugin stands for any rule that only a Filter plugin knows, such as the zone of a volume.

Each search is repeated until it has run at least three times and for more than 200 ms in total, or for more than two seconds in total, whichever comes first; the mean is reported. The slowest searches are therefore run once or twice. The `factorized` scan runs all 17 Pods up to 77,440 possible nodes and at 128 narrow pools, and only the first two Pods on the two largest catalogs, where one search takes seconds.

Findings:

- **`karpenter-verified` agrees with the exhaustive scan.** For every Pod on which both ran (17 of 17 at 10 narrow, 10 broad and 128 narrow; 2 of 2 at 1,000 narrow and 128 broad) they order a node at the same price, or both find none. The benchmark fails if they differ.
- **`karpenter-verified` is faster than the scan, but its time is proportional to the catalog.** It checks every Offering of every pool the Pod tolerates: 797,632 Offerings at 128 broad pools, for a median of 316 ms, about 0.4 µs per Offering (*computed*).
- **`karpenter-pure` is fast when the first pool fits and wrong for some Pods.** At 128 broad pools it checks 7,744 Offerings (one pool) and takes 2 to 4 ms. It takes as long as `karpenter-verified` when no pool fits (`infeasible`: 279 ms). For 3 of the 17 Pods at 128 broad pools its answer is dearer or is rejected by Filter; the table below names them.

### Summary across catalogs

Fastest, median and slowest are over the Pods the method ran.

| Catalog | Offerings | Method | Pods | Fastest | Median | Slowest |
|---|---|---|---|---|---|---|
| 10 narrow | 1,760 | `karpenter-pure` | 17 | 26 µs (`absent-in`) | 63 µs | 799 µs (`two-terms`) |
| 10 narrow | 1,760 | `karpenter-verified` | 17 | 18 µs (`absent-in`) | 513 µs | 735 µs (`two-terms`) |
| 10 narrow | 1,760 | `factorized` scan | 17 | 4.6 ms (`absent-doesnotexist`) | 5.8 ms | 66.7 ms (`priciest-on-demand`) |
| 10 broad | 77,440 | `karpenter-pure` | 17 | 22 µs (`absent-in`) | 2.8 ms | 25.6 ms (`infeasible`) |
| 10 broad | 77,440 | `karpenter-verified` | 17 | 17 µs (`absent-in`) | 28.0 ms | 51.6 ms (`two-terms`) |
| 10 broad | 77,440 | `factorized` scan | 17 | 126 ms (`zone-known-only-to-filter-one-pool`) | 144 ms | 2.19 s (`priciest-on-demand`) |
| 128 narrow | 22,528 | `karpenter-pure` | 17 | 52 µs (`large`) | 70 µs | 5.7 ms (`infeasible`) |
| 128 narrow | 22,528 | `karpenter-verified` | 17 | 164 µs (`absent-in`) | 7.6 ms | 14.4 ms (`os-and-zone`) |
| 128 narrow | 22,528 | `factorized` scan | 17 | 41.0 ms (`os-and-zone`) | 58.1 ms | 668 ms (`absent-in`) |
| 1,000 narrow | 176,000 | `karpenter-pure` | 17 | 55 µs (`zone-known-only-to-filter`) | 75 µs | 54.3 ms (`infeasible`) |
| 1,000 narrow | 176,000 | `karpenter-verified` | 17 | 1.7 ms (`absent-in`) | 60.6 ms | 108 ms (`two-terms`) |
| 1,000 narrow | 176,000 | `factorized` scan | 2 | 320 ms (`large`) | 324 ms | 328 ms (`small`) |
| 128 broad | 991,232 | `karpenter-pure` | 17 | 209 µs (`absent-in`) | 2.7 ms | 279 ms (`infeasible`) |
| 128 broad | 991,232 | `karpenter-verified` | 17 | 159 µs (`absent-in`) | 316 ms | 665 ms (`two-terms`) |
| 128 broad | 991,232 | `factorized` scan | 2 | 2.34 s (`large`) | 2.43 s | 2.52 s (`small`) |

The medians are *computed* from the per-Pod times in the benchmark's output.

Why the scan's slowest Pods are so slow: it walks possible nodes from the cheapest on and runs Filter on each that passes a resource check. `priciest-on-demand` selects the dearest instance type, so at 10 broad pools the scan runs Filter 73,881 times before it finds a match.

### Every Pod at 128 broad pools (991,232 Offerings)

"Offerings checked" is how many Offerings the solver's fit loop went through. "Filter calls" is how many candidate nodes `karpenter-verified` handed to the Filter plugins. Prices are catalog weights.

| Pod | What it asks for | `karpenter-pure` | `karpenter-verified` | Offerings checked (pure / verified) | Filter calls (verified) | Price of the node ordered |
|---|---|---|---|---|---|---|
| `small` | 500m CPU, 1Gi; no constraint | 2.5 ms | 332 ms | 7,744 / 797,632 | 1 | 0.01182 |
| `large` | 60 CPU, 100Gi | 2.2 ms | 293 ms | 7,744 / 797,632 | 1 | 0.75648 |
| `family` | node affinity: the 22 instance types of one family | 2.8 ms | 272 ms | 7,744 / 797,632 | 1 | 0.08295 |
| `dedicated-pool` | selects and tolerates the last, tainted pool | 15.4 ms | 179 ms | 69,696 / 805,376 | 1 | 0.02364 |
| `on-demand-zone` | node selector: one zone, on-demand | 2.9 ms | 412 ms | 7,744 / 797,632 | 1 | 0.2364 |
| `priciest-on-demand` | node affinity: the dearest instance type, on-demand | 2.6 ms | 319 ms | 7,744 / 797,632 | 1 | 11.8244 |
| `infeasible` | 1,000 CPU; fits nothing | 279 ms | 284 ms | 797,632 / 797,632 | 0 | none |
| `avoids-a-node` | one zone, on-demand, and `NotIn` on the hostname | 3.2 ms | 468 ms | 7,744 / 797,632 | 1 | 0.2364 |
| `ds-shadow` | 1.8 CPU: fits a 2-CPU node only if the DaemonSet Pods are forgotten | 2.6 ms | 315 ms | 7,744 / 797,632 | 1 | 0.04728 |
| `notin-cheapest-90pct` | `NotIn` listing the cheapest 90% of instance types (871 names) | 2.7 ms | 328 ms | 7,744 / 797,632 | 1 | 1.7721 |
| `two-terms` | two alternative node-affinity terms | 2.8 ms | 665 ms | 7,744 / 1,595,264 | 1 | pure **11.8244**, verified 3.44808 |
| `workload-doesnotexist` | `DoesNotExist` on a pool label; tolerates every taint | 2.3 ms | 316 ms | 7,744 / 797,632 | 1 | 0.02364 |
| `absent-doesnotexist` | `DoesNotExist` on a label no node has | 2.4 ms | 328 ms | 7,744 / 797,632 | 1 | 0.02364 |
| `absent-in` | `In` on a label no node has; fits nothing | 209 µs | 159 µs | 0 / 0 | 0 | none |
| `os-and-zone` | node selector: operating system and one zone | 4.2 ms | 596 ms | 7,744 / 797,632 | 1 | 0.04728 |
| `zone-known-only-to-filter` | one zone, required by a Filter plugin only | 2.2 ms | 313 ms | 7,744 / 797,632 | 4 | 0.01182; **Filter rejects the node pure orders** |
| `zone-known-only-to-filter-one-pool` | the same, for a Pod that selects the last pool | 14.2 ms | 185 ms | 69,696 / 805,376 | 4 | 0.01182; **Filter rejects the node pure orders** |

At this size the `factorized` scan ran for `small` (2.52 s) and `large` (2.34 s) only, with the same prices as `karpenter-verified`.

Where 797,632 comes from: 25 of the 128 pools are tainted for dedicated workloads, and a Pod without the toleration skips them before any Offering is looked at. 103 pools × 7,744 = 797,632. `two-terms` does this once per term.

### The Pods on which `karpenter-pure` differs

| Catalog | Dearer node than `karpenter-verified` | Node that Filter rejects |
|---|---|---|
| 10 narrow | `notin-cheapest-90pct` (1.85388 instead of 1.82481) | `zone-known-only-to-filter`, `zone-known-only-to-filter-one-pool` |
| 10 broad | `two-terms` (11.8244 instead of 3.44808) | `zone-known-only-to-filter`, `zone-known-only-to-filter-one-pool` |
| 128 narrow | `notin-cheapest-90pct` (1.85388 instead of 1.7721), `two-terms` (11.8244 instead of 3.44808) | `zone-known-only-to-filter`, `zone-known-only-to-filter-one-pool` |
| 1,000 narrow | `notin-cheapest-90pct` (1.85388 instead of 1.7721), `two-terms` (11.8244 instead of 3.44808) | `zone-known-only-to-filter`, `zone-known-only-to-filter-one-pool` |
| 128 broad | `two-terms` (11.8244 instead of 3.44808) | `zone-known-only-to-filter`, `zone-known-only-to-filter-one-pool` |

The three causes, one per Pod:

1. **`two-terms`: only the first alternative is read.** The Pod's required node affinity has two terms, and a node has to match only one of them. The first term matches an on-demand instance type at 11.8244, the second a spot instance type at 3.44808. Karpenter's solver takes the first term and moves to the next only if the first finds nothing. `karpenter-pure` keeps that behaviour and pays 3.4 times as much (*computed*). `karpenter-verified` evaluates both terms. (At 10 narrow pools no pool offers either instance type, and both solvers find nothing.)
2. **`zone-known-only-to-filter` (both variants): a rule the solver does not know.** The Pod's zone is restricted by a Filter plugin, not by its node selector or affinity. `karpenter-pure` never calls Filter plugins, orders the cheapest node in another zone, and the Pod is rejected when that node arrives. `karpenter-verified` tries candidates cheapest first; Filter rejects three zones and accepts the fourth, hence 4 Filter calls, at the same price.
3. **`notin-cheapest-90pct` on narrow pools: the first pool wins.** `karpenter-pure` takes the first pool, in name order, that has any node for the Pod. With narrow pools the first such pool holds a dearer family than a later one. With broad pools every pool has every instance type, so the first pool is as good as any and the difference disappears.

### Reproduce

```sh
SDA_BENCH=1 go test -run 'TestBenchSearch' -v -timeout 2h ./scheduler/pkg/potentialcapacity/
```

Verification run: 217 s for the five catalogs, including the solver variant that has since been removed (see [How to read this document](#how-to-read-this-document)). To run one catalog: `SDA_BENCH_SIZES=128xbroad`. The test prints one table per catalog with a row per Pod and method: time, bytes allocated, runs, pools and Offerings checked, Filter calls, the node ordered and its price. In that output the scan is labelled `factorized scan`.

---

## 3. In-Process Burst Packing (4, 30 and 2,000 Pods)

### What it measures and what it shows

`TestBenchBurst` plans a burst of identical Pods (500m CPU, 1Gi) on 10 broad pools, one Pod after the other, as the scheduler would call the plugin for each. Nothing is written to an API server and no node ever starts, so every planned node stays open and keeps taking Pods. It measures decision time only, and reports how the Pods were packed.

After the burst, the test puts each planned node's Pods on the cheapest offering that still fits them all, one by one, and asks the real Filter plugins about each. That is what the scheduler does when the node arrives. "Rejected afterwards" counts Pods that would not have fitted.

Findings:

- **Both solvers pack identically**: 1 node for 4 and for 30 Pods, 19 nodes for 2,000 Pods, with the same total weight.
- **No Pod is rejected afterwards** with either solver. For Pods without special constraints the solver's own fit check agrees with Filter.
- **Calling Filter for every Pod costs about a quarter more time** at 2,000 Pods: 4.13 s against 3.28 s (*computed*: 1.26 times).
- **Every planned node still lists all 8 combinations of zone and capacity type**, so the provider keeps its freedom to pick whichever it can obtain.

### Results

| Pods | Solver | Planned nodes | Decisions (median of 5) | Per Pod | Node sizes | Total weight | Filter calls | Zone × capacity type combinations listed | Rejected afterwards |
|---|---|---|---|---|---|---|---|---|---|
| 4 | `karpenter-pure` | 1 | 9.7 ms | 2.4 ms | 1 × 4 CPU | 0.047 | 0 | 8 | 0 of 4 |
| 4 | `karpenter-verified` | 1 | 38.3 ms | 9.6 ms | 1 × 4 CPU | 0.047 | 4 | 8 | 0 of 4 |
| 30 | `karpenter-pure` | 1 | 63.5 ms | 2.1 ms | 1 × 16 CPU | 0.189 | 0 | 8 | 0 of 30 |
| 30 | `karpenter-verified` | 1 | 100.5 ms | 3.4 ms | 1 × 16 CPU | 0.189 | 30 | 8 | 0 of 30 |
| 2,000 | `karpenter-pure` | 19 | 3.28 s | 1.64 ms | 1 × 30 CPU, 18 × 56 CPU | 12.269 | 0 | 8 | 0 of 2,000 |
| 2,000 | `karpenter-verified` | 19 | 4.13 s | 2.07 ms | 1 × 30 CPU, 18 × 56 CPU | 12.269 | 2,000 | 8 | 0 of 2,000 |

"Node sizes" is the cheapest offering that still fits each planned node's Pods, which is the one the provider would launch.

Why 56-CPU nodes: a node takes at most 110 Pods, two of which are DaemonSet Pods. 108 Pods of 500m CPU plus 150m of DaemonSets need 54.15 CPU, and the smallest instance type with that much allocatable has 56 CPUs. 18 such nodes hold 1,944 Pods; the remaining 56 need 28.15 CPU and fit a 30-CPU node.

The solver keeps adding Pods to an open node as long as some larger instance type still fits. It never asks whether a larger node is a better deal than a second small one. [Section 6.3](#63-when-to-grow-a-planned-node-experimentsburstgrow) compares that behaviour with other rules.

### Reproduce

```sh
SDA_BENCH=1 go test -run 'TestBenchBurst' -v -timeout 2h ./scheduler/pkg/potentialcapacity/
```

Verification run: 38.9 s.

---

## 4. Live `kind` + `kwok` End-to-End Bursts

### What it measures and what it shows

[hack/burst.sh](../hack/burst.sh) runs the whole system: a kind cluster, the provider and the scheduler as local processes, and [kwok](https://kwok.sigs.k8s.io/) playing the kubelet for the nodes the provider creates. It then:

1. publishes the catalog [provider/config/burst.yaml](../provider/config/burst.yaml): 22 instance types from 1 to 128 CPUs, 4 zones, on-demand and spot, 10 identical pools, a 5 s provisioning delay; 1,760 Offerings;
2. creates 10 nodes that are already full, so that no Pod of the burst fits an existing node;
3. creates one Deployment of `PODS` replicas (500m CPU, 1Gi each);
4. waits until every Pod is bound, and records times, the nodes ordered, scheduling attempts (from the scheduler's `scheduler_schedule_attempts_total` metric), memory of both processes, and API writes by resource and verb (from the API server's `apiserver_request_total` metric).

Eight runs were made: 2,000 Pods with each solver and the `PreEnqueue` gate on and off, and 4 and 30 Pods with each solver and the gate on. The gate keeps a Pod that is waiting for a node that does not exist yet out of the scheduler's active queue; [scheduler.md](0002-scheduler.md#1-how-potentialcapacity-integrates-into-kube-scheduler) explains it.

Findings:

- **All Pods were bound in all eight runs**, on 19 nodes for 2,000 Pods and 1 node for 4 and for 30.
- **With the gate, every Pod is scheduled exactly twice**: once to plan it onto a node that is being ordered, once to bind it when the node is ready (3,996 attempts for 2,000 Pods). Without the gate it is 2.91 to 3.18 attempts per Pod.
- **Without the gate the scheduler log fills with errors**: 1,608 and 2,117 error lines against 2 in each gated run.
- **The wall-clock time (102 to 104 s) is set by Pod creation, not by scheduling.** See below.
- **The scheduler stayed at 159 to 164 MiB of memory** with 2,000 Pods and 1,760 Offerings; the provider at 73 MiB.

### 2,000 Pods

| | `karpenter-verified`, gate on | `karpenter-verified`, gate off | `karpenter-pure`, gate on | `karpenter-pure`, gate off |
|---|---|---|---|---|
| Pods bound | 2,000 / 2,000 | 2,000 / 2,000 | 2,000 / 2,000 | 2,000 / 2,000 |
| Deployment created → first `NodeClaim` | 2 s | 1 s | 2 s | 2 s |
| Deployment created → last `NodeClaim` | 99 s | 97 s | 99 s | 98 s |
| Deployment created → last Pod bound | 104 s | 102 s | 104 s | 103 s |
| `NodeClaim`s | 19 | 19 | 19 | 19 |
| Instance types the provider launched | 1 × `c-32`, 18 × `c-56` | 1 × `c-36`, 1 × `c-48`, 17 × `c-56` | 1 × `c-32`, 18 × `c-56` | 1 × `c-32`, 18 × `c-56` |
| Zones × capacity types each claim lists | 4 × 2, all 19 claims | 4 × 2, all 19 claims | 4 × 2, all 19 claims | 4 × 2, all 19 claims |
| **Scheduling attempts (per Pod)** | **3,996 (2.00)** | **5,827 (2.91)** | **3,996 (2.00)** | **6,354 (3.18)** |
| **Error lines in the scheduler log** | **2** | **1,608** | **2** | **2,117** |
| Error lines in the provider log | 0 | 2 | 10 | 0 |
| `pods/status` PATCH | 4,037 | 4,527 | 4,072 | 4,575 |
| `events` POST | 4,065 | 4,620 | 4,067 | 4,667 |
| `nodeclaims` POST | 19 | 19 | 19 | 19 |
| `nodeclaims` PATCH | 1,429 | 1,583 | 1,483 | 1,550 |
| `nodeclaims/status` PUT | 57 | 59 | 67 | 57 |
| `pods/binding` POST | 2,038 | 2,038 | 2,038 | 2,038 |
| Scheduler memory (resident) | 159 MiB | 162 MiB | 161 MiB | 164 MiB |
| Provider memory (resident) | 73 MiB | 73 MiB | 73 MiB | 73 MiB |

Times come from object timestamps and have a resolution of one second. The script writes the remaining rows (`nodes`, `events` PATCH, `pods` POST and DELETE) to its output file as well.

### 4 and 30 Pods, gate on

| | 4 Pods, `karpenter-verified` | 4 Pods, `karpenter-pure` | 30 Pods, `karpenter-verified` | 30 Pods, `karpenter-pure` |
|---|---|---|---|---|
| Pods bound | 4 / 4 | 4 / 4 | 30 / 30 | 30 / 30 |
| Deployment created → `NodeClaim` | under 1 s | under 1 s | under 1 s | under 1 s |
| Deployment created → last Pod bound | 5 s | 5 s | 5 s | 5 s |
| `NodeClaim`s; instance type launched | 1; `c-4` | 1; `c-4` | 1; `c-16` | 1; `c-16` |
| Scheduling attempts (per Pod) | 8 (2.00) | 8 (2.00) | 60 (2.00) | 60 (2.00) |
| `nodeclaims` POST / PATCH | 1 / 0 | 1 / 0 | 1 / 0 | 1 / 0 |
| `pods/status` PATCH | 10 | 10 | 64 | 62 |
| Scheduler / provider memory (resident) | 101 / 66 MiB | 102 / 73 MiB | 104 / 68 MiB | 106 / 67 MiB |
| Error lines in the scheduler / provider log | 2 / 0 | 2 / 0 | 2 / 0 | 2 / 0 |

### Reading the results

**Why 2,000 Pods take about 100 seconds.** The last `NodeClaim` is created 97 to 99 s after the Deployment, and the last Pod is bound 5 s later, which is the provisioning delay of the catalog. The scheduler is not what takes the time: in process it decides the same burst in 3 to 4 s ([section 3](#3-in-process-burst-packing-4-30-and-2000-pods)). The Pods simply do not exist earlier. A Deployment's Pods are created by the ReplicaSet controller inside `kube-controller-manager`, whose API client is limited to 20 requests per second by default (its `--kube-api-qps` flag); the scripts here do not change it. 2,000 Pods at 20 per second is 100 s. This was not measured separately; it is the explanation that matches the numbers.

**Why there are about 1,500 `nodeclaims` PATCHes.** The scheduler holds a newly planned node in memory for a short time before it writes the `NodeClaim`, so that Pods arriving together are written as one claim (150 ms without a new Pod, 1.5 s at most; see [scheduler.md](0002-scheduler.md#1-how-potentialcapacity-integrates-into-kube-scheduler)). With 4 and 30 Pods everything arrives within that time: one `NodeClaim` is created and never patched. With 2,000 Pods arriving at about 20 per second, a node for 108 Pods takes about five seconds to fill, so most Pods join a claim that is already written, and each join raises the claim's `spec.resources.requests` with a patch: 1,429 to 1,583 patches for 19 claims, 75 to 83 per claim (*computed*). The provider launches each node for the requests it sees when the provisioning delay ends. A longer hold (`HOLD_MAX`) would trade patches for a later first claim; that was not measured.

**What the gate saves.** Without it, a Pod that waits for its node is put back into the active queue by unrelated cluster events and scheduled again, although nothing has changed for it. Per run that was 1,831 and 2,358 extra scheduling attempts, 490 and 503 extra `pods/status` patches, and 555 and 600 extra events (*computed* from the table). Each such attempt starts by trying the Pod's nominated node, which does not exist yet, and `kube-scheduler` logs `Evaluation failed on nominated node` at error level for it.

**What the error counts are.** The verification run counted the error-level lines of each process's log after every run; it kept the counts, not the lines. The scheduler log had 2 such lines in every run with the gate, including the runs with 4 and 30 Pods, and 1,608 and 2,117 in the two runs without it. The provider log had none in six runs, 2 in one and 10 in another; these were not analysed.

**Why 2,038 bindings.** Each new node also gets the cluster's two DaemonSet Pods: 2,000 + 19 × 2.

**Instance types.** `burst.yaml` has no 30-CPU type, so the last node is a `c-32` where the in-process burst had a 30-CPU node. In the `karpenter-verified` run without the gate, the order in which Pods were retried produced one `c-36` and one `c-48` in place of a `c-32` and a `c-56`.

### Reproduce

Needs Go, Docker, kind, kubectl, kwok (`go install sigs.k8s.io/kwok/cmd/kwok@v0.7.0`), `jq` and `curl`. The script creates the kind cluster if needed, starts and stops the processes itself, and writes its table to `hack/out/burst-<model>-<solver>-gate-<on|off>-<pods>.md` (without the solver part for `factorized`).

```sh
SOLVER=karpenter-verified PRE_ENQUEUE_GATE=true  PODS=2000 hack/burst.sh
SOLVER=karpenter-verified PRE_ENQUEUE_GATE=false PODS=2000 hack/burst.sh
SOLVER=karpenter-pure     PRE_ENQUEUE_GATE=true  PODS=2000 hack/burst.sh
SOLVER=karpenter-pure     PRE_ENQUEUE_GATE=false PODS=2000 hack/burst.sh

SOLVER=karpenter-verified PODS=4  hack/burst.sh
SOLVER=karpenter-pure     PODS=4  hack/burst.sh
SOLVER=karpenter-verified PODS=30 hack/burst.sh
SOLVER=karpenter-pure     PODS=30 hack/burst.sh

make down    # delete the kind cluster when done
```

| Variable | Default | Meaning |
|---|---|---|
| `SOLVER` | `karpenter-verified` | `karpenter-verified` or `karpenter-pure` |
| `PRE_ENQUEUE_GATE` | `true` | `true` or `false` |
| `PODS` | `2000` | Replicas of the Deployment |
| `CATALOG` | `provider/config/burst.yaml` | Provider config; [burst-10xbroad.yaml](../provider/config/burst-10xbroad.yaml) has 77,440 Offerings and was not part of the verification run |
| `CAPACITY_MODEL` | `expanded` | `expanded` or `factorized`; the verification run used `expanded` only |
| `EXISTING_NODES` | `10` | Full nodes created before the burst |
| `TIMEOUT_SECONDS` | `1200` | How long to wait for all Pods to bind |
| `KEEP_RUNNING` | `false` | `true` leaves the processes running for inspection |
| `HOLD_IDLE`, `HOLD_MAX` | `150ms`, `1.5s` | How long a planned node is held before its claim is written |

The error counts are not part of the script's table. The processes write to `.dev/logs/scheduler.log` and `.dev/logs/provider.log`, which stay in place until the next run starts. In the scheduler's log, error-level lines begin with `E`:

```sh
grep -c '^E' .dev/logs/scheduler.log
```

The script uses GNU `date`, so it needs Linux.

---

## 5. Correctness & Equivalence Tests

### What they check

| Check | What it shows | Needs a cluster |
|---|---|---|
| Unit tests, with the race detector | Every package, including the solver mirrored from Karpenter with its ported table tests, the plugin's claim bookkeeping, the gate, both publishers and the actuator. | No |
| `TestKarpenterVerifiedCostsWhatScanFinds` | On 25 random catalogs with 60 random Pods each, with the real Filter plugins, `karpenter-verified` orders a node at exactly the price the exhaustive `factorized` scan finds, and finds a node exactly when the scan does. Runs by default. | No |
| `TestKarpenterVerifiedRefusesDaemonSetOverflow` | The one intended difference between the two: a node type too small for its own DaemonSet Pods. Filter accepts a Pod there if the Pod itself requests none of the missing resource; the solver refuses the node, as Karpenter does. The provider would fail such a claim anyway, because the claim's requests include the DaemonSet Pods. | No |
| Scenarios S1 to S7 ([hack/demo.sh](../hack/demo.sh)) | The end-to-end flow on a live cluster, under each of the three modes. | Yes |

### Scenario results

All six scenario groups passed under `expanded` with `karpenter-verified`, `expanded` with `karpenter-pure`, and `factorized`, with no error in the provider log. The checked values were the same in all three runs:

| Scenario | Setup | Verified result |
|---|---|---|
| S1 / S2 | A Pod requesting 3 CPU; no node fits; instance types with 2, 4 and 8 CPUs; the cheaper pool is tainted | One `NodeClaim` in pool `general`; the provider launched `s-4` in `zone-a`, on-demand; the claim requests 3 Pods and 3,100m CPU (the Pod plus the DaemonSet Pods of its node); the node is named after the claim; claim allocatable as advertised: 3,900m CPU, 15,872Mi, 110 Pods; `observedGeneration` 1 |
| S3 | A 500m Pod while the node of S1 has room | Lands on the existing node; still one `NodeClaim` |
| S4 | Three 500m Pods created back to back | One `NodeClaim`, instance type `s-2`; all three Pods on it |
| S7 | S1 plus a DaemonSet requesting 1 CPU | Instance type `s-8`; the claim requests 4 Pods and 4,100m CPU; the DaemonSet Pod runs next to the Pod |
| S5 | Two Pods requesting 13Gi, one per pool; both pools offer the same instance types, but `cfg-b` reserves 4Gi of memory instead of 512Mi | `cfg-a` gets `s-4` (15,872Mi allocatable); `cfg-b` gets `s-8` (28Gi), because its `s-4` is too small; each node's allocatable equals what was advertised |
| S6 | A 14Gi Pod in a pool that advertises 15,872Mi for `s-4` but gives its first node 2Gi less | Two `NodeClaim`s, both `s-4`; the first node has 13,824Mi and its claim stays `Launched`; the second node has 15,872Mi and takes the Pod |

S5 is the reason allocatable is published per pool. S6 is the allocatable contract being broken on purpose; [provider.md](0003-provider.md#5-breaking-the-contract-on-purpose-underdeliver) explains the mechanism.

### Reproduce

Unit and equivalence tests:

```sh
go test ./...
go test -race -count=1 ./...
go test -run 'TestKarpenterVerifiedCostsWhatScanFinds|TestKarpenterVerifiedRefusesDaemonSetOverflow' -v ./scheduler/pkg/potentialcapacity/
```

`SDA_EQUIVALENCE_SEED=<number>` runs the equivalence test on other random catalogs.

Scenarios, once per mode:

```sh
make up                                   # kind cluster and CRDs

CAPACITY_MODEL=expanded SOLVER=karpenter-verified hack/run-local.sh start
CAPACITY_MODEL=expanded hack/demo.sh
hack/run-local.sh stop

CAPACITY_MODEL=expanded SOLVER=karpenter-pure hack/run-local.sh start
CAPACITY_MODEL=expanded hack/demo.sh
hack/run-local.sh stop

CAPACITY_MODEL=factorized hack/run-local.sh start
CAPACITY_MODEL=factorized hack/demo.sh
hack/run-local.sh stop

make down
```

`hack/demo.sh` prints one `OK:` line per check and ends with `Passed: s1 s3 s4 s7 s5 s6`. Single scenarios can be run by name, for example `hack/demo.sh s6`.

---

## 6. Design-Study Baselines (Branch `design-experiments`)

> Everything in this section lives on branch **`design-experiments`**, under `experiments/`. None of it is part of the scheduler or the provider on `main`. The numbers are from the verification run of commit `9891d38`.

The benchmarks above compare what is implemented. On `main` the `factorized` model is searched by an exhaustive scan, so they cannot show how the `factorized` model performs with a search built for it. These experiments answer that and three related design questions, each as a self-contained Go test that uses the real `kube-scheduler` Filter plugins.

| Experiment | Question | Verification run: time, peak memory |
|---|---|---|
| `experiments/simpleindex/` | Can four plain lists answer "cheapest new node for this Pod" exactly, at up to 1,000 pools? | 69 s, 1.85 GiB |
| `experiments/layouts/` | Where should per-pool allocatable be stored in the API? | 49 s, 1.67 GiB |
| `experiments/burstgrow/` | When should a burst grow a planned node instead of ordering another? | 30 s, 1.11 GiB |
| `experiments/whatif/` | How do hard rules between Pods stay intact while some Pods wait for nodes that do not exist yet? | 14 s, 1.36 GiB |
| `experiments/narrowing/` | Should a planned node's requirements narrow as Pods join it? | under 1 s, 0.1 GiB |

### Reproduce

```sh
git switch design-experiments

go test ./experiments/...                                         # fast mode: every experiment, checks only

SDA_EXPERIMENTS=1 go test -count=1 -v ./experiments/simpleindex/  # section 6.1
SDA_EXPERIMENTS=1 go test -count=1 -v ./experiments/layouts/      # section 6.2
SDA_EXPERIMENTS=1 go test -count=1 -v ./experiments/burstgrow/    # section 6.3
SDA_EXPERIMENTS=1 go test -count=1 -v ./experiments/whatif/       # section 6.4
SDA_EXPERIMENTS=1 go test -count=1 -v ./experiments/narrowing/    # section 6.5
```

Every experiment has a fast mode, run by a plain `go test`, that checks it still shows what it showed, and a full mode behind `SDA_EXPERIMENTS=1` that prints the tables below. `SDA_EXPERIMENTS_MAX_GIB` (default 16) skips index scales whose estimated memory need is larger. `experiments/README.md` on the branch describes each experiment.

| Section | Tests that print the numbers quoted |
|---|---|
| 6.1 | `TestScale` (the table), `TestMatchesBruteForce` (random catalogs) |
| 6.2 | `TestLayoutSizes`, `TestLayoutEvents` |
| 6.3 | `TestBurstOf2000` (the table), `TestGrowthRulesOnSmallBursts` (4 Pods) |
| 6.4 | `TestSpreadNeverViolatedWhenClaimSucceeds`, `TestSpreadNeverViolatedWhenClaimFails`, `TestInterPodAffinityNeverViolated`, `TestPodAntiAffinityNeverViolated` (the six traces), `TestWhatIfCost` (the cost table) |
| 6.5 | `TestArrivalOrders` |

### 6.1 An index for the `factorized` model (`experiments/simpleindex/`)

**What it is.** The `factorized` planner on `main` already folds the published objects into four lists: instance types, places (a zone and a capacity type), offerings (an instance type at some places for one price, cheapest first), and pools (labels, taints, allowed places and, per instance type, allocatable). The experiment adds about 220 lines that search those lists directly instead of expanding them into every possible node. For a Pod it works out, once per list, which instance types, places and pools the Pod accepts; then it walks the offerings from the cheapest on and hands the first candidate to the real Filter plugins. Filter still decides; the index only skips what Filter would reject anyway.

**What it shows.** *Measured*, on the same synthetic catalog and the same 17 Pods as [section 2](#2-single-pod-search-performance-17-test-pods):

| | 10 narrow | 10 broad | 128 narrow | 128 broad | 1,000 narrow | 1,000 broad |
|---|---|---|---|---|---|---|
| Possible nodes | 1,760 | 77,440 | 22,528 | 991,232 | 176,000 | 7,744,000 |
| Index memory | 235.3 KiB | 862.1 KiB | 1.37 MiB | 7.83 MiB | 9.41 MiB | 61.91 MiB |
| Folding the published objects into the four lists | 1.6 ms | 21.2 ms | 7.8 ms | 234.9 ms | 24.4 ms | 1.69 s |
| Building the index from the lists | 0.66 ms | 2.6 ms | 2.4 ms | 47.5 ms | 12.9 ms | 337.8 ms |
| Updating after one pool changed | 11 µs | 163 µs | 13 µs | 183 µs | 14 µs | 173 µs |
| Updating after one DaemonSet changed | 0.12 ms | 1.9 ms | 1.2 ms | 41.3 ms | 10.7 ms | 301.8 ms |
| Search, fastest Pod | 6 µs | 7 µs | 12 µs | 14 µs | 43 µs | 40 µs |
| Search, median of the 17 Pods (*computed*) | 60 µs | 51 µs | 58 µs | 112 µs | 115 µs | 214 µs |
| Search, slowest Pod (`notin-cheapest-90pct`) | 1.76 ms | 1.74 ms | 1.84 ms | 1.95 ms | 1.71 ms | 1.69 ms |
| Search, slowest of the other 16 Pods | 176 µs | 144 µs | 153 µs | 175 µs | 209 µs | 1.06 ms |
| Answers checked against brute force | yes | yes | yes | no | yes | no |

The test also measures 1,000 pools of a single instance type each (8,000 possible nodes); that column is left out here.

- **Filter calls per search:** 1 for most Pods, 0 when nothing fits, 2 for `two-terms`, 4 for the two Pods whose zone only Filter knows. For comparison, one Filter call on a new node takes 27 to 47 µs here.
- **Exactness.** A fast test compares the index with brute force (every possible node, cheapest first, Filter on each) on 40 random catalogs: 6,000 Pods, 1,492 of which find a node, always the same answer, with 3,292 Filter calls for the index against 10,239 for brute force. The scale test repeats the comparison for the 17 Pods up to 200,000 possible nodes; the two largest catalogs are too large to enumerate.
- **The slowest Pod is slow for a reason unrelated to scale**: its `NotIn` lists 871 instance type names, and evaluating that selector against 968 instance types takes about 1.7 ms at every size.

**Side by side with `main`** at 128 broad pools (991,232 possible nodes). The index numbers are from this section, the others from sections 1 and 2; they are separate runs of different code on the same machine and the same catalog.

| | `karpenter-verified` over Offerings (`main`) | `factorized` scan (`main`) | Index over the four lists (`design-experiments`) |
|---|---|---|---|
| Published objects, decoded | 2.48 GiB | 92.8 MiB | 92.8 MiB |
| Search structure on top | 262.4 MiB | none (rebuilt per Pod) | 7.83 MiB |
| Build | 3.85 s | | 234.9 ms + 47.5 ms |
| One DaemonSet changes | 3.30 s | | 41.3 ms |
| Search, Pod `small` | 332 ms | 2.52 s | 57 µs |
| Search, median of the 17 Pods | 316 ms | not run for all Pods | 112 µs |
| Search, slowest Pod | 665 ms | not run for all Pods | 1.95 ms |
| Same answer as exhaustive search | yes, where the scan ran | it is the reference | yes, up to 200,000 possible nodes and on random catalogs |

### 6.2 Where to store allocatable (`experiments/layouts/`)

**What it is.** In the `factorized` model each pool publishes the allocatable of every instance type it can launch, in its own status. That list is the bulk of the model's size ([section 1](#1-api--informer-footprint-expanded-offering-vs-factorized)). The experiment builds real JSON for five ways to store the same figures and measures size, decoded memory and the writes that four kinds of change cause:

| Layout | Idea |
|---|---|
| Pool-owned | Each pool lists its own figures in its status. This is what `main` does. |
| Pool slices | The same list, cut into objects of at most 100 entries, the way an EndpointSlice relates to a Service. |
| Tables on InstanceType | Each instance type lists its allocatable once per distinct set of figures; a pool names its set. |
| Table object | One object per distinct set of figures, shared by every pool with that node configuration. |
| Table slices | A table object cut into slices of at most 100 entries, or one per machine family. |

It uses its own catalog: 968 instance types in 16 families of 60 (one of 68), four resources per entry. A narrow pool here has 60 instance types, not 22, so narrow figures are not comparable with section 1. "2 sets of figures" means the pools have two distinct node configurations between them.

**What it shows.** *Measured*:

Size at 128 and 1,000 broad pools (objects, JSON, decoded memory per watcher):

| Layout | 128 broad pools, 2 sets of figures | 128 broad pools, every pool its own figures | 1,000 broad pools, 2 sets of figures |
|---|---|---|---|
| No allocatable at all (baseline) | 1,096; 1.09 MiB; 2.23 MiB | 1,096; 1.09 MiB; 2.23 MiB | 1,968; 1.67 MiB; 3.41 MiB |
| Pool-owned | 1,096; 14.90 MiB; 92.23 MiB | 1,096; 14.90 MiB; 92.16 MiB | 1,968; 109.57 MiB; 706.12 MiB |
| Pool slices | 2,376; 15.33 MiB; 94.62 MiB | 2,376; 15.33 MiB; 94.61 MiB | 11,968; 112.92 MiB; 724.93 MiB |
| Tables on InstanceType | 1,096; 1.33 MiB; 3.61 MiB | 1,096; 14.57 MiB; 91.48 MiB | 1,968; 1.93 MiB; 4.81 MiB |
| Table object | 1,098; 1.31 MiB; 3.61 MiB | 1,224; 14.94 MiB; 92.27 MiB | 1,970; 1.91 MiB; 4.79 MiB |
| Table slices (at most 100 per object) | 1,116; 1.32 MiB; 3.68 MiB | 2,376; 15.34 MiB; 94.64 MiB | 1,988; 1.92 MiB; 4.85 MiB |

Writes at 128 broad pools with 2 sets of figures (number of writes; total size written):

| Layout | One pool's node configuration changes | Every pool gets a patch upgrade that changes no figure | Every figure changes | One instance type is added |
|---|---|---|---|---|
| Pool-owned | 1; 111.2 KiB | 0 | 128; 14,231 KiB | 129; 14,245 KiB |
| Pool slices | 10; 113.9 KiB | 0 | 1,280; 14,581 KiB | 129; 1,472 KiB |
| Tables on InstanceType | 969; 1,375 KiB | 0 | 4,000; 5,589 KiB | 1; 1.3 KiB |
| Table object | 2; 111.5 KiB | 0 | 132; 311.6 KiB | 3; 222.8 KiB |
| Table slices (at most 100 per object) | 11; 114.7 KiB | 0 | 168; 318.0 KiB | 3; 24.1 KiB |

- **Sharing is what saves memory.** When pools share node configurations, a shared layout cuts the allocatable data from about 90 MiB to about 1.4 MiB per watcher at 128 broad pools (92.23 MiB against 3.61 MiB including the baseline of 2.23 MiB). When every pool has figures of its own, nothing can be shared and all layouts cost the same.
- **Slicing saves no memory.** It makes one write smaller (adding an instance type) at the price of many more objects.
- **Pool-owned is the simplest layout and the right one while pools are few or narrow**; its cost shows with many broad pools. It is what `main` implements. The shared layouts are not implemented.
- A patch upgrade that leaves the figures unchanged writes nothing in any layout.

### 6.3 When to grow a planned node (`experiments/burstgrow/`)

**What it is.** While a planned node has not been launched, the scheduler can still change which instance type it asks for. A burst of Pods can therefore be handled Pod by Pod: join a planned node that has room, **grow** a planned node to a larger instance type of the same pool, zone and capacity type, or order a new node. The experiment compares four rules for the growing step, each decision confirmed by the real Filter plugins (`NodePorts` included):

| Rule | Grows a planned node when |
|---|---|
| No growing | never; each Pod that fits no planned node gets the cheapest node for itself |
| One Pod ahead | the grown node costs no more than the current node plus a separate node for this Pod |
| Always grow | any larger instance type takes the Pod. This is how the solver mirrored from Karpenter packs ([section 3](#3-in-process-burst-packing-4-30-and-2000-pods)). |
| Full-node rule | the price per Pod of a **full** node of the larger type is no worse than that of a full node of the current type |

**What it shows.** *Measured*: 2,000 Pods of 500m CPU and 1Gi on 10 broad pools, median of 5 runs, on two catalogs:

| Catalog | Rule | Nodes | Sizes | Total weight | Filter calls | Decisions | Per Pod |
|---|---|---|---|---|---|---|---|
| Price proportional to size | No growing | 2,000 | 2,000 × 1 CPU | 23.640 | 4,000 | 182.2 ms | 91 µs |
| | One Pod ahead | 667 | 667 × 2 CPU | 15.768 | 3,334 | 800.5 ms | 400 µs |
| | Always grow | 19 | 1 × 30, 18 × 56 CPU | 12.269 | 2,280 | 118.9 ms | 59 µs |
| | Full-node rule | 22 | 1 × 4, 21 × 48 CPU | **11.962** | 2,297 | 116.6 ms | 58 µs |
| Bigger machines cost 4% more per CPU with each doubling | No growing | 2,000 | 2,000 × 1 CPU | 23.640 | 4,000 | 178.2 ms | 89 µs |
| | One Pod ahead | 2,000 | 2,000 × 1 CPU | 23.640 | 4,000 | 2.93 s | 1.47 ms |
| | Always grow | 19 | 1 × 30, 18 × 56 CPU | 15.106 | 2,280 | 101.5 ms | 51 µs |
| | Full-node rule | 87 | 87 × 12 CPU | **14.110** | 2,522 | 78.4 ms | 39 µs |

- **"Always grow" lands on the same 19 nodes and the same weight (12.269) as both solvers on `main`.** It fills nodes up to the 110-Pod limit, past the point where a larger machine is worth it.
- **The full-node rule is cheapest on both catalogs**: 2.5% below "always grow" with proportional prices (11.962 against 12.269) and 6.6% below when large machines carry a premium (14.110 against 15.106) (*computed*). It stops growing where a full node of the next size would cost more per Pod.
- **"One Pod ahead" stalls**: it compares with one more small node, which is almost never dearer, so it stops at 2-CPU nodes or never grows at all.
- The rule's known regret is the last node of a burst, grown for Pods that never come: with 4 Pods on the catalog with a size premium it orders one 4-CPU node at 0.051 where four 1-CPU nodes cost 0.047.
- The decision times are not comparable with section 3: this experiment finds new nodes with a cheapest-first walk over the four lists, not with the solver.

### 6.4 Hard rules between Pods while nodes are being created (`experiments/whatif/`)

**What it is.** Some scheduling rules depend on where other Pods are: a topology spread constraint with `DoNotSchedule`, required Pod affinity and anti-affinity. A Pod planned onto a node that does not exist yet is not anywhere yet. The experiment plays the same arrivals under four designs with the real `PodTopologySpread` and `InterPodAffinity` plugins, and checks every bind against the real cluster state:

| Design | How planned Pods are treated |
|---|---|
| Counted | Planned Pods are part of what every scheduling pass sees, as if they had arrived. |
| Ignored | Planned Pods are invisible to rules between Pods. |
| What-if | The normal pass sees real nodes and real Pods only. When it fails, the plugin adds the planned Pods to a private copy of the scheduling state and uses that copy to choose between waiting for an existing node, joining a planned node, and ordering a new one. |
| What-if, two passes | What-if, and an existing node must also pass Filter with the planned Pods counted. |

**What it shows.** *Measured*, six traces: a hard zone spread with the planned node arriving and with it failing, required Pod affinity with the planned node arriving and failing, and Pod anti-affinity without and with room freeing up meanwhile.

| Design | Traces in which a hard rule ended up violated | Pods rejected by Filter when their node arrived (all six traces) | Nodes that arrived and stayed empty |
|---|---|---|---|
| Counted | 4 of 6 | 0 | 0 |
| Ignored | 0 of 6 | 6 | 1 |
| What-if | 0 of 6 | 1 | 1 |
| What-if, two passes | 0 of 6 | 0 | 0 |

- **Counting planned Pods as if they had arrived breaks hard rules.** A later Pod is bound to a real node on the strength of Pods that have not arrived, and may never arrive.
- **Ignoring them is safe but wasteful**: Pods are planned together onto a node that Filter then refuses them on, and they have to be planned again.
- **The what-if designs break no rule.** The one rejected Pod and empty node of the single-pass variant occur in the anti-affinity trace where room frees up on an existing node while the Pod waits; the second pass avoids it.

Cost of the what-if for one Pod, median of 51 runs (*measured*):

| Existing nodes | Planned Pods | Incoming Pod's rule | Normal scheduling pass | Adding every planned Pod to the copy | Per planned Pod |
|---|---|---|---|---|---|
| 10 | 1,995 | none | 37 µs | 134 µs | 0.07 µs |
| 10 | 1,995 | hard zone spread | 105 µs | 607 µs | 0.30 µs |
| 1,000 | 20,000 | none | 280 µs | 1.39 ms | 0.07 µs |
| 1,000 | 20,000 | hard zone spread | 975 µs | 6.61 ms | 0.33 µs |
| 1,000 | 20,000 | hard spread per node | 1.22 ms | 7.92 ms | 0.40 µs |
| 5,000 | 20,000 | Pod affinity to a zone | 6.91 ms | 7.68 ms | 0.38 µs |

Copying the scheduling state itself takes 1 to 51 µs. The cost is paid only by Pods that have such rules, and only when no existing node fits them.

On `main`, `karpenter-pure` refuses Pods with these rules and `karpenter-verified` checks them against the Pods already planned on the same claim only ([scheduler.md](0002-scheduler.md#2-the-three-implemented-modes)). The what-if is not implemented there.

### 6.5 Narrowing a planned node's requirements (`experiments/narrowing/`)

**What it is.** When a Pod that accepts only one zone joins a planned node that could still be launched in three, the node can either narrow to that zone (Karpenter's rule, and what the solvers on `main` do while a claim is held in memory) or keep its choices and leave the Pod to another node. Narrowing keeps Pods together; it also takes away the provider's fallback zones for every Pod already on the node. The experiment is a small model, not the scheduler: Pods with a CPU request and a set of accepted zones, 300 random arrival orders per workload.

**What it shows.** *Measured*, for 400 Pods that accept any zone plus 6 small Pods pinned to a zone, same price in every zone:

| Policy | Total price: median [min .. max] | Nodes: median | Pods left with a single zone although they accept several: median [min .. max] |
|---|---|---|---|
| Always narrow, arrival order | 2.508 [2.448 .. 2.616] | 5 | 394 [146 .. 400] |
| Always narrow, largest Pods first | 2.520 [2.520 .. 2.520] | 6 | 19 [19 .. 19] |
| Narrow only if the price allows it, arrival order | 2.508 [2.448 .. 2.616] | 5 | 394 [146 .. 400] |
| Never narrow | 2.520 [2.448 .. 2.640] | 7 | 146 [4 .. 347] |
| Never narrow; try the most open node first; a Pod that accepts more than a node lists may fill it but not grow it | 2.472 [2.460 .. 2.556] | 9 | 4 [0 .. 6] |

- With narrowing in arrival order, six pinned Pods can take the fallback zones away from almost all 400 others.
- A price check does not prevent it when zones cost the same: it produced the same claims as always narrowing in 300 of 300 arrival orders.
- The three price-free rules in the last row keep nearly every Pod's zones open at the lowest median price, with more and smaller nodes.

The test prints the same table for five more workloads.
