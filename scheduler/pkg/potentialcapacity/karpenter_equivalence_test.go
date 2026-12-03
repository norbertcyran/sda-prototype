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
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/pkg/client/clientset/versioned/fake"
	"example.com/sda-prototype/provider/pkg/config"
	"example.com/sda-prototype/provider/pkg/publish"
)

// equivalenceSeed fixes the random catalogs and pods. SDA_EQUIVALENCE_SEED
// overrides it to explore.
const equivalenceSeed = 20261127

// TestKarpenterVerifiedCostsWhatScanFinds checks karpenter-verified against
// the factorized scan on random catalogs, with the real Filter plugins: for every pod,
// the offering the new claim would launch (its first survivor) must cost
// what the scan's NodeClaim costs, and one finds a node exactly when the
// other does. Both models are rendered from one config.Config by the
// publishers. Every pod gets fresh plugins, so no claim of an earlier pod is
// joined.
func TestKarpenterVerifiedCostsWhatScanFinds(t *testing.T) {
	seed := uint64(equivalenceSeed)
	if v := os.Getenv("SDA_EQUIVALENCE_SEED"); v != "" {
		var err error
		if seed, err = strconv.ParseUint(v, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	rng := rand.New(rand.NewPCG(seed, 0))
	h := newBenchHandle(t)
	ctx := context.Background()
	var pods, found, filterWalks, capHits int
	for catalog := range 25 {
		cfg := randomConfig(t, rng)
		expanded, err := (&publish.Expanded{Config: cfg}).Desired()
		if err != nil {
			t.Fatal(err)
		}
		factorized, err := (&publish.Factorized{Config: cfg}).Desired()
		if err != nil {
			t.Fatal(err)
		}
		daemonSets := randomConfigDaemonSets(t, rng, cfg)
		source := newFactorizedSource(t, factorized)
		scanCatalog, err := source.Catalog()
		if err != nil {
			t.Fatal(err)
		}
		solverCatalog := newSolverCatalog(slices.Collect(maps.Values(expanded)), daemonSets)

		for i := range 60 {
			pod := randomConfigPod(rng, cfg, i)
			state := h.preFilter(pod)

			scanPl := newBenchPlugin(t, h, daemonSets)
			useScan(scanPl, source)
			scanName, scanStatus := scanPl.planner.plan(ctx, state, pod)
			var want *Candidate
			if scanName != "" {
				created := createdClaims(scanPl.client.(*fake.Clientset))
				if len(created) != 1 {
					t.Fatalf("catalog %d, pod %d: scan created %d NodeClaims, want 1", catalog, i, len(created))
				}
				instanceType, zone, capacityType, _ := claimOffering(created[0])
				want = scanCatalog.Lookup(created[0].Spec.Pool, instanceType, zone, capacityType)
			}

			karpPl := newBenchPlugin(t, h, daemonSets)
			p := useKarpenter(karpPl, solverCatalog, true)
			calls := h.filterCalls.Load()
			name, status := p.plan(ctx, state, pod)
			if h.filterCalls.Load()-calls > 1 {
				filterWalks++
			}
			var got string
			gotPrice := "-"
			if name != "" {
				c := claimOfStore(p, name)
				if c == nil || len(c.Offerings) == 0 {
					t.Fatalf("catalog %d, pod %d: nominated to %q, which the store doesn't hold with offerings", catalog, i, name)
				}
				got, gotPrice = c.Offerings[0].Name(), strconv.FormatFloat(c.Offerings[0].Price, 'f', -1, 64)
			}
			pods++
			if want != nil {
				found++
			}
			if gotPrice != price(want) {
				cfgJSON, _ := json.Marshal(cfg)
				dsJSON, _ := json.Marshal(daemonSets)
				var note string
				if want != nil && !holdsDaemonSets(t, scanPl, want, pod) {
					note = "\nnote: the scan's node can't hold the pod and its DaemonSet pods; Filter only checks the resources the pod requests"
				}
				t.Errorf("catalog %d, pod %d: karpenter-verified launches %s at %s (%v), the scan %v at %s (%v)%s\npod: %s\ndaemonSets: %s\nconfig: %s",
					catalog, i, got, gotPrice, status.Message(), want, price(want), scanStatus.Message(), note, podJSON(pod), dsJSON, cfgJSON)
			}
			// The limit is by design; it only matters when it changes the
			// answer, which the price check catches.
			capHits += int(p.maxFilterHits.Load())
		}
	}
	t.Logf("seed %d: %d pods, %d found a node; %d needed more than one Filter call for a new claim, %d hit the limit of %d", seed, pods, found, filterWalks, capHits, maxFilterCalls)
	// Guard against generators drifting into vacuous cases.
	if found == 0 || found == pods || filterWalks == 0 {
		t.Errorf("the random cases don't exercise both outcomes and Filter rejections")
	}
}

// TestKarpenterVerifiedRefusesDaemonSetOverflow pins the one intended
// difference from the scan: a node whose allocatable can't hold its
// DaemonSet pods. NodeResourcesFit only checks the resources the pod
// requests, so Filter accepts a pod without CPU requests on a 1-CPU node
// next to 2 CPU of DaemonSets. The solver, as Karpenter, requires the pods
// and the DaemonSet overhead to fit, and refuses the node; the provider
// would fail such a claim anyway, since its requests include the overhead
// (RequestsExceedAllocatable).
func TestKarpenterVerifiedRefusesDaemonSetOverflow(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"zones": ["z1"], "instanceTypes": [{"name": "t0", "cpu": "1", "memory": "4Gi", "price": 0.1}], "pools": [{"name": "p0", "instanceTypes": ["t0"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	expanded, err := (&publish.Expanded{Config: cfg}).Desired()
	if err != nil {
		t.Fatal(err)
	}
	factorized, err := (&publish.Factorized{Config: cfg}).Desired()
	if err != nil {
		t.Fatal(err)
	}
	daemonSets := []*appsv1.DaemonSet{daemonSet("big", "2", nil)}
	h := newBenchHandle(t)
	pod := benchPod("p", "0", "512Mi")
	state := h.preFilter(pod)

	scanPl := newBenchPlugin(t, h, daemonSets)
	useScan(scanPl, newFactorizedSource(t, factorized))
	if name, status := scanPl.planner.plan(context.Background(), state, pod); name == "" {
		t.Errorf("scan: no NodeClaim (%v), want one for p0/t0/z1/on-demand: Filter ignores CPU the pod doesn't request", status.Message())
	}
	p := useKarpenter(newBenchPlugin(t, h, daemonSets), newSolverCatalog(slices.Collect(maps.Values(expanded)), daemonSets), true)
	if name, status := p.plan(context.Background(), state, pod); name != "" {
		t.Errorf("karpenter-verified: nominated to %q (%v), want no claim: the DaemonSets alone overflow the node", name, status.Message())
	}
}

// holdsDaemonSets reports whether a candidate's allocatable covers the pod
// and the DaemonSet pods that would run on its node.
func holdsDaemonSets(t *testing.T, pl *PotentialCapacity, c *Candidate, pod *v1.Pod) bool {
	t.Helper()
	daemonSetPods, err := pl.daemonSets.podsFor(klog.Background(), newVirtualNode(virtualNodeName(c), c))
	if err != nil {
		t.Fatal(err)
	}
	return resourcesCover(c.Allocatable, claimRequests(append(daemonSetPods, pod)))
}

func price(c *Candidate) string {
	if c == nil {
		return "-"
	}
	return strconv.FormatFloat(c.Price, 'f', -1, 64)
}

func podJSON(pod *v1.Pod) string {
	data, err := json.Marshal(pod)
	if err != nil {
		return err.Error()
	}
	return string(data)
}

func pick[T any](rng *rand.Rand, values ...T) T {
	return values[rng.IntN(len(values))]
}

// subset returns a random subset of values, non-empty if nonEmpty is set.
func subset[T any](rng *rand.Rand, values []T, nonEmpty bool) []T {
	for {
		var s []T
		for _, v := range values {
			if rng.IntN(2) == 0 {
				s = append(s, v)
			}
		}
		if len(s) > 0 || !nonEmpty {
			return s
		}
	}
}

var (
	equivZones         = []string{"z1", "z2", "z3"}
	equivCapacityTypes = []config.CapacityType{{Name: "on-demand", PriceMultiplier: 1}, {Name: "spot", PriceMultiplier: 0.3}}
	equivTaints        = []v1.Taint{
		{Key: "dedicated", Value: "gpu", Effect: v1.TaintEffectNoSchedule},
		{Key: "spot", Value: "true", Effect: v1.TaintEffectNoExecute},
		{Key: "soft", Value: "x", Effect: v1.TaintEffectPreferNoSchedule},
		{Key: "team", Value: "a", Effect: v1.TaintEffectNoSchedule},
	}
	// equivPoolLabels are the template labels pools may set; "x" isn't an
	// integer, so Gt and Lt never match it.
	equivPoolLabels = map[string][]string{
		"example.com/tier": {"a", "b"},
		"example.com/gen":  {"1", "2", "3", "x"},
	}
)

// randomConfig returns a valid config of up to five pools with random
// subsets of up to ten instance types, zones and capacity types. Prices come
// from a few values, so ties across pools and types are common.
func randomConfig(t *testing.T, rng *rand.Rand) *config.Config {
	t.Helper()
	for {
		cfg := &config.Config{Zones: equivZones}
		var names []string
		for i := range 2 + rng.IntN(9) {
			cpus := pick[int64](rng, 1, 2, 4, 8, 16, 32)
			name := fmt.Sprintf("t%d", i)
			names = append(names, name)
			cfg.InstanceTypes = append(cfg.InstanceTypes, config.InstanceType{
				Name:   name,
				CPU:    *resource.NewQuantity(cpus, resource.DecimalSI),
				Memory: resource.MustParse(pick(rng, "2Gi", "4Gi", "16Gi", "64Gi")),
				Pods:   pick[int64](rng, 0, 0, 0, 3, 8),
				Price:  pick(rng, 0.1, 0.2, 0.3, 0.5, 0.8, 1.3),
			})
		}
		for p := range 1 + rng.IntN(5) {
			pool := config.Pool{
				Name:          fmt.Sprintf("p%d", p),
				InstanceTypes: subset(rng, names, true),
				Zones:         subset(rng, equivZones, true),
				CapacityTypes: subset(rng, equivCapacityTypes, true),
				Taints:        subset(rng, equivTaints, false),
				Reserved: v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse(pick(rng, "0", "100m", "1")),
					v1.ResourceMemory: resource.MustParse(pick(rng, "0", "256Mi", "1Gi")),
				},
			}
			for key, values := range equivPoolLabels {
				if rng.IntN(2) == 0 {
					if pool.Labels == nil {
						pool.Labels = map[string]string{}
					}
					pool.Labels[key] = pick(rng, values...)
				}
			}
			cfg.Pools = append(cfg.Pools, pool)
		}
		// Parse defaults and validates, as the provider does.
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if parsed, err := config.Parse(data); err == nil {
			return parsed
		}
	}
}

// randomConfigDaemonSets returns DaemonSets that use CPU and pod slots on
// some nodes: all, a pool's, a zone's or a capacity type's, tolerating every
// taint or none. Together they fit every offering's allocatable CPU: on a
// node they overflow, Filter still accepts a pod that requests no CPU, while
// the solver refuses the node (TestKarpenterVerifiedRefusesDaemonSetOverflow).
func randomConfigDaemonSets(t *testing.T, rng *rand.Rand, cfg *config.Config) []*appsv1.DaemonSet {
	t.Helper()
	var budget *resource.Quantity
	for _, pool := range cfg.Pools {
		for _, name := range pool.InstanceTypes {
			tmpl, err := cfg.Template(pool.Name, name)
			if err != nil {
				t.Fatal(err)
			}
			if cpu := tmpl.Allocatable[v1.ResourceCPU]; budget == nil || cpu.Cmp(*budget) < 0 {
				budget = &cpu
			}
		}
	}
	var daemonSets []*appsv1.DaemonSet
	used := resource.Quantity{}
	for i := range rng.IntN(4) {
		cpu := resource.MustParse(pick(rng, "100m", "500m", "1", "3"))
		total := used.DeepCopy()
		total.Add(cpu)
		if budget == nil || total.Cmp(*budget) > 0 {
			continue
		}
		used.Add(cpu)
		var nodeSelector map[string]string
		switch rng.IntN(5) {
		case 0:
			nodeSelector = map[string]string{sdav1alpha1.LabelPool: pick(rng, cfg.Pools...).Name}
		case 1:
			nodeSelector = map[string]string{v1.LabelTopologyZone: pick(rng, equivZones...)}
		case 2:
			nodeSelector = map[string]string{sdav1alpha1.LabelCapacityType: pick(rng, equivCapacityTypes...).Name}
		case 3:
			nodeSelector = map[string]string{"example.com/tier": pick(rng, equivPoolLabels["example.com/tier"]...)}
		}
		ds := daemonSet(fmt.Sprintf("ds-%d", i), cpu.String(), nodeSelector)
		if rng.IntN(3) == 0 {
			ds.Spec.Template.Spec.Tolerations = nil
		}
		daemonSets = append(daemonSets, ds)
	}
	return daemonSets
}

// randomConfigPod returns a pod with random requests, tolerations, node
// selector and required node affinity with alternative terms. It never
// selects nodes by name: the scan names its virtual nodes after the
// candidate, the solver after the claim. One pod in ten is pinned to a zone
// that only Filter knows of, so karpenter-verified has to walk past
// rejected offerings.
func randomConfigPod(rng *rand.Rand, cfg *config.Config, i int) *v1.Pod {
	requests := v1.ResourceList{}
	if rng.IntN(6) > 0 {
		requests[v1.ResourceCPU] = resource.MustParse(pick(rng, "100m", "500m", "900m", "1", "1500m", "3", "7", "15", "31", "64"))
	}
	if rng.IntN(2) == 0 {
		requests[v1.ResourceMemory] = resource.MustParse(pick(rng, "512Mi", "1Gi", "3Gi", "15Gi", "60Gi"))
	}
	if rng.IntN(15) == 0 {
		requests[v1.ResourceEphemeralStorage] = resource.MustParse("1Gi")
	}
	name := fmt.Sprintf("p%d", i)
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name:      "c",
			Resources: v1.ResourceRequirements{Requests: requests},
		}}},
	}
	if rng.IntN(10) == 0 {
		pod.Spec.InitContainers = []v1.Container{{
			Name:      "init",
			Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(pick(rng, "2", "20"))}},
		}}
	}
	if rng.IntN(10) == 0 {
		pod.Spec.Overhead = v1.ResourceList{v1.ResourceCPU: resource.MustParse("250m")}
	}
	pod.Spec.Tolerations = subset(rng, []v1.Toleration{
		{Operator: v1.TolerationOpExists},
		{Key: "dedicated", Operator: v1.TolerationOpEqual, Value: "gpu", Effect: v1.TaintEffectNoSchedule},
		{Key: "spot", Operator: v1.TolerationOpExists},
		{Key: "team", Operator: v1.TolerationOpEqual, Value: "b"},
		{Key: "dedicated", Operator: v1.TolerationOpExists, Effect: v1.TaintEffectNoExecute},
		{Key: "soft", Operator: v1.TolerationOpExists, Effect: v1.TaintEffectPreferNoSchedule},
	}, false)
	if rng.IntN(3) > 0 && len(pod.Spec.Tolerations) > 0 {
		pod.Spec.Tolerations = pod.Spec.Tolerations[:1]
	}

	var types []string
	for _, it := range cfg.InstanceTypes {
		types = append(types, it.Name)
	}
	var pools []string
	for _, p := range cfg.Pools {
		pools = append(pools, p.Name)
	}
	values := map[string][]string{
		v1.LabelInstanceTypeStable:    types,
		v1.LabelTopologyZone:          equivZones,
		sdav1alpha1.LabelCapacityType: {"on-demand", "spot"},
		sdav1alpha1.LabelPool:         append(pools, "missing"),
		v1.LabelOSStable:              {"linux", "windows"},
		"example.com/tier":            equivPoolLabels["example.com/tier"],
		"example.com/gen":             equivPoolLabels["example.com/gen"],
		"example.com/missing":         {"v"},
	}
	keys := slices.Sorted(maps.Keys(values))
	if rng.IntN(3) == 0 {
		pod.Spec.NodeSelector = map[string]string{}
		for range 1 + rng.IntN(2) {
			key := pick(rng, keys...)
			pod.Spec.NodeSelector[key] = pick(rng, values[key]...)
		}
	}
	if rng.IntN(2) == 0 {
		var terms []v1.NodeSelectorTerm
		for range 1 + rng.IntN(3) {
			var term v1.NodeSelectorTerm
			for range 1 + rng.IntN(3) {
				key := pick(rng, keys...)
				r := v1.NodeSelectorRequirement{Key: key, Operator: pick(rng,
					v1.NodeSelectorOpIn, v1.NodeSelectorOpIn, v1.NodeSelectorOpNotIn, v1.NodeSelectorOpExists,
					v1.NodeSelectorOpDoesNotExist, v1.NodeSelectorOpGt, v1.NodeSelectorOpLt)}
				switch r.Operator {
				case v1.NodeSelectorOpIn, v1.NodeSelectorOpNotIn:
					r.Values = subset(rng, values[key], true)
				case v1.NodeSelectorOpGt, v1.NodeSelectorOpLt:
					r.Values = []string{pick(rng, "0", "1", "2", "3")}
				}
				term.MatchExpressions = append(term.MatchExpressions, r)
			}
			if rng.IntN(10) == 0 {
				// A node the pod avoids, by hostname and by name.
				term.MatchExpressions = append(term.MatchExpressions, v1.NodeSelectorRequirement{Key: v1.LabelHostname, Operator: v1.NodeSelectorOpNotIn, Values: []string{"drained-node"}})
				term.MatchFields = []v1.NodeSelectorRequirement{{Key: metav1.ObjectNameField, Operator: v1.NodeSelectorOpNotIn, Values: []string{"drained-node"}}}
			}
			terms = append(terms, term)
		}
		requireNodeAffinityTerms(pod, terms...)
	}
	if rng.IntN(5) == 0 {
		// Preferences change nothing for either.
		if pod.Spec.Affinity == nil {
			pod.Spec.Affinity = &v1.Affinity{}
		}
		if pod.Spec.Affinity.NodeAffinity == nil {
			pod.Spec.Affinity.NodeAffinity = &v1.NodeAffinity{}
		}
		key := pick(rng, keys...)
		pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = []v1.PreferredSchedulingTerm{{
			Weight:     10,
			Preference: v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{{Key: key, Operator: v1.NodeSelectorOpIn, Values: []string{pick(rng, values[key]...)}}}},
		}}
	}
	if rng.IntN(10) == 0 {
		withAnnotation(pod, benchZoneAnnotation, pick(rng, equivZones...))
	}
	return pod
}
