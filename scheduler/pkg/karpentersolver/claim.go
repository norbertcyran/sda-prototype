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

// Adapted from sigs.k8s.io/karpenter v1.14.1 pkg/controllers/provisioning/scheduling/nodeclaim.go; see doc.go for what changed.

package karpentersolver

import (
	"fmt"
	"maps"
	"slices"
	"time"
	"unsafe"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
)

// maxInstanceTypes bounds the instance types a NodeClaim lists, as Karpenter's
// nodeclaimtemplate.go does.
const maxInstanceTypes = 600

// PodData is what the solver needs of a pod, computed once per attempt.
type PodData struct {
	// Requests are the pod's effective requests, with pods: 1.
	Requests           v1.ResourceList
	Requirements       Requirements
	StrictRequirements Requirements
}

// NewPodData computes a pod's data. With strict, Requirements leave out the
// preferred node-affinity terms (karpenter-verified); otherwise the heaviest
// preferred term counts as required (karpenter-pure, as Karpenter).
func NewPodData(pod *v1.Pod, strict bool) *PodData {
	strictRequirements := NewStrictPodRequirements(pod)
	requirements := strictRequirements
	if !strict && HasPreferredNodeAffinity(pod) {
		requirements = NewPodRequirements(pod)
	}
	return &PodData{
		Requests:           podRequests(pod),
		Requirements:       requirements,
		StrictRequirements: strictRequirements,
	}
}

// Claim is Karpenter's in-memory NodeClaim: a node that does not exist yet,
// as the offerings that still fit all its pods.
type Claim struct {
	// Name is nc-xxxxxxxx; also the placeholder hostname.
	Name string
	Pool *Pool
	// Requirements are the pool's, the hostname and every pod's; they only
	// narrow, and not at all once Frozen.
	Requirements Requirements
	// Offerings are the survivors, in the pool's order.
	Offerings []*Offering
	Pods      []*v1.Pod
	// Requests are the sum of the pods' requests, with pods: len(Pods).
	Requests v1.ResourceList
	// Frozen is set once the claim is written: spec.requirements are
	// immutable, so a pod may only join if it excludes no fitting offering.
	Frozen bool

	podRequests []v1.ResourceList // parallel to Pods
	wellKnown   sets.Set[string]
}

// NewClaim opens an empty claim on the pool: its requirements are the pool's
// plus hostname In [name], its offerings all of the pool's.
func NewClaim(name string, pool *Pool, wellKnown sets.Set[string]) *Claim {
	requirements := maps.Clone(pool.Requirements)
	if requirements == nil {
		requirements = Requirements{}
	}
	requirements.Add(NewRequirement(v1.LabelHostname, v1.NodeSelectorOpIn, name))
	return &Claim{
		Name:         name,
		Pool:         pool,
		Requirements: requirements,
		Offerings:    pool.Offerings,
		Requests:     v1.ResourceList{},
		wellKnown:    wellKnown,
	}
}

// CanAdd returns whether the pod can be added to the claim, based on taints
// and tolerations, requirements and resources, together with the narrowed
// requirements and the surviving offerings. It does not change the claim.
//
// hardTaintsOnly ignores PreferNoSchedule taints (karpenter-verified).
func (c *Claim) CanAdd(pod *v1.Pod, data *PodData, hardTaintsOnly bool) (Requirements, []*Offering, error) {
	// Check Taints
	taints := Taints(c.Pool.Taints)
	var err error
	if hardTaintsOnly {
		err = taints.ToleratesHard(pod)
	} else {
		err = taints.ToleratesPod(pod)
	}
	if err != nil {
		return nil, nil, err
	}

	// Each key of c.Requirements is unique, so a clone is NewRequirements(c.Requirements.Values()...).
	requirements := maps.Clone(c.Requirements)

	// Check NodeClaim Affinity Requirements
	if err := requirements.Compatible(data.Requirements, c.wellKnown); err != nil {
		return nil, nil, wrapError{"incompatible requirements", err}
	}
	requirements.Add(data.Requirements.Values()...)

	// Karpenter checks volume topology, DRA and then topology here:
	//   topologyRequirements, err := n.topology.AddRequirements(pod, n.Spec.Taints, podData.StrictRequirements, nodeClaimRequirements, ...)
	// None of them is ported (no topology port, no volumes, no DRA).

	// Check offering combinations
	requests := merge(c.Requests, data.Requests)
	remaining, err := c.filterOfferings(requirements, requests)
	if err != nil {
		return nil, nil, err
	}
	if c.Frozen {
		// Join rule (spec §3.3): the pod may not exclude any offering that
		// has room, or the provider's choice could change.
		if fit := c.Fit(data.Requests); len(remaining) != len(fit) {
			return nil, nil, frozenError{claim: c.Name, kept: len(remaining), fit: len(fit)}
		}
	}
	return requirements, remaining, nil
}

