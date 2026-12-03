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

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
)

// CandidateSource translates one representation of potential capacity into a
// Catalog. There is one implementation per capacity model, so the rest of the
// plugin doesn't depend on the model.
type CandidateSource interface {
	Catalog() (*Catalog, error)
}

// Catalog is potential capacity as four lists, the ones an index of possible
// nodes works on: instance types, places (zone and capacity type), offerings (an
// instance type at some places, with a price) and pools (labels, taints,
// allowed places and, per instance type, allocatable). A possible node is a
// pool, an instance type the pool offers and a place both allow. Prices
// depend on the instance type and place only, never on the pool.
type Catalog struct {
	Types     []CatalogType
	Places    []Place
	Offerings []CatalogOffering
	Pools     []CatalogPool
}

// CatalogType is an instance type with what doesn't depend on the pool.
type CatalogType struct {
	Name string
	// Labels are the labels every node of the type carries, including
	// node.kubernetes.io/instance-type.
	Labels   map[string]string
	Capacity v1.ResourceList
}

// Place is a zone and a capacity type.
type Place struct {
	Zone         string
	CapacityType string
}

// Labels are the node labels a place sets.
func (p Place) Labels() map[string]string {
	return map[string]string{v1.LabelTopologyZone: p.Zone, sdav1alpha1.LabelCapacityType: p.CapacityType}
}

// CatalogOffering is an instance type at some places, all for the same price.
type CatalogOffering struct {
	Type   int // index into Catalog.Types
	Price  float64
	Places []int // indices into Catalog.Places
}

// CatalogPool is a pool with what doesn't depend on the instance type and
// place, plus the allocatable of each instance type it offers.
type CatalogPool struct {
	Name string
	// Labels are the template labels plus sda.x-k8s.io/pool.
	Labels map[string]string
	Taints []v1.Taint
	// Places tells, by index into Catalog.Places, which places the pool allows.
	Places []bool
	// Allocatable by index into Catalog.Types; nil where the pool doesn't
	// offer the type.
	Allocatable []v1.ResourceList
}

// Candidate is one way to provision a node: a pool, an instance type and a
// place, with everything needed to build the virtual node it would produce.
type Candidate struct {
	Pool         string
	InstanceType string
	Zone         string
	CapacityType string

	// Labels are the node's labels, including zone, capacity type and pool,
	// but not the hostname.
	Labels map[string]string
	// TemplateLabels are the pool template's labels plus sda.x-k8s.io/pool,
	// as recorded in a NodeClaim's spec.labels.
	TemplateLabels map[string]string
	Taints         []v1.Taint
	Capacity       v1.ResourceList
	Allocatable    v1.ResourceList

	// Price is the offering's weight; only its order across candidates matters.
	Price float64
}

// String identifies the candidate in logs and messages.
func (c *Candidate) String() string {
	return fmt.Sprintf("%s/%s/%s/%s", c.Pool, c.InstanceType, c.Zone, c.CapacityType)
}

// Candidates lists every possible node, cheapest first. Ties are broken by
// name so the result doesn't depend on informer ordering.
func (cat *Catalog) Candidates() []*Candidate {
	var candidates []*Candidate
	for _, o := range cat.Offerings {
		for p := range cat.Pools {
			pool := &cat.Pools[p]
			if pool.Allocatable[o.Type] == nil {
				continue
			}
			for _, place := range o.Places {
				if pool.Places[place] {
					candidates = append(candidates, cat.candidate(pool, o.Type, place, o.Price))
				}
			}
		}
	}
	sortCandidates(candidates)
	return candidates
}

// Lookup returns the candidate with the given choices, or nil if it isn't
// offered anymore. It rebuilds the virtual node of an in-flight NodeClaim.
func (cat *Catalog) Lookup(pool, instanceType, zone, capacityType string) *Candidate {
	p := slices.IndexFunc(cat.Pools, func(cp CatalogPool) bool { return cp.Name == pool })
	t := slices.IndexFunc(cat.Types, func(ct CatalogType) bool { return ct.Name == instanceType })
	place := slices.Index(cat.Places, Place{Zone: zone, CapacityType: capacityType})
	if p < 0 || t < 0 || place < 0 || cat.Pools[p].Allocatable[t] == nil || !cat.Pools[p].Places[place] {
		return nil
	}
	for _, o := range cat.Offerings {
		if o.Type == t && slices.Contains(o.Places, place) {
			return cat.candidate(&cat.Pools[p], t, place, o.Price)
		}
	}
	return nil
}

