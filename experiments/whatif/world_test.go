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

package whatif

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	fwk "k8s.io/kube-scheduler/framework"
	internalcache "k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"

	"example.com/sda-prototype/experiments/internal/testkit"
)

// design says how in-flight pods are seen by scheduling decisions.
type design string

const (
	// counted puts in-flight pods on provisional nodes in the snapshot that
	// every normal pass sees, as if they were running.
	counted design = "counted"
	// ignored hides in-flight pods from every decision.
	ignored design = "ignored"
	// whatIf keeps the normal pass on real pods only, and counts in-flight
	// pods in a cloned CycleState used by PostFilter only.
	whatIf design = "what-if"
	// whatIfTwoPass is whatIf, plus a second Filter in the normal pass: a real
	// node must also pass with the in-flight pods counted.
	whatIfTwoPass design = "what-if-two-pass"
)

var designs = []design{counted, ignored, whatIf, whatIfTwoPass}

// claim is a node being created, with the pods planned on it.
type claim struct {
	node      *v1.Node
	occupants []*v1.Pod
}

// world is a small cluster: real nodes with running pods, claims with
// in-flight pods, and pending pods.
type world struct {
	t      *testing.T
	design design
	// zones where a new node can be ordered, in the order they are tried.
	zones []string
	nodes []*v1.Node
	bound []*v1.Pod
	// claims are nodes being created, with the pods planned on them.
	claims []*claim
	// waiting maps a pod name to the real node it was told to wait for.
	waiting map[string]string
	pending []*v1.Pod
	// app is the app whose pods per zone are reported and checked.
	app string
	// rule checks the trace's hard rule right after a bind of pod to
	// nodeName. It returns a description of the violation, or "".
	rule func(w *world, pod *v1.Pod, nodeName string) string

	created           int
	rejectedOnArrival int
	emptyNodes        int
	violations        []string
	log               []string
}

func newWorld(t *testing.T, d design, app string, zones ...string) *world {
	return &world{t: t, design: d, app: app, zones: zones, waiting: map[string]string{}}
}

func (w *world) logf(format string, args ...any) {
	w.log = append(w.log, fmt.Sprintf(format, args...))
}

func (w *world) zoneOf(nodeName string) string {
	for _, n := range w.nodes {
		if n.Name == nodeName {
			return n.Labels[v1.LabelTopologyZone]
		}
	}
	return ""
}

// counts returns the running pods of w.app per zone of a real node.
func (w *world) counts() map[string]int {
	counts := map[string]int{}
	for _, n := range w.nodes {
		counts[n.Labels[v1.LabelTopologyZone]] += 0
	}
	for _, p := range w.bound {
		if p.Labels["app"] == w.app {
			counts[w.zoneOf(p.Spec.NodeName)]++
		}
	}
	return counts
}

func (w *world) countsString() string {
	counts := w.counts()
	var parts []string
	for _, zone := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%s=%d", strings.TrimPrefix(zone, "zone-"), counts[zone]))
	}
	return strings.Join(parts, " ")
}

func (w *world) pendingNames() []string {
	var names []string
	for _, p := range w.pending {
		names = append(names, p.Name)
	}
	return names
}

func (w *world) summary() string {
	return fmt.Sprintf("real %s pods per zone %s; claims created %d; pods rejected by Filter when their node arrived %d; nodes that arrived and stayed empty %d; violations %d; pending %v",
		w.app, w.countsString(), w.created, w.rejectedOnArrival, w.emptyNodes, len(w.violations), w.pendingNames())
}

func (w *world) findPending(name string) *v1.Pod {
	for _, p := range w.pending {
		if p.Name == name {
			return p
		}
	}
	return nil
}

// waitingOn returns the pods, other than pod, waiting for room on nodeName.
func (w *world) waitingOn(nodeName string, pod *v1.Pod) []*v1.Pod {
	var out []*v1.Pod
	for _, name := range slices.Sorted(maps.Keys(w.waiting)) {
		if name == pod.Name || w.waiting[name] != nodeName {
			continue
		}
		if p := w.findPending(name); p != nil {
			out = append(out, p)
		}
	}
	return out
}

