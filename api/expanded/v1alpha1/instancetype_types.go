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

// InstanceType describes the nodes one pool can produce with one instance
// type, fully rendered for that pool's node configuration. The same hardware
// in two pools is two objects, because the node configuration (and therefore
// allocatable) can differ per pool.
//
// +genclient
// +genclient:nonNamespaced
// +genclient:noStatus
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=eit
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.pool`
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.instanceType`
// +kubebuilder:printcolumn:name="CPU",type=string,JSONPath=`.spec.allocatable.cpu`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.allocatable.memory`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type InstanceType struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec InstanceTypeSpec `json:"spec"`
}

// InstanceTypeSpec is everything the scheduler needs to build a virtual node.
type InstanceTypeSpec struct {
	// Pool is the capacity pool this entry belongs to.
	// +kubebuilder:validation:MinLength=1
	Pool string `json:"pool"`

	// InstanceType is the provider's instance type name.
	// +kubebuilder:validation:MinLength=1
	InstanceType string `json:"instanceType"`

	// Labels are the labels every node of this entry carries, except the
	// offering dimensions (zone, capacity type) and the hostname.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Taints are the taints every node of this entry carries.
	// +optional
	// +listType=atomic
	Taints []corev1.Taint `json:"taints,omitempty"`

	// Capacity is the node's capacity.
	Capacity corev1.ResourceList `json:"capacity"`

	// Allocatable is a lower bound on the node's allocatable resources under this
	// pool's node configuration: every node the provider creates for this entry
	// has at least this much.
	Allocatable corev1.ResourceList `json:"allocatable"`

	// Offerings are the zone and capacity type combinations this entry can be
	// provisioned in.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	Offerings []Offering `json:"offerings"`
}

// Offering is one orderable combination of zone and capacity type.
type Offering struct {
	// Zone is the zone, matching topology.kubernetes.io/zone.
	// +kubebuilder:validation:MinLength=1
	Zone string `json:"zone"`

	// CapacityType is the capacity type, e.g. on-demand or spot.
	// +kubebuilder:validation:MinLength=1
	CapacityType string `json:"capacityType"`

	// Price is the hourly price as a decimal string. Units are arbitrary but must
	// be the same across all offerings.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	Price string `json:"price"`
}

// InstanceTypeList is a list of InstanceTypes.
//
// +kubebuilder:object:root=true
type InstanceTypeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []InstanceType `json:"items"`
}
