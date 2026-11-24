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
// and m-4 of the highmem family. s-4 is also offered as spot in zone-a, at
// 30% of the price. The general pool requires the standard family, on-demand,
// in two zones; the tainted batch pool requires s-4 by name in zone-a.
type factorizedObjects struct {
	instanceTypes []*factorizedv1alpha1.InstanceType
	pools         []*factorizedv1alpha1.CapacityPool
}

var batchPoolTaint = v1.Taint{Key: "workload", Value: "batch", Effect: v1.TaintEffectNoSchedule}

func newFactorizedObjects() *factorizedObjects {
	s2 := catalogEntry("s-2", 2, "standard", offering("zone-a", "on-demand", "0.1"), offering("zone-b", "on-demand", "0.1"))
	s4 := catalogEntry("s-4", 4, "standard", offering("zone-a", "on-demand", "0.2"), offering("zone-b", "on-demand", "0.2"), offering("zone-a", "spot", "0.06"))
	m4 := catalogEntry("m-4", 4, "highmem", offering("zone-a", "on-demand", "0.3"))
	its := []*factorizedv1alpha1.InstanceType{s2, s4, m4}
	general := capacityPool("general", its, in(familyLabel, "standard"), in(v1.LabelTopologyZone, "zone-a", "zone-b"), in(sdav1alpha1.LabelCapacityType, "on-demand"))
	batch := capacityPool("batch", its, in(v1.LabelInstanceTypeStable, "s-4"), in(v1.LabelTopologyZone, "zone-a"))
	batch.Spec.Template = factorizedv1alpha1.NodeTemplate{
		Labels: map[string]string{"workload": "batch"},
		Taints: []v1.Taint{batchPoolTaint},
	}
	return &factorizedObjects{instanceTypes: its, pools: []*factorizedv1alpha1.CapacityPool{general, batch}}
}

func (o *factorizedObjects) source(t *testing.T) *factorizedSource {
	t.Helper()
	return &factorizedSource{
		instanceTypes: factorizedlisters.NewInstanceTypeLister(indexerWith(t, o.instanceTypes)),
		pools:         factorizedlisters.NewCapacityPoolLister(indexerWith(t, o.pools)),
	}
}

func (o *factorizedObjects) pool(name string) *factorizedv1alpha1.CapacityPool {
	return o.pools[slices.IndexFunc(o.pools, func(p *factorizedv1alpha1.CapacityPool) bool { return p.Name == name })]
}

func catalogEntry(name string, cpus int64, family string, offerings ...factorizedv1alpha1.Offering) *factorizedv1alpha1.InstanceType {
	return &factorizedv1alpha1.InstanceType{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: factorizedv1alpha1.InstanceTypeSpec{
			Capacity: v1.ResourceList{
				v1.ResourceCPU:    *resource.NewQuantity(cpus, resource.DecimalSI),
				v1.ResourceMemory: resource.MustParse("16Gi"),
				v1.ResourcePods:   resource.MustParse("110"),
			},
			Labels:    map[string]string{v1.LabelInstanceTypeStable: name, v1.LabelOSStable: "linux", familyLabel: family},
			Offerings: offerings,
		},
	}
}

func offering(zone, capacityType, weight string) factorizedv1alpha1.Offering {
	return factorizedv1alpha1.Offering{Zone: zone, CapacityType: capacityType, Weight: weight}
}

// capacityPool returns a pool whose status lists every given instance type
// with 100m CPU less allocatable than capacity, whether or not the
// requirements select it.
func capacityPool(name string, its []*factorizedv1alpha1.InstanceType, requirements ...v1.NodeSelectorRequirement) *factorizedv1alpha1.CapacityPool {
	pool := &factorizedv1alpha1.CapacityPool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       factorizedv1alpha1.CapacityPoolSpec{Requirements: requirements},
	}
	for _, it := range its {
		pool.Status.InstanceTypes = append(pool.Status.InstanceTypes, factorizedv1alpha1.PoolInstanceType{Name: it.Name, Allocatable: lessCPU(it.Spec.Capacity, "100m")})
	}
	return pool
}

func lessCPU(capacity v1.ResourceList, reserved string) v1.ResourceList {
	allocatable := capacity.DeepCopy()
	cpu := allocatable[v1.ResourceCPU]
	cpu.Sub(resource.MustParse(reserved))
	allocatable[v1.ResourceCPU] = cpu
	return allocatable
}

