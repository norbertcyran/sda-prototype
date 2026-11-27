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

// Offering is one way to get a node: a pool, an instance type, a zone and a
// capacity type, fully rendered. It is the only capacity object of the
// expanded model.
//
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=off
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.pool`
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.instanceType`
// +kubebuilder:printcolumn:name="Zone",type=string,JSONPath=`.spec.zone`
// +kubebuilder:printcolumn:name="Capacity",type=string,JSONPath=`.spec.capacityType`
// +kubebuilder:printcolumn:name="Weight",type=string,JSONPath=`.spec.weight`
// +kubebuilder:printcolumn:name="CPU",type=string,JSONPath=`.spec.allocatable.cpu`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.allocatable.memory`
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.pool + '.' + self.spec.instanceType + '.' + self.spec.zone + '.' + self.spec.capacityType",message="name must be <pool>.<instanceType>.<zone>.<capacityType>"
type Offering struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec OfferingSpec `json:"spec"`

	// +optional
	Status OfferingStatus `json:"status,omitempty"`
}

// OfferingSpec is everything the scheduler needs to build the node an
// offering would produce.
//
// +kubebuilder:validation:XValidation:rule="self.pool == oldSelf.pool && self.instanceType == oldSelf.instanceType && self.zone == oldSelf.zone && self.capacityType == oldSelf.capacityType",message="pool, instanceType, zone and capacityType are immutable"
type OfferingSpec struct {
	// Pool is the capacity pool the offering belongs to.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=60
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Pool string `json:"pool"`

	// InstanceType is the provider's instance type name. It may contain dots
	// (m5.large); the other three parts of the name may not.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=60
	InstanceType string `json:"instanceType"`

	// Zone matches topology.kubernetes.io/zone.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=60
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Zone string `json:"zone"`

	// CapacityType matches sda.x-k8s.io/capacity-type, e.g. on-demand or spot.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=60
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	CapacityType string `json:"capacityType"`

	// Labels are the labels every node of the instance type carries, including
	// node.kubernetes.io/instance-type. Zone, capacity type and pool are not
	// repeated here; the fields above are their source.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Template is what every node of the pool carries: static labels and
	// steady-state taints.
	// +optional
	Template NodeTemplate `json:"template,omitempty"`

	// Capacity is the node's capacity.
	Capacity corev1.ResourceList `json:"capacity"`

	// Allocatable is a lower bound on what a node of this offering delivers.
	Allocatable corev1.ResourceList `json:"allocatable"`

	// Weight orders offerings, lower first; the price by default. A decimal
	// string; units are arbitrary but must be the same across offerings.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	Weight string `json:"weight"`
}

// NodeTemplate holds the static labels and steady-state taints of every node
// of a pool.
type NodeTemplate struct {
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// +optional
	// +listType=atomic
	Taints []corev1.Taint `json:"taints,omitempty"`
}

// OfferingStatus is written by the provider.
type OfferingStatus struct {
	// Unavailable says the offering failed to launch and when to try again.
	// The solver skips the offering until then; nothing writes it before P5.
	// +optional
	Unavailable *Unavailability `json:"unavailable,omitempty"`
}

// Unavailability marks an offering as unavailable until a given time.
type Unavailability struct {
	// Reason is a CamelCase reason, e.g. Stockout.
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// Until is when the offering may be tried again.
	Until metav1.Time `json:"until"`
}

// OfferingList is a list of Offerings.
//
// +kubebuilder:object:root=true
type OfferingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Offering `json:"items"`
}
