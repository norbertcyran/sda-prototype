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
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	appslisters "k8s.io/client-go/listers/apps/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/events"
	resourcehelper "k8s.io/component-helpers/resource"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/pkg/client/clientset/versioned/fake"
	expandedlisters "example.com/sda-prototype/pkg/client/listers/expanded/v1alpha1"
	sdalisters "example.com/sda-prototype/pkg/client/listers/sda/v1alpha1"
)

// fakeHandle implements the parts of fwk.Handle the plugin uses. Its filter
// checks taints, node selectors and resources, which is enough to exercise the
// plugin's logic; the real Filter plugins run in the e2e scenarios.
type fakeHandle struct {
	fwk.Handle
	nominated map[string][]*v1.Pod
	recorder  events.EventRecorderLogger
	activated []string
}

func (h *fakeHandle) EventRecorder() events.EventRecorderLogger {
	return h.recorder
}

func (h *fakeHandle) Activate(_ klog.Logger, pods map[string]*v1.Pod) {
	for key := range pods {
		h.activated = append(h.activated, key)
	}
}

func (h *fakeHandle) RunFilterPluginsWithNominatedPods(_ context.Context, _ fwk.CycleState, pod *v1.Pod, info fwk.NodeInfo) *fwk.Status {
	node := info.Node()
	for _, taint := range node.Spec.Taints {
		if taint.Effect == v1.TaintEffectNoSchedule && !tolerates(pod, taint) {
			return fwk.NewStatus(fwk.UnschedulableAndUnresolvable, "untolerated taint "+taint.Key)
		}
	}
	for key, value := range pod.Spec.NodeSelector {
		if node.Labels[key] != value {
			return fwk.NewStatus(fwk.UnschedulableAndUnresolvable, "node selector mismatch on "+key)
		}
	}
	used := v1.ResourceList{}
	for _, p := range info.GetPods() {
		addRequests(used, p.GetPod())
	}
	for _, p := range h.nominated[node.Name] {
		addRequests(used, p)
	}
	addRequests(used, pod)
	for name, quantity := range used {
		if available := node.Status.Allocatable[name]; available.Cmp(quantity) < 0 {
			return fwk.NewStatus(fwk.Unschedulable, "insufficient "+string(name))
		}
	}
	return nil
}

func tolerates(pod *v1.Pod, taint v1.Taint) bool {
	for _, t := range pod.Spec.Tolerations {
		if t.Key == taint.Key && (t.Operator == v1.TolerationOpExists || t.Value == taint.Value) && (t.Effect == "" || t.Effect == taint.Effect) {
			return true
		}
	}
	return false
}

func addRequests(total v1.ResourceList, pod *v1.Pod) {
	for name, quantity := range resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{}) {
		sum := total[name]
		sum.Add(quantity)
		total[name] = sum
	}
}

type fixture struct {
	instanceTypes []*expandedv1alpha1.InstanceType
	claims        []*sdav1alpha1.NodeClaim
	nodes         []*v1.Node
	pods          []*v1.Pod
	daemonSets    []*appsv1.DaemonSet
	nominated     map[string][]*v1.Pod
}

func (f fixture) plugin(t *testing.T) (*PotentialCapacity, *fake.Clientset) {
	t.Helper()
	itIndexer := indexerWith(t, f.instanceTypes)
	claimIndexer := indexerWith(t, f.claims)
	nodeIndexer := indexerWith(t, f.nodes)
	podIndexer := indexerWith(t, f.pods)
	dsIndexer := indexerWith(t, f.daemonSets)
	client := fake.NewSimpleClientset()
	return &PotentialCapacity{
		handle:     &fakeHandle{nominated: f.nominated, recorder: events.NewFakeRecorder(100)},
		source:     &expandedSource{instanceTypes: expandedlisters.NewInstanceTypeLister(itIndexer)},
		claims:     sdalisters.NewNodeClaimLister(claimIndexer),
		client:     client,
		nodes:      corelisters.NewNodeLister(nodeIndexer),
		pods:       corelisters.NewPodLister(podIndexer),
		daemonSets: daemonSetOverhead{daemonSets: appslisters.NewDaemonSetLister(dsIndexer)},
		assumed:    newAssumeCache(time.Minute),
	}, client
}

