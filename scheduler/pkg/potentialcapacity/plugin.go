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

// Package potentialcapacity implements the PotentialCapacity scheduler plugin
// for scheduler-driven autoscaling.
package potentialcapacity

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	resourcehelper "k8s.io/component-helpers/resource"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/pkg/client/clientset/versioned"
	sdainformers "example.com/sda-prototype/pkg/client/informers/externalversions"
	sdalisters "example.com/sda-prototype/pkg/client/listers/sda/v1alpha1"
)

const (
	// Name is the plugin name used in the scheduler configuration.
	Name = "PotentialCapacity"

	// ModelExpanded selects the expanded capacity model: one Offering per
	// (pool, instance type, zone, capacity type), searched with Karpenter's
	// solver.
	ModelExpanded = "expanded"

	// ModelFactorized selects the factorized capacity model: a catalog of
	// InstanceTypes shared by all pools, and CapacityPools that own the
	// allocatable of their instance types.
	ModelFactorized = "factorized"

	claimNamePrefix = "nc-"

	// assumeTTL bounds how long a created claim counts without the informer
	// having it.
	assumeTTL = time.Minute

	// cacheSyncTimeout bounds startup, so missing CRDs fail fast instead of
	// hanging the scheduler.
	cacheSyncTimeout = 30 * time.Second
)

// Solvers of the expanded model.
const (
	// SolverKarpenterVerified runs Karpenter's solver over every pool and
	// confirms each choice with the real Filter plugins.
	SolverKarpenterVerified = "karpenter-verified"
	// SolverKarpenterPure runs Karpenter's solver as Karpenter does: first
	// pool in name order, first required term, no Filter.
	SolverKarpenterPure = "karpenter-pure"
)

// Args are the plugin arguments in the scheduler configuration.
type Args struct {
	// CapacityModel selects the representation of potential capacity:
	// expanded or factorized. Default: expanded.
	CapacityModel string `json:"capacityModel,omitempty"`
	// Solver selects the expanded model's solver: karpenter-verified or
	// karpenter-pure. Default: karpenter-verified.
	Solver string `json:"solver,omitempty"`
	// PreEnqueueGate keeps pods waiting for a claim's node out of the active
	// queue until the node is ready. Default: true. Applies to both models.
	PreEnqueueGate *bool `json:"preEnqueueGate,omitempty"`
	// HoldIdle: a held claim is written once no pod joined it for this long.
	// Default: 150ms. Expanded model only.
	HoldIdle metav1.Duration `json:"holdIdle,omitempty"`
	// HoldMax: a held claim is written at the latest this long after it was
	// opened. Default: 1.5s. Both zero: claims are written at once.
	HoldMax metav1.Duration `json:"holdMax,omitempty"`
	// Memo runs the solver's label test once per distinct label set within a
	// check instead of once per offering. Default: false.
	Memo bool `json:"memo,omitempty"`
}

func defaultArgs() Args {
	return Args{
		CapacityModel: ModelExpanded,
		Solver:        SolverKarpenterVerified,
		HoldIdle:      metav1.Duration{Duration: 150 * time.Millisecond},
		HoldMax:       metav1.Duration{Duration: 1500 * time.Millisecond},
	}
}

// gate reports whether the PreEnqueue gate is on.
func (a *Args) gate() bool {
	return a.PreEnqueueGate == nil || *a.PreEnqueueGate
}

// PotentialCapacity is a PostFilter and PreEnqueue plugin. When a pod fits no
// existing node and preemption didn't help, it plans the pod on a claim for a
// node that doesn't exist yet: an unwritten or in-flight one with room, or a
// new one. The pod binds once the provider creates the node, which has the
// claim's name; until then the PreEnqueue gate keeps it out of the queue.
type PotentialCapacity struct {
	handle     fwk.Handle
	args       Args
	planner    planner
	inflight   *store
	source     CandidateSource // factorized model only
	claims     sdalisters.NodeClaimLister
	client     versioned.Interface
	pods       corelisters.PodLister
	nodes      corelisters.NodeLister
	daemonSets daemonSetOverhead
	assumed    *assumeCache
	// karpenter is the expanded model's planner; nil under factorized.
	karpenter *karpenterPlanner
}

