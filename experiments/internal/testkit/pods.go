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

package testkit

import (
	"cmp"
	"maps"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
)

// ZoneAnnotation pins a pod to a zone through the ZoneOnly Filter plugin
// only: a constraint Filter knows and an index doesn't, like a volume's
// topology.
const ZoneAnnotation = "experiments.sda.x-k8s.io/zone"

// Pod returns a pod with a CPU request and, unless empty, a memory request.
func Pod(name, cpu, memory string) *v1.Pod {
	requests := v1.ResourceList{v1.ResourceCPU: resource.MustParse(cpu)}
	if memory != "" {
		requests[v1.ResourceMemory] = resource.MustParse(memory)
	}
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name:      "c",
			Resources: v1.ResourceRequirements{Requests: requests},
		}}},
	}
}

// In is a requirement with operator In.
func In(key string, values ...string) v1.NodeSelectorRequirement {
	return v1.NodeSelectorRequirement{Key: key, Operator: v1.NodeSelectorOpIn, Values: values}
}

// RequireTerms sets a pod's required node affinity to ORed terms.
func RequireTerms(pod *v1.Pod, terms ...v1.NodeSelectorTerm) *v1.Pod {
	pod.Spec.Affinity = &v1.Affinity{NodeAffinity: &v1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{NodeSelectorTerms: terms}}}
	return pod
}

// Term is one node selector term of the given requirements.
func Term(requirements ...v1.NodeSelectorRequirement) v1.NodeSelectorTerm {
	return v1.NodeSelectorTerm{MatchExpressions: requirements}
}

// DaemonSet returns a DaemonSet that tolerates every taint and requests CPU
// on every node its node selector allows.
func DaemonSet(name, cpu string, nodeSelector map[string]string) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system"},
		Spec: appsv1.DaemonSetSpec{Template: v1.PodTemplateSpec{Spec: v1.PodSpec{
			NodeSelector: nodeSelector,
			Tolerations:  []v1.Toleration{{Operator: v1.TolerationOpExists}},
			Containers: []v1.Container{{
				Name:      "c",
				Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(cpu)}},
			}},
		}}},
	}
}

// DefaultDaemonSets run on every node, so Filter does realistic work.
func DefaultDaemonSets() []*appsv1.DaemonSet {
	return []*appsv1.DaemonSet{DaemonSet("logging", "100m", nil), DaemonSet("node-exporter", "50m", nil)}
}

// NamedPod is one of the test pods.
type NamedPod struct {
	Name string
	Pod  *v1.Pod
}