func in(key string, values ...string) v1.NodeSelectorRequirement {
	return v1.NodeSelectorRequirement{Key: key, Operator: v1.NodeSelectorOpIn, Values: values}
}

func candidateNames(t *testing.T, source CandidateSource) []string {
	t.Helper()
	catalog, err := source.Catalog()
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	var names []string
	for _, c := range catalog.Candidates() {
		names = append(names, c.String())
	}
	slices.Sort(names)
	return names
}

func TestFactorizedCatalog(t *testing.T) {
	objects := newFactorizedObjects()
	catalog, err := objects.source(t).Catalog()
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, c := range catalog.Candidates() {
		got = append(got, c.String())
	}
	// Cheapest first; ties by name.
	want := []string{
		"batch/s-4/zone-a/spot",
		"general/s-2/zone-a/on-demand",
		"general/s-2/zone-b/on-demand",
		"batch/s-4/zone-a/on-demand",
		"general/s-4/zone-a/on-demand",
		"general/s-4/zone-b/on-demand",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}

	gotSpot := catalog.Lookup("batch", "s-4", "zone-a", "spot")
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
		TemplateLabels: map[string]string{"workload": "batch", sdav1alpha1.LabelPool: "batch"},
		Taints:         []v1.Taint{batchPoolTaint},
		Capacity:       s4.Spec.Capacity,
		Allocatable:    lessCPU(s4.Spec.Capacity, "100m"),
		Price:          0.06,
	}
	if !equality.Semantic.DeepEqual(gotSpot, wantSpot) {
		t.Errorf("candidate = %+v\nwant %+v", gotSpot, wantSpot)
	}

	// s-4's places are grouped by weight, cheapest first.
	var s4Offerings []string
	for _, o := range catalog.Offerings {
		if catalog.Types[o.Type].Name == "s-4" {
			for _, place := range o.Places {
				s4Offerings = append(s4Offerings, catalog.Places[place].Zone+"/"+catalog.Places[place].CapacityType)
			}
			s4Offerings = append(s4Offerings, "|")
		}
	}
	if want := []string{"zone-a/spot", "|", "zone-a/on-demand", "zone-b/on-demand", "|"}; !slices.Equal(s4Offerings, want) {
		t.Errorf("s-4 offerings = %v, want %v", s4Offerings, want)
	}
}

// A pool offers a type only when its requirements select the type and its
// status lists the type's allocatable.
func TestFactorizedPoolOffersSelectedAndListedTypes(t *testing.T) {
	batchOnly := []string{"batch/s-4/zone-a/on-demand", "batch/s-4/zone-a/spot"}
	tests := []struct {
		name   string
		modify func(o *factorizedObjects)
		want   []string
	}{
		{
			name:   "status not written yet",
			modify: func(o *factorizedObjects) { o.pool("general").Status.InstanceTypes = nil },
			want:   batchOnly,
		},
		{
			name: "status without a selected type",
			modify: func(o *factorizedObjects) {
				o.pool("general").Status.InstanceTypes = o.pool("general").Status.InstanceTypes[:1] // s-2 only
			},
			want: append([]string{"general/s-2/zone-a/on-demand", "general/s-2/zone-b/on-demand"}, batchOnly...),
		},
		{
			name: "status lists a type the catalog doesn't have",
			modify: func(o *factorizedObjects) {
				o.instanceTypes = o.instanceTypes[:1] // s-2 only
			},
			want: []string{"general/s-2/zone-a/on-demand", "general/s-2/zone-b/on-demand"},
		},
		{
			name: "narrowed requirements take effect before the status catches up",
			modify: func(o *factorizedObjects) {
				o.pool("general").Spec.Requirements[0] = in(v1.LabelInstanceTypeStable, "s-2")
			},
			want: append([]string{"general/s-2/zone-a/on-demand", "general/s-2/zone-b/on-demand"}, batchOnly...),
		},
		{
			name: "widened requirements wait for the status",
			modify: func(o *factorizedObjects) {
				general := o.pool("general")
				general.Spec.Requirements[0] = in(familyLabel, "standard", "highmem")
				general.Status.InstanceTypes = general.Status.InstanceTypes[:2] // s-2 and s-4, not m-4 yet
			},
			want: append([]string{
				"general/s-2/zone-a/on-demand", "general/s-2/zone-b/on-demand",
				"general/s-4/zone-a/on-demand", "general/s-4/zone-b/on-demand",
			}, batchOnly...),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects := newFactorizedObjects()
			tc.modify(objects)
			got := candidateNames(t, objects.source(t))
			want := slices.Sorted(slices.Values(tc.want))
			if !slices.Equal(got, want) {
				t.Errorf("candidates = %v, want %v", got, want)
			}
		})
	}
}

