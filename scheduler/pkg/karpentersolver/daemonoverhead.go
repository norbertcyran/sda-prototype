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

// Adapted from sigs.k8s.io/karpenter v1.14.1 pkg/controllers/provisioning/scheduling/scheduler.go; see doc.go for what changed.

package karpentersolver

import (
	"cmp"
	"reflect"
	"slices"
	"strings"
	"unsafe"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/kubernetes/pkg/controller/daemon"
)

// DaemonOverheadGroup is a set of offerings of one pool on which the same
// DaemonSet pods would run.
type DaemonOverheadGroup struct {
	Offerings []*Offering
	// DaemonOverhead is the sum of those pods' requests, with
	// pods: <number of DaemonSet pods>; nil when none would run.
	DaemonOverhead v1.ResourceList
}

// daemonPod is a DaemonSet's pod as it would be created for a new node,
// prepared for the compatibility test.
type daemonPod struct {
	key      string // namespace/name of the DaemonSet
	requests v1.ResourceList
	pod      *v1.Pod
	// alternatives are the strict requirements once per required
	// node-affinity term (Karpenter drops the first term until one is left).
	alternatives []Requirements
}

func newDaemonPods(daemonSets []*appsv1.DaemonSet) []*daemonPod {
	pods := make([]*daemonPod, 0, len(daemonSets))
	for _, ds := range daemonSets {
		if ds.DeletionTimestamp != nil {
			continue
		}
		// NewPod shares slices with the DaemonSet; copy it so that nothing
		// here can write into an informer object.
		pod := daemon.NewPod(ds.DeepCopy(), "")
		pod.Name = ds.Name
		pods = append(pods, &daemonPod{
			key:          ds.Namespace + "/" + ds.Name,
			requests:     podRequests(pod),
			pod:          pod,
			alternatives: requirementAlternatives(pod),
		})
	}
	slices.SortFunc(pods, func(a, b *daemonPod) int { return cmp.Compare(a.key, b.key) })
	return pods
}

// requirementAlternatives returns the pod's strict requirements, once per
// required node-affinity term, in order.
func requirementAlternatives(pod *v1.Pod) []Requirements {
	na := pod.Spec.Affinity
	if na == nil || na.NodeAffinity == nil || na.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil ||
		len(na.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms) <= 1 {
		return []Requirements{NewStrictPodRequirements(pod)}
	}
	terms := na.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	alternatives := make([]Requirements, 0, len(terms))
	for i := range terms {
		reqs := NewLabelRequirements(pod.Spec.NodeSelector)
		reqs.Add(NewNodeSelectorRequirements(terms[i].MatchExpressions...).Values()...)
		alternatives = append(alternatives, reqs)
	}
	return alternatives
}

// buildDaemonOverheadGroups groups the pool's offerings by the DaemonSet pods
// that would run on them. The test runs once per distinct label set, since it
// depends only on the pool and the offering's shared Requirements.
func buildDaemonOverheadGroups(pool *Pool, daemonPods []*daemonPod, wellKnown sets.Set[string]) []DaemonOverheadGroup {
	var groups []DaemonOverheadGroup
	byPodSet := map[string]int{}
	byLabels := map[unsafe.Pointer]int{}
	for _, o := range pool.Offerings {
		id := mapID(o.Requirements)
		g, ok := byLabels[id]
		if !ok || id == nil {
			var compatible []*daemonPod
			for _, dp := range daemonPods {
				if isDaemonPodCompatible(pool, o, dp, wellKnown) {
					compatible = append(compatible, dp)
				}
			}
			key := podSetKey(compatible)
			if g, ok = byPodSet[key]; !ok {
				groups = append(groups, DaemonOverheadGroup{DaemonOverhead: daemonRequests(compatible)})
				g = len(groups)
				byPodSet[key] = g
			}
			byLabels[id] = g
		}
		o.group = g
		groups[g-1].Offerings = append(groups[g-1].Offerings, o)
	}
	return groups
}

// mapID identifies a Requirements map. The catalog shares one map per
// distinct label set, so equal IDs mean equal label sets.
func mapID(r Requirements) unsafe.Pointer {
	return reflect.ValueOf(r).UnsafePointer()
}

// podSetKey creates a deterministic key from a list of pods for grouping.
func podSetKey(pods []*daemonPod) string {
	keys := make([]string, len(pods))
	for i, p := range pods {
		keys[i] = p.key
	}
	return strings.Join(keys, ",")
}

func daemonRequests(pods []*daemonPod) v1.ResourceList {
	if len(pods) == 0 {
		return nil
	}
	total := v1.ResourceList{}
	for _, p := range pods {
		addInto(total, p.requests)
	}
	return total
}

// isDaemonPodCompatible determines if the daemon pod would run on a node of
// the offering. PreferNoSchedule taints are ignored (Karpenter adds a
// toleration for them); required node-affinity terms are tried in turn.
func isDaemonPodCompatible(pool *Pool, o *Offering, dp *daemonPod, wellKnown sets.Set[string]) bool {
	if err := Taints(pool.Taints).ToleratesHard(dp.pod); err != nil {
		return false
	}
	for _, podRequirements := range dp.alternatives {
		// We don't consider pod preferences for scheduling requirements since we know that pod preferences won't matter with Daemonset scheduling
		if pool.Requirements.IsCompatible(podRequirements, wellKnown) &&
			offeringMatches(pool, o, podRequirements) {
			return true
		}
	}
	return false
}
