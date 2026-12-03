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
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/labels"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/scheduler/pkg/karpentersolver"
)

// maxFilterCalls bounds the Filter calls karpenter-verified spends on a new
// claim for one pod.
const maxFilterCalls = 64

// karpenterPlanner plans pods of the expanded model with Karpenter's solver,
// in one of two modes, on the claims of the store.
type karpenterPlanner struct {
	pl       *PotentialCapacity
	store    *store
	catalog  *karpentersolver.Catalog
	verified bool
	now      func() time.Time

	// Counters for the benchmarks.
	filterCalls    atomic.Int64
	maxFilterHits  atomic.Int64
	createFailures atomic.Int64
}

func newKarpenterPlanner(pl *PotentialCapacity, verified, memo bool) *karpenterPlanner {
	catalog := karpentersolver.NewCatalog()
	catalog.Memo = memo
	return &karpenterPlanner{pl: pl, store: pl.inflight, catalog: catalog, verified: verified, now: time.Now}
}

// watch feeds the catalog from the Offering and DaemonSet informers. The
// catalog is guarded by the store's lock.
func (p *karpenterPlanner) watch(offerings, daemonSets cache.SharedIndexInformer) error {
	upsert := func(obj interface{}) {
		if o, ok := obj.(*expandedv1alpha1.Offering); ok {
			p.store.mu.Lock()
			p.catalog.Upsert(o)
			p.store.mu.Unlock()
		}
	}
	if _, err := offerings.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    upsert,
		UpdateFunc: func(_, obj interface{}) { upsert(obj) },
		DeleteFunc: func(obj interface{}) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			if o, ok := obj.(*expandedv1alpha1.Offering); ok {
				p.store.mu.Lock()
				p.catalog.Delete(o)
				p.store.mu.Unlock()
			}
		},
	}); err != nil {
		return fmt.Errorf("watching Offerings: %w", err)
	}
	setDaemonSets := func(interface{}) {
		list := daemonSets.GetStore().List()
		all := make([]*appsv1.DaemonSet, 0, len(list))
		for _, obj := range list {
			if ds, ok := obj.(*appsv1.DaemonSet); ok {
				all = append(all, ds)
			}
		}
		p.store.mu.Lock()
		p.catalog.SetDaemonSets(all)
		p.store.mu.Unlock()
	}
	if _, err := daemonSets.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    setDaemonSets,
		UpdateFunc: func(_, obj interface{}) { setDaemonSets(obj) },
		DeleteFunc: setDaemonSets,
	}); err != nil {
		return fmt.Errorf("watching DaemonSets: %w", err)
	}
	return nil
}

