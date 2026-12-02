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

package whatif

import (
	"fmt"
	"slices"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// spreadWorld is three zones with one node each and two web pods per zone.
// Only the node in zone a has room for more. New nodes are tried in zones b,
// c, a, in that order.
func spreadWorld(t *testing.T, d design) *world {
	w := newWorld(t, d, "web", "zone-b", "zone-c", "zone-a")
	for _, zone := range []string{"a", "b", "c"} {
		node := newNode("real-"+zone, "zone-"+zone)
		w.nodes = append(w.nodes, node)
		for i := range 2 {
			w.bound = append(w.bound, newPod(fmt.Sprintf("web-%s%d", zone, i), "web", node.Name))
		}
		if zone != "a" {
			w.bound = append(w.bound, filler("filler-"+zone, node.Name, "7500m"))
		}
	}
	w.rule = func(w *world, pod *v1.Pod, nodeName string) string {
		if pod.Labels["app"] != "web" {
			return ""
		}
		counts := w.counts()
		least := slices.Min(slices.Collect(func(yield func(int) bool) {
			for _, n := range counts {
				if !yield(n) {
					return
				}
			}
		}))
		zone := w.zoneOf(nodeName)
		if skew := counts[zone] - least; skew > 1 {
			return fmt.Sprintf("%s in %s makes the zone skew %d > maxSkew 1 (%s)", pod.Name, zone, skew, w.countsString())
		}
		return ""
	}
	return w
}

func spreadPod(name string) *v1.Pod {
	p := newPod(name, "web", "")
	p.Spec.TopologySpreadConstraints = []v1.TopologySpreadConstraint{{
		MaxSkew: 1, TopologyKey: v1.LabelTopologyZone, WhenUnsatisfiable: v1.DoNotSchedule,
		LabelSelector: selectApp("web"),
	}}
	return p
}

// runSpread plays pod-1..pod-4 with a hard zone spread. pod-1 fits the real
// node in zone a; pod-2 and pod-3 need new nodes; pod-4 is the pod that
// could be bound on the strength of pod-2 and pod-3. If claimFails, the first
// claim fails before any node arrives.
func runSpread(t *testing.T, d design, claimFails bool) *world {
	w := spreadWorld(t, d)
	for i := 1; i <= 4; i++ {
		w.schedule(spreadPod(fmt.Sprintf("pod-%d", i)))
	}
	w.logf("-- all four pods have had one attempt: %s", w.summary())
	if claimFails && len(w.claims) > 0 {
		w.fail(w.claims[0])
	}
	w.settle()
	return w
}

type outcome struct {
	counts            string
	created, rejected int
	pending           []string
}

func checkOutcome(t *testing.T, w *world, want outcome) {
	t.Helper()
	got := outcome{w.countsString(), w.created, w.rejectedOnArrival, w.pendingNames()}
	if got.counts != want.counts || got.created != want.created || got.rejected != want.rejected || !slices.Equal(got.pending, want.pending) {
		t.Errorf("design %s: got %+v, want %+v", w.design, got, want)
	}
}

// TestSpreadNeverViolatedWhenClaimSucceeds: under what-if, pod-4 waits on the
// real node in zone a instead of binding at 4/2/2, and binds once pod-2 and
// pod-3 run. Counting in-flight pods binds pod-4 at skew 2.
func TestSpreadNeverViolatedWhenClaimSucceeds(t *testing.T) {
	for _, d := range designs {
		t.Run(string(d), func(t *testing.T) {
			w := runSpread(t, d, false)
			w.report(d == counted)
			if d == whatIf || d == whatIfTwoPass {
				checkOutcome(t, w, outcome{counts: "a=4 b=3 c=3", created: 2})
			}
		})
	}
}

// TestSpreadNeverViolatedWhenClaimFails: the claim in zone b fails and zone b
// is out of stock. Under what-if, pod-4 never binds on the promise of pod-2:
// it stays pending with pod-2, at 3/2/3. Counting in-flight pods leaves the
// cluster at skew 2 for good.
func TestSpreadNeverViolatedWhenClaimFails(t *testing.T) {
	for _, d := range designs {
		t.Run(string(d), func(t *testing.T) {
			w := runSpread(t, d, true)
			w.report(d == counted)
			if d == whatIf || d == whatIfTwoPass {
				checkOutcome(t, w, outcome{counts: "a=3 b=2 c=3", created: 2, pending: []string{"pod-2", "pod-4"}})
			}
		})
	}
}

// TestInterPodAffinityNeverViolated is required pod affinity where the pod to
// be near is itself in flight: cache-1 has a claim in zone b, and web-1 must
// run in a zone with a cache pod. web-1 fits the real node in zone b. No
// other zone has stock for cache nodes.
//
// Counting the in-flight cache pod binds web-1 at once, next to no cache pod:
// a violation even if the claim later succeeds, and a permanent one if it
// fails. Under what-if, web-1 waits on real-b and binds only after cache-1
// runs.
func TestInterPodAffinityNeverViolated(t *testing.T) {
	for _, claimFails := range []bool{false, true} {
		for _, d := range designs {
			t.Run(fmt.Sprintf("%s/claim-fails=%v", d, claimFails), func(t *testing.T) {
				w := newWorld(t, d, "cache")
				for _, zone := range []string{"a", "b", "c"} {
					w.nodes = append(w.nodes, newNode("real-"+zone, "zone-"+zone))
				}
				w.rule = func(w *world, pod *v1.Pod, nodeName string) string {
					if zone := w.zoneOf(nodeName); pod.Name == "web-1" && w.counts()[zone] == 0 {
						return fmt.Sprintf("web-1 runs in %s without a cache pod in the zone", zone)
					}
					return ""
				}
				cache := newPod("cache-1", "cache", "")
				cache.Spec.Containers[0].Resources.Requests[v1.ResourceCPU] = resource.MustParse("8")
				cache.Spec.NodeSelector = map[string]string{"dedicated": "cache"}
				cacheNode := newNode("new-cache-b", "zone-b")
				cacheNode.Labels["dedicated"] = "cache"
				w.addClaim(cacheNode, cache)

				web := newPod("web-1", "web", "")
				web.Spec.Affinity = &v1.Affinity{PodAffinity: &v1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []v1.PodAffinityTerm{{
					TopologyKey: v1.LabelTopologyZone, LabelSelector: selectApp("cache"),
				}}}}
				w.schedule(web)
				w.logf("-- before the node arrives: %s", w.summary())
				if claimFails {
					w.fail(w.claims[0])
				}
				w.settle()
				w.report(d == counted)

				if d == whatIf || d == whatIfTwoPass {
					webNode := ""
					for _, p := range w.bound {
						if p.Name == "web-1" {
							webNode = p.Spec.NodeName
						}
					}
					want := "real-b"
					if claimFails {
						want = ""
					}
					if webNode != want {
						t.Errorf("design %s: web-1 on %q, want %q", d, webNode, want)
					}
				}
			})
		}
	}
}

