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

// Package simpleindex is an experiment on how the scheduler can find the
// cheapest new node a pod fits on when the catalog of possible nodes is large:
// 968 instance types in 8 places (zone and capacity type) across up to 1,000
// pools, so up to 7.7 million possible nodes.
//
// The index is deliberately plain: the four lists of a
// potentialcapacity.Catalog (instance types, places, offerings cheapest first,
// pools) plus, per pool and instance type, the room a new node has once the
// DaemonSets that certainly run on it are counted. No bitmaps, no cursors. A
// search ticks off the instance types, pools and places a pod accepts, walks
// the offerings cheapest first and hands each possible node that passes the
// cheap checks to the real Filter plugins. The first one Filter accepts is the
// answer, because everything the index skips would have failed Filter too.
//
// The tests show that:
//   - the answer always costs what brute force over every possible node
//     (catalog.Candidates() in price order, through Filter) finds, on random
//     catalogs, pods and DaemonSets, including selectors Filter alone can
//     decide (hostname, node name, keys that both instance types and pools
//     set);
//   - with SDA_EXPERIMENTS=1, at 10, 128 and 1,000 pools, the index takes tens
//     of MiB at most, rebuilds one pool in milliseconds and answers each of
//     the 17 test pods in well under 2 ms.
package simpleindex

import (
	"fmt"
	"maps"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	resourcehelper "k8s.io/component-helpers/resource"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/controller/daemon"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	plfeature "k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/helper"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/scheduler/pkg/potentialcapacity"
)

// Index answers one question: which is the cheapest new node a pod fits on?
// It keeps references to the catalog's maps and slices, which must not change
// afterwards. It isn't safe for concurrent use.
type Index struct {
	types     []instanceType
	places    []place
	offerings []offering // cheapest first
	pools     []pool
	offeredBy [][]int          // by type: the pools that offer it, ascending
	typeKeys  sets.Set[string] // label keys instance types set
	poolKeys  sets.Set[string] // label keys pool templates set

	daemonSets []*appsv1.DaemonSet
	counted    []countedDaemonSet

	logger   klog.Logger
	features plfeature.Features
}

type instanceType struct {
	name     string
	labels   labels.Set
	capacity v1.ResourceList
	size     *framework.Resource // no node of the type has more room
}

type place struct {
	zone, capacityType string
	labels             labels.Set
}

// offering is an instance type at a price, and the places where it costs that.
type offering struct {
	typ    int
	price  float64
	places []int
}

type pool struct {
	name        string
	labels      labels.Set // the template's labels and the pool's name
	taints      []v1.Taint
	places      []bool            // by place: may the pool launch there?
	allocatable []v1.ResourceList // by type; nil if the pool doesn't offer it
	// free is, by type, the room on a new node once the DaemonSets that
	// certainly run there are counted; nil if the pool doesn't offer the
	// type. Pointers keep pools that offer few types small.
	free []*framework.Resource
}

// Stats is the work one search did.
type Stats struct {
	Looked   int // (offering, pool) pairs looked at
	Filtered int // possible nodes handed to visit
}

// New builds the index of a catalog. daemonSets are all the cluster's
// DaemonSets; those whose pods certainly run on a pool's nodes are subtracted
// from the room the index sees, and the rest are left to Filter.
func New(catalog *potentialcapacity.Catalog, daemonSets []*appsv1.DaemonSet) *Index {
	idx := &Index{
		typeKeys: sets.New[string](),
		poolKeys: sets.New(sdav1alpha1.LabelPool),
		logger:   klog.Background(),
		features: plfeature.NewSchedulerFeaturesFromGates(utilfeature.DefaultFeatureGate),
	}
	for _, t := range catalog.Types {
		idx.types = append(idx.types, instanceType{name: t.Name, labels: t.Labels, capacity: t.Capacity, size: framework.NewResource(t.Capacity)})
		idx.typeKeys.Insert(slices.Collect(maps.Keys(t.Labels))...)
	}
	for _, p := range catalog.Places {
		idx.places = append(idx.places, place{zone: p.Zone, capacityType: p.CapacityType, labels: p.Labels()})
	}
	for _, o := range catalog.Offerings {
		idx.offerings = append(idx.offerings, offering{typ: o.Type, price: o.Price, places: o.Places})
	}
	for _, p := range catalog.Pools {
		idx.poolKeys.Insert(slices.Collect(maps.Keys(p.Labels))...)
	}
	idx.daemonSets, idx.counted = daemonSets, idx.countable(daemonSets)
	idx.offeredBy = make([][]int, len(idx.types))
	for p := range catalog.Pools {
		idx.pools = append(idx.pools, idx.newPool(&catalog.Pools[p]))
		for t, allocatable := range idx.pools[p].allocatable {
			if allocatable != nil {
				idx.offeredBy[t] = append(idx.offeredBy[t], p)
			}
		}
	}
	return idx
}

