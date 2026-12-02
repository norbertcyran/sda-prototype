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
	"testing"
)

func TestCatalogHasEveryOffering(t *testing.T) {
	for _, scale := range []Scale{{Pools: 3, Kind: Narrow}, {Pools: 5, Kind: Single}, {Pools: 2, Kind: Broad}} {
		t.Run(scale.Name(), func(t *testing.T) {
			cfg, objects, err := scale.Factorized()
			if err != nil {
				t.Fatal(err)
			}
			catalog, err := Catalog(objects)
			if err != nil {
				t.Fatal(err)
			}
			candidates := catalog.Candidates()
			if got, want := len(candidates), scale.Offerings(); got != want {
				t.Errorf("%d candidates, want one per offering: %d", got, want)
			}
			for i := 1; i < len(candidates); i++ {
				if candidates[i].Price < candidates[i-1].Price {
					t.Fatalf("candidates aren't cheapest first at %d", i)
				}
			}
			if len(Pods(cfg)) != 17 {
				t.Errorf("%d test pods, want 17", len(Pods(cfg)))
			}
		})
	}
}

func TestFilterRunsRealPlugins(t *testing.T) {
	_, objects, err := Scale{Pools: 2, Kind: Narrow}.Factorized()
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := Catalog(objects)
	if err != nil {
		t.Fatal(err)
	}
	c := catalog.Candidates()[0] // the smallest, cheapest node: 1 CPU
	f := NewFilter(t)
	small, large := Pod("small", "100m", ""), Pod("large", "2", "")
	if !f.Fits(f.PreFilter(small), small, CandidateNodeInfo("n", c, DefaultDaemonSets())) {
		t.Error("a 100m pod doesn't fit a 1 CPU node")
	}
	if f.Fits(f.PreFilter(large), large, CandidateNodeInfo("n", c, DefaultDaemonSets())) {
		t.Error("a 2 CPU pod fits a 1 CPU node")
	}
	if f.Calls() != 2 {
		t.Errorf("%d Filter calls counted, want 2", f.Calls())
	}
}
