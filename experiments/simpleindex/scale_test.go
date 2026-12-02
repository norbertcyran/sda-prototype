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

package simpleindex

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"testing"
	"time"

	"example.com/sda-prototype/experiments/internal/testkit"
	"example.com/sda-prototype/scheduler/pkg/potentialcapacity"
)

// envMaxGiB caps the memory the full-scale measurement may need; scales
// estimated to need more are skipped.
const envMaxGiB = "SDA_EXPERIMENTS_MAX_GIB"

// bruteForceLimit is the most possible nodes a scale may have for its answers
// to be checked against brute force too; above it, listing every candidate
// costs more than the measurement.
const bruteForceLimit = 200_000

// scaleResult is what TestScale measures at one scale.
type scaleResult struct {
	skipped    string
	nodes      int
	counted    int
	catalog    time.Duration // folding the published objects into the catalog
	build      time.Duration
	heap       int64
	updatePool time.Duration
	updateDS   time.Duration
	filterCall time.Duration
	search     map[string]time.Duration
	filtered   map[string]int
	checked    bool // answers checked against brute force
	heapSysGiB float64
}

// TestScale measures the index at 10, 128 and 1,000 pools of narrow and broad
// pools, and 1,000 single-type pools, over 968 instance types in 8 places:
// build time, the cost of a pool or DaemonSet event, heap, and the search
// latency of the 17 test pods with the real Filter plugins. Set
// SDA_EXPERIMENTS=1 to run it.
func TestScale(t *testing.T) {
	testkit.RequireFull(t)
	maxGiB := 16.0
	if v := os.Getenv(envMaxGiB); v != "" {
		var err error
		if maxGiB, err = strconv.ParseFloat(v, 64); err != nil {
			t.Fatalf("%s=%q: %v", envMaxGiB, v, err)
		}
	}
	scales := []testkit.Scale{
		{Pools: 10, Kind: testkit.Narrow}, {Pools: 10, Kind: testkit.Broad},
		{Pools: 128, Kind: testkit.Narrow}, {Pools: 128, Kind: testkit.Broad},
		{Pools: 1000, Kind: testkit.Single}, {Pools: 1000, Kind: testkit.Narrow}, {Pools: 1000, Kind: testkit.Broad},
	}
	results := make([]scaleResult, len(scales))
	for i, scale := range scales {
		t.Run(scale.Name(), func(t *testing.T) {
			if need := estimatedGiB(scale); need > maxGiB {
				results[i].skipped = fmt.Sprintf("needs ~%.0f GiB", need)
				t.Skipf("%s needs about %.0f GiB, more than %s=%g allows", scale.Name(), need, envMaxGiB, maxGiB)
			}
			results[i] = measureScale(t, scale)
		})
		debug.FreeOSMemory()
	}

	header := []string{"Quantity"}
	for _, scale := range scales {
		header = append(header, scale.Name())
	}
	upkeep := testkit.Table{Header: header}
	row := func(name string, cell func(r *scaleResult) string) {
		cells := []any{name}
		for i := range results {
			if results[i].skipped != "" {
				cells = append(cells, "skipped: "+results[i].skipped)
			} else {
				cells = append(cells, cell(&results[i]))
			}
		}
		upkeep.Add(cells...)
	}
	row("possible nodes (pool, type, zone, capacity type)", func(r *scaleResult) string { return strconv.Itoa(r.nodes) })
	row("index heap", func(r *scaleResult) string { return testkit.Bytes(r.heap) })
	row("catalog from the published objects", func(r *scaleResult) string { return testkit.Duration(r.catalog) })
	row("index build from the catalog", func(r *scaleResult) string { return testkit.Duration(r.build) })
	row("update 1 changed pool", func(r *scaleResult) string { return testkit.Duration(r.updatePool) })
	row("update 1 changed DaemonSet", func(r *scaleResult) string { return testkit.Duration(r.updateDS) })
	row("(reference: 1 Filter call)", func(r *scaleResult) string { return testkit.Duration(r.filterCall) })
	row("DaemonSets counted by the index", func(r *scaleResult) string { return strconv.Itoa(r.counted) })
	row("answers checked against brute force", func(r *scaleResult) string { return strconv.FormatBool(r.checked) })
	row("Go heap reserved by the test so far", func(r *scaleResult) string { return fmt.Sprintf("%.1f GiB", r.heapSysGiB) })
	upkeep.Log(t, "Index memory and upkeep")

	header[0] = "Pod"
	latency := testkit.Table{Header: header}
	calls := testkit.Table{Header: header}
	for _, p := range testkit.Pods(testkit.Scale{Pools: 1, Kind: testkit.Narrow}.Config()) {
		latencyCells, callCells := []any{p.Name}, []any{p.Name}
		for i := range results {
			if results[i].skipped != "" {
				latencyCells, callCells = append(latencyCells, "-"), append(callCells, "-")
				continue
			}
			latencyCells = append(latencyCells, testkit.Duration(results[i].search[p.Name]))
			callCells = append(callCells, results[i].filtered[p.Name])
		}
		latency.Add(latencyCells...)
		calls.Add(callCells...)
	}
	latency.Log(t, "Search latency per pod, Filter calls included")
	calls.Log(t, "Filter calls per search")
}