var (
	_ fwk.PostFilterPlugin  = &PotentialCapacity{}
	_ fwk.PreEnqueuePlugin  = &PotentialCapacity{}
	_ fwk.EnqueueExtensions = &PotentialCapacity{}
)

// Name returns the plugin name.
func (pl *PotentialCapacity) Name() string {
	return Name
}

// New creates the plugin. Register it with app.WithPlugin(Name, New).
func New(ctx context.Context, obj runtime.Object, h fwk.Handle) (fwk.Plugin, error) {
	args := defaultArgs()
	if err := frameworkruntime.DecodeInto(obj, &args); err != nil {
		return nil, fmt.Errorf("decoding %s args: %w", Name, err)
	}
	// The scheduler's config asks for protobuf, which custom resources don't support.
	config := rest.CopyConfig(h.KubeConfig())
	config.ContentType = runtime.ContentTypeJSON
	config.AcceptContentTypes = runtime.ContentTypeJSON
	client, err := versioned.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("creating client: %w", err)
	}
	factory := sdainformers.NewSharedInformerFactoryWithOptions(client, 0, sdainformers.WithTransform(dropManagedFields))
	claimInformer := factory.Sda().V1alpha1().NodeClaims()
	logger := klog.FromContext(ctx)

	pl := &PotentialCapacity{
		handle:     h,
		args:       args,
		inflight:   newStore(),
		claims:     claimInformer.Lister(),
		client:     client,
		pods:       h.SharedInformerFactory().Core().V1().Pods().Lister(),
		nodes:      h.SharedInformerFactory().Core().V1().Nodes().Lister(),
		daemonSets: daemonSetOverhead{daemonSets: h.SharedInformerFactory().Apps().V1().DaemonSets().Lister()},
		assumed:    newAssumeCache(assumeTTL),
	}
	switch args.CapacityModel {
	case ModelExpanded:
		if args.Solver != SolverKarpenterVerified && args.Solver != SolverKarpenterPure {
			return nil, fmt.Errorf("unknown solver %q, supported: %q, %q", args.Solver, SolverKarpenterVerified, SolverKarpenterPure)
		}
		pl.karpenter = newKarpenterPlanner(pl, args.Solver == SolverKarpenterVerified, args.Memo)
		pl.planner = pl.karpenter
		if err := pl.karpenter.watch(factory.Expanded().V1alpha1().Offerings().Informer(), h.SharedInformerFactory().Apps().V1().DaemonSets().Informer()); err != nil {
			return nil, err
		}
	case ModelFactorized:
		informers := factory.Factorized().V1alpha1()
		pl.source = &factorizedSource{
			instanceTypes: informers.InstanceTypes().Lister(),
			pools:         informers.CapacityPools().Lister(),
		}
		pl.planner = &scanPlanner{pl: pl}
	default:
		return nil, fmt.Errorf("unknown capacityModel %q, supported: %q, %q", args.CapacityModel, ModelExpanded, ModelFactorized)
	}

	if _, err := claimInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if claim, ok := obj.(*sdav1alpha1.NodeClaim); ok {
				pl.assumed.forget(claim.Name)
				pl.onClaimUpdate(logger, claim)
			}
		},
		UpdateFunc: func(_, obj interface{}) {
			if claim, ok := obj.(*sdav1alpha1.NodeClaim); ok {
				pl.onClaimUpdate(logger, claim)
				if claim.Status.Phase == sdav1alpha1.NodeClaimFailed {
					pl.activateNominatedPods(logger, claim.Name)
				}
			}
		},
		DeleteFunc: func(obj interface{}) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			if claim, ok := obj.(*sdav1alpha1.NodeClaim); ok {
				pl.assumed.forget(claim.Name)
				// The store's pods may not carry the nomination yet.
				pl.activate(logger, pl.dropClaim(claim.Name))
				pl.activateNominatedPods(logger, claim.Name)
			}
		},
	}); err != nil {
		return nil, fmt.Errorf("watching NodeClaims: %w", err)
	}
	if _, err := h.SharedInformerFactory().Core().V1().Nodes().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if node, ok := obj.(*v1.Node); ok && nodeReady(node) {
				pl.onClaimNodeReady(logger, node)
			}
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldNode, oldOK := oldObj.(*v1.Node)
			newNode, newOK := newObj.(*v1.Node)
			if oldOK && newOK && !nodeReady(oldNode) && nodeReady(newNode) {
				pl.onClaimNodeReady(logger, newNode)
			}
		},
	}); err != nil {
		return nil, fmt.Errorf("watching nodes: %w", err)
	}
	if _, err := h.SharedInformerFactory().Core().V1().Pods().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(_, obj interface{}) {
			if pod, ok := obj.(*v1.Pod); ok && pod.Spec.NodeName != "" {
				pl.onPodGone(pod)
			}
		},
		DeleteFunc: func(obj interface{}) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			if pod, ok := obj.(*v1.Pod); ok {
				pl.onPodGone(pod)
			}
		},
	}); err != nil {
		return nil, fmt.Errorf("watching pods: %w", err)
	}

	// The scheduler starts its own informer factory, but not ours.
	factory.Start(ctx.Done())
	syncCtx, cancel := context.WithTimeout(ctx, cacheSyncTimeout)
	defer cancel()
	for informerType, synced := range factory.WaitForCacheSync(syncCtx.Done()) {
		if !synced {
			return nil, fmt.Errorf("%v informer didn't sync within %v; are the CRDs installed?", informerType, cacheSyncTimeout)
		}
	}
	if pl.karpenter != nil {
		pl.karpenter.restore(logger)
		go pl.karpenter.runCreator(ctx)
	}
	return pl, nil
}

