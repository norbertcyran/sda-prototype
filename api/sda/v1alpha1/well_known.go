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

// Node labels set on potential (virtual) nodes by the scheduler and on real
// nodes by the provider. Zone uses the standard topology.kubernetes.io/zone.
const (
	// LabelPool is the capacity pool a node comes from.
	LabelPool = "sda.x-k8s.io/pool"
	// LabelCapacityType is the capacity type of a node, e.g. on-demand or spot.
	LabelCapacityType = "sda.x-k8s.io/capacity-type"
)

const (
	// AnnotationNodeClaim is set on nodes created for a NodeClaim.
	AnnotationNodeClaim = "sda.x-k8s.io/nodeclaim"
	// AnnotationFirstPod records the pod a NodeClaim was created for, for debugging.
	AnnotationFirstPod = "sda.x-k8s.io/first-pod"
	// AnnotationVirtual marks in-memory virtual nodes built by the scheduler.
	AnnotationVirtual = "sda.x-k8s.io/virtual"
)
