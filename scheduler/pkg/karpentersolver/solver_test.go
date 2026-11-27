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

package karpentersolver

import (
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
)

const (
	onDemand = "on-demand"
	spot     = "spot"
)

// newOffering builds an Offering object as the publisher would.
func newOffering(pool, instanceType, zone, capacityType, weight, cpu string, mods ...func(*expandedv1alpha1.Offering)) *expandedv1alpha1.Offering {
	o := &expandedv1alpha1.Offering{
		ObjectMeta: metav1.ObjectMeta{Name: pool + "." + instanceType + "." + zone + "." + capacityType},
		Spec: expandedv1alpha1.OfferingSpec{
			Pool:         pool,
			InstanceType: instanceType,
			Zone:         zone,
			CapacityType: capacityType,
			Labels: map[string]string{
				v1.LabelInstanceTypeStable: instanceType,
				v1.LabelOSStable:           "linux",
				v1.LabelArchStable:         "amd64",
			},
			Template: expandedv1alpha1.NodeTemplate{Labels: map[string]string{"team": pool}},
			Allocatable: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse(cpu),
				v1.ResourceMemory: resource.MustParse("64Gi"),
				v1.ResourcePods:   resource.MustParse("110"),
			},
			Weight: weight,
		},
	}
	for _, m := range mods {
		m(o)
	}
	return o
}

func withTaints(taints ...v1.Taint) func(*expandedv1alpha1.Offering) {
	return func(o *expandedv1alpha1.Offering) { o.Spec.Template.Taints = taints }
}

func newPod(name, cpu string, mods ...func(*v1.Pod)) *v1.Pod {
	p := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name)},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name:      "c",
			Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(cpu)}},
		}}},
	}
	for _, m := range mods {
		m(p)
	}
	return p
}

func withNodeSelector(kv ...string) func(*v1.Pod) {
	return func(p *v1.Pod) {
		if p.Spec.NodeSelector == nil {
			p.Spec.NodeSelector = map[string]string{}
		}
		for i := 0; i < len(kv); i += 2 {
			p.Spec.NodeSelector[kv[i]] = kv[i+1]
		}
	}
}

func withRequired(key string, op v1.NodeSelectorOperator, values ...string) func(*v1.Pod) {
	return func(p *v1.Pod) {
		if p.Spec.Affinity == nil {
			p.Spec.Affinity = &v1.Affinity{}
		}
		if p.Spec.Affinity.NodeAffinity == nil {
			p.Spec.Affinity.NodeAffinity = &v1.NodeAffinity{}
		}
		na := p.Spec.Affinity.NodeAffinity
		if na.RequiredDuringSchedulingIgnoredDuringExecution == nil {
			na.RequiredDuringSchedulingIgnoredDuringExecution = &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{{}}}
		}
		term := &na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0]
		term.MatchExpressions = append(term.MatchExpressions, v1.NodeSelectorRequirement{Key: key, Operator: op, Values: values})
	}
}

func withPreferred(weight int32, key string, values ...string) func(*v1.Pod) {
	return func(p *v1.Pod) {
		if p.Spec.Affinity == nil {
			p.Spec.Affinity = &v1.Affinity{}
		}
		if p.Spec.Affinity.NodeAffinity == nil {
			p.Spec.Affinity.NodeAffinity = &v1.NodeAffinity{}
		}
		na := p.Spec.Affinity.NodeAffinity
		na.PreferredDuringSchedulingIgnoredDuringExecution = append(na.PreferredDuringSchedulingIgnoredDuringExecution, v1.PreferredSchedulingTerm{
			Weight:     weight,
			Preference: v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{{Key: key, Operator: v1.NodeSelectorOpIn, Values: values}}},
		})
	}
}

func newDaemonSet(name, cpu string, mods ...func(*appsv1.DaemonSet)) *appsv1.DaemonSet {
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system"},
		Spec: appsv1.DaemonSetSpec{Template: v1.PodTemplateSpec{Spec: v1.PodSpec{Containers: []v1.Container{{
			Name:      "c",
			Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(cpu)}},
		}}}}},
	}
	for _, m := range mods {
		m(ds)
	}
	return ds
}

func newCatalog(objs ...*expandedv1alpha1.Offering) *Catalog {
	c := NewCatalog()
	for _, o := range objs {
		c.Upsert(o)
	}
	c.Refresh(klog.Background())
	return c
}

func names(offerings []*Offering) []string {
	out := make([]string, len(offerings))
	for i, o := range offerings {
		out[i] = o.Name()
	}
	return out
}

func poolNames(pools []*Pool) []string {
	out := make([]string, len(pools))
	for i, p := range pools {
		out[i] = p.Name
	}
	return out
}

func quantity(list v1.ResourceList, name v1.ResourceName) string {
	q, ok := list[name]
	if !ok {
		return "-"
	}
	return q.String()
}