// onClaimUpdate passes a NodeClaim's update to the planner's store.
func (pl *PotentialCapacity) onClaimUpdate(logger klog.Logger, claim *sdav1alpha1.NodeClaim) {
	if pl.karpenter == nil {
		return
	}
	if released := pl.karpenter.onClaimUpdate(logger, claim); len(released) > 0 {
		pl.activate(logger, released)
	}
}

// dropClaim forgets a deleted claim and returns its pods, to be activated.
func (pl *PotentialCapacity) dropClaim(name string) []*v1.Pod {
	pl.inflight.mu.Lock()
	defer pl.inflight.mu.Unlock()
	return pl.inflight.drop(name)
}

// onPodGone removes a pod that was deleted or bound from its claim.
func (pl *PotentialCapacity) onPodGone(pod *v1.Pod) {
	if pl.inflight.claimName(pod.UID) == "" {
		return
	}
	pl.inflight.mu.Lock()
	defer pl.inflight.mu.Unlock()
	pl.inflight.releasePod(pod.UID, time.Now())
}

// activate moves pods to the active queue. Never call it with the store's
// lock held.
func (pl *PotentialCapacity) activate(logger klog.Logger, pods []*v1.Pod) {
	toActivate := make(map[string]*v1.Pod, len(pods))
	for _, pod := range pods {
		toActivate[pod.Namespace+"/"+pod.Name] = pod
	}
	if len(toActivate) > 0 {
		pl.handle.Activate(logger, toActivate)
	}
}

// dropManagedFields keeps managedFields out of the informer cache. They're
// about half of each capacity object, and the plugin never reads them.
// kube-scheduler drops them from its pod cache for the same reason.
func dropManagedFields(obj interface{}) (interface{}, error) {
	if accessor, err := meta.Accessor(obj); err == nil {
		accessor.SetManagedFields(nil)
	}
	return obj, nil
}

