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

// P6 in-process benchmarks (006 §4.1). They run only with SDA_BENCH=1 (or
// SDA_KARPENTER_BENCH=1) and print markdown tables:
//
//	SDA_BENCH=1 go test -run 'TestBench' -timeout 0 -v ./scheduler/pkg/potentialcapacity/
//
// SDA_BENCH_SIZES picks the catalogs (default
// 10xnarrow,10xbroad,128xnarrow,1000xnarrow,128xbroad); SDA_BENCH_MAX_GIB
// caps the memory a catalog may need (default 16).
//
// The catalog is NAP-sized: 44 families of 22 sizes (968 instance types), 4
// zones, on-demand and spot. A broad pool offers every type, a narrow one a
// single family. The last fifth of the pools is tainted and labeled for
// dedicated workloads. Two DaemonSets (150m) run on every node.
//
// karpenter-pure refuses pods with rules between pods (a DoNotSchedule
// spread constraint, required pod affinity or anti-affinity), and
// karpenter-verified checks them only against the claim's own nominated
// pods; none of the 17 pods has such rules.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	factorizedv1alpha1 "example.com/sda-prototype/api/factorized/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/pkg/client/clientset/versioned/fake"
	"example.com/sda-prototype/provider/pkg/config"
	"example.com/sda-prototype/provider/pkg/publish"
	"example.com/sda-prototype/scheduler/pkg/karpentersolver"
)

// Per-Offering memory, for the guard: JSON and decoded object measured in
// Round 9 (r9_offering_size.txt), the solver's share measured by
// TestBenchCatalog at 10 broad pools.
const (
	benchJSONKiB    = 0.82
	benchDecodedKiB = 2.7
	benchSolverKiB  = 0.43
)

// benchScanAllPods is the largest catalog (in Offerings) on which P1's scan
// runs all 17 pods; beyond it, only the first two.
const benchScanAllPods = 77440

func benchEnabled(t *testing.T) {
	t.Helper()
	if os.Getenv("SDA_BENCH") != "1" && os.Getenv("SDA_KARPENTER_BENCH") != "1" {
		t.Skip("set SDA_BENCH=1 to run the P6 benchmarks")
	}
}

var benchSizes = []int64{1, 2, 4, 6, 8, 12, 16, 20, 24, 30, 32, 36, 40, 48, 56, 60, 64, 72, 80, 88, 96, 128}

const (
	benchFamilies = 44
	benchZones    = 4
)

func benchTypeName(family int, cpus int64) string {
	return fmt.Sprintf("f%02d-%d", family, cpus)
}

// benchCatalog is a synthetic catalog of some number of pools.
type benchCatalog struct {
	name string
	cfg  *config.Config
}

// newBenchCatalog renders the catalog as a provider config. Pools cycle
// through four node configurations (reserved memory).
func newBenchCatalog(pools int, kind string) benchCatalog {
	cfg := &config.Config{}
	for zone := range benchZones {
		cfg.Zones = append(cfg.Zones, fmt.Sprintf("zone-%d", zone))
	}
	var all []string
	for family := range benchFamilies {
		memoryPerCPU := int64(2 + family%4*2)
		for _, cpus := range benchSizes {
			name := benchTypeName(family, cpus)
			all = append(all, name)
			price := (float64(cpus)*0.031 + float64(cpus*memoryPerCPU)*0.0042) * (1 + float64(family)*0.01)
			cfg.InstanceTypes = append(cfg.InstanceTypes, config.InstanceType{
				Name:   name,
				CPU:    *resource.NewQuantity(cpus, resource.DecimalSI),
				Memory: *resource.NewQuantity(cpus*memoryPerCPU<<30, resource.BinarySI),
				Pods:   110,
				// Four decimals keep spot prices exact, so both models price alike.
				Price: math.Round(price*1e4) / 1e4,
			})
		}
	}
	reservedMemory := []string{"256Mi", "512Mi", "768Mi", "1Gi"}
	dedicated := max(1, pools/5)
	for i := range pools {
		pool := config.Pool{
			Name:          fmt.Sprintf("pool-%d", i),
			InstanceTypes: all,
			Zones:         cfg.Zones,
			CapacityTypes: []config.CapacityType{{Name: "on-demand", PriceMultiplier: 1}, {Name: "spot", PriceMultiplier: 0.3}},
			Reserved:      v1.ResourceList{v1.ResourceCPU: resource.MustParse("100m"), v1.ResourceMemory: resource.MustParse(reservedMemory[i%len(reservedMemory)])},
		}
		if kind == "narrow" {
			var family []string
			for _, cpus := range benchSizes {
				family = append(family, benchTypeName(i%benchFamilies, cpus))
			}
			pool.InstanceTypes = family
		}
		if i >= pools-dedicated {
			workload := fmt.Sprintf("dedicated-%d", i)
			pool.Labels = map[string]string{"workload": workload}
			pool.Taints = []v1.Taint{{Key: "workload", Value: workload, Effect: v1.TaintEffectNoSchedule}}
		}
		cfg.Pools = append(cfg.Pools, pool)
	}
	return benchCatalog{name: fmt.Sprintf("%d %s", pools, kind), cfg: cfg}
}

