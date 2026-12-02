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

package testkit

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	factorizedv1alpha1 "example.com/sda-prototype/api/factorized/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/publish"
	"example.com/sda-prototype/scheduler/pkg/potentialcapacity"
)

// Catalog folds factorized objects into the scheduler's four lists (types,
// places, offerings, pools), with the rules of the plugin's factorized source
// (scheduler/pkg/potentialcapacity/source_factorized.go): a pool offers a
// type when its requirements select the type and its status lists the type's
// allocatable; requirements on zone and capacity type select places. Places
// are sorted by zone and capacity type, offerings cheapest first, pools by
// name.
func Catalog(objects *publish.FactorizedObjects) (*potentialcapacity.Catalog, error) {
	its := slices.Clone(objects.InstanceTypes)
	slices.SortFunc(its, func(a, b *factorizedv1alpha1.InstanceType) int { return cmp.Compare(a.Name, b.Name) })
	pools := slices.Clone(objects.CapacityPools)
	slices.SortFunc(pools, func(a, b *factorizedv1alpha1.CapacityPool) int { return cmp.Compare(a.Name, b.Name) })

	cat := &potentialcapacity.Catalog{}
	placeSet := map[potentialcapacity.Place]bool{}
	for _, it := range its {
		for _, o := range it.Spec.Offerings {
			placeSet[potentialcapacity.Place{Zone: o.Zone, CapacityType: o.CapacityType}] = true
		}
	}
	cat.Places = slices.SortedFunc(maps.Keys(placeSet), func(a, b potentialcapacity.Place) int {
		return cmp.Or(cmp.Compare(a.Zone, b.Zone), cmp.Compare(a.CapacityType, b.CapacityType))
	})
	placeNumber := make(map[potentialcapacity.Place]int, len(cat.Places))
	for i, p := range cat.Places {
		placeNumber[p] = i
	}

	typeNumber := make(map[string]int, len(its))
	for t, it := range its {
		typeLabels := make(map[string]string, len(it.Spec.Labels)+1)
		maps.Copy(typeLabels, it.Spec.Labels)
		typeLabels[v1.LabelInstanceTypeStable] = it.Name
		cat.Types = append(cat.Types, potentialcapacity.CatalogType{Name: it.Name, Labels: typeLabels, Capacity: it.Spec.Capacity})
		typeNumber[it.Name] = t
		byPrice := map[float64][]int{}
		for _, o := range it.Spec.Offerings {
			price, err := strconv.ParseFloat(o.Weight, 64)
			if err != nil {
				return nil, fmt.Errorf("InstanceType %s: weight %q: %w", it.Name, o.Weight, err)
			}
			byPrice[price] = append(byPrice[price], placeNumber[potentialcapacity.Place{Zone: o.Zone, CapacityType: o.CapacityType}])
		}
		for _, price := range slices.Sorted(maps.Keys(byPrice)) {
			cat.Offerings = append(cat.Offerings, potentialcapacity.CatalogOffering{Type: t, Price: price, Places: slices.Sorted(slices.Values(byPrice[price]))})
		}
	}
	slices.SortStableFunc(cat.Offerings, func(a, b potentialcapacity.CatalogOffering) int {
		return cmp.Or(cmp.Compare(a.Price, b.Price), cmp.Compare(cat.Types[a.Type].Name, cat.Types[b.Type].Name))
	})

	for _, pool := range pools {
		var onType, onPlace []v1.NodeSelectorRequirement
		for _, r := range pool.Spec.Requirements {
			if r.Key == v1.LabelTopologyZone || r.Key == sdav1alpha1.LabelCapacityType {
				onPlace = append(onPlace, r)
			} else {
				onType = append(onType, r)
			}
		}
		typeSelector, err := sdav1alpha1.RequirementsSelector(onType)
		if err != nil {
			return nil, fmt.Errorf("CapacityPool %s: %w", pool.Name, err)
		}
		placeSelector, err := sdav1alpha1.RequirementsSelector(onPlace)
		if err != nil {
			return nil, fmt.Errorf("CapacityPool %s: %w", pool.Name, err)
		}
		poolLabels := maps.Clone(pool.Spec.Template.Labels)
		if poolLabels == nil {
			poolLabels = map[string]string{}
		}
		poolLabels[sdav1alpha1.LabelPool] = pool.Name
		cp := potentialcapacity.CatalogPool{
			Name:        pool.Name,
			Labels:      poolLabels,
			Taints:      pool.Spec.Template.Taints,
			Places:      make([]bool, len(cat.Places)),
			Allocatable: make([]v1.ResourceList, len(cat.Types)),
		}
		for i, place := range cat.Places {
			cp.Places[i] = placeSelector.Matches(labels.Set(place.Labels()))
		}
		for _, entry := range pool.Status.InstanceTypes {
			if t, ok := typeNumber[entry.Name]; ok && typeSelector.Matches(labels.Set(cat.Types[t].Labels)) {
				cp.Allocatable[t] = entry.Allocatable
			}
		}
		cat.Pools = append(cat.Pools, cp)
	}
	return cat, nil
}
