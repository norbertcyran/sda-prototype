# Scheduler Implementation

This document explains how the `PotentialCapacity` plugin integrates into `kube-scheduler`, why each scheduling-cycle mechanism exists, how the three implemented planning modes work, and how the next-step indexing and packing designs on branch `design-experiments` extend the `factorized` model.

> **Other documentation:** [API Overview](0001-api.md) · [Provider Implementation](0003-provider.md) · [Benchmarks & Reproduction Guide](0004-benchmarks.md)

---

## 1. How `PotentialCapacity` Integrates Into `kube-scheduler`

`PotentialCapacity` ([plugin.go](../scheduler/pkg/potentialcapacity/plugin.go)) is a standard out-of-tree `kube-scheduler` v1.37 plugin implementing `PostFilterPlugin`, `PreEnqueuePlugin`, and `EnqueueExtensions`—requiring **zero changes to the core `kube-scheduler` framework**.

```mermaid
flowchart TD
  Q["Scheduling queue"] --> PE{"PreEnqueue gate"}
  PE -->|"claim's Node not ready"| HOLD["Pod stays parked"]
  PE -->|"otherwise"| NORM["Filter and Score on real Nodes"]
  NORM -->|"fits a Node"| BIND["Bind"]
  NORM -->|"fits none"| DP["PostFilter: DefaultPreemption"]
  DP -->|"victims found"| NOM1["Nominate existing Node"]
  DP -->|"cannot help"| PC["PostFilter: PotentialCapacity"]
  PC -->|"already on a claim"| WAIT["Keep the nomination"]
  PC -->|"plan the Pod"| OPEN{"Can an open claim take it?"}
  OPEN -->|"yes, as it is"| JOIN["Join the claim"]
  OPEN -->|"yes, as a larger node"| GROW["Grow the claim"]
  OPEN -->|"no"| NEW{"Does a new node fit?"}
  NEW -->|"yes"| ADD["Open a new claim"]
  NEW -->|"no"| UNS["Pod stays unschedulable"]
  JOIN --> NOM2["Nominate the claim's name"]
  GROW --> NOM2
  ADD --> NOM2
  NOM2 --> Q
  HOLD -.->|"claim or Node event"| Q
```

How to read the diagram:

