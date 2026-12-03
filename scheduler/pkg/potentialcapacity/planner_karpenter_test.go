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

package potentialcapacity

import (
	"context"
	"slices"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	internalcache "k8s.io/kubernetes/pkg/scheduler/backend/cache"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/pkg/client/clientset/versioned/fake"
)

// karpenterPlugin returns the fixture's plugin with the expanded model's
// planner over the fixture's Offerings, and a clock the test moves.
func (f fixture) karpenterPlugin(t *testing.T, solver string) (*PotentialCapacity, *fake.Clientset, *karpenterPlanner, *time.Time) {
	t.Helper()
	pl, client := f.plugin(t)
	pl.source = nil
	pl.args.Solver = solver
	p := newKarpenterPlanner(pl, solver == SolverKarpenterVerified, false)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	p.catalog.Now = p.now
	for _, o := range f.instanceTypes {
		p.catalog.Upsert(o)
	}
	p.catalog.SetDaemonSets(f.daemonSets)
	pl.karpenter, pl.planner = p, p
	return pl, client, p, &now
}

// zonal returns an Offering of general in a zone.
func zonal(name string, cpus int64, price, zone string) *expandedv1alpha1.Offering {
	o := instanceType("general", name, cpus, price)
	o.Spec.Zone = zone
	return offeringObject(o.Spec)
}

var bothSolvers = []string{SolverKarpenterVerified, SolverKarpenterPure}

func TestKarpenterOpensHeldClaimForCheapestFit(t *testing.T) {
	for _, solver := range bothSolvers {
		t.Run(solver, func(t *testing.T) {
			pl, client, p, _ := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, solver)
			nominated, status := runPostFilter(t, pl, testPod("p", "3"))
			r := p.store.claims[nominated]
			if r == nil {
				t.Fatalf("nominated to %q, want a claim of the store (status: %v)", nominated, status.Message())
			}
			if r.state != stateHeld || len(createdClaims(client)) != 0 {
				t.Errorf("claim is %s with %d NodeClaims created, want held and not written yet", r.state, len(createdClaims(client)))
			}
			if got := r.claim.Offerings[0].Name(); got != "general.s-4.zone-a.on-demand" {
				t.Errorf("cheapest survivor %s, want general.s-4.zone-a.on-demand", got)
			}
		})
	}
}

func TestKarpenterPureTakesFirstPoolVerifiedCheapest(t *testing.T) {
	offerings := []*expandedv1alpha1.Offering{
		instanceType("a-dear", "s-4", 4, "0.5"),
		instanceType("b-cheap", "s-4", 4, "0.2"),
	}
	for solver, want := range map[string]string{SolverKarpenterPure: "a-dear", SolverKarpenterVerified: "b-cheap"} {
		t.Run(solver, func(t *testing.T) {
			pl, _, p, _ := fixture{instanceTypes: offerings}.karpenterPlugin(t, solver)
			nominated, _ := runPostFilter(t, pl, testPod("p", "3"))
			if got := p.store.claims[nominated].claim.Pool.Name; got != want {
				t.Errorf("pool %s, want %s", got, want)
			}
		})
	}
}

func TestKarpenterPureRefusesPodToPodRules(t *testing.T) {
	pl, _, _, _ := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, SolverKarpenterPure)
	pod := testPod("p", "1")
	pod.Spec.TopologySpreadConstraints = []v1.TopologySpreadConstraint{{MaxSkew: 1, TopologyKey: v1.LabelTopologyZone, WhenUnsatisfiable: v1.DoNotSchedule}}
	if nominated, status := runPostFilter(t, pl, pod); nominated != "" || status.Message() != "pod-to-pod rules need the topology port" {
		t.Errorf("nominated to %q with %q, want a refusal", nominated, status.Message())
	}
}