func indexerWith[T runtime.Object](t *testing.T, objects []T) cache.Indexer {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, obj := range objects {
		if err := indexer.Add(obj); err != nil {
			t.Fatal(err)
		}
	}
	return indexer
}

// instanceType returns an expanded InstanceType whose allocatable is capacity
// minus 100m CPU, offered on-demand in zone-a at the given price.
func instanceType(pool, name string, cpus int64, price string, taints ...v1.Taint) *expandedv1alpha1.InstanceType {
	capacity := v1.ResourceList{
		v1.ResourceCPU:    *resource.NewQuantity(cpus, resource.DecimalSI),
		v1.ResourceMemory: resource.MustParse("16Gi"),
		v1.ResourcePods:   resource.MustParse("110"),
	}
	allocatable := capacity.DeepCopy()
	allocatable[v1.ResourceCPU] = *resource.NewMilliQuantity(cpus*1000-100, resource.DecimalSI)
	return &expandedv1alpha1.InstanceType{
		ObjectMeta: metav1.ObjectMeta{Name: pool + "." + name},
		Spec: expandedv1alpha1.InstanceTypeSpec{
			Pool:         pool,
			InstanceType: name,
			Labels:       map[string]string{v1.LabelOSStable: "linux"},
			Taints:       taints,
			Capacity:     capacity,
			Allocatable:  allocatable,
			Offerings:    []expandedv1alpha1.Offering{{Zone: "zone-a", CapacityType: "on-demand", Price: price}},
		},
	}
}

func generalPool() []*expandedv1alpha1.InstanceType {
	return []*expandedv1alpha1.InstanceType{
		instanceType("general", "s-8", 8, "0.4"),
		instanceType("general", "s-2", 2, "0.1"),
		instanceType("general", "s-4", 4, "0.2"),
	}
}

func testPod(name, cpu string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name:      "c",
			Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(cpu)}},
		}}},
	}
}

func claim(name, pool, instanceType string, phase sdav1alpha1.NodeClaimPhase) *sdav1alpha1.NodeClaim {
	return &sdav1alpha1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       sdav1alpha1.NodeClaimSpec{Pool: pool, InstanceType: instanceType, Zone: "zone-a", CapacityType: "on-demand"},
		Status:     sdav1alpha1.NodeClaimStatus{Phase: phase},
	}
}

func readyNode(name string) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     v1.NodeStatus{Conditions: []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}}},
	}
}

func daemonSet(name, cpu string, nodeSelector map[string]string) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system"},
		Spec: appsv1.DaemonSetSpec{Template: v1.PodTemplateSpec{Spec: v1.PodSpec{
			NodeSelector: nodeSelector,
			Tolerations:  []v1.Toleration{{Operator: v1.TolerationOpExists}},
			Containers: []v1.Container{{
				Name:      "c",
				Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(cpu)}},
			}},
		}}},
	}
}

// createdClaims returns the NodeClaims the plugin created through the client.
func createdClaims(client *fake.Clientset) []*sdav1alpha1.NodeClaim {
	var claims []*sdav1alpha1.NodeClaim
	for _, action := range client.Actions() {
		if create, ok := action.(clienttesting.CreateAction); ok && action.GetResource().Resource == "nodeclaims" {
			claims = append(claims, create.GetObject().(*sdav1alpha1.NodeClaim))
		}
	}
	return claims
}

