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

// InstanceType is one entry of the hardware catalog: a provider instance type
// with its raw capacity, hardware labels and the places (zone, capacity type)
// it exists in, each with a cost weight. None of that depends on a pool, so
// all pools share one object per instance type. The name is the instance type
// name.
//
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=fit
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="CPU",type=string,JSONPath=`.spec.capacity.cpu`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.capacity.memory`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type InstanceType struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec InstanceTypeSpec `json:"spec"`

	// +optional
	Status InstanceTypeStatus `json:"status,omitempty"`
}

// InstanceTypeSpec holds the facts that depend only on the hardware.
type InstanceTypeSpec struct {
	// Capacity is the raw capacity of a node of this type. What a pool's node
	// configuration reserves is subtracted in the pool's
	// status.instanceTypes.
	Capacity corev1.ResourceList `json:"capacity"`

	// Labels are the labels every node of this type carries in any pool, e.g.
	// node.kubernetes.io/instance-type, kubernetes.io/arch and kubernetes.io/os.
	// Pools select instance types by them.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Offerings are the zones and capacity types this type exists in, each
	// with its cost weight. Pools narrow them down with their requirements.
	// +optional
	// +listType=map
	// +listMapKey=zone
	// +listMapKey=capacityType
	Offerings []Offering `json:"offerings,omitempty"`
}

// Offering is one orderable combination of zone and capacity type, with its
// cost weight.
type Offering struct {
	// Zone is the zone, matching topology.kubernetes.io/zone.
	// +kubebuilder:validation:MinLength=1
	Zone string `json:"zone"`

	// CapacityType is the capacity type, e.g. on-demand or spot, matching
	// sda.x-k8s.io/capacity-type.
	// +kubebuilder:validation:MinLength=1
	CapacityType string `json:"capacityType"`

	// Weight is the cost of a node of this type here, as a decimal string;
	// lower is cheaper. Units are arbitrary but must be the same across the
	// catalog.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	Weight string `json:"weight"`
}

// InstanceTypeStatus is written by the provider.
type InstanceTypeStatus struct {
	// Unavailable lists offerings that failed to launch for every pool, e.g.
	// for lack of stock, until the given time.
	// +optional
	// +listType=atomic
	Unavailable []UnavailableOffering `json:"unavailable,omitempty"`

	// Conditions are for humans; the scheduler doesn't read them.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// UnavailableOffering marks one offering of an instance type as unavailable
// until a given time.
type UnavailableOffering struct {
	// +kubebuilder:validation:MinLength=1
	Zone string `json:"zone"`
	// +kubebuilder:validation:MinLength=1
	CapacityType string `json:"capacityType"`
	// Reason is a CamelCase reason, e.g. Stockout.
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// Until is when the offering may be tried again.
	Until metav1.Time `json:"until"`
}

// InstanceTypeList is a list of InstanceTypes.
//
// +kubebuilder:object:root=true
type InstanceTypeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []InstanceType `json:"items"`
}