// Add updates the claim to schedule the pod to it, with the requirements and
// offerings CanAdd returned. A Frozen claim keeps its requirements.
func (c *Claim) Add(pod *v1.Pod, data *PodData, requirements Requirements, offerings []*Offering) {
	c.Pods = append(c.Pods, pod)
	c.podRequests = append(c.podRequests, data.Requests)
	c.Offerings = offerings
	// Daemon overhead is excluded here to avoid double-counting
	c.Requests = merge(c.Requests, data.Requests)
	if !c.Frozen {
		c.Requirements = requirements
	}
}

// RemovePod drops the pod and its requests. Requirements and offerings stay
// as they are: a claim never widens.
func (c *Claim) RemovePod(uid types.UID) bool {
	i := slices.IndexFunc(c.Pods, func(p *v1.Pod) bool { return p.UID == uid })
	if i < 0 {
		return false
	}
	c.Pods = slices.Delete(c.Pods, i, i+1)
	c.podRequests = slices.Delete(c.podRequests, i, i+1)
	requests := v1.ResourceList{}
	for _, r := range c.podRequests {
		addInto(requests, r)
	}
	c.Requests = requests
	return true
}

// Fit returns the survivors that have room for Requests plus extra plus
// their DaemonSet overhead, skipping unavailable ones, in order.
func (c *Claim) Fit(extra v1.ResourceList) []*Offering {
	totals := c.newTotals(merge(c.Requests, extra))
	now := c.now()
	var fit []*Offering
	for _, o := range c.Offerings {
		if o.unavailable(now) {
			continue
		}
		if Fits(totals.get(o), o.Allocatable) {
			fit = append(fit, o)
		}
	}
	return fit
}

// DaemonOverhead returns the DaemonSet overhead to add to the claim's
// requests: the smallest over the survivors' groups (karpenter-pure, as
// Karpenter) or, with largest, the largest (karpenter-verified, so any
// offering the provider picks has room).
func (c *Claim) DaemonOverhead(largest bool) v1.ResourceList {
	seen := make([]bool, len(c.Pool.DaemonGroups)+1)
	var result v1.ResourceList
	first := true
	for _, o := range c.Offerings {
		g := o.group
		if g < 0 || g > len(c.Pool.DaemonGroups) {
			g = 0
		}
		if seen[g] {
			continue
		}
		seen[g] = true
		overhead := c.Pool.daemonOverhead(o)
		switch {
		case first:
			result = overhead.DeepCopy()
			first = false
		case largest:
			result = maxResources(result, overhead)
		default:
			result = minResources(result, overhead)
		}
	}
	if result == nil {
		result = v1.ResourceList{}
	}
	return result
}