// The three owners of a node's labels.
const (
	ownerType = iota
	ownerPool
	ownerPlace
)

// owner tells whose labels decide a requirement on key. A key that both
// instance types and pool templates set has no single owner; requirements on
// such keys and on the hostname are left to Filter. A key nothing sets is
// absent from every node, so any owner gives the right answer.
func (idx *Index) owner(key string) (owner int, ok bool) {
	switch {
	case key == v1.LabelTopologyZone || key == sdav1alpha1.LabelCapacityType:
		return ownerPlace, true
	case key == v1.LabelHostname || idx.typeKeys.Has(key) && idx.poolKeys.Has(key):
		return 0, false
	case idx.poolKeys.Has(key):
		return ownerPool, true
	}
	return ownerType, true
}

// split sorts requirements that must all hold by owner. A node meets them
// only if its type, its pool and its place each meet their share. exact is
// false if some requirement was left out because its key has no single owner.
func (idx *Index) split(requirements []v1.NodeSelectorRequirement) (byOwner [3]labels.Selector, exact bool) {
	var shares [3][]v1.NodeSelectorRequirement
	exact = true
	for _, r := range requirements {
		if owner, ok := idx.owner(r.Key); ok {
			shares[owner] = append(shares[owner], r)
		} else {
			exact = false
		}
	}
	for owner, share := range shares {
		selector, err := sdav1alpha1.RequirementsSelector(share)
		if err != nil {
			selector = labels.Nothing() // a malformed requirement matches no node
		}
		byOwner[owner] = selector
	}
	return byOwner, exact
}

// alternatives returns a pod's node selector and required node affinity as
// lists of requirements: the pod accepts a node that meets every requirement
// of at least one list. exact is false if the pod also selects nodes by name
// (matchFields), which is left to Filter.
func alternatives(spec *v1.PodSpec) (lists [][]v1.NodeSelectorRequirement, exact bool) {
	var always []v1.NodeSelectorRequirement
	for key, value := range spec.NodeSelector {
		always = append(always, v1.NodeSelectorRequirement{Key: key, Operator: v1.NodeSelectorOpIn, Values: []string{value}})
	}
	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil || spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return [][]v1.NodeSelectorRequirement{always}, true
	}
	exact = true
	for _, term := range spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		if len(term.MatchExpressions)+len(term.MatchFields) > 0 { // an empty term selects nothing
			lists = append(lists, append(slices.Clone(always), term.MatchExpressions...))
		}
		exact = exact && len(term.MatchFields) == 0
	}
	return lists, exact
}

// fits is NodeResourcesFit's arithmetic for a pod and the free room on a
// node. It only skips nodes; Filter decides.
func fits(pod, free *framework.Resource) bool {
	if free.AllowedPodNumber < 1 || exceeds(pod.MilliCPU, free.MilliCPU) || exceeds(pod.Memory, free.Memory) || exceeds(pod.EphemeralStorage, free.EphemeralStorage) {
		return false
	}
	for name, quantity := range pod.ScalarResources {
		if exceeds(quantity, free.ScalarResources[name]) {
			return false
		}
	}
	return true
}

// exceeds compares like NodeResourcesFit, which ignores resources the pod
// doesn't request.
func exceeds(request, available int64) bool {
	return request > 0 && request > available
}

var doNotScheduleTaints = helper.DoNotScheduleTaintsFilterFunc()

// Search returns the cheapest new node that visit (Filter) accepts for the
// pod, or nil. Among nodes of the same price, it prefers the instance type
// that comes first by name, then the pool that comes first in the catalog,
// then the place.
func (idx *Index) Search(pod *v1.Pod, visit func(c *potentialcapacity.Candidate) bool) (*potentialcapacity.Candidate, Stats) {
	var requests framework.Resource // as NodeResourcesFit's PreFilter computes them
	requests.SetMaxResource(resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{SkipPodLevelResources: !idx.features.EnablePodLevelResources}))

	var best *potentialcapacity.Candidate
	var stats Stats
	lists, _ := alternatives(&pod.Spec)
	for _, requirements := range lists {
		selectors, _ := idx.split(requirements)
		// Types that are large enough and have the labels the pod asks for.
		typeOK := make([]bool, len(idx.types))
		for i, t := range idx.types {
			typeOK[i] = fits(&requests, t.size) && selectors[ownerType].Matches(t.labels)
		}
		// Pools whose taints the pod tolerates and that have the labels it asks for.
		var pools []int
		poolOK := make([]bool, len(idx.pools))
		for i, p := range idx.pools {
			_, untolerated := corev1helpers.FindMatchingUntoleratedTaint(idx.logger, p.taints, pod.Spec.Tolerations, doNotScheduleTaints, idx.features.EnableTaintTolerationComparisonOperators)
			if poolOK[i] = !untolerated && selectors[ownerPool].Matches(p.labels); poolOK[i] {
				pools = append(pools, i)
			}
		}
		placeOK := make([]bool, len(idx.places))
		for i, pl := range idx.places {
			placeOK[i] = selectors[ownerPlace].Matches(pl.labels)
		}
		if c := idx.cheapest(&requests, typeOK, poolOK, placeOK, pools, visit, &stats); c != nil && (best == nil || c.Price < best.Price) {
			best = c
		}
	}
	return best, stats
}