// pass is one normal scheduling pass for the pod: PreFilter over the
// snapshot, then Filter on every real node, with waiting pods nominated to
// their nodes. It returns the first real node that passes, or "", and the
// cycle state, framework and snapshot for PostFilter.
func (w *world) pass(pod *v1.Pod) (string, fwk.CycleState, framework.Framework, *internalcache.Snapshot) {
	ctx := context.Background()
	pods, nodes := slices.Clone(w.bound), slices.Clone(w.nodes)
	if w.design == counted {
		for _, c := range w.claims {
			nodes = append(nodes, c.node)
			for _, occ := range c.occupants {
				placed := occ.DeepCopy()
				placed.Spec.NodeName = c.node.Name
				pods = append(pods, placed)
			}
		}
	}
	snapshot := internalcache.NewSnapshot(pods, nodes)
	nominated := &nominator{byNode: map[string][]fwk.PodInfo{}}
	for _, n := range w.nodes {
		for _, p := range w.waitingOn(n.Name, pod) {
			nominated.byNode[n.Name] = append(nominated.byNode[n.Name], podInfo(w.t, p))
		}
	}
	f := newFramework(w.t, snapshot, nominated)
	state := framework.NewCycleState()
	if _, s, _ := f.RunPreFilterPlugins(ctx, state, pod); !s.IsSuccess() {
		return "", state, f, snapshot
	}
	var withInFlight fwk.CycleState
	if w.design == whatIfTwoPass {
		withInFlight = w.whatIf(state, f, snapshot, pod)
	}
	for _, n := range w.nodes {
		ni, err := snapshot.Get(n.Name)
		if err != nil {
			w.t.Fatal(err)
		}
		if !f.RunFilterPluginsWithNominatedPods(ctx, state, pod, ni).IsSuccess() {
			continue
		}
		if withInFlight != nil && !f.RunFilterPlugins(ctx, withInFlight, pod, ni).IsSuccess() {
			continue
		}
		return n.Name, state, f, snapshot
	}
	return "", state, f, snapshot
}

// whatIf returns a copy of the cycle state that also counts the in-flight
// pods: the pods planned on claims and the pods waiting for a real node.
func (w *world) whatIf(state fwk.CycleState, f framework.Framework, snapshot *internalcache.Snapshot, pod *v1.Pod) fwk.CycleState {
	ctx := context.Background()
	clone := state.Clone()
	for _, c := range w.claims {
		ni := testkit.NodeInfo(c.node)
		for _, occ := range c.occupants {
			if occ.Name == pod.Name {
				continue
			}
			if s := f.RunPreFilterExtensionAddPod(ctx, clone, pod, podInfo(w.t, occ), ni); !s.IsSuccess() {
				w.t.Fatal(s.AsError())
			}
		}
	}
	for _, n := range w.nodes {
		waiters := w.waitingOn(n.Name, pod)
		if len(waiters) == 0 {
			continue
		}
		ni, err := snapshot.Get(n.Name)
		if err != nil {
			w.t.Fatal(err)
		}
		for _, p := range waiters {
			if s := f.RunPreFilterExtensionAddPod(ctx, clone, pod, podInfo(w.t, p), ni); !s.IsSuccess() {
				w.t.Fatal(s.AsError())
			}
		}
	}
	return clone
}

// realStateAllows reports whether Filter passes for the pod on the node
// against the real cluster state alone: running pods on real nodes, no
// claims and no nominations. Every bind must satisfy it.
func (w *world) realStateAllows(pod *v1.Pod, nodeName string) bool {
	ctx := context.Background()
	snapshot := internalcache.NewSnapshot(w.bound, w.nodes)
	f := newFramework(w.t, snapshot, &nominator{byNode: map[string][]fwk.PodInfo{}})
	state := framework.NewCycleState()
	if _, s, _ := f.RunPreFilterPlugins(ctx, state, pod); !s.IsSuccess() {
		return false
	}
	ni, err := snapshot.Get(nodeName)
	if err != nil {
		w.t.Fatal(err)
	}
	return f.RunFilterPlugins(ctx, state, pod, ni).IsSuccess()
}

func (w *world) violate(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	w.violations = append(w.violations, msg)
	w.logf("VIOLATION: %s", msg)
}

// bind binds the pod to the real node, logs event, and records a violation
// if the bind breaks the safety invariant or the trace's rule.
func (w *world) bind(pod *v1.Pod, nodeName, event string) {
	allowed := w.realStateAllows(pod, nodeName)
	placed := pod.DeepCopy()
	placed.Spec.NodeName = nodeName
	w.bound = append(w.bound, placed)
	delete(w.waiting, pod.Name)
	w.pending = slices.DeleteFunc(w.pending, func(p *v1.Pod) bool { return p.Name == pod.Name })
	w.logf("%s: %s; real pods per zone now %s", pod.Name, event, w.countsString())
	if !allowed {
		w.violate("%s bound to %s, where Filter fails on the real cluster state", pod.Name, nodeName)
	}
	if w.rule != nil {
		if msg := w.rule(w, pod, nodeName); msg != "" {
			w.violate("%s", msg)
		}
	}
}