// PostFilter runs after the pod failed to fit any existing node.
func (pl *PotentialCapacity) PostFilter(ctx context.Context, state fwk.CycleState, pod *v1.Pod, _ fwk.NodeToStatusReader) (*fwk.PostFilterResult, *fwk.Status) {
	if pod.Spec.NodeName != "" {
		// A bound pod with a deferred resize is scheduled only to preempt pods
		// on its own node; a new node can't help it.
		return nil, fwk.NewStatus(fwk.Unschedulable, "bound pods don't use potential capacity")
	}
	if len(pod.Spec.ResourceClaims) > 0 {
		return nil, fwk.NewStatus(fwk.Unschedulable, "pods with resource claims aren't supported on potential capacity yet")
	}
	if pinnedToNodes(pod) {
		return nil, fwk.NewStatus(fwk.Unschedulable, "pods pinned to nodes by name don't get new capacity")
	}

	// A pod planned on a claim whose node isn't ready yet keeps waiting for
	// it. The nomination has to be returned again because DefaultPreemption,
	// which runs first, clears it. If the node is ready and the pod is here
	// anyway, Filter rejected the real node (e.g. it came up smaller than
	// promised): the pod leaves the claim and plans again.
	name, known, err := pl.claimOf(pod)
	if err != nil {
		return nil, fwk.AsStatus(err)
	}
	if known {
		if !pl.nodeReadyInCycle(name) {
			return nominate(name), fwk.NewStatus(fwk.Unschedulable, fmt.Sprintf("waiting for NodeClaim %s", name))
		}
		pl.inflight.mu.Lock()
		pl.inflight.releasePod(pod.UID, time.Now())
		pl.inflight.mu.Unlock()
	}

	name, status := pl.planner.plan(ctx, state, pod)
	if name == "" {
		return nil, status
	}
	return nominate(name), status
}

// claimOf returns the claim a pod is planned on, if it may still produce a
// node: the store's claim for the pod, or else the claim the pod is nominated
// to.
func (pl *PotentialCapacity) claimOf(pod *v1.Pod) (name string, known bool, err error) {
	pl.inflight.mu.Lock()
	name, r := pl.inflight.claimOf(pod.UID)
	pl.inflight.mu.Unlock()
	if r != nil {
		return name, true, nil
	}
	name = pod.Status.NominatedNodeName
	if name == "" {
		return "", false, nil
	}
	claims, err := pl.liveClaims()
	if err != nil {
		return "", false, err
	}
	return name, containsClaim(claims, name), nil
}

// claimOffering returns the instance type, zone and capacity type of a claim:
// what the provider resolved, or else what the requirements pin. The
// scheduler pins all three when it creates a claim; ok is false for a claim
// that leaves a choice to the provider and wasn't resolved yet.
func claimOffering(claim *sdav1alpha1.NodeClaim) (instanceType, zone, capacityType string, ok bool) {
	if r := claim.Status.Resolved; r != nil && r.InstanceType != "" && r.Zone != "" && r.CapacityType != "" {
		return r.InstanceType, r.Zone, r.CapacityType, true
	}
	instanceType, okType := sdav1alpha1.SingleValue(claim.Spec.Requirements, v1.LabelInstanceTypeStable)
	zone, okZone := sdav1alpha1.SingleValue(claim.Spec.Requirements, v1.LabelTopologyZone)
	capacityType, okCapacity := sdav1alpha1.SingleValue(claim.Spec.Requirements, sdav1alpha1.LabelCapacityType)
	return instanceType, zone, capacityType, okType && okZone && okCapacity
}

// fits runs the Filter plugins against the virtual node a candidate would
// produce under the given name.
func (pl *PotentialCapacity) fits(ctx context.Context, state fwk.CycleState, pod *v1.Pod, nodeName string, c *Candidate) bool {
	logger := klog.FromContext(ctx)
	node := newVirtualNode(nodeName, c)
	daemonSetPods, err := pl.daemonSets.podsFor(logger, node)
	if err != nil {
		logger.Error(err, "Listing DaemonSets failed", "node", nodeName)
		return false
	}
	status := pl.handle.RunFilterPluginsWithNominatedPods(ctx, state, pod, newVirtualNodeInfo(node, daemonSetPods))
	switch {
	case status.IsSuccess():
		return true
	case status.IsRejected():
		logger.V(5).Info("Potential node doesn't fit the pod", "pod", klog.KObj(pod), "node", nodeName, "candidate", c.String(), "reasons", status.Reasons())
	default:
		// Usually PreFilter rejected the pod, so the cycle state is incomplete
		// and no node can fit it; don't order capacity for it.
		logger.V(2).Info("Filter error on potential node", "pod", klog.KObj(pod), "node", nodeName, "err", status.AsError())
	}
	return false
}