// A burst of small pods fills one held claim, which narrows to the types
// that still fit all of them.
func TestKarpenterBurstFillsHeldClaim(t *testing.T) {
	for _, solver := range bothSolvers {
		t.Run(solver, func(t *testing.T) {
			pl, _, p, _ := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, solver)
			var names []string
			for _, name := range []string{"a", "b", "c", "d"} {
				nominated, _ := runPostFilter(t, pl, testPod(name, "500m"))
				names = append(names, nominated)
			}
			if len(slices.Compact(slices.Clone(names))) != 1 || len(p.store.claims) != 1 {
				t.Fatalf("pods nominated to %v with %d claims, want one claim", names, len(p.store.claims))
			}
			c := p.store.claims[names[0]].claim
			// 2000m doesn't fit s-2's 1900m allocatable.
			if len(c.Pods) != 4 || c.Offerings[0].Object.Spec.InstanceType != "s-4" {
				t.Errorf("claim has %d pods, cheapest survivor %s; want 4 pods on s-4", len(c.Pods), c.Offerings[0].Name())
			}
		})
	}
}

func TestCreatorWritesHeldClaimWhenIdle(t *testing.T) {
	pl, client, p, now := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, SolverKarpenterVerified)
	name, _ := runPostFilter(t, pl, testPod("p", "3"))

	*now = now.Add(100 * time.Millisecond)
	if creates, _ := p.due(); len(creates) != 0 {
		t.Fatalf("wrote %d claims before holdIdle, want none", len(creates))
	}
	*now = now.Add(100 * time.Millisecond)
	creates, _ := p.due()
	if len(creates) != 1 || creates[0].Name != name {
		t.Fatalf("due returned %d claims, want %s", len(creates), name)
	}
	if r := p.store.claims[name]; r.state != stateWriting || !r.claim.Frozen {
		t.Errorf("claim is %s, frozen %v; want writing and frozen", r.state, r.claim.Frozen)
	}
	p.create(context.Background(), klog.Background(), creates[0])
	if r := p.store.claims[name]; r.state != stateWritten || r.object == nil {
		t.Errorf("claim is %s, want written", r.state)
	}
	got := createdClaims(client)
	if len(got) != 1 {
		t.Fatalf("created %d NodeClaims, want 1", len(got))
	}
	if types, _ := requirementValues(got[0], v1.LabelInstanceTypeStable); !slices.Equal(types, []string{"s-4", "s-8"}) {
		t.Errorf("instance types %v, want every survivor in price order: [s-4 s-8]", types)
	}
	if cpu := got[0].Spec.Resources.Requests[v1.ResourceCPU]; cpu.Cmp(resource.MustParse("3")) != 0 {
		t.Errorf("requested CPU %s, want 3", cpu.String())
	}
}

func TestCreatorHoldMaxWritesBusyClaim(t *testing.T) {
	pl, _, p, now := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, SolverKarpenterVerified)
	for i := range 20 {
		runPostFilter(t, pl, testPod(string(rune('a'+i)), "100m"))
		*now = now.Add(100 * time.Millisecond) // never idle for 150ms
	}
	if creates, _ := p.due(); len(creates) != 1 {
		t.Errorf("due returned %d claims after 2s of joins, want the claim written at holdMax", len(creates))
	}
}

// writtenClaim plans pods on a held claim and writes it.
func writtenClaim(t *testing.T, pl *PotentialCapacity, p *karpenterPlanner, now *time.Time, pods ...*v1.Pod) string {
	t.Helper()
	var name string
	for _, pod := range pods {
		name, _ = runPostFilter(t, pl, pod)
	}
	*now = now.Add(time.Second)
	creates, _ := p.due()
	if len(creates) != 1 {
		t.Fatalf("due returned %d claims, want 1", len(creates))
	}
	p.create(context.Background(), klog.Background(), creates[0])
	return name
}

