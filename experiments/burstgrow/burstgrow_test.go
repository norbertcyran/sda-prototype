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
	"slices"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/experiments/internal/testkit"
)

func logOutcomes(t *testing.T, title string, policies []policy, outcomes []outcome) {
	t.Helper()
	table := testkit.Table{Header: []string{"policy", "claims", "sizes", "cost weight", "Filter calls", "decisions"}}
	for i, o := range outcomes {
		table.Add(policies[i].name, len(o.claims), o.shape(), fmt.Sprintf("%.3f", o.cost), o.filterCalls, testkit.Duration(o.elapsed))
	}
	table.Log(t, title)
}

// TestGrowthRulesOnSmallBursts compares the four growth rules on bursts of 4
// and 30 pods, on a catalog priced in proportion to size and on one where
// bigger machines cost more per CPU.
func TestGrowthRulesOnSmallBursts(t *testing.T) {
	type want struct {
		shape string
		cost  float64
	}
	// Indexed like growthPolicies: no growing, one pod ahead, always, full
	// node price per pod.
	wants := map[string]map[int][]want{
		linearPricing: {
			// Looking one pod ahead wins at 4 pods (1-CPU -> 2-CPU passes,
			// the 4th pod gets its own 1-CPU node); the full-node rule's
			// regret is confined to the last node of the burst.
			4: {{"4×1 CPU", 0.047}, {"1×1 + 1×2 CPU", 0.035}, {"1×4 CPU", 0.047}, {"1×4 CPU", 0.047}},
			// One pod ahead stalls on 2-CPU nodes: 2 -> 4 CPU for one pod
			// costs more than a 1-CPU node.
			30: {{"30×1 CPU", 0.355}, {"10×2 CPU", 0.236}, {"1×16 CPU", 0.189}, {"1×16 CPU", 0.189}},
		},
		sizePremium: {
			// With the premium, one pod ahead never grows at all.
			4:  {{"4×1 CPU", 0.047}, {"4×1 CPU", 0.047}, {"1×4 CPU", 0.051}, {"1×4 CPU", 0.051}},
			30: {{"30×1 CPU", 0.355}, {"30×1 CPU", 0.355}, {"1×16 CPU", 0.219}, {"1×4 + 1×12 CPU", 0.213}},
		},
	}
	for _, pricing := range []string{linearPricing, sizePremium} {
		w := newWorld(t, catalog{pricing, fastPools}, testkit.DefaultDaemonSets())
		for _, n := range []int{4, 30} {
			pods := burst(n)
			var outcomes []outcome
			for i, p := range growthPolicies {
				o := w.simulate(p, pods)
				w.check(t, p.name, pods, o)
				outcomes = append(outcomes, o)
				if want := wants[pricing][n][i]; o.shape() != want.shape || fmt.Sprintf("%.3f", o.cost) != fmt.Sprintf("%.3f", want.cost) {
					t.Errorf("%s, %d pods, %s: %s for %.3f, want %s for %.3f", pricing, n, p.name, o.shape(), o.cost, want.shape, want.cost)
				}
			}
			logOutcomes(t, fmt.Sprintf("%s; %d pods of 500m CPU, 1Gi", pricing, n), growthPolicies, outcomes)

			noGrowth, oneAhead, always, fullNode := outcomes[0], outcomes[1], outcomes[2], outcomes[3]
			// The full-node rule's only regret is the burst's last claim,
			// grown for pods that never came: at 4 pods with the size
			// premium it holds them on a 4-CPU node with room for 7. So it
			// may cost more than not growing, but by less than one of the
			// 1-CPU nodes it saves.
			if fullNode.cost > noGrowth.cost+epsilon && (n > 4 || fullNode.cost-noGrowth.cost >= noGrowth.claims[0].machine.price()) {
				t.Errorf("%s, %d pods: the full-node rule costs %.3f, more than not growing (%.3f)", pricing, n, fullNode.cost, noGrowth.cost)
			}
			if oneAhead.cost > noGrowth.cost+epsilon {
				t.Errorf("%s, %d pods: looking one pod ahead costs %.3f, more than not growing (%.3f)", pricing, n, oneAhead.cost, noGrowth.cost)
			}
			if pricing == sizePremium && fullNode.cost > always.cost+epsilon {
				t.Errorf("%s, %d pods: the full-node rule costs %.3f, more than always growing (%.3f)", pricing, n, fullNode.cost, always.cost)
			}
		}
	}
}

