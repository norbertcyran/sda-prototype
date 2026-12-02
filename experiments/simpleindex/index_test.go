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
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/experiments/internal/testkit"
	"example.com/sda-prototype/scheduler/pkg/potentialcapacity"
)

// TestMatchesBruteForce checks the index against brute force on random
// catalogs, DaemonSets and pods: the node it returns must cost what the first
// node Filter accepts in price order costs, and Filter must accept it.
func TestMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewPCG(randomSeed, 6))
	var pods, found, ambiguous, counted, daemonSets, indexCalls, bruteCalls int64
	for catalogNumber := range 40 {
		catalog, ambiguousPools := randomCatalog(t, rng)
		ambiguous += int64(ambiguousPools)
		candidates := catalog.Candidates()
		f := newFilter(t, randomDaemonSets(rng, candidates))
		idx := New(catalog, f.daemonSets)
		counted += int64(idx.CountedDaemonSets())
		daemonSets += int64(len(f.daemonSets))
		for i := range 150 {
			pod := randomPod(rng, candidates)
			visit := f.visit(pod)
			calls := f.Calls()
			want := bruteForce(candidates, pod, visit)
			bruteCalls += f.Calls() - calls
			calls = f.Calls()
			got, _ := idx.Search(pod, visit)
			indexCalls += f.Calls() - calls
			pods++
			if want != nil {
				found++
			}
			if !sameAnswer(got, want, visit) {
				t.Errorf("catalog %d, pod %d: index found %s, brute force %s\npod: %s", catalogNumber, i, describe(got), describe(want), podJSON(pod))
			}
		}
	}
	t.Logf("seed %d: %d pods, %d found a node; Filter calls: index %d, brute force %d; %d pools set a label key instance types set too; %d of %d DaemonSets counted by the index",
		randomSeed, pods, found, indexCalls, bruteCalls, ambiguous, counted, daemonSets)
	if found == 0 || found == pods {
		t.Errorf("the random cases don't exercise both outcomes")
	}
}

// TestDaemonSetsByLabel adds DaemonSets that select nodes by a type label, by
// a pool label, by one instance type, by two alternative terms and by a
// hostname no node has. The index counts the first three and leaves the rest
// to Filter; either way, its answers must match brute force. It also checks
// that the index hands Filter one node per pod, except where Filter rejects
// zones the index can't see or the pod has two terms.
func TestDaemonSetsByLabel(t *testing.T) {
	maxFiltered := map[string]int{"zone-known-only-to-filter": 4, "zone-known-only-to-filter-one-pool": 4, "two-terms": 2}
	for _, scale := range []testkit.Scale{{Pools: 10, Kind: testkit.Narrow}, {Pools: 2, Kind: testkit.Broad}} {
		t.Run(scale.Name(), func(t *testing.T) {
			cfg, objects, err := scale.Factorized()
			if err != nil {
				t.Fatal(err)
			}
			catalog, err := testkit.Catalog(objects)
			if err != nil {
				t.Fatal(err)
			}
			lastPool := cfg.Pools[len(cfg.Pools)-1]
			driverType := testkit.TypeName(0, 4)
			mixed := testkit.DaemonSet("mixed", "30m", nil)
			mixed.Spec.Template.Spec.Affinity = requiredTerms(
				testkit.Term(testkit.In(v1.LabelTopologyZone, cfg.Zones[0])),
				testkit.Term(testkit.In(v1.LabelInstanceTypeStable, testkit.TypeName(1, 2))))
			daemonSets := append(testkit.DefaultDaemonSets(),
				testkit.DaemonSet("arch-agent", "20m", map[string]string{v1.LabelArchStable: "amd64"}),
				testkit.DaemonSet("dedicated-agent", "500m", maps.Clone(lastPool.Labels)),
				testkit.DaemonSet("driver", "3", map[string]string{v1.LabelInstanceTypeStable: driverType}),
				mixed,
				// Counting it anywhere would hide nodes that have room.
				testkit.DaemonSet("nowhere", "3", map[string]string{v1.LabelHostname: "no-such-node"}),
			)
			f := newFilter(t, daemonSets)
			idx := New(catalog, daemonSets)
			if got, want := idx.CountedDaemonSets(), len(daemonSets)-2; got != want {
				t.Errorf("index counts %d DaemonSets, want %d (all but the two-term and the hostname one)", got, want)
			}

			pods := testkit.Pods(cfg)
			// After the driver's 3 CPUs, a 1-CPU pod doesn't fit the driver's
			// 4-CPU type but fits the 6-CPU one.
			driverOrLarger := testkit.RequireTerms(testkit.Pod("driver-or-larger", "1", ""),
				testkit.Term(testkit.In(v1.LabelInstanceTypeStable, driverType, testkit.TypeName(0, 6))))
			pods = append(pods, testkit.NamedPod{Name: "driver-or-larger", Pod: driverOrLarger})
			candidates := catalog.Candidates()
			for _, p := range pods {
				visit := f.visit(p.Pod)
				want := bruteForce(candidates, p.Pod, visit)
				got, stats := idx.Search(p.Pod, visit)
				if !sameAnswer(got, want, visit) {
					t.Errorf("%s: index found %s, brute force %s", p.Name, describe(got), describe(want))
				}
				if limit := max(1, maxFiltered[p.Name]); stats.Filtered > limit {
					t.Errorf("%s: index handed Filter %d nodes, want at most %d", p.Name, stats.Filtered, limit)
				}
				t.Logf("%-36s %-48s looked %6d filtered %4d", p.Name, describe(got), stats.Looked, stats.Filtered)
			}
		})
	}
}