func TestJoinWrittenClaimPatchesRequests(t *testing.T) {
	pl, client, p, now := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, SolverKarpenterVerified)
	name := writtenClaim(t, pl, p, now, testPod("first", "2"))

	joined, _ := runPostFilter(t, pl, testPod("second", "1"))
	if joined != name {
		t.Fatalf("second pod nominated to %q, want the written claim %s", joined, name)
	}
	_, patches := p.due()
	if len(patches) != 1 || patches[0].name != name {
		t.Fatalf("due returned %d patches, want one for %s", len(patches), name)
	}
	if cpu := patches[0].requests[v1.ResourceCPU]; cpu.Cmp(resource.MustParse("3")) != 0 {
		t.Errorf("patched CPU %s, want 3", cpu.String())
	}
	p.patch(context.Background(), klog.Background(), patches[0])
	if !slices.ContainsFunc(client.Actions(), func(a clienttesting.Action) bool { return a.GetVerb() == "patch" }) {
		t.Error("no patch sent")
	}
	if r := p.store.claims[name]; r.patching || r.writtenRequests.Cpu().Cmp(resource.MustParse("3")) != 0 {
		t.Errorf("after the patch: patching %v, written requests %v", r.patching, r.writtenRequests)
	}
	if _, patches := p.due(); len(patches) != 0 {
		t.Errorf("due returned %d patches after the patch, want none", len(patches))
	}
}

// A written claim can't narrow, so a pod that would drop one of its fitting
// offerings gets a claim of its own.
func TestJoinRuleKeepsWrittenClaimOpen(t *testing.T) {
	offerings := []*expandedv1alpha1.Offering{zonal("s-4", 4, "0.2", "zone-a"), zonal("s-4", 4, "0.2", "zone-b")}
	pl, _, p, now := fixture{instanceTypes: offerings}.karpenterPlugin(t, SolverKarpenterVerified)
	name := writtenClaim(t, pl, p, now, testPod("first", "1"))

	pinned := testPod("pinned", "1")
	pinned.Spec.NodeSelector = map[string]string{v1.LabelTopologyZone: "zone-b"}
	joined, _ := runPostFilter(t, pl, pinned)
	if joined == name || joined == "" {
		t.Fatalf("zone-pinned pod nominated to %q, want a new claim, not the written %s", joined, name)
	}
	// Without the pinned pod's claim around, a pod that keeps every offering
	// joins the written claim.
	p.store.drop(joined)
	if open, _ := runPostFilter(t, pl, testPod("open", "1")); open != name {
		t.Errorf("unconstrained pod nominated to %q, want the written %s", open, name)
	}
}

func TestLateJoinIsReleasedAndRequestsLowered(t *testing.T) {
	pl, _, p, now := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, SolverKarpenterVerified)
	name := writtenClaim(t, pl, p, now, testPod("first", "2"))
	runPostFilter(t, pl, testPod("late", "1500m"))
	_, patches := p.due()
	p.patch(context.Background(), klog.Background(), patches[0])

	// The provider launched an s-2 for generation 1, before the join.
	claim := p.store.claims[name].object.DeepCopy()
	claim.ResourceVersion = "999999" // newer than the patch response
	claim.Generation = 2
	claim.Status = sdav1alpha1.NodeClaimStatus{
		Phase:              sdav1alpha1.NodeClaimLaunched,
		ObservedGeneration: 1,
		Allocatable:        v1.ResourceList{v1.ResourceCPU: resource.MustParse("2900m"), v1.ResourcePods: resource.MustParse("110")},
		Resolved:           &sdav1alpha1.ResolvedOffering{InstanceType: "s-4", Zone: "zone-a", CapacityType: "on-demand"},
	}
	released := p.onClaimUpdate(klog.Background(), claim)
	if len(released) != 1 || released[0].Name != "late" {
		t.Fatalf("released %v, want the late pod", released)
	}
	r := p.store.claims[name]
	if len(r.claim.Pods) != 1 || !r.forceDown || len(r.claim.Offerings) != 1 || !resourcesCover(r.claim.Offerings[0].Allocatable, v1.ResourceList{v1.ResourceCPU: resource.MustParse("2900m")}) {
		t.Errorf("claim has %d pods, forceDown %v, offerings %d; want 1 pod on the resolved offering with its allocatable", len(r.claim.Pods), r.forceDown, len(r.claim.Offerings))
	}
	_, patches = p.due()
	if len(patches) != 1 || patches[0].requests.Cpu().Cmp(resource.MustParse("2")) != 0 {
		t.Errorf("patches %+v, want the requests lowered to 2 CPU", patches)
	}
}

