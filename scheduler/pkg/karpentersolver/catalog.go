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
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
)

// Offering is one published Offering, prepared for the solver.
type Offering struct {
	Object *expandedv1alpha1.Offering
	// Requirements are spec.labels, zone and capacity type, one value per
	// key. Offerings with equal label sets share one map, across pools.
	Requirements Requirements
	// Allocatable is the object's map, not a copy.
	Allocatable v1.ResourceList
	Price       float64
	// group is the 1-based index into the pool's DaemonGroups; 0 means no
	// DaemonSet overhead, so a hand-built Offering is usable as is.
	group int
}

// Name returns the object's name.
func (o *Offering) Name() string { return o.Object.Name }

// unavailable reports whether the provider marked the offering unavailable
// until a time that has not come yet.
func (o *Offering) unavailable(now time.Time) bool {
	u := o.Object.Status.Unavailable
	return u != nil && now.Before(u.Until.Time)
}

// Pool is Karpenter's NodeClaimTemplate together with its offerings.
type Pool struct {
	Name string
	// Requirements are the template labels and sda.x-k8s.io/pool, as In.
	Requirements Requirements
	Labels       map[string]string
	Taints       []v1.Taint
	// Offerings are sorted by (Price, InstanceType, Zone, CapacityType): the
	// provider's order, so a claim's first survivor is what it launches.
	Offerings    []*Offering
	DaemonGroups []DaemonOverheadGroup

	// keys are the label keys the pool's offerings and template set.
	keys sets.Set[string]
	// catalog supplies Now and Memo; nil for a hand-built pool.
	catalog *Catalog
}

// daemonOverhead returns the DaemonSet overhead of an offering of the pool.
func (p *Pool) daemonOverhead(o *Offering) v1.ResourceList {
	if o.group <= 0 || o.group > len(p.DaemonGroups) {
		return nil
	}
	return p.DaemonGroups[o.group-1].DaemonOverhead
}

// Catalog holds every pool and its offerings. It is not safe for concurrent
// use; the caller serialises access (the planner's lock).
type Catalog struct {
	// Pools are sorted by name. A rebuilt pool is a new object; claims keep
	// the one they were built from.
	Pools []*Pool
	// WellKnown are the keys Compatible allows to be undefined: every key an
	// offering or a pool template sets, plus zone, capacity type, pool and
	// hostname.
	WellKnown sets.Set[string]
	// Now is the clock for Offering.status.unavailable.
	Now func() time.Time
	// Memo caches the label test per shared Requirements within one
	// CanAdd/Fit call (spec §2.3), so it runs once per distinct label set.
	Memo bool

	objects    map[string]map[string]*expandedv1alpha1.Offering // pool -> object name -> object
	poolOf     map[string]string                                // object name -> pool
	pools      map[string]*Pool
	byName     map[string]*Offering
	dirty      sets.Set[string]
	daemonPods []*daemonPod
	labelSets  map[string]Requirements
}

// NewCatalog returns an empty catalog.
func NewCatalog() *Catalog {
	return &Catalog{
		WellKnown: baseWellKnown(),
		Now:       time.Now,
		objects:   map[string]map[string]*expandedv1alpha1.Offering{},
		poolOf:    map[string]string{},
		pools:     map[string]*Pool{},
		byName:    map[string]*Offering{},
		dirty:     sets.New[string](),
		labelSets: map[string]Requirements{},
	}
}

func baseWellKnown() sets.Set[string] {
	return sets.New(v1.LabelTopologyZone, sdav1alpha1.LabelCapacityType, sdav1alpha1.LabelPool, v1.LabelHostname)
}

// Upsert records an added or updated Offering and marks its pool dirty, and
// its previous pool if it moved.
func (c *Catalog) Upsert(o *expandedv1alpha1.Offering) {
	if prev, ok := c.poolOf[o.Name]; ok && prev != o.Spec.Pool {
		delete(c.objects[prev], o.Name)
		c.dirty.Insert(prev)
	}
	objs := c.objects[o.Spec.Pool]
	if objs == nil {
		objs = map[string]*expandedv1alpha1.Offering{}
		c.objects[o.Spec.Pool] = objs
	}
	objs[o.Name] = o
	c.poolOf[o.Name] = o.Spec.Pool
	c.dirty.Insert(o.Spec.Pool)
}

// Delete forgets an Offering and marks its pool dirty.
func (c *Catalog) Delete(o *expandedv1alpha1.Offering) {
	pool, ok := c.poolOf[o.Name]
	if !ok {
		pool = o.Spec.Pool
	}
	delete(c.objects[pool], o.Name)
	delete(c.poolOf, o.Name)
	c.dirty.Insert(pool)
}

// SetDaemonSets replaces the DaemonSets whose pods count as overhead and
// marks every pool dirty.
func (c *Catalog) SetDaemonSets(daemonSets []*appsv1.DaemonSet) {
	c.daemonPods = newDaemonPods(daemonSets)
	for name := range c.objects {
		c.dirty.Insert(name)
	}
	for name := range c.pools {
		c.dirty.Insert(name)
	}
}

