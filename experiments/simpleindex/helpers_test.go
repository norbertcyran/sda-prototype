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

package simpleindex

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	resourcehelper "k8s.io/component-helpers/resource"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/experiments/internal/testkit"
	"example.com/sda-prototype/provider/pkg/config"
	"example.com/sda-prototype/provider/pkg/publish"
	"example.com/sda-prototype/scheduler/pkg/potentialcapacity"
)

// filter runs the real Filter plugins on candidates' virtual nodes, with the
// pods the DaemonSets would run there.
type filter struct {
	*testkit.Filter
	daemonSets []*appsv1.DaemonSet
}

func newFilter(tb testing.TB, daemonSets []*appsv1.DaemonSet) *filter {
	return &filter{Filter: testkit.NewFilter(tb), daemonSets: daemonSets}
}

// visit runs PreFilter for the pod, as the scheduling cycle does before
// PostFilter, and returns Filter on candidates' virtual nodes.
func (f *filter) visit(pod *v1.Pod) func(c *potentialcapacity.Candidate) bool {
	state := f.PreFilter(pod)
	return func(c *potentialcapacity.Candidate) bool {
		return f.Fits(state, pod, testkit.CandidateNodeInfo(nodeName(c), c, f.daemonSets))
	}
}

// nodeName names a candidate's virtual node. It's a valid label value, so
// pods can select it by hostname.
func nodeName(c *potentialcapacity.Candidate) string {
	return fmt.Sprintf("potential-%s-%s-%s-%s", c.Pool, c.InstanceType, c.Zone, c.CapacityType)
}

// bruteForce is what the plugin does without an index: the first candidate,
// cheapest first, whose allocatable holds the pod's requests and that Filter
// accepts. To keep it fast, it skips candidates whose labels fail the pod's
// required node affinity before building their DaemonSet pods; that check is
// NodeAffinity's own, so it skips nothing Filter would accept.
func bruteForce(candidates []*potentialcapacity.Candidate, pod *v1.Pod, visit func(c *potentialcapacity.Candidate) bool) *potentialcapacity.Candidate {
	requests := resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{})
	affinity := nodeaffinity.GetRequiredNodeAffinity(pod)
	for _, c := range candidates {
		if !fitsAllocatable(requests, c.Allocatable) {
			continue
		}
		if match, _ := affinity.Match(testkit.VirtualNode(nodeName(c), c)); match && visit(c) {
			return c
		}
	}
	return nil
}

func fitsAllocatable(requests, allocatable v1.ResourceList) bool {
	for name, request := range requests {
		if request.IsZero() {
			continue
		}
		if available, ok := allocatable[name]; !ok || available.Cmp(request) < 0 {
			return false
		}
	}
	return true
}

// sameAnswer reports whether the index's answer is as good as brute force's:
// both nil, or the same price and accepted by Filter. Ties in price may be
// broken differently.
func sameAnswer(got, want *potentialcapacity.Candidate, visit func(c *potentialcapacity.Candidate) bool) bool {
	if got == nil || want == nil {
		return got == want
	}
	return got.Price == want.Price && visit(got)
}

func describe(c *potentialcapacity.Candidate) string {
	if c == nil {
		return "none"
	}
	return c.String() + " at " + strconv.FormatFloat(c.Price, 'f', -1, 64)
}

func podJSON(pod *v1.Pod) string {
	data, err := json.Marshal(pod.Spec)
	if err != nil {
		return err.Error()
	}
	return string(data)
}

// randomSeed fixes the random catalogs and pods; change it to explore.
const randomSeed = 20261105

const (
	familyLabel                      = "example.com/family"
	genLabel                         = "example.com/gen"
	acceleratorLabel                 = "example.com/accelerator"
	localSSDLabel                    = "example.com/local-ssd"
	tierLabel                        = "example.com/tier"
	missingLabel                     = "example.com/missing"
	gpu              v1.ResourceName = "example.com/gpu"
)