// A pod whose claim's node is ready in this cycle but rejected it leaves the
// claim and plans again; the claim's requests aren't lowered (S6).
func TestPostFilterReleasesPodRejectedByReadyNode(t *testing.T) {
	f := fixture{instanceTypes: generalPool()}
	pl, _, p, now := f.karpenterPlugin(t, SolverKarpenterVerified)
	pod := testPod("p", "3")
	name := writtenClaim(t, pl, p, now, pod)
	r := p.store.claims[name]
	r.object.Status.Phase = sdav1alpha1.NodeClaimLaunched
	written := r.writtenRequests

	// The node is ready in the next cycle's snapshot.
	f.nodes = []*v1.Node{readyNode(name)}
	pl.handle.(*fakeHandle).snapshot = fixtureSnapshot(f.nodes)
	again, _ := runPostFilter(t, pl, nominatedPod(pod, name))
	if again == name || again == "" {
		t.Fatalf("pod nominated to %q, want a new claim", again)
	}
	if len(r.claim.Pods) != 0 {
		t.Errorf("old claim still has %d pods", len(r.claim.Pods))
	}
	if _, patches := p.due(); slices.ContainsFunc(patches, func(rp requestsPatch) bool { return rp.name == name }) {
		t.Errorf("old claim's requests %v would be patched down", written)
	}
}

func TestPreEnqueueGate(t *testing.T) {
	failed := claim("nc-failed", "general", "s-2", sdav1alpha1.NodeClaimFailed)
	launched := claim("nc-launched", "general", "s-2", sdav1alpha1.NodeClaimLaunched)
	ready := claim("nc-ready", "general", "s-2", sdav1alpha1.NodeClaimReady)
	f := fixture{
		instanceTypes: generalPool(),
		claims:        []*sdav1alpha1.NodeClaim{failed, launched, ready},
		nodes:         []*v1.Node{readyNode("nc-ready"), {ObjectMeta: metav1.ObjectMeta{Name: "nc-launched"}}},
	}
	pl, _, _, _ := f.karpenterPlugin(t, SolverKarpenterVerified)
	held, _ := runPostFilter(t, pl, testPod("held", "1"))

	tests := []struct {
		name  string
		pod   *v1.Pod
		gated bool
	}{
		{name: "no claim", pod: testPod("new", "1")},
		{name: "held claim", pod: testPod("held", "1"), gated: true},
		{name: "nominated to a claim whose node isn't ready", pod: nominatedPod(testPod("x", "1"), "nc-launched"), gated: true},
		{name: "nominated to a claim whose node is ready", pod: nominatedPod(testPod("y", "1"), "nc-ready")},
		{name: "nominated to a failed claim", pod: nominatedPod(testPod("z", "1"), "nc-failed")},
		{name: "nominated to a regular node", pod: nominatedPod(testPod("w", "1"), "some-node")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status := pl.PreEnqueue(context.Background(), tc.pod)
			if gated := !status.IsSuccess(); gated != tc.gated {
				t.Errorf("gated = %v (%v), want %v", gated, status.Message(), tc.gated)
			}
		})
	}
	off := false
	pl.args.PreEnqueueGate = &off
	if status := pl.PreEnqueue(context.Background(), testPod("held", "1")); !status.IsSuccess() {
		t.Errorf("gate off: %v, want the pod through", status.Message())
	}

	// Hints: only events about the pod's own claim or node queue it.
	byName := func(name string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetName(name)
		return u
	}
	pod := testPod("held", "1")
	if hint, _ := pl.isPodsClaim(klog.Background(), pod, nil, byName(held)); hint != fwk.Queue {
		t.Errorf("hint for the pod's claim = %v, want Queue", hint)
	}
	if hint, _ := pl.isPodsClaim(klog.Background(), pod, nil, readyNode("other")); hint != fwk.QueueSkip {
		t.Errorf("hint for another node = %v, want QueueSkip", hint)
	}
}