func runPostFilter(t *testing.T, pl *PotentialCapacity, pod *v1.Pod) (string, *fwk.Status) {
	t.Helper()
	result, status := pl.PostFilter(context.Background(), framework.NewCycleState(), pod, nil)
	if status.Code() == fwk.Error {
		t.Fatalf("PostFilter returned an error: %v", status.AsError())
	}
	if status.IsSuccess() {
		t.Fatalf("PostFilter returned Success; it must stay Unschedulable until the node exists")
	}
	if result == nil || result.NominatingInfo == nil {
		return "", status
	}
	if result.NominatingMode != fwk.ModeOverride {
		t.Fatalf("nominating mode = %v, want ModeOverride", result.NominatingMode)
	}
	return result.NominatedNodeName, status
}

func TestPostFilterNewClaim(t *testing.T) {
	batchTaint := v1.Taint{Key: "workload", Value: "batch", Effect: v1.TaintEffectNoSchedule}
	tests := []struct {
		name          string
		fixture       fixture
		pod           *v1.Pod
		wantPool      string
		wantType      string
		wantNoClaim   bool
		tolerateBatch bool
	}{
		{
			name:     "cheapest instance type that fits",
			fixture:  fixture{instanceTypes: generalPool()},
			pod:      testPod("p", "3"),
			wantPool: "general",
			wantType: "s-4",
		},
		{
			name: "cheaper tainted pool is skipped without a toleration",
			fixture: fixture{instanceTypes: append(generalPool(),
				instanceType("batch", "s-4", 4, "0.06", batchTaint))},
			pod:      testPod("p", "3"),
			wantPool: "general",
			wantType: "s-4",
		},
		{
			name: "cheaper tainted pool is used with a toleration",
			fixture: fixture{instanceTypes: append(generalPool(),
				instanceType("batch", "s-4", 4, "0.06", batchTaint))},
			pod:           testPod("p", "3"),
			tolerateBatch: true,
			wantPool:      "batch",
			wantType:      "s-4",
		},
		{
			name: "DaemonSet pods are counted",
			fixture: fixture{
				instanceTypes: generalPool(),
				daemonSets:    []*appsv1.DaemonSet{daemonSet("overhead", "1", nil)},
			},
			pod:      testPod("p", "3"),
			wantPool: "general",
			wantType: "s-8",
		},
		{
			name: "DaemonSets that don't select the node are ignored",
			fixture: fixture{
				instanceTypes: generalPool(),
				daemonSets:    []*appsv1.DaemonSet{daemonSet("gpu-driver", "1", map[string]string{"gpu": "true"})},
			},
			pod:      testPod("p", "3"),
			wantPool: "general",
			wantType: "s-4",
		},
		{
			name:        "nothing fits",
			fixture:     fixture{instanceTypes: generalPool()},
			pod:         testPod("p", "100"),
			wantNoClaim: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pl, client := tc.fixture.plugin(t)
			if tc.tolerateBatch {
				tc.pod.Spec.Tolerations = []v1.Toleration{{Key: "workload", Operator: v1.TolerationOpEqual, Value: "batch", Effect: v1.TaintEffectNoSchedule}}
			}
			nominated, status := runPostFilter(t, pl, tc.pod)
			claims := createdClaims(client)
			if tc.wantNoClaim {
				if len(claims) != 0 || nominated != "" {
					t.Fatalf("got %d claims and nomination %q, want none (status: %v)", len(claims), nominated, status.Message())
				}
				return
			}
			if len(claims) != 1 {
				t.Fatalf("got %d claims, want 1 (status: %v)", len(claims), status.Message())
			}
			got := claims[0]
			if got.Spec.Pool != tc.wantPool || got.Spec.InstanceType != tc.wantType {
				t.Errorf("claim for %s/%s, want %s/%s", got.Spec.Pool, got.Spec.InstanceType, tc.wantPool, tc.wantType)
			}
			if nominated != got.Name {
				t.Errorf("nominated to %q, want the new claim %q", nominated, got.Name)
			}
		})
	}
}