// schedule is one scheduling attempt: the normal pass and, if no real node
// fits, PostFilter, which tries in order: wait for a real node, join a claim,
// order a new node.
func (w *world) schedule(pod *v1.Pod) {
	ctx := context.Background()
	if w.findPending(pod.Name) == nil {
		w.pending = append(w.pending, pod)
	}
	for _, c := range w.claims {
		if slices.ContainsFunc(c.occupants, func(p *v1.Pod) bool { return p.Name == pod.Name }) {
			return // keeps its claim
		}
	}
	nodeName, state, f, snapshot := w.pass(pod)
	if nodeName != "" {
		w.bind(pod, nodeName, "bound to "+nodeName)
		return
	}

	// PostFilter.
	postFilterState := state
	if w.design == whatIf || w.design == whatIfTwoPass {
		postFilterState = w.whatIf(state, f, snapshot, pod)
		// Wait: a real node that fits once the in-flight pods have arrived.
		for _, n := range w.nodes {
			ni, err := snapshot.Get(n.Name)
			if err != nil {
				w.t.Fatal(err)
			}
			withWaiters := ni.Snapshot()
			for _, p := range w.waitingOn(n.Name, pod) {
				withWaiters.AddPodInfo(podInfo(w.t, p))
			}
			if f.RunFilterPlugins(ctx, postFilterState, pod, withWaiters).IsSuccess() {
				if w.waiting[pod.Name] != n.Name {
					w.logf("%s: fits %s once the in-flight pods have arrived: waits, no claim", pod.Name, n.Name)
				}
				w.waiting[pod.Name] = n.Name
				return
			}
		}
	}
	delete(w.waiting, pod.Name)
	// Join a claim.
	for _, c := range w.claims {
		if f.RunFilterPlugins(ctx, postFilterState, pod, testkit.NodeInfo(c.node, c.occupants...)).IsSuccess() {
			c.occupants = append(c.occupants, pod)
			w.logf("%s: joins claim %s", pod.Name, c.node.Name)
			return
		}
	}
	// Order a new node.
	for _, zone := range w.zones {
		node := newNode(fmt.Sprintf("new-%d-%s", w.created+1, strings.TrimPrefix(zone, "zone-")), zone)
		if f.RunFilterPlugins(ctx, postFilterState, pod, testkit.NodeInfo(node)).IsSuccess() {
			w.addClaim(node, pod)
			return
		}
	}
	w.logf("%s: stays pending (no real node, no claim, no zone to order in)", pod.Name)
}

func (w *world) addClaim(node *v1.Node, pod *v1.Pod) {
	w.created++
	w.claims = append(w.claims, &claim{node: node, occupants: []*v1.Pod{pod}})
	if w.findPending(pod.Name) == nil {
		w.pending = append(w.pending, pod)
	}
	w.logf("%s: new claim %s", pod.Name, node.Name)
}

// launch turns the claim into a real node; its pods then go through a normal
// pass, which decides whether they really fit there.
func (w *world) launch(c *claim) {
	ctx := context.Background()
	w.claims = slices.DeleteFunc(w.claims, func(o *claim) bool { return o == c })
	w.nodes = append(w.nodes, c.node)
	bound := 0
	for _, occ := range c.occupants {
		_, state, f, snapshot := w.pass(occ)
		ni, err := snapshot.Get(c.node.Name)
		if err != nil {
			w.t.Fatal(err)
		}
		ok := f.RunFilterPluginsWithNominatedPods(ctx, state, occ, ni).IsSuccess()
		if ok && w.design == whatIfTwoPass {
			ok = f.RunFilterPlugins(ctx, w.whatIf(state, f, snapshot, occ), occ, ni).IsSuccess()
		}
		if !ok {
			w.rejectedOnArrival++
			w.logf("%s: node %s is ready, but Filter rejects it there: back to pending", occ.Name, c.node.Name)
			continue
		}
		w.bind(occ, c.node.Name, "node "+c.node.Name+" is ready: bound")
		bound++
	}
	if bound == 0 {
		w.emptyNodes++
	}
}

// fail drops the claim; its zone is out of stock from now on. Its pods stay
// pending.
func (w *world) fail(c *claim) {
	w.claims = slices.DeleteFunc(w.claims, func(o *claim) bool { return o == c })
	zone := c.node.Labels[v1.LabelTopologyZone]
	w.zones = slices.DeleteFunc(w.zones, func(z string) bool { return z == zone })
	w.logf("claim %s fails: %s is out of stock", c.node.Name, zone)
}

// settle retries pending pods and launches the claims they produce until
// nothing changes.
func (w *world) settle() {
	for range 10 {
		before := len(w.bound) + w.created + w.rejectedOnArrival
		for _, pod := range slices.Clone(w.pending) {
			w.schedule(pod)
		}
		for _, c := range slices.Clone(w.claims) {
			w.launch(c)
		}
		if len(w.bound)+w.created+w.rejectedOnArrival == before {
			return
		}
	}
	w.t.Fatal("world did not settle after 10 retries of every pending pod")
}

// report logs the trace and checks the violations against the design:
// unsafe designs must reproduce the violation, the others must have none.
func (w *world) report(unsafe bool) {
	w.t.Helper()
	w.logf("=> %s", w.summary())
	w.t.Log("\n  " + strings.Join(w.log, "\n  "))
	switch {
	case unsafe && len(w.violations) == 0:
		w.t.Errorf("design %s: expected a bind that breaks the hard rule, got none", w.design)
	case !unsafe && len(w.violations) > 0:
		w.t.Errorf("design %s broke the hard rule: %v", w.design, w.violations)
	}
}