func TestCatalogSortSharingAndWellKnown(t *testing.T) {
	c := newCatalog(
		newOffering("b", "s-2", "z1", onDemand, "2", "2"),
		newOffering("a", "s-4", "z1", onDemand, "4", "4"),
		newOffering("a", "s-2", "z2", onDemand, "2", "2"),
		newOffering("a", "s-2", "z1", spot, "1", "2"),
		newOffering("a", "s-2", "z1", onDemand, "2", "2"),
		newOffering("a", "t-2", "z1", onDemand, "2", "2"),
		newOffering("a", "bad", "z1", onDemand, "cheap", "2"),
	)
	if got, want := poolNames(c.Pools), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Fatalf("pools = %v, want %v", got, want)
	}
	a := c.Pool("a")
	want := []string{"a.s-2.z1.spot", "a.s-2.z1.on-demand", "a.s-2.z2.on-demand", "a.t-2.z1.on-demand", "a.s-4.z1.on-demand"}
	if got := names(a.Offerings); !slices.Equal(got, want) {
		t.Errorf("pool a offerings = %v, want %v (unparsable weight skipped)", got, want)
	}
	if c.Offering("a.bad.z1.on-demand") != nil {
		t.Error("offering with unparsable weight is in the catalog")
	}

	// Equal label sets share one Requirements map, across pools.
	aS2 := c.Offering("a.s-2.z1.on-demand")
	bS2 := c.Offering("b.s-2.z1.on-demand")
	if mapID(aS2.Requirements) != mapID(bS2.Requirements) {
		t.Error("equal label sets in two pools do not share Requirements")
	}
	if mapID(aS2.Requirements) == mapID(c.Offering("a.s-2.z2.on-demand").Requirements) {
		t.Error("different zones share Requirements")
	}
	if got := aS2.Requirements.String(); got != "kubernetes.io/arch In [amd64], kubernetes.io/os In [linux], node.kubernetes.io/instance-type In [s-2], sda.x-k8s.io/capacity-type In [on-demand], topology.kubernetes.io/zone In [z1]" {
		t.Errorf("offering requirements = %s", got)
	}
	if got := a.Requirements.String(); got != "sda.x-k8s.io/pool In [a], team In [a]" {
		t.Errorf("pool requirements = %s", got)
	}
	if aS2.Price != 2 {
		t.Errorf("price = %v", aS2.Price)
	}

	wantWellKnown := sets.New(v1.LabelInstanceTypeStable, v1.LabelOSStable, v1.LabelArchStable, "team",
		v1.LabelTopologyZone, sdav1alpha1.LabelCapacityType, sdav1alpha1.LabelPool, v1.LabelHostname)
	if !c.WellKnown.Equal(wantWellKnown) {
		t.Errorf("WellKnown = %v, want %v", sets.List(c.WellKnown), sets.List(wantWellKnown))
	}
}

func TestCatalogDirtyRefresh(t *testing.T) {
	logger := klog.Background()
	moving := newOffering("a", "s-4", "z1", onDemand, "4", "4")
	c := newCatalog(
		newOffering("a", "s-2", "z1", onDemand, "2", "2"),
		moving,
		newOffering("b", "s-2", "z1", onDemand, "2", "2"),
		newOffering("c", "s-2", "z1", onDemand, "2", "2"),
	)
	a, b, cc := c.Pool("a"), c.Pool("b"), c.Pool("c")

	c.Refresh(logger)
	if c.Pool("a") != a || c.Pool("b") != b {
		t.Fatal("Refresh without changes rebuilt a pool")
	}

	// An update rebuilds only its pool; claims keep the old one.
	c.Upsert(newOffering("a", "s-8", "z1", onDemand, "8", "8"))
	c.Refresh(logger)
	if c.Pool("a") == a || c.Pool("b") != b || c.Pool("c") != cc {
		t.Fatal("upsert in a: want only a rebuilt")
	}
	if len(a.Offerings) != 2 || len(c.Pool("a").Offerings) != 3 {
		t.Errorf("old pool a has %d offerings, new %d", len(a.Offerings), len(c.Pool("a").Offerings))
	}
	a = c.Pool("a")

	// Moving an offering to another pool rebuilds both.
	moved := moving.DeepCopy()
	moved.Spec.Pool = "b"
	c.Upsert(moved)
	c.Refresh(logger)
	if c.Pool("a") == a || c.Pool("b") == b || c.Pool("c") != cc {
		t.Fatal("move a->b: want a and b rebuilt")
	}
	if got := names(c.Pool("b").Offerings); !slices.Contains(got, moving.Name) {
		t.Errorf("pool b = %v, want it to hold %s", got, moving.Name)
	}
	if got := names(c.Pool("a").Offerings); slices.Contains(got, moving.Name) {
		t.Errorf("pool a = %v still holds %s", got, moving.Name)
	}
	if c.Offering(moving.Name).Object != moved {
		t.Error("Offering() does not return the moved offering")
	}
	a, b = c.Pool("a"), c.Pool("b")

	// Deleting the last offering of a pool removes it.
	c.Delete(newOffering("c", "s-2", "z1", onDemand, "2", "2"))
	c.Refresh(logger)
	if c.Pool("c") != nil || !slices.Equal(poolNames(c.Pools), []string{"a", "b"}) {
		t.Fatalf("pools after delete = %v", poolNames(c.Pools))
	}
	if c.Offering("c.s-2.z1.on-demand") != nil {
		t.Error("deleted offering still found")
	}
	if c.Pool("a") != a || c.Pool("b") != b {
		t.Fatal("delete in c rebuilt another pool")
	}

	// DaemonSets mark every pool dirty.
	c.SetDaemonSets([]*appsv1.DaemonSet{newDaemonSet("ds", "100m")})
	c.Refresh(logger)
	if c.Pool("a") == a || c.Pool("b") == b {
		t.Fatal("SetDaemonSets: want every pool rebuilt")
	}
	a, b = c.Pool("a"), c.Pool("b")

	// A new key changes WellKnown, so every pool is rebuilt.
	c.Upsert(newOffering("a", "g-1", "z1", onDemand, "9", "4", func(o *expandedv1alpha1.Offering) { o.Spec.Labels["gpu"] = "true" }))
	c.Refresh(logger)
	if !c.WellKnown.Has("gpu") {
		t.Error("WellKnown misses gpu")
	}
	if c.Pool("a") == a || c.Pool("b") == b {
		t.Fatal("WellKnown change: want every pool rebuilt")
	}
}