// Label values the random catalogs set and the random pods select. "x" isn't
// an integer, so Gt and Lt never match it.
var labelValues = map[string][]string{
	familyLabel:                   {"std", "mem", "cpu"},
	genLabel:                      {"1", "2", "3", "x"},
	acceleratorLabel:              {"a100", "t4"},
	localSSDLabel:                 {"true"},
	tierLabel:                     {"a", "b"},
	v1.LabelTopologyZone:          {"z1", "z2", "z3"},
	sdav1alpha1.LabelCapacityType: {"on-demand", "spot"},
	sdav1alpha1.LabelPool:         {"p0", "p1", "p2", "p3", "p4", "missing"},
	missingLabel:                  {"v"},
}

var poolTaints = []v1.Taint{
	{Key: "dedicated", Value: "gpu", Effect: v1.TaintEffectNoSchedule},
	{Key: "spot", Value: "true", Effect: v1.TaintEffectNoExecute},
	{Key: "soft", Value: "x", Effect: v1.TaintEffectPreferNoSchedule},
	{Key: "team", Value: "a", Effect: v1.TaintEffectNoSchedule},
}

func pick[T any](rng *rand.Rand, values ...T) T {
	return values[rng.IntN(len(values))]
}

// subset returns a random subset of values, non-empty if nonEmpty is set.
func subset[T any](rng *rand.Rand, values []T, nonEmpty bool) []T {
	for {
		var s []T
		for _, v := range values {
			if rng.IntN(2) == 0 {
				s = append(s, v)
			}
		}
		if len(s) > 0 || !nonEmpty {
			return s
		}
	}
}

// randomCatalog publishes up to five pools over up to eleven instance types
// with random zones, capacity types, taints, reserved CPU and labels, and
// folds them into the scheduler's catalog. Prices come from a few values, so
// ties are common. Some pools set a label key instance types set too, which
// the index must leave to Filter; some types have GPUs.
func randomCatalog(tb testing.TB, rng *rand.Rand) (catalog *potentialcapacity.Catalog, ambiguousPools int) {
	tb.Helper()
	cfg := &config.Config{Zones: labelValues[v1.LabelTopologyZone]}
	var names []string
	for i := range 2 + rng.IntN(10) {
		name := fmt.Sprintf("t%d", i)
		names = append(names, name)
		cfg.InstanceTypes = append(cfg.InstanceTypes, config.InstanceType{
			Name:   name,
			CPU:    *resource.NewQuantity(pick[int64](rng, 1, 2, 4, 8, 16, 32), resource.DecimalSI),
			Memory: *resource.NewQuantity(pick[int64](rng, 2, 4, 16, 64)<<30, resource.BinarySI),
			Pods:   pick[int64](rng, 1, 3, 110, 110, 110),
			Price:  pick(rng, 0.1, 0.2, 0.3, 0.5, 0.8),
		})
	}
	capacityTypes := []config.CapacityType{{Name: "on-demand", PriceMultiplier: 1}, {Name: "spot", PriceMultiplier: 0.3}}
	for p := range 1 + rng.IntN(5) {
		pool := config.Pool{
			Name:          fmt.Sprintf("p%d", p),
			InstanceTypes: subset(rng, names, true),
			Zones:         subset(rng, cfg.Zones, true),
			CapacityTypes: subset(rng, capacityTypes, true),
			Taints:        subset(rng, poolTaints, false),
			Reserved:      v1.ResourceList{v1.ResourceCPU: *resource.NewMilliQuantity(pick[int64](rng, 0, 100, 900), resource.DecimalSI)},
			Labels:        map[string]string{},
		}
		if rng.IntN(2) == 0 {
			pool.Labels[tierLabel] = pick(rng, labelValues[tierLabel]...)
		}
		if rng.IntN(4) == 0 {
			pool.Labels[genLabel] = pick(rng, labelValues[genLabel]...)
			ambiguousPools++
		}
		if rng.IntN(10) == 0 {
			// The virtual node's name replaces it.
			pool.Labels[v1.LabelHostname] = "template-host"
		}
		cfg.Pools = append(cfg.Pools, pool)
	}
	objects, err := (&publish.Factorized{Config: cfg}).Desired()
	if err != nil {
		tb.Fatal(err)
	}
	gpus := map[string]resource.Quantity{}
	for _, it := range objects.InstanceTypes {
		it.Spec.Labels[familyLabel] = pick(rng, labelValues[familyLabel]...)
		it.Spec.Labels[genLabel] = pick(rng, labelValues[genLabel]...)
		if rng.IntN(3) == 0 {
			it.Spec.Labels[localSSDLabel] = "true"
		}
		if rng.IntN(3) == 0 {
			gpus[it.Name] = *resource.NewQuantity(pick[int64](rng, 1, 2, 4), resource.DecimalSI)
			it.Spec.Capacity[gpu] = gpus[it.Name]
			it.Spec.Labels[acceleratorLabel] = pick(rng, labelValues[acceleratorLabel]...)
		}
	}
	for _, pool := range objects.CapacityPools {
		for _, entry := range pool.Status.InstanceTypes {
			if n, ok := gpus[entry.Name]; ok {
				entry.Allocatable[gpu] = n
			}
		}
	}
	catalog, err = testkit.Catalog(objects)
	if err != nil {
		tb.Fatal(err)
	}
	return catalog, ambiguousPools
}

