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

// Package v1alpha1 contains the factorized capacity model. Each fact is stored
// once, at the granularity of what it depends on: hardware, offerings and
// their weights in a catalog of InstanceTypes shared by all pools; pool policy
// and the allocatable of each instance type under the pool's node
// configuration in CapacityPools. The scheduler joins them; the cross-product
// of pools, instance types, zones and capacity types is never stored.
//
// +kubebuilder:object:generate=true
// +groupName=factorized.sda.x-k8s.io
package v1alpha1
