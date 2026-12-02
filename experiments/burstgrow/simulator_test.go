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

package burstgrow

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"

	"example.com/sda-prototype/experiments/internal/testkit"
	"example.com/sda-prototype/provider/pkg/config"
	"example.com/sda-prototype/provider/pkg/publish"
	"example.com/sda-prototype/scheduler/pkg/potentialcapacity"
)

// epsilon absorbs float rounding when prices are compared.
const epsilon = 1e-12

// Catalog pricings compared by the experiments.
const (
	linearPricing = "price proportional to size"
	sizePremium   = "bigger machines cost 4% more per CPU with each doubling"
)

// Catalog sizes. Every decision of the fast tests happens in the first two
// pools, so they use 3 pools (the last one dedicated) and decide exactly as
// on 10; the measurements use 10, where walking the candidates costs what
// it would.
const (
	fastPools = 3
	fullPools = 10
)

// catalog is a pricing over a number of broad pools.
type catalog struct {
	pricing string
	pools   int
}

// config is the catalog's broad pools over 968 instance types, priced
// linearly or with a size premium.
func (c catalog) config() *config.Config {
	cfg := testkit.Scale{Pools: c.pools, Kind: testkit.Broad}.Config()
	if c.pricing == sizePremium {
		for i := range cfg.InstanceTypes {
			it := &cfg.InstanceTypes[i]
			it.Price = math.Round(it.Price*(1+0.04*math.Log2(float64(it.CPU.Value())))*1e4) / 1e4
		}
	}
	return cfg
}

// candidatesByCatalog caches each catalog's candidates, cheapest first:
// rendering them is most of a fast test's time under -race.
var candidatesByCatalog = map[catalog][]*potentialcapacity.Candidate{}

func (c catalog) candidates(tb testing.TB) []*potentialcapacity.Candidate {
	tb.Helper()
	if cached, ok := candidatesByCatalog[c]; ok {
		return cached
	}
	objects, err := (&publish.Factorized{Config: c.config()}).Desired()
	if err != nil {
		tb.Fatal(err)
	}
	cat, err := testkit.Catalog(objects)
	if err != nil {
		tb.Fatal(err)
	}
	candidatesByCatalog[c] = cat.Candidates()
	return candidatesByCatalog[c]
}

// machine is one possible node: a candidate with its allocatable and the
// requests of the DaemonSet pods it would run, in plain numbers so ranking
// options costs no allocation.
type machine struct {
	candidate *potentialcapacity.Candidate
	cpu       int64 // allocatable milliCPU
	memory    int64 // allocatable bytes
	pods      int64 // allocatable pod count
	ladder    ladderKey

	// The DaemonSet pods' requests, computed on first use.
	overheadKnown bool
	daemonCPU     int64
	daemonMemory  int64
	daemonPods    int64
}

func (m *machine) price() float64 { return m.candidate.Price }

func (m *machine) cpus() int64 { return m.candidate.Capacity.Cpu().Value() }

// ladderKey is a pool and a place: a claim grows only among the instance
// types of its own pool, in its own zone and capacity type.
type ladderKey struct{ pool, zone, capacityType string }

// world is a catalog, its DaemonSets and the scheduler's Filter.
type world struct {
	tb         testing.TB
	filter     *testkit.Filter
	daemonSets []*appsv1.DaemonSet
	// machines are every candidate, cheapest first.
	machines []*machine
	// ladders are the machines of each pool and place, cheapest first.
	ladders map[ladderKey][]*machine
}

func newWorld(tb testing.TB, c catalog, daemonSets []*appsv1.DaemonSet) *world {
	tb.Helper()
	w := &world{tb: tb, filter: testkit.NewFilter(tb), daemonSets: daemonSets, ladders: map[ladderKey][]*machine{}}
	for _, c := range c.candidates(tb) {
		m := &machine{
			candidate: c,
			cpu:       c.Allocatable.Cpu().MilliValue(),
			memory:    c.Allocatable.Memory().Value(),
			pods:      c.Allocatable.Pods().Value(),
			ladder:    ladderKey{c.Pool, c.Zone, c.CapacityType},
		}
		w.machines = append(w.machines, m)
		w.ladders[m.ladder] = append(w.ladders[m.ladder], m)
	}
	return w
}

