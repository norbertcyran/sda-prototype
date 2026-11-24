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
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"

	expandedlisters "example.com/sda-prototype/pkg/client/listers/expanded/v1alpha1"
	factorizedlisters "example.com/sda-prototype/pkg/client/listers/factorized/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
	"example.com/sda-prototype/provider/pkg/publish"
)

// TestModelsAreEquivalent checks that both capacity models describe the same
// potential nodes: for the demo config, the objects each publisher renders,
// read by the matching source, must give identical catalogs and candidates.
// Scenarios then behave the same whichever model runs.
func TestModelsAreEquivalent(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	cfg, err := config.Load(filepath.Join(filepath.Dir(file), "..", "..", "..", "provider", "config", "demo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	expandedObjects, err := (&publish.Expanded{Config: cfg}).Desired()
	if err != nil {
		t.Fatal(err)
	}
	factorizedObjects, err := (&publish.Factorized{Config: cfg}).Desired()
	if err != nil {
		t.Fatal(err)
	}
	expanded := &expandedSource{
		instanceTypes: expandedlisters.NewInstanceTypeLister(indexerWith(t, slices.Collect(maps.Values(expandedObjects)))),
	}
	factorized := &factorizedSource{
		instanceTypes: factorizedlisters.NewInstanceTypeLister(indexerWith(t, factorizedObjects.InstanceTypes)),
		pools:         factorizedlisters.NewCapacityPoolLister(indexerWith(t, factorizedObjects.CapacityPools)),
	}

	expandedCatalog, err := expanded.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	factorizedCatalog, err := factorized.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	// Both models fold into the same four lists, not only the same
	// candidates: that's what lets the index serve either.
	if !equality.Semantic.DeepEqual(factorizedCatalog, expandedCatalog) {
		t.Errorf("catalogs differ:\nfactorized %+v\nexpanded   %+v", factorizedCatalog, expandedCatalog)
	}
	want := candidatesByName(t, expandedCatalog)
	got := candidatesByName(t, factorizedCatalog)
	if len(want) == 0 {
		t.Fatal("the expanded model has no candidates; the comparison would be vacuous")
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		g, ok := got[name]
		if !ok {
			t.Errorf("%s: only in the expanded model", name)
			continue
		}
		if !equality.Semantic.DeepEqual(g, want[name]) {
			t.Errorf("%s differs:\nfactorized %+v\nexpanded   %+v", name, g, want[name])
		}
		c := want[name]
		if lookedUp := factorizedCatalog.Lookup(c.Pool, c.InstanceType, c.Zone, c.CapacityType); !equality.Semantic.DeepEqual(lookedUp, c) {
			t.Errorf("%s: factorized Lookup = %+v; want the expanded candidate", name, lookedUp)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s: only in the factorized model", name)
		}
	}
	t.Logf("%d candidates; objects: expanded %d InstanceTypes, factorized %d InstanceTypes + %d CapacityPools",
		len(want), len(expandedObjects), len(factorizedObjects.InstanceTypes), len(factorizedObjects.CapacityPools))
}

func candidatesByName(t *testing.T, catalog *Catalog) map[string]*Candidate {
	t.Helper()
	byName := map[string]*Candidate{}
	for _, c := range catalog.Candidates() {
		if _, dup := byName[c.String()]; dup {
			t.Fatalf("candidate %s listed twice", c)
		}
		byName[c.String()] = c
	}
	return byName
}