func benchCatalogs(t *testing.T) []benchCatalog {
	t.Helper()
	want := os.Getenv("SDA_BENCH_SIZES")
	if want == "" {
		want = "10xnarrow,10xbroad,128xnarrow,1000xnarrow,128xbroad"
	}
	var catalogs []benchCatalog
	for _, size := range strings.Split(want, ",") {
		pools, kind, ok := strings.Cut(size, "x")
		n, err := strconv.Atoi(pools)
		if !ok || err != nil || (kind != "narrow" && kind != "broad") {
			t.Fatalf("bad catalog %q in SDA_BENCH_SIZES, want e.g. 10xbroad", size)
		}
		catalogs = append(catalogs, newBenchCatalog(n, kind))
	}
	return catalogs
}

// offerings counts the catalog's Offering objects without rendering them.
func (c benchCatalog) offerings() int {
	n := 0
	for _, pool := range c.cfg.Pools {
		n += len(pool.InstanceTypes) * len(pool.Zones) * len(pool.CapacityTypes)
	}
	return n
}

// admit is the memory guard: it reports whether the catalog's estimated
// footprint fits SDA_BENCH_MAX_GIB, and logs why not.
func (c benchCatalog) admit(t *testing.T) bool {
	t.Helper()
	maxGiB := 16.0
	if v := os.Getenv("SDA_BENCH_MAX_GIB"); v != "" {
		var err error
		if maxGiB, err = strconv.ParseFloat(v, 64); err != nil {
			t.Fatalf("SDA_BENCH_MAX_GIB=%q: %v", v, err)
		}
	}
	estimate := float64(c.offerings()) * (benchJSONKiB + benchDecodedKiB + benchSolverKiB) / (1 << 20)
	if estimate > maxGiB {
		t.Logf("%s: skipped, %d Offerings need about %.1f GiB (SDA_BENCH_MAX_GIB=%g)", c.name, c.offerings(), estimate, maxGiB)
		return false
	}
	return true
}

// expanded returns the catalog's Offerings, sorted by name.
func (c benchCatalog) expanded(t *testing.T) []*expandedv1alpha1.Offering {
	t.Helper()
	objects, err := (&publish.Expanded{Config: c.cfg}).Desired()
	if err != nil {
		t.Fatal(err)
	}
	list := slices.Collect(maps.Values(objects))
	slices.SortFunc(list, func(a, b *expandedv1alpha1.Offering) int { return cmp.Compare(a.Name, b.Name) })
	return list
}

func (c benchCatalog) factorized(t *testing.T) *publish.FactorizedObjects {
	t.Helper()
	objects, err := (&publish.Factorized{Config: c.cfg}).Desired()
	if err != nil {
		t.Fatal(err)
	}
	return objects
}

// benchDaemonSets run on every node, so Filter and the overhead do
// realistic work.
func benchDaemonSets() []*appsv1.DaemonSet {
	return []*appsv1.DaemonSet{daemonSet("logging", "100m", nil), daemonSet("node-exporter", "50m", nil)}
}

type benchScenario struct {
	name string
	pod  *v1.Pod
}

