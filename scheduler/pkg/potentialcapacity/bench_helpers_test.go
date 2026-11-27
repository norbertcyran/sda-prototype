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

// Helpers shared by the P6 benchmarks and the equivalence test: a plugin
// whose Filter is the real TaintToleration, NodeAffinity and NodeResourcesFit
// plugins, with either model's planner.

import (
	"context"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	appslisters "k8s.io/client-go/listers/apps/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	schedconfig "k8s.io/kubernetes/pkg/scheduler/apis/config"
	internalcache "k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	plfeature "k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	nodeaffinityplugin "k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeaffinity"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/noderesources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/tainttoleration"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	"k8s.io/kubernetes/pkg/scheduler/metrics"
	tf "k8s.io/kubernetes/pkg/scheduler/testing/framework"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/pkg/client/clientset/versioned/fake"
	factorizedlisters "example.com/sda-prototype/pkg/client/listers/factorized/v1alpha1"
	sdalisters "example.com/sda-prototype/pkg/client/listers/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/publish"
	"example.com/sda-prototype/scheduler/pkg/karpentersolver"
)

// benchZoneAnnotation pins a pod to a zone through benchZoneFilter only: a
// constraint Filter knows and the solver doesn't, like a volume's topology.
const (
	benchZoneAnnotation = "bench.sda.x-k8s.io/zone"
	benchZoneFilterName = "BenchZoneOnly"
)

type benchZoneFilter struct{}

func (benchZoneFilter) Name() string { return benchZoneFilterName }

func (benchZoneFilter) Filter(_ context.Context, _ fwk.CycleState, pod *v1.Pod, nodeInfo fwk.NodeInfo) *fwk.Status {
	if zone, ok := pod.Annotations[benchZoneAnnotation]; ok && nodeInfo.Node().Labels[v1.LabelTopologyZone] != zone {
		return fwk.NewStatus(fwk.UnschedulableAndUnresolvable, "zone known only to Filter")
	}
	return nil
}

// benchNominator stands in for the scheduling queue's nominator: the pods
// PostFilter nominated, by node (claim) name.
type benchNominator struct {
	fwk.PodNominator
	pods map[string][]fwk.PodInfo
}

func (n *benchNominator) NominatedPodsForNode(nodeName string) []fwk.PodInfo {
	return n.pods[nodeName]
}

func (n *benchNominator) nominate(tb testing.TB, pod *v1.Pod, nodeName string) {
	info, err := framework.NewPodInfo(pod)
	if err != nil {
		tb.Fatal(err)
	}
	n.pods[nodeName] = append(n.pods[nodeName], info)
}

func (n *benchNominator) reset() { n.pods = map[string][]fwk.PodInfo{} }

// benchHandle is a real framework that counts Filter calls on potential
// nodes and drops events.
type benchHandle struct {
	framework.Framework
	nominator   *benchNominator
	filterCalls atomic.Int64
}

func (h *benchHandle) EventRecorder() events.EventRecorderLogger { return &events.FakeRecorder{} }

func (h *benchHandle) RunFilterPluginsWithNominatedPods(ctx context.Context, state fwk.CycleState, pod *v1.Pod, info fwk.NodeInfo) *fwk.Status {
	h.filterCalls.Add(1)
	return h.Framework.RunFilterPluginsWithNominatedPods(ctx, state, pod, info)
}

// preFilter runs PreFilter for the pod, as the scheduling cycle does before
// PostFilter. When it fails, the state is incomplete and Filter rejects every
// node, as in the scheduler.
func (h *benchHandle) preFilter(pod *v1.Pod) fwk.CycleState {
	state := framework.NewCycleState()
	_, _, _ = h.Framework.RunPreFilterPlugins(context.Background(), state, pod)
	return state
}

// newBenchHandle returns a framework with the real TaintToleration,
// NodeAffinity and NodeResourcesFit plugins, plus benchZoneFilter.
func newBenchHandle(tb testing.TB) *benchHandle {
	tb.Helper()
	metrics.Register()
	fts := plfeature.NewSchedulerFeaturesFromGates(utilfeature.DefaultFeatureGate)
	fitArgs := &schedconfig.NodeResourcesFitArgs{ScoringStrategy: &schedconfig.ScoringStrategy{
		Type:      schedconfig.LeastAllocated,
		Resources: []schedconfig.ResourceSpec{{Name: string(v1.ResourceCPU), Weight: 1}, {Name: string(v1.ResourceMemory), Weight: 1}},
	}}
	newFit := func(ctx context.Context, _ apiruntime.Object, h fwk.Handle) (fwk.Plugin, error) {
		return noderesources.NewFit(ctx, fitArgs, h, fts)
	}
	newAffinity := func(ctx context.Context, _ apiruntime.Object, h fwk.Handle) (fwk.Plugin, error) {
		return nodeaffinityplugin.New(ctx, &schedconfig.NodeAffinityArgs{}, h, fts)
	}
	newZone := func(context.Context, apiruntime.Object, fwk.Handle) (fwk.Plugin, error) {
		return benchZoneFilter{}, nil
	}
	nominator := &benchNominator{pods: map[string][]fwk.PodInfo{}}
	f, err := tf.NewFramework(context.Background(), []tf.RegisterPluginFunc{
		tf.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		tf.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		tf.RegisterPluginAsExtensions(tainttoleration.Name, frameworkruntime.FactoryAdapter(fts, tainttoleration.New), "PreFilter", "Filter"),
		tf.RegisterPluginAsExtensions(nodeaffinityplugin.Name, newAffinity, "PreFilter", "Filter"),
		tf.RegisterPluginAsExtensions(noderesources.Name, newFit, "PreFilter", "Filter"),
		tf.RegisterFilterPlugin(benchZoneFilterName, newZone),
	}, "",
		frameworkruntime.WithSnapshotSharedLister(internalcache.NewEmptySnapshot()),
		frameworkruntime.WithPodNominator(nominator),
	)
	if err != nil {
		tb.Fatal(err)
	}
	return &benchHandle{Framework: f, nominator: nominator}
}