func TestDaemonOverheadGroups(t *testing.T) {
	hard := v1.Taint{Key: "dedicated", Value: "x", Effect: v1.TaintEffectNoSchedule}
	soft := v1.Taint{Key: "soft", Value: "x", Effect: v1.TaintEffectPreferNoSchedule}
	c := NewCatalog()
	for _, o := range []*expandedv1alpha1.Offering{
		newOffering("a", "s-2", "z1", onDemand, "2", "2"),
		newOffering("a", "s-4", "z1", onDemand, "4", "4"),
		newOffering("a", "s-2", "z2", onDemand, "2", "2"),
		newOffering("t", "s-2", "z1", onDemand, "2", "2", withTaints(hard, soft)),
	} {
		c.Upsert(o)
	}
	c.SetDaemonSets([]*appsv1.DaemonSet{
		newDaemonSet("everywhere", "100m"),
		newDaemonSet("zone-1", "200m", func(ds *appsv1.DaemonSet) {
			ds.Spec.Template.Spec.NodeSelector = map[string]string{v1.LabelTopologyZone: "z1"}
		}),
		newDaemonSet("gpu-only", "1", func(ds *appsv1.DaemonSet) {
			// gpu is not set by any offering: not well known, so it never runs.
			ds.Spec.Template.Spec.NodeSelector = map[string]string{"gpu": "true"}
		}),
		newDaemonSet("arm-only", "1", func(ds *appsv1.DaemonSet) {
			ds.Spec.Template.Spec.NodeSelector = map[string]string{v1.LabelArchStable: "arm64"}
		}),
		newDaemonSet("deleted", "1", func(ds *appsv1.DaemonSet) { ds.DeletionTimestamp = &metav1.Time{} }),
	})
	c.Refresh(klog.Background())

	a := c.Pool("a")
	if len(a.DaemonGroups) != 2 {
		t.Fatalf("pool a has %d groups, want 2 (z1, z2)", len(a.DaemonGroups))
	}
	for name, want := range map[string]string{
		"a.s-2.z1.on-demand": "300m/2",
		"a.s-4.z1.on-demand": "300m/2",
		"a.s-2.z2.on-demand": "100m/1",
		// The hard taint keeps every DaemonSet off; the soft one alone would not.
		"t.s-2.z1.on-demand": "-/-",
	} {
		o := c.Offering(name)
		overhead := c.Pool(o.Object.Spec.Pool).daemonOverhead(o)
		if got := quantity(overhead, v1.ResourceCPU) + "/" + quantity(overhead, v1.ResourcePods); got != want {
			t.Errorf("%s overhead = %s, want %s", name, got, want)
		}
	}

	// The soft taint alone is ignored, as Karpenter's added toleration does.
	c.Upsert(newOffering("t", "s-2", "z1", onDemand, "2", "2", withTaints(soft)))
	c.Refresh(klog.Background())
	o := c.Offering("t.s-2.z1.on-demand")
	if got := quantity(c.Pool("t").daemonOverhead(o), v1.ResourceCPU); got != "300m" {
		t.Errorf("soft-tainted pool overhead = %s, want 300m", got)
	}
}

