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

// Adapted from sigs.k8s.io/karpenter v1.14.1 pkg/scheduling/requirements.go; see doc.go for what changed.

package karpentersolver

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// Requirements are an efficient set representation under the hood. Since its underlying
// types are slices and maps, this type should not be used as a pointer.
type Requirements map[string]*Requirement

// NewRequirements builds Requirements from the given requirements, intersecting
// those with the same key.
func NewRequirements(requirements ...*Requirement) Requirements {
	r := make(Requirements, len(requirements))
	for _, requirement := range requirements {
		r.Add(requirement)
	}
	return r
}

// NewNodeSelectorRequirements constructs requirements from NodeSelectorRequirements
func NewNodeSelectorRequirements(requirements ...v1.NodeSelectorRequirement) Requirements {
	r := NewRequirements()
	for _, requirement := range requirements {
		r.Add(NewRequirement(requirement.Key, requirement.Operator, requirement.Values...))
	}
	return r
}

// NewLabelRequirements constructs requirements from labels
func NewLabelRequirements(labels map[string]string) Requirements {
	requirements := make(Requirements, len(labels))
	for key, value := range labels {
		requirements.Add(NewRequirement(key, v1.NodeSelectorOpIn, value))
	}
	return requirements
}

// NewPodRequirements constructs requirements from a pod and treats any preferred requirements as required.
func NewPodRequirements(pod *v1.Pod) Requirements {
	return newPodRequirements(pod, podRequirementTypeAll)
}

// NewStrictPodRequirements constructs requirements from a pod and only includes true requirements (not preferences).
func NewStrictPodRequirements(pod *v1.Pod) Requirements {
	return newPodRequirements(pod, podRequirementTypeRequiredOnly)
}

type podRequirementType byte

const (
	podRequirementTypeAll = iota
	podRequirementTypeRequiredOnly
)

func newPodRequirements(pod *v1.Pod, typ podRequirementType) Requirements {
	requirements := NewLabelRequirements(pod.Spec.NodeSelector)
	if pod.Spec.Affinity == nil || pod.Spec.Affinity.NodeAffinity == nil {
		return requirements
	}
	if typ == podRequirementTypeAll {
		// The legal operators for pod affinity and anti-affinity are In, NotIn, Exists, DoesNotExist.
		// Select heaviest preference and treat as a requirement. An outer loop will iteratively unconstrain them if unsatisfiable.
		// Unlike Karpenter, the pod is not sorted in place: it may be a shared informer object.
		if term := heaviestPreferredTerm(pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution); term != nil {
			requirements.Add(NewNodeSelectorRequirements(term.Preference.MatchExpressions...).Values()...)
		}
	}

	// Select first requirement. An outer loop will iteratively remove OR requirements if unsatisfiable
	if pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil &&
		len(pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms) > 0 {
		requirements.Add(NewNodeSelectorRequirements(pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions...).Values()...)
	}
	return requirements
}

// heaviestPreferredTerm returns the first term of the highest weight, the
// same one a stable sort by descending weight puts first (Relax drops it).
func heaviestPreferredTerm(terms []v1.PreferredSchedulingTerm) *v1.PreferredSchedulingTerm {
	var best *v1.PreferredSchedulingTerm
	for i := range terms {
		if best == nil || terms[i].Weight > best.Weight {
			best = &terms[i]
		}
	}
	return best
}

// HasPreferredNodeAffinity returns true if the pod has a preferred node affinity term
func HasPreferredNodeAffinity(p *v1.Pod) bool {
	if p == nil {
		return false
	}
	return p.Spec.Affinity != nil && p.Spec.Affinity.NodeAffinity != nil && len(p.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) > 0
}

// NodeSelectorRequirements returns the requirements in core/v1 form, sorted by key.
func (r Requirements) NodeSelectorRequirements() []v1.NodeSelectorRequirement {
	result := make([]v1.NodeSelectorRequirement, 0, len(r))
	for _, key := range slices.Sorted(maps.Keys(r)) {
		req := r[key]
		if req.gte != nil && req.lte != nil {
			result = append(result, req.BoundedNodeSelectorRequirements()...)
		} else {
			result = append(result, req.NodeSelectorRequirement())
		}
	}
	return result
}

// Add requirements to provided requirements. Mutates existing requirements
func (r Requirements) Add(requirements ...*Requirement) {
	for _, requirement := range requirements {
		if existing, ok := r[requirement.Key]; ok {
			requirement = requirement.Intersection(existing)
		}
		r[requirement.Key] = requirement
	}
}

// Keys returns unique set of the label keys from the requirements
func (r Requirements) Keys() sets.Set[string] {
	keys := sets.New[string]()
	for key := range r {
		keys.Insert(key)
	}
	return keys
}

// Values returns the requirements in no particular order.
func (r Requirements) Values() []*Requirement {
	return slices.Collect(maps.Values(r))
}

// Has reports whether the key is constrained.
func (r Requirements) Has(key string) bool {
	_, ok := r[key]
	return ok
}