// scenarios are the 17 pods of Rounds 6 and 8, from easy to hard.
func (c benchCatalog) scenarios() []benchScenario {
	cfg := c.cfg
	lastZone := cfg.Zones[len(cfg.Zones)-1]
	lastPool := cfg.Pools[len(cfg.Pools)-1]
	tolerateLastPool := []v1.Toleration{{Key: "workload", Operator: v1.TolerationOpEqual, Value: lastPool.Labels["workload"], Effect: v1.TaintEffectNoSchedule}}
	byPrice := slices.Clone(cfg.InstanceTypes)
	slices.SortStableFunc(byPrice, func(a, b config.InstanceType) int { return cmp.Compare(a.Price, b.Price) })

	small := benchPod("small", "500m", "1Gi")
	large := benchPod("large", "60", "100Gi")

	// One family's instance types by name, as pods select families today.
	family := testPod("family", "2")
	var familyTypes []string
	for _, cpus := range benchSizes {
		familyTypes = append(familyTypes, benchTypeName(7, cpus))
	}
	requireNodeAffinityTerms(family, v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{in(v1.LabelInstanceTypeStable, familyTypes...)}})

	dedicated := testPod("dedicated-pool", "1")
	dedicated.Spec.NodeSelector = maps.Clone(lastPool.Labels)
	dedicated.Spec.Tolerations = tolerateLastPool

	onDemandZone := testPod("on-demand-zone", "4")
	onDemandZone.Spec.NodeSelector = map[string]string{v1.LabelTopologyZone: lastZone, sdav1alpha1.LabelCapacityType: "on-demand"}

	// The worst case for scanning: almost every offering is cheaper than
	// the one the pod selects.
	priciest := byPrice[len(byPrice)-1]
	priciestOnDemand := testPod("priciest-on-demand", "1")
	requireNodeAffinityTerms(priciestOnDemand, v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{
		in(v1.LabelInstanceTypeStable, priciest.Name), in(sdav1alpha1.LabelCapacityType, "on-demand"),
	}})

	// Avoids one node by name and needs on-demand capacity in one zone.
	avoidsNode := testPod("avoids-a-node", "4")
	avoidsNode.Spec.NodeSelector = maps.Clone(onDemandZone.Spec.NodeSelector)
	requireNodeAffinityTerms(avoidsNode, v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{
		{Key: v1.LabelHostname, Operator: v1.NodeSelectorOpNotIn, Values: []string{"drained-node"}},
	}})

	// Fits a 2-CPU node's allocatable, but not next to the DaemonSets.
	dsShadow := testPod("ds-shadow", "1800m")

	// Excludes the cheapest 90% of the types by a NotIn on the type label.
	var cheap []string
	for _, it := range byPrice[:len(byPrice)*9/10] {
		cheap = append(cheap, it.Name)
	}
	notInCheap := testPod("notin-cheapest-90pct", "1")
	requireNodeAffinityTerms(notInCheap, v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{
		{Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpNotIn, Values: cheap},
	}})

	// Two ORed terms that mix type and place.
	twoTerms := testPod("two-terms", "1")
	requireNodeAffinityTerms(twoTerms,
		v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{in(v1.LabelInstanceTypeStable, byPrice[len(byPrice)-1].Name), in(sdav1alpha1.LabelCapacityType, "on-demand")}},
		v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{in(v1.LabelInstanceTypeStable, byPrice[len(byPrice)-2].Name), in(v1.LabelTopologyZone, lastZone)}},
	)

	// Negative operators on a pool label and on a label nothing has, and a
	// selector on a label nothing has.
	noWorkload := testPod("workload-doesnotexist", "1")
	noWorkload.Spec.Tolerations = []v1.Toleration{{Operator: v1.TolerationOpExists}}
	requireNodeAffinityTerms(noWorkload, v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{{Key: "workload", Operator: v1.NodeSelectorOpDoesNotExist}}})
	absentKey := testPod("absent-doesnotexist", "1")
	requireNodeAffinityTerms(absentKey, v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{{Key: "example.com/foo", Operator: v1.NodeSelectorOpDoesNotExist}}})
	absentIn := testPod("absent-in", "1")
	requireNodeAffinityTerms(absentIn, v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{in("example.com/foo", "bar")}})

	osZone := testPod("os-and-zone", "2")
	osZone.Spec.NodeSelector = map[string]string{v1.LabelOSStable: "linux", v1.LabelTopologyZone: cfg.Zones[0]}

	// A zone only Filter knows of (benchZoneFilter), as a volume's topology.
	zoneByFilter := withAnnotation(testPod("zone-known-only-to-filter", "500m"), benchZoneAnnotation, lastZone)
	classZone := withAnnotation(testPod("zone-known-only-to-filter-one-pool", "500m"), benchZoneAnnotation, lastZone)
	classZone.Spec.NodeSelector = maps.Clone(lastPool.Labels)
	classZone.Spec.Tolerations = tolerateLastPool

	return []benchScenario{
		{"small", small},
		{"large", large},
		{"family", family},
		{"dedicated-pool", dedicated},
		{"on-demand-zone", onDemandZone},
		{"priciest-on-demand", priciestOnDemand},
		{"infeasible", testPod("infeasible", "1000")},
		{"avoids-a-node", avoidsNode},
		{"ds-shadow", dsShadow},
		{"notin-cheapest-90pct", notInCheap},
		{"two-terms", twoTerms},
		{"workload-doesnotexist", noWorkload},
		{"absent-doesnotexist", absentKey},
		{"absent-in", absentIn},
		{"os-and-zone", osZone},
		{"zone-known-only-to-filter", zoneByFilter},
		{"zone-known-only-to-filter-one-pool", classZone},
	}
}

