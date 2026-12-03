# Provider Implementation

This document explains the capacity provider of the prototype: what it publishes, how it turns a `NodeClaim` into a node, and why it is built the way it is.

> **Other documentation:** [API Overview](0001-api.md) · [Scheduler Implementation](0002-scheduler.md) · [Benchmarks & Reproduction Guide](0004-benchmarks.md)

---

## 1. What the provider does, and what it does not

Kubernetes node autoscalers that exist today, such as Cluster Autoscaler and Karpenter, watch pending Pods and decide themselves which nodes to add. To do that they carry their own copy of the scheduler's rules and simulate where Pods would fit. In Scheduler-Driven Autoscaling (SDA) that decision moves into `kube-scheduler` (see [api.md](0001-api.md#1-why-scheduler-driven-autoscaling-exists)). What is left outside the scheduler is a **capacity provider** with two jobs:

1. **Publish facts.** Tell the scheduler which nodes could be created: instance types, zones, capacity types (for example on-demand and spot), the labels and taints such nodes carry, how much room they have (`allocatable`) and what they cost relative to each other (`weight`).
2. **Fulfill orders.** When the scheduler creates a `NodeClaim`, create one node for it and report what was created.

The provider in this repository **never looks at a Pod**. It does not list or watch Pods, it runs no scheduling rules, and it does not decide how many nodes are needed. It matches label requirements against its own catalog and compares resource quantities. Everything else is the scheduler's job.

