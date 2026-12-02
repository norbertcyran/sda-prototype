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

package layouts

import (
	"fmt"
	"runtime"
	"testing"

	"example.com/sda-prototype/experiments/internal/testkit"
)

func kib(n int) string { return fmt.Sprintf("%.1f", float64(n)/1024) }
func mib(n int) string { return fmt.Sprintf("%.2f", float64(n)/(1<<20)) }

// TestTypicalCluster publishes the typical cluster (2 broad and 10 narrow
// pools, 2 sets of figures) under every layout, applies every event, and
// checks object counts, sizes and writes against the figures of the full
// measurement. Encoding is deterministic, so they are equal, not close.
func TestTypicalCluster(t *testing.T) {
	cluster := Clusters()[0]

	sizes := map[Layout]struct {
		objects       int
		wire, largest string
		kinds         string
	}{
		NoAllocatable:  {980, "1.02", "1.1", "12 CapacityPool, 968 InstanceType"},
		PoolOwned:      {980, "1.30", "111.2", "12 CapacityPool, 968 InstanceType"},
		PoolSlices:     {1010, "1.31", "11.5", "12 CapacityPool, 30 CapacityPoolSlice, 968 InstanceType"},
		OnInstanceType: {980, "1.25", "1.3", "12 CapacityPool, 968 InstanceType"},
		TableObject:    {982, "1.23", "110.8", "12 CapacityPool, 2 AllocatableTable, 968 InstanceType"},
		TableSlices:    {1000, "1.24", "11.5", "12 CapacityPool, 20 AllocatableSlice, 968 InstanceType"},
		TableByFamily:  {1012, "1.24", "8.1", "12 CapacityPool, 32 AllocatableSlice, 968 InstanceType"},
	}
	table := testkit.Table{Header: []string{"Layout", "Objects", "Wire, MiB", "Largest object, KiB", "Objects by kind"}}
	for _, layout := range Layouts {
		s := Measure(NewPublisher(layout).Publish(cluster))
		table.Add(layout, s.Objects, mib(s.Bytes), kib(s.Largest), s.Kinds())
		want := sizes[layout]
		if s.Objects != want.objects || mib(s.Bytes) != want.wire || kib(s.Largest) != want.largest || s.Kinds() != want.kinds {
			t.Errorf("%s: %d objects, %s MiB, largest %s KiB, %s; want %d, %s MiB, %s KiB, %s",
				layout, s.Objects, mib(s.Bytes), kib(s.Largest), s.Kinds(), want.objects, want.wire, want.largest, want.kinds)
		}
	}
	table.Log(t, "Size, "+cluster.Name)

	type writes struct {
		creates, updates, deletes int
		kib                       string
	}
	recorded := map[Event]map[Layout]writes{
		OnePoolReconfigured: {
			PoolOwned: {0, 1, 0, "111.2"}, PoolSlices: {0, 10, 0, "113.9"}, OnInstanceType: {0, 969, 0, "1301.1"},
			TableObject: {1, 2, 0, "145.9"}, TableSlices: {10, 7, 4, "150.9"}, TableByFamily: {16, 1, 11, "116.8"},
		},
		PatchUpgrade: {
			PoolOwned: {0, 0, 0, "0.0"}, PoolSlices: {0, 0, 0, "0.0"}, OnInstanceType: {0, 0, 0, "0.0"},
			TableObject: {0, 0, 0, "0.0"}, TableSlices: {0, 0, 0, "0.0"}, TableByFamily: {0, 0, 0, "0.0"},
		},
		EveryFigureChanges: {
			PoolOwned: {0, 12, 0, "298.4"}, PoolSlices: {0, 30, 0, "299.6"}, OnInstanceType: {0, 2548, 0, "3428.4"},
			TableObject: {2, 22, 2, "439.0"}, TableSlices: {20, 37, 20, "319.5"}, TableByFamily: {32, 12, 32, "241.3"},
		},
		TypeAdded: {
			PoolOwned: {1, 3, 0, "231.3"}, PoolSlices: {1, 3, 0, "31.3"}, OnInstanceType: {1, 0, 0, "1.3"},
			TableObject: {1, 2, 0, "222.8"}, TableSlices: {1, 2, 0, "24.1"}, TableByFamily: {1, 2, 0, "15.6"},
		},
	}
	for _, event := range Events {
		t.Run(eventIDs[event], func(t *testing.T) {
			t.Parallel()
			table := writesTable()
			for _, layout := range Layouts[1:] {
				w := Apply(cluster, layout, event)
				addWrites(&table, layout, w)
				want := recorded[event][layout]
				if got := (writes{w.Creates, w.Updates, w.Deletes, kib(w.Bytes)}); got != want {
					t.Errorf("%s, %s: %+v, want %+v", event, layout, got, want)
				}
			}
			table.Log(t, fmt.Sprintf("Writes, %s: %s", cluster.Name, event))
		})
	}
}

