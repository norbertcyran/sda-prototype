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

// Adapted from sigs.k8s.io/karpenter v1.14.1 pkg/controllers/provisioning/scheduling/scheduler.go; see doc.go for what changed.

package karpentersolver

import (
	"errors"
	"fmt"
	"slices"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// Scheduler places one pod at a time on unlaunched claims or a new claim.
type Scheduler struct {
	Catalog *Catalog
	// NewName returns the name of a new claim; called at most once per
	// Schedule or NewClaimOptions call.
	NewName func() string
	// Join, if set, is asked before a pod that CanAdd joins an existing claim; false = try the next claim.
	// It receives the caller's pod, not the relaxed copy.
	Join func(c *Claim, pod *v1.Pod, reqs Requirements, offerings []*Offering) bool
}

// Schedule is karpenter-pure for one pod (Karpenter's trySchedule and add).
// It works on a copy of the pod: the claims are tried in the caller's order
// (fewest pods first, as Karpenter sorts them), then the pools in name order;
// if nothing takes the pod, one soft constraint is relaxed and it starts
// over. The claim stores the caller's pod. created reports a new claim,
// which the caller must keep.
func (s *Scheduler) Schedule(logger klog.Logger, pod *v1.Pod, claims []*Claim) (c *Claim, created bool, err error) {
	p := pod.DeepCopy()
	preferences := &Preferences{ToleratePreferNoSchedule: s.hasPreferNoScheduleTaint()}
	var name string
	for {
		data := NewPodData(p, false)
		c, created, err = s.add(p, pod, data, claims, &name)
		if err == nil {
			return c, created, nil
		}
		// Eventually we won't be able to relax anymore and this while loop will exit
		if relaxed := preferences.Relax(logger, p); !relaxed {
			return nil, false, err
		}
	}
}

// add tries the existing claims, then a new claim. p is the relaxed copy,
// pod the caller's.
func (s *Scheduler) add(p, pod *v1.Pod, data *PodData, claims []*Claim, name *string) (*Claim, bool, error) {
	// Karpenter first tries existing nodes; the scheduler's own Filter pass
	// has already done that.
	if c := s.addToInflightClaim(p, pod, data, claims); c != nil {
		return c, false, nil
	}
	pools := s.Catalog.Pools
	if len(pools) == 0 {
		return nil, false, errors.New("no pool has offerings")
	}
	if *name == "" {
		*name = s.NewName()
	}
	return s.addToNewClaim(p, pod, data, pools, *name)
}

func (s *Scheduler) addToInflightClaim(p, pod *v1.Pod, data *PodData, claims []*Claim) *Claim {
	for _, c := range claims {
		requirements, offerings, err := c.CanAdd(p, data, false)
		if err != nil {
			continue
		}
		if s.Join != nil && !s.Join(c, pod, requirements, offerings) {
			continue
		}
		c.Add(pod, data, requirements, offerings)
		return c
	}
	return nil
}

func (s *Scheduler) addToNewClaim(p, pod *v1.Pod, data *PodData, pools []*Pool, name string) (*Claim, bool, error) {
	var errs []error
	// Pools are tried in name order; the first that takes the pod wins (Karpenter: weight order).
	for _, pool := range pools {
		c := NewClaim(name, pool, s.Catalog.WellKnown)
		requirements, offerings, err := c.CanAdd(p, data, false)
		if err != nil {
			errs = append(errs, poolError{pool: pool.Name, err: err})
			continue
		}
		c.Add(pod, data, requirements, offerings)
		return c, true, nil
	}
	return nil, false, errors.Join(errs...)
}

// NewClaimOption is a fresh claim on one pool and what CanAdd returned for
// the pod. The pod has not been added.
type NewClaimOption struct {
	Claim        *Claim
	Requirements Requirements
	Offerings    []*Offering
}

// NewClaimOptions opens a fresh claim on every pool and returns those whose
// CanAdd accepts the pod, in pool order (karpenter-verified). All options
// share one name; keep at most one of them.
func (s *Scheduler) NewClaimOptions(pod *v1.Pod, data *PodData, hardTaintsOnly bool) []NewClaimOption {
	pools := s.Catalog.Pools
	if len(pools) == 0 {
		return nil
	}
	name := s.NewName()
	var options []NewClaimOption
	for _, pool := range pools {
		c := NewClaim(name, pool, s.Catalog.WellKnown)
		requirements, offerings, err := c.CanAdd(pod, data, hardTaintsOnly)
		if err != nil {
			continue
		}
		options = append(options, NewClaimOption{Claim: c, Requirements: requirements, Offerings: offerings})
	}
	return options
}

func (s *Scheduler) hasPreferNoScheduleTaint() bool {
	for _, p := range s.Catalog.Pools {
		if slices.ContainsFunc(p.Taints, func(t v1.Taint) bool { return t.Effect == v1.TaintEffectPreferNoSchedule }) {
			return true
		}
	}
	return false
}

// HasPodToPodRules reports whether the pod has a rule between pods that needs
// Karpenter's topology code, which is not ported: a DoNotSchedule topology
// spread constraint, or required pod affinity or anti-affinity.
func HasPodToPodRules(pod *v1.Pod) bool {
	for _, tsc := range pod.Spec.TopologySpreadConstraints {
		if tsc.WhenUnsatisfiable == v1.DoNotSchedule {
			return true
		}
	}
	a := pod.Spec.Affinity
	if a == nil {
		return false
	}
	if a.PodAffinity != nil && len(a.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0 {
		return true
	}
	return a.PodAntiAffinity != nil && len(a.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0
}

// poolError names the pool a new claim failed on, formatting lazily.
type poolError struct {
	pool string
	err  error
}

func (e poolError) Error() string { return fmt.Sprintf("pool %s: %s", e.pool, e.err) }
func (e poolError) Unwrap() error { return e.err }