// Filter reads nominated pods under the scheduling queue's lock, and the queue
// runs PreEnqueue and the hints under that lock. So while the planner runs
// Filter, PreEnqueue must not wait for the planner's lock.
func TestPreEnqueueDoesNotWaitForPlanner(t *testing.T) {
	pl, _, _, _ := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, SolverKarpenterVerified)
	held, _ := runPostFilter(t, pl, testPod("held", "1"))
	queueLockHolder := func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			pl.PreEnqueue(context.Background(), testPod("held", "1"))
			pl.isPodsClaim(klog.Background(), testPod("held", "1"), nil, readyNode(held))
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("PreEnqueue blocked while the planner ran Filter: the scheduler would deadlock")
		}
	}
	pl.handle.(*fakeHandle).filterHook = queueLockHolder
	runPostFilter(t, pl, testPod("next", "1"))
}

func TestTrimRejected(t *testing.T) {
	_, _, p, _ := fixture{instanceTypes: []*expandedv1alpha1.Offering{
		zonal("s-2", 2, "0.1", "zone-a"), zonal("s-2", 2, "0.1", "zone-b"),
		zonal("s-4", 4, "0.2", "zone-a"), zonal("s-4", 4, "0.2", "zone-b"),
	}}.karpenterPlugin(t, SolverKarpenterVerified)
	p.catalog.Refresh(klog.Background())
	o := p.catalog.Pool("general").Offerings // s-2/a, s-2/b, s-4/a, s-4/b
	// Filter rejected s-2 in zone-a and accepted s-2 in zone-b: zone-a goes.
	kept := trimRejected(o, o[1], o[:1])
	var names []string
	for _, k := range kept {
		names = append(names, k.Name())
	}
	if want := []string{"general.s-2.zone-b.on-demand", "general.s-4.zone-b.on-demand"}; !slices.Equal(names, want) {
		t.Errorf("kept %v, want %v", names, want)
	}
}

func TestKarpenterVerifiedChecksEarlierPodsOnAnotherZone(t *testing.T) {
	offerings := []*expandedv1alpha1.Offering{zonal("s-2", 2, "0.1", "zone-a"), zonal("s-4", 4, "0.2", "zone-b")}
	pl, _, p, _ := fixture{instanceTypes: offerings}.karpenterPlugin(t, SolverKarpenterVerified)
	// The first pod is on a claim whose cheapest survivor is s-2 in zone-a,
	// but it would accept zone-b too as far as requirements go... except
	// through its node selector, which only Filter on zone-a checked.
	first := testPod("first", "1")
	name, _ := runPostFilter(t, pl, first)
	r := p.store.claims[name]
	if r.verified == nil || r.verified.Object.Spec.Zone != "zone-a" {
		t.Fatalf("verified %v, want zone-a", r.verified)
	}
	// Pretend the first pod only fits zone-a (as a volume would make it).
	r.claim.Pods[0].Spec.NodeSelector = map[string]string{v1.LabelTopologyZone: "zone-a"}
	// A pod that doesn't fit s-2 next to it would move the claim to s-4 in
	// zone-b, which the first pod rejects.
	second, _ := runPostFilter(t, pl, testPod("second", "1500m"))
	if second == name {
		t.Errorf("second pod joined %s, moving it to zone-b where the first pod doesn't fit", name)
	}
}

func requirementValues(claim *sdav1alpha1.NodeClaim, key string) ([]string, bool) {
	for _, r := range claim.Spec.Requirements {
		if r.Key == key {
			return r.Values, true
		}
	}
	return nil, false
}

