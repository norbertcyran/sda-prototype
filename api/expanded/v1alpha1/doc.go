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

// Package v1alpha1 contains the expanded capacity model: one fully rendered
// Offering per (pool, instance type, zone, capacity type), the flat list of
// possible nodes a Karpenter-style solver walks.
//
// +kubebuilder:object:generate=true
// +groupName=expanded.sda.x-k8s.io
package v1alpha1