// cheapest walks the offerings from the cheapest on. For each, it tries the
// pools that offer the type and that the pod accepts, and in each the
// offering's places. The first node the pod fits on, and that visit accepts,
// is the answer.
func (idx *Index) cheapest(requests *framework.Resource, typeOK, poolOK, placeOK []bool, pools []int, visit func(c *potentialcapacity.Candidate) bool, stats *Stats) *potentialcapacity.Candidate {
	for o := range idx.offerings {
		offering := &idx.offerings[o]
		if !typeOK[offering.typ] || !slices.ContainsFunc(offering.places, func(place int) bool { return placeOK[place] }) {
			continue
		}
		// Either list works; walk the shorter.
		candidates := idx.offeredBy[offering.typ]
		if len(pools) < len(candidates) {
			candidates = pools
		}
		for _, p := range candidates {
			pool := &idx.pools[p]
			stats.Looked++
			if !poolOK[p] || pool.free[offering.typ] == nil || !fits(requests, pool.free[offering.typ]) {
				continue
			}
			for _, place := range offering.places {
				if !placeOK[place] || !pool.places[place] {
					continue
				}
				stats.Filtered++
				if c := idx.candidate(pool, offering, place); visit(c) {
					return c
				}
			}
		}
	}
	return nil
}

// candidate describes the node a pool would create for an offering at a
// place. Its maps and slices are shared with the index; don't modify them.
func (idx *Index) candidate(pool *pool, o *offering, p int) *potentialcapacity.Candidate {
	t, pl := &idx.types[o.typ], &idx.places[p]
	return &potentialcapacity.Candidate{
		Pool: pool.name, InstanceType: t.name, Zone: pl.zone, CapacityType: pl.capacityType,
		Labels:         labels.Merge(labels.Merge(t.labels, pool.labels), pl.labels),
		TemplateLabels: pool.labels, Taints: pool.taints,
		Capacity: t.capacity, Allocatable: pool.allocatable[o.typ], Price: o.price,
	}
}

// countedDaemonSet is a DaemonSet that runs on a node or not depending only
// on the node's type and pool.
type countedDaemonSet struct {
	requested   *framework.Resource
	tolerations []v1.Toleration
	onType      []bool          // by type: do the type's labels suit it?
	poolLabels  labels.Selector // what it requires of the pool's labels
}

// countable returns the DaemonSets whose pods the index subtracts from new
// nodes. A DaemonSet that selects nodes by zone, by name, by a label without
// a single owner or by several alternative terms isn't among them: Filter
// sees its pod on the candidate's node.
func (idx *Index) countable(daemonSets []*appsv1.DaemonSet) []countedDaemonSet {
	var counted []countedDaemonSet
	for _, ds := range daemonSets {
		lists, exact := alternatives(&ds.Spec.Template.Spec)
		if ds.DeletionTimestamp != nil || ds.Spec.Template.Spec.NodeName != "" || len(lists) != 1 || !exact {
			continue
		}
		selectors, exact := idx.split(lists[0])
		if !exact || !selectors[ownerPlace].Empty() {
			continue
		}
		pod := daemon.NewPod(ds, "") // with the tolerations every daemon pod gets
		d := countedDaemonSet{requested: framework.NewNodeInfo(pod).Requested, tolerations: pod.Spec.Tolerations, poolLabels: selectors[ownerPool]}
		for _, t := range idx.types {
			d.onType = append(d.onType, selectors[ownerType].Matches(t.labels))
		}
		counted = append(counted, d)
	}
	return counted
}

// newPool is one pool's entry.
func (idx *Index) newPool(cp *potentialcapacity.CatalogPool) pool {
	p := pool{name: cp.Name, labels: cp.Labels, taints: cp.Taints, places: cp.Places, allocatable: cp.Allocatable}
	idx.setFree(&p)
	return p
}