func TestClaimCanAddNarrows(t *testing.T) {
	c := newCatalog(
		newOffering("a", "s-2", "z1", onDemand, "2", "2"),
		newOffering("a", "s-2", "z2", spot, "1", "2"),
		newOffering("a", "s-8", "z1", onDemand, "8", "8"),
		newOffering("a", "s-8", "z2", onDemand, "8", "8"),
		newOffering("a", "s-8", "z2", spot, "4", "8"),
	)
	claim := NewClaim("nc-1", c.Pool("a"), c.WellKnown)
	if got := claim.Requirements.Get(v1.LabelHostname).String(); got != "kubernetes.io/hostname In [nc-1]" {
		t.Errorf("hostname requirement = %s", got)
	}

	p1 := newPod("p1", "3", withNodeSelector(v1.LabelTopologyZone, "z2"))
	reqs, offerings, err := claim.CanAdd(p1, NewPodData(p1, false), false)
	if err != nil {
		t.Fatalf("CanAdd p1: %v", err)
	}
	if got, want := names(offerings), []string{"a.s-8.z2.spot", "a.s-8.z2.on-demand"}; !slices.Equal(got, want) {
		t.Errorf("survivors after p1 = %v, want %v", got, want)
	}
	if len(claim.Pods) != 0 || len(claim.Offerings) != 5 {
		t.Error("CanAdd changed the claim")
	}
	claim.Add(p1, NewPodData(p1, false), reqs, offerings)
	if got := claim.Requirements.Get(v1.LabelTopologyZone).String(); got != "topology.kubernetes.io/zone In [z2]" {
		t.Errorf("zone after p1 = %s", got)
	}

	p2 := newPod("p2", "1", withRequired(sdav1alpha1.LabelCapacityType, v1.NodeSelectorOpIn, spot))
	reqs, offerings, err = claim.CanAdd(p2, NewPodData(p2, false), false)
	if err != nil {
		t.Fatalf("CanAdd p2: %v", err)
	}
	claim.Add(p2, NewPodData(p2, false), reqs, offerings)
	if got := names(claim.Offerings); !slices.Equal(got, []string{"a.s-8.z2.spot"}) {
		t.Errorf("survivors after p2 = %v", got)
	}
	if got := quantity(claim.Requests, v1.ResourceCPU) + "/" + quantity(claim.Requests, v1.ResourcePods); got != "4/2" {
		t.Errorf("requests = %s, want 4/2", got)
	}

	// Too big for any survivor.
	p3 := newPod("p3", "5")
	if _, _, err := claim.CanAdd(p3, NewPodData(p3, false), false); err == nil {
		t.Error("CanAdd p3 succeeded on a full claim")
	}

	if !claim.RemovePod("p1") || claim.RemovePod("p1") {
		t.Error("RemovePod p1: want true once")
	}
	if got := quantity(claim.Requests, v1.ResourceCPU) + "/" + quantity(claim.Requests, v1.ResourcePods); got != "1/1" {
		t.Errorf("requests after RemovePod = %s, want 1/1", got)
	}
	if len(claim.Offerings) != 1 || !claim.Requirements.Has(sdav1alpha1.LabelCapacityType) {
		t.Error("RemovePod widened the claim")
	}
}

func TestClaimLabelsTheNodeLacks(t *testing.T) {
	c := newCatalog(
		newOffering("a", "s-2", "z1", onDemand, "2", "2"),
		newOffering("b", "g-2", "z1", onDemand, "2", "2", func(o *expandedv1alpha1.Offering) { o.Spec.Labels["gpu"] = "true" }),
	)
	for _, tc := range []struct {
		name string
		pod  *v1.Pod
		pool string
		ok   bool
	}{
		{"another pool's template label", newPod("p", "1", withNodeSelector("team", "b")), "a", false},
		{"own template label", newPod("p", "1", withNodeSelector("team", "a")), "a", true},
		{"offering label missing in the pool", newPod("p", "1", withNodeSelector("gpu", "true")), "a", false},
		{"offering label present", newPod("p", "1", withNodeSelector("gpu", "true")), "b", true},
		{"NotIn on a missing label", newPod("p", "1", withRequired("gpu", v1.NodeSelectorOpNotIn, "true")), "a", true},
		{"DoesNotExist on a missing label", newPod("p", "1", withRequired("gpu", v1.NodeSelectorOpDoesNotExist)), "a", true},
		{"DoesNotExist on a present label", newPod("p", "1", withRequired("gpu", v1.NodeSelectorOpDoesNotExist)), "b", false},
		{"unknown label", newPod("p", "1", withNodeSelector("foo", "bar")), "a", false},
	} {
		claim := NewClaim("nc-1", c.Pool(tc.pool), c.WellKnown)
		_, _, err := claim.CanAdd(tc.pod, NewPodData(tc.pod, false), false)
		if (err == nil) != tc.ok {
			t.Errorf("%s: CanAdd on %s = %v, want ok=%v", tc.name, tc.pool, err, tc.ok)
		}
	}
}