func fixtureSnapshot(nodes []*v1.Node) fwk.SharedLister {
	return internalcache.NewSnapshot(nil, nodes)
}

// The creator writes claims while the planner plans pods; under -race this
// checks the store's locking.
func TestCreatorRunsAlongsidePlanner(t *testing.T) {
	pl, client, p, _ := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, SolverKarpenterVerified)
	p.now = time.Now
	p.catalog.Now = time.Now
	pl.args.HoldIdle.Duration, pl.args.HoldMax.Duration = 0, 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.runCreator(ctx)
	for i := range 50 {
		runPostFilter(t, pl, testPod("p"+string(rune('a'+i%26))+string(rune('a'+i/26)), "700m"))
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		p.store.mu.Lock()
		pending := 0
		for _, r := range p.store.claims {
			if r.state != stateWritten || r.patching || r.needsPatch(r.claim.NodeClaimSpec(true).Resources.Requests) {
				pending++
			}
		}
		total := len(p.store.claims)
		p.store.mu.Unlock()
		if pending == 0 {
			if got := len(createdClaims(client)); got != total {
				t.Errorf("created %d NodeClaims for %d claims", got, total)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d claims not written or patched after 10s", pending, total)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Create and patch responses race with informer events: an older version
// must not replace a newer one, or a launched claim would look unlaunched.
func TestRecordObserveKeepsNewerVersion(t *testing.T) {
	launched := claim("nc-a", "general", "s-2", sdav1alpha1.NodeClaimLaunched)
	launched.ResourceVersion = "10"
	older := claim("nc-a", "general", "s-2", "")
	older.ResourceVersion = "9"
	r := &record{}
	r.observe(launched)
	r.observe(older)
	r.observe(claim("nc-a", "general", "s-2", "")) // ours, without a resourceVersion
	if r.object != launched || !r.launched() {
		t.Errorf("object %+v, want the launched version 10", r.object.Status)
	}
	newer := launched.DeepCopy()
	newer.ResourceVersion = "11"
	if r.observe(newer); r.object != newer {
		t.Error("version 11 didn't replace version 10")
	}
}

// A late join released while an earlier patch was in flight must still lower
// the requests once that patch completes.
func TestPatchKeepsPendingPatchDown(t *testing.T) {
	pl, _, p, now := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, SolverKarpenterVerified)
	name := writtenClaim(t, pl, p, now, testPod("first", "2"))
	runPostFilter(t, pl, testPod("late", "1500m"))
	_, patches := p.due() // raise to 3500m, in flight
	r := p.store.claims[name]
	r.forceDown = true
	r.claim.RemovePod(r.claim.Pods[1].UID) // released meanwhile: want 2000m
	p.patch(context.Background(), klog.Background(), patches[0])
	if !r.forceDown {
		t.Fatal("forceDown cleared by a patch that didn't lower the requests")
	}
	r.object.Status.Phase = sdav1alpha1.NodeClaimLaunched
	if _, patches := p.due(); len(patches) != 1 || patches[0].requests.Cpu().Cmp(resource.MustParse("2")) != 0 {
		t.Errorf("patches %+v, want the requests lowered to 2 CPU", patches)
	}
}

// After a restart, a launched claim is rebuilt as the offering the provider
// resolved, with the allocatable it reported.
func TestRestorePinsResolvedOffering(t *testing.T) {
	launched := claim("nc-a", "general", "s-2", sdav1alpha1.NodeClaimLaunched)
	launched.Spec.Requirements[0] = in(v1.LabelInstanceTypeStable, "s-2", "s-4", "s-8")
	launched.Spec.Resources.Requests = v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")}
	launched.Status.Resolved = &sdav1alpha1.ResolvedOffering{InstanceType: "s-4", Zone: "zone-a", CapacityType: "on-demand"}
	launched.Status.Allocatable = v1.ResourceList{v1.ResourceCPU: resource.MustParse("3500m")}
	waiting := nominatedPod(testPod("waiting", "1"), "nc-a")
	_, _, p, _ := fixture{instanceTypes: generalPool(), claims: []*sdav1alpha1.NodeClaim{launched}, pods: []*v1.Pod{waiting}}.karpenterPlugin(t, SolverKarpenterVerified)
	p.restore(klog.Background())
	r := p.store.claims["nc-a"]
	if r == nil || r.state != stateWritten || len(r.claim.Pods) != 1 {
		t.Fatalf("restored %+v, want a written claim with the waiting pod", r)
	}
	if len(r.claim.Offerings) != 1 || r.claim.Offerings[0].Name() != "general.s-4.zone-a.on-demand" ||
		r.claim.Offerings[0].Allocatable.Cpu().Cmp(resource.MustParse("3500m")) != 0 {
		t.Errorf("offerings %v, want the resolved s-4 with 3500m", r.claim.Offerings)
	}
}

func TestDropClaimReturnsStorePods(t *testing.T) {
	pl, _, _, _ := fixture{instanceTypes: generalPool()}.karpenterPlugin(t, SolverKarpenterVerified)
	name, _ := runPostFilter(t, pl, testPod("held", "1"))
	if pods := pl.dropClaim(name); len(pods) != 1 || pods[0].Name != "held" {
		t.Errorf("dropClaim returned %v, want the held pod to activate", pods)
	}
	if pl.inflight.claimName(testPod("held", "1").UID) != "" {
		t.Error("the pod still maps to the dropped claim")
	}
}

// A claim whose only survivor already is the resolved offering still takes
// the allocatable the provider reported.
func TestPinResolvedUpdatesAllocatable(t *testing.T) {
	pl, _, p, now := fixture{instanceTypes: []*expandedv1alpha1.Offering{instanceType("general", "s-4", 4, "0.2")}}.karpenterPlugin(t, SolverKarpenterVerified)
	name := writtenClaim(t, pl, p, now, testPod("first", "1"))
	claim := p.store.claims[name].object.DeepCopy()
	claim.ResourceVersion = "999999"
	claim.Status = sdav1alpha1.NodeClaimStatus{
		Phase:       sdav1alpha1.NodeClaimLaunched,
		Allocatable: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3500m")},
		Resolved:    &sdav1alpha1.ResolvedOffering{InstanceType: "s-4", Zone: "zone-a", CapacityType: "on-demand"},
	}
	p.onClaimUpdate(klog.Background(), claim)
	if got := p.store.claims[name].claim.Offerings; len(got) != 1 || got[0].Allocatable.Cpu().Cmp(resource.MustParse("3500m")) != 0 {
		t.Errorf("offerings %v, want s-4 with the reported 3500m", got)
	}
}

// Offerings are found by their fields, whatever their names.
func TestPinResolvedIgnoresOfferingNames(t *testing.T) {
	o := instanceType("general", "s-4", 4, "0.2")
	o.Name = "any-name"
	pl, _, p, now := fixture{instanceTypes: []*expandedv1alpha1.Offering{o}}.karpenterPlugin(t, SolverKarpenterVerified)
	name := writtenClaim(t, pl, p, now, testPod("first", "1"))
	claim := p.store.claims[name].object.DeepCopy()
	claim.ResourceVersion = "999999"
	claim.Status = sdav1alpha1.NodeClaimStatus{
		Phase:       sdav1alpha1.NodeClaimLaunched,
		Allocatable: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3500m")},
		Resolved:    &sdav1alpha1.ResolvedOffering{InstanceType: "s-4", Zone: "zone-a", CapacityType: "on-demand"},
	}
	p.onClaimUpdate(klog.Background(), claim)
	if got := p.store.claims[name].claim.Offerings; len(got) != 1 || got[0].Name() != "any-name" || got[0].Allocatable.Cpu().Cmp(resource.MustParse("3500m")) != 0 {
		t.Errorf("offerings %v, want any-name with the reported 3500m", got)
	}
}
