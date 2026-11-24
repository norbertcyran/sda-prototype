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
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.status.resolved.instanceType`
// +kubebuilder:printcolumn:name="Zone",type=string,JSONPath=`.status.resolved.zone`
// +kubebuilder:printcolumn:name="Capacity",type=string,JSONPath=`.status.resolved.capacityType`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type NodeClaim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec NodeClaimSpec `json:"spec"`

	// +optional
	Status NodeClaimStatus `json:"status,omitempty"`
}

// NodeClaimSpec is what the scheduler planned: the pool, the resources the
// node must have room for, and requirements that leave the provider a choice
// where they list several values.
type NodeClaimSpec struct {
	// Pool is the capacity pool to provision from.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="pool is immutable"
	Pool string `json:"pool"`

	// Resources is the sizing contract: the requests of the pods planned on
	// the node plus those of the DaemonSet pods that will run on it. The node
	// must deliver at least this much allocatable.
	Resources NodeClaimResources `json:"resources"`

	// Requirements constrain the node's labels. They must pin or list the
	// values of node.kubernetes.io/instance-type, topology.kubernetes.io/zone
	// and sda.x-k8s.io/capacity-type; where a key lists several values, the
	// provider picks one and reports it in status.resolved.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="requirements are immutable"
	Requirements []corev1.NodeSelectorRequirement `json:"requirements"`

	// Labels are the static node labels of the pool template the scheduler
	// planned with.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Taints are the steady-state taints of the pool template the scheduler
	// planned with.
	// +optional
	// +listType=atomic
	Taints []corev1.Taint `json:"taints,omitempty"`
}

// NodeClaimResources holds the resources a NodeClaim's node must have room for.
type NodeClaimResources struct {
	// Requests is the minimum allocatable the node must deliver.
	// +optional
	Requests corev1.ResourceList `json:"requests,omitempty"`
}

// NodeClaimPhase is the lifecycle phase of a NodeClaim.
// +kubebuilder:validation:Enum=Pending;Launched;Ready;Failed
type NodeClaimPhase string

const (
	// NodeClaimPending means the provider accepted the claim and hasn't
	// launched the node yet.
	NodeClaimPending NodeClaimPhase = "Pending"
	// NodeClaimLaunched means the node was launched; status.resolved and
	// status.allocatable say what it is.
	NodeClaimLaunched NodeClaimPhase = "Launched"
	// NodeClaimReady means the node is Ready and its allocatable covers
	// spec.resources.requests.
	NodeClaimReady NodeClaimPhase = "Ready"
	// NodeClaimFailed means the provider gave up; the Launched condition says why.
	NodeClaimFailed NodeClaimPhase = "Failed"
)

// Condition types of a NodeClaim.
const (
	// ConditionLaunched is True once the node is launched, and False with the
	// reason when the provider gave up.
	ConditionLaunched = "Launched"
	// ConditionReady is True once the node is Ready and its allocatable
	// covers spec.resources.requests.
	ConditionReady = "Ready"
)

// NodeClaimStatus is written by the provider.
type NodeClaimStatus struct {
	// Phase is empty until the provider picks the claim up.
	// +optional
	Phase NodeClaimPhase `json:"phase,omitempty"`

	// ObservedGeneration is the metadata.generation whose
	// spec.resources.requests the provider verified when it launched the node.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// NodeName is the node that fulfills the claim. In the prototype it always
	// equals metadata.name.
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// ProviderID is the provider's ID of the launched instance.
	// +optional
	ProviderID string `json:"providerID,omitempty"`

	// Allocatable is what the launched node guarantees, including resources
	// that appear on the Node only later, such as GPUs.
	// +optional
	Allocatable corev1.ResourceList `json:"allocatable,omitempty"`

	// Resolved is the offering the provider chose from spec.requirements.
	// +optional
	Resolved *ResolvedOffering `json:"resolved,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ResolvedOffering is the concrete instance type, zone and capacity type of a
// launched node.
type ResolvedOffering struct {
	InstanceType string `json:"instanceType"`
	Zone         string `json:"zone"`
	CapacityType string `json:"capacityType"`
}

// NodeClaimList is a list of NodeClaims.
//
// +kubebuilder:object:root=true
type NodeClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []NodeClaim `json:"items"`
}