var eventIDs = map[Event]string{
	OnePoolReconfigured: "one_pool_reconfigured",
	PatchUpgrade:        "patch_upgrade",
	EveryFigureChanges:  "every_figure_changes",
	TypeAdded:           "type_added",
}

func writesTable() testkit.Table {
	return testkit.Table{Header: []string{"Layout", "Writes", "Create", "Update", "Delete", "KiB written", "Largest object, KiB", "Objects written by kind"}}
}

func addWrites(table *testkit.Table, layout Layout, w Writes) {
	table.Add(layout, w.Total(), w.Creates, w.Updates, w.Deletes, kib(w.Bytes), kib(w.Largest), w.Kinds())
}

// TestLayoutSizes reports, per cluster and layout: objects, wire size of a
// full list, largest object, and the heap of the decoded objects that every
// watcher holds; and the same for the allocatable data alone, that is, minus
// the baseline without any allocatable.
func TestLayoutSizes(t *testing.T) {
	testkit.RequireFull(t)
	type result struct {
		size Size
		heap int64
	}
	var sharedVsOwned []string
	for _, cluster := range Clusters() {
		results := map[Layout]result{}
		for _, layout := range Layouts {
			objects := NewPublisher(layout).Publish(cluster)
			size := Measure(objects)
			copies := 5
			if size.Bytes > 20<<20 {
				copies = 1
			}
			heap := testkit.Heap(copies, func() any { return Decode(objects) })
			// Without this the JSON could be freed during the measurement
			// and the decoded heap understated by its size.
			runtime.KeepAlive(objects)
			results[layout] = result{size, heap}
		}
		base := results[NoAllocatable]
		table := testkit.Table{Header: []string{"Layout", "Objects", "Wire, MiB", "Largest object, KiB", "Decoded heap, MiB", "Allocatable only: objects added", "wire, MiB", "heap, MiB", "Objects by kind"}}
		for _, layout := range Layouts {
			r := results[layout]
			table.Add(layout, r.size.Objects, mib(r.size.Bytes), kib(r.size.Largest), mib(int(r.heap)),
				r.size.Objects-base.size.Objects, mib(r.size.Bytes-base.size.Bytes), mib(int(r.heap-base.heap)), r.size.Kinds())
		}
		table.Log(t, cluster.Name)

		owned := results[PoolOwned].heap - base.heap
		for _, layout := range []Layout{OnInstanceType, TableObject, TableSlices, TableByFamily} {
			shared := results[layout].heap - base.heap
			sharedVsOwned = append(sharedVsOwned, fmt.Sprintf("%s, %s: %.1f%% of pool-owned", cluster.Name, layout, 100*float64(shared)/float64(owned)))
		}
		// Slicing a pool's own list saves no memory.
		if sliced := results[PoolSlices].heap - base.heap; sliced < owned*9/10 {
			t.Errorf("%s: pool slices hold %s, pool-owned %s; slicing should save no memory", cluster.Name, testkit.Bytes(sliced), testkit.Bytes(owned))
		}
	}
	for _, line := range sharedVsOwned {
		t.Log(line)
	}
}

// TestLayoutEvents reports what four events cost in writes, per layout, for
// the typical cluster, 128 narrow pools and 128 broad pools.
func TestLayoutEvents(t *testing.T) {
	testkit.RequireFull(t)
	for _, cluster := range Clusters()[:3] {
		results := map[Event]map[Layout]Writes{}
		for _, event := range Events {
			results[event] = map[Layout]Writes{}
			table := writesTable()
			for _, layout := range Layouts[1:] {
				w := Apply(cluster, layout, event)
				results[event][layout] = w
				addWrites(&table, layout, w)
			}
			table.Log(t, fmt.Sprintf("%s: %s", cluster.Name, event))
		}
		// Nothing is published per version, so a patch upgrade costs nothing.
		for layout, w := range results[PatchUpgrade] {
			if w.Total() != 0 {
				t.Errorf("%s, %s: a patch upgrade takes %d writes, want 0", cluster.Name, layout, w.Total())
			}
		}
		// Tables on InstanceType rewrite every type a table covers when a
		// table appears or goes; a table object writes a few objects.
		for _, event := range []Event{OnePoolReconfigured, EveryFigureChanges} {
			b, c := results[event][OnInstanceType], results[event][TableObject]
			if b.Total() < 10*c.Total() {
				t.Errorf("%s, %s: tables on InstanceType take %d writes, a table object %d; want at least ten times as many", cluster.Name, event, b.Total(), c.Total())
			}
		}
	}
}