// benchTable collects markdown rows and logs them as one table.
type benchTable struct {
	header []string
	rows   [][]string
}

func (b *benchTable) add(cells ...any) {
	row := make([]string, len(cells))
	for i, c := range cells {
		row[i] = fmt.Sprint(c)
	}
	b.rows = append(b.rows, row)
}

func (b *benchTable) log(t *testing.T, title string) {
	t.Helper()
	var s strings.Builder
	fmt.Fprintf(&s, "\n%s\n\n| %s |\n|%s\n", title, strings.Join(b.header, " | "), strings.Repeat("---|", len(b.header)))
	for _, row := range b.rows {
		fmt.Fprintf(&s, "| %s |\n", strings.Join(row, " | "))
	}
	t.Log(s.String())
}

// TestBenchFootprint reports what each model puts in the API server and in
// the scheduler's informer cache: object count, JSON size, and the heap the
// decoded typed objects hold.
func TestBenchFootprint(t *testing.T) {
	benchEnabled(t)
	table := &benchTable{header: []string{"catalog", "objects", "count", "JSON", "decoded typed objects", "per object (JSON / decoded)"}}
	for _, c := range benchCatalogs(t) {
		if !c.admit(t) {
			n := int64(c.offerings())
			table.add(c.name, "Offering", n, benchBytes(int64(float64(n)*benchJSONKiB*1024))+" (*computed*)",
				benchBytes(int64(float64(n)*benchDecodedKiB*1024))+" (*computed*)", "-")
			continue
		}
		// Rendered pool by pool, so only the JSON and the decoded copy are
		// in memory at the same time.
		var offerings [][]byte
		for _, pool := range c.cfg.Pools {
			one := *c.cfg
			one.Pools = []config.Pool{pool}
			objects, err := (&publish.Expanded{Config: &one}).Desired()
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range objects {
				offerings = append(offerings, benchMarshal(t, o))
			}
		}
		table.add(benchFootprintRow(t, c.name, "Offering", offerings, func() any { return &expandedv1alpha1.Offering{} })...)
		offerings = nil
		runtime.GC()

		factorized := c.factorized(t)
		var encoded [][]byte
		var kinds []func() any
		for _, o := range factorized.InstanceTypes {
			encoded, kinds = append(encoded, benchMarshal(t, o)), append(kinds, func() any { return &factorizedv1alpha1.InstanceType{} })
		}
		for _, o := range factorized.CapacityPools {
			encoded, kinds = append(encoded, benchMarshal(t, o)), append(kinds, func() any { return &factorizedv1alpha1.CapacityPool{} })
		}
		i := 0
		table.add(benchFootprintRow(t, c.name, fmt.Sprintf("factorized (%d InstanceTypes + %d CapacityPools)", len(factorized.InstanceTypes), len(factorized.CapacityPools)),
			encoded, func() any { defer func() { i++ }(); return kinds[i%len(kinds)]() })...)
		runtime.GC()
	}
	table.log(t, "Footprint (without managedFields)")
}

