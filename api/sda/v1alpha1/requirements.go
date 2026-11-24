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

package v1alpha1

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
)

var selectionOperators = map[corev1.NodeSelectorOperator]selection.Operator{
	corev1.NodeSelectorOpIn:           selection.In,
	corev1.NodeSelectorOpNotIn:        selection.NotIn,
	corev1.NodeSelectorOpExists:       selection.Exists,
	corev1.NodeSelectorOpDoesNotExist: selection.DoesNotExist,
	corev1.NodeSelectorOpGt:           selection.GreaterThan,
	corev1.NodeSelectorOpLt:           selection.LessThan,
}

// RequirementsSelector converts requirements that must all hold, as in
// NodeClaim.spec.requirements and CapacityPool.spec.requirements, into a label
// selector. Unlike a node selector term, no requirements select everything.
func RequirementsSelector(requirements []corev1.NodeSelectorRequirement) (labels.Selector, error) {
	selector := labels.NewSelector()
	for _, r := range requirements {
		op, ok := selectionOperators[r.Operator]
		if !ok {
			return nil, fmt.Errorf("%s: unsupported operator %q", r.Key, r.Operator)
		}
		req, err := labels.NewRequirement(r.Key, op, r.Values)
		if err != nil {
			return nil, err
		}
		selector = selector.Add(*req)
	}
	return selector, nil
}

// SingleValue returns the value a key is pinned to: the requirements have
// exactly one requirement on the key, with operator In and one value.
func SingleValue(requirements []corev1.NodeSelectorRequirement, key string) (string, bool) {
	i := slices.IndexFunc(requirements, func(r corev1.NodeSelectorRequirement) bool { return r.Key == key })
	if i < 0 || slices.ContainsFunc(requirements[i+1:], func(r corev1.NodeSelectorRequirement) bool { return r.Key == key }) {
		return "", false
	}
	if r := requirements[i]; r.Operator == corev1.NodeSelectorOpIn && len(r.Values) == 1 {
		return r.Values[0], true
	}
	return "", false
}
