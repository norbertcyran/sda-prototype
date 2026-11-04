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
	"slices"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	factorizedv1alpha1 "example.com/sda-prototype/api/factorized/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	factorizedlisters "example.com/sda-prototype/pkg/client/listers/factorized/v1alpha1"
)

const familyLabel = "example.com/family"

// factorizedObjects is a factorized model: s-2 and s-4 of the standard family
// and m-4 of the highmem family, all described by one ShapeProfile. The
// general pool selects the standard family in two zones; the tainted batch
// pool selects s-4 by name in one zone, on-demand or spot at 30% of the price.
type factorizedObjects struct {
	instanceTypes []*factorizedv1alpha1.InstanceType
	pools         []*factorizedv1alpha1.CapacityPool
	profiles      []*factorizedv1alpha1.ShapeProfile
}

var batchPoolTaint = v1.Taint{Key: "workload", Value: "batch", Effect: v1.TaintEffectNoSchedule}

func newFactorizedObjects() *factorizedObjects {
	its := []*factorizedv1alpha1.InstanceType{
		catalogEntry("s-2", 2, "0.1", "standard"),
		catalogEntry("s-4", 4, "0.2", "standard"),
		catalogEntry("m-4", 4, "0.3", "highmem"),
	}
	general := capacityPool("general", "profile-a", in(familyLabel, "standard"), []string{"zone-a", "zone-b"}, []string{"on-demand"})
	batch := capacityPool("batch", "profile-a", in(v1.LabelInstanceTypeStable, "s-4"), []string{"zone-a"}, []string{"on-demand", "spot"})
	batch.Spec.Template = factorizedv1alpha1.NodeTemplate{
		Labels: map[string]string{"workload": "batch"},
		Taints: []v1.Taint{batchPoolTaint},
	}
	batch.Spec.PriceModifiers = []factorizedv1alpha1.PriceModifier{
		{Requirements: []v1.NodeSelectorRequirement{in(sdav1alpha1.LabelCapacityType, "spot")}, Multiplier: "0.3"},
	}
	return &factorizedObjects{
		instanceTypes: its,
		pools:         []*factorizedv1alpha1.CapacityPool{general, batch},
		profiles:      []*factorizedv1alpha1.ShapeProfile{shapeProfile("profile-a", its...)},
	}
}

func (o *factorizedObjects) source(t *testing.T) *factorizedSource {
	t.Helper()
	return &factorizedSource{
		instanceTypes: factorizedlisters.NewInstanceTypeLister(indexerWith(t, o.instanceTypes)),
		pools:         factorizedlisters.NewCapacityPoolLister(indexerWith(t, o.pools)),
		profiles:      factorizedlisters.NewShapeProfileLister(indexerWith(t, o.profiles)),
	}
}

func (o *factorizedObjects) pool(name string) *factorizedv1alpha1.CapacityPool {
	return o.pools[slices.IndexFunc(o.pools, func(p *factorizedv1alpha1.CapacityPool) bool { return p.Name == name })]
}

func catalogEntry(name string, cpus int64, basePrice, family string) *factorizedv1alpha1.InstanceType {
	return &factorizedv1alpha1.InstanceType{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: factorizedv1alpha1.InstanceTypeSpec{
			Capacity: v1.ResourceList{
				v1.ResourceCPU:    *resource.NewQuantity(cpus, resource.DecimalSI),
				v1.ResourceMemory: resource.MustParse("16Gi"),
				v1.ResourcePods:   resource.MustParse("110"),
			},
			Labels:    map[string]string{v1.LabelInstanceTypeStable: name, v1.LabelOSStable: "linux", familyLabel: family},
			BasePrice: basePrice,
		},
	}
}

// shapeProfile returns a profile in which every given type has 100m CPU less
// allocatable than capacity.
func shapeProfile(name string, its ...*factorizedv1alpha1.InstanceType) *factorizedv1alpha1.ShapeProfile {
	profile := &factorizedv1alpha1.ShapeProfile{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for _, it := range its {
		profile.Status.Shapes = append(profile.Status.Shapes, factorizedv1alpha1.Shape{InstanceType: it.Name, Allocatable: lessCPU(it.Spec.Capacity, "100m")})
	}
	return profile
}

func lessCPU(capacity v1.ResourceList, reserved string) v1.ResourceList {
	allocatable := capacity.DeepCopy()
	cpu := allocatable[v1.ResourceCPU]
	cpu.Sub(resource.MustParse(reserved))
	allocatable[v1.ResourceCPU] = cpu
	return allocatable
}

func capacityPool(name, profile string, selector v1.NodeSelectorRequirement, zones, capacityTypes []string) *factorizedv1alpha1.CapacityPool {
	return &factorizedv1alpha1.CapacityPool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: factorizedv1alpha1.CapacityPoolSpec{
			InstanceTypeSelector: []v1.NodeSelectorRequirement{selector},
			Requirements: []v1.NodeSelectorRequirement{
				in(v1.LabelTopologyZone, zones...),
				in(sdav1alpha1.LabelCapacityType, capacityTypes...),
			},
		},
		Status: factorizedv1alpha1.CapacityPoolStatus{ShapeProfile: profile},
	}
}