- **Parked** means the Pod stays in the unschedulable queue and is woken only by an event on its own claim or Node: the Node becomes Ready, or the claim fails or is deleted.
- **Keep the nomination:** a Pod that already waits for an unready claim is nominated to the same claim name again and stays unschedulable.
- **Plan the Pod** ends in one of three ways: the Pod joins an open claim, an open claim grows to take it, or a new claim is added.
  - **Can an open claim take it?** An open claim is a `NodeClaim`, written or still held in memory, whose Node is not Ready yet. The planner takes the first open claim that can hold the Pod together with the Pods already planned on it.
  - **Join the claim:** the node the claim is heading for has room for the Pod as it is.
  - **Grow the claim:** the claim has room only as a larger node. Its `spec.resources.requests` rise to include the new Pod, and the provider launches the cheapest of the claim's offerings that covers them. A claim can grow until the provider has launched its node. After that, a Pod can only join.
  - **Open a new claim:** no open claim can take the Pod, so the planner looks for a new potential node in the capacity catalog. How it searches depends on the mode ([Section 2](#2-the-three-implemented-modes)).
  - **Pod stays unschedulable:** the planner finds no potential node for the Pod either. The plugin nominates nothing, and `kube-scheduler` retries the Pod later as it does any unschedulable Pod.
- **Nominate the claim's name:** the plugin returns `NominatingInfo`, and `kube-scheduler` sets `pod.status.nominatedNodeName` to the claim's name.
- **Where the two planners differ:** only the `expanded` planner grows claims. It keeps every offering that still holds a claim's Pods, so join and grow are a single check. The `factorized` planner on `main` is a baseline scan that pins each claim to one instance type, zone and capacity type when it writes it: a Pod can join such a claim, but the claim never grows.

### Why Each Integration Mechanism Exists

1. **`PostFilter` ordered after `DefaultPreemption` ([scheduler-config.yaml](../scheduler/config/scheduler-config.yaml)):**
   `PotentialCapacity` is appended after `DefaultPreemption` in `profiles[].plugins.postFilter.enabled`. That means existing cluster capacity is always tried first, and lower-priority Pods are preempted before ordering new cloud VMs—matching how Kubernetes autoscaling behaves today without modifying the scheduling cycle. Because `DefaultPreemption` clears `pod.status.nominatedNodeName` when preemption fails, `PotentialCapacity` explicitly re-returns the existing claim name whenever a Pod is already waiting on an unready claim ([plugin.go:342-358](../scheduler/pkg/potentialcapacity/plugin.go#L342-L358)).
   - **Trade-off:** Potential nodes never compete directly with existing nodes in `Filter`/`Score`. They are considered only after a Pod fails on all existing nodes and preemption cannot help. The alternative that would lift this, and why it was ruled out, is described [below](#considered-alternative-cached-potential-nodes-in-the-main-scheduling-cycle).

2. **Skipping Pods that new nodes cannot help ([plugin.go:330-340, 566-591](../scheduler/pkg/potentialcapacity/plugin.go#L330-L340)):**
   `PostFilter` exits immediately for: (a) already-bound Pods (`pod.Spec.NodeName != ""`), (b) Pods using Dynamic Resource Allocation (`len(pod.Spec.ResourceClaims) > 0`) (DRA support is skipped from the initial prototype), and (c) Pods pinned by name to specific nodes (`nodeSelector["kubernetes.io/hostname"]`, or every `OR` `nodeAffinity` term requiring `kubernetes.io/hostname` or `metadata.name` via `In`). Because newly provisioned nodes get fresh names generated by the scheduler/provider, ordering a new node can never satisfy a Pod pinned to an existing node's name.

3. **Why `pod.status.nominatedNodeName` is reused:**
   When `PotentialCapacity` plans a Pod on claim `nc-psvv9k4x`, it returns `PostFilterResult{NominatingInfo: {NominatedNodeName: "nc-psvv9k4x", NominatingMode: ModeOverride}}`. `kube-scheduler` records that nomination in its in-memory nominator and persists it to `pod.status.nominatedNodeName`. Reusing nominations provides three benefits for free:
   - `handle.RunFilterPluginsWithNominatedPods` automatically accounts for earlier Pods nominated to the same claim when testing whether another Pod fits.
   - Once the provider creates a `Node` named `nc-psvv9k4x`, `kube-scheduler` naturally prioritizes binding those nominated Pods to it.
   - Nominations survive a scheduler restart because both `NodeClaim`s and `pod.status.nominatedNodeName` are persisted in the API server.

4. **Cycle-snapshot readiness vs. informer readiness ([plugin.go:520-530](../scheduler/pkg/potentialcapacity/plugin.go#L520-L530)):**
   Inside `PostFilter`, the plugin checks whether a claim's Node is Ready using **`handle.SnapshotSharedLister().NodeInfos().Get(name)`** (`nodeReadyInCycle`), *not* the raw Node informer.
   - **What breaks without this:** When a claim's Node turns Ready, the Node informer updates slightly *before* the scheduling cycle takes its next snapshot. If a Pod wakes up and runs in a cycle whose snapshot still sees the Node as `NotReady`, normal `Filter` rejects the Node and hands the Pod to `PostFilter`. If `PostFilter` checked the informer (seeing `Ready`), it would assume `Filter` rejected the real Ready node (as in an under-delivery shortfall) and order a **duplicate `NodeClaim`**! Checking the cycle snapshot ensures `PostFilter` judges readiness on the exact same view that `Filter` just saw.

5. **`PreEnqueue` gate and event wakeups ([preenqueue.go](../scheduler/pkg/potentialcapacity/preenqueue.go)):**
   While a VM is booting (seconds to minutes), hundreds of unrelated cluster events (other Pods binding, Nodes updating) normally flush unschedulable Pods back into the active scheduling queue. Without a gate, every waiting Pod is repeatedly evaluated against all existing nodes, fails on its non-existent nominated node, logs `Evaluation failed on nominated node`, and hits `PostFilter` again.
   - **How the gate works:** `PreEnqueue` checks `gatingClaim(pod)` (in-memory store first, falling back to `pod.status.nominatedNodeName` + `NodeClaim` lister after restart) and `nodeReadyInInformer(name)`. If the claim exists and its Node is not Ready, `PreEnqueue` returns `UnschedulableAndUnresolvable`, keeping the Pod parked out of the active queue in two map lookups and zero allocations.
   - **Measured payoff:** In live 2,000-Pod `kind` + `kwok` bursts, turning `PreEnqueue` ON drops scheduling attempts from `2.91–3.18` down to an exact **`2.00` attempts per Pod** (`1` plan + `1` bind), drops `scheduler.log` error lines from `1,608` / `2,117` down to **`2`**, and saves `490–503` `pods/status` PATCHes and `555–600` Event writes (see [benchmarks.md](0004-benchmarks.md#4-live-kind--kwok-end-to-end-bursts)).
   - **How gated Pods wake up:** `EventsToRegister` registers `nodeclaims.v1alpha1.sda.x-k8s.io` (`Update | Delete`) and `Node` (`Add | UpdateNodeCondition | UpdateNodeTaint | UpdateNodeAllocatable`—including `UpdateNodeTaint` because `nodeReady` checks `TaintNodeNotReady` and `TaintNodeUnreachable`). Each event uses `QueueingHintFn` (`isPodsClaim`) to wake only Pods waiting on that specific claim or Node (using `meta.Accessor(obj).GetName()` because `kube-scheduler`'s dynamic informer delivers `*unstructured.Unstructured` objects for CRDs). In addition, the plugin's own informer handlers call `handle.Activate` when a claim's Node turns Ready, fails, or is deleted. This is essential when a Node arrives smaller than the provider promised. Demo scenario S6 ([benchmarks.md](0004-benchmarks.md#5-correctness--equivalence-tests)) produces exactly that: a pool advertises `15872Mi` of allocatable memory for an instance type but delivers its first node with `2Gi` less, so the `14Gi` Pod that waits for this node does not fit it. `NodeResourcesFit`'s queueing hint sees a new node that cannot hold the Pod and would leave the Pod asleep until some unrelated event; `Activate` wakes it at once, `Filter` rejects the node, and `PostFilter` orders a replacement.
   - **Lock ordering:** `PreEnqueue` and `QueueingHintFn` run while `kube-scheduler` holds its scheduling-queue lock, and `handle.Activate` acquires that same queue lock. Therefore `gatingClaim` uses a dedicated lock (`podMu`) separate from the claim store lock (`mu`), and the plugin **never calls `handle.Activate` or any API client method while holding `store.mu`** ([inflight.go](../scheduler/pkg/potentialcapacity/inflight.go), [plugin.go:306-316](../scheduler/pkg/potentialcapacity/plugin.go#L306-L316)).
   - **Trade-off (free space while booting):** A gated Pod stays parked until its claim's Node turns Ready or fails, so it will not opportunistically grab space that suddenly frees up on an unrelated existing node mid-boot. The gate can be toggled via `preEnqueueGate: false` (`PRE_ENQUEUE_GATE=false`).

6. **DaemonSet overhead via the DaemonSet controller's own predicate ([daemonsets.go](../scheduler/pkg/potentialcapacity/daemonsets.go)):**
   When testing a virtual Node, the plugin calls `daemon.NodeShouldRunDaemonPod` and `daemon.NewPod` from `k8s.io/kubernetes/pkg/controller/daemon` so the simulated DaemonSet Pods match the exact Pods the real DaemonSet controller will create once the Node joins. Those DaemonSet Pods are added to the virtual `NodeInfo` before running `Filter` and included in `NodeClaim.spec.resources.requests`. Static pods are invisible to the scheduler before a Node exists, so providers must subtract them from advertised `allocatable`.
   - **Known edge case (mutating webhooks such as VPA):** `daemon.NewPod` builds Pods directly from `DaemonSet.spec.template`, bypassing mutating admission webhooks. If a webhook—such as the Vertical Pod Autoscaler (VPA) admission controller—mutates newly created DaemonSet Pods to request more resources than the `DaemonSet` template specifies, the real DaemonSet Pod on the booted Node will consume more capacity than simulated, which can result in an undersized scaling decision. This is not handled in the prototype.

7. **Held in-memory claims and async `NodeClaim` creation ([inflight.go](../scheduler/pkg/potentialcapacity/inflight.go), [creator.go](../scheduler/pkg/potentialcapacity/creator.go)):**
   In the `expanded` model, `PostFilter` does **not** make blocking API calls while holding up the scheduling cycle. Instead:
   - Opening a new claim creates an in-memory record in state `held` with a generated `nc-xxxxxxxx` name (checked against both the store and the `NodeClaim` lister).
   - Subsequent Pods in a burst can join the `held` claim in memory, narrowing its surviving offerings and growing its `requests` before any API write happens.
   - A background goroutine (`runCreator`, ticking every `25 ms`, up to `8` concurrent API writes) writes a `held` claim to the API server once no Pod has joined it for `holdIdle` (default `150 ms`) or at most `holdMax` (default `1.5 s`) after it opened, retrying transient errors up to `3` times (`100 ms` apart) before dropping the claim and re-activating its Pods.
   - Once a claim moves to `writing`/`written`, its `spec.requirements` are frozen (the `NodeClaim` CRD makes them immutable with a CEL rule). Late-arriving Pods can still join if they keep every offering that still has room; the creator coalesces and merge-patches `spec.resources.requests` upward. If the provider already launched a smaller machine for an older generation (`status.observedGeneration < metadata.generation` and `status.allocatable < spec.resources.requests`), `onClaimUpdate` pops late joiners newest-first until the node covers the remaining Pods, patches `requests` back down, and calls `handle.Activate` on the released Pods.

8. **Dropping `managedFields` in the informer cache ([plugin.go:164, 321-326](../scheduler/pkg/potentialcapacity/plugin.go#L321-L326)):**
   The plugin attaches a `dropManagedFields` transform to its custom-resource informer factory, mirroring what `kube-scheduler` already does for Pods, because `managedFields` roughly doubles per-object memory and is never read by the scheduler.

### Considered Alternative: Cached Potential Nodes in the Main Scheduling Cycle

The prototype looks at potential capacity in `PostFilter` only. The alternative below was considered and ruled out.

**The idea.** Build synthetic nodes from the capacity catalog in the background and keep them in the scheduler's snapshot next to the real nodes for the whole scheduling cycle (`PreFilter`, `Filter`, `Score`). The normal plugins then choose among real and potential nodes alike. Only when a potential node wins is a `NodeClaim` created and the Pod nominated to it, instead of being bound.

**What it would enable.** A potential node could be chosen **over an existing node**, because it scores better: a preferred node affinity, a soft topology spread (`ScheduleAnyway`), or a cost-aware score. The `PostFilter` design cannot do that. It reaches potential capacity only after every existing node has failed `Filter` and preemption cannot help.

**Why it was ruled out.**

1. **It breaks `PodTopologySpread`,** in two ways.
   - **Empty potential nodes add domains with zero Pods.** A hard constraint compares the number of matching Pods in a node's domain with the smallest such number over all domains in the snapshot. An empty potential node is a domain with a count of 0: always for `kubernetes.io/hostname`, and for a zone whenever the provider offers one in which the cluster has no node yet. The minimum drops to 0, and `Filter` rejects real nodes it accepts today. An illustration: three nodes run two replicas each, spread by hostname with `maxSkew: 1`. Today a seventh replica fits any of them (2 + 1 − 2 = 1). With one empty potential node in the snapshot, all three are rejected (2 + 1 − 0 = 3) and the Pod forces a scale-up. Because one more node can always be created, the minimum stays at 0. This follows from how the plugin computes the minimum in Kubernetes v1.37; it was not run as an experiment.
   - **Potential nodes that hold planned Pods are counted as if those Pods had arrived.** A later Pod can then be bound to a **real** node on the strength of Pods that are not running and may never run. The `whatif` experiment ([Section 4, part 2](#2-plugin-local-what-if-for-cross-pod-rules-experimentswhatif-on-branch-design-experiments)) plays this out with the real plugin: zones a, b and c run 2 matching Pods each, and only zone a has room. Pod 1 binds in a (3/2/2). Pods 2 and 3 are planned onto new nodes in b and c. Counting them, Pod 4 sees 3/3/3 and binds in a. The real cluster is now at 4/2/2: a skew of 2 against `maxSkew: 1`. If the node in b then fails to launch, the hard rule stays broken (4/2/3).
2. **It breaks required Pod affinity** the same way. In the experiment, a Pod that requires a `cache` Pod in its zone is bound to a real node while the only `cache` Pod is still planned on a node that does not exist. If that node fails, the Pod runs without the peer it requires. The in-tree plugins read Pods from the snapshot and cannot tell a planned Pod from a running one. Required anti-affinity is not broken this way: planned Pods can only make it stricter. In total, counting planned Pods broke a hard rule in 4 of the experiment's 6 traces ([benchmarks.md](0004-benchmarks.md#64-hard-rules-between-pods-while-nodes-are-being-created-experimentswhatif)).
3. **It needs changes to `kube-scheduler` itself, and it costs every cycle.** The prototype sets out to work as a plugin, without framework changes. This alternative needs at least two: a snapshot that holds potential nodes and keeps them apart from real ones (in v1.37 a plugin can read the snapshot's nodes but cannot add any), and versions of `PodTopologySpread` and `InterPodAffinity` that know the difference. The step after selection has no ready-made place either: the cycle goes on to reserve and bind the Pod to the node that was picked, and here that node does not exist. Finally, every scheduling cycle would evaluate the potential nodes, also for Pods that fit an existing node. In the `PostFilter` design only Pods that fit nowhere pay for that.

**Where this leaves the prototype.** The what-if design in [Section 4, part 2](#2-plugin-local-what-if-for-cross-pod-rules-experimentswhatif-on-branch-design-experiments), measured on branch `design-experiments` and not part of `main`, keeps the normal cycle on real nodes and running Pods and lets `PostFilter` add the planned Pods to a private copy of the scheduling state. It broke no hard rule in the same 6 traces. It does not make potential nodes compete with existing ones: that limitation remains.

---

## 2. The Three Implemented Modes

Both capacity models sit behind a common `planner` interface ([planner_scan.go:29-34](../scheduler/pkg/potentialcapacity/planner_scan.go#L29-L34)) selected via the plugin's arguments (`Args` in [plugin.go](../scheduler/pkg/potentialcapacity/plugin.go): `capacityModel`, `solver`, `preEnqueueGate`, `holdIdle`, `holdMax`):

| Plugin Argument | Default | `hack/run-local.sh` Env Var | Meaning |
|---|---|---|---|
| `capacityModel` | `expanded` | `CAPACITY_MODEL` | `expanded` (`Offering` CRDs) or `factorized` (`InstanceType` + `CapacityPool` CRDs) |
| `solver` | `karpenter-verified` | `SOLVER` | `karpenter-verified` or `karpenter-pure` (`expanded` model only) |
| `preEnqueueGate` | `true` | `PRE_ENQUEUE_GATE` | Enables/disables `PreEnqueue` gating (applies to both models) |
| `holdIdle`, `holdMax` | `150ms`, `1.5s` | `HOLD_IDLE`, `HOLD_MAX` | In-memory hold window before async `NodeClaim` creation (`0`/`0` writes immediately) |

### Mode 1: `factorized` with Unindexed Scan Planner ([planner_scan.go](../scheduler/pkg/potentialcapacity/planner_scan.go))

1. **Folding `InstanceType` + `CapacityPool` into four lists ([source_factorized.go](../scheduler/pkg/potentialcapacity/source_factorized.go), [candidates.go](../scheduler/pkg/potentialcapacity/candidates.go)):**
   `factorizedSource.Catalog()` builds four internal slices (`Types`, `Places`, `Offerings` sorted cheapest-first, and `Pools` with per-type `allocatable`).
2. **In-flight packing:** Lists live `NodeClaim`s oldest-first, skips any whose Node is Ready in the cycle snapshot, looks up the claim's pinned `(pool, instanceType, zone, capacityType)` candidate, and calls `pl.fits` (`RunFilterPluginsWithNominatedPods`). If it fits, the Pod is nominated to that claim.
3. **New claim creation:** Expands `catalog.Candidates()` cheapest-first, runs a cheap `fitsAllocatable` pre-check, builds a virtual `Node` + DaemonSet Pods, and runs real `kube-scheduler` `Filter` plugins. The first candidate that passes `Filter` immediately gets a pinned `NodeClaim` created synchronously in `PostFilter`.
4. **Honest baseline limits:** This planner is intentionally an **unindexed baseline**. It rebuilds the catalog and expands every candidate per `PostFilter` call (taking `143.8 ms` median at `10` broad pools and `2.43 s` across the 2 tested Pods at `128` broad pools), pins one instance type/zone/capacity type per `NodeClaim`, and does not grow an in-flight claim's `requests` during bursts. Section 4 explains how the `design-experiments` branch removes all three bottlenecks.

### Mode 2: `expanded` with `karpenter-pure` ([scheduler/pkg/karpentersolver/](../scheduler/pkg/karpentersolver))

#### Background: How Karpenter's Solver Works

Rather than picking a single fixed instance type upfront for a pending Pod, Karpenter models each unlaunched `NodeClaim` as a **superposition**—a set of *all* surviving instance types and offerings that can fit the Pod, paired with an intersected set of label requirements (`scheduling.Requirements`):

- When a new Pod arrives, Karpenter tries to add it to an open in-flight claim (fewest Pods first). Adding the Pod intersects the Pod's label requirements with the claim's requirements and shrinks the surviving instance types to those large enough to hold the summed Pods plus DaemonSet overhead.
- If no open claim can absorb the Pod, Karpenter tries each `NodePool` in priority order and opens a new superposition claim in the **first pool** that has room.
- **Price is not consulted while placing Pods**—only when finalizing a claim are its surviving instance types sorted by price (capped at `600` types) and sent to the cloud provider, which launches the cheapest available offering.
- Because Karpenter runs outside `kube-scheduler`, it implements its own shadow copy of Kubernetes scheduling predicates (taints, node affinity, resources, topology spread, inter-pod affinity) instead of calling `kube-scheduler`'s `Filter` plugins.

#### How We Mirrored & Adapted It Onto Unrolled `Offering`s

Package [scheduler/pkg/karpentersolver/](../scheduler/pkg/karpentersolver) mirrors Karpenter `v1.14.1`'s provisioning solver in native Go with **zero dependency on `sigs.k8s.io/karpenter` in `go.mod`**, flattened onto `expanded`'s `Offering` CRDs ([doc.go](../scheduler/pkg/karpentersolver/doc.go)):

- **`Catalog` ([catalog.go](../scheduler/pkg/karpentersolver/catalog.go), [daemonoverhead.go](../scheduler/pkg/karpentersolver/daemonoverhead.go)):** Maintained incrementally from the `Offering` and `DaemonSet` informers. Each pool keeps its `Offering`s pre-sorted cheapest-first and partitions them into `DaemonOverheadGroup`s (equivalence classes of offerings that run the exact same set of DaemonSet Pods, computed via `daemon.NodeShouldRunDaemonPod` once per distinct `(pool, label-set)`).
- **`karpenter-pure` behavior ([planner_karpenter.go:147-166](../scheduler/pkg/potentialcapacity/planner_karpenter.go#L147-L166), [solver.go](../scheduler/pkg/karpentersolver/solver.go)):**
  - Tries open unlaunched claims fewest-Pods-first via `Claim.CanAdd` (intersecting `Requirements`, checking taints, filtering `Offerings` against labels + summed requests + DaemonSet overhead, skipping `status.unavailable`).
  - If no claim can take the Pod, tries pools in name order and stops at the **first pool** with at least one surviving offering.
  - Mirrors Karpenter's requirement handling: reads `nodeSelector`, the **first** required `nodeAffinity` term (`NodeSelectorTerms[0]`), and the heaviest preferred term; if nothing fits, runs `Preferences.Relax` to drop terms and retry.
  - **Never calls `kube-scheduler` `Filter` plugins.**
  - **Pod-to-pod rules explicitly rejected (a prototype simplification):** The mirror leaves out Karpenter's topology subsystem (`topology.go` / `topologygroup.go`), which tracks topology spread and inter-pod affinity across planned nodes. This keeps the mirrored solver focused on filtering offerings. `karpenter-verified` does not need the port, because it hands pod-to-pod rules to `kube-scheduler`'s real `Filter` plugins, which see the existing nodes and the Pods already planned on the same claim. `karpenter-pure` has no such fallback, so it rejects Pods with `DoNotSchedule` topology spread constraints or required inter-pod `(anti-)affinity` explicitly (`"pod-to-pod rules need the topology port"`) rather than silently ignoring those constraints. A production integration of a pure Karpenter solver would need to port or reuse Karpenter's topology tracking.

### Mode 3: `expanded` with `karpenter-verified` ([planner_karpenter.go:170-260](../scheduler/pkg/potentialcapacity/planner_karpenter.go#L170-L260))

`karpenter-verified` (the default for `expanded`) uses the exact same mirrored Karpenter solver as a **fast candidate generator**, then enforces real `kube-scheduler` semantics and global cheapest cost:

1. **All required `OR` terms:** Splits a Pod's `RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms` into separate single-term alternatives (`alternatives(pod)`) instead of reading only `Term 0`, and ignores `PreferNoSchedule` taints during hard filtering (`ToleratesHard`), matching `TaintToleration`'s `Filter` behavior.
2. **Joining open claims:** Tries unlaunched claims fewest-Pods-first. For each candidate join, runs real `kube-scheduler` `RunFilterPluginsWithNominatedPods` against the claim's cheapest surviving offering (`offerings[0]`). If the join shifts the cheapest survivor's `(zone, capacityType)`, `verifyJoin` also re-checks earlier Pods on the claim against the new virtual Node so an earlier Pod's constraints are never silently violated.
3. **Opening a new claim across *all* pools:** Calls `NewClaimOptions` across **every pool** and **every required `OR` term**, then merges the resulting price-sorted survivor lists globally cheapest-first—running real `handle.RunFilterPlugins` on each candidate (up to `maxFilterCalls = 64`) until one passes.
4. **Trimming `Filter`-rejected offerings (`trimRejected`):** If `Filter` rejected cheaper offerings in the winning pool (for example, a custom zone plugin rejected `zone-0..zone-2` and accepted `zone-3`), `trimRejected` strips those rejected zones/capacity types/instance types from the claim's surviving list before emitting `NodeClaim.spec.requirements`—ensuring the provider cannot launch a `Filter`-rejected offering.
5. **Conservative DaemonSet overhead:** Uses the **maximum** DaemonSet overhead across surviving offerings (instead of Karpenter's minimum), guaranteeing every fallback offering in `spec.requirements` has room for all planned Pods plus its DaemonSet Pods.

---

## 3. Head-to-Head Comparison: `karpenter-pure` vs. `karpenter-verified` (and Upstream Karpenter)

| Property | Upstream Karpenter *(Design Contrast)* | `karpenter-pure` *(Prototype)* | `karpenter-verified` *(Prototype Default)* |
|---|---|---|---|
| **Runs where** | Out-of-tree controller (windowed batch of pending Pods) | In-process `kube-scheduler` `PostFilter` (per Pod) | In-process `kube-scheduler` `PostFilter` (per Pod) |
| **Calls real `kube-scheduler` `Filter`?** | No (shadow predicates) | No (mirrored predicates) | **Yes** (`RunFilterPluginsWithNominatedPods`, up to `64` calls) |
| **Pool selection** | First `NodePool` by `spec.weight` (ignores price across pools) | First pool by name (ignores price across pools) | **All pools**, globally cheapest `Filter`-accepted offering |
| **Required `OR` `NodeSelectorTerms`** | Reads `Term 0` only; falls back to `Term 1` only if `Term 0` matches 0 nodes | Same as upstream Karpenter | **Evaluates all `OR` terms** and picks the cheapest fit |
| **`PreferNoSchedule` taints** | Treated as hard until `Preferences.Relax` | Same as upstream Karpenter | Ignored in hard fit (`ToleratesHard`), matching `Filter` |
| **Pod-to-pod rules (spread / affinity)** | Shadow `Topology` simulator | Explicitly rejected (no topology port) | Checked by real `Filter` against existing nodes + claim's nominated Pods |
| **Correctness on `17`-pod benchmark suite** | *(Not executed in this repo)* | **`13–14 / 17`** *(misses `Filter`-only zone, `two-terms`, `notin-cheapest-90pct` on narrow pools)* | **`17 / 17`** (`0` price mismatches vs. exhaustive scan) |
| **Median single-pod search (`128` broad pools, `991k` Offerings)** | *(Not executed in this repo)* | **`2.66 ms`** *(max `278.7 ms`)* | **`315.8 ms`** *(max `664.7 ms` on `two-terms`)* |
| **`2,000`-pod in-process burst (`10` broad pools)** | *(Not executed in this repo)* | **`3.28 s`** (`19` claims, `12.269`, `0` rejected) | **`4.13 s`** (`19` claims, `12.269`, `0` rejected) |

### Why `karpenter-pure` Diverges — and Why `karpenter-verified` Slows Down

Our `17`-pod search benchmark ([benchmarks.md](0004-benchmarks.md)) isolates the exact trade-off between the two modes:

1. **Where `karpenter-pure` gets the wrong answer (3 pods):**
   - **`zone-known-only-to-filter` (and single-pool variant):** A custom `Filter` plugin restricts the Pod to `zone-3`. Because `karpenter-pure` never runs `Filter`, it orders `zone-0`—a **stranded VM** that `kube-scheduler` rejects on boot. `karpenter-verified` catches this in `4` `Filter` calls and orders `zone-3`.
   - **`two-terms` (two required `OR` `NodeSelectorTerm`s):** `Term 0` matches an expensive on-demand family (`11.8244`), while `Term 1` matches a cheaper spot family (`3.44808`). Because `karpenter-pure` reads only `Term 0` unless `Term 0` fails completely, it **overpays by `+243%`**. `karpenter-verified` checks both terms and orders `3.44808`.
   - **`notin-cheapest-90pct` (on narrow pools):** Because `karpenter-pure` stops at the first pool with room (`pool-1`, weight `1.85388`), it misses a cheaper surviving type in a later pool (`pool-27`, weight `1.7721`). `karpenter-verified` finds the global minimum.
2. **Why `karpenter-verified` takes `315.8 ms` at `128` broad pools:**
   Karpenter's solver has **no cross-pool or inverted label index**. `karpenter-pure` appears fast (`2.66 ms`) only because it stops after scanning 1 pool (`7,744` offerings); on an infeasible Pod it still scans all `797,632` untainted offerings (`278.7 ms`). Because `karpenter-verified` must guarantee the globally cheapest `Filter`-passing offering across all `103` untainted pools, it walks `797,632` offerings on every typical Pod (and `1,595,264` on `two-terms`, taking `664.7 ms`).

---

## 4. Indexing and Next-Step Improvements for `factorized`

On `main`, the `factorized` planner (`planner_scan.go`) is still an unindexed baseline scan, so `main` alone does not show how fast `factorized` can search or pack. To validate the target architecture before touching production code, we built clean, reproducible Go experiments on the separate **`design-experiments`** branch (see [benchmarks.md](0004-benchmarks.md#6-design-study-baselines-branch-design-experiments) for full tables and exact reproduction commands).

### 1. The 4-List Simple Index (`experiments/simpleindex/` on branch `design-experiments`)

Instead of scanning every `(pool, instanceType, zone, capacityType)` offering per Pod, the `factorized` API's four lists (`Types`, `Places`, `Offerings` sorted cheapest-first, `Pools`) feed a compact in-memory index maintained incrementally on informer updates:

- **How it works:** Stores the four small dimensions (`≤ 968` types, `8` places, `≤ 1,000` pools, and `Offerings` sorted cheapest-first) together with per-pool DaemonSet overhead buckets. For each Pod search, it marks acceptable `Types`, `Places`, and `Pools` once against the Pod's selectors and taints, then walks the pre-sorted `Offerings` slice cheapest-first—skipping incompatible entries in `O(1)` and stopping at the **very first** `(pool, offering)` pair that passes real `kube-scheduler` `Filter` plugins.
- **Verified results (from `design-experiments`, exact match against brute-force across `6,000` randomized Pods):**
  - At **`128` broad pools (`991,232` possible nodes):** **`7.83 MiB`** index heap (`33×` less than the `262.4 MiB` Karpenter catalog), **`47.5 ms`** build (`81×` faster than `3.85 s`), **`183 µs`** single-pool update (`134×` faster than `24.5 ms`), **`41.3 ms`** DaemonSet update (`80×` faster than `3.30 s`), **`57 µs`** on a `small` Pod (`~5,800×` faster than `karpenter-verified`'s `331.5 ms`), and **`112 µs` median** across all `17` Pods (`~2,800×` faster than `karpenter-verified`'s `316 ms` median)!
  - At **`1,000` broad pools (`7,744,000` possible nodes):** **`61.91 MiB`** index heap, **`337.8 ms`** build, **`150 µs`** `small` Pod search (`1.69 ms` worst case on 871-SKU `NotIn`).

### 2. Plugin-Local What-If for Cross-Pod Rules (`experiments/whatif/` on branch `design-experiments`)

When multiple Pods with `DoNotSchedule` `PodTopologySpread` (`maxSkew: 1`) or `PodAntiAffinity` arrive in a burst, two naive approaches both fail:
- **Ignoring in-flight Pods on unbooted claims** causes the scheduler to pack all spreading Pods onto one claim, which `Filter` then rejects when the Node boots.
- **Counting unbooted claims directly inside `kube-scheduler`'s main cycle** breaks safety: if Pod 2 and Pod 3 are planned on unbooted claims in `zone-b` and `zone-c`, counting them allows Pod 4 to bind immediately onto a *real* node in `zone-a`—creating a **hard `maxSkew` violation** if `zone-b`'s claim later fails due to stockout!

The `whatif` experiment verifies **plugin-local what-if inside `PostFilter`**: `kube-scheduler`'s main `Filter` cycle sees only real Nodes (preserving `0` hard-rule violations even when claims fail), while `PostFilter` clones `CycleState` and runs `AddPod` for in-flight planned Pods locally to see whether Pod 4 will fit once in-flight Pods arrive (so it waits without ordering a wasteful claim) or needs a claim in another zone. Measured cost: **`0.06–0.40 µs` per in-flight Pod** (`6.61–7.92 ms` even with `1,000` real nodes and `20,000` in-flight Pods).

### 3. Full-Node Burst Growth Rules (`experiments/burstgrow/` on branch `design-experiments`)

When packing a burst of identical Pods onto held claims, Karpenter's superposition naturally behaves like **"always grow"** (packing Pods onto an open claim until the largest SKU hits `maxPods = 110`). On a `2,000`-Pod burst (`500m CPU, 1Gi`, `10` broad pools):
- **"Always grow"** produces `19` claims (`1×30 + 18×56` CPU, cost weight `12.269`, stranding idle CPU above the 110-Pod limit) and overpays (`15.106`) when larger machines carry a `+4%` per-doubling size premium.
- **"Grow while a full node's price per pod does not get worse"** (evaluated by walking the `factorized` catalog's four lists cheapest-first with real `Filter` plugins) completes the `2,000`-Pod burst in **`116.6 ms` (`58 µs/pod`)** with `22` claims (`1×4 + 21×48` CPU, cost weight **`11.962`**, `-2.5%` cheaper) on proportional pricing, and **`78.4 ms` (`39 µs/pod`)** with `87×12` CPU (cost weight **`14.110`**, `-6.6%` cheaper) under the `+4%` size premium—while respecting `hostPort` conflicts automatically via real `NodePorts` `Filter`.
