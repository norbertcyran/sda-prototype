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
	"cmp"
	"fmt"
	"maps"
	"slices"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/labels"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	expandedlisters "example.com/sda-prototype/pkg/client/listers/expanded/v1alpha1"
)

// expandedSource reads the expanded model: one InstanceType per (pool,
// instance type), each with its own copy of the type's labels and capacity,
// the pool's template and the offerings. It folds them into a Catalog by
// grouping objects by instance type and by pool. That only works for objects
// that factor: copies of the same fact must agree, a type and place must cost
// the same in every pool, and each object's offerings must be the type's
// offerings at the places its pool allows. Objects that don't are reported as
// errors rather than guessed at.
type expandedSource struct {
	instanceTypes expandedlisters.InstanceTypeLister
}

var _ CandidateSource = &expandedSource{}

func (s *expandedSource) Catalog() (*Catalog, error) {
	its, err := s.instanceTypes.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	slices.SortFunc(its, func(a, b *expandedv1alpha1.InstanceType) int {
		return cmp.Or(cmp.Compare(a.Spec.InstanceType, b.Spec.InstanceType), cmp.Compare(a.Spec.Pool, b.Spec.Pool), cmp.Compare(a.Name, b.Name))
	})

	b := newCatalogBuilder()
	typeNumber := map[string]int{}
	typeSource := map[string]string{} // instance type -> first object describing it
	for _, it := range its {
		typeLabels := make(map[string]string, len(it.Spec.Labels)+1)
		maps.Copy(typeLabels, it.Spec.Labels)
		typeLabels[v1.LabelInstanceTypeStable] = it.Spec.InstanceType
		t, ok := typeNumber[it.Spec.InstanceType]
		if !ok {
			t = b.addType(CatalogType{Name: it.Spec.InstanceType, Labels: typeLabels, Capacity: it.Spec.Capacity})
			typeNumber[it.Spec.InstanceType], typeSource[it.Spec.InstanceType] = t, it.Name
		} else if !maps.Equal(typeLabels, b.cat.Types[t].Labels) || !equality.Semantic.DeepEqual(it.Spec.Capacity, b.cat.Types[t].Capacity) {
			return nil, fmt.Errorf("InstanceTypes %s and %s describe instance type %s with different labels or capacity",
				typeSource[it.Spec.InstanceType], it.Name, it.Spec.InstanceType)
		}
		for _, o := range it.Spec.Offerings {
			price, err := parseWeight(o.Weight)
			if err != nil {
				return nil, fmt.Errorf("InstanceType %s: offering %s/%s: %w", it.Name, o.Zone, o.CapacityType, err)
			}
			if !b.offer(t, Place{Zone: o.Zone, CapacityType: o.CapacityType}, price) {
				return nil, fmt.Errorf("InstanceType %s weighs offering %s/%s differently than another object of instance type %s; a type and place must cost the same in every pool",
					it.Name, o.Zone, o.CapacityType, it.Spec.InstanceType)
			}
		}
	}

	poolNumber := map[string]int{}
	poolSource := map[string]string{} // pool -> first object describing it
	for _, it := range its {
		p, ok := poolNumber[it.Spec.Pool]
		if !ok {
			p = len(b.cat.Pools)
			poolNumber[it.Spec.Pool], poolSource[it.Spec.Pool] = p, it.Name
			b.cat.Pools = append(b.cat.Pools, CatalogPool{
				Name:        it.Spec.Pool,
				Labels:      poolLabels(it.Spec.Pool, it.Spec.Template.Labels),
				Taints:      it.Spec.Template.Taints,
				Places:      make([]bool, len(b.cat.Places)),
				Allocatable: make([]v1.ResourceList, len(b.cat.Types)),
			})
		}
		pool := &b.cat.Pools[p]
		if !maps.Equal(poolLabels(it.Spec.Pool, it.Spec.Template.Labels), pool.Labels) || !equality.Semantic.DeepEqual(it.Spec.Template.Taints, pool.Taints) {
			return nil, fmt.Errorf("InstanceTypes %s and %s describe pool %s with different templates", poolSource[it.Spec.Pool], it.Name, it.Spec.Pool)
		}
		t := typeNumber[it.Spec.InstanceType]
		if pool.Allocatable[t] != nil {
			return nil, fmt.Errorf("pool %s has more than one InstanceType for instance type %s", it.Spec.Pool, it.Spec.InstanceType)
		}
		pool.Allocatable[t] = it.Spec.Allocatable
		for _, o := range it.Spec.Offerings {
			pool.Places[b.place(Place{Zone: o.Zone, CapacityType: o.CapacityType})] = true
		}
	}

	// A pool offers a type at every place both allow; the object must say so.
	for _, it := range its {
		t, pool := typeNumber[it.Spec.InstanceType], &b.cat.Pools[poolNumber[it.Spec.Pool]]
		var implied []Place
		for place := range b.prices[t] {
			if pool.Places[place] {
				implied = append(implied, b.cat.Places[place])
			}
		}
		listed := make([]Place, 0, len(it.Spec.Offerings))
		for _, o := range it.Spec.Offerings {
			listed = append(listed, Place{Zone: o.Zone, CapacityType: o.CapacityType})
		}
		slices.SortFunc(implied, comparePlaces)
		slices.SortFunc(listed, comparePlaces)
		if !slices.Equal(implied, listed) {
			return nil, fmt.Errorf("InstanceType %s offers %v, but its pool's places and its instance type's offerings imply %v", it.Name, listed, implied)
		}
	}
	return b.build(), nil
}