func in(key string, values ...string) v1.NodeSelectorRequirement {
	return v1.NodeSelectorRequirement{Key: key, Operator: v1.NodeSelectorOpIn, Values: values}
}

func candidateNames(t *testing.T, source CandidateSource) []string {
	t.Helper()
	candidates, err := source.Candidates()
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	var names []string
	for _, c := range candidates {
		names = append(names, c.String())
	}
	slices.Sort(names)
	return names
}

func TestFactorizedCandidates(t *testing.T) {
	objects := newFactorizedObjects()
	source := objects.source(t)

	want := []string{
		"batch/s-4/zone-a/on-demand",
		"batch/s-4/zone-a/spot",
		"general/s-2/zone-a/on-demand",
		"general/s-2/zone-b/on-demand",
		"general/s-4/zone-a/on-demand",
		"general/s-4/zone-b/on-demand",
	}
	if got := candidateNames(t, source); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}

	got, err := source.Lookup("batch", "s-4", "zone-a", "spot")
	if err != nil || got == nil {
		t.Fatalf("Lookup(batch/s-4/zone-a/spot) = %v, %v", got, err)
	}
	s4 := objects.instanceTypes[1]
	wantSpot := &Candidate{
		Pool:         "batch",
		InstanceType: "s-4",
		Zone:         "zone-a",
		CapacityType: "spot",
		Labels: map[string]string{
			v1.LabelInstanceTypeStable:    "s-4",
			v1.LabelOSStable:              "linux",
			familyLabel:                   "standard",
			"workload":                    "batch",
			sdav1alpha1.LabelPool:         "batch",
			v1.LabelTopologyZone:          "zone-a",
			sdav1alpha1.LabelCapacityType: "spot",
		},
		Taints:      []v1.Taint{batchPoolTaint},
		Capacity:    s4.Spec.Capacity,
		Allocatable: lessCPU(s4.Spec.Capacity, "100m"),
		// Exactly 0.2 × 0.3, not 0.06000000000000001.
		Price: 0.06,
	}
	if !equality.Semantic.DeepEqual(got, wantSpot) {
		t.Errorf("candidate = %+v\nwant %+v", got, wantSpot)
	}
}

func TestFactorizedCandidatesNeedTheReferencedProfile(t *testing.T) {
	generalOnly := []string{
		"general/s-2/zone-a/on-demand",
		"general/s-2/zone-b/on-demand",
		"general/s-4/zone-a/on-demand",
		"general/s-4/zone-b/on-demand",
	}
	tests := []struct {
		name   string
		modify func(o *factorizedObjects)
		want   []string
	}{
		{
			name:   "status not written yet",
			modify: func(o *factorizedObjects) { o.pool("batch").Status.ShapeProfile = "" },
			want:   generalOnly,
		},
		{
			name: "referenced profile not published yet",
			modify: func(o *factorizedObjects) {
				// The pool moved to a new configuration; the old profile must not
				// stand in for the new one.
				o.pool("batch").Status.ShapeProfile = "profile-b"
			},
			want: generalOnly,
		},
		{
			name: "profile without a shape for a selected type",
			modify: func(o *factorizedObjects) {
				o.profiles[0] = shapeProfile("profile-a", o.instanceTypes[0])
			},
			want: []string{"general/s-2/zone-a/on-demand", "general/s-2/zone-b/on-demand"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects := newFactorizedObjects()
			tc.modify(objects)
			source := objects.source(t)
			if got := candidateNames(t, source); !slices.Equal(got, tc.want) {
				t.Errorf("candidates = %v, want %v", got, tc.want)
			}
			if c, err := source.Lookup("batch", "s-4", "zone-a", "spot"); err != nil || c != nil {
				t.Errorf("Lookup(batch/s-4/zone-a/spot) = %v, %v; want nil", c, err)
			}
		})
	}
}

