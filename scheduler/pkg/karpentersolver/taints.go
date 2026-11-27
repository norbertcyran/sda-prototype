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

// Adapted from sigs.k8s.io/karpenter v1.14.1 pkg/scheduling/taints.go; see doc.go for what changed.

package karpentersolver

import (
	"errors"
	"fmt"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// Taints is a decorated alias type for []v1.Taint
type Taints []v1.Taint

// ToleratesPod returns an error unless the pod tolerates all taints.
func (ts Taints) ToleratesPod(pod *v1.Pod) error {
	return ts.Tolerates(pod.Spec.Tolerations)
}

// ToleratesHard is ToleratesPod ignoring PreferNoSchedule taints, as the
// scheduler's TaintToleration Filter does.
func (ts Taints) ToleratesHard(pod *v1.Pod) error {
	return ts.tolerates(pod.Spec.Tolerations, true)
}

// Tolerates returns an error unless the tolerations tolerate all taints.
func (ts Taints) Tolerates(tolerations []v1.Toleration) error {
	return ts.tolerates(tolerations, false)
}

func (ts Taints) tolerates(tolerations []v1.Toleration, hardOnly bool) error {
	var errs []error
	for i := range ts {
		taint := &ts[i]
		if hardOnly && taint.Effect == v1.TaintEffectPreferNoSchedule {
			continue
		}
		tolerates := false
		for j := range tolerations {
			if tolerations[j].ToleratesTaint(klog.Background(), taint, true) {
				tolerates = true
				break
			}
		}
		if !tolerates {
			errs = append(errs, fmt.Errorf("did not tolerate taint %s", taint.ToString()))
		}
	}
	return errors.Join(errs...)
}