// setFree fills in the room new nodes of the pool have: for each type the
// pool offers, the allocatable the pool publishes, minus the DaemonSets that
// run on every node of that type in this pool.
func (idx *Index) setFree(p *pool) {
	var onPool []*countedDaemonSet
	for i := range idx.counted {
		ds := &idx.counted[i]
		// As the DaemonSet controller decides.
		_, untolerated := corev1helpers.FindMatchingUntoleratedTaint(idx.logger, p.taints, ds.tolerations, func(t *v1.Taint) bool {
			return t.Effect == v1.TaintEffectNoExecute || t.Effect == v1.TaintEffectNoSchedule
		}, idx.features.EnableTaintTolerationComparisonOperators)
		if !untolerated && ds.poolLabels.Matches(p.labels) {
			onPool = append(onPool, ds)
		}
	}
	p.free = make([]*framework.Resource, len(idx.types))
	for t, allocatable := range p.allocatable {
		if allocatable == nil {
			continue
		}
		free := framework.NewResource(allocatable)
		p.free[t] = free
		for _, ds := range onPool {
			if ds.onType[t] {
				free.AllowedPodNumber--
				free.MilliCPU -= ds.requested.MilliCPU
				free.Memory -= ds.requested.Memory
				free.EphemeralStorage -= ds.requested.EphemeralStorage
				for name, quantity := range ds.requested.ScalarResources {
					free.SetScalar(name, free.ScalarResources[name]-quantity)
				}
			}
		}
	}
}

// UpdatePool adds a pool or replaces the pool of the same name: what a
// CapacityPool event costs. The pool must be numbered like the catalog the
// index was built from (same types and places); otherwise, rebuild the index.
func (idx *Index) UpdatePool(cp potentialcapacity.CatalogPool) error {
	if len(cp.Places) != len(idx.places) || len(cp.Allocatable) != len(idx.types) {
		return fmt.Errorf("pool %s has %d places and %d types, the index %d and %d", cp.Name, len(cp.Places), len(cp.Allocatable), len(idx.places), len(idx.types))
	}
	if keys := slices.Collect(maps.Keys(cp.Labels)); !idx.poolKeys.HasAll(keys...) {
		// A new key changes whose labels decide requirements on it, and so
		// where DaemonSets run. Keys aren't removed when the last pool drops
		// them: a stale key only leaves more to Filter.
		idx.poolKeys.Insert(keys...)
		idx.SetDaemonSets(idx.daemonSets)
	}
	p := slices.IndexFunc(idx.pools, func(p pool) bool { return p.name == cp.Name })
	if p < 0 {
		p = len(idx.pools)
		idx.pools = append(idx.pools, pool{})
	}
	idx.pools[p] = idx.newPool(&cp)
	for t, allocatable := range idx.pools[p].allocatable {
		i, found := slices.BinarySearch(idx.offeredBy[t], p)
		switch {
		case allocatable != nil && !found:
			idx.offeredBy[t] = slices.Insert(idx.offeredBy[t], i, p)
		case allocatable == nil && found:
			idx.offeredBy[t] = slices.Delete(idx.offeredBy[t], i, i+1)
		}
	}
	return nil
}

// RemovePool drops the pool of the given name, if the index has it.
func (idx *Index) RemovePool(name string) {
	p := slices.IndexFunc(idx.pools, func(p pool) bool { return p.name == name })
	if p < 0 {
		return
	}
	idx.pools = slices.Delete(idx.pools, p, p+1)
	for t, pools := range idx.offeredBy {
		pools = slices.DeleteFunc(pools, func(q int) bool { return q == p })
		for i, q := range pools {
			if q > p {
				pools[i] = q - 1
			}
		}
		idx.offeredBy[t] = pools
	}
}

// SetDaemonSets replaces the cluster's DaemonSets and recounts them on every
// pool: what a DaemonSet event costs.
func (idx *Index) SetDaemonSets(daemonSets []*appsv1.DaemonSet) {
	idx.daemonSets, idx.counted = daemonSets, idx.countable(daemonSets)
	for p := range idx.pools {
		idx.setFree(&idx.pools[p])
	}
}

// CountedDaemonSets is how many DaemonSets the index subtracts from new
// nodes; Filter sees the rest.
func (idx *Index) CountedDaemonSets() int { return len(idx.counted) }

// Nodes is how many possible nodes, (pool, type, place), the index covers.
func (idx *Index) Nodes() int {
	n := 0
	for _, p := range idx.pools {
		places := 0
		for _, ok := range p.places {
			if ok {
				places++
			}
		}
		for _, allocatable := range p.allocatable {
			if allocatable != nil {
				n += places
			}
		}
	}
	return n
}
