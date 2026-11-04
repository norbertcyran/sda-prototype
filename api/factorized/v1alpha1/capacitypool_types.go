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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CapacityPool describes a space of nodes the provider can create: which
// catalog entries can back them, which values the open dimensions can take,
// what every node carries, and how prices are adjusted. The name is the pool
// name used in NodeClaims and in the sda.x-k8s.io/pool label.
//
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=fcp
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="ShapeProfile",type=string,JSONPath=`.status.shapeProfile`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type CapacityPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec CapacityPoolSpec `json:"spec"`

	// +optional
	Status CapacityPoolStatus `json:"status,omitempty"`
}

// CapacityPoolSpec holds the facts that depend on the pool. Ranges are stored,
// not enumerated: the scheduler expands them into candidates.
type CapacityPoolSpec struct {
	// InstanceTypeSelector selects the catalog InstanceTypes that can back
	// nodes of this pool, by their labels. All requirements must match; an
	// empty selector selects the whole catalog.
	// +optional
	// +listType=atomic
	InstanceTypeSelector []corev1.NodeSelectorRequirement `json:"instanceTypeSelector,omitempty"`

	// Requirements list the values the open dimensions can take. Every node of
	// the pool gets exactly one value of each, which the scheduler pins in the
	// NodeClaim. Both topology.kubernetes.io/zone and sda.x-k8s.io/capacity-type
	// must be listed, with operator In; other keys aren't supported yet.
	// +listType=atomic
	Requirements []corev1.NodeSelectorRequirement `json:"requirements"`

	// Template holds what every node of the pool carries, whatever its
	// instance type, zone and capacity type.
	// +optional
	Template NodeTemplate `json:"template,omitempty"`

	// PriceModifiers adjust catalog prices for this pool. The effective price
	// of a node is the catalog base price times the multipliers of all
	// modifiers whose requirements match the node's labels.
	// +optional
	// +listType=atomic
	PriceModifiers []PriceModifier `json:"priceModifiers,omitempty"`
}

// NodeTemplate holds the labels and taints of every node of a pool.
type NodeTemplate struct {
	// Labels are added to the catalog labels of the instance type.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Taints are set on every node of the pool.
	// +optional
	// +listType=atomic
	Taints []corev1.Taint `json:"taints,omitempty"`
}

// PriceModifier multiplies the price of the nodes it selects, e.g. a spot
// discount. A rule replaces rewriting the price of every offering it covers.
type PriceModifier struct {
	// Requirements select the nodes the modifier applies to, by their labels:
	// catalog labels, pool labels, zone and capacity type. All requirements
	// must match; no requirements match every node of the pool.
	// +optional
	// +listType=atomic
	Requirements []corev1.NodeSelectorRequirement `json:"requirements,omitempty"`

	// Multiplier is a decimal string, e.g. "0.3" for a 70% discount.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	Multiplier string `json:"multiplier"`
}

// CapacityPoolStatus is written by the provider.
type CapacityPoolStatus struct {
	// ShapeProfile names the ShapeProfile with the allocatable of this pool's
	// instance types under its current node configuration. Pools with the same
	// configuration share a profile. The scheduler ignores the pool until the
	// profile exists.
	// +optional
	ShapeProfile string `json:"shapeProfile,omitempty"`
}

// CapacityPoolList is a list of CapacityPools.
//
// +kubebuilder:object:root=true
type CapacityPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []CapacityPool `json:"items"`
}