// Get returns the requirement of the key, or Exists if it has none.
func (r Requirements) Get(key string) *Requirement {
	if _, ok := r[key]; !ok {
		// If not defined, allow any values with the exists operator
		return NewRequirement(key, v1.NodeSelectorOpExists)
	}
	return r[key]
}

// IsCompatible is Compatible as a bool.
func (r Requirements) IsCompatible(requirements Requirements, allowUndefined sets.Set[string]) bool {
	return r.Compatible(requirements, allowUndefined) == nil
}

// Compatible ensures the provided requirements can loosely be met. Keys in
// allowUndefined (Karpenter's well-known labels) may be absent from r; any
// other key the incoming requirements need to exist must be defined by r.
func (r Requirements) Compatible(requirements Requirements, allowUndefined sets.Set[string]) error {
	// Custom Labels must intersect, but if not defined are denied.
	for key := range requirements {
		if allowUndefined.Has(key) {
			continue
		}
		if operator := requirements.Get(key).Operator(); r.Has(key) || operator == v1.NodeSelectorOpNotIn || operator == v1.NodeSelectorOpDoesNotExist {
			continue
		}
		// break early so we only report the first error
		return fmt.Errorf("label %q does not have known values%s", key, labelHint(r, key, allowUndefined))
	}
	// Well Known Labels must intersect, but if not defined, are allowed.
	return r.Intersects(requirements)
}

func getSuffix(key string) string {
	before, after, found := strings.Cut(key, "/")
	if found {
		return after
	}
	return before
}

func labelHint(r Requirements, key string, allowedUndefined sets.Set[string]) string {
	for wellKnown := range allowedUndefined {
		if strings.Contains(wellKnown, key) {
			return fmt.Sprintf(" (typo of %q?)", wellKnown)
		}
		if strings.HasSuffix(wellKnown, getSuffix(key)) {
			return fmt.Sprintf(" (typo of %q?)", wellKnown)
		}
	}
	for existing := range r {
		if strings.Contains(existing, key) {
			return fmt.Sprintf(" (typo of %q?)", existing)
		}
		if strings.HasSuffix(existing, getSuffix(key)) {
			return fmt.Sprintf(" (typo of %q?)", existing)
		}
	}
	return ""
}

// badKeyError allows lazily generating the error string in the case of a bad key error. When requirements fail
// to match, we are most often interested in the failure and not why it fails.
type badKeyError struct {
	key      string
	incoming *Requirement
	existing *Requirement
}

func (b badKeyError) Error() string {
	return fmt.Sprintf("key %s, %s not in %s", b.key, b.incoming, b.existing)
}

// Intersects returns errors if the requirements don't have overlapping values, undefined keys are allowed
func (r Requirements) Intersects(requirements Requirements) error {
	smallest, largest := r, requirements
	if len(smallest) > len(largest) {
		smallest, largest = largest, smallest
	}
	var errs []error
	// Iterating the smaller map and probing the larger one is intersectKeys
	// without building the key set.
	for key := range smallest {
		if _, ok := largest[key]; !ok {
			continue
		}
		existing := r[key]
		incoming := requirements[key]
		if !existing.HasIntersection(incoming) {
			// where the incoming requirement has operator { NotIn, DoesNotExist }
			if operator := incoming.Operator(); operator == v1.NodeSelectorOpNotIn || operator == v1.NodeSelectorOpDoesNotExist {
				// and the existing requirement has operator { NotIn, DoesNotExist }
				if operator := existing.Operator(); operator == v1.NodeSelectorOpNotIn || operator == v1.NodeSelectorOpDoesNotExist {
					continue
				}
			}
			errs = append(errs, badKeyError{
				key:      key,
				incoming: incoming,
				existing: existing,
			})
		}
	}
	return errors.Join(errs...)
}

// intersects is Intersects(requirements) == nil without building errors; the
// offering filter calls it once per offering.
func (r Requirements) intersects(requirements Requirements) bool {
	smallest, largest := r, requirements
	if len(smallest) > len(largest) {
		smallest, largest = largest, smallest
	}
	for key := range smallest {
		if _, ok := largest[key]; !ok {
			continue
		}
		existing := r[key]
		incoming := requirements[key]
		if existing.HasIntersection(incoming) {
			continue
		}
		if isAbsentOperator(incoming.Operator()) && isAbsentOperator(existing.Operator()) {
			continue
		}
		return false
	}
	return true
}

// isAbsentOperator reports whether a requirement with this operator is met by
// a node that lacks the label.
func isAbsentOperator(op v1.NodeSelectorOperator) bool {
	return op == v1.NodeSelectorOpNotIn || op == v1.NodeSelectorOpDoesNotExist
}

func (r Requirements) String() string {
	stringRequirements := make([]string, 0, len(r))
	for _, requirement := range r {
		stringRequirements = append(stringRequirements, requirement.String())
	}
	slices.Sort(stringRequirements)
	return strings.Join(stringRequirements, ", ")
}
