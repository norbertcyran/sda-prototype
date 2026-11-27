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

package karpentersolver

import (
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	resourcehelper "k8s.io/component-helpers/resource"
)

// podRequests returns the pod's effective requests with pods: 1.
func podRequests(pod *v1.Pod) v1.ResourceList {
	requests := resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{})
	requests[v1.ResourcePods] = *resource.NewQuantity(1, resource.DecimalSI)
	return requests
}

// merge returns a new list with the sum of a and b.
func merge(a, b v1.ResourceList) v1.ResourceList {
	result := make(v1.ResourceList, max(len(a), len(b)))
	addInto(result, a)
	addInto(result, b)
	return result
}

// addInto adds src to dst.
func addInto(dst, src v1.ResourceList) {
	for name, q := range src {
		current := dst[name]
		current.Add(q)
		dst[name] = current
	}
}

// Fits reports whether candidate fits in total. A resource missing from total
// counts as zero; a negative quantity in total fits nothing (Karpenter's
// resources.Fits).
func Fits(candidate, total v1.ResourceList) bool {
	for _, q := range total {
		if q.Sign() < 0 {
			return false
		}
	}
	for name, q := range candidate {
		t := total[name]
		if q.Cmp(t) > 0 {
			return false
		}
	}
	return true
}

// minResources returns the minimum of each resource present in both lists.
func minResources(a, b v1.ResourceList) v1.ResourceList {
	result := v1.ResourceList{}
	for name, qa := range a {
		qb, ok := b[name]
		if !ok {
			continue
		}
		if qb.Cmp(qa) < 0 {
			qa = qb
		}
		result[name] = qa
	}
	return result
}

// maxResources returns the maximum of each resource present in either list.
func maxResources(a, b v1.ResourceList) v1.ResourceList {
	result := a.DeepCopy()
	if result == nil {
		result = v1.ResourceList{}
	}
	for name, qb := range b {
		if qa, ok := result[name]; !ok || qb.Cmp(qa) > 0 {
			result[name] = qb
		}
	}
	return result
}