// NodeClaimSpec builds the NodeClaim's spec (spec §2.5): instance types,
// zones and capacity types of the survivors in order, every key a pod added,
// the pool's labels and taints, and the requests plus the DaemonSet overhead.
func (c *Claim) NodeClaimSpec(largest bool) sdav1alpha1.NodeClaimSpec {
	var instanceTypes, zones, capacityTypes []string
	seenTypes, seenZones, seenCapacityTypes := sets.New[string](), sets.New[string](), sets.New[string]()
	for _, o := range c.Offerings {
		spec := &o.Object.Spec
		if !seenTypes.Has(spec.InstanceType) {
			if len(instanceTypes) >= maxInstanceTypes {
				continue
			}
			seenTypes.Insert(spec.InstanceType)
			instanceTypes = append(instanceTypes, spec.InstanceType)
		}
		if !seenZones.Has(spec.Zone) {
			seenZones.Insert(spec.Zone)
			zones = append(zones, spec.Zone)
		}
		if !seenCapacityTypes.Has(spec.CapacityType) {
			seenCapacityTypes.Insert(spec.CapacityType)
			capacityTypes = append(capacityTypes, spec.CapacityType)
		}
	}
	requirements := []v1.NodeSelectorRequirement{
		{Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: instanceTypes},
		{Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpIn, Values: zones},
		{Key: sdav1alpha1.LabelCapacityType, Operator: v1.NodeSelectorOpIn, Values: capacityTypes},
	}
	for _, key := range slices.Sorted(maps.Keys(c.Requirements)) {
		switch key {
		case v1.LabelHostname, v1.LabelInstanceTypeStable, v1.LabelTopologyZone, sdav1alpha1.LabelCapacityType:
			continue
		}
		if c.Pool.Requirements.Has(key) {
			continue
		}
		r := c.Requirements[key]
		if r.gte != nil && r.lte != nil {
			requirements = append(requirements, r.BoundedNodeSelectorRequirements()...)
		} else {
			requirements = append(requirements, r.NodeSelectorRequirement())
		}
	}

	labels := make(map[string]string, len(c.Pool.Labels)+1)
	maps.Copy(labels, c.Pool.Labels)
	labels[sdav1alpha1.LabelPool] = c.Pool.Name

	return sdav1alpha1.NodeClaimSpec{
		Pool:         c.Pool.Name,
		Resources:    sdav1alpha1.NodeClaimResources{Requests: merge(c.Requests, c.DaemonOverhead(largest))},
		Requirements: requirements,
		Labels:       labels,
		Taints:       slices.Clone(c.Pool.Taints),
	}
}

func (c *Claim) now() time.Time {
	if c.Pool.catalog != nil && c.Pool.catalog.Now != nil {
		return c.Pool.catalog.Now()
	}
	return time.Now()
}

// filterOfferings keeps the survivors that are available, match the
// requirements and have room for the requests plus their DaemonSet overhead.
// It replaces Karpenter's filterInstanceTypesByRequirements: an offering has
// one zone and one capacity type, so the inner loop over offerings and the
// "has an offering" test disappear.
func (c *Claim) filterOfferings(requirements Requirements, requests v1.ResourceList) ([]*Offering, error) {
	// We hold the results of our scheduling simulation inside of this offeringFilterError struct
	// to reduce the CPU load of having to generate the error string for a failed scheduling simulation
	ferr := offeringFilterError{requirements: requirements, requests: requests, total: len(c.Offerings)}
	mustExist := mustExistKeys(c.Pool, requirements)
	totals := c.newTotals(requests)
	var memo map[unsafe.Pointer]bool
	if c.Pool.catalog != nil && c.Pool.catalog.Memo {
		memo = map[unsafe.Pointer]bool{}
	}
	now := c.now()
	var remaining []*Offering
	for _, o := range c.Offerings {
		if o.unavailable(now) {
			ferr.unavailable++
			continue
		}
		var compatible bool
		if memo != nil {
			id := mapID(o.Requirements)
			var ok bool
			if compatible, ok = memo[id]; !ok {
				compatible = matchesOffering(o, requirements, mustExist)
				memo[id] = compatible
			}
		} else {
			compatible = matchesOffering(o, requirements, mustExist)
		}
		// Once some offering is known to fit, an incompatible one need not
		// be sized: the error would read the same.
		var fits bool
		if compatible || !ferr.fits {
			fits = Fits(totals.get(o), o.Allocatable)
		}
		ferr.requirementsMet = ferr.requirementsMet || compatible
		ferr.fits = ferr.fits || fits
		if compatible && fits {
			remaining = append(remaining, o)
		}
	}
	if len(remaining) == 0 {
		return nil, ferr
	}
	return remaining, nil
}

