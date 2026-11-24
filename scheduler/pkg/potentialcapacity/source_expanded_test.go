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

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	expandedlisters "example.com/sda-prototype/pkg/client/listers/expanded/v1alpha1"
)

// expandedObjects returns general with s-2 and s-4 in zone-a and zone-b, and
// batch with s-4 in zone-a, on-demand and spot.
func expandedObjects() []*expandedv1alpha1.InstanceType {
	withOfferings := func(it *expandedv1alpha1.InstanceType, offerings ...expandedv1alpha1.Offering) *expandedv1alpha1.InstanceType {
		it.Spec.Offerings = offerings
		return it
	}
	od := func(zone, weight string) expandedv1alpha1.Offering {
		return expandedv1alpha1.Offering{Zone: zone, CapacityType: "on-demand", Weight: weight}
	}
	batch := withOfferings(instanceType("batch", "s-4", 4, "", batchPoolTaint), od("zone-a", "0.2"),
		expandedv1alpha1.Offering{Zone: "zone-a", CapacityType: "spot", Weight: "0.06"})
	batch.Spec.Template.Labels = map[string]string{"workload": "batch"}
	return []*expandedv1alpha1.InstanceType{
		withOfferings(instanceType("general", "s-2", 2, ""), od("zone-a", "0.1"), od("zone-b", "0.1")),
		withOfferings(instanceType("general", "s-4", 4, ""), od("zone-a", "0.2"), od("zone-b", "0.2")),
		batch,
	}
}

func expandedSourceWith(t *testing.T, its []*expandedv1alpha1.InstanceType) *expandedSource {
	t.Helper()
	return &expandedSource{instanceTypes: expandedlisters.NewInstanceTypeLister(indexerWith(t, its))}
}

func TestExpandedCatalog(t *testing.T) {
	catalog, err := expandedSourceWith(t, expandedObjects()).Catalog()
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, typ := range catalog.Types {
		types = append(types, typ.Name)
	}
	if want := []string{"s-2", "s-4"}; !slices.Equal(types, want) {
		t.Errorf("types = %v, want one per instance type: %v", types, want)
	}
	if got, want := catalog.Places, []Place{{"zone-a", "on-demand"}, {"zone-a", "spot"}, {"zone-b", "on-demand"}}; !slices.Equal(got, want) {
		t.Errorf("places = %v, want %v", got, want)
	}
	var got []string
	for _, c := range catalog.Candidates() {
		got = append(got, c.String())
	}
	want := []string{
		"batch/s-4/zone-a/spot",
		"general/s-2/zone-a/on-demand",
		"general/s-2/zone-b/on-demand",
		"batch/s-4/zone-a/on-demand",
		"general/s-4/zone-a/on-demand",
		"general/s-4/zone-b/on-demand",
	}
	if !slices.Equal(got, want) {
		t.Errorf("candidates = %v, want %v", got, want)
	}
	// The type's labels and the pool's labels are kept apart.
	c := catalog.Lookup("batch", "s-4", "zone-a", "spot")
	if c == nil || c.Labels["workload"] != "batch" || c.TemplateLabels[v1.LabelInstanceTypeStable] != "" {
		t.Errorf("batch/s-4/zone-a/spot = %+v, want template labels without the type's", c)
	}
}

func TestExpandedRejectsObjectsThatDontFactor(t *testing.T) {
	tests := map[string]func(its []*expandedv1alpha1.InstanceType){
		"a type described differently in two pools": func(its []*expandedv1alpha1.InstanceType) {
			its[2].Spec.Labels = map[string]string{v1.LabelArchStable: "arm64"}
		},
		"a type and place weighed differently in two pools": func(its []*expandedv1alpha1.InstanceType) {
			its[2].Spec.Offerings[0].Weight = "0.25"
		},
		"one pool with two templates": func(its []*expandedv1alpha1.InstanceType) {
			its[1].Spec.Template.Labels = map[string]string{"team": "data"}
		},
		"an object missing a place its pool and type both allow": func(its []*expandedv1alpha1.InstanceType) {
			// general allows zone-b (for s-2), and another pool offers s-4
			// there, but general's s-4 doesn't list it.
			other := its[1].DeepCopy()
			other.Name, other.Spec.Pool = "other.s-4", "other"
			other.Spec.Offerings = other.Spec.Offerings[1:]
			its[1].Spec.Offerings = its[1].Spec.Offerings[:1]
			its[2] = other
		},
		"two objects for one pool and type": func(its []*expandedv1alpha1.InstanceType) {
			its[0].Spec.InstanceType = "s-4"
			its[0].Spec.Labels = its[1].Spec.Labels
			its[0].Spec.Capacity = its[1].Spec.Capacity
			its[0].Spec.Offerings = its[1].Spec.Offerings
		},
	}
	for name, modify := range tests {
		t.Run(name, func(t *testing.T) {
			its := expandedObjects()
			modify(its)
			if _, err := expandedSourceWith(t, its).Catalog(); err == nil {
				t.Error("Catalog succeeded, want an error naming the objects")
			}
		})
	}
}