func TestClaimSkipsUnavailableOfferings(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	until := func(d time.Duration) func(*expandedv1alpha1.Offering) {
		return func(o *expandedv1alpha1.Offering) {
			o.Status.Unavailable = &expandedv1alpha1.Unavailability{Reason: "Stockout", Until: metav1.NewTime(now.Add(d))}
		}
	}
	c := newCatalog(
		newOffering("a", "s-2", "z1", onDemand, "1", "2", until(time.Minute)),
		newOffering("a", "s-2", "z2", onDemand, "2", "2", until(-time.Minute)),
		newOffering("a", "s-4", "z1", onDemand, "3", "4"),
	)
	c.Now = func() time.Time { return now }
	claim := NewClaim("nc-1", c.Pool("a"), c.WellKnown)
	p := newPod("p", "1")
	_, offerings, err := claim.CanAdd(p, NewPodData(p, false), false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(offerings), []string{"a.s-2.z2.on-demand", "a.s-4.z1.on-demand"}; !slices.Equal(got, want) {
		t.Errorf("survivors = %v, want %v", got, want)
	}
	if got := names(claim.Fit(nil)); !slices.Equal(got, []string{"a.s-2.z2.on-demand", "a.s-4.z1.on-demand"}) {
		t.Errorf("Fit = %v", got)
	}

	c.Now = func() time.Time { return now.Add(time.Hour) }
	_, offerings, _ = claim.CanAdd(p, NewPodData(p, false), false)
	if len(offerings) != 3 {
		t.Errorf("after Until: %v, want all three", names(offerings))
	}

	// Only unavailable offerings: the error says so.
	c2 := newCatalog(newOffering("a", "s-2", "z1", onDemand, "1", "2", until(time.Minute)))
	c2.Now = func() time.Time { return now }
	_, _, err = NewClaim("nc-2", c2.Pool("a"), c2.WellKnown).CanAdd(p, NewPodData(p, false), false)
	if err == nil || !strings.HasPrefix(err.Error(), "every offering is unavailable") {
		t.Errorf("err = %v", err)
	}
}

func TestClaimFrozenJoinRule(t *testing.T) {
	c := newCatalog(
		newOffering("a", "s-2", "z1", onDemand, "2", "2"),
		newOffering("a", "s-2", "z2", onDemand, "2", "2"),
		newOffering("a", "s-4", "z1", onDemand, "4", "4"),
		newOffering("a", "s-4", "z2", onDemand, "4", "4"),
	)
	newWritten := func() *Claim {
		claim := NewClaim("nc-1", c.Pool("a"), c.WellKnown)
		p := newPod("first", "1")
		reqs, offerings, err := claim.CanAdd(p, NewPodData(p, false), false)
		if err != nil {
			t.Fatal(err)
		}
		claim.Add(p, NewPodData(p, false), reqs, offerings)
		claim.Frozen = true
		return claim
	}

	// No requirements: CanAdd returns exactly fit.
	claim := newWritten()
	before := claim.Requirements
	p := newPod("plain", "1")
	reqs, offerings, err := claim.CanAdd(p, NewPodData(p, false), false)
	if err != nil {
		t.Fatalf("plain join rejected: %v", err)
	}
	claim.Add(p, NewPodData(p, false), reqs, offerings)
	if len(claim.Offerings) != 4 || mapID(claim.Requirements) != mapID(before) {
		t.Errorf("plain join: offerings %v, requirements replaced=%v", names(claim.Offerings), mapID(claim.Requirements) != mapID(before))
	}

	// Larger requests: fit shrinks to s-4, and CanAdd keeps all of fit.
	big := newPod("big", "1500m")
	reqs, offerings, err = claim.CanAdd(big, NewPodData(big, false), false)
	if err != nil {
		t.Fatalf("big join rejected: %v", err)
	}
	claim.Add(big, NewPodData(big, false), reqs, offerings)
	if got, want := names(claim.Offerings), []string{"a.s-4.z1.on-demand", "a.s-4.z2.on-demand"}; !slices.Equal(got, want) {
		t.Errorf("after big join: %v, want %v", got, want)
	}
	if claim.Requirements.Has(v1.LabelInstanceTypeStable) || mapID(claim.Requirements) != mapID(before) {
		t.Error("a frozen claim's requirements changed")
	}

	// A pod whose requirements drop a fitting offering is rejected.
	zonal := newPod("zonal", "1", withNodeSelector(v1.LabelTopologyZone, "z1"))
	if _, _, err := newWritten().CanAdd(zonal, NewPodData(zonal, false), false); err == nil {
		t.Error("zonal join accepted although it drops the z2 offerings")
	}
	// The same pod is fine while the claim is held.
	held := newWritten()
	held.Frozen = false
	if _, offerings, err := held.CanAdd(zonal, NewPodData(zonal, false), false); err != nil || len(offerings) != 2 {
		t.Errorf("zonal on a held claim: %v, %v", names(offerings), err)
	}
	// A requirement that every fitting offering meets is fine.
	linux := newPod("linux", "1", withNodeSelector(v1.LabelOSStable, "linux"))
	if _, _, err := newWritten().CanAdd(linux, NewPodData(linux, false), false); err != nil {
		t.Errorf("linux join rejected: %v", err)
	}
}

func TestNodeClaimSpecAndDaemonOverhead(t *testing.T) {
	taint := v1.Taint{Key: "dedicated", Value: "a", Effect: v1.TaintEffectNoSchedule}
	c := NewCatalog()
	for _, o := range []*expandedv1alpha1.Offering{
		newOffering("a", "s-2", "z2", spot, "1", "2", withTaints(taint)),
		newOffering("a", "s-2", "z1", onDemand, "2", "2", withTaints(taint)),
		newOffering("a", "s-4", "z1", onDemand, "4", "4", withTaints(taint)),
		newOffering("a", "s-4", "z3", onDemand, "4", "4", withTaints(taint)),
	} {
		c.Upsert(o)
	}
	tolerate := func(ds *appsv1.DaemonSet) {
		ds.Spec.Template.Spec.Tolerations = []v1.Toleration{{Operator: v1.TolerationOpExists}}
	}
	c.SetDaemonSets([]*appsv1.DaemonSet{
		newDaemonSet("everywhere", "100m", tolerate),
		newDaemonSet("zone-1", "400m", tolerate, func(ds *appsv1.DaemonSet) {
			ds.Spec.Template.Spec.NodeSelector = map[string]string{v1.LabelTopologyZone: "z1"}
		}),
		newDaemonSet("not-z3", "50m", tolerate, func(ds *appsv1.DaemonSet) {
			ds.Spec.Template.Spec.Affinity = &v1.Affinity{NodeAffinity: &v1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
				NodeSelectorTerms: []v1.NodeSelectorTerm{{MatchExpressions: []v1.NodeSelectorRequirement{{Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpNotIn, Values: []string{"z3"}}}}},
			}}}
		}),
	})
	c.Refresh(klog.Background())

	claim := NewClaim("nc-1", c.Pool("a"), c.WellKnown)
	p := newPod("p", "1",
		func(p *v1.Pod) {
			p.Spec.Tolerations = []v1.Toleration{{Key: "dedicated", Operator: v1.TolerationOpExists}}
		},
		withRequired(v1.LabelArchStable, v1.NodeSelectorOpIn, "amd64"),
		withRequired("example.com/no", v1.NodeSelectorOpDoesNotExist),
		withRequired(v1.LabelTopologyZone, v1.NodeSelectorOpNotIn, "z9"),
	)
	reqs, offerings, err := claim.CanAdd(p, NewPodData(p, false), false)
	if err != nil {
		t.Fatal(err)
	}
	claim.Add(p, NewPodData(p, false), reqs, offerings)

	// Groups: z2 = 150m/2, z1 = 550m/3, z3 = 100m/1.
	if got := quantity(claim.DaemonOverhead(false), v1.ResourceCPU) + "/" + quantity(claim.DaemonOverhead(false), v1.ResourcePods); got != "100m/1" {
		t.Errorf("min overhead = %s, want 100m/1", got)
	}
	if got := quantity(claim.DaemonOverhead(true), v1.ResourceCPU) + "/" + quantity(claim.DaemonOverhead(true), v1.ResourcePods); got != "550m/3" {
		t.Errorf("max overhead = %s, want 550m/3", got)
	}

	spec := claim.NodeClaimSpec(false)
	want := []v1.NodeSelectorRequirement{
		{Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: []string{"s-2", "s-4"}},
		{Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpIn, Values: []string{"z2", "z1", "z3"}},
		{Key: sdav1alpha1.LabelCapacityType, Operator: v1.NodeSelectorOpIn, Values: []string{spot, onDemand}},
		{Key: "example.com/no", Operator: v1.NodeSelectorOpDoesNotExist},
		{Key: v1.LabelArchStable, Operator: v1.NodeSelectorOpIn, Values: []string{"amd64"}},
	}
	if !equalRequirements(spec.Requirements, want) {
		t.Errorf("requirements =\n%v\nwant\n%v", spec.Requirements, want)
	}
	if spec.Pool != "a" {
		t.Errorf("pool = %s", spec.Pool)
	}
	if got := spec.Labels; len(got) != 2 || got["team"] != "a" || got[sdav1alpha1.LabelPool] != "a" {
		t.Errorf("labels = %v", got)
	}
	if len(spec.Taints) != 1 || spec.Taints[0] != taint {
		t.Errorf("taints = %v", spec.Taints)
	}
	if got := quantity(spec.Resources.Requests, v1.ResourceCPU) + "/" + quantity(spec.Resources.Requests, v1.ResourcePods); got != "1100m/2" {
		t.Errorf("requests (min overhead) = %s, want 1100m/2", got)
	}
	if got := quantity(claim.NodeClaimSpec(true).Resources.Requests, v1.ResourceCPU); got != "1550m" {
		t.Errorf("requests (max overhead) = %s, want 1550m", got)
	}
	// The spec owns its maps.
	spec.Labels["x"] = "y"
	if _, ok := c.Pool("a").Labels["x"]; ok {
		t.Error("NodeClaimSpec labels alias the pool's")
	}

	// A group with no overhead makes the minimum empty.
	c.SetDaemonSets([]*appsv1.DaemonSet{newDaemonSet("zone-1", "400m", tolerate, func(ds *appsv1.DaemonSet) {
		ds.Spec.Template.Spec.NodeSelector = map[string]string{v1.LabelTopologyZone: "z1"}
	})})
	c.Refresh(klog.Background())
	claim = NewClaim("nc-2", c.Pool("a"), c.WellKnown)
	if got := claim.DaemonOverhead(false); len(got) != 0 {
		t.Errorf("min overhead with an empty group = %v, want empty", got)
	}
	if got := quantity(claim.DaemonOverhead(true), v1.ResourceCPU); got != "400m" {
		t.Errorf("max overhead = %s, want 400m", got)
	}
}