// TestUpdatesMatchRebuild changes pools and DaemonSets in place and checks
// that the index then answers as one built from scratch does, ties included.
func TestUpdatesMatchRebuild(t *testing.T) {
	cfg, objects, err := testkit.Scale{Pools: 6, Kind: testkit.Narrow}.Factorized()
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := testkit.Catalog(objects)
	if err != nil {
		t.Fatal(err)
	}
	// Runs on nodes without a team label. No pool sets the key yet, so the
	// index counts it everywhere until the pool that sets it arrives.
	noTeam := testkit.DaemonSet("no-team", "2", nil)
	noTeam.Spec.Template.Spec.Affinity = requiredTerms(testkit.Term(v1.NodeSelectorRequirement{Key: "example.com/team", Operator: v1.NodeSelectorOpDoesNotExist}))
	daemonSets := append(testkit.DefaultDaemonSets(), noTeam)
	idx := New(catalog, daemonSets)

	pools := slices.Clone(catalog.Pools)
	changed := func(p potentialcapacity.CatalogPool) {
		if err := idx.UpdatePool(p); err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(pools, func(q potentialcapacity.CatalogPool) bool { return q.Name == p.Name }); i >= 0 {
			pools[i] = p
		} else {
			pools = append(pools, p)
		}
	}
	// A new taint.
	tainted := pools[0]
	tainted.Taints = append(slices.Clone(tainted.Taints), v1.Taint{Key: "maintenance", Effect: v1.TaintEffectNoSchedule})
	changed(tainted)
	// Fewer instance types, less allocatable on the rest.
	shrunk := pools[1]
	shrunk.Allocatable = slices.Clone(shrunk.Allocatable)
	for typ, allocatable := range shrunk.Allocatable {
		if allocatable == nil {
			continue
		}
		if typ%2 == 0 {
			shrunk.Allocatable[typ] = nil
			continue
		}
		less := allocatable.DeepCopy()
		cpu := less[v1.ResourceCPU]
		cpu.Sub(resource.MustParse("500m"))
		less[v1.ResourceCPU] = cpu
		shrunk.Allocatable[typ] = less
	}
	changed(shrunk)
	// A new pool, with a label key no pool had.
	team := pools[2]
	team.Name = "pool-team"
	team.Labels = map[string]string{"example.com/team": "x", sdav1alpha1.LabelPool: "pool-team"}
	changed(team)
	// A pool goes away.
	idx.RemovePool(pools[3].Name)
	pools = slices.Delete(pools, 3, 4)

	teamPod := testkit.Pod("team", "1", "")
	teamPod.Spec.NodeSelector = map[string]string{"example.com/team": "x"}
	pods := append(testkit.Pods(cfg), testkit.NamedPod{Name: "team", Pod: teamPod})
	compare := func(step string, daemonSets []*appsv1.DaemonSet) {
		t.Helper()
		rebuilt := New(&potentialcapacity.Catalog{Types: catalog.Types, Places: catalog.Places, Offerings: catalog.Offerings, Pools: pools}, daemonSets)
		f := newFilter(t, daemonSets)
		for _, p := range pods {
			visit := f.visit(p.Pod)
			got, gotStats := idx.Search(p.Pod, visit)
			want, wantStats := rebuilt.Search(p.Pod, visit)
			if describe(got) != describe(want) || gotStats != wantStats {
				t.Errorf("%s, %s: updated index found %s (%+v), rebuilt %s (%+v)", step, p.Name, describe(got), gotStats, describe(want), wantStats)
			}
		}
	}
	compare("after pool updates", daemonSets)

	daemonSets = append(daemonSets, testkit.DaemonSet("new-agent", "1", map[string]string{"workload": cfg.Pools[len(cfg.Pools)-1].Labels["workload"]}))
	idx.SetDaemonSets(daemonSets)
	compare("after a DaemonSet update", daemonSets)
}