// TestHostPortsNeverShareAClaim places pods with host ports under every
// policy. Pods with the same host port must never share a claim, and a pod
// must not land where a DaemonSet pod already holds its port: Filter
// (NodePorts) decides on the claim's NodeInfo, which holds the DaemonSet
// pods, even when growth was chosen by arithmetic.
func TestHostPortsNeverShareAClaim(t *testing.T) {
	// An agent on pool-0 holds host port 9100, so pods asking for 9100 must
	// leave the cheapest pool.
	agent := testkit.DaemonSet("metrics-agent", "50m", map[string]string{sdav1alpha1.LabelPool: "pool-0"})
	agent.Spec.Template.Spec.Containers[0].Ports = []v1.ContainerPort{{HostPort: 9100, ContainerPort: 9100, Protocol: v1.ProtocolTCP}}
	w := newWorld(t, catalog{linearPricing, fastPools}, append(testkit.DefaultDaemonSets(), agent))

	var pods []*v1.Pod
	for i := range 120 {
		switch i % 4 {
		case 0:
			pods = append(pods, pod(fmt.Sprintf("web-port-%d", i), "500m", "1Gi", 8080))
		case 1:
			pods = append(pods, pod(fmt.Sprintf("exporter-%d", i), "250m", "512Mi", 9100))
		default:
			pods = append(pods, pod(fmt.Sprintf("web-%d", i), "500m", "1Gi", 0))
		}
	}
	var outcomes []outcome
	for _, p := range holdPolicies {
		o := w.simulate(p, pods)
		w.check(t, p.name, pods, o)
		outcomes = append(outcomes, o)
		withPort := map[int32]int{}
		for _, c := range o.claims {
			for _, port := range []int32{8080, 9100} {
				if slices.ContainsFunc(c.pods, func(pod *v1.Pod) bool { return hostPort(pod) == port }) {
					withPort[port]++
					if port == 9100 && c.machine.candidate.Pool == "pool-0" {
						t.Errorf("%s: claim %s in pool-0 has a pod on host port 9100, which the agent holds there", p.name, c.name)
					}
				}
			}
		}
		if withPort[8080] != 30 || withPort[9100] != 30 {
			t.Errorf("%s: %d claims with a pod on 8080 and %d on 9100, want 30 each", p.name, withPort[8080], withPort[9100])
		}
	}
	logOutcomes(t, "120 pods: a quarter on host port 8080, a quarter on 9100 (held by a DaemonSet on pool-0)", holdPolicies, outcomes)
}

func hostPort(pod *v1.Pod) int32 {
	for _, port := range pod.Spec.Containers[0].Ports {
		return port.HostPort
	}
	return 0
}