func benchMarshal(t *testing.T, o any) []byte {
	t.Helper()
	data, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// benchFootprintRow decodes the JSON into new typed objects and measures
// the heap they keep. Small totals drown in what the JSON encoder's buffer
// pool frees a collection or two later: settle first, and decode several
// copies.
func benchFootprintRow(t *testing.T, catalog, model string, encoded [][]byte, newObject func() any) []any {
	t.Helper()
	var wire int64
	for _, data := range encoded {
		wire += int64(len(data))
	}
	runtime.GC()
	runtime.GC()
	copies := int(min(50, max(1, (64<<20)/max(wire, 1))))
	heap := benchHeap(copies, func() any {
		decoded := make([]any, 0, len(encoded))
		for _, data := range encoded {
			o := newObject()
			if err := json.Unmarshal(data, o); err != nil {
				t.Fatal(err)
			}
			decoded = append(decoded, o)
		}
		return decoded
	})
	// Without this the JSON is collected during the measurement and the
	// decoded size comes out too small by the JSON size.
	runtime.KeepAlive(encoded)
	n := int64(len(encoded))
	return []any{catalog, model, n, benchBytes(wire), benchBytes(heap),
		fmt.Sprintf("%.2f / %.2f KiB", float64(wire)/float64(n)/1024, float64(heap)/float64(n)/1024)}
}

// TestBenchCatalog measures the solver's Catalog: building it from the
// Offerings, the heap it adds to them, and applying one Offering event and
// one DaemonSet event.
func TestBenchCatalog(t *testing.T) {
	benchEnabled(t)
	logger := klog.Background()
	table := &benchTable{header: []string{"catalog", "Offerings", "build", "heap", "heap per Offering", "one Offering event", "one DaemonSet event"}}
	for _, c := range benchCatalogs(t) {
		if !c.admit(t) {
			table.add(c.name, c.offerings(), "skipped", "-", "-", "-", "-")
			continue
		}
		objects := c.expanded(t)
		daemonSets := benchDaemonSets()
		var catalog *karpentersolver.Catalog
		build, _, buildRuns := benchMeasure(func() { catalog = newSolverCatalog(objects, daemonSets) })
		heap := benchHeap(1, func() any { return newSolverCatalog(objects, daemonSets) })
		// An update of one Offering rebuilds its pool.
		changed := objects[len(objects)/2]
		offeringEvent, offeringAlloc, _ := benchMeasure(func() {
			catalog.Upsert(changed)
			catalog.Refresh(logger)
		})
		// A DaemonSet event rebuilds every pool.
		daemonSetEvent, daemonSetAlloc, _ := benchMeasure(func() {
			catalog.SetDaemonSets(daemonSets)
			catalog.Refresh(logger)
		})
		table.add(c.name, len(objects), fmt.Sprintf("%s (x%d)", benchDuration(build), buildRuns), benchBytes(heap),
			fmt.Sprintf("%.3f KiB", float64(heap)/float64(len(objects))/1024),
			fmt.Sprintf("%s, %s", benchDuration(offeringEvent), benchBytes(offeringAlloc)),
			fmt.Sprintf("%s, %s", benchDuration(daemonSetEvent), benchBytes(daemonSetAlloc)))
		runtime.KeepAlive(catalog)
		objects, catalog = nil, nil
		runtime.GC()
	}
	table.log(t, "Solver catalog (heap on top of the Offering objects)")
}

// benchResult is one method's answer for one pod and what it cost.
type benchResult struct {
	method    string
	time      time.Duration
	alloc     int64
	runs      int
	pools     int
	offerings int
	filter    int64
	// offering is what the new claim launches: the claim's first survivor,
	// or the scan's candidate.
	offering string
	price    float64
	found    bool
	notes    []string
}

func (r *benchResult) answer() string {
	if !r.found {
		return "none"
	}
	return fmt.Sprintf("%s @ %s", r.offering, strconv.FormatFloat(r.price, 'f', -1, 64))
}

// benchVisits counts what a new-claim search over the catalog touches for a
// pod: pools whose fresh claim gets CanAdd, and the offerings filterOfferings
// walks (none when taints or the pool's requirements already rule the pool
// out). karpenter-verified tries every pool for every alternative term;
// karpenter-pure stops at the first pool that takes the pod, relaxing as
// Schedule does.
func benchVisits(catalog *karpentersolver.Catalog, pod *v1.Pod, verified bool) (pools, offerings int) {
	visit := func(p *v1.Pod, data *karpentersolver.PodData, pool *karpentersolver.Pool) bool {
		pools++
		claim := karpentersolver.NewClaim("nc-visits", pool, catalog.WellKnown)
		taints := karpentersolver.Taints(pool.Taints)
		tolerated := taints.ToleratesPod(p)
		if verified {
			tolerated = taints.ToleratesHard(p)
		}
		if tolerated == nil && claim.Requirements.Compatible(data.Requirements, catalog.WellKnown) == nil {
			offerings += len(pool.Offerings)
		}
		_, _, err := claim.CanAdd(p, data, verified)
		return err == nil
	}
	if verified {
		for _, term := range alternatives(pod) {
			data := karpentersolver.NewPodData(term, true)
			for _, pool := range catalog.Pools {
				visit(term, data, pool)
			}
		}
		return pools, offerings
	}
	p := pod.DeepCopy()
	preferences := &karpentersolver.Preferences{ToleratePreferNoSchedule: slices.ContainsFunc(catalog.Pools, func(pool *karpentersolver.Pool) bool {
		return slices.ContainsFunc(pool.Taints, func(t v1.Taint) bool { return t.Effect == v1.TaintEffectPreferNoSchedule })
	})}
	for {
		data := karpentersolver.NewPodData(p, false)
		for _, pool := range catalog.Pools {
			if visit(p, data, pool) {
				return pools, offerings
			}
		}
		if !preferences.Relax(klog.Background(), p) {
			return pools, offerings
		}
	}
}

// benchKarpenter plans the pod with one solver mode on a fresh store, and
// measures plan from an empty store: the claim is dropped after each run.
func benchKarpenter(t *testing.T, h *benchHandle, catalog *karpentersolver.Catalog, daemonSets []*appsv1.DaemonSet, pod *v1.Pod, state fwk.CycleState, verified, memo bool) *benchResult {
	t.Helper()
	ctx := context.Background()
	catalog.Memo = memo
	pl := newBenchPlugin(t, h, daemonSets)
	p := useKarpenter(pl, catalog, verified)
	r := &benchResult{method: map[bool]string{false: SolverKarpenterPure, true: SolverKarpenterVerified}[verified]}
	if memo {
		r.method += " + memo"
	}
	calls := h.filterCalls.Load()
	name, _ := p.plan(ctx, state, pod)
	r.filter = h.filterCalls.Load() - calls
	if c := claimOfStore(p, name); c != nil {
		o := c.Offerings[0]
		r.found, r.offering, r.price = true, o.Name(), o.Price
		if !verified {
			// What happens when the node appears: does Filter take the pod
			// on the offering the provider launches?
			if !pl.fits(ctx, state, pod, name, candidateFromOffering(o)) {
				r.notes = append(r.notes, "Filter rejects the cheapest survivor")
			}
		}
		dropClaimOfStore(p, name)
	}
	r.pools, r.offerings = benchVisits(catalog, pod, verified)
	r.time, r.alloc, r.runs = benchMeasure(func() {
		if name, _ := p.plan(ctx, state, pod); name != "" {
			dropClaimOfStore(p, name)
		}
	})
	return r
}

// benchScan plans the pod with P1's scan over the factorized objects. Each
// run creates a NodeClaim through the fake client; it's forgotten after the
// run, so the next one doesn't pack onto it.
func benchScan(t *testing.T, h *benchHandle, sp *scanPlanner, pools int, candidates []*Candidate, pod *v1.Pod, state fwk.CycleState) *benchResult {
	t.Helper()
	ctx := context.Background()
	pl := sp.pl
	client := pl.client.(*fake.Clientset)
	forget := func(name string) {
		pl.assumed.forget(name)
		_ = client.Tracker().Delete(sdav1alpha1.SchemeGroupVersion.WithResource("nodeclaims"), "", name)
		client.ClearActions()
	}
	r := &benchResult{method: "P1 scan (factorized)", pools: pools}
	calls := h.filterCalls.Load()
	name, _ := sp.plan(ctx, state, pod)
	r.filter = h.filterCalls.Load() - calls
	r.offerings = len(candidates)
	if name != "" {
		claim, err := client.SdaV1alpha1().NodeClaims().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		instanceType, zone, capacityType, _ := claimOffering(claim)
		i := slices.IndexFunc(candidates, func(c *Candidate) bool {
			return c.Pool == claim.Spec.Pool && c.InstanceType == instanceType && c.Zone == zone && c.CapacityType == capacityType
		})
		if i < 0 {
			t.Fatalf("the scan's NodeClaim %s names no candidate", name)
		}
		r.found, r.offering, r.price, r.offerings = true, candidates[i].String(), candidates[i].Price, i+1
		forget(name)
	}
	r.time, r.alloc, r.runs = benchMeasure(func() {
		if name, _ := sp.plan(ctx, state, pod); name != "" {
			forget(name)
		}
	})
	return r
}

func benchScanCatalog(t *testing.T, source *factorizedSource) *Catalog {
	t.Helper()
	catalog, err := source.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

// TestBenchSearch measures one PostFilter's search for a new claim, per pod:
// both solver modes with and without memo, and P1's scan on the factorized
// objects. Filter is the real TaintToleration, NodeAffinity and
// NodeResourcesFit plugins, plus benchZoneFilter.
func TestBenchSearch(t *testing.T) {
	benchEnabled(t)
	for _, c := range benchCatalogs(t) {
		if !c.admit(t) {
			continue
		}
		h := newBenchHandle(t)
		daemonSets := benchDaemonSets()
		objects := c.expanded(t)
		catalog := newSolverCatalog(objects, daemonSets)
		source := newFactorizedSource(t, c.factorized(t))
		sp := useScan(newBenchPlugin(t, h, daemonSets), source)
		scanCatalog := benchScanCatalog(t, source)
		candidates := scanCatalog.Candidates()
		scanPods := len(c.scenarios())
		if len(objects) > benchScanAllPods {
			scanPods = 2
		}

		table := &benchTable{header: []string{"pod", "method", "time", "allocated", "runs", "pools", "offerings", "Filter calls", "new claim launches", "notes"}}
		for i, scenario := range c.scenarios() {
			pod := scenario.pod
			state := h.preFilter(pod)
			var results []*benchResult
			for _, verified := range []bool{false, true} {
				for _, memo := range []bool{false, true} {
					results = append(results, benchKarpenter(t, h, catalog, daemonSets, pod, state, verified, memo))
				}
			}
			catalog.Memo = false
			pure, verified := results[0], results[2]
			if pure.found && verified.found && pure.price != verified.price {
				pure.notes = append(pure.notes, "karpenter-verified: "+verified.answer())
			}
			if pure.found != verified.found {
				pure.notes = append(pure.notes, "karpenter-verified: "+verified.answer())
			}
			for _, memo := range []*benchResult{results[1], results[3]} {
				if memo.answer() != results[slices.Index(results, memo)-1].answer() {
					t.Errorf("%s/%s: %s found %s, without memo %s", c.name, scenario.name, memo.method, memo.answer(), results[slices.Index(results, memo)-1].answer())
				}
			}
			if i < scanPods {
				scan := benchScan(t, h, sp, len(scanCatalog.Pools), candidates, pod, state)
				if scan.found != verified.found || scan.found && scan.price != verified.price {
					t.Errorf("%s/%s: karpenter-verified launches %s, the scan %s", c.name, scenario.name, verified.answer(), scan.answer())
					verified.notes = append(verified.notes, "≠ scan")
				}
				results = append(results, scan)
			}
			for _, r := range results {
				table.add(scenario.name, r.method, benchDuration(r.time), benchBytes(r.alloc), r.runs, r.pools, r.offerings, r.filter, r.answer(), strings.Join(r.notes, "; "))
			}
		}
		table.log(t, fmt.Sprintf("Search, %s pools: %d Offerings; per pod, from an empty store", c.name, len(objects)))
		runtime.KeepAlive(catalog)
		runtime.GC()
	}
}

// TestBenchBurst plans bursts of identical pods pod after pod, as PostFilter
// would, with holds that never expire: every claim stays held and keeps
// narrowing. Each pod is nominated to its claim before the next, so
// karpenter-verified's Filter sees the claim's earlier pods.
func TestBenchBurst(t *testing.T) {
	benchEnabled(t)
	pools := 10
	if v := os.Getenv("SDA_BENCH_BURST_POOLS"); v != "" {
		var err error
		if pools, err = strconv.Atoi(v); err != nil {
			t.Fatal(err)
		}
	}
	c := newBenchCatalog(pools, "broad")
	if !c.admit(t) {
		return
	}
	ctx := context.Background()
	h := newBenchHandle(t)
	daemonSets := benchDaemonSets()
	catalog := newSolverCatalog(c.expanded(t), daemonSets)
	table := &benchTable{header: []string{"pods", "solver", "claims", "decisions (median of 5)", "per pod", "node sizes (cheapest survivor)", "weight of cheapest survivors", "Filter calls", "zones x capacity types listed (max)", "Filter afterwards: pods rejected"}}
	for _, burst := range []int{4, 30, 2000} {
		pods := make([]*v1.Pod, burst)
		states := make([]fwk.CycleState, burst)
		for i := range pods {
			pods[i] = benchPod(fmt.Sprintf("web-%d", i), "500m", "1Gi")
			states[i] = h.preFilter(pods[i])
		}
		for _, verified := range []bool{false, true} {
			var runs []time.Duration
			var p *karpenterPlanner
			var filter int64
			for range 5 {
				p = useKarpenter(newBenchPlugin(t, h, daemonSets), catalog, verified)
				h.nominator.reset()
				calls := h.filterCalls.Load()
				var elapsed time.Duration
				for i, pod := range pods {
					start := time.Now()
					name, status := p.plan(ctx, states[i], pod)
					elapsed += time.Since(start)
					if name == "" {
						t.Fatalf("%d pods, %s: pod %s: %v", burst, p.pl.args.Solver, pod.Name, status.Message())
					}
					h.nominator.nominate(t, pod, name)
				}
				runs = append(runs, elapsed)
				filter = h.filterCalls.Load() - calls
			}
			slices.Sort(runs)
			claims := benchClaims(p)
			sizes := map[int64]int{}
			var weight float64
			maxListed := 0
			for _, claim := range claims {
				o := claim.Offerings[0]
				sizes[o.Object.Spec.Capacity.Cpu().Value()]++
				weight += o.Price
				spec := claim.NodeClaimSpec(verified)
				zones, _ := benchRequirementValues(spec.Requirements, v1.LabelTopologyZone)
				capacityTypes, _ := benchRequirementValues(spec.Requirements, sdav1alpha1.LabelCapacityType)
				maxListed = max(maxListed, len(zones)*len(capacityTypes))
			}
			var shape []string
			for _, cpus := range slices.Sorted(maps.Keys(sizes)) {
				shape = append(shape, fmt.Sprintf("%dx%d-CPU", sizes[cpus], cpus))
			}
			calls, rejected := verifyBurst(t, h, p.pl, claims)
			table.add(burst, p.pl.args.Solver, len(claims), benchDuration(runs[2]), benchDuration(runs[2]/time.Duration(burst)),
				strings.Join(shape, " "), fmt.Sprintf("%.3f", weight), filter, maxListed, fmt.Sprintf("%d of %d", rejected, calls))
		}
	}
	table.log(t, fmt.Sprintf("Burst, %s pools; pods of 500m CPU and 1Gi", c.name))
}

// benchClaims returns the store's claims, by name.
func benchClaims(p *karpenterPlanner) []*karpentersolver.Claim {
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	var claims []*karpentersolver.Claim
	for _, name := range slices.Sorted(maps.Keys(p.store.claims)) {
		claims = append(claims, p.store.claims[name].claim)
	}
	return claims
}

func benchRequirementValues(requirements []v1.NodeSelectorRequirement, key string) ([]string, bool) {
	for _, r := range requirements {
		if r.Key == key {
			return r.Values, true
		}
	}
	return nil, false
}

// verifyBurst puts each claim's pods, one after the other, on the claim's
// cheapest survivor and asks the real Filter plugins about each: what the
// scheduler does when the node appears. It returns the Filter calls and how
// many pods Filter turned down.
func verifyBurst(t *testing.T, h *benchHandle, pl *PotentialCapacity, claims []*karpentersolver.Claim) (calls, rejected int) {
	t.Helper()
	ctx := context.Background()
	for _, claim := range claims {
		node := newVirtualNode(claim.Name, candidateFromOffering(claim.Offerings[0]))
		daemonSetPods, err := pl.daemonSets.podsFor(klog.Background(), node)
		if err != nil {
			t.Fatal(err)
		}
		nodeInfo := newVirtualNodeInfo(node, daemonSetPods)
		for _, pod := range claim.Pods {
			state := framework.NewCycleState()
			_, _, _ = h.Framework.RunPreFilterPlugins(ctx, state, pod)
			calls++
			if h.Framework.RunFilterPlugins(ctx, state, pod, nodeInfo).IsSuccess() {
				nodeInfo.AddPod(pod)
			} else {
				rejected++
			}
		}
	}
	return calls, rejected
}