// randomDaemonSets returns up to four DaemonSets scoped in the ways the index
// counts (everywhere, by a pool label, by a type label, avoiding some taints)
// and in the ways it leaves to Filter (by zone, by a key both types and pools
// set, by two alternative terms, by node name).
func randomDaemonSets(rng *rand.Rand, candidates []*potentialcapacity.Candidate) []*appsv1.DaemonSet {
	var daemonSets []*appsv1.DaemonSet
	for i := range rng.IntN(5) {
		ds := testkit.DaemonSet(fmt.Sprintf("ds-%d", i), pick(rng, "100m", "1", "3"), nil)
		spec := &ds.Spec.Template.Spec
		switch rng.IntN(8) {
		case 0:
			spec.NodeSelector = map[string]string{sdav1alpha1.LabelPool: pick(rng, labelValues[sdav1alpha1.LabelPool]...)}
		case 1:
			spec.NodeSelector = map[string]string{tierLabel: pick(rng, labelValues[tierLabel]...)}
		case 2:
			spec.NodeSelector = map[string]string{familyLabel: pick(rng, labelValues[familyLabel]...)}
		case 3:
			spec.NodeSelector = map[string]string{v1.LabelTopologyZone: pick(rng, labelValues[v1.LabelTopologyZone]...)}
		case 4:
			spec.NodeSelector = map[string]string{genLabel: pick(rng, labelValues[genLabel]...)}
		case 5:
			spec.Affinity = requiredTerms(
				testkit.Term(testkit.In(familyLabel, pick(rng, labelValues[familyLabel]...))),
				testkit.Term(testkit.In(tierLabel, pick(rng, labelValues[tierLabel]...))))
		case 6:
			spec.Affinity = requiredTerms(v1.NodeSelectorTerm{MatchFields: []v1.NodeSelectorRequirement{{
				Key: metav1.ObjectNameField, Operator: v1.NodeSelectorOpNotIn, Values: []string{nodeName(pick(rng, candidates...))},
			}}})
		}
		if rng.IntN(3) == 0 {
			// Only the tolerations every daemon pod gets: pools with
			// NoSchedule or NoExecute taints don't run it.
			spec.Tolerations = nil
		}
		if rng.IntN(5) == 0 {
			spec.NodeSelector = map[string]string{acceleratorLabel: pick(rng, labelValues[acceleratorLabel]...)}
			spec.Containers[0].Resources.Requests[gpu] = resource.MustParse("1")
		}
		daemonSets = append(daemonSets, ds)
	}
	return daemonSets
}

func requiredTerms(terms ...v1.NodeSelectorTerm) *v1.Affinity {
	return &v1.Affinity{NodeAffinity: &v1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{NodeSelectorTerms: terms}}}
}