func TestPostFilterExistingClaims(t *testing.T) {
	tests := []struct {
		name          string
		fixture       fixture
		pod           *v1.Pod
		wantNominated string // "new" means a newly created claim
	}{
		{
			name:          "keeps waiting for the claim it's nominated to",
			fixture:       fixture{instanceTypes: generalPool(), claims: []*sdav1alpha1.NodeClaim{claim("nc-a", "general", "s-4", sdav1alpha1.NodeClaimPending)}},
			pod:           nominatedPod(testPod("p", "3"), "nc-a"),
			wantNominated: "nc-a",
		},
		{
			name: "keeps waiting while the node isn't ready",
			fixture: fixture{
				instanceTypes: generalPool(),
				claims:        []*sdav1alpha1.NodeClaim{claim("nc-a", "general", "s-4", sdav1alpha1.NodeClaimProvisioned)},
				nodes:         []*v1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "nc-a"}}},
			},
			pod:           nominatedPod(testPod("p", "3"), "nc-a"),
			wantNominated: "nc-a",
		},
		{
			name: "orders a new node when the nominated node is ready but the pod doesn't fit",
			fixture: fixture{
				instanceTypes: generalPool(),
				claims:        []*sdav1alpha1.NodeClaim{claim("nc-a", "general", "s-4", sdav1alpha1.NodeClaimProvisioned)},
				nodes:         []*v1.Node{readyNode("nc-a")},
			},
			pod:           nominatedPod(testPod("p", "3"), "nc-a"),
			wantNominated: "new",
		},
		{
			name:          "ignores failed claims",
			fixture:       fixture{instanceTypes: generalPool(), claims: []*sdav1alpha1.NodeClaim{claim("nc-a", "general", "s-4", sdav1alpha1.NodeClaimFailed)}},
			pod:           nominatedPod(testPod("p", "3"), "nc-a"),
			wantNominated: "new",
		},
		{
			name: "packs onto an in-flight claim with room",
			fixture: fixture{
				instanceTypes: generalPool(),
				claims:        []*sdav1alpha1.NodeClaim{claim("nc-a", "general", "s-2", "")},
				nominated:     map[string][]*v1.Pod{"nc-a": {testPod("first", "500m")}},
			},
			pod:           testPod("p", "500m"),
			wantNominated: "nc-a",
		},
		{
			name: "orders a new node when in-flight claims are full",
			fixture: fixture{
				instanceTypes: generalPool(),
				claims:        []*sdav1alpha1.NodeClaim{claim("nc-a", "general", "s-2", "")},
				nominated:     map[string][]*v1.Pod{"nc-a": {testPod("first", "1500m")}},
			},
			pod:           testPod("p", "500m"),
			wantNominated: "new",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pl, client := tc.fixture.plugin(t)
			nominated, status := runPostFilter(t, pl, tc.pod)
			claims := createdClaims(client)
			if tc.wantNominated != "new" {
				if nominated != tc.wantNominated || len(claims) != 0 {
					t.Fatalf("nominated to %q with %d new claims, want %q and none (status: %v)", nominated, len(claims), tc.wantNominated, status.Message())
				}
				return
			}
			if len(claims) != 1 || nominated != claims[0].Name {
				t.Fatalf("nominated to %q with %d new claims, want one new claim (status: %v)", nominated, len(claims), status.Message())
			}
		})
	}
}

func TestPostFilterAssumedClaimPreventsDuplicates(t *testing.T) {
	pl, client := fixture{instanceTypes: generalPool()}.plugin(t)

	first, _ := runPostFilter(t, pl, testPod("first", "500m"))
	// The claim informer doesn't have the new claim yet; the assume cache must.
	second, _ := runPostFilter(t, pl, testPod("second", "500m"))

	if claims := createdClaims(client); len(claims) != 1 {
		t.Fatalf("created %d claims, want 1", len(claims))
	}
	if first == "" || second != first {
		t.Errorf("pods nominated to %q and %q, want the same claim", first, second)
	}
}

