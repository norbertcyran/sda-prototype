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
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

func TestTaints(t *testing.T) {
	noSchedule := v1.Taint{Key: "hard", Value: "x", Effect: v1.TaintEffectNoSchedule}
	prefer := v1.Taint{Key: "soft", Value: "x", Effect: v1.TaintEffectPreferNoSchedule}
	tolerateHard := v1.Toleration{Key: "hard", Operator: v1.TolerationOpEqual, Value: "x", Effect: v1.TaintEffectNoSchedule}
	tolerateAll := v1.Toleration{Operator: v1.TolerationOpExists}

	for _, tc := range []struct {
		name            string
		taints          Taints
		tolerations     []v1.Toleration
		wantAll, wantHd bool
	}{
		{"no taints", nil, nil, true, true},
		{"untolerated NoSchedule", Taints{noSchedule}, nil, false, false},
		{"tolerated NoSchedule", Taints{noSchedule}, []v1.Toleration{tolerateHard}, true, true},
		{"untolerated PreferNoSchedule", Taints{prefer}, nil, false, true},
		{"both, hard tolerated", Taints{noSchedule, prefer}, []v1.Toleration{tolerateHard}, false, true},
		{"tolerate everything", Taints{noSchedule, prefer}, []v1.Toleration{tolerateAll}, true, true},
	} {
		pod := &v1.Pod{Spec: v1.PodSpec{Tolerations: tc.tolerations}}
		if got := tc.taints.ToleratesPod(pod) == nil; got != tc.wantAll {
			t.Errorf("%s: ToleratesPod = %v, want %v", tc.name, got, tc.wantAll)
		}
		if got := tc.taints.ToleratesHard(pod) == nil; got != tc.wantHd {
			t.Errorf("%s: ToleratesHard = %v, want %v", tc.name, got, tc.wantHd)
		}
	}
}

func TestPreferencesRelaxOrder(t *testing.T) {
	term := func(v string) v1.NodeSelectorTerm {
		return v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{{Key: "k", Operator: v1.NodeSelectorOpIn, Values: []string{v}}}}
	}
	pod := &v1.Pod{Spec: v1.PodSpec{
		Affinity: &v1.Affinity{
			NodeAffinity: &v1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{term("r1"), term("r2")}},
				PreferredDuringSchedulingIgnoredDuringExecution: []v1.PreferredSchedulingTerm{
					{Weight: 1, Preference: term("light")},
					{Weight: 10, Preference: term("heavy")},
				},
			},
			PodAffinity: &v1.PodAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []v1.WeightedPodAffinityTerm{{Weight: 1}}},
		},
		TopologySpreadConstraints: []v1.TopologySpreadConstraint{{WhenUnsatisfiable: v1.ScheduleAnyway}},
	}}
	p := &Preferences{ToleratePreferNoSchedule: true}
	logger := klog.Background()

	steps := []func() bool{
		func() bool { // the first required term goes
			terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			return len(terms) == 1 && terms[0].MatchExpressions[0].Values[0] == "r2"
		},
		func() bool { // pod affinity is skipped; the heaviest preferred term goes
			terms := pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
			return len(terms) == 1 && terms[0].Preference.MatchExpressions[0].Values[0] == "light"
		},
		func() bool {
			return len(pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) == 0
		},
		func() bool { // spread is skipped; the PreferNoSchedule toleration is added
			return len(pod.Spec.Tolerations) == 1 && pod.Spec.Tolerations[0].Effect == v1.TaintEffectPreferNoSchedule
		},
	}
	for i, check := range steps {
		if !p.Relax(logger, pod) {
			t.Fatalf("step %d: Relax returned false", i)
		}
		if !check() {
			t.Fatalf("step %d: unexpected pod after Relax: %+v", i, pod.Spec)
		}
	}
	if p.Relax(logger, pod) {
		t.Fatal("Relax relaxed something after the last step")
	}
	if len(pod.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 1 || len(pod.Spec.TopologySpreadConstraints) != 1 {
		t.Error("pod affinity or spread was relaxed")
	}
}