// randomPod returns a pod with random requests, tolerations, node selector
// and required node affinity, including malformed requirements, selection on
// the hostname and node name affinity to random candidates.
func randomPod(rng *rand.Rand, candidates []*potentialcapacity.Candidate) *v1.Pod {
	requests := v1.ResourceList{}
	if rng.IntN(5) > 0 {
		requests[v1.ResourceCPU] = resource.MustParse(pick(rng, "100m", "500m", "1", "3", "7", "15", "31", "64"))
	}
	if rng.IntN(2) == 0 {
		requests[v1.ResourceMemory] = resource.MustParse(pick(rng, "512Mi", "3Gi", "15Gi", "60Gi"))
	}
	if rng.IntN(5) == 0 {
		requests[gpu] = resource.MustParse(pick(rng, "1", "2"))
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", UID: types.UID("uid-p")},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name:      "c",
			Resources: v1.ResourceRequirements{Requests: requests},
		}}},
	}
	if rng.IntN(10) == 0 {
		pod.Spec.InitContainers = []v1.Container{{
			Name:      "init",
			Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(pick(rng, "2", "20"))}},
		}}
	}
	if rng.IntN(10) == 0 {
		pod.Spec.Overhead = v1.ResourceList{v1.ResourceCPU: resource.MustParse("250m")}
	}
	if rng.IntN(10) == 0 {
		pod.Spec.Resources = &v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(pick(rng, "1", "8"))}}
	}
	pod.Spec.Tolerations = subset(rng, []v1.Toleration{
		{Operator: v1.TolerationOpExists},
		{Key: "dedicated", Operator: v1.TolerationOpEqual, Value: "gpu", Effect: v1.TaintEffectNoSchedule},
		{Key: "spot", Operator: v1.TolerationOpExists},
		{Key: "team", Operator: v1.TolerationOpEqual, Value: "b"},
		{Key: "dedicated", Operator: v1.TolerationOpExists, Effect: v1.TaintEffectNoExecute},
	}, false)
	// Sparser than the rest, so that most pods aren't confined to a few nodes.
	if rng.IntN(3) > 0 && len(pod.Spec.Tolerations) > 0 {
		pod.Spec.Tolerations = pod.Spec.Tolerations[:1]
	}

	keys := []string{familyLabel, genLabel, acceleratorLabel, localSSDLabel, tierLabel,
		v1.LabelTopologyZone, sdav1alpha1.LabelCapacityType, sdav1alpha1.LabelPool, missingLabel}
	value := func(key string) string {
		if key == v1.LabelHostname {
			return pick(rng, "template-host", nodeName(pick(rng, candidates...)))
		}
		return pick(rng, labelValues[key]...)
	}
	randomKey := func() string {
		if rng.IntN(15) == 0 {
			return v1.LabelHostname
		}
		return pick(rng, keys...)
	}
	if rng.IntN(3) == 0 {
		pod.Spec.NodeSelector = map[string]string{}
		for range 1 + rng.IntN(2) {
			key := randomKey()
			pod.Spec.NodeSelector[key] = value(key)
		}
	}
	if rng.IntN(3) == 0 {
		var terms []v1.NodeSelectorTerm
		for range 1 + rng.IntN(3) {
			var term v1.NodeSelectorTerm
			if rng.IntN(10) > 0 {
				for range 1 + rng.IntN(3) {
					key := randomKey()
					r := v1.NodeSelectorRequirement{Key: key, Operator: pick(rng,
						v1.NodeSelectorOpIn, v1.NodeSelectorOpNotIn, v1.NodeSelectorOpExists,
						v1.NodeSelectorOpDoesNotExist, v1.NodeSelectorOpGt, v1.NodeSelectorOpLt)}
					switch r.Operator {
					case v1.NodeSelectorOpIn, v1.NodeSelectorOpNotIn:
						// Sometimes no values, which doesn't parse.
						for range rng.IntN(3) {
							r.Values = append(r.Values, value(key))
						}
					case v1.NodeSelectorOpGt, v1.NodeSelectorOpLt:
						r.Values = []string{pick(rng, "0", "1", "2", "3", "x")}
					}
					term.MatchExpressions = append(term.MatchExpressions, r)
				}
			}
			if rng.IntN(10) == 0 {
				term.MatchFields = []v1.NodeSelectorRequirement{{
					Key:      metav1.ObjectNameField,
					Operator: pick(rng, v1.NodeSelectorOpIn, v1.NodeSelectorOpNotIn),
					Values:   []string{nodeName(pick(rng, candidates...))},
				}}
			}
			terms = append(terms, term)
		}
		pod.Spec.Affinity = requiredTerms(terms...)
	}
	return pod
}
