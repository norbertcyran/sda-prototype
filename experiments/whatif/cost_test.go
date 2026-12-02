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

package whatif

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	fwk "k8s.io/kube-scheduler/framework"
	internalcache "k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"

	"example.com/sda-prototype/experiments/internal/testkit"
	"k8s.io/kubernetes/pkg/scheduler/metrics"
)

// numFeasibleNodesToFind is Scheduler.numFeasibleNodesToFind from
// k8s.io/kubernetes pkg/scheduler/schedule_one.go with the default (adaptive)
// percentageOfNodesToScore. It is unexported there.
func numFeasibleNodesToFind(numAllNodes int32) int32 {
	if numAllNodes < 100 {
		return numAllNodes
	}
	percentage := max(int32(50)-numAllNodes/125, 5)
	return max(numAllNodes*percentage/100, 100)
}

// normalPass runs one full scheduling cycle for the pod over the snapshot:
// PreFilter, parallel Filter until enough feasible nodes are found, PreScore
// and Score. The Filter loop follows Scheduler.findNodesThatPassFilters from
// k8s.io/kubernetes pkg/scheduler/schedule_one.go, which is unexported.
type normalPass struct {
	f         framework.Framework
	snapshot  *internalcache.Snapshot
	nextStart int
}

func (c *normalPass) run(t testing.TB, pod *v1.Pod) time.Duration {
	ctx := context.Background()
	start := time.Now()
	state := framework.NewCycleState()
	allNodes, err := c.snapshot.NodeInfos().List()
	if err != nil {
		t.Fatal(err)
	}
	preRes, s, _ := c.f.RunPreFilterPlugins(ctx, state, pod)
	if !s.IsSuccess() {
		t.Fatalf("PreFilter: %v", s)
	}
	nodes := allNodes
	if !preRes.AllNodes() {
		nodes = nil
		for name := range preRes.NodeNames {
			if ni, err := c.snapshot.Get(name); err == nil {
				nodes = append(nodes, ni)
			}
		}
	}
	diagnosis := framework.Diagnosis{NodeToStatus: framework.NewDefaultNodeToStatus()}
	numNodesToFind := numFeasibleNodesToFind(int32(len(nodes)))
	feasible := make([]fwk.NodeInfo, numNodesToFind)
	var feasibleLen int32
	statuses := make([]*fwk.Status, len(nodes))
	fctx, cancel := context.WithCancelCause(ctx)
	checkNode := func(i int) {
		ni := nodes[(c.nextStart+i)%len(nodes)]
		status := c.f.RunFilterPluginsWithNominatedPods(fctx, state, pod, ni)
		if status.Code() == fwk.Error {
			t.Errorf("Filter: %v", status.AsError())
			return
		}
		if !status.IsSuccess() {
			statuses[i] = status
			return
		}
		if n := atomic.AddInt32(&feasibleLen, 1); n > numNodesToFind {
			cancel(errors.New("found enough nodes"))
			atomic.AddInt32(&feasibleLen, -1)
		} else {
			feasible[n-1] = ni
		}
	}
	c.f.Parallelizer().Until(fctx, len(nodes), checkNode, metrics.Filter)
	cancel(errors.New("done"))
	feasible = feasible[:feasibleLen]
	for i, status := range statuses {
		if status != nil {
			diagnosis.NodeToStatus.Set(nodes[(c.nextStart+i)%len(nodes)].Node().Name, status)
			diagnosis.AddPluginStatus(status)
		}
	}
	c.nextStart = (c.nextStart + len(feasible) + diagnosis.NodeToStatus.Len()) % len(allNodes)
	if len(feasible) > 1 {
		if s := c.f.RunPreScorePlugins(ctx, state, pod, feasible); !s.IsSuccess() {
			t.Fatalf("PreScore: %v", s)
		}
		if _, s := c.f.RunScorePlugins(ctx, state, pod, feasible); !s.IsSuccess() {
			t.Fatalf("Score: %v", s)
		}
	}
	return time.Since(start)
}

