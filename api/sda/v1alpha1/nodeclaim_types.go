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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NodeClaim is a request for exactly one node. The scheduler creates it when a
// pod fits no existing node but fits a potential one, and nominates the pod to
// it (pod.status.nominatedNodeName = claim name). A capacity provider fulfills
// it by creating a Node with the same name.
//
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=nc
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.pool`
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.instanceType`
// +kubebuilder:printcolumn:name="Zone",type=string,JSONPath=`.spec.zone`
// +kubebuilder:printcolumn:name="Capacity",type=string,JSONPath=`.spec.capacityType`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type NodeClaim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec NodeClaimSpec `json:"spec"`

	// +optional
	Status NodeClaimStatus `json:"status,omitempty"`
}

// NodeClaimSpec pins every choice. Requirement sets that leave some choices to
// the provider (open zones, fallback instance types) come later.
type NodeClaimSpec struct {
	// Pool is the capacity pool to provision from.
	// +kubebuilder:validation:MinLength=1
	Pool string `json:"pool"`

	// InstanceType is the instance type to provision.
	// +kubebuilder:validation:MinLength=1
	InstanceType string `json:"instanceType"`

	// Zone is the zone to provision in.
	// +kubebuilder:validation:MinLength=1
	Zone string `json:"zone"`

	// CapacityType is the capacity type to provision, e.g. on-demand or spot.
	// +kubebuilder:validation:MinLength=1
	CapacityType string `json:"capacityType"`
}

// NodeClaimPhase is the lifecycle phase of a NodeClaim.
// +kubebuilder:validation:Enum=Pending;Provisioned;Failed
type NodeClaimPhase string

const (
	// NodeClaimPending means the provider accepted the claim and is provisioning the node.
	NodeClaimPending NodeClaimPhase = "Pending"
	// NodeClaimProvisioned means the node exists.
	NodeClaimProvisioned NodeClaimPhase = "Provisioned"
	// NodeClaimFailed means the provider gave up; Message says why.
	NodeClaimFailed NodeClaimPhase = "Failed"
)

// NodeClaimStatus is written by the provider.
type NodeClaimStatus struct {
	// Phase is empty until the provider picks the claim up.
	// +optional
	Phase NodeClaimPhase `json:"phase,omitempty"`

	// NodeName is the node that fulfills the claim. In the prototype it always
	// equals metadata.name.
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// Message explains the Failed phase.
	// +optional
	Message string `json:"message,omitempty"`
}

// NodeClaimList is a list of NodeClaims.
//
// +kubebuilder:object:root=true
type NodeClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []NodeClaim `json:"items"`
}
