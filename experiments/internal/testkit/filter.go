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
	"cmp"
	"context"
	"maps"
	"slices"
	"sync/atomic"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/controller/daemon"
	schedconfig "k8s.io/kubernetes/pkg/scheduler/apis/config"
	internalcache "k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	plfeature "k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	nodeaffinityplugin "k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeaffinity"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeports"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/noderesources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/tainttoleration"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	"k8s.io/kubernetes/pkg/scheduler/metrics"
	tf "k8s.io/kubernetes/pkg/scheduler/testing/framework"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/scheduler/pkg/potentialcapacity"
)

// ZoneOnlyName is the name of the Filter plugin that enforces ZoneAnnotation.
const ZoneOnlyName = "ZoneOnly"

type zoneOnly struct{}

func (zoneOnly) Name() string { return ZoneOnlyName }

func (zoneOnly) Filter(_ context.Context, _ fwk.CycleState, pod *v1.Pod, nodeInfo fwk.NodeInfo) *fwk.Status {
	if zone, ok := pod.Annotations[ZoneAnnotation]; ok && nodeInfo.Node().Labels[v1.LabelTopologyZone] != zone {
		return fwk.NewStatus(fwk.UnschedulableAndUnresolvable, "zone known only to Filter")
	}
	return nil
}

// nominator stands in for the scheduling queue's: pods nominated to nodes
// (claims) by name.
type nominator struct {
	fwk.PodNominator
	pods map[string][]fwk.PodInfo
}

func (n *nominator) NominatedPodsForNode(nodeName string) []fwk.PodInfo {
	return n.pods[nodeName]
}

// Filter is a scheduler framework with the real TaintToleration,
// NodeAffinity, NodeResourcesFit and NodePorts plugins, plus ZoneOnly, that
// counts its Filter calls.
type Filter struct {
	framework.Framework
	nominator *nominator
	calls     atomic.Int64
}

// NewFilter builds the framework.
func NewFilter(tb testing.TB) *Filter {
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
	newZoneOnly := func(context.Context, apiruntime.Object, fwk.Handle) (fwk.Plugin, error) {
		return zoneOnly{}, nil
	}
	n := &nominator{pods: map[string][]fwk.PodInfo{}}
	f, err := tf.NewFramework(context.Background(), []tf.RegisterPluginFunc{
		tf.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		tf.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		tf.RegisterPluginAsExtensions(tainttoleration.Name, frameworkruntime.FactoryAdapter(fts, tainttoleration.New), "PreFilter", "Filter"),
		tf.RegisterPluginAsExtensions(nodeaffinityplugin.Name, newAffinity, "PreFilter", "Filter"),
		tf.RegisterPluginAsExtensions(noderesources.Name, newFit, "PreFilter", "Filter"),
		tf.RegisterPluginAsExtensions(nodeports.Name, frameworkruntime.FactoryAdapter(fts, nodeports.New), "PreFilter", "Filter"),
		tf.RegisterFilterPlugin(ZoneOnlyName, newZoneOnly),
	}, "",
		frameworkruntime.WithSnapshotSharedLister(internalcache.NewEmptySnapshot()),
		frameworkruntime.WithPodNominator(n),
	)
	if err != nil {
		tb.Fatal(err)
	}
	return &Filter{Framework: f, nominator: n}
}

// PreFilter runs PreFilter for a pod, as the scheduling cycle does before
// PostFilter. When it fails, the state is incomplete and Filter rejects every
// node, as in the scheduler.
func (f *Filter) PreFilter(pod *v1.Pod) fwk.CycleState {
	state := framework.NewCycleState()
	_, _, _ = f.RunPreFilterPlugins(context.Background(), state, pod)
	return state
}

// Fits runs the Filter plugins, with the pods nominated to the node, and
// counts the call.
func (f *Filter) Fits(state fwk.CycleState, pod *v1.Pod, nodeInfo fwk.NodeInfo) bool {
	f.calls.Add(1)
	return f.RunFilterPluginsWithNominatedPods(context.Background(), state, pod, nodeInfo).IsSuccess()
}

// Calls is how many times Fits ran.
func (f *Filter) Calls() int64 { return f.calls.Load() }

// Nominate records a pod as nominated to a node (claim).
func (f *Filter) Nominate(tb testing.TB, pod *v1.Pod, nodeName string) {
	tb.Helper()
	info, err := framework.NewPodInfo(pod)
	if err != nil {
		tb.Fatal(err)
	}
	f.nominator.pods[nodeName] = append(f.nominator.pods[nodeName], info)
}

// ResetNominations forgets every nomination.
func (f *Filter) ResetNominations() { f.nominator.pods = map[string][]fwk.PodInfo{} }

// VirtualNode builds the Node a candidate would produce under a name, as the
// plugin does (scheduler/pkg/potentialcapacity/virtualnode.go).
func VirtualNode(name string, c *potentialcapacity.Candidate) *v1.Node {
	nodeLabels := make(map[string]string, len(c.Labels)+1)
	maps.Copy(nodeLabels, c.Labels)
	nodeLabels[v1.LabelHostname] = name
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: nodeLabels, Annotations: map[string]string{sdav1alpha1.AnnotationVirtual: "true"}},
		Spec:       v1.NodeSpec{Taints: slices.Clone(c.Taints)},
		Status: v1.NodeStatus{
			Capacity:    c.Capacity,
			Allocatable: c.Allocatable,
			Conditions:  []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}},
		},
	}
}

// DaemonPods returns the pods the DaemonSets would run on a node, decided by
// the DaemonSet controller's own predicate, sorted by name, as the plugin
// does (scheduler/pkg/potentialcapacity/daemonsets.go).
func DaemonPods(daemonSets []*appsv1.DaemonSet, node *v1.Node) []*v1.Pod {
	var pods []*v1.Pod
	for _, ds := range daemonSets {
		if shouldRun, _ := daemon.NodeShouldRunDaemonPod(klog.Background(), node, ds); !shouldRun {
			continue
		}
		pod := daemon.NewPod(ds, node.Name)
		pod.Name = ds.Name + "-" + node.Name
		pod.UID = k8stypes.UID("virtual-" + ds.Namespace + "-" + ds.Name + "-" + node.Name)
		pods = append(pods, pod)
	}
	slices.SortFunc(pods, func(a, b *v1.Pod) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return pods
}

// NodeInfo wraps a node and the pods on it into what Filter evaluates.
func NodeInfo(node *v1.Node, pods ...*v1.Pod) fwk.NodeInfo {
	info := framework.NewNodeInfo(pods...)
	info.SetNode(node)
	return info
}

// CandidateNodeInfo is the NodeInfo of a candidate's virtual node with its
// DaemonSet pods.
func CandidateNodeInfo(name string, c *potentialcapacity.Candidate, daemonSets []*appsv1.DaemonSet) fwk.NodeInfo {
	node := VirtualNode(name, c)
	return NodeInfo(node, DaemonPods(daemonSets, node)...)
}