// overhead fills in the DaemonSet pods' requests on the machine.
func (w *world) overhead(m *machine) *machine {
	if !m.overheadKnown {
		requested := framework.NewNodeInfo(testkit.DaemonPods(w.daemonSets, testkit.VirtualNode("overhead", m.candidate))...)
		m.daemonCPU, m.daemonMemory, m.daemonPods = requested.Requested.MilliCPU, requested.Requested.Memory, int64(len(requested.Pods))
		m.overheadKnown = true
	}
	return m
}

// capacity is how many more pods with these requests fit the machine next to
// its DaemonSet pods and occupants that request usedCPU and usedMemory. It's
// arithmetic, so it only ranks options; Filter decides.
func (w *world) capacity(m *machine, r requests, occupants int, usedCPU, usedMemory int64) int {
	w.overhead(m)
	n := m.pods - m.daemonPods - int64(occupants)
	if r.cpu > 0 {
		n = min(n, (m.cpu-m.daemonCPU-usedCPU)/r.cpu)
	}
	if r.memory > 0 {
		n = min(n, (m.memory-m.daemonMemory-usedMemory)/r.memory)
	}
	return int(max(n, 0))
}

// nodeInfo is a claim's node as the machine: its DaemonSet pods and the
// given occupants.
func (w *world) nodeInfo(name string, m *machine, occupants ...*v1.Pod) *framework.NodeInfo {
	node := testkit.VirtualNode(name, m.candidate)
	nodeInfo := framework.NewNodeInfo(append(testkit.DaemonPods(w.daemonSets, node), occupants...)...)
	nodeInfo.SetNode(node)
	return nodeInfo
}

// cheapest walks the candidates cheapest first and returns the first that
// passes Filter for the pod alone. Arithmetic skips machines that are too
// small without a Filter call.
func (w *world) cheapest(state fwk.CycleState, pod *v1.Pod, r requests) *machine {
	for _, m := range w.machines {
		if r.cpu > m.cpu || r.memory > m.memory {
			continue
		}
		if w.capacity(m, r, 0, 0, 0) == 0 {
			continue
		}
		if w.filter.Fits(state, pod, w.nodeInfo("new", m)) {
			return m
		}
	}
	return nil
}

// requests are a pod's CPU and memory requests.
type requests struct{ cpu, memory int64 }

func requestsOf(pod *v1.Pod) requests {
	r := framework.NewNodeInfo(pod).Requested
	return requests{r.MilliCPU, r.Memory}
}

// room is a cheap necessary condition for the pod to fit next to what the
// node already holds, so full claims cost no Filter call.
func room(nodeInfo *framework.NodeInfo, r requests) bool {
	a, used := nodeInfo.Allocatable, nodeInfo.Requested
	return len(nodeInfo.Pods)+1 <= a.AllowedPodNumber &&
		r.cpu <= a.MilliCPU-used.MilliCPU &&
		r.memory <= a.Memory-used.Memory
}

// growth is how PostFilter grows a claim that hasn't launched yet.
type growth int

const (
	// noGrowth orders a new node whenever a pod fits no claim.
	noGrowth growth = iota
	// growIfNoDearer grows to the type with the lowest added price per pod
	// served, if that is no more than a new node costs per pod. With one
	// pod in view it looks one pod ahead: grown <= current + a node for
	// this pod.
	growIfNoDearer
	// alwaysGrow grows the oldest held claim to the smallest type that
	// takes the pod, whatever a new node would cost.
	alwaysGrow
	// growWhileFullNodeNoDearer grows a held claim to the smallest type that
	// takes the pod only if that type's price per pod, when full of pods
	// like this one, is no worse than the current type's. It is the proposed
	// growth rule.
	growWhileFullNodeNoDearer
)

// policy is one way to decide a burst.
type policy struct {
	name   string
	growth growth
	// hold is how many pods are processed after a claim is created before it
	// launches; until then it may grow.
	hold int
	// backlog is how many pods, the current one included, are pending and
	// visible when a pod is processed: the demand a decision may count on.
	backlog int
}

// growthPolicies are the four growth rules, with claims held for 100 pods
// and one pod in view.
var growthPolicies = []policy{
	{"no growing: cheapest node for each pod", noGrowth, 0, 1},
	{"grow only if the grown node costs no more than current + a node for this pod", growIfNoDearer, 100, 1},
	{"always grow", alwaysGrow, 100, 1},
	{"grow while the price per pod of a full node doesn't get worse", growWhileFullNodeNoDearer, 100, 1},
}