func (p *karpenterPlanner) plan(ctx context.Context, state fwk.CycleState, pod *v1.Pod) (string, *fwk.Status) {
	logger := klog.FromContext(ctx)
	if !p.verified && karpentersolver.HasPodToPodRules(pod) {
		return "", fwk.NewStatus(fwk.Unschedulable, "pod-to-pod rules need the topology port")
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	p.catalog.Refresh(logger)
	records := p.unlaunched()
	if p.verified {
		return p.planVerified(ctx, state, pod, records)
	}
	return p.planPure(logger, pod, records)
}

// unlaunched returns the store's claims whose node isn't ready in this
// cycle, fewest pods first as in Karpenter. Caller holds the store's lock.
func (p *karpenterPlanner) unlaunched() []*record {
	records := make([]*record, 0, len(p.store.claims))
	for name, r := range p.store.claims {
		if !p.pl.nodeReadyInCycle(name) {
			records = append(records, r)
		}
	}
	slices.SortFunc(records, func(a, b *record) int {
		return cmp.Or(cmp.Compare(len(a.claim.Pods), len(b.claim.Pods)), cmp.Compare(a.claim.Name, b.claim.Name))
	})
	return records
}

// planPure is karpenter-pure: Karpenter's behaviour, without Filter.
func (p *karpenterPlanner) planPure(logger klog.Logger, pod *v1.Pod, records []*record) (string, *fwk.Status) {
	claims := make([]*karpentersolver.Claim, len(records))
	for i, r := range records {
		claims[i] = r.claim
	}
	scheduler := &karpentersolver.Scheduler{Catalog: p.catalog, NewName: p.newName}
	c, created, err := scheduler.Schedule(logger, pod, claims)
	if err != nil {
		return "", fwk.NewStatus(fwk.Unschedulable, "no potential node fits the pod: "+err.Error())
	}
	now := p.now()
	if created {
		p.store.add(c, now)
		logger.V(2).Info("Opened NodeClaim", "pod", klog.KObj(pod), "nodeClaim", c.Name, "pool", c.Pool.Name, "offerings", len(c.Offerings))
		return c.Name, fwk.NewStatus(fwk.Unschedulable, "planned on new NodeClaim "+c.Name)
	}
	p.store.joined(p.store.claims[c.Name], pod, now)
	logger.V(2).Info("Joined NodeClaim", "pod", klog.KObj(pod), "nodeClaim", c.Name, "offerings", len(c.Offerings))
	return c.Name, fwk.NewStatus(fwk.Unschedulable, "planned on NodeClaim "+c.Name)
}

// planVerified is karpenter-verified: every pool, every alternative term,
// and the real Filter plugins on the offering the provider will launch.
func (p *karpenterPlanner) planVerified(ctx context.Context, state fwk.CycleState, pod *v1.Pod, records []*record) (string, *fwk.Status) {
	logger := klog.FromContext(ctx)
	terms := alternatives(pod)
	now := p.now()
	for _, r := range records {
		for _, term := range terms {
			data := karpentersolver.NewPodData(term, true)
			reqs, offerings, err := r.claim.CanAdd(term, data, true)
			if err != nil || len(offerings) == 0 {
				continue
			}
			if !p.verifyJoin(ctx, state, pod, r, offerings[0]) {
				continue
			}
			r.claim.Add(pod, data, reqs, offerings)
			r.verified = offerings[0]
			p.store.joined(r, pod, now)
			logger.V(2).Info("Joined NodeClaim", "pod", klog.KObj(pod), "nodeClaim", r.claim.Name, "state", r.state, "offerings", len(offerings))
			return r.claim.Name, fwk.NewStatus(fwk.Unschedulable, "planned on NodeClaim "+r.claim.Name)
		}
	}

	// A new claim: walk the survivors of every pool and term together,
	// cheapest first, until Filter accepts one.
	scheduler := &karpentersolver.Scheduler{Catalog: p.catalog, NewName: p.newName}
	type option struct {
		karpentersolver.NewClaimOption
		data *karpentersolver.PodData
		next int
	}
	var options []*option
	for _, term := range terms {
		data := karpentersolver.NewPodData(term, true)
		for _, o := range scheduler.NewClaimOptions(term, data, true) {
			if len(o.Offerings) > 0 {
				options = append(options, &option{NewClaimOption: o, data: data})
			}
		}
	}
	rejected := map[string][]*karpentersolver.Offering{} // by pool
	calls := 0
	for calls < maxFilterCalls {
		var best *option
		for _, o := range options {
			if o.next < len(o.Offerings) && (best == nil || lessOffering(o.Offerings[o.next], best.Offerings[best.next])) {
				best = o
			}
		}
		if best == nil {
			break
		}
		offering := best.Offerings[best.next]
		best.next++
		calls++
		if !p.fits(ctx, state, pod, best.Claim.Name, offering) {
			rejected[best.Claim.Pool.Name] = append(rejected[best.Claim.Pool.Name], offering)
			continue
		}
		survivors := trimRejected(best.Offerings, offering, rejected[best.Claim.Pool.Name])
		best.Claim.Add(pod, best.data, best.Requirements, survivors)
		r := p.store.add(best.Claim, now)
		r.verified = offering
		logger.V(2).Info("Opened NodeClaim", "pod", klog.KObj(pod), "nodeClaim", best.Claim.Name, "offering", offering.Name(),
			"offerings", len(survivors), "filterCalls", calls)
		return best.Claim.Name, fwk.NewStatus(fwk.Unschedulable, "planned on new NodeClaim "+best.Claim.Name)
	}
	if calls == maxFilterCalls {
		p.maxFilterHits.Add(1)
	}
	return "", fwk.NewStatus(fwk.Unschedulable, fmt.Sprintf("no potential node fits the pod (%d Filter calls)", calls))
}

// verifyJoin runs Filter for a pod joining a claim, on the offering the
// provider would launch. If that offering is in another zone or capacity type
// than the one the claim's pods were verified on, their own node constraints
// are checked against it too: the cycle state only describes the new pod.
func (p *karpenterPlanner) verifyJoin(ctx context.Context, state fwk.CycleState, pod *v1.Pod, r *record, o *karpentersolver.Offering) bool {
	if !p.fits(ctx, state, pod, r.claim.Name, o) {
		return false
	}
	if v := r.verified; v == nil || (v.Object.Spec.Zone == o.Object.Spec.Zone && v.Object.Spec.CapacityType == o.Object.Spec.CapacityType) {
		return true
	}
	node := newVirtualNode(r.claim.Name, candidateFromOffering(o))
	for _, other := range r.claim.Pods {
		if !podAcceptsNode(other, node) {
			return false
		}
	}
	return true
}

func (p *karpenterPlanner) fits(ctx context.Context, state fwk.CycleState, pod *v1.Pod, nodeName string, o *karpentersolver.Offering) bool {
	p.filterCalls.Add(1)
	return p.pl.fits(ctx, state, pod, nodeName, candidateFromOffering(o))
}

// newName returns a claim name that is free in the store and the API. Pods
// are nominated to it before the NodeClaim exists. Caller holds the store's
// lock.
func (p *karpenterPlanner) newName() string {
	for {
		name := claimNamePrefix + utilrand.String(8)
		if _, ok := p.store.claims[name]; ok {
			continue
		}
		if _, err := p.pl.claims.Get(name); err == nil {
			continue
		}
		return name
	}
}

// candidateFromOffering builds the scan's Candidate, which the virtual node is made
// from, for an Offering.
func candidateFromOffering(o *karpentersolver.Offering) *Candidate {
	spec := &o.Object.Spec
	templateLabels := poolLabels(spec.Pool, spec.Template.Labels)
	nodeLabels := make(map[string]string, len(spec.Labels)+len(templateLabels)+3)
	maps.Copy(nodeLabels, spec.Labels)
	maps.Copy(nodeLabels, templateLabels)
	nodeLabels[v1.LabelInstanceTypeStable] = spec.InstanceType
	nodeLabels[v1.LabelTopologyZone] = spec.Zone
	nodeLabels[sdav1alpha1.LabelCapacityType] = spec.CapacityType
	return &Candidate{
		Pool:           spec.Pool,
		InstanceType:   spec.InstanceType,
		Zone:           spec.Zone,
		CapacityType:   spec.CapacityType,
		Labels:         nodeLabels,
		TemplateLabels: templateLabels,
		Taints:         slices.Clone(spec.Template.Taints),
		Capacity:       spec.Capacity,
		Allocatable:    o.Allocatable,
		Price:          o.Price,
	}
}

// lessOffering orders offerings across pools: cheapest first, then by pool,
// instance type, zone and capacity type, as the provider does within a pool.
func lessOffering(a, b *karpentersolver.Offering) bool {
	as, bs := &a.Object.Spec, &b.Object.Spec
	return cmp.Or(cmp.Compare(a.Price, b.Price), cmp.Compare(as.Pool, bs.Pool), cmp.Compare(as.InstanceType, bs.InstanceType),
		cmp.Compare(as.Zone, bs.Zone), cmp.Compare(as.CapacityType, bs.CapacityType)) < 0
}

// trimRejected keeps the survivors a written claim may name after Filter
// rejected some cheaper offerings of the pool and accepted winner. For each
// rejected offering, the first of zone, capacity type and instance type in
// which it differs from the winner is excluded, so that the requirements
// built from the survivors can't name a rejected offering.
func trimRejected(survivors []*karpentersolver.Offering, winner *karpentersolver.Offering, rejected []*karpentersolver.Offering) []*karpentersolver.Offering {
	zones, capacityTypes, types := sets.New[string](), sets.New[string](), sets.New[string]()
	w := &winner.Object.Spec
	for _, r := range rejected {
		switch rs := &r.Object.Spec; {
		case rs.Zone != w.Zone:
			zones.Insert(rs.Zone)
		case rs.CapacityType != w.CapacityType:
			capacityTypes.Insert(rs.CapacityType)
		case rs.InstanceType != w.InstanceType:
			types.Insert(rs.InstanceType)
		}
	}
	kept := make([]*karpentersolver.Offering, 0, len(survivors))
	for _, o := range survivors {
		s := &o.Object.Spec
		if !zones.Has(s.Zone) && !capacityTypes.Has(s.CapacityType) && !types.Has(s.InstanceType) {
			kept = append(kept, o)
		}
	}
	return kept
}

// alternatives returns the pod once per required node affinity term, each
// copy with that term only, or the pod itself when it has at most one.
func alternatives(pod *v1.Pod) []*v1.Pod {
	required := requiredNodeAffinity(pod)
	if required == nil || len(required.NodeSelectorTerms) <= 1 {
		return []*v1.Pod{pod}
	}
	pods := make([]*v1.Pod, 0, len(required.NodeSelectorTerms))
	for _, term := range required.NodeSelectorTerms {
		copied := pod.DeepCopy()
		copied.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms = []v1.NodeSelectorTerm{term}
		pods = append(pods, copied)
	}
	return pods
}

// podAcceptsNode checks a pod's own node constraints against a node: node
// selector, required node affinity and NoSchedule/NoExecute taints.
func podAcceptsNode(pod *v1.Pod, node *v1.Node) bool {
	if ok, _ := nodeaffinity.GetRequiredNodeAffinity(pod).Match(node); !ok {
		return false
	}
	_, untolerated := corev1helpers.FindMatchingUntoleratedTaint(klog.Background(), node.Spec.Taints, pod.Spec.Tolerations, func(t *v1.Taint) bool {
		return t.Effect == v1.TaintEffectNoSchedule || t.Effect == v1.TaintEffectNoExecute
	}, false)
	return !untolerated
}

// onClaimUpdate follows a written claim: its object, the offering the
// provider resolved, and late joins. It returns pods to activate.
func (p *karpenterPlanner) onClaimUpdate(logger klog.Logger, claim *sdav1alpha1.NodeClaim) []*v1.Pod {
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	r, ok := p.store.claims[claim.Name]
	if !ok || r.state == stateHeld {
		return nil
	}
	if claim.Status.Phase == sdav1alpha1.NodeClaimFailed || claim.DeletionTimestamp != nil {
		return p.store.drop(claim.Name)
	}
	r.observe(claim)
	p.pinResolved(r, claim)

	// Late joins: pods joined after the provider launched the node for an
	// older generation, and the node has no room for them. Release them,
	// newest first, until it has, and lower the requests.
	if !r.launched() || claim.Status.ObservedGeneration >= claim.Generation || len(claim.Status.Allocatable) == 0 {
		return nil
	}
	var released []*v1.Pod
	for len(r.claim.Pods) > 0 && !resourcesCover(claim.Status.Allocatable, r.claim.NodeClaimSpec(p.verified).Resources.Requests) {
		pod := r.claim.Pods[len(r.claim.Pods)-1]
		p.store.releasePod(pod.UID, p.now())
		released = append(released, pod)
	}
	if len(released) > 0 {
		r.forceDown = true
		logger.V(2).Info("Released pods that joined after launch and don't fit", "nodeClaim", claim.Name, "pods", len(released))
	}
	return released
}

// pinResolved narrows a claim the provider resolved to that offering, with
// the allocatable the provider guarantees. Caller holds the store's lock.
func (p *karpenterPlanner) pinResolved(r *record, claim *sdav1alpha1.NodeClaim) {
	res := claim.Status.Resolved
	if res == nil {
		return
	}
	o := p.resolvedOffering(r, claim.Spec.Pool, res)
	if o == nil {
		return
	}
	resolved := *o
	if len(claim.Status.Allocatable) > 0 {
		resolved.Allocatable = claim.Status.Allocatable
	}
	if len(r.claim.Offerings) == 1 && r.claim.Offerings[0].Name() == o.Name() &&
		equality.Semantic.DeepEqual(r.claim.Offerings[0].Allocatable, resolved.Allocatable) {
		return
	}
	r.claim.Offerings = []*karpentersolver.Offering{&resolved}
}

// resolvedOffering finds the offering a claim resolved to, by its instance
// type, zone and capacity type: in the claim's own pool, whose DaemonSet
// groups its offerings index, or else in the catalog's current one. Offerings
// are matched by their fields, not their names, which carry no meaning.
// Caller holds the store's lock.
func (p *karpenterPlanner) resolvedOffering(r *record, pool string, res *sdav1alpha1.ResolvedOffering) *karpentersolver.Offering {
	find := func(offerings []*karpentersolver.Offering) *karpentersolver.Offering {
		for _, o := range offerings {
			if s := &o.Object.Spec; s.InstanceType == res.InstanceType && s.Zone == res.Zone && s.CapacityType == res.CapacityType {
				return o
			}
		}
		return nil
	}
	if o := find(r.claim.Pool.Offerings); o != nil {
		return o
	}
	if current := p.catalog.Pool(pool); current != nil {
		return find(current.Offerings)
	}
	return nil
}

// restore rebuilds written claims after a restart from the NodeClaim lister
// and the pods nominated to them. Held claims are lost; their pods find no
// claim under their nomination and plan again.
func (p *karpenterPlanner) restore(logger klog.Logger) {
	claims, err := p.pl.claims.List(labels.Everything())
	if err != nil {
		logger.Error(err, "Listing NodeClaims failed; not restoring claims")
		return
	}
	pods, err := p.pl.pods.List(labels.Everything())
	if err != nil {
		logger.Error(err, "Listing pods failed; not restoring claims")
		return
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	p.catalog.Refresh(logger)
	now := p.now()
	for _, claim := range claims {
		if claim.DeletionTimestamp != nil || claim.Status.Phase == sdav1alpha1.NodeClaimFailed || claim.Status.Phase == sdav1alpha1.NodeClaimReady {
			continue
		}
		pool := p.catalog.Pool(claim.Spec.Pool)
		if pool == nil {
			continue
		}
		c := karpentersolver.NewClaim(claim.Name, pool, p.catalog.WellKnown)
		selector, err := sdav1alpha1.RequirementsSelector(claim.Spec.Requirements)
		if err != nil {
			continue
		}
		c.Offerings = slices.DeleteFunc(slices.Clone(c.Offerings), func(o *karpentersolver.Offering) bool {
			return !selector.Matches(labels.Set(candidateFromOffering(o).Labels)) || !resourcesCover(o.Allocatable, claim.Spec.Resources.Requests)
		})
		for _, pod := range pods {
			if pod.Spec.NodeName == "" && pod.Status.NominatedNodeName == claim.Name {
				c.Add(pod, karpentersolver.NewPodData(pod, p.verified), c.Requirements, c.Offerings)
			}
		}
		c.Frozen = true
		r := p.store.add(c, now)
		r.state, r.object, r.writtenRequests = stateWritten, claim, claim.Spec.Resources.Requests
		p.pinResolved(r, claim)
	}
	logger.V(2).Info("Restored claims", "count", len(p.store.claims))
}

// resourcesCover reports whether allocatable has at least the requested
// amount of every resource.
func resourcesCover(allocatable, requests v1.ResourceList) bool {
	for name, request := range requests {
		if available, ok := allocatable[name]; request.Sign() > 0 && (!ok || available.Cmp(request) < 0) {
			return false
		}
	}
	return true
}
