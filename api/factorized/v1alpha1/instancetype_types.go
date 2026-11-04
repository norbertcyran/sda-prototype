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
// with its raw capacity, hardware labels and list price. None of that depends
// on a pool, so all pools share one object per instance type. The name is the
// instance type name.
//
// +genclient
// +genclient:nonNamespaced
// +genclient:noStatus
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=fit
// +kubebuilder:printcolumn:name="CPU",type=string,JSONPath=`.spec.capacity.cpu`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.capacity.memory`
// +kubebuilder:printcolumn:name="Price",type=string,JSONPath=`.spec.basePrice`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type InstanceType struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec InstanceTypeSpec `json:"spec"`
}

// InstanceTypeSpec holds the facts that depend only on the hardware.
type InstanceTypeSpec struct {
	// Capacity is the raw capacity of a node of this type. What a pool's node
	// configuration reserves is subtracted in the pool's ShapeProfile.
	Capacity corev1.ResourceList `json:"capacity"`

	// Labels are the labels every node of this type carries in any pool, e.g.
	// node.kubernetes.io/instance-type, kubernetes.io/arch and kubernetes.io/os.
	// Pools select catalog entries by them.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// BasePrice is the on-demand hourly price as a decimal string. Pools adjust
	// it with price modifiers. Units are arbitrary but must be the same across
	// the catalog.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	BasePrice string `json:"basePrice"`
}

// InstanceTypeList is a list of InstanceTypes.
//
// +kubebuilder:object:root=true
type InstanceTypeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []InstanceType `json:"items"`
}