// incomingPod returns the pod whose scheduling is measured. Running and
// in-flight pods are all app=web.
func incomingPod(kind string) *v1.Pod {
	p := newPod("incoming", "web", "")
	web := selectApp("web")
	switch kind {
	case "plain":
	case "soft-spread":
		// What the system default constraints give every Deployment pod.
		p.Spec.TopologySpreadConstraints = []v1.TopologySpreadConstraint{
			{MaxSkew: 3, TopologyKey: v1.LabelHostname, WhenUnsatisfiable: v1.ScheduleAnyway, LabelSelector: web},
			{MaxSkew: 5, TopologyKey: v1.LabelTopologyZone, WhenUnsatisfiable: v1.ScheduleAnyway, LabelSelector: web},
		}
	case "hard-zone-spread":
		p.Spec.TopologySpreadConstraints = []v1.TopologySpreadConstraint{
			{MaxSkew: 1000000, TopologyKey: v1.LabelTopologyZone, WhenUnsatisfiable: v1.DoNotSchedule, LabelSelector: web},
		}
	case "hard-host-spread":
		p.Spec.TopologySpreadConstraints = []v1.TopologySpreadConstraint{
			{MaxSkew: 1000000, TopologyKey: v1.LabelHostname, WhenUnsatisfiable: v1.DoNotSchedule, LabelSelector: web},
		}
	case "anti-affinity":
		p.Labels = map[string]string{"app": "db"}
		p.Spec.Affinity = &v1.Affinity{PodAntiAffinity: &v1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []v1.PodAffinityTerm{{
			TopologyKey: v1.LabelHostname, LabelSelector: selectApp("db"),
		}}}}
	case "zone-affinity":
		p.Labels = map[string]string{"app": "client"}
		p.Spec.Affinity = &v1.Affinity{PodAffinity: &v1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []v1.PodAffinityTerm{{
			TopologyKey: v1.LabelTopologyZone, LabelSelector: web,
		}}}}
	default:
		panic(kind)
	}
	return p
}

type inFlightPod struct {
	pod  fwk.PodInfo
	node fwk.NodeInfo
}

// TestWhatIfCost measures what PostFilter's what-if costs one pod: cloning
// the cycle state, adding every in-flight pod to the clone, and running
// Filter on every real node with the clone (the upper bound of the wait
// step). Each number is the median of 51 runs.
//
// Set SDA_EXPERIMENTS=1 to run it. It logs a markdown table.
func TestWhatIfCost(t *testing.T) {
	testkit.RequireFull(t)
	const runs = 51
	ctx := context.Background()
	zones := []string{"zone-a", "zone-b", "zone-c"}
	sizes := []struct{ realNodes, podsPerNode, claims, podsPerClaim int }{
		{10, 20, 19, 105},
		{10, 20, 2000, 10},
		{1000, 20, 2000, 10},
		{5000, 20, 2000, 10},
	}
	kinds := []string{"plain", "soft-spread", "hard-zone-spread", "hard-host-spread", "anti-affinity", "zone-affinity"}
	median := func(ds []time.Duration) time.Duration {
		slices.Sort(ds)
		return ds[len(ds)/2]
	}
	table := testkit.Table{Header: []string{"Real nodes", "In-flight pods", "Incoming pod", "Normal pass", "Clone state", "AddPod all in-flight", "Per in-flight pod", "Filter all real nodes"}}
	for _, sz := range sizes {
		var nodes []*v1.Node
		var running []*v1.Pod
		for i := range sz.realNodes {
			n := newNode(fmt.Sprintf("real-%04d", i), zones[i%len(zones)])
			nodes = append(nodes, n)
			for j := range sz.podsPerNode {
				running = append(running, newPod(fmt.Sprintf("run-%04d-%02d", i, j), "web", n.Name))
			}
		}
		var inFlight []inFlightPod
		for i := range sz.claims {
			ni := testkit.NodeInfo(newNode(fmt.Sprintf("claim-%04d", i), zones[i%len(zones)]))
			for j := range sz.podsPerClaim {
				inFlight = append(inFlight, inFlightPod{podInfo(t, newPod(fmt.Sprintf("planned-%04d-%03d", i, j), "web", "")), ni})
			}
		}
		snapshot := internalcache.NewSnapshot(running, nodes)
		f := newFramework(t, snapshot, &nominator{byNode: map[string][]fwk.PodInfo{}})
		realInfos, err := snapshot.NodeInfos().List()
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range kinds {
			pod := incomingPod(kind)
			pass := &normalPass{f: f, snapshot: snapshot}
			var normal, clone, add, filter []time.Duration
			for range runs {
				normal = append(normal, pass.run(t, pod))

				state := framework.NewCycleState()
				if _, s, _ := f.RunPreFilterPlugins(ctx, state, pod); !s.IsSuccess() {
					t.Fatal(s.AsError())
				}
				start := time.Now()
				whatIf := state.Clone()
				clone = append(clone, time.Since(start))

				start = time.Now()
				for _, p := range inFlight {
					if s := f.RunPreFilterExtensionAddPod(ctx, whatIf, pod, p.pod, p.node); !s.IsSuccess() {
						t.Fatal(s.AsError())
					}
				}
				add = append(add, time.Since(start))

				start = time.Now()
				for _, ni := range realInfos {
					f.RunFilterPlugins(ctx, whatIf, pod, ni)
				}
				filter = append(filter, time.Since(start))
			}
			addMedian := median(add)
			perPod := fmt.Sprintf("%.2fµs", float64(addMedian)/float64(time.Microsecond)/float64(len(inFlight)))
			table.Add(sz.realNodes, len(inFlight), kind, testkit.Duration(median(normal)), testkit.Duration(median(clone)),
				testkit.Duration(addMedian), perPod, testkit.Duration(median(filter)))
		}
	}
	table.Log(t, fmt.Sprintf("What-if cost for one pod in PostFilter (median of %d runs)", runs))
}