The provider here is a test provider. It does not talk to a cloud. It creates `Node` objects that [kwok](https://kwok.sigs.k8s.io/) keeps alive: kwok is a Kubernetes SIG project that plays the kubelet for fake nodes, marks them `Ready` and "runs" the Pods bound to them. That is enough to exercise the whole contract between scheduler and provider on a laptop.

```mermaid
flowchart LR
  CFG["Provider config"]
  subgraph Provider["Capacity provider"]
    PUB["Publisher"]
    ACT["NodeClaim actuator"]
  end
  subgraph API["API server"]
    CAP["Capacity objects"]
    NC["NodeClaim"]
    NODE["Node"]
  end
  SCHED["kube-scheduler"]
  KWOK["kwok"]

  CFG --> PUB
  CFG --> ACT
  PUB -->|"creates, updates"| CAP
  CAP -->|"watched by"| SCHED
  SCHED -->|"creates, updates"| NC
  NC -->|"watched by"| ACT
  ACT -->|"creates"| NODE
  ACT -->|"writes status"| NC
  KWOK -->|"marks Ready"| NODE
  NODE -->|"watched by"| SCHED
```

In the diagram, the provider is one process, configured by one YAML file. *Capacity objects* are `Offering`s, or `InstanceType`s and `CapacityPool`s, depending on the capacity model ([section 3](#3-the-publisher-two-capacity-models-from-the-same-file)). On the scheduler's side it is the `PotentialCapacity` plugin that watches them, creates `NodeClaim`s and later raises their requests.

| Code | What it is |
|---|---|
| [provider/cmd/provider/main.go](../provider/cmd/provider/main.go) | The binary: loads the config, starts one publisher and the actuator |
| [provider/pkg/config/config.go](../provider/pkg/config/config.go) | The config file: parsing, validation, and the one function that renders a node |
| [provider/pkg/publish/](../provider/pkg/publish) | The two publishers, one per capacity model |
| [provider/pkg/actuator/actuator.go](../provider/pkg/actuator/actuator.go) | The `NodeClaim` controller |

---

## 2. One config file is the source of truth

Everything the provider knows comes from one YAML file. [provider/config/demo.yaml](../provider/config/demo.yaml) is the one used by the demo scenarios; this is a shortened copy:

```yaml
zones: [zone-a, zone-b]

instanceTypes:
- {name: s-2, cpu: "2", memory: 8Gi, price: 0.10}
- {name: s-4, cpu: "4", memory: 16Gi, price: 0.20}
- {name: s-8, cpu: "8", memory: 32Gi, price: 0.40}

pools:
- name: general                      # on-demand, both zones
  instanceTypes: [s-2, s-4, s-8]
  reserved: {cpu: 100m, memory: 512Mi}
  provisioningDelay: 5s
- name: batch                        # cheaper spot capacity, but tainted
  instanceTypes: [s-2, s-4, s-8]
  zones: [zone-a]
  capacityTypes:
  - {name: on-demand, priceMultiplier: 1}
  - {name: spot, priceMultiplier: 0.3}
  labels: {workload: batch}
  taints:
  - {key: workload, value: batch, effect: NoSchedule}
  reserved: {cpu: 100m, memory: 512Mi}
  provisioningDelay: 5s
```

| Field | Meaning |
|---|---|
| `zones` | All zones. A pool uses all of them unless it lists its own. |
| `instanceTypes[]` | A machine shape: `name`, `cpu`, `memory`, `pods` (default 110) and the on-demand `price`. |
| `pools[]` | A set of nodes that share labels, taints and node configuration. |
| `pools[].instanceTypes`, `.zones`, `.capacityTypes` | What the pool may launch. A capacity type has a `priceMultiplier` relative to on-demand. Default: on-demand only. |
| `pools[].labels`, `.taints` | What every node of the pool carries. |
| `pools[].reserved` | Subtracted from the machine's capacity to get `allocatable`. It stands in for everything a real node configuration reserves (system and kubelet reservations, eviction thresholds). This is why the same instance type can have a different `allocatable` in two pools. |
| `pools[].provisioningDelay` | How long a node takes to appear after its claim was created. |
| `pools[].underDeliver` | Test hook that breaks the allocatable contract on purpose, see [section 5](#5-breaking-the-contract-on-purpose-underdeliver). |

### Why one function renders both what is advertised and what is created

The scheduler plans Pods onto nodes that do not exist yet. It can only do that if the node that later appears has at least the `allocatable` that was advertised. So the provider's most important property is that **advertised and delivered allocatable cannot drift apart**.

The prototype gets this by construction. `Config.Template(pool, instanceType)` ([config.go](../provider/pkg/config/config.go#L286-L320)) computes a node's labels, taints, capacity and allocatable (capacity minus `reserved`). The publishers call it to fill the capacity objects, and the actuator calls it to build the `Node`. There is no second code path that could compute a different number.

What breaks without this: if the published figure were maintained separately from the node configuration, a change to one and not the other would make the scheduler order nodes that are too small for the Pods planned on them. Scenario S6 shows what that looks like ([section 5](#5-breaking-the-contract-on-purpose-underdeliver)).

### What the config check rejects, and why

`validate` ([config.go](../provider/pkg/config/config.go#L185-L262)) runs at start-up and refuses the file if:

| Rule | Why |
|---|---|
| Instance type and pool names are unique and non-empty; pools name only known instance types and zones | Names are used as object names and label values. |
| CPU and memory are positive, prices are not negative, price multipliers are positive | A zero-sized node or a negative price would make "cheapest node that fits" meaningless. |
| **A capacity type has the same price multiplier in every pool** | In the `factorized` model the price of an instance type in a zone and capacity type is stored once, on the shared `InstanceType`, not per pool. A config where spot costs 0.3× in one pool and 0.5× in another could not be published in that model. The `expanded` API has a `weight` on every `Offering` and could express it; this provider keeps both models publishable from the same file. |
| Pool labels do not use keys the provider sets itself (instance type, OS, architecture, hostname, zone, pool, capacity type) | Those labels are derived, and the scheduler relies on them. |
| `reserved` does not exceed the capacity of any instance type of the pool | Allocatable would be negative. This is checked by rendering every (pool, instance type) once. |

---

## 3. The publisher: two capacity models from the same file

The prototype compares two ways to represent the same capacity in the API (the comparison itself is in [api.md](0001-api.md#3-capacity-representation-expanded-vs-factorized)). The provider can publish either; `--capacity-model` picks one.

| | `expanded` | `factorized` |
|---|---|---|
| Objects | One `Offering` per (pool, instance type, zone, capacity type) | One `InstanceType` per instance type, one `CapacityPool` per pool |
| Demo config (3 instance types, 5 pools) | 18 objects | 8 objects (3 + 5) |
| [burst.yaml](../provider/config/burst.yaml) (22 instance types, 4 zones, 2 capacity types, 10 pools) | 1,760 objects (22 × 4 × 2 × 10) | 32 objects (22 + 10) |
| Code | [expanded.go](../provider/pkg/publish/expanded.go) | [factorized.go](../provider/pkg/publish/factorized.go) |

Both publishers work the same way ([publish.go](../provider/pkg/publish/publish.go)):

1. Render the desired objects from the config (`Desired()`).
2. Create each one, or update it if it differs.
3. Delete objects that carry the provider's `app.kubernetes.io/managed-by` label and are no longer desired.
4. Repeat every 30 seconds.

Step 4 is there because the objects are the scheduler's only view of capacity: a manual edit or a lost write would otherwise stay wrong until the provider restarts. Step 3 uses a label, not a naming convention, so the provider never deletes capacity objects that something else created.

### `expanded`: one `Offering` per possible node shape

`Expanded.Desired` ([expanded.go](../provider/pkg/publish/expanded.go#L104-L146)) walks pools, their instance types, and each type's zones and capacity types, and emits one self-contained object for each combination:

| `Offering` field | Source |
|---|---|
| `metadata.name` | `<pool>.<instanceType>.<zone>.<capacityType>`, for example `general.s-4.zone-a.on-demand`. The name is for readability only; nothing parses it. |
| `spec.pool`, `spec.instanceType`, `spec.zone`, `spec.capacityType` | The combination |
| `spec.labels` | The instance type's own labels (instance type, OS, architecture) |
| `spec.template.labels`, `spec.template.taints` | The pool's labels and taints |
| `spec.capacity`, `spec.allocatable` | `Config.Template(pool, instanceType)` |
| `spec.weight` | On-demand price × the capacity type's multiplier |

**Why 16 writers and an explicit client rate limit.** One object per combination means many objects: [burst-10xbroad.yaml](../provider/config/burst-10xbroad.yaml) is 77,440 of them. Each object costs a read and then a create or an update, so writing them one after the other takes a long time. The publisher therefore writes with 16 workers ([expanded.go](../provider/pkg/publish/expanded.go#L36-L38)), and the binary sets the client's rate limit to 200 requests per second with a burst of 400 (`--kube-api-qps`, `--kube-api-burst`), high enough for the workers and low enough not to flood the API server. The number of writes is a property of the `expanded` model, not of this implementation; [benchmarks.md](0004-benchmarks.md#1-api--informer-footprint-expanded-offering-vs-factorized) counts them.

### `factorized`: a shared catalog plus pools that own their allocatable

`Factorized.Desired` ([factorized.go](../provider/pkg/publish/factorized.go#L112-L147)) emits two kinds:

- **`InstanceType`**, one per machine shape: its capacity, its own labels, and its `offerings`: every (zone, capacity type) in which *some* pool can launch it, each with its `weight`.
- **`CapacityPool`**, one per pool: `spec.requirements` list the instance types, zones and capacity types the pool may launch; `spec.template` holds the pool's labels and taints; and **`status.instanceTypes`** lists, for each instance type of the pool, the `allocatable` a node of that type has *in this pool* (again from `Config.Template`).

Three details matter here:

- **Instance types are written before the pools that name them, and deleted after.** A pool that names an instance type the scheduler has not seen yet would be offering nodes it cannot describe.
- **A pool's status is written in a second request.** `status` is a subresource in Kubernetes and cannot be written together with `spec`. Until the status is there the pool lists no allocatable, and the scheduler does not offer its instance types. So a half-published pool is invisible, not wrong.
- **The publisher only replaces `status.instanceTypes`** ([factorized.go](../provider/pkg/publish/factorized.go#L90-L109)). The status also has fields for unavailability and conditions that are meant to be written by whoever observes a failed launch; the periodic publish must not wipe them.

### How many objects will be published

```sh
go run ./provider/cmd/provider --config=provider/config/burst.yaml --capacity-model=expanded --count-offerings
```

`--count-offerings` prints the number of objects the config publishes under the chosen model and exits. [hack/burst.sh](../hack/burst.sh) uses it to wait until the catalog is complete before it starts a measurement.

---

## 4. The actuator: from `NodeClaim` to `Node`

A `NodeClaim` is the scheduler's order for exactly one node ([api.md](0001-api.md#2-nodeclaim-sdax-k8siov1alpha1) describes every field). The actuator is a controller that watches claims and moves each one through these phases:

```mermaid
stateDiagram-v2
  state "no phase yet" as New
  [*] --> New: claim created
  New --> Failed: no offering fits
  New --> Pending: delay not over
  New --> Launched: Node created
  Pending --> Failed: requests no longer fit
  Pending --> Launched: Node created
  Launched --> Ready: Node Ready and large enough
  Ready --> [*]
  Failed --> [*]
```

A claim fails at once when no offering of its pool satisfies it, or later when the scheduler has raised its requests beyond every offering. The `Node` is created as soon as the provisioning delay is over. The claim becomes `Ready` when the `Node` is `Ready` and its allocatable covers the claim's requests.

Each pass of `Reconcile` ([actuator.go](../provider/pkg/actuator/actuator.go#L99-L170)) does the following for a claim that is not launched yet.

### Step 1: pick the offering

`resolve` ([actuator.go](../provider/pkg/actuator/actuator.go#L185-L225)) looks at every (instance type, zone, capacity type) of the claim's pool and keeps those where:

- the labels a node would have satisfy **`spec.requirements`**, and
- the advertised allocatable covers **`spec.resources.requests`**.

Among those it takes the cheapest. Ties are broken by instance type name, then zone, then capacity type, so the choice is deterministic.

Why the claim leaves a choice at all: the scheduler may list several instance types, zones and capacity types in `spec.requirements`, because several of them fit the Pods it planned. Which of them is actually obtainable at this moment is something only the provider can know. The scheduler states what is acceptable; the provider picks. The scheduler's `expanded` solvers sort their candidates by the same key, so the offering they expect is the one the provider picks. (The `factorized` planner in this prototype names exactly one instance type, zone and capacity type, so there is nothing left to pick.)

If nothing qualifies, the claim becomes `Failed` at once, with the reason on its `Launched` condition:

| Reason | Meaning |
|---|---|
| `UnknownPool` | `spec.pool` names no pool of this provider. |
| `InvalidRequirements` | `spec.requirements` cannot be parsed as a label selector. |
| `NoOffering` | No offering of the pool satisfies the requirements. |
| `RequestsExceedAllocatable` | Offerings satisfy the requirements, but none has room for the requests. |

Failing fast matters: Pods are waiting for this claim. The scheduler reacts to `Failed` by letting them plan again ([scheduler.md](0002-scheduler.md)). The actuator never retries a failed claim and never substitutes something the scheduler did not ask for.

### Step 2: wait out the provisioning delay

Real machines take time to start. The config's `provisioningDelay` imitates that: until it has passed since the claim's creation, the claim is `Pending` and the controller asks to be called again when the delay is over.

The delay is useful to the scheduler. While a claim is `Pending`, the scheduler's `expanded` solvers may plan more Pods onto it and raise `spec.resources.requests` (the `factorized` planner in this prototype never raises them). Step 1 runs again on every pass, so the offering is chosen against the requests as they are **when the node is created**, not as they were when the claim was written.

### Step 3: create the node and report what was launched

`newNode` ([actuator.go](../provider/pkg/actuator/actuator.go#L271-L295)) builds the `Node`:

| Node field | Value | Why |
|---|---|---|
| `metadata.name` | The claim's name | The scheduler nominated the waiting Pods to this name (`pod.status.nominatedNodeName`). The Pods bind as soon as a node of that name is ready. |
| Labels, taints | Rendered from the provider's own pool configuration, plus zone, capacity type and hostname | The provider is the authority on what its nodes look like. `spec.labels` and `spec.taints` on the claim only record what the scheduler planned with. |
| `status.capacity`, `status.allocatable` | From the config (kwok has no real machine to measure) | |
| Owner reference | The claim | Deleting a claim deletes its node. |
| `kwok.x-k8s.io/node` annotation | `fake` | Marks the node as kwok's to manage. |

Then it writes the claim's status in one update:

| Status field | Value | Why the scheduler needs it |
|---|---|---|
| `phase` | `Launched` | The node object exists; it may not be ready. |
| `resolved` | The instance type, zone and capacity type picked in step 1 | The claim may have listed several. From now on the scheduler packs further Pods against this one. |
| `allocatable` | The allocatable the provider advertises for that offering | The room the scheduler may still plan with before the `Node` object reports it. |
| `observedGeneration` | The claim's `metadata.generation` at launch | Tells the scheduler which version of `spec.resources.requests` the node was sized for. If the scheduler raised the requests after that, the node may be too small for the Pods that joined last, and the scheduler has to check. Without this field the scheduler could not tell "the provider saw my update" from "the provider launched just before it". |
| `nodeName`, `providerID` | The node's name; `kwok://<claim name>` | Links claim, node and instance. |

### Step 4: mark the claim `Ready`

`markReady` ([actuator.go](../provider/pkg/actuator/actuator.go#L230-L244)) sets the phase to `Ready` only when both hold:

- the `Node` has the `Ready` condition, and
- the **node's own** `status.allocatable` covers `spec.resources.requests`.

The second condition is the contract check. A node that came up smaller than promised leaves its claim at `Launched`. It also leaves room for resources that appear on a node only after it is ready, such as devices registered by a plugin: the claim stays `Launched` until they are there.

### Why the controller ignores most `Node` events

The actuator owns the nodes it creates, so by default every change to such a node would trigger a reconcile of its claim. The controller filters these events ([actuator.go](../provider/pkg/actuator/actuator.go#L73-L95)) and reacts only when a node **becomes ready** or its **allocatable changes** while ready.

What breaks without the filter: creating the node produces a node event immediately. That event would trigger a reconcile of the claim before the controller's cache has seen the status update that says `Launched`. The controller would see a claim that looks unlaunched and run the launch steps again on stale data: the node already exists, and the status write is rejected as a conflict and retried. Nothing is lost, but every launch would cost a wasted pass and an error in the log.

---

## 5. Breaking the contract on purpose: `underDeliver`

"Allocatable is a lower bound the provider guarantees" is the central contract of the design, so the prototype needs a way to break it and watch what happens.

```yaml
- name: underdeliver
  instanceTypes: [s-4, s-8]
  zones: [zone-a]
  reserved: {cpu: 100m, memory: 512Mi}
  underDeliver: {resources: {memory: 2Gi}, nodes: 1}
```

With `underDeliver`, the provider keeps **advertising** the normal allocatable, but the first `nodes` nodes of the pool are **created** with that much less (`nodes: 0` means every node). `Config.Delivered` ([config.go](../provider/pkg/config/config.go#L326-L347)) is `Config.Template` with the shortfall applied; only the actuator calls it. The claim's `status.allocatable` still reports the advertised figure, because a provider that under-delivers by mistake does not know that it does.

"The first N nodes" is counted by listing the pool's nodes from the API server each time, not by a counter in memory ([actuator.go](../provider/pkg/actuator/actuator.go#L252-L267)). That keeps the actuator stateless: the count survives a provider restart and resets when the nodes are deleted, so the scenario can be repeated.

Scenario S6 of [hack/demo.sh](../hack/demo.sh) uses this pool with a Pod that requests 14Gi. In the verified run ([benchmarks.md](0004-benchmarks.md#5-correctness--equivalence-tests)) the first node came up with 13824Mi of allocatable memory against the advertised 15872Mi. Its claim stayed `Launched`, the Pod did not fit, the scheduler ordered a second node of the same type, and that one delivered 15872Mi and took the Pod. The same happened under both capacity models.

What this does not cover: the provider does not learn from the shortfall. It keeps advertising the same figure, so with `nodes: 0` the scheduler would keep ordering nodes that are too small. Detecting a broken promise and lowering the advertised allocatable is future work.

---

## 6. What the test provider leaves out

- **No stock-outs.** Every launch succeeds. The capacity APIs have fields to mark an offering unavailable until a given time, and the scheduler's `expanded` solver skips offerings marked that way, but nothing in this provider writes them.
- **No retries, cancellation or scale-down.** A `Failed` claim stays failed; a `Ready` claim is never revisited; nodes are only removed when their claim is deleted.
- **No limits or quotas** per pool.
- **Prices are static** and the same for a capacity type in every pool ([section 2](#what-the-config-check-rejects-and-why)).
- **One provider.** Nothing coordinates several providers serving the same cluster.

---

## 7. What a real cloud provider would do differently

The contract stays the same; only the two ends change.

| Part | Test provider | Real provider |
|---|---|---|
| Catalog | A YAML file | The cloud's catalog of machine types, zones and prices, combined with the provider's node pool or node class configuration |
| Advertised `allocatable` | Capacity minus `reserved` | The provider's own formula for what the operating system image, kubelet configuration and system daemons reserve on each machine type. It must be a lower bound: advertise what every node is guaranteed to have, not what a typical node has. |
| Picking the offering | Cheapest that satisfies the claim | The same rule, applied to what can actually be obtained. A claim that lists several instance types and zones maps naturally onto cloud APIs that accept a list of acceptable machine types and locations and return one instance. |
| Creating the node | A `Node` object for kwok | A virtual machine that boots, joins the cluster and registers under the claim's name |
| Reporting | `status.resolved`, `status.allocatable`, `status.observedGeneration` | The same fields. `observedGeneration` is the generation whose requests were used to size the machine. |
| Failure | Never happens after step 1 | Out of stock, quota exceeded, boot timeout: set the claim to `Failed` with a reason so the scheduler re-plans, and mark the offering unavailable for a while so it is not ordered again immediately |

Two points are worth stating explicitly:

- **The provider still never simulates scheduling.** Everything above is catalog lookup, label matching and arithmetic on resource quantities. Taints and tolerations, affinity, topology spread, volumes and any custom scheduler plugin are evaluated by `kube-scheduler` alone, against a virtual node built from what the provider published.
- **The node must come up under the claim's name.** The prototype relies on it, because the waiting Pods are nominated to that name. A provider that cannot choose node names would need the scheduler to follow `status.nodeName` instead; the field exists for that, but the prototype always sets it to the claim's name.

---

## 8. Running and testing the provider

`make run` starts the provider together with kwok and the scheduler ([hack/run-local.sh](../hack/run-local.sh)). Its flags:

| Flag | Default | `hack/run-local.sh` variable | Meaning |
|---|---|---|---|
| `--config` | `provider/config/demo.yaml` | `PROVIDER_CONFIG` | The config file |
| `--capacity-model` | `expanded` | `CAPACITY_MODEL` | `expanded` or `factorized` |
| `--kube-api-qps`, `--kube-api-burst` | `200`, `400` | `KUBE_API_QPS`, `KUBE_API_BURST` | Client rate limits |
| `--count-offerings` | `false` | | Print the number of objects the config publishes and exit |

Unit tests, no cluster needed:

```sh
go test ./provider/...
```

They cover the config rules (`TestParseRejectsInvalidConfigs`, `TestTemplate`, `TestDelivered`), both publishers against a fake API server (`TestExpandedPublish`, `TestFactorizedPublish`) and the actuator's lifecycle (`TestReconcileWaitsForProvisioningDelay`, `TestReconcileResolvesOpenRequirements`, `TestReconcileFailsUnofferedClaims`, `TestReconcileMarksReady`, `TestReconcileUnderDelivers`). The end-to-end scenarios that exercise the provider on a real API server are described in [benchmarks.md](0004-benchmarks.md#5-correctness--equivalence-tests).