func TestFactorizedPriceModifiers(t *testing.T) {
	spot := factorizedv1alpha1.PriceModifier{Requirements: []v1.NodeSelectorRequirement{in(sdav1alpha1.LabelCapacityType, "spot")}, Multiplier: "0.3"}
	tests := []struct {
		name      string
		modifiers []factorizedv1alpha1.PriceModifier
		want      map[string]float64
	}{
		{
			name: "no modifiers: base price",
			want: map[string]float64{"zone-a/on-demand": 0.2, "zone-b/on-demand": 0.2, "zone-a/spot": 0.2, "zone-b/spot": 0.2},
		},
		{
			name:      "only matching modifiers apply",
			modifiers: []factorizedv1alpha1.PriceModifier{spot},
			want:      map[string]float64{"zone-a/on-demand": 0.2, "zone-b/on-demand": 0.2, "zone-a/spot": 0.06, "zone-b/spot": 0.06},
		},
		{
			name: "matching modifiers multiply, also on catalog labels",
			modifiers: []factorizedv1alpha1.PriceModifier{
				spot,
				{Requirements: []v1.NodeSelectorRequirement{in(familyLabel, "standard")}, Multiplier: "0.5"},
				{Requirements: []v1.NodeSelectorRequirement{in(v1.LabelTopologyZone, "zone-b")}, Multiplier: "1.5"},
			},
			want: map[string]float64{"zone-a/on-demand": 0.1, "zone-b/on-demand": 0.15, "zone-a/spot": 0.03, "zone-b/spot": 0.045},
		},
		{
			name:      "no requirements apply to every node",
			modifiers: []factorizedv1alpha1.PriceModifier{{Multiplier: "2"}},
			want:      map[string]float64{"zone-a/on-demand": 0.4, "zone-b/on-demand": 0.4, "zone-a/spot": 0.4, "zone-b/spot": 0.4},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects := newFactorizedObjects()
			pool := capacityPool("pool", "profile-a", in(v1.LabelInstanceTypeStable, "s-4"), []string{"zone-a", "zone-b"}, []string{"on-demand", "spot"})
			pool.Spec.PriceModifiers = tc.modifiers
			objects.pools = []*factorizedv1alpha1.CapacityPool{pool}
			candidates, err := objects.source(t).Candidates()
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]float64{}
			for _, c := range candidates {
				got[c.Zone+"/"+c.CapacityType] = c.Price
			}
			if !equality.Semantic.DeepEqual(got, tc.want) {
				t.Errorf("prices = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFactorizedLookup(t *testing.T) {
	tests := []struct {
		name                                   string
		pool, instanceType, zone, capacityType string
		wantFound                              bool
	}{
		{name: "offered", pool: "general", instanceType: "s-2", zone: "zone-b", capacityType: "on-demand", wantFound: true},
		{name: "zone the pool doesn't allow", pool: "batch", instanceType: "s-4", zone: "zone-b", capacityType: "spot"},
		{name: "capacity type the pool doesn't allow", pool: "general", instanceType: "s-2", zone: "zone-a", capacityType: "spot"},
		{name: "type the pool doesn't select", pool: "general", instanceType: "m-4", zone: "zone-a", capacityType: "on-demand"},
		{name: "unknown type", pool: "general", instanceType: "s-64", zone: "zone-a", capacityType: "on-demand"},
		{name: "unknown pool", pool: "gone", instanceType: "s-2", zone: "zone-a", capacityType: "on-demand"},
	}
	source := newFactorizedObjects().source(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := source.Lookup(tc.pool, tc.instanceType, tc.zone, tc.capacityType)
			if err != nil {
				t.Fatal(err)
			}
			if found := c != nil; found != tc.wantFound {
				t.Fatalf("found = %v, want %v", found, tc.wantFound)
			}
			if c != nil && (c.Pool != tc.pool || c.InstanceType != tc.instanceType || c.Zone != tc.zone || c.CapacityType != tc.capacityType) {
				t.Errorf("Lookup returned %s", c)
			}
		})
	}
}

func TestFactorizedRejectsUnsupportedRequirements(t *testing.T) {
	tests := map[string][]v1.NodeSelectorRequirement{
		"missing capacity type": {in(v1.LabelTopologyZone, "zone-a")},
		"unsupported key":       {in(v1.LabelTopologyZone, "zone-a"), in(sdav1alpha1.LabelCapacityType, "spot"), in("example.com/rack", "r1")},
		"unsupported operator": {
			in(v1.LabelTopologyZone, "zone-a"),
			{Key: sdav1alpha1.LabelCapacityType, Operator: v1.NodeSelectorOpNotIn, Values: []string{"spot"}},
		},
		"listed twice": {in(v1.LabelTopologyZone, "zone-a"), in(v1.LabelTopologyZone, "zone-b"), in(sdav1alpha1.LabelCapacityType, "spot")},
	}
	for name, requirements := range tests {
		t.Run(name, func(t *testing.T) {
			objects := newFactorizedObjects()
			objects.pool("general").Spec.Requirements = requirements
			if _, err := objects.source(t).Candidates(); err == nil {
				t.Error("Candidates succeeded, want an error naming the invalid pool")
			}
		})
	}
}