func TestFactorizedPoolRequirements(t *testing.T) {
	tests := []struct {
		name         string
		requirements []v1.NodeSelectorRequirement
		want         []string
	}{
		{
			name: "none: every listed type at every place it's offered",
			want: []string{
				"pool/m-4/zone-a/on-demand",
				"pool/s-2/zone-a/on-demand", "pool/s-2/zone-b/on-demand",
				"pool/s-4/zone-a/on-demand", "pool/s-4/zone-a/spot", "pool/s-4/zone-b/on-demand",
			},
		},
		{
			name:         "capacity type only",
			requirements: []v1.NodeSelectorRequirement{in(sdav1alpha1.LabelCapacityType, "spot")},
			want:         []string{"pool/s-4/zone-a/spot"},
		},
		{
			name: "zone NotIn and family Exists",
			requirements: []v1.NodeSelectorRequirement{
				{Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpNotIn, Values: []string{"zone-a"}},
				{Key: familyLabel, Operator: v1.NodeSelectorOpExists},
			},
			want: []string{"pool/s-2/zone-b/on-demand", "pool/s-4/zone-b/on-demand"},
		},
		{
			name: "a type label the catalog doesn't set",
			requirements: []v1.NodeSelectorRequirement{
				in("example.com/accelerator", "gpu"),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects := newFactorizedObjects()
			objects.pools = []*factorizedv1alpha1.CapacityPool{capacityPool("pool", objects.instanceTypes, tc.requirements...)}
			if got := candidateNames(t, objects.source(t)); !slices.Equal(got, tc.want) {
				t.Errorf("candidates = %v, want %v", got, tc.want)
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
		{name: "zone the pool doesn't allow", pool: "batch", instanceType: "s-4", zone: "zone-b", capacityType: "on-demand"},
		{name: "capacity type the pool doesn't allow", pool: "general", instanceType: "s-4", zone: "zone-a", capacityType: "spot"},
		{name: "place the type isn't offered in", pool: "batch", instanceType: "s-4", zone: "zone-a", capacityType: "reserved"},
		{name: "type the pool doesn't select", pool: "general", instanceType: "m-4", zone: "zone-a", capacityType: "on-demand"},
		{name: "unknown type", pool: "general", instanceType: "s-64", zone: "zone-a", capacityType: "on-demand"},
		{name: "unknown pool", pool: "gone", instanceType: "s-2", zone: "zone-a", capacityType: "on-demand"},
	}
	catalog, err := newFactorizedObjects().source(t).Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := catalog.Lookup(tc.pool, tc.instanceType, tc.zone, tc.capacityType)
			if found := c != nil; found != tc.wantFound {
				t.Fatalf("found = %v, want %v", found, tc.wantFound)
			}
			if c != nil && (c.Pool != tc.pool || c.InstanceType != tc.instanceType || c.Zone != tc.zone || c.CapacityType != tc.capacityType) {
				t.Errorf("Lookup returned %s", c)
			}
		})
	}
}

func TestFactorizedRejectsInvalidObjects(t *testing.T) {
	tests := map[string]func(o *factorizedObjects){
		"unsupported operator": func(o *factorizedObjects) {
			o.pool("general").Spec.Requirements = []v1.NodeSelectorRequirement{{Key: v1.LabelTopologyZone, Operator: "Near", Values: []string{"zone-a"}}}
		},
		"Gt without an integer": func(o *factorizedObjects) {
			o.pool("general").Spec.Requirements = []v1.NodeSelectorRequirement{{Key: "example.com/cpus", Operator: v1.NodeSelectorOpGt, Values: []string{"many"}}}
		},
		"weight that isn't a decimal": func(o *factorizedObjects) {
			o.instanceTypes[0].Spec.Offerings[0].Weight = "cheap"
		},
		"offering listed twice with different weights": func(o *factorizedObjects) {
			o.instanceTypes[0].Spec.Offerings = append(o.instanceTypes[0].Spec.Offerings, offering("zone-a", "on-demand", "0.5"))
		},
	}
	for name, modify := range tests {
		t.Run(name, func(t *testing.T) {
			objects := newFactorizedObjects()
			modify(objects)
			if _, err := objects.source(t).Catalog(); err == nil {
				t.Error("Catalog succeeded, want an error naming the invalid object")
			}
		})
	}
}
