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
	"math"
	"slices"
	"strconv"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	factorizedv1alpha1 "example.com/sda-prototype/api/factorized/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	factorizedlisters "example.com/sda-prototype/pkg/client/listers/factorized/v1alpha1"
)

// factorizedSource reads the factorized model, which already has the shape of
// a Catalog: InstanceTypes give the types, their offerings the places and
// prices; CapacityPools give the pools, with allocatable in their status. A
// pool offers a type only when the type exists, the pool's requirements
// select it and the pool's status lists its allocatable; so narrowing the
// requirements takes effect at once, and widening them once the status
// catches up. Like the expanded source, it reads the listers on every call,
// so it never serves an outdated join.
type factorizedSource struct {
	instanceTypes factorizedlisters.InstanceTypeLister
	pools         factorizedlisters.CapacityPoolLister
}

var _ CandidateSource = &factorizedSource{}

func (s *factorizedSource) Catalog() (*Catalog, error) {
	its, err := s.instanceTypes.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	pools, err := s.pools.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	slices.SortFunc(its, func(a, b *factorizedv1alpha1.InstanceType) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortFunc(pools, func(a, b *factorizedv1alpha1.CapacityPool) int { return cmp.Compare(a.Name, b.Name) })

	b := newCatalogBuilder()
	typeNumber := make(map[string]int, len(its))
	for _, it := range its {
		typeLabels := make(map[string]string, len(it.Spec.Labels)+1)
		maps.Copy(typeLabels, it.Spec.Labels)
		// NodeClaims name the instance type through this label, so it must
		// match the name.
		typeLabels[v1.LabelInstanceTypeStable] = it.Name
		t := b.addType(CatalogType{Name: it.Name, Labels: typeLabels, Capacity: it.Spec.Capacity})
		typeNumber[it.Name] = t
		for _, o := range it.Spec.Offerings {
			price, err := parseWeight(o.Weight)
			if err != nil {
				return nil, fmt.Errorf("InstanceType %s: offering %s/%s: %w", it.Name, o.Zone, o.CapacityType, err)
			}
			if !b.offer(t, Place{Zone: o.Zone, CapacityType: o.CapacityType}, price) {
				return nil, fmt.Errorf("InstanceType %s lists offering %s/%s twice with different weights", it.Name, o.Zone, o.CapacityType)
			}
		}
	}
	for _, pool := range pools {
		typeSelector, placeSelector, err := splitPoolRequirements(pool.Spec.Requirements)
		if err != nil {
			return nil, fmt.Errorf("CapacityPool %s: invalid requirements: %w", pool.Name, err)
		}
		cp := CatalogPool{
			Name:        pool.Name,
			Labels:      poolLabels(pool.Name, pool.Spec.Template.Labels),
			Taints:      pool.Spec.Template.Taints,
			Places:      make([]bool, len(b.cat.Places)),
			Allocatable: make([]v1.ResourceList, len(b.cat.Types)),
		}
		for i, place := range b.cat.Places {
			cp.Places[i] = placeSelector.Matches(labels.Set(place.Labels()))
		}
		for _, entry := range pool.Status.InstanceTypes {
			t, ok := typeNumber[entry.Name]
			if ok && typeSelector.Matches(labels.Set(b.cat.Types[t].Labels)) {
				cp.Allocatable[t] = entry.Allocatable
			}
		}
		b.cat.Pools = append(b.cat.Pools, cp)
	}
	return b.build(), nil
}

// splitPoolRequirements splits a pool's requirements into those on the
// instance type's labels and those on the place: zone and capacity type.
func splitPoolRequirements(requirements []v1.NodeSelectorRequirement) (typeSelector, placeSelector labels.Selector, err error) {
	var onType, onPlace []v1.NodeSelectorRequirement
	for _, r := range requirements {
		if r.Key == v1.LabelTopologyZone || r.Key == sdav1alpha1.LabelCapacityType {
			onPlace = append(onPlace, r)
		} else {
			onType = append(onType, r)
		}
	}
	if typeSelector, err = sdav1alpha1.RequirementsSelector(onType); err != nil {
		return nil, nil, err
	}
	if placeSelector, err = sdav1alpha1.RequirementsSelector(onPlace); err != nil {
		return nil, nil, err
	}
	return typeSelector, placeSelector, nil
}

// poolLabels are the labels every node of a pool carries: the template's and
// the pool label.
func poolLabels(pool string, templateLabels map[string]string) map[string]string {
	result := make(map[string]string, len(templateLabels)+1)
	maps.Copy(result, templateLabels)
	result[sdav1alpha1.LabelPool] = pool
	return result
}

// parseWeight parses an offering's weight, a non-negative decimal string.
func parseWeight(s string) (float64, error) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("weight %q isn't a non-negative decimal", s)
	}
	return f, nil
}