// liveClaims returns the claims that may still produce a node, oldest first.
func (pl *PotentialCapacity) liveClaims() ([]*sdav1alpha1.NodeClaim, error) {
	claims, err := pl.assumed.list(pl.claims)
	if err != nil {
		return nil, err
	}
	claims = slices.DeleteFunc(claims, func(claim *sdav1alpha1.NodeClaim) bool {
		return claim.DeletionTimestamp != nil || claim.Status.Phase == sdav1alpha1.NodeClaimFailed
	})
	slices.SortFunc(claims, func(a, b *sdav1alpha1.NodeClaim) int {
		return cmp.Or(a.CreationTimestamp.Time.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Name, b.Name))
	})
	return claims, nil
}

// createClaim orders the candidate's node for the pod. The claim pins the
// candidate's instance type, zone and capacity type, and asks for room for
// the pod and the DaemonSet pods that will run next to it.
func (pl *PotentialCapacity) createClaim(ctx context.Context, pod *v1.Pod, c *Candidate) (*sdav1alpha1.NodeClaim, error) {
	daemonSetPods, err := pl.daemonSets.podsFor(klog.FromContext(ctx), newVirtualNode(virtualNodeName(c), c))
	if err != nil {
		return nil, fmt.Errorf("listing DaemonSets: %w", err)
	}
	spec := sdav1alpha1.NodeClaimSpec{
		Pool:      c.Pool,
		Resources: sdav1alpha1.NodeClaimResources{Requests: claimRequests(append([]*v1.Pod{pod}, daemonSetPods...))},
		Requirements: []v1.NodeSelectorRequirement{
			{Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: []string{c.InstanceType}},
			{Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpIn, Values: []string{c.Zone}},
			{Key: sdav1alpha1.LabelCapacityType, Operator: v1.NodeSelectorOpIn, Values: []string{c.CapacityType}},
		},
		Labels: c.TemplateLabels,
		Taints: c.Taints,
	}
	for range 3 {
		claim := &sdav1alpha1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:        claimNamePrefix + utilrand.String(8),
				Labels:      map[string]string{sdav1alpha1.LabelPool: c.Pool},
				Annotations: map[string]string{sdav1alpha1.AnnotationFirstPod: pod.Namespace + "/" + pod.Name},
			},
			Spec: *spec.DeepCopy(),
		}
		var created *sdav1alpha1.NodeClaim
		created, err = pl.client.SdaV1alpha1().NodeClaims().Create(ctx, claim, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			continue // Name collision; try another name.
		}
		if err != nil {
			return nil, err
		}
		pl.assumed.add(created)
		return created, nil
	}
	return nil, err
}

// claimRequests sums the requests of the pods planned on a node, counting
// each pod against the node's pod capacity too.
func claimRequests(pods []*v1.Pod) v1.ResourceList {
	total := v1.ResourceList{v1.ResourcePods: *resource.NewQuantity(int64(len(pods)), resource.DecimalSI)}
	for _, pod := range pods {
		for name, quantity := range resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{}) {
			sum := total[name]
			sum.Add(quantity)
			total[name] = sum
		}
	}
	return total
}

// activateNominatedPods moves the pods nominated to a claim back to the active
// queue, so they're rescheduled right away instead of waiting for an unrelated
// cluster event: when the claim won't produce a node, and when its node is
// ready.
func (pl *PotentialCapacity) activateNominatedPods(logger klog.Logger, claimName string) {
	pods, err := pl.pods.List(labels.Everything())
	if err != nil {
		logger.Error(err, "Listing pods failed", "nodeClaim", claimName)
		return
	}
	toActivate := map[string]*v1.Pod{}
	for _, pod := range pods {
		if pod.Spec.NodeName == "" && pod.Status.NominatedNodeName == claimName {
			toActivate[pod.Namespace+"/"+pod.Name] = pod
		}
	}
	if len(toActivate) == 0 {
		return
	}
	logger.V(2).Info("Activating pods nominated to a NodeClaim", "nodeClaim", claimName, "pods", len(toActivate))
	pl.handle.Activate(logger, toActivate)
}