// mustExistKeys returns the keys of the requirements that a node must carry
// but that neither the pool's template nor the hostname provides: an
// offering that lacks one of them cannot satisfy the requirements.
func mustExistKeys(pool *Pool, requirements Requirements) []string {
	var keys []string
	for key, r := range requirements {
		if key == v1.LabelHostname || pool.Requirements.Has(key) || isAbsentOperator(r.Operator()) {
			continue
		}
		keys = append(keys, key)
	}
	return keys
}

// matchesOffering reports whether a node of the offering meets the
// requirements: Karpenter's Intersects on the offering's keys, plus every
// key in mustExist present (Karpenter's instance types define every
// well-known key, as DoesNotExist when absent; offerings only carry the keys
// they set).
func matchesOffering(o *Offering, requirements Requirements, mustExist []string) bool {
	if !o.Requirements.intersects(requirements) {
		return false
	}
	for _, key := range mustExist {
		if !o.Requirements.Has(key) {
			return false
		}
	}
	return true
}

// offeringMatches is matchesOffering for a single test.
func offeringMatches(pool *Pool, o *Offering, requirements Requirements) bool {
	return matchesOffering(o, requirements, mustExistKeys(pool, requirements))
}

// totals caches requests plus each DaemonSet group's overhead.
type totals struct {
	pool     *Pool
	requests v1.ResourceList
	byGroup  []v1.ResourceList
}

func (c *Claim) newTotals(requests v1.ResourceList) *totals {
	return &totals{pool: c.Pool, requests: requests, byGroup: make([]v1.ResourceList, len(c.Pool.DaemonGroups)+1)}
}

func (t *totals) get(o *Offering) v1.ResourceList {
	overhead := t.pool.daemonOverhead(o)
	if len(overhead) == 0 {
		return t.requests
	}
	if t.byGroup[o.group] == nil {
		t.byGroup[o.group] = merge(t.requests, overhead)
	}
	return t.byGroup[o.group]
}

// offeringFilterError is built cheaply and formatted only when read.
type offeringFilterError struct {
	// Each of these flags indicates if that particular criteria was met by at least one offering
	requirementsMet bool
	fits            bool
	unavailable     int
	total           int

	requirements Requirements
	requests     v1.ResourceList
}

func (e offeringFilterError) Error() string {
	var reason string
	switch {
	case e.total == 0:
		reason = "no offerings left"
	case e.unavailable == e.total:
		reason = "every offering is unavailable"
	case !e.requirementsMet && !e.fits:
		reason = "no offering met the scheduling requirements or had enough resources"
	case !e.requirementsMet:
		reason = "no offering met all requirements"
	case !e.fits:
		reason = "no offering has enough resources"
	default:
		reason = "no offering which met the scheduling requirements had enough resources"
	}
	if e.unavailable > 0 && e.unavailable < e.total {
		reason += fmt.Sprintf(" (%d of %d unavailable)", e.unavailable, e.total)
	}
	return fmt.Sprintf("%s, requirements=%s, resources=%s", reason, e.requirements, resourceString(e.requests))
}

// frozenError says a pod would narrow a written claim.
type frozenError struct {
	claim     string
	kept, fit int
}

func (e frozenError) Error() string {
	return fmt.Sprintf("claim %s is written and the pod's requirements keep %d of the %d offerings with room", e.claim, e.kept, e.fit)
}

// wrapError prefixes an error without formatting it until read.
type wrapError struct {
	msg string
	err error
}

func (e wrapError) Error() string { return e.msg + ", " + e.err.Error() }
func (e wrapError) Unwrap() error { return e.err }

func resourceString(list v1.ResourceList) string {
	if len(list) == 0 {
		return "{}"
	}
	s := "{"
	for i, name := range slices.Sorted(maps.Keys(list)) {
		if i > 0 {
			s += ", "
		}
		q := list[name]
		s += fmt.Sprintf("%q: %q", name, q.String())
	}
	return s + "}"
}
