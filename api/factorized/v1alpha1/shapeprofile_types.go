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

// ShapeProfile holds the allocatable of instance types under one node
// configuration. Allocatable depends on (instance type, node configuration),
// not on the pool, so every pool with the same configuration references the
// same profile. The name is an opaque fingerprint of the configuration,
// computed by the provider; the scheduler only follows references to it.
//
// A profile has no spec because the provider computes all of it. Without a
// status subresource, the shapes are written together with the object, so a
// profile is never visible without them.
//
// +genclient
// +genclient:nonNamespaced
// +genclient:noStatus
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=fsp
type ShapeProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +optional
	Status ShapeProfileStatus `json:"status,omitempty"`
}

// ShapeProfileStatus is written by the provider.
type ShapeProfileStatus struct {
	// Shapes lists the allocatable of every instance type used by at least
	// one pool that references this profile.
	// +optional
	// +listType=map
	// +listMapKey=instanceType
	Shapes []Shape `json:"shapes,omitempty"`
}

// Shape is the allocatable of one instance type under the profile's node
// configuration.
type Shape struct {
	// InstanceType is the name of the catalog InstanceType.
	// +kubebuilder:validation:MinLength=1
	InstanceType string `json:"instanceType"`

	// Allocatable is a lower bound: every node the provider creates with this
	// instance type and configuration has at least this much.
	Allocatable corev1.ResourceList `json:"allocatable"`
}

// ShapeProfileList is a list of ShapeProfiles.
//
// +kubebuilder:object:root=true
type ShapeProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []ShapeProfile `json:"items"`
}