// Pool returns the pool of that name, or nil.
func (c *Catalog) Pool(name string) *Pool {
	return c.pools[name]
}

// Offering returns the prepared Offering of that object name as of the last
// Refresh, or nil.
func (c *Catalog) Offering(name string) *Offering {
	return c.byName[name]
}

// Refresh rebuilds the dirty pools: sorts their offerings, computes their
// DaemonSet groups and recomputes WellKnown. If WellKnown changed, every
// pool is rebuilt, since the DaemonSet test depends on it. An offering whose
// weight does not parse is logged and skipped.
func (c *Catalog) Refresh(logger klog.Logger) {
	if len(c.dirty) == 0 {
		return
	}
	built := make(map[string]*Pool, len(c.dirty))
	build := func(name string) {
		if old := c.pools[name]; old != nil {
			for _, o := range old.Offerings {
				if c.byName[o.Name()] == o {
					delete(c.byName, o.Name())
				}
			}
		}
		objs := c.objects[name]
		if len(objs) == 0 {
			delete(c.objects, name)
			delete(c.pools, name)
			return
		}
		p := c.buildPool(logger, name, objs)
		c.pools[name] = p
		built[name] = p
	}
	for name := range c.dirty {
		build(name)
	}
	c.dirty = sets.New[string]()

	wellKnown := baseWellKnown()
	for _, p := range c.pools {
		wellKnown = wellKnown.Union(p.keys)
	}
	if !wellKnown.Equal(c.WellKnown) {
		for name := range c.pools {
			if _, ok := built[name]; !ok {
				build(name)
			}
		}
	}
	c.WellKnown = wellKnown

	for _, p := range built {
		p.DaemonGroups = buildDaemonOverheadGroups(p, c.daemonPods, c.WellKnown)
		for _, o := range p.Offerings {
			c.byName[o.Name()] = o
		}
	}

	c.Pools = slices.SortedFunc(maps.Values(c.pools), func(a, b *Pool) int { return cmp.Compare(a.Name, b.Name) })
}

func (c *Catalog) buildPool(logger klog.Logger, name string, objs map[string]*expandedv1alpha1.Offering) *Pool {
	p := &Pool{Name: name, keys: sets.New[string](), catalog: c}
	p.Offerings = make([]*Offering, 0, len(objs))
	for _, obj := range objs {
		price, err := strconv.ParseFloat(obj.Spec.Weight, 64)
		if err != nil {
			logger.Error(err, "Skipping offering with an unparsable weight", "offering", obj.Name, "weight", obj.Spec.Weight)
			continue
		}
		p.Offerings = append(p.Offerings, &Offering{
			Object:       obj,
			Requirements: c.sharedRequirements(obj),
			Allocatable:  obj.Spec.Allocatable,
			Price:        price,
		})
		for key := range obj.Spec.Labels {
			p.keys.Insert(key)
		}
		for key := range obj.Spec.Template.Labels {
			p.keys.Insert(key)
		}
	}
	slices.SortFunc(p.Offerings, func(a, b *Offering) int {
		as, bs := &a.Object.Spec, &b.Object.Spec
		return cmp.Or(
			cmp.Compare(a.Price, b.Price),
			cmp.Compare(as.InstanceType, bs.InstanceType),
			cmp.Compare(as.Zone, bs.Zone),
			cmp.Compare(as.CapacityType, bs.CapacityType),
			cmp.Compare(a.Object.Name, b.Object.Name),
		)
	})

	// Every offering of a pool carries the same template; take the first.
	var template expandedv1alpha1.NodeTemplate
	if len(p.Offerings) > 0 {
		template = p.Offerings[0].Object.Spec.Template
	}
	p.Labels = template.Labels
	p.Taints = template.Taints
	p.Requirements = NewLabelRequirements(template.Labels)
	p.Requirements.Add(NewRequirement(sdav1alpha1.LabelPool, v1.NodeSelectorOpIn, name))
	return p
}

// sharedRequirements returns the one Requirements value for the offering's
// label set (spec.labels, zone, capacity type).
func (c *Catalog) sharedRequirements(obj *expandedv1alpha1.Offering) Requirements {
	labels := make(map[string]string, len(obj.Spec.Labels)+3)
	maps.Copy(labels, obj.Spec.Labels)
	// NodeClaims name the instance type through this label, and the virtual
	// node Filter sees carries it, so it must match spec.instanceType.
	labels[v1.LabelInstanceTypeStable] = obj.Spec.InstanceType
	labels[v1.LabelTopologyZone] = obj.Spec.Zone
	labels[sdav1alpha1.LabelCapacityType] = obj.Spec.CapacityType

	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(labels[k])
		b.WriteByte(0)
	}
	key := b.String()
	if r, ok := c.labelSets[key]; ok {
		return r
	}
	r := NewLabelRequirements(labels)
	c.labelSets[key] = r
	return r
}
