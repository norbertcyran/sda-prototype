/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package whatif is an experiment about pods that are planned on nodes that
// do not exist yet ("in-flight" pods, sitting on unbooted claims), and the
// hard pod-to-pod rules that could be satisfied by them.
//
// # The problem
//
// When the autoscaler plans a pod onto a claim, the pod has not arrived
// anywhere. If the normal scheduling pass counts it as if it were already
// running, a later pod can be bound to a real node on the strength of a pod
// that may never arrive. Example with a PodTopologySpread constraint
// (DoNotSchedule, maxSkew 1, by zone): zones a, b and c run 2 web pods each,
// and only zone a has room. pod-1 binds in a (3/2/2). pod-2 and pod-3 get
// claims in b and c. If the claims are counted, pod-4 sees 3/3/3 and binds in
// a: the real cluster is now 4/2/2, skew 2. If the claim in b then fails
// (zone out of stock), the hard rule stays broken.
//
// # The designs compared
//
// Each trace plays the same arrivals under four designs, with the real
// kube-scheduler plugins (PodTopologySpread, InterPodAffinity, NodeResources,
// ...) deciding every placement:
//
//   - counted: in-flight pods sit on provisional nodes in the snapshot that
//     every normal pass sees.
//   - ignored: in-flight pods are invisible to cross-node rules.
//   - what-if: the normal pass sees real nodes and running pods only. When it
//     fails, PostFilter clones the CycleState, adds every in-flight pod to the
//     clone with RunPreFilterExtensionAddPod and uses it to choose between
//     waiting for a real node (nominate, no claim), joining a claim and
//     ordering a new node. This is the proposed design.
//   - what-if-two-pass: what-if, and a real node must also pass Filter with
//     the in-flight pods counted. It costs a second Filter in the normal pass
//     and only saves an empty node in the anti-affinity race below.
//
// The model has no queue, no binding cycle and no API server: a normal pass
// is PreFilter plus Filter on every real node, and binding is immediate. A
// claim either becomes a real node, whose planned pods then go through a
// normal pass, or fails, which also marks its zone out of stock.
//
// # What the traces prove
//
// Every bind is checked against the safety invariant: a pod is bound to a
// real node only if Filter passes for it on the real cluster state alone
// (running pods on real nodes, no claims, no nominations). Each trace also
// checks its own rule in plain terms (zone skew, pods per zone, affinity
// peer present). The tests require zero violations for the what-if designs
// and, where the counted design is unsafe, require that it does break the
// rule, so the traces keep showing the bug they guard against:
//
//   - TestSpreadNeverViolatedWhenClaimSucceeds and
//     TestSpreadNeverViolatedWhenClaimFails: the example above. Under
//     what-if, pod-4 waits on the real node in zone a and binds only once
//     pod-2 and pod-3 run (end 4/3/3, 2 claims, 0 rejections). If the claim
//     in b fails, pod-4 keeps waiting (end 3/2/3) and no rule is broken.
//   - TestInterPodAffinityNeverViolated: web-1 requires a cache pod in its
//     zone; the only cache pod is in flight. Under what-if web-1 waits and
//     binds after the cache pod runs; if the claim fails, web-1 stays
//     pending instead of running next to nothing.
//   - TestPodAntiAffinityNeverViolated: db pods must not share a zone. In-flight
//     pods can only make this rule stricter, so even counted is safe. If room
//     frees up on a real node in db-2's zone while db-2's node boots, db-3
//     binds there and db-2 is rejected when its node arrives: one wasted node,
//     zero broken rules. what-if-two-pass avoids that node.
//
// Run with -v to see each trace, one line per scheduling event, ending with a
// summary line ("=> real pods per zone ...").
//
// # Cost
//
// TestWhatIfCost measures what the what-if costs one pod in PostFilter at up
// to 20,000 in-flight pods: cloning the CycleState, adding every in-flight
// pod, and re-running Filter on every real node with the clone. It is skipped
// unless SDA_EXPERIMENTS=1 and logs a markdown table. The "normal pass"
// column is the full PreFilter/Filter/Score cycle over real nodes, which is
// all a pod pays when a real node fits: the what-if adds nothing there.
package whatif