// holdPolicies vary how long claims are held and how many pending pods a
// decision sees.
var holdPolicies = []policy{
	{"no growing: cheapest node for each pod", noGrowth, 0, 1},
	{"grow only if no dearer than a new node", growIfNoDearer, 100, 1},
	{"size new claims for 50 waiting pods, no growing", noGrowth, 0, 50},
	{"grow by cost per pod, 5 pods waiting", growIfNoDearer, 100, 5},
	{"grow by cost per pod, 50 pods waiting", growIfNoDearer, 100, 50},
	{"always grow, claim launches after 20 pods", alwaysGrow, 20, 1},
	{"always grow, claim launches after 100 pods", alwaysGrow, 100, 1},
	{"always grow, claim launches after 1,000 pods", alwaysGrow, 1000, 1},
	{"grow while a full node's price per pod doesn't get worse", growWhileFullNodeNoDearer, 100, 1},
}

// claim is a node being planned.
type claim struct {
	name    string
	machine *machine
	pods    []*v1.Pod
	// usedCPU and usedMemory are what the pods request.
	usedCPU, usedMemory int64
	born                int
	grown               int
	nodeInfo            *framework.NodeInfo
}

func (c *claim) add(pod *v1.Pod, r requests) {
	c.pods = append(c.pods, pod)
	c.usedCPU += r.cpu
	c.usedMemory += r.memory
	c.nodeInfo.AddPod(pod)
}

// outcome is what a policy decided for a burst.
type outcome struct {
	claims      []*claim
	filterCalls int64
	cost        float64
	elapsed     time.Duration
}

// shape is the claims' sizes, e.g. "1×4 + 21×48 CPU".
func (o outcome) shape() string {
	counts := map[int64]int{}
	for _, c := range o.claims {
		counts[c.machine.cpus()]++
	}
	var parts []string
	for _, cpus := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%d×%d", counts[cpus], cpus))
	}
	return strings.Join(parts, " + ") + " CPU"
}

type simulator struct {
	*world
	policy
	claims []*claim
}

// simulate decides the pods one by one, in order, as PostFilter would when
// none of them fits a real node.
func (w *world) simulate(p policy, pods []*v1.Pod) outcome {
	s := &simulator{world: w, policy: p}
	calls := w.filter.Calls()
	start := time.Now()
	for i, pod := range pods {
		s.place(i, pod, min(p.backlog, len(pods)-i))
	}
	o := outcome{claims: s.claims, elapsed: time.Since(start), filterCalls: w.filter.Calls() - calls}
	for _, c := range s.claims {
		o.cost += c.machine.price()
	}
	return o
}

// place decides one pod: join a claim, grow a held claim, or order a new
// node. Every choice is confirmed by Filter on the claim's NodeInfo with its
// DaemonSet pods and occupants, so fit is cumulative.
func (s *simulator) place(i int, pod *v1.Pod, waiting int) {
	state := s.filter.PreFilter(pod)
	r := requestsOf(pod)

	// 1. Join a claim that has room, oldest first.
	for _, c := range s.claims {
		if room(c.nodeInfo, r) && s.filter.Fits(state, pod, c.nodeInfo) {
			c.add(pod, r)
			return
		}
	}

	// The cheapest new node for this pod alone.
	cheapest := s.cheapest(state, pod, r)
	if cheapest == nil {
		s.tb.Fatalf("pod %s fits no machine", pod.Name)
	}
	ladder := s.ladders[cheapest.ladder]

	// Demand: the waiting pods like this one, if two of them can share a
	// node at all. One Filter call on the largest machine already holding a
	// copy of the pod answers that (host ports, anti-affinity to itself).
	demand := 1
	if waiting > 1 && s.filter.Fits(state, pod, s.nodeInfo("probe", ladder[len(ladder)-1], pod)) {
		demand = waiting
	}

	// 2. A new claim sized for the demand: the type with the lowest price
	// per pod served.
	newMachine, newCost := cheapest, cheapest.price()
	if demand > 1 {
		for _, m := range ladder {
			if k := min(s.capacity(m, r, 0, 0, 0), demand); k > 0 && m.price()/float64(k) < newCost-epsilon {
				newMachine, newCost = m, m.price()/float64(k)
			}
		}
	}

	// 3. Grow a held claim in place.
	if s.growth != noGrowth {
		var best *claim
		var bestMachine *machine
		bestCost := 0.0
		for _, c := range s.claims {
			if i-c.born >= s.hold {
				continue // Launched: its shape is final.
			}
			m, cost, ok := s.step(c, r, demand)
			if ok && (best == nil || s.growth == growIfNoDearer && cost < bestCost-epsilon) {
				best, bestMachine, bestCost = c, m, cost
			}
		}
		if best != nil && bestCost <= newCost+epsilon {
			nodeInfo := s.nodeInfo(best.name, bestMachine, best.pods...)
			if s.filter.Fits(state, pod, nodeInfo) {
				best.machine, best.nodeInfo = bestMachine, nodeInfo
				best.add(pod, r)
				best.grown++
				return
			}
		}
	}

	c := &claim{name: fmt.Sprintf("claim-%d", len(s.claims)), born: i, machine: newMachine}
	c.nodeInfo = s.nodeInfo(c.name, newMachine)
	// The sized type was chosen by arithmetic: Filter has the last word.
	if !s.filter.Fits(state, pod, c.nodeInfo) {
		s.tb.Fatalf("pod %s doesn't fit the sized machine %s", pod.Name, newMachine.candidate)
	}
	c.add(pod, r)
	s.claims = append(s.claims, c)
}