func equalRequirements(a, b []v1.NodeSelectorRequirement) bool {
	return slices.EqualFunc(a, b, func(x, y v1.NodeSelectorRequirement) bool {
		return x.Key == y.Key && x.Operator == y.Operator && slices.Equal(x.Values, y.Values)
	})
}

func TestNodeClaimSpecCapsInstanceTypes(t *testing.T) {
	var objs []*expandedv1alpha1.Offering
	for i := range maxInstanceTypes + 5 {
		objs = append(objs, newOffering("a", "t-"+string(rune('a'+i/26/26%26))+string(rune('a'+i/26%26))+string(rune('a'+i%26)), "z1", onDemand, "1", "2"))
	}
	objs = append(objs, newOffering("a", "zzz", "z9", onDemand, "9", "2"))
	c := newCatalog(objs...)
	spec := NewClaim("nc-1", c.Pool("a"), c.WellKnown).NodeClaimSpec(false)
	if got := len(spec.Requirements[0].Values); got != maxInstanceTypes {
		t.Errorf("instance types = %d, want %d", got, maxInstanceTypes)
	}
	if got := spec.Requirements[1].Values; !slices.Equal(got, []string{"z1"}) {
		t.Errorf("zones = %v, want only those of the listed types", got)
	}
}

func newScheduler(c *Catalog) *Scheduler {
	n := 0
	return &Scheduler{Catalog: c, NewName: func() string {
		n++
		return "nc-" + string(rune('0'+n))
	}}
}

