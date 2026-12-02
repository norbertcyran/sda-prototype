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

// Package layouts compares where the allocatable figures of instance types
// can be stored in the API, by building the objects of each layout for the
// same clusters as real JSON and decoding them as an informer cache would.
// Nothing here schedules anything; it is bookkeeping on real JSON and real
// decoded Go objects.
//
// A pool's allocatable list has one entry per instance type the pool may
// launch: 968 entries, about 111 KiB of JSON, for a pool that may launch
// every type. Two different things can be done to it. Sharing stores the
// list once for every pool whose node configuration gives the same figures.
// Slicing cuts a list into several objects.
//
//   - Pool-owned: every CapacityPool lists its types' allocatable in its
//     status. No sharing, no slicing.
//   - Pool slices: the same per-pool list cut into objects of at most 100
//     entries, as EndpointSlice relates to a Service. Slicing, no sharing.
//   - Tables on InstanceType: every InstanceType lists its allocatable per
//     table in its status; a pool names its table. Sharing, one entry per
//     object on objects that exist anyway.
//   - Table object: one object per distinct set of figures, which a pool
//     names (the shape of the prototype's ShapeProfile). Sharing.
//   - Table slices: a table cut into objects of at most 100 entries, or one
//     object per machine family, as ResourceSlice relates to a device pool.
//     Sharing and slicing.
//
// For each layout the tests report the object count, the wire size of a full
// list, the largest object, and the decoded heap every watcher holds; and
// what four events cost in writes, where the size of a write is the size of
// the object written, which is also what every watcher receives.
//
// What the numbers show: sharing is what saves memory and the expensive
// writes; with 128 broad pools whose figures fall into two sets the
// allocatable data shrinks from about 90 MiB to about 1.4 MiB per watcher.
// Slicing saves no memory; it makes one rare write (adding a machine type)
// smaller, at the cost of many more objects. Among the shared layouts, tables
// on InstanceType need thousands of writes whenever a table appears or goes,
// where a table object needs a few.
package layouts

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The API objects. They are shaped like the prototype's, with only the fields
// that differ between layouts or that give objects a realistic size.

type entry struct {
	Name        string          `json:"name"`
	Allocatable v1.ResourceList `json:"allocatable"`
}

type tableEntry struct {
	Table       string          `json:"table"`
	Allocatable v1.ResourceList `json:"allocatable"`
}

type offering struct {
	Zone         string `json:"zone"`
	CapacityType string `json:"capacityType"`
	Weight       string `json:"weight"`
}

type instanceType struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		Capacity  v1.ResourceList   `json:"capacity"`
		Labels    map[string]string `json:"labels"`
		Offerings []offering        `json:"offerings"`
	} `json:"spec"`
	Status struct {
		AllocatableTables []tableEntry `json:"allocatableTables,omitempty"`
	} `json:"status"`
}

type capacityPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		Requirements []v1.NodeSelectorRequirement `json:"requirements"`
		Template     struct {
			Labels map[string]string `json:"labels,omitempty"`
			Taints []v1.Taint        `json:"taints,omitempty"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		InstanceTypes    []entry `json:"instanceTypes,omitempty"`
		AllocatableTable string  `json:"allocatableTable,omitempty"`
	} `json:"status"`
}

// table is a table object, a slice of a table, or a slice of a pool's list.
type table struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Table             string  `json:"table,omitempty"`
	Pool              string  `json:"pool,omitempty"`
	InstanceTypes     []entry `json:"instanceTypes"`
}

// Layout is a way of storing the allocatable figures.
type Layout int

// The layouts, and a baseline with no allocatable figures at all.
const (
	NoAllocatable Layout = iota
	PoolOwned
	PoolSlices
	OnInstanceType
	TableObject
	TableSlices
	TableByFamily
)

// Layouts are the layouts in the order the tables show them.
var Layouts = []Layout{NoAllocatable, PoolOwned, PoolSlices, OnInstanceType, TableObject, TableSlices, TableByFamily}

func (l Layout) String() string {
	return [...]string{
		NoAllocatable:  "baseline: catalog and pools without any allocatable",
		PoolOwned:      "pool-owned",
		PoolSlices:     "pool slices (at most 100 per object)",
		OnInstanceType: "tables on InstanceType",
		TableObject:    "table object",
		TableSlices:    "table slices (at most 100 per object)",
		TableByFamily:  "table slices (one per family)",
	}[l]
}

// sliceMaxEntries is the most entries a slice holds, the EndpointSlice
// default.
const sliceMaxEntries = 100

// The cluster being described.

// InstanceType is a machine type of the catalog.
type InstanceType struct {
	Name   string
	Family int
	CPUs   int64
	MemGiB int64
}

// Pool is a capacity pool.
type Pool struct {
	Name string
	// Family is the one machine family the pool may launch, or -1 for every
	// family.
	Family int
	// Set is which set of allocatable figures the pool's node configuration
	// gives. Pools with the same set have the same figures.
	Set int
}

// Cluster is a catalog and its pools.
type Cluster struct {
	Name  string
	Types []InstanceType
	Pools []Pool
}

func (c *Cluster) clone() *Cluster {
	return &Cluster{Name: c.Name, Types: slices.Clone(c.Types), Pools: slices.Clone(c.Pools)}
}

func offers(p Pool, t InstanceType) bool { return p.Family < 0 || p.Family == t.Family }

// Families is the number of machine families in the catalog.
const Families = 16

// zones of every offering and pool. Names are made up; their lengths are
// those of a real region's zones, so that sizes are realistic.
var zoneNames = []string{"region-zone-a", "region-zone-b", "region-zone-c", "region-zone-f"}

// Labels on the objects. Their lengths are those of a real provider's.
const (
	labelManagedBy     = "capacity.k8s.io/managed-by"
	labelMachineFamily = "provider.example/machine-family"
	labelComputeClass  = "provider.example/compute-class"
	labelDiskType      = "disktype.example/pd-balanced"
	labelCapacityType  = "capacity.k8s.io/capacity-type"
	labelPool          = "capacity.k8s.io/pool"
	labelTable         = "capacity.k8s.io/table"
)

// Catalog is 968 types in 16 families: 15 of 60 types and one of 68.
func Catalog() []InstanceType {
	names := []string{"g1", "g2", "g3", "g3d", "g4", "g4d", "h2", "h2d", "h3", "h3d", "h4", "h4a", "h4d", "a2a", "a2d", "x3"}
	shapes := []struct {
		name      string
		memPerCPU int64
	}{{"standard", 4}, {"highmem", 8}, {"highcpu", 2}}
	sizes := []int64{2, 4, 8, 16, 22, 30, 32, 44, 48, 60, 64, 80, 88, 96, 112, 128, 176, 180, 192, 224}
	var out []InstanceType
	for f, family := range names {
		for _, shape := range shapes {
			for _, cpus := range sizes {
				out = append(out, InstanceType{Name: fmt.Sprintf("%s-%s-%d", family, shape.name, cpus), Family: f, CPUs: cpus, MemGiB: cpus * shape.memPerCPU})
			}
		}
	}
	for i := range 8 {
		cpus := sizes[i+2]
		out = append(out, InstanceType{Name: fmt.Sprintf("x3-ultramem-%d", cpus), Family: Families - 1, CPUs: cpus, MemGiB: cpus * 16})
	}
	return out
}

func familyName(t InstanceType) string { return strings.SplitN(t.Name, "-", 2)[0] }

// allocatable is what a node of the type has under a set of figures: four
// resources, with a reservation that differs a little between sets.
func allocatable(t InstanceType, set int) v1.ResourceList {
	return v1.ResourceList{
		v1.ResourceCPU:              resource.MustParse(fmt.Sprintf("%dm", t.CPUs*1000-90-int64(set%7))),
		v1.ResourceMemory:           resource.MustParse(fmt.Sprintf("%dMi", t.MemGiB*1024-3600-int64(13*set)-t.CPUs%7)),
		v1.ResourcePods:             resource.MustParse("110"),
		v1.ResourceEphemeralStorage: resource.MustParse("88Gi"),
	}
}

// meta is realistic object metadata, without managed fields.
func meta(kind, name string, labels map[string]string) (metav1.TypeMeta, metav1.ObjectMeta) {
	all := map[string]string{labelManagedBy: "sim"}
	for k, v := range labels {
		all[k] = v
	}
	return metav1.TypeMeta{APIVersion: "capacity.k8s.io/v1alpha1", Kind: kind}, metav1.ObjectMeta{
		Name: name, UID: types.UID("3f2b8c1e-7a44-4d0e-9b61-5c0d2e8a1f37"), ResourceVersion: "184467441", Generation: 3,
		CreationTimestamp: metav1.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC), Labels: all,
	}
}

// tableName is the name a provider gives the table of a set of figures. It
// stays the same as long as the figures do, so that nothing is republished
// when a node configuration changes without changing them.
func tableName(set int) string { return fmt.Sprintf("t-%08x", uint32(set+1)*2654435761) }

func mustJSON(obj any) []byte {
	data, err := json.Marshal(obj)
	if err != nil {
		panic(err)
	}
	return data
}

// placement remembers which slice each entry of an owner (pool or table) is
// in. Entries stay in their slices and new entries go into the first slice
// with room, as the EndpointSlice controller does, so that adding an entry
// rewrites one object.
type placement map[string]map[string]int // owner -> entry name -> slice number

func (p placement) slices(owner string, entries []entry) [][]entry {
	placed := p[owner]
	if placed == nil {
		// A new owner: fill its slices evenly rather than to the brim, so
		// there is room for additions.
		placed = map[string]int{}
		p[owner] = placed
		count := (len(entries) + sliceMaxEntries - 1) / sliceMaxEntries
		for i, e := range entries {
			placed[e.Name] = i * count / len(entries)
		}
	}
	var out [][]entry
	var added []entry
	for _, e := range entries {
		n, ok := placed[e.Name]
		if !ok {
			added = append(added, e)
			continue
		}
		for len(out) <= n {
			out = append(out, nil)
		}
		out[n] = append(out[n], e)
	}
	for _, e := range added {
		n := 0
		for n < len(out) && len(out[n]) >= sliceMaxEntries {
			n++
		}
		if n == len(out) {
			out = append(out, nil)
		}
		out[n] = append(out[n], e)
		placed[e.Name] = n
	}
	return out
}

// Publisher renders clusters as the objects of one layout. It keeps slice
// placements between calls, as a publishing controller does, and caches
// rendered objects, which only saves time: an object is re-encoded only if
// what it is rendered from changed.
type Publisher struct {
	layout    Layout
	placement placement
	cache     map[string][]byte
	allocs    map[allocKey]v1.ResourceList
}

type allocKey struct {
	typeName string
	set      int
}

// allocatable is allocatable(t, set), parsed once.
func (p *Publisher) allocatable(t InstanceType, set int) v1.ResourceList {
	key := allocKey{t.Name, set}
	if a, ok := p.allocs[key]; ok {
		return a
	}
	a := allocatable(t, set)
	p.allocs[key] = a
	return a
}

// NewPublisher returns a publisher for a layout.
func NewPublisher(layout Layout) *Publisher {
	return &Publisher{layout: layout, placement: placement{}, cache: map[string][]byte{}, allocs: map[allocKey]v1.ResourceList{}}
}

func (p *Publisher) render(key string, build func() any) []byte {
	if data, ok := p.cache[key]; ok {
		return data
	}
	data := mustJSON(build())
	p.cache[key] = data
	return data
}

func entryKey(name string, entries []entry) string {
	var b strings.Builder
	b.WriteString(name)
	for _, e := range entries {
		b.WriteByte('|')
		b.WriteString(e.Name)
	}
	return b.String()
}

// Publish renders the cluster: object key ("Kind/name") -> JSON.
func (p *Publisher) Publish(c *Cluster) map[string][]byte {
	objects := map[string][]byte{}
	// Which sets of figures are in use, and for which types.
	usedBy := map[int]map[int]bool{} // set -> type index -> some pool with the set offers it
	for _, pool := range c.Pools {
		if usedBy[pool.Set] == nil {
			usedBy[pool.Set] = map[int]bool{}
		}
		for i, t := range c.Types {
			if offers(pool, t) {
				usedBy[pool.Set][i] = true
			}
		}
	}
	sets := make([]int, 0, len(usedBy))
	for set := range usedBy {
		sets = append(sets, set)
	}
	sort.Ints(sets)

	for i, t := range c.Types {
		var tables []int
		if p.layout == OnInstanceType {
			for _, set := range sets {
				if usedBy[set][i] {
					tables = append(tables, set)
				}
			}
		}
		objects["InstanceType/"+t.Name] = p.render(fmt.Sprintf("InstanceType/%s%v", t.Name, tables), func() any {
			it := instanceType{}
			it.TypeMeta, it.ObjectMeta = meta("InstanceType", t.Name, nil)
			it.Spec.Capacity = v1.ResourceList{v1.ResourceCPU: *resource.NewQuantity(t.CPUs, resource.DecimalSI), v1.ResourceMemory: resource.MustParse(fmt.Sprintf("%dGi", t.MemGiB))}
			it.Spec.Labels = map[string]string{
				v1.LabelInstanceTypeStable: t.Name, v1.LabelArchStable: "amd64", v1.LabelOSStable: "linux",
				labelMachineFamily: familyName(t), labelDiskType: "true",
			}
			for _, zone := range zoneNames {
				it.Spec.Offerings = append(it.Spec.Offerings,
					offering{zone, "on-demand", fmt.Sprintf("%.4f", float64(t.CPUs)*0.0485)}, offering{zone, "spot", fmt.Sprintf("%.4f", float64(t.CPUs)*0.0146)})
			}
			for _, set := range tables {
				it.Status.AllocatableTables = append(it.Status.AllocatableTables, tableEntry{Table: tableName(set), Allocatable: p.allocatable(t, set)})
			}
			return it
		})
	}

	for _, pool := range c.Pools {
		var entries []entry
		if p.layout == PoolOwned || p.layout == PoolSlices {
			for _, t := range c.Types {
				if offers(pool, t) {
					entries = append(entries, entry{Name: t.Name, Allocatable: p.allocatable(t, pool.Set)})
				}
			}
		}
		if p.layout == PoolSlices {
			for n, slice := range p.placement.slices("pool/"+pool.Name, entries) {
				name := fmt.Sprintf("%s-%d", pool.Name, n)
				objects["CapacityPoolSlice/"+name] = p.render(fmt.Sprintf("CapacityPoolSlice/%s/%d/%s", name, pool.Set, entryKey("", slice)), func() any {
					s := table{Pool: pool.Name, InstanceTypes: slice}
					s.TypeMeta, s.ObjectMeta = meta("CapacityPoolSlice", name, map[string]string{labelPool: pool.Name})
					return s
				})
			}
		}
		key := fmt.Sprintf("CapacityPool/%s/%d/%d", pool.Name, pool.Set, len(c.Types))
		objects["CapacityPool/"+pool.Name] = p.render(key, func() any {
			cp := capacityPool{}
			cp.TypeMeta, cp.ObjectMeta = meta("CapacityPool", pool.Name, nil)
			cp.Spec.Requirements = []v1.NodeSelectorRequirement{
				{Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpIn, Values: zoneNames},
				{Key: labelCapacityType, Operator: v1.NodeSelectorOpIn, Values: []string{"spot"}},
			}
			if pool.Family >= 0 {
				cp.Spec.Requirements = append(cp.Spec.Requirements, v1.NodeSelectorRequirement{
					Key: labelMachineFamily, Operator: v1.NodeSelectorOpIn, Values: []string{familyName(c.Types[pool.Family*60])}})
			}
			cp.Spec.Template.Labels = map[string]string{labelComputeClass: pool.Name, "team": "data"}
			cp.Spec.Template.Taints = []v1.Taint{{Key: labelComputeClass, Value: pool.Name, Effect: v1.TaintEffectNoSchedule}}
			switch p.layout {
			case NoAllocatable, PoolSlices:
			case PoolOwned:
				cp.Status.InstanceTypes = entries
			default:
				cp.Status.AllocatableTable = tableName(pool.Set)
			}
			return cp
		})
	}

	if p.layout != TableObject && p.layout != TableSlices && p.layout != TableByFamily {
		return objects
	}
	for _, set := range sets {
		var entries []entry
		byFamily := map[int][]entry{}
		for i, t := range c.Types {
			if usedBy[set][i] {
				e := entry{Name: t.Name, Allocatable: p.allocatable(t, set)}
				entries = append(entries, e)
				byFamily[t.Family] = append(byFamily[t.Family], e)
			}
		}
		name := tableName(set)
		switch p.layout {
		case TableObject:
			objects["AllocatableTable/"+name] = p.render("AllocatableTable/"+entryKey(name, entries), func() any {
				tbl := table{InstanceTypes: entries}
				tbl.TypeMeta, tbl.ObjectMeta = meta("AllocatableTable", name, nil)
				return tbl
			})
		case TableSlices:
			for n, slice := range p.placement.slices("table/"+name, entries) {
				sliceName := fmt.Sprintf("%s-%d", name, n)
				objects["AllocatableSlice/"+sliceName] = p.render("AllocatableSlice/"+entryKey(sliceName, slice), func() any {
					s := table{Table: name, InstanceTypes: slice}
					s.TypeMeta, s.ObjectMeta = meta("AllocatableSlice", sliceName, map[string]string{labelTable: name})
					return s
				})
			}
		case TableByFamily:
			for family, slice := range byFamily {
				sliceName := fmt.Sprintf("%s-f%d", name, family)
				objects["AllocatableSlice/"+sliceName] = p.render("AllocatableSlice/"+entryKey(sliceName, slice), func() any {
					s := table{Table: name, InstanceTypes: slice}
					s.TypeMeta, s.ObjectMeta = meta("AllocatableSlice", sliceName, map[string]string{labelTable: name})
					return s
				})
			}
		}
	}
	return objects
}

// Decode holds a layout's objects decoded, as an informer cache does.
func Decode(objects map[string][]byte) []any {
	out := make([]any, 0, len(objects))
	for key, data := range objects {
		var obj any
		switch kind(key) {
		case "InstanceType":
			obj = &instanceType{}
		case "CapacityPool":
			obj = &capacityPool{}
		default:
			obj = &table{}
		}
		if err := json.Unmarshal(data, obj); err != nil {
			panic(err)
		}
		out = append(out, obj)
	}
	return out
}

func kind(key string) string { return strings.SplitN(key, "/", 2)[0] }

// Size is the size of a full list of a layout's objects.
type Size struct {
	Objects, Bytes, Largest int
	ByKind                  map[string]int
}

// Measure sizes a layout's objects.
func Measure(objects map[string][]byte) Size {
	s := Size{ByKind: map[string]int{}}
	for key, data := range objects {
		s.Objects++
		s.Bytes += len(data)
		s.Largest = max(s.Largest, len(data))
		s.ByKind[kind(key)]++
	}
	return s
}

// Kinds is the object count per kind, e.g. "12 CapacityPool, 968 InstanceType".
func (s Size) Kinds() string { return countByKind(s.ByKind) }

func countByKind(byKind map[string]int) string {
	var kinds []string
	for k, n := range byKind {
		kinds = append(kinds, fmt.Sprintf("%d %s", n, k))
	}
	sort.Strings(kinds)
	return strings.Join(kinds, ", ")
}

// Writes counts what it takes to go from one publication to the next: an
// object that differs is written whole.
type Writes struct {
	Creates, Updates, Deletes int
	Bytes, Largest            int
	ByKind                    map[string]int
}

// Total is the number of writes.
func (w Writes) Total() int { return w.Creates + w.Updates + w.Deletes }

// Kinds is the write count per kind.
func (w Writes) Kinds() string { return countByKind(w.ByKind) }

// Add counts the writes from before to after.
func (w *Writes) Add(before, after map[string][]byte) {
	if w.ByKind == nil {
		w.ByKind = map[string]int{}
	}
	for key, data := range after {
		old, ok := before[key]
		if ok && string(old) == string(data) {
			continue
		}
		if ok {
			w.Updates++
		} else {
			w.Creates++
		}
		w.Bytes += len(data)
		w.Largest = max(w.Largest, len(data))
		w.ByKind[kind(key)]++
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			w.Deletes++
			w.ByKind[kind(key)]++
		}
	}
}

// Clusters are the clusters measured: pools that may launch every type
// (broad) or one family (narrow), whose figures fall into a number of sets.
func Clusters() []*Cluster {
	catalog := Catalog()
	build := func(name string, broad, narrow, sets int) *Cluster {
		c := &Cluster{Name: name, Types: catalog}
		for i := range broad {
			c.Pools = append(c.Pools, Pool{Name: fmt.Sprintf("broad-%d", i), Family: -1, Set: i % sets})
		}
		for i := range narrow {
			c.Pools = append(c.Pools, Pool{Name: fmt.Sprintf("narrow-%d", i), Family: i % Families, Set: (broad + i) % sets})
		}
		return c
	}
	return []*Cluster{
		build("typical: 2 broad + 10 narrow pools, 2 sets of figures", 2, 10, 2),
		build("128 narrow pools, 2 sets of figures", 0, 128, 2),
		build("128 broad pools, 2 sets of figures", 128, 0, 2),
		build("128 broad pools, every pool its own figures", 128, 0, 128),
		build("1,000 narrow pools, 2 sets of figures", 0, 1000, 2),
		build("1,000 broad pools, 2 sets of figures", 1000, 0, 2),
	}
}

// Event is something that changes what is published.
type Event int

// The events measured.
const (
	// OnePoolReconfigured: one pool's node configuration changes, and its
	// figures now differ from every other pool's.
	OnePoolReconfigured Event = iota
	// PatchUpgrade: every pool gets a patch upgrade; no figure changes.
	PatchUpgrade
	// EveryFigureChanges: a new reservation formula changes every figure;
	// pools move one after another and the publisher reconciles after each.
	EveryFigureChanges
	// TypeAdded: one machine type is added to the catalog.
	TypeAdded
)

// Events are the events in the order the tables show them.
var Events = []Event{OnePoolReconfigured, PatchUpgrade, EveryFigureChanges, TypeAdded}

func (e Event) String() string {
	return [...]string{
		OnePoolReconfigured: "one pool's node configuration changes; its figures now differ from every other pool's",
		PatchUpgrade:        "every pool gets a patch upgrade; no figure changes",
		EveryFigureChanges:  "every figure changes (a new reservation formula); pools move one after another",
		TypeAdded:           "one machine type is added to the catalog",
	}[e]
}

// Apply publishes the cluster under a layout, applies the event, and counts
// the writes it takes.
func Apply(cluster *Cluster, layout Layout, event Event) Writes {
	p := NewPublisher(layout)
	c := cluster.clone()
	before := p.Publish(c)
	var w Writes
	switch event {
	case OnePoolReconfigured:
		c.Pools[0].Set = 1000
		w.Add(before, p.Publish(c))
	case PatchUpgrade:
		w.Add(before, p.Publish(c))
	case EveryFigureChanges:
		for i := range c.Pools {
			c.Pools[i].Set += 500
			after := p.Publish(c)
			w.Add(before, after)
			before = after
		}
	case TypeAdded:
		c.Types = append(c.Types, InstanceType{Name: "g1-standard-360", Family: 0, CPUs: 360, MemGiB: 1440})
		w.Add(before, p.Publish(c))
	}
	return w
}