func TestPostFilterForgottenClaimIsNotReused(t *testing.T) {
	pl, client := fixture{instanceTypes: generalPool()}.plugin(t)

	first, _ := runPostFilter(t, pl, testPod("first", "500m"))
	// The informer saw the claim and then its deletion.
	pl.assumed.forget(first)
	second, _ := runPostFilter(t, pl, nominatedPod(testPod("second", "500m"), first))

	if second == first || len(createdClaims(client)) != 2 {
		t.Errorf("nominated to %q with %d claims created, want a second claim instead of the deleted %q", second, len(createdClaims(client)), first)
	}
}

func TestActivateNominatedPods(t *testing.T) {
	bound := nominatedPod(testPod("bound", "1"), "nc-a")
	bound.Spec.NodeName = "some-node"
	pl, _ := fixture{pods: []*v1.Pod{
		nominatedPod(testPod("waiting", "1"), "nc-a"),
		nominatedPod(testPod("other-claim", "1"), "nc-b"),
		bound,
	}}.plugin(t)

	pl.activateNominatedPods(klog.Background(), "nc-a")

	if got := pl.handle.(*fakeHandle).activated; len(got) != 1 || got[0] != "default/waiting" {
		t.Errorf("activated %v, want [default/waiting]", got)
	}
}

func TestOnClaimNodeReady(t *testing.T) {
	pl, _ := fixture{
		claims: []*sdav1alpha1.NodeClaim{claim("nc-a", "general", "s-4", sdav1alpha1.NodeClaimProvisioned)},
		pods: []*v1.Pod{
			nominatedPod(testPod("waiting", "1"), "nc-a"),
			nominatedPod(testPod("preemptor", "1"), "regular-node"),
		},
	}.plugin(t)

	pl.onClaimNodeReady(klog.Background(), readyNode("regular-node"))
	pl.onClaimNodeReady(klog.Background(), readyNode("nc-a"))

	if got := pl.handle.(*fakeHandle).activated; len(got) != 1 || got[0] != "default/waiting" {
		t.Errorf("activated %v, want only the pod nominated to the claim's node", got)
	}
}

func TestPostFilterRejectsPodsWithResourceClaims(t *testing.T) {
	pl, client := fixture{instanceTypes: generalPool()}.plugin(t)
	pod := testPod("p", "1")
	pod.Spec.ResourceClaims = []v1.PodResourceClaim{{Name: "gpu"}}

	if nominated, _ := runPostFilter(t, pl, pod); nominated != "" || len(createdClaims(client)) != 0 {
		t.Errorf("got nomination %q and %d claims, want none", nominated, len(createdClaims(client)))
	}
}

func TestSortCandidates(t *testing.T) {
	candidates := []*Candidate{
		{Pool: "b", InstanceType: "x", Price: 0.2},
		{Pool: "a", InstanceType: "y", Price: 0.2},
		{Pool: "a", InstanceType: "x", Price: 0.2},
		{Pool: "c", InstanceType: "x", Price: 0.1},
	}
	sortCandidates(candidates)
	var got []string
	for _, c := range candidates {
		got = append(got, c.Pool+"/"+c.InstanceType)
	}
	want := []string{"c/x", "a/x", "a/y", "b/x"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

func TestVirtualNodeLabels(t *testing.T) {
	it := instanceType("general", "s-4", 4, "0.2")
	c, err := candidateFromExpanded(it, it.Spec.Offerings[0])
	if err != nil {
		t.Fatal(err)
	}
	node := newVirtualNode("nc-a", c)
	want := map[string]string{
		v1.LabelOSStable:              "linux",
		v1.LabelInstanceTypeStable:    "s-4",
		v1.LabelTopologyZone:          "zone-a",
		v1.LabelHostname:              "nc-a",
		sdav1alpha1.LabelPool:         "general",
		sdav1alpha1.LabelCapacityType: "on-demand",
	}
	for key, value := range want {
		if node.Labels[key] != value {
			t.Errorf("label %s = %q, want %q", key, node.Labels[key], value)
		}
	}
}

func nominatedPod(pod *v1.Pod, nodeName string) *v1.Pod {
	pod.Status.NominatedNodeName = nodeName
	return pod
}