// estimatedGiB is about the peak memory a scale takes: mostly the published
// pool statuses, one allocatable per pool and instance type, and the
// candidates listed for brute force.
func estimatedGiB(scale testkit.Scale) float64 {
	poolTypes := map[string]int{testkit.Single: 1, testkit.Narrow: len(testkit.Sizes), testkit.Broad: testkit.Families * len(testkit.Sizes)}[scale.Kind] * scale.Pools
	return 0.25 + float64(poolTypes)*2048/(1<<30)
}

func measureScale(t *testing.T, scale testkit.Scale) scaleResult {
	var r scaleResult
	cfg, objects, err := scale.Factorized()
	if err != nil {
		t.Fatal(err)
	}
	var catalog *potentialcapacity.Catalog
	r.catalog, _ = testkit.Measure(func() {
		if catalog, err = testkit.Catalog(objects); err != nil {
			t.Fatal(err)
		}
	})
	daemonSets := testkit.DefaultDaemonSets()
	f := newFilter(t, daemonSets)

	var idx *Index
	r.build, _ = testkit.Measure(func() { idx = New(catalog, daemonSets) })
	r.nodes, r.counted = idx.Nodes(), idx.CountedDaemonSets()
	copies := 20
	if r.nodes > 500_000 {
		copies = 3
	}
	r.heap = testkit.Heap(copies, func() any { return New(catalog, daemonSets) })
	r.updatePool, _ = testkit.Measure(func() {
		if err := idx.UpdatePool(catalog.Pools[0]); err != nil {
			t.Fatal(err)
		}
	})
	r.updateDS, _ = testkit.Measure(func() { idx.SetDaemonSets(daemonSets) })

	var candidates []*potentialcapacity.Candidate
	if r.checked = r.nodes <= bruteForceLimit; r.checked {
		candidates = catalog.Candidates()
	}
	r.search, r.filtered = map[string]time.Duration{}, map[string]int{}
	for _, p := range testkit.Pods(cfg) {
		visit := f.visit(p.Pod)
		got, stats := idx.Search(p.Pod, visit)
		if p.Name == "small" && got != nil {
			r.filterCall, _ = testkit.Measure(func() { visit(got) })
		}
		if r.checked {
			if want := bruteForce(candidates, p.Pod, visit); !sameAnswer(got, want, visit) {
				t.Errorf("%s: index found %s, brute force %s", p.Name, describe(got), describe(want))
			}
		}
		r.search[p.Name], _ = testkit.Measure(func() { idx.Search(p.Pod, visit) })
		r.filtered[p.Name] = stats.Filtered
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	r.heapSysGiB = float64(mem.HeapSys) / (1 << 30)
	t.Logf("%s: %d possible nodes, index heap %s, build %s, Go heap reserved %.1f GiB", scale.Name(), r.nodes, testkit.Bytes(r.heap), testkit.Duration(r.build), r.heapSysGiB)
	return r
}