// Pods are the 17 test pods of the search measurements, from easy to hard
// for an index, built for a catalog rendered by Scale.Config.
func Pods(cfg *config.Config) []NamedPod {
	lastZone := cfg.Zones[len(cfg.Zones)-1]
	lastPool := cfg.Pools[len(cfg.Pools)-1]
	tolerateLastPool := []v1.Toleration{{Key: "workload", Operator: v1.TolerationOpEqual, Value: lastPool.Labels["workload"], Effect: v1.TaintEffectNoSchedule}}
	byPrice := slices.Clone(cfg.InstanceTypes)
	slices.SortStableFunc(byPrice, func(a, b config.InstanceType) int { return cmp.Compare(a.Price, b.Price) })

	// One family's instance types by name, as pods select families today.
	var familyTypes []string
	for _, cpus := range Sizes {
		familyTypes = append(familyTypes, TypeName(min(7, Families-1), cpus))
	}
	family := RequireTerms(Pod("family", "2", ""), Term(In(v1.LabelInstanceTypeStable, familyTypes...)))

	dedicated := Pod("dedicated-pool", "1", "")
	dedicated.Spec.NodeSelector = maps.Clone(lastPool.Labels)
	dedicated.Spec.Tolerations = tolerateLastPool

	onDemandZone := Pod("on-demand-zone", "4", "")
	onDemandZone.Spec.NodeSelector = map[string]string{v1.LabelTopologyZone: lastZone, sdav1alpha1.LabelCapacityType: "on-demand"}

	// The worst case for scanning: almost every offering is cheaper than the
	// one the pod selects.
	priciest := byPrice[len(byPrice)-1]
	priciestOnDemand := RequireTerms(Pod("priciest-on-demand", "1", ""),
		Term(In(v1.LabelInstanceTypeStable, priciest.Name), In(sdav1alpha1.LabelCapacityType, "on-demand")))

	// Avoids one node by name and needs on-demand capacity in one zone: the
	// hostname is the virtual node's name, which no catalog label carries.
	avoidsNode := RequireTerms(Pod("avoids-a-node", "4", ""),
		Term(v1.NodeSelectorRequirement{Key: v1.LabelHostname, Operator: v1.NodeSelectorOpNotIn, Values: []string{"drained-node"}}))
	avoidsNode.Spec.NodeSelector = maps.Clone(onDemandZone.Spec.NodeSelector)

	// Excludes the cheapest 90% of the types by a NotIn on the type label.
	var cheap []string
	for _, it := range byPrice[:len(byPrice)*9/10] {
		cheap = append(cheap, it.Name)
	}
	notInCheap := RequireTerms(Pod("notin-cheapest-90pct", "1", ""),
		Term(v1.NodeSelectorRequirement{Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpNotIn, Values: cheap}))

	// Two ORed terms that mix type and place.
	twoTerms := RequireTerms(Pod("two-terms", "1", ""),
		Term(In(v1.LabelInstanceTypeStable, byPrice[len(byPrice)-1].Name), In(sdav1alpha1.LabelCapacityType, "on-demand")),
		Term(In(v1.LabelInstanceTypeStable, byPrice[len(byPrice)-2].Name), In(v1.LabelTopologyZone, lastZone)))

	// Negative operators on a pool label and on a label nothing has, and a
	// selector on a label nothing has.
	noWorkload := RequireTerms(Pod("workload-doesnotexist", "1", ""),
		Term(v1.NodeSelectorRequirement{Key: "workload", Operator: v1.NodeSelectorOpDoesNotExist}))
	noWorkload.Spec.Tolerations = []v1.Toleration{{Operator: v1.TolerationOpExists}}
	absentKey := RequireTerms(Pod("absent-doesnotexist", "1", ""),
		Term(v1.NodeSelectorRequirement{Key: "example.com/foo", Operator: v1.NodeSelectorOpDoesNotExist}))
	absentIn := RequireTerms(Pod("absent-in", "1", ""), Term(In("example.com/foo", "bar")))

	osZone := Pod("os-and-zone", "2", "")
	osZone.Spec.NodeSelector = map[string]string{v1.LabelOSStable: "linux", v1.LabelTopologyZone: cfg.Zones[0]}

	// A zone only Filter knows of, as a volume's topology.
	zoneByFilter := withAnnotation(Pod("zone-known-only-to-filter", "500m", ""), ZoneAnnotation, lastZone)
	classZone := withAnnotation(Pod("zone-known-only-to-filter-one-pool", "500m", ""), ZoneAnnotation, lastZone)
	classZone.Spec.NodeSelector = maps.Clone(lastPool.Labels)
	classZone.Spec.Tolerations = tolerateLastPool

	return []NamedPod{
		{"small", Pod("small", "500m", "1Gi")},
		{"large", Pod("large", "60", "100Gi")},
		{"family", family},
		{"dedicated-pool", dedicated},
		{"on-demand-zone", onDemandZone},
		{"priciest-on-demand", priciestOnDemand},
		{"infeasible", Pod("infeasible", "1000", "")},
		{"avoids-a-node", avoidsNode},
		// Fits a 2-CPU node's allocatable, but not next to the DaemonSets.
		{"ds-shadow", Pod("ds-shadow", "1800m", "")},
		{"notin-cheapest-90pct", notInCheap},
		{"two-terms", twoTerms},
		{"workload-doesnotexist", noWorkload},
		{"absent-doesnotexist", absentKey},
		{"absent-in", absentIn},
		{"os-and-zone", osZone},
		{"zone-known-only-to-filter", zoneByFilter},
		{"zone-known-only-to-filter-one-pool", classZone},
	}
}

func withAnnotation(pod *v1.Pod, key, value string) *v1.Pod {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[key] = value
	return pod
}