func (cat *Catalog) candidate(pool *CatalogPool, t, place int, price float64) *Candidate {
	typ, pl := &cat.Types[t], cat.Places[place]
	nodeLabels := make(map[string]string, len(typ.Labels)+len(pool.Labels)+2)
	maps.Copy(nodeLabels, typ.Labels)
	maps.Copy(nodeLabels, pool.Labels)
	maps.Copy(nodeLabels, pl.Labels())
	return &Candidate{
		Pool:           pool.Name,
		InstanceType:   typ.Name,
		Zone:           pl.Zone,
		CapacityType:   pl.CapacityType,
		Labels:         nodeLabels,
		TemplateLabels: maps.Clone(pool.Labels),
		Taints:         slices.Clone(pool.Taints),
		Capacity:       typ.Capacity.DeepCopy(),
		Allocatable:    pool.Allocatable[t].DeepCopy(),
		Price:          price,
	}
}

// catalogBuilder assembles a Catalog, numbering places as they're added and
// grouping each type's places by price.
type catalogBuilder struct {
	cat         Catalog
	placeNumber map[Place]int
	// prices by type, then place.
	prices []map[int]float64
}

func newCatalogBuilder() *catalogBuilder {
	return &catalogBuilder{placeNumber: map[Place]int{}}
}

func (b *catalogBuilder) addType(t CatalogType) int {
	b.cat.Types = append(b.cat.Types, t)
	b.prices = append(b.prices, map[int]float64{})
	return len(b.cat.Types) - 1
}

func (b *catalogBuilder) place(p Place) int {
	i, ok := b.placeNumber[p]
	if !ok {
		i = len(b.cat.Places)
		b.placeNumber[p] = i
		b.cat.Places = append(b.cat.Places, p)
	}
	return i
}

// offer records the price of a type at a place. It reports false if the type
// already has a different price there.
func (b *catalogBuilder) offer(t int, p Place, price float64) bool {
	place := b.place(p)
	if old, ok := b.prices[t][place]; ok {
		return old == price
	}
	b.prices[t][place] = price
	return true
}

// build sorts the places, groups each type's places by price and sorts the
// offerings cheapest first. Pools' Places are sized to the final place count.
func (b *catalogBuilder) build() *Catalog {
	// Places are numbered in the order sources happen to add them; renumber
	// them by zone and capacity type so equal inputs give equal catalogs.
	order := make([]int, len(b.cat.Places))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(x, y int) int { return comparePlaces(b.cat.Places[x], b.cat.Places[y]) })
	renumbered := make([]int, len(order))
	places := make([]Place, len(order))
	for newIndex, oldIndex := range order {
		renumbered[oldIndex] = newIndex
		places[newIndex] = b.cat.Places[oldIndex]
	}
	b.cat.Places = places
	slices.SortFunc(b.cat.Pools, func(x, y CatalogPool) int { return cmp.Compare(x.Name, y.Name) })
	for p := range b.cat.Pools {
		pool := &b.cat.Pools[p]
		allowed := make([]bool, len(places))
		for oldIndex, ok := range pool.Places {
			allowed[renumbered[oldIndex]] = ok
		}
		pool.Places = allowed
	}

	for t, byPlace := range b.prices {
		byPrice := map[float64][]int{}
		for place, price := range byPlace {
			byPrice[price] = append(byPrice[price], renumbered[place])
		}
		for _, price := range slices.Sorted(maps.Keys(byPrice)) {
			b.cat.Offerings = append(b.cat.Offerings, CatalogOffering{Type: t, Price: price, Places: slices.Sorted(slices.Values(byPrice[price]))})
		}
	}
	slices.SortStableFunc(b.cat.Offerings, func(x, y CatalogOffering) int {
		return cmp.Or(cmp.Compare(x.Price, y.Price), cmp.Compare(b.cat.Types[x.Type].Name, b.cat.Types[y.Type].Name))
	})
	return &b.cat
}

func comparePlaces(a, b Place) int {
	return cmp.Or(cmp.Compare(a.Zone, b.Zone), cmp.Compare(a.CapacityType, b.CapacityType))
}

// sortCandidates orders candidates cheapest first. Ties are broken by name so
// the result doesn't depend on informer ordering.
func sortCandidates(candidates []*Candidate) {
	slices.SortStableFunc(candidates, func(a, b *Candidate) int {
		return cmp.Or(
			cmp.Compare(a.Price, b.Price),
			cmp.Compare(a.Pool, b.Pool),
			cmp.Compare(a.InstanceType, b.InstanceType),
			cmp.Compare(a.Zone, b.Zone),
			cmp.Compare(a.CapacityType, b.CapacityType),
		)
	})
}
