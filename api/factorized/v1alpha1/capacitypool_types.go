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
// catalog instance types and which offerings can back them, what every node
// carries, and, in its status, the allocatable of each instance type under
// the pool's node configuration. The name is the pool name used in
// NodeClaims and in the sda.x-k8s.io/pool label.
//
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=fcp
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type CapacityPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec CapacityPoolSpec `json:"spec"`

	// +optional
	Status CapacityPoolStatus `json:"status,omitempty"`
}

// CapacityPoolSpec is the pool's policy.
type CapacityPoolSpec struct {
	// Requirements restrict what the pool may launch. Requirements on
	// topology.kubernetes.io/zone and sda.x-k8s.io/capacity-type select
	// offerings of the instance types; requirements on any other key select
	// instance types by their labels (spec.labels, plus
	// node.kubernetes.io/instance-type set to the name). All must hold; none
	// allow everything. Both the scheduler and the provider enforce them.
	// +optional
	// +listType=atomic
	Requirements []corev1.NodeSelectorRequirement `json:"requirements,omitempty"`

	// Template holds what every node of the pool carries, whatever its
	// instance type, zone and capacity type.
	// +optional
	Template NodeTemplate `json:"template,omitempty"`
}

// NodeTemplate holds the static labels and steady-state taints of every node
// of a pool.
type NodeTemplate struct {
	// Labels are added to the catalog labels of the instance type.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Taints are set on every node of the pool.
	// +optional
	// +listType=atomic
	Taints []corev1.Taint `json:"taints,omitempty"`
}

// CapacityPoolStatus is written by the provider.
type CapacityPoolStatus struct {
	// InstanceTypes lists every instance type the pool can launch now, with
	// the allocatable its nodes are guaranteed to have: the minimum over the
	// node templates a launch could use. An instance type the requirements
	// allow but that isn't listed here isn't offered yet, so widening the
	// requirements takes effect once this list catches up.
	// +optional
	// +listType=atomic
	InstanceTypes []PoolInstanceType `json:"instanceTypes,omitempty"`

	// Unavailable lists pool-scoped outages, e.g. an exhausted subnet: what
	// the requirements select can't be launched until the given time.
	// +optional
	// +listType=atomic
	Unavailable []PoolUnavailable `json:"unavailable,omitempty"`

	// Conditions are for humans; the scheduler doesn't read them.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// PoolInstanceType is the allocatable of one instance type in a pool.
type PoolInstanceType struct {
	// Name is the name of the catalog InstanceType.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Allocatable is a lower bound: every node the pool creates with this
	// instance type has at least this much.
	Allocatable corev1.ResourceList `json:"allocatable"`
}

// PoolUnavailable marks part of a pool as unavailable until a given time.
type PoolUnavailable struct {
	// Requirements select the affected nodes by their labels: instance type
	// labels, zone and capacity type. None select the whole pool.
	// +optional
	// +listType=atomic
	Requirements []corev1.NodeSelectorRequirement `json:"requirements,omitempty"`
	// Reason is a CamelCase reason, e.g. IPSpaceExhausted.
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// Until is when the nodes may be tried again.
	Until metav1.Time `json:"until"`
}

// CapacityPoolList is a list of CapacityPools.
//
// +kubebuilder:object:root=true
type CapacityPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []CapacityPool `json:"items"`
}