// TestPodAntiAffinityNeverViolated is the other direction: db pods must not
// share a zone, a rule that in-flight pods can only make stricter. db-1 runs
// in zone a, db-2 gets a claim in zone b, then db-3 arrives. With
// roomFreesUp, room frees up on the real node in zone b while db-2's node is
// still being created.
//
// No design breaks the rule. In the race, what-if binds db-3 on real-b and
// rejects db-2 when its node arrives: one node stays empty and db-2 gets a
// new claim. what-if-two-pass sees db-2 in flight in zone b and sends db-3
// elsewhere, at the cost of a second Filter in every normal pass.
func TestPodAntiAffinityNeverViolated(t *testing.T) {
	dbPod := func(name string) *v1.Pod {
		p := newPod(name, "db", "")
		p.Spec.Affinity = &v1.Affinity{PodAntiAffinity: &v1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []v1.PodAffinityTerm{{
			TopologyKey: v1.LabelTopologyZone, LabelSelector: selectApp("db"),
		}}}}
		return p
	}
	for _, roomFreesUp := range []bool{false, true} {
		for _, d := range designs {
			t.Run(fmt.Sprintf("%s/room-frees-up=%v", d, roomFreesUp), func(t *testing.T) {
				w := newWorld(t, d, "db", "zone-b", "zone-c", "zone-d")
				for _, zone := range []string{"a", "b", "c"} {
					node := newNode("real-"+zone, "zone-"+zone)
					w.nodes = append(w.nodes, node)
					if zone != "a" {
						w.bound = append(w.bound, filler("filler-"+zone, node.Name, "7800m"))
					}
				}
				w.rule = func(w *world, pod *v1.Pod, nodeName string) string {
					if zone := w.zoneOf(nodeName); pod.Labels["app"] == "db" && w.counts()[zone] > 1 {
						return fmt.Sprintf("%s is the second db pod in %s", pod.Name, zone)
					}
					return ""
				}
				w.schedule(dbPod("db-1"))
				w.schedule(dbPod("db-2"))
				if roomFreesUp {
					w.bound = slices.DeleteFunc(w.bound, func(p *v1.Pod) bool { return p.Name == "filler-b" })
					w.logf("-- room frees up on real-b while db-2's node is being created")
				}
				w.schedule(dbPod("db-3"))
				w.logf("-- before any node arrives: %s", w.summary())
				w.settle()
				w.report(false)

				if len(w.pending) != 0 {
					t.Errorf("design %s: pods left pending: %v", d, w.pendingNames())
				}
				wantEmpty := 0
				if roomFreesUp && d != whatIfTwoPass && d != counted {
					wantEmpty = 1
				}
				if w.emptyNodes != wantEmpty {
					t.Errorf("design %s: %d nodes stayed empty, want %d", d, w.emptyNodes, wantEmpty)
				}
			})
		}
	}
}