// newBenchPlugin returns a plugin on the handle with no planner yet, no
// claims, nodes or pods, and the given DaemonSets.
func newBenchPlugin(t *testing.T, h *benchHandle, daemonSets []*appsv1.DaemonSet) *PotentialCapacity {
	t.Helper()
	return &PotentialCapacity{
		handle:     h,
		args:       defaultArgs(),
		inflight:   newStore(),
		claims:     sdalisters.NewNodeClaimLister(indexerWith[*sdav1alpha1.NodeClaim](t, nil)),
		client:     fake.NewSimpleClientset(),
		pods:       corelisters.NewPodLister(indexerWith[*v1.Pod](t, nil)),
		nodes:      corelisters.NewNodeLister(indexerWith[*v1.Node](t, nil)),
		daemonSets: daemonSetOverhead{daemonSets: appslisters.NewDaemonSetLister(indexerWith(t, daemonSets))},
		assumed:    newAssumeCache(assumeTTL),
	}
}

// newFactorizedSource reads the factorized objects as the plugin's informers
// would.
func newFactorizedSource(t *testing.T, objects *publish.FactorizedObjects) *factorizedSource {
	t.Helper()
	return &factorizedSource{
		instanceTypes: factorizedlisters.NewInstanceTypeLister(indexerWith(t, objects.InstanceTypes)),
		pools:         factorizedlisters.NewCapacityPoolLister(indexerWith(t, objects.CapacityPools)),
	}
}

// useScan makes the plugin plan with P1's scan over the factorized source.
func useScan(pl *PotentialCapacity, source *factorizedSource) *scanPlanner {
	pl.args.CapacityModel = ModelFactorized
	pl.source = source
	sp := &scanPlanner{pl: pl}
	pl.planner = sp
	return sp
}

// newSolverCatalog builds the solver's catalog from Offerings, as the
// informer handlers feed it, and prepares it.
func newSolverCatalog(offerings []*expandedv1alpha1.Offering, daemonSets []*appsv1.DaemonSet) *karpentersolver.Catalog {
	catalog := karpentersolver.NewCatalog()
	for _, o := range offerings {
		catalog.Upsert(o)
	}
	catalog.SetDaemonSets(daemonSets)
	catalog.Refresh(klog.Background())
	return catalog
}

// useKarpenter makes the plugin plan with the expanded model's planner on a
// prepared catalog, which several plugins may share; memo is the catalog's.
func useKarpenter(pl *PotentialCapacity, catalog *karpentersolver.Catalog, verified bool) *karpenterPlanner {
	pl.args.CapacityModel = ModelExpanded
	pl.args.Solver = SolverKarpenterPure
	if verified {
		pl.args.Solver = SolverKarpenterVerified
	}
	p := newKarpenterPlanner(pl, verified, catalog.Memo)
	p.catalog = catalog
	pl.karpenter, pl.planner = p, p
	return p
}

// claimOfStore returns the store's claim of that name, or nil.
func claimOfStore(p *karpenterPlanner, name string) *karpentersolver.Claim {
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	if r := p.store.claims[name]; r != nil {
		return r.claim
	}
	return nil
}

// dropClaimOfStore forgets a claim, so the next plan starts from an empty
// store.
func dropClaimOfStore(p *karpenterPlanner, name string) {
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	p.store.drop(name)
}

// benchMeasure runs op at least three times and for at least 200ms, unless
// the first run already takes two seconds, and returns the time and the
// bytes allocated per run and the number of runs.
func benchMeasure(op func()) (time.Duration, int64, int) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	n, start := 0, time.Now()
	for {
		op()
		n++
		if elapsed := time.Since(start); elapsed > 2*time.Second || n >= 3 && elapsed > 200*time.Millisecond {
			break
		}
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	return elapsed / time.Duration(n), int64(after.TotalAlloc-before.TotalAlloc) / int64(n), n
}

// benchHeap returns how much the heap grows per copy by keeping what build
// returns.
func benchHeap(copies int, build func() any) int64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	kept := make([]any, copies)
	for i := range kept {
		kept[i] = build()
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(kept)
	return (int64(after.HeapAlloc) - int64(before.HeapAlloc)) / int64(copies)
}

func benchDuration(d time.Duration) string {
	switch {
	case d >= 10*time.Second:
		return d.Round(100 * time.Millisecond).String()
	case d >= 10*time.Millisecond:
		return d.Round(100 * time.Microsecond).String()
	default:
		return d.Round(time.Microsecond).String()
	}
}

func benchBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
}

// benchPod returns a pod with CPU and memory requests.
func benchPod(name, cpu, memory string) *v1.Pod {
	pod := testPod(name, cpu)
	pod.Spec.Containers[0].Resources.Requests[v1.ResourceMemory] = resource.MustParse(memory)
	return pod
}

func requireNodeAffinityTerms(pod *v1.Pod, terms ...v1.NodeSelectorTerm) {
	pod.Spec.Affinity = &v1.Affinity{NodeAffinity: &v1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{NodeSelectorTerms: terms}}}
}

func withAnnotation(pod *v1.Pod, key, value string) *v1.Pod {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[key] = value
	return pod
}