// TestMixedWorkloads runs every policy on bursts that aren't one
// Deployment: services of several sizes, pods with host ports, and both
// mixed.
func TestMixedWorkloads(t *testing.T) {
	w := newWorld(t, catalog{linearPricing, fastPools}, testkit.DefaultDaemonSets())

	var services, ports, mixed []*v1.Pod
	sizes := [][2]string{{"250m", "512Mi"}, {"500m", "1Gi"}, {"1", "2Gi"}, {"2", "4Gi"}}
	for i := range 100 {
		size := sizes[(i/2)%len(sizes)] // 50 owners, 2 replicas each
		services = append(services, pod(fmt.Sprintf("svc-%d", i), size[0], size[1], 0))
	}
	for i := range 50 {
		ports = append(ports, pod(fmt.Sprintf("port-%d", i), "500m", "1Gi", 8080))
	}
	for i := range 240 {
		if i%6 == 0 {
			mixed = append(mixed, pod(fmt.Sprintf("port-%d", i), "500m", "1Gi", 8080))
		} else {
			mixed = append(mixed, pod(fmt.Sprintf("web-%d", i), "500m", "1Gi", 0))
		}
	}

	for _, workload := range []struct {
		name string
		pods []*v1.Pod
		// minClaims is what host ports force: one claim per pod on 8080.
		minClaims int
	}{
		{"100 pods, 50 owners, 250m to 2 CPU", services, 1},
		{"50 pods with host port 8080", ports, 50},
		{"240 pods, every 6th with host port 8080", mixed, 40},
	} {
		var outcomes []outcome
		for _, p := range holdPolicies {
			o := w.simulate(p, workload.pods)
			w.check(t, workload.name+" / "+p.name, workload.pods, o)
			outcomes = append(outcomes, o)
			if len(o.claims) < workload.minClaims {
				t.Errorf("%s / %s: %d claims, want at least %d", workload.name, p.name, len(o.claims), workload.minClaims)
			}
		}
		logOutcomes(t, workload.name, holdPolicies, outcomes)

		// Every policy that grows costs no more than ordering the cheapest
		// node for each pod.
		baseline := outcomes[0]
		for i, p := range holdPolicies {
			if p.growth != noGrowth && outcomes[i].cost > baseline.cost+epsilon {
				t.Errorf("%s / %s: cost %.3f, more than not growing (%.3f)", workload.name, p.name, outcomes[i].cost, baseline.cost)
			}
		}
	}
}

// TestBurstOf2000 measures the 2,000-pod burst: how long PostFilter takes to
// decide every pod (median of 5 runs), the claims it orders and their cost,
// for the four growth rules on both catalogs.
func TestBurstOf2000(t *testing.T) {
	testkit.RequireFull(t)
	pods := burst(2000)
	for _, pricing := range []string{linearPricing, sizePremium} {
		w := newWorld(t, catalog{pricing, fullPools}, testkit.DefaultDaemonSets())
		var outcomes []outcome
		for _, p := range growthPolicies {
			var runs []outcome
			for range 5 {
				runs = append(runs, w.simulate(p, pods))
			}
			w.check(t, p.name, pods, runs[0])
			slices.SortFunc(runs, func(a, b outcome) int { return int(a.elapsed - b.elapsed) })
			outcomes = append(outcomes, runs[2])
		}
		table := testkit.Table{Header: []string{"policy", "claims", "sizes", "cost weight", "Filter calls", "decisions (median of 5)", "per pod"}}
		for i, o := range outcomes {
			table.Add(growthPolicies[i].name, len(o.claims), o.shape(), fmt.Sprintf("%.3f", o.cost), o.filterCalls, testkit.Duration(o.elapsed), testkit.Duration(o.elapsed/time.Duration(len(pods))))
		}
		table.Log(t, fmt.Sprintf("%s; 2,000 pods of 500m CPU, 1Gi; 10 broad pools × 968 types", pricing))

		if noGrowth, fullNode := outcomes[0], outcomes[3]; fullNode.cost > noGrowth.cost+epsilon {
			t.Errorf("%s: the full-node rule costs %.3f, more than not growing (%.3f)", pricing, fullNode.cost, noGrowth.cost)
		}
		for i, o := range outcomes {
			if growthPolicies[i].growth != growWhileFullNodeNoDearer && o.cost < outcomes[3].cost-epsilon {
				t.Errorf("%s: %s costs %.3f, less than the full-node rule (%.3f)", pricing, growthPolicies[i].name, o.cost, outcomes[3].cost)
			}
		}
	}
}

// TestBurstOf2000HoldAndBacklog runs the 2,000-pod burst under the policies
// that vary how long claims are held and how many pending pods a decision
// sees.
func TestBurstOf2000HoldAndBacklog(t *testing.T) {
	testkit.RequireFull(t)
	pods := burst(2000)
	w := newWorld(t, catalog{linearPricing, fullPools}, testkit.DefaultDaemonSets())
	var outcomes []outcome
	for _, p := range holdPolicies {
		o := w.simulate(p, pods)
		w.check(t, p.name, pods, o)
		outcomes = append(outcomes, o)
	}
	logOutcomes(t, fmt.Sprintf("%s; 2,000 pods of 500m CPU, 1Gi; one run each", linearPricing), holdPolicies, outcomes)
}