// step is the growth of a claim the policy would consider for the pod, with
// its added price per pod served.
func (s *simulator) step(c *claim, r requests, demand int) (*machine, float64, bool) {
	var best *machine
	bestCost := 0.0
	for _, m := range s.ladders[c.machine.ladder] {
		if m.price() <= c.machine.price() {
			continue
		}
		k := min(s.capacity(m, r, len(c.pods), c.usedCPU, c.usedMemory), demand)
		if k == 0 {
			continue
		}
		switch s.growth {
		case alwaysGrow:
			// The smallest step that takes the pod.
			return m, 0, true
		case growWhileFullNodeNoDearer:
			// The smallest step that takes the pod, if a full node of that
			// type is no dearer per pod.
			was, now := s.capacity(c.machine, r, 0, 0, 0), s.capacity(m, r, 0, 0, 0)
			return m, 0, was > 0 && m.price()/float64(now) <= c.machine.price()/float64(was)+epsilon
		default:
			if cost := (m.price() - c.machine.price()) / float64(k); best == nil || cost < bestCost-epsilon {
				best, bestCost = m, cost
			}
		}
	}
	return best, bestCost, best != nil
}

// check verifies an outcome: every pod is on exactly one claim, no claim is
// overcommitted, and no two pods of a claim, DaemonSet pods included, share
// a host port.
func (w *world) check(tb testing.TB, what string, pods []*v1.Pod, o outcome) {
	tb.Helper()
	placed := map[string]int{}
	for _, c := range o.claims {
		info := w.nodeInfo(c.name, c.machine, c.pods...)
		if info.Requested.MilliCPU > info.Allocatable.MilliCPU || info.Requested.Memory > info.Allocatable.Memory || len(info.Pods) > info.Allocatable.AllowedPodNumber {
			tb.Errorf("%s: claim %s (%s) is overcommitted", what, c.name, c.machine.candidate)
		}
		ports := map[int32]string{}
		for _, podInfo := range info.Pods {
			pod := podInfo.GetPod()
			placed[pod.Name]++
			for _, container := range pod.Spec.Containers {
				for _, port := range container.Ports {
					if port.HostPort == 0 {
						continue
					}
					if other, ok := ports[port.HostPort]; ok {
						tb.Errorf("%s: claim %s has %s and %s on host port %d", what, c.name, other, pod.Name, port.HostPort)
					}
					ports[port.HostPort] = pod.Name
				}
			}
		}
	}
	for _, pod := range pods {
		if placed[pod.Name] != 1 {
			tb.Errorf("%s: pod %s is on %d claims, want 1", what, pod.Name, placed[pod.Name])
		}
	}
}

// pod is a test pod with CPU and memory requests and, unless 0, a host port.
func pod(name, cpu, memory string, hostPort int32) *v1.Pod {
	p := testkit.Pod(name, cpu, memory)
	if hostPort != 0 {
		p.Spec.Containers[0].Ports = []v1.ContainerPort{{HostPort: hostPort, ContainerPort: hostPort, Protocol: v1.ProtocolTCP}}
	}
	return p
}

// burst is n identical pods of 500m CPU and 1Gi.
func burst(n int) []*v1.Pod {
	pods := make([]*v1.Pod, n)
	for i := range pods {
		pods[i] = pod(fmt.Sprintf("web-%d", i), "500m", "1Gi", 0)
	}
	return pods
}
