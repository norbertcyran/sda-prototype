# Design experiments

Self-contained Go tests that reproduce the measurements behind the design
decisions of this prototype. They only read the production packages
(`api/`, `provider/`, `scheduler/`); nothing here is part of the scheduler or
the provider.

Every package has two modes:

- **Fast correctness tests**, run by a plain `go test ./...`. They take
  seconds and check that each experiment still shows what it showed.
- **Full-scale measurements**, skipped unless `SDA_EXPERIMENTS=1`. They log
  markdown tables (run with `-v`) and can take minutes and gigabytes.

```sh
go test ./experiments/...                                   # fast mode, every experiment
SDA_EXPERIMENTS=1 go test -count=1 -v -timeout 2h ./experiments/<name>/
```

To build without network access, point `GOPROXY` at the module cache as
`hack/lib.sh` does with `SDA_OFFLINE=1`.

| Experiment | Question | Fast mode | Full mode |
|---|---|---|---|
| [`simpleindex`](#simpleindex) | Can four plain lists answer "cheapest new node for this pod" exactly, at up to 1,000 pools? | ~12 s, 1.2 GiB | ~1 min, 1.9 GiB |
| [`whatif`](#whatif) | How do hard rules between pods stay unbroken while some pods sit on nodes that don't exist yet, and what does that cost? | ~5 s, 160 MiB | ~10 s, 0.8 GiB |
| [`burstgrow`](#burstgrow) | When should a burst grow a planned node instead of ordering another? | ~8 s, 0.8 GiB | ~25 s, 1 GiB |
| [`layouts`](#layouts) | Where should per-pool allocatable live in the API? | ~6 s | ~1 min, 1.7 GiB |
| [`narrowing`](#narrowing) | Should a planned node's requirements narrow as pods join it? | ~2 s | (fast mode is complete) |

`internal/testkit` holds what they share: synthetic catalogs shaped like
node auto-provisioning (968 instance types in 44 families of 22 sizes, 4
zones, on-demand and spot; pools that offer every type, one family or one
type; the last fifth of the pools tainted and labeled for dedicated
workloads), the 17 test pods, a scheduler framework with the real
TaintToleration, NodeAffinity, NodeResourcesFit and NodePorts plugins, virtual
nodes with their DaemonSet pods, and measuring helpers.

## simpleindex

To find the cheapest new node for a pod among every (pool, instance type,
zone, capacity type), the index keeps four plain lists, the ones the
scheduler's `Catalog` already has: instance types with their labels and
capacity; places (zone and capacity type); offerings, an instance type at
some places for one price, sorted cheapest first; and pools with their
labels, taints, allowed places and, per instance type, the allocatable left
after the DaemonSets that certainly run there. A search splits the pod's
node selector and required terms by which list sets each label, ticks the
acceptable entries of each list once, and walks the offerings cheapest first;
the first candidate the real Filter plugins accept is the answer. `index.go`
is the index (about 220 lines of search and DaemonSet accounting, plus
updates for one pool or the DaemonSets).

Fast mode checks the index against brute force (every candidate, cheapest
first, a resource precheck and Filter) on 40 random catalogs × 150 random
pods, with hostname and node-name selectors, labels that both types and pools
set, GPUs and scoped DaemonSets; checks DaemonSets selected by label; and
checks that updating one pool or the DaemonSets answers as a rebuild does.

Full mode (`TestScale`) runs the 17 test pods at 10, 128 and 1,000 pools,
narrow and broad, plus 1,000 single-type pools (up to 7,744,000 possible
nodes), and checks answers against brute force up to 200,000 nodes:

| | 10 narrow | 10 broad | 128 narrow | 128 broad | 1,000 single | 1,000 narrow | 1,000 broad |
|---|---|---|---|---|---|---|---|
| Possible nodes | 1,760 | 77,440 | 22,528 | 991,232 | 8,000 | 176,000 | 7,744,000 |
| Index heap | 0.23 MiB | 0.84 MiB | 1.37 MiB | 7.7 MiB | 8.2 MiB | 9.4 MiB | 62 MiB |
| Search, small pod | 58 µs | 47 µs | 50 µs | 53 µs | 86 µs | 81 µs | 87 µs |

Most pods take one Filter call, or none when nothing fits. The slowest pod is
the one that excludes 871 instance types with a `NotIn` (about 1.7 ms at
every scale). Updating one broad pool takes about 0.15 ms; one DaemonSet
change about 0.27 s at 1,000 broad pools. Building the index takes about
0.3 s at 1,000 broad pools on top of folding the objects into the catalog
(about 1.7 s).

```sh
go test -count=1 -v ./experiments/simpleindex/
SDA_EXPERIMENTS=1 go test -count=1 -run TestScale -v ./experiments/simpleindex/
```

## whatif

A pod planned on a node that doesn't exist yet hasn't arrived anywhere. If
the normal scheduling pass counted it, a later pod could be bound to a real
node on the strength of a pod that never arrives, and a hard rule (a
`DoNotSchedule` spread, required pod affinity) could end up broken. The
experiment plays the same arrivals under four designs with the real
PodTopologySpread, InterPodAffinity, NodeResourcesFit, NodeAffinity,
TaintToleration and NodePorts plugins:

- *counted*: planned pods are in the snapshot every pass sees;
- *ignored*: planned pods are invisible to rules between pods;
- *what-if* (proposed): the normal pass sees real nodes only; when it fails,
  PostFilter adds every planned pod to a copy of the cycle state and uses it
  to choose between waiting for a real node, joining a planned node and
  ordering a new one;
- *what-if, two passes*: what-if, and a real node must also pass Filter with
  the planned pods counted.

Fast mode runs four traces and checks every bind against the real cluster
state alone: zone spread with the planned node succeeding and failing,
required pod affinity, and pod anti-affinity. The what-if designs never break
a rule; *counted* does, which keeps the traces honest. Run with `-v` to see
each trace event by event.

Full mode (`TestWhatIfCost`) measures what the what-if costs one pod in
PostFilter: about 0.2–0.35 µs per planned pod, e.g. 6.6 ms with 20,000
planned pods and 1,000 real nodes, paid only by pods with hard rules between
pods and only when no real node fits.

```sh
go test -count=1 -v ./experiments/whatif/
SDA_EXPERIMENTS=1 go test -count=1 -run TestWhatIfCost -v ./experiments/whatif/
```

## burstgrow

A burst of pods that fit no real node is decided pod by pod: join a planned
node with room, grow a planned node that hasn't launched to a bigger type of
the same pool, zone and capacity type, or order the cheapest node the pod
fits. Every choice is confirmed by the real Filter plugins, NodePorts
included. Four growth rules are compared on two catalogs, one priced in
proportion to size and one where bigger machines cost 4% more per CPU with
each doubling:

- no growing;
- grow if the grown node costs no more than the current one plus a node for
  this pod alone ("one pod ahead");
- always grow;
- grow only while the price per pod of a *full* node of the new type is no
  worse (proposed).

Fast mode pins the 4- and 30-pod results on both catalogs, and checks that
pods with the same host port never share a node (DaemonSet ports included)
and that mixed workloads are placed safely. On these 3-pool catalogs the
decisions are the same as on 10 pools.

Full mode runs 2,000 pods of 500m CPU and 1 GiB on 10 broad pools:

| Catalog | No growing | One pod ahead | Always grow | Full-node rule |
|---|---|---|---|---|
| Price in proportion to size | 2,000 × 1 CPU, cost 23.64 | 667 × 2 CPU, 15.77 | 1 × 30 + 18 × 56 CPU, 12.27 | 1 × 4 + 21 × 48 CPU, **11.96** |
| +4% per CPU per doubling | 2,000 × 1 CPU, 23.64 | 2,000 × 1 CPU, 23.64 | 1 × 30 + 18 × 56 CPU, 15.11 | 87 × 12 CPU, **14.11** |

Deciding the 2,000 pods with the full-node rule takes about 0.1 s and 2,300
Filter calls. The rule's only regret is the burst's last node, grown for
pods that never came: with 4 pods and the size premium it costs 0.051
against 0.047 for four 1-CPU nodes.

```sh
go test -count=1 -v ./experiments/burstgrow/
SDA_EXPERIMENTS=1 go test -count=1 -run TestBurstOf2000 -v ./experiments/burstgrow/
```

## layouts

Each pool must publish the allocatable of every instance type it can
launch. The experiment compares five ways to store it, on a catalog of 968
instance types:

- *pool-owned*: in each pool's status (what the prototype does);
- *pool slices*: the same, split into several objects per pool, like
  EndpointSlices;
- *instance type tables*: tables of figures in each instance type's status,
  named by the pools;
- *table object*: one object per distinct set of figures, shared by every
  pool that has it;
- *table slices*: table objects split into slices.

It records the wire JSON, the decoded heap per watcher and the writes for
four events: one pool changes, a patch upgrade, a formula change on every
pool, and a new instance type. Object counts, sizes and writes are
deterministic and equal the recorded figures exactly; heap is within about
1%. At 128 broad pools, pool-owned allocatable takes 90 MiB of heap per
watcher and the shared layouts about 1.4 MiB; slicing saves no memory; a
patch upgrade that doesn't change the figures writes nothing in any layout.

```sh
go test -count=1 -v ./experiments/layouts/
SDA_EXPERIMENTS=1 go test -count=1 -v ./experiments/layouts/
```

## narrowing

A model of planned nodes and zones, not the scheduler: pods have a CPU
request and a set of zones they accept; a planned node lists the zones every
pod on it accepts, and can be narrowed or grown while it is held. It compares
always narrowing, narrowing guarded by price, never narrowing, and a set of
three price-free rules (a planned node's requirements never change; try the
most open node first; a pod that accepts more than a node lists may fill its
room but not grow it), over 300 arrival orders of six workloads.

It is a port of a Python model and reproduces it exactly, including
Python's random number generator, so every figure equals the original run.
It shows that the price guard behaves like always narrowing whenever several
zones cost the same (300 of 300 orders on the first workload), leaves many
pods with a single zone, and depends on arrival order, while the three rules
keep pods' zones open at the lowest or equal median price.

```sh
go test -count=1 -v ./experiments/narrowing/
```