// nodeReadyInCycle reports whether a node is ready as this scheduling cycle
// sees it: in the cycle's snapshot. Until then, pods nominated to its claim
// keep waiting instead of ordering another node. The node informer can be
// ahead of the snapshot: when a claim's node turns ready, the pods activated
// for it may be scheduled against a snapshot in which it isn't yet, and
// Filter rejects it. Judging the node by the informer would then order a
// duplicate.
func (pl *PotentialCapacity) nodeReadyInCycle(name string) bool {
	nodeInfo, err := pl.handle.SnapshotSharedLister().NodeInfos().Get(name)
	return err == nil && nodeInfo.Node() != nil && nodeReady(nodeInfo.Node())
}

// onClaimNodeReady activates the pods nominated to a claim as soon as its node
// is ready. Queueing hints alone don't always requeue them: when the node
// arrives smaller than advertised, NodeResourcesFit's hint skips the pod, which
// would then wait for an unrelated event before ordering a replacement.
func (pl *PotentialCapacity) onClaimNodeReady(logger klog.Logger, node *v1.Node) {
	if _, err := pl.claims.Get(node.Name); err != nil {
		return // Not a claim's node.
	}
	// The node is real now; regular filtering takes over from the store.
	pl.inflight.mu.Lock()
	pods := pl.inflight.drop(node.Name)
	pl.inflight.mu.Unlock()
	pl.activate(logger, pods)
	pl.activateNominatedPods(logger, node.Name)
}

func nodeReady(node *v1.Node) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == v1.TaintNodeNotReady || taint.Key == v1.TaintNodeUnreachable {
			return false
		}
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == v1.NodeReady {
			return condition.Status == v1.ConditionTrue
		}
	}
	return false
}

func containsClaim(claims []*sdav1alpha1.NodeClaim, name string) bool {
	return slices.ContainsFunc(claims, func(claim *sdav1alpha1.NodeClaim) bool { return claim.Name == name })
}

// pinnedToNodes reports whether the pod may only run on nodes it names: its
// node selector sets the hostname, or every required node affinity term
// requires a hostname or node name from a list. New nodes are named by the
// provider, so new capacity can't help such a pod, e.g. one pinned to a node
// that's gone or full. Karpenter ignores pods that select on the hostname, and
// Cluster Autoscaler's template nodes never match them.
func pinnedToNodes(pod *v1.Pod) bool {
	if _, ok := pod.Spec.NodeSelector[v1.LabelHostname]; ok {
		return true
	}
	required := requiredNodeAffinity(pod)
	if required == nil || len(required.NodeSelectorTerms) == 0 {
		return false
	}
	namesNodes := func(key string) func(v1.NodeSelectorRequirement) bool {
		return func(r v1.NodeSelectorRequirement) bool { return r.Key == key && r.Operator == v1.NodeSelectorOpIn }
	}
	for _, term := range required.NodeSelectorTerms {
		// Terms are ORed: one that doesn't name nodes allows new ones.
		if !slices.ContainsFunc(term.MatchExpressions, namesNodes(v1.LabelHostname)) &&
			!slices.ContainsFunc(term.MatchFields, namesNodes(metav1.ObjectNameField)) {
			return false
		}
	}
	return true
}

func requiredNodeAffinity(pod *v1.Pod) *v1.NodeSelector {
	if affinity := pod.Spec.Affinity; affinity != nil && affinity.NodeAffinity != nil {
		return affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	}
	return nil
}

func nominate(nodeName string) *fwk.PostFilterResult {
	return &fwk.PostFilterResult{NominatingInfo: &fwk.NominatingInfo{
		NominatedNodeName: nodeName,
		NominatingMode:    fwk.ModeOverride,
	}}
}

// virtualNodeName names the virtual node of a candidate for a new claim. The
// name is only used in memory and in logs.
func virtualNodeName(c *Candidate) string {
	return fmt.Sprintf("potential-%s-%s-%s-%s", c.Pool, c.InstanceType, c.Zone, c.CapacityType)
}

// fitsAllocatable reports whether every resource the pod requests exists on the
// node in at least that amount, ignoring other pods.
func fitsAllocatable(requests, allocatable v1.ResourceList) bool {
	for name, request := range requests {
		if request.IsZero() {
			continue
		}
		available, ok := allocatable[name]
		if !ok || available.Cmp(request) < 0 {
			return false
		}
	}
	return true
}
