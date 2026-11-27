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

// Adapted from sigs.k8s.io/karpenter v1.14.1 pkg/controllers/provisioning/scheduling/preferences.go; see doc.go for what changed.

package karpentersolver

import (
	"fmt"
	"sort"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// Preferences relaxes a pod's soft constraints one step at a time. Relax
// mutates the pod; call it on a copy.
type Preferences struct {
	// ToleratePreferNoSchedule controls if preference relaxation adds a toleration for PreferNoSchedule taints.  This only
	// helps if there is a corresponding taint, so we don't always add it.
	ToleratePreferNoSchedule bool
}

// Relax drops one soft constraint, in Karpenter's order, and reports whether
// it found one. The pod-affinity and topology-spread steps never drop
// anything: without the topology port they constrain nothing here, and
// dropping them would only cost another identical attempt.
func (p *Preferences) Relax(logger klog.Logger, pod *v1.Pod) bool {
	relaxations := []func(*v1.Pod) *string{
		p.removeRequiredNodeAffinityTerm,
		p.removePreferredPodAffinityTerm,
		p.removePreferredPodAntiAffinityTerm,
		p.removePreferredNodeAffinityTerm,
		p.removeTopologySpreadScheduleAnyway}

	if p.ToleratePreferNoSchedule {
		relaxations = append(relaxations, p.toleratePreferNoScheduleTaints)
	}

	for _, relaxFunc := range relaxations {
		if reason := relaxFunc(pod); reason != nil {
			logger.V(5).Info("Relaxing soft constraints for pod since it previously failed to schedule", "pod", klog.KObj(pod), "reason", *reason)
			return true
		}
	}
	return false
}

func (p *Preferences) removePreferredNodeAffinityTerm(pod *v1.Pod) *string {
	if pod.Spec.Affinity == nil || pod.Spec.Affinity.NodeAffinity == nil || len(pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) == 0 {
		return nil
	}
	terms := pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	// Sort descending by weight to remove heaviest preferences to try lighter ones
	sort.SliceStable(terms, func(i, j int) bool { return terms[i].Weight > terms[j].Weight })
	pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = terms[1:]
	return ptr(fmt.Sprintf("removing: spec.affinity.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution[0]=%v", terms[0]))
}

func (p *Preferences) removeRequiredNodeAffinityTerm(pod *v1.Pod) *string {
	if pod.Spec.Affinity == nil ||
		pod.Spec.Affinity.NodeAffinity == nil ||
		pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil ||
		len(pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms) == 0 {
		return nil
	}
	terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	// Remove the first term if there's more than one (terms are an OR semantic), Unlike preferred affinity, we cannot remove all terms
	if len(terms) > 1 {
		pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms = terms[1:]
		return ptr(fmt.Sprintf("removing: spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution[0]=%v", terms[0]))
	}
	return nil
}

// removeTopologySpreadScheduleAnyway, removePreferredPodAffinityTerm and
// removePreferredPodAntiAffinityTerm keep Karpenter's place in the order but
// drop nothing: there is no topology port.
func (p *Preferences) removeTopologySpreadScheduleAnyway(*v1.Pod) *string { return nil }

func (p *Preferences) removePreferredPodAffinityTerm(*v1.Pod) *string { return nil }

func (p *Preferences) removePreferredPodAntiAffinityTerm(*v1.Pod) *string { return nil }

func (p *Preferences) toleratePreferNoScheduleTaints(pod *v1.Pod) *string {
	// Tolerate all Taints with PreferNoSchedule effect
	toleration := v1.Toleration{
		Operator: v1.TolerationOpExists,
		Effect:   v1.TaintEffectPreferNoSchedule,
	}
	for _, t := range pod.Spec.Tolerations {
		if t.MatchToleration(&toleration) {
			return nil
		}
	}
	// Copy so that a pod sharing the slice with an informer object is not touched.
	tolerations := make([]v1.Toleration, 0, len(pod.Spec.Tolerations)+1)
	tolerations = append(tolerations, pod.Spec.Tolerations...)
	pod.Spec.Tolerations = append(tolerations, toleration)
	return ptr("adding: toleration for PreferNoSchedule taints")
}

func ptr[T any](v T) *T { return &v }
