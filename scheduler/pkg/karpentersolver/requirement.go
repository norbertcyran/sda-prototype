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

// Adapted from sigs.k8s.io/karpenter v1.14.1 pkg/scheduling/requirement.go; see doc.go for what changed.

package karpentersolver

import (
	"fmt"
	"math"
	"math/rand"
	"strconv"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// Requirement is an efficient representation of v1.NodeSelectorRequirement.
// A Requirement is never mutated after construction (Insert aside), so the
// same pointer may be shared by several Requirements maps.
type Requirement struct {
	Key        string
	complement bool
	values     sets.Set[string]
	gte        *int // inclusive lower bound (Gt is converted to Gte)
	lte        *int // inclusive upper bound (Lt is converted to Lte)
}

// NewRequirement constructs a requirement from a key, an operator and values.
// Gt and Lt are canonicalised to inclusive bounds.
func NewRequirement(key string, operator v1.NodeSelectorOperator, values ...string) *Requirement {
	// This is a super-common case, so optimize for it an inline everything.
	if operator == v1.NodeSelectorOpIn {
		s := make(sets.Set[string], len(values))
		for _, value := range values {
			s[value] = sets.Empty{}
		}
		return &Requirement{Key: key, values: s}
	}

	r := &Requirement{
		Key:        key,
		values:     sets.New[string](),
		complement: true,
	}
	if operator == v1.NodeSelectorOpDoesNotExist {
		r.complement = false
	}
	if operator == v1.NodeSelectorOpNotIn {
		r.values.Insert(values...)
	}
	if operator == v1.NodeSelectorOpGt {
		value, _ := strconv.Atoi(values[0]) // prevalidated
		if value == math.MaxInt {
			// Gt MaxInt matches nothing
			return NewRequirement(key, v1.NodeSelectorOpDoesNotExist)
		}
		value++ // canonicalize GT N to GTE N+1
		r.gte = &value
	}
	if operator == v1.NodeSelectorOpLt {
		value, _ := strconv.Atoi(values[0]) // prevalidated
		if value == math.MinInt {
			return NewRequirement(key, v1.NodeSelectorOpDoesNotExist)
		}
		value-- // canonicalize LT N to LTE N-1
		r.lte = &value
	}
	return r
}

// BoundedNodeSelectorRequirements handles the case where both gte and lte
// exist; core/v1 has no inclusive operators, so they come back as Gt and Lt.
func (r *Requirement) BoundedNodeSelectorRequirements() []v1.NodeSelectorRequirement {
	return []v1.NodeSelectorRequirement{
		{Key: r.Key, Operator: v1.NodeSelectorOpGt, Values: []string{strconv.FormatInt(int64(*r.gte)-1, 10)}},
		{Key: r.Key, Operator: v1.NodeSelectorOpLt, Values: []string{strconv.FormatInt(int64(*r.lte)+1, 10)}},
	}
}

// NodeSelectorRequirement converts the requirement back to the core/v1 form.
// Bounds are written as Gt/Lt.
func (r *Requirement) NodeSelectorRequirement() v1.NodeSelectorRequirement {
	switch {
	case r.gte != nil:
		return v1.NodeSelectorRequirement{
			Key:      r.Key,
			Operator: v1.NodeSelectorOpGt,
			Values:   []string{strconv.FormatInt(int64(*r.gte)-1, 10)},
		}
	case r.lte != nil:
		return v1.NodeSelectorRequirement{
			Key:      r.Key,
			Operator: v1.NodeSelectorOpLt,
			Values:   []string{strconv.FormatInt(int64(*r.lte)+1, 10)},
		}
	case r.complement:
		if len(r.values) > 0 {
			return v1.NodeSelectorRequirement{Key: r.Key, Operator: v1.NodeSelectorOpNotIn, Values: sets.List(r.values)}
		}
		return v1.NodeSelectorRequirement{Key: r.Key, Operator: v1.NodeSelectorOpExists}
	default:
		if len(r.values) > 0 {
			return v1.NodeSelectorRequirement{Key: r.Key, Operator: v1.NodeSelectorOpIn, Values: sets.List(r.values)}
		}
		return v1.NodeSelectorRequirement{Key: r.Key, Operator: v1.NodeSelectorOpDoesNotExist}
	}
}

// Intersection constraints the Requirement from the incoming requirements
// nolint:gocyclo
func (r *Requirement) Intersection(requirement *Requirement) *Requirement {
	// Complement
	complement := r.complement && requirement.complement

	// Boundaries
	gte := maxIntPtr(r.gte, requirement.gte)
	lte := minIntPtr(r.lte, requirement.lte)
	if gte != nil && lte != nil && *gte > *lte {
		return NewRequirement(r.Key, v1.NodeSelectorOpDoesNotExist)
	}

	// Values
	var values sets.Set[string]
	if r.complement && requirement.complement {
		values = r.values.Union(requirement.values)
	} else if r.complement && !requirement.complement {
		values = requirement.values.Difference(r.values)
	} else if !r.complement && requirement.complement {
		values = r.values.Difference(requirement.values)
	} else {
		values = r.values.Intersection(requirement.values)
	}
	for v := range values {
		if !withinBounds(v, gte, lte) {
			values.Delete(v)
		}
	}
	// Remove boundaries for concrete sets
	if !complement {
		gte, lte = nil, nil
	}
	return &Requirement{Key: r.Key, values: values, complement: complement, gte: gte, lte: lte}
}

// HasIntersection is a more efficient implementation of Intersection
// It validates whether there is an intersection between the two requirements without actually creating the sets
// This prevents the garbage collector from having to spend cycles cleaning up all of these created set objects
// nolint:gocyclo
func (r *Requirement) HasIntersection(requirement *Requirement) bool {
	gte := maxIntPtr(r.gte, requirement.gte)
	lte := minIntPtr(r.lte, requirement.lte)
	if gte != nil && lte != nil && *gte > *lte {
		return false
	}
	// Both requirements have a complement
	if r.complement && requirement.complement {
		return true
	}
	// Only one requirement has a complement
	if r.complement && !requirement.complement {
		for v := range requirement.values {
			if !r.values.Has(v) && withinBounds(v, gte, lte) {
				return true
			}
		}
		return false
	}
	if !r.complement && requirement.complement {
		for v := range r.values {
			if !requirement.values.Has(v) && withinBounds(v, gte, lte) {
				return true
			}
		}
		return false
	}
	// Both requirements are non-complement requirements
	for v := range r.values {
		if requirement.values.Has(v) && withinBounds(v, gte, lte) {
			return true
		}
	}
	return false
}

// Any returns one value the requirement allows, or "" if it allows none.
func (r *Requirement) Any() string {
	switch r.Operator() {
	case v1.NodeSelectorOpIn:
		return r.values.UnsortedList()[0]
	case v1.NodeSelectorOpNotIn, v1.NodeSelectorOpExists:
		lo := 0
		hi := math.MaxInt64
		if r.gte != nil {
			lo = *r.gte
		}
		if r.lte != nil {
			hi = *r.lte + 1
		}
		return fmt.Sprint(rand.Intn(hi-lo) + lo) //nolint:gosec
	}
	return ""
}

// Has returns true if the requirement allows the value
func (r *Requirement) Has(value string) bool {
	if r.complement {
		return !r.values.Has(value) && withinBounds(value, r.gte, r.lte)
	}
	return r.values.Has(value) && withinBounds(value, r.gte, r.lte)
}

// Values returns the requirement's value set in no particular order: the
// allowed values for In, the excluded ones for NotIn.
func (r *Requirement) Values() []string {
	return r.values.UnsortedList()
}

// Insert adds values to the set. It mutates a possibly shared Requirement;
// only use it on one you just built.
func (r *Requirement) Insert(items ...string) {
	r.values.Insert(items...)
}

// Operator returns the operator the requirement is equivalent to.
// Gt and Lt are reported as Exists (with bounds).
func (r *Requirement) Operator() v1.NodeSelectorOperator {
	if r.complement {
		if r.Len() < math.MaxInt64 {
			return v1.NodeSelectorOpNotIn
		}
		return v1.NodeSelectorOpExists // v1.NodeSelectorOpGt and v1.NodeSelectorOpLt are treated as "Exists" with bounds
	}
	if r.Len() > 0 {
		return v1.NodeSelectorOpIn
	}
	return v1.NodeSelectorOpDoesNotExist
}

// Len returns the number of allowed values; a complement counts down from MaxInt64.
func (r *Requirement) Len() int {
	if r.complement {
		return math.MaxInt64 - r.values.Len()
	}
	return r.values.Len()
}

func (r *Requirement) String() string {
	var s string
	switch r.Operator() {
	case v1.NodeSelectorOpExists, v1.NodeSelectorOpDoesNotExist:
		s = fmt.Sprintf("%s %s", r.Key, r.Operator())
	default:
		values := sets.List(r.values)
		if length := len(values); length > 5 {
			values = append(values[:5], fmt.Sprintf("and %d others", length-5))
		}
		s = fmt.Sprintf("%s %s %s", r.Key, r.Operator(), values)
	}
	if r.gte != nil {
		s += fmt.Sprintf(" >=%d", *r.gte)
	}
	if r.lte != nil {
		s += fmt.Sprintf(" <=%d", *r.lte)
	}
	return s
}

func withinBounds(valueAsString string, gte, lte *int) bool {
	if gte == nil && lte == nil {
		return true
	}
	// If bounds are set, non integer values are invalid
	val, err := strconv.Atoi(valueAsString)
	if err != nil {
		return false
	}
	if gte != nil && val < *gte {
		return false
	}
	if lte != nil && val > *lte {
		return false
	}
	return true
}

func minIntPtr(a, b *int) *int {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if *a < *b {
		return a
	}
	return b
}

func maxIntPtr(a, b *int) *int {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if *a > *b {
		return a
	}
	return b
}
