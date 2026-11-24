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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

func in(key string, values ...string) corev1.NodeSelectorRequirement {
	return corev1.NodeSelectorRequirement{Key: key, Operator: corev1.NodeSelectorOpIn, Values: values}
}

func TestRequirementsSelector(t *testing.T) {
	node := labels.Set{"zone": "a", "cpus": "8"}
	tests := []struct {
		name         string
		requirements []corev1.NodeSelectorRequirement
		want         bool
		wantErr      bool
	}{
		{name: "none select everything", want: true},
		{name: "all must hold", requirements: []corev1.NodeSelectorRequirement{in("zone", "a"), in("cpus", "4")}},
		{name: "Gt", requirements: []corev1.NodeSelectorRequirement{{Key: "cpus", Operator: corev1.NodeSelectorOpGt, Values: []string{"4"}}}, want: true},
		{name: "DoesNotExist", requirements: []corev1.NodeSelectorRequirement{{Key: "gpu", Operator: corev1.NodeSelectorOpDoesNotExist}}, want: true},
		{name: "unknown operator", requirements: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: "Near", Values: []string{"a"}}}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			selector, err := RequirementsSelector(tc.requirements)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error: %v", err, tc.wantErr)
			}
			if err == nil && selector.Matches(node) != tc.want {
				t.Errorf("Matches(%v) = %v, want %v", node, !tc.want, tc.want)
			}
		})
	}
}

func TestSingleValue(t *testing.T) {
	tests := []struct {
		name         string
		requirements []corev1.NodeSelectorRequirement
		want         string
		wantOK       bool
	}{
		{name: "pinned", requirements: []corev1.NodeSelectorRequirement{in("other", "x"), in("zone", "a")}, want: "a", wantOK: true},
		{name: "missing", requirements: []corev1.NodeSelectorRequirement{in("other", "x")}},
		{name: "several values", requirements: []corev1.NodeSelectorRequirement{in("zone", "a", "b")}},
		{name: "listed twice", requirements: []corev1.NodeSelectorRequirement{in("zone", "a"), in("zone", "a")}},
		{name: "NotIn", requirements: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"a"}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := SingleValue(tc.requirements, "zone"); got != tc.want || ok != tc.wantOK {
				t.Errorf("SingleValue = %q, %v; want %q, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