func TestScheduleFirstPoolByName(t *testing.T) {
	c := newCatalog(
		newOffering("b-cheap", "s-2", "z1", onDemand, "1", "2"),
		newOffering("a-dear", "s-2", "z1", onDemand, "9", "2"),
	)
	s := newScheduler(c)
	p := newPod("p", "1")
	claim, created, err := s.Schedule(klog.Background(), p, nil)
	if err != nil || !created {
		t.Fatalf("Schedule = %v, %v", created, err)
	}
	if claim.Pool.Name != "a-dear" || claim.Name != "nc-1" || len(claim.Pods) != 1 || claim.Pods[0] != p {
		t.Errorf("claim = %s on %s with %d pods", claim.Name, claim.Pool.Name, len(claim.Pods))
	}

	// Nothing fits: the error names the pools.
	_, _, err = s.Schedule(klog.Background(), newPod("huge", "64"), nil)
	if err == nil {
		t.Fatal("huge pod scheduled")
	}
	for _, pool := range []string{"pool a-dear", "pool b-cheap"} {
		if !strings.Contains(err.Error(), pool) {
			t.Errorf("error %q does not mention %s", err, pool)
		}
	}
}

func TestScheduleRelaxesPreferredTerm(t *testing.T) {
	c := newCatalog(
		newOffering("a", "s-2", "z1", onDemand, "1", "2"),
		newOffering("a", "s-2", "z2", onDemand, "2", "2"),
	)
	s := newScheduler(c)

	// Satisfiable preference: it narrows the claim like a requirement.
	p := newPod("p", "1", withPreferred(10, v1.LabelTopologyZone, "z2"))
	claim, _, err := s.Schedule(klog.Background(), p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(claim.Offerings); !slices.Equal(got, []string{"a.s-2.z2.on-demand"}) {
		t.Errorf("preferred z2: %v", got)
	}

	// Unsatisfiable preference: relaxed, then the pod goes anywhere.
	q := newPod("q", "1", withPreferred(10, v1.LabelTopologyZone, "z9"))
	before := q.DeepCopy()
	claim, created, err := s.Schedule(klog.Background(), q, nil)
	if err != nil || !created {
		t.Fatalf("Schedule = %v, %v", created, err)
	}
	if len(claim.Offerings) != 2 {
		t.Errorf("after relaxing: %v", names(claim.Offerings))
	}
	if claim.Pods[0] != q || len(q.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != len(before.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) {
		t.Error("Schedule relaxed the caller's pod instead of a copy")
	}

	// Required alternatives: the first term fails, the second is tried.
	r := newPod("r", "1", func(p *v1.Pod) {
		p.Spec.Affinity = &v1.Affinity{NodeAffinity: &v1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{
			{MatchExpressions: []v1.NodeSelectorRequirement{{Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpIn, Values: []string{"z9"}}}},
			{MatchExpressions: []v1.NodeSelectorRequirement{{Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpIn, Values: []string{"z1"}}}},
		}}}}
	})
	claim, _, err = s.Schedule(klog.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(claim.Offerings); !slices.Equal(got, []string{"a.s-2.z1.on-demand"}) {
		t.Errorf("second required term: %v", got)
	}
}

func TestScheduleJoinsExistingClaims(t *testing.T) {
	c := newCatalog(newOffering("a", "s-8", "z1", onDemand, "1", "8"))
	s := newScheduler(c)
	logger := klog.Background()
	one, _, _ := s.Schedule(logger, newPod("p1", "1"), nil)
	two, _, _ := s.Schedule(logger, newPod("p2", "1"), []*Claim{one})
	if one != two {
		t.Fatal("second pod opened a new claim instead of joining")
	}
	other := NewClaim("nc-other", c.Pool("a"), c.WellKnown)

	// The caller passes claims fewest pods first; the first that takes the pod wins.
	claims := []*Claim{other, one}
	got, created, err := s.Schedule(logger, newPod("p3", "1"), claims)
	if err != nil || created || got != other {
		t.Fatalf("joined %v (created=%v, err=%v), want the claim with the fewest pods", got, created, err)
	}

	// Join can veto a claim.
	s.Join = func(c *Claim, _ *v1.Pod, _ Requirements, _ []*Offering) bool { return c != other }
	got, _, _ = s.Schedule(logger, newPod("p4", "1"), claims)
	if got != one {
		t.Errorf("Join veto ignored: joined %s", got.Name)
	}
	if len(other.Pods) != 1 || len(one.Pods) != 3 {
		t.Errorf("pods: other %d, one %d", len(other.Pods), len(one.Pods))
	}
}

func TestNewClaimOptions(t *testing.T) {
	hard := v1.Taint{Key: "dedicated", Value: "x", Effect: v1.TaintEffectNoSchedule}
	soft := v1.Taint{Key: "soft", Value: "x", Effect: v1.TaintEffectPreferNoSchedule}
	c := newCatalog(
		newOffering("a", "s-2", "z1", onDemand, "2", "2"),
		newOffering("b", "s-2", "z1", onDemand, "1", "2", withTaints(hard)),
		newOffering("c", "s-2", "z1", onDemand, "1", "2", withTaints(soft)),
		newOffering("d", "s-1", "z1", onDemand, "1", "1"),
	)
	s := newScheduler(c)
	p := newPod("p", "1500m")
	options := s.NewClaimOptions(p, NewPodData(p, true), true)
	var pools []string
	for _, o := range options {
		pools = append(pools, o.Claim.Pool.Name)
		if len(o.Claim.Pods) != 0 || len(o.Offerings) != 1 || o.Claim.Name != "nc-1" {
			t.Errorf("option %s: pods %d, offerings %v, name %s", o.Claim.Pool.Name, len(o.Claim.Pods), names(o.Offerings), o.Claim.Name)
		}
	}
	if !slices.Equal(pools, []string{"a", "c"}) {
		t.Errorf("options = %v, want [a c] (b tainted, d too small)", pools)
	}
	if options := s.NewClaimOptions(p, NewPodData(p, true), false); len(options) != 1 {
		t.Errorf("with PreferNoSchedule enforced: %d options, want 1", len(options))
	}
}

func TestMemoMatchesPlainFilter(t *testing.T) {
	var objs []*expandedv1alpha1.Offering
	for _, pool := range []string{"a", "b"} {
		for _, it := range []string{"s-1", "s-2", "s-4"} {
			for _, z := range []string{"z1", "z2", "z3"} {
				for _, ct := range []string{onDemand, spot} {
					objs = append(objs, newOffering(pool, it, z, ct, "1", it[2:]))
				}
			}
		}
	}
	plain := newCatalog(objs...)
	memo := newCatalog(objs...)
	memo.Memo = true
	for _, p := range []*v1.Pod{
		newPod("p1", "1"),
		newPod("p2", "1500m", withRequired(v1.LabelTopologyZone, v1.NodeSelectorOpNotIn, "z1")),
		newPod("p3", "3", withNodeSelector(sdav1alpha1.LabelCapacityType, spot)),
		newPod("p4", "1", withNodeSelector("gpu", "true")),
	} {
		for _, pool := range []string{"a", "b"} {
			_, want, wantErr := NewClaim("nc", plain.Pool(pool), plain.WellKnown).CanAdd(p, NewPodData(p, false), false)
			_, got, gotErr := NewClaim("nc", memo.Pool(pool), memo.WellKnown).CanAdd(p, NewPodData(p, false), false)
			if !slices.Equal(names(got), names(want)) || (gotErr == nil) != (wantErr == nil) {
				t.Errorf("%s on %s: memo %v/%v, plain %v/%v", p.Name, pool, names(got), gotErr, names(want), wantErr)
			}
		}
	}
}

func TestHandBuiltOfferingHasNoOverhead(t *testing.T) {
	c := NewCatalog()
	c.Upsert(newOffering("a", "s-2", "z1", onDemand, "1", "2"))
	c.SetDaemonSets([]*appsv1.DaemonSet{newDaemonSet("ds", "500m")})
	c.Refresh(klog.Background())
	pool := c.Pool("a")

	copied := *c.Offering("a.s-2.z1.on-demand")
	copied.Allocatable = v1.ResourceList{v1.ResourceCPU: resource.MustParse("1600m"), v1.ResourcePods: resource.MustParse("10")}
	claim := NewClaim("nc-1", pool, c.WellKnown)
	claim.Offerings = []*Offering{&copied}
	p := newPod("p", "1")
	if _, _, err := claim.CanAdd(p, NewPodData(p, false), false); err != nil {
		t.Errorf("copied offering keeps its group: 1 + 500m fits 1600m, got %v", err)
	}
	big := newPod("big", "1200m")
	if _, _, err := claim.CanAdd(big, NewPodData(big, false), false); err == nil {
		t.Error("copied offering lost its DaemonSet overhead")
	}

	zero := &Offering{Object: copied.Object, Requirements: copied.Requirements, Allocatable: copied.Allocatable}
	claim.Offerings = []*Offering{zero}
	if _, _, err := claim.CanAdd(big, NewPodData(big, false), false); err != nil {
		t.Errorf("zero-group offering: %v", err)
	}
	if got := claim.DaemonOverhead(true); len(got) != 0 {
		t.Errorf("zero-group overhead = %v", got)
	}
}

func TestHasPodToPodRules(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*v1.Pod)
		want bool
	}{
		{"none", func(*v1.Pod) {}, false},
		{"spread DoNotSchedule", func(p *v1.Pod) {
			p.Spec.TopologySpreadConstraints = []v1.TopologySpreadConstraint{{WhenUnsatisfiable: v1.DoNotSchedule}}
		}, true},
		{"spread ScheduleAnyway", func(p *v1.Pod) {
			p.Spec.TopologySpreadConstraints = []v1.TopologySpreadConstraint{{WhenUnsatisfiable: v1.ScheduleAnyway}}
		}, false},
		{"required anti-affinity", func(p *v1.Pod) {
			p.Spec.Affinity = &v1.Affinity{PodAntiAffinity: &v1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []v1.PodAffinityTerm{{}}}}
		}, true},
		{"preferred affinity", func(p *v1.Pod) {
			p.Spec.Affinity = &v1.Affinity{PodAffinity: &v1.PodAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []v1.WeightedPodAffinityTerm{{}}}}
		}, false},
	} {
		if got := HasPodToPodRules(newPod("p", "1", tc.mod)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
