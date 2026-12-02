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

package narrowing

import (
	"fmt"
	"math"
	"sync"
	"testing"
)

var (
	equalPrices = multipliers{1.0, 1.0, 1.0}
	zoneBDearer = multipliers{1.0, 1.25, 1.0}
	stairs      = multipliers{1.0, 1.1, 1.2}
)

func pods(prefix string, n int, cpu float64, z zoneSet) []pod {
	out := make([]pod, n)
	for i := range out {
		out[i] = pod{name: fmt.Sprintf("%s-%d", prefix, i), cpu: cpu, zones: z}
	}
	return out
}

func concat(groups ...[]pod) []pod {
	var out []pod
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

func assertPrice(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s: total price %.4f, want %.4f", what, got, want)
	}
}

// TestWorkedExamples places a few pods by hand-picked order and checks the
// totals. Each example is one way the guard admits a worse claim.
func TestWorkedExamples(t *testing.T) {
	logTrace := func(title string, ps []pod, pol policy, m multipliers) float64 {
		out, total := trace(title, ps, pol, m)
		t.Log(out)
		return total
	}

	// Narrowing that costs nothing and removes every alternative zone: the
	// guard sees an unchanged price and says yes.
	ps := concat(pods("web", 20, 0.5, allZones), []pod{{"pinned-b", 0.25, zoneB}})
	assertPrice(t, "same prices, guard", logTrace("Same price in every zone; 20 pods that accept any zone, then one small pod that needs zone b", ps, priceGuard, equalPrices), 0.1920)
	claims := run(ps, priceGuard, equalPrices, nil)
	if len(claims) != 1 || claims[0].zones != zoneB || len(claims[0].pods) != 21 {
		t.Errorf("same prices, guard: want one claim of 21 pods in zone b, got %d claims, first %s", len(claims), claims[0].describe(equalPrices))
	}
	assertPrice(t, "same prices, three rules", logTrace("Same price in every zone, three rules", ps, threeRules, equalPrices), 0.2040)
	claims = run(ps, threeRules, equalPrices, nil)
	if len(claims) != 2 || claims[0].zones != allZones || len(claims[0].pods) != 20 {
		t.Errorf("same prices, three rules: want the 20 open pods on a claim in every zone, got %s", claims[0].describe(equalPrices))
	}

	// Asked when the claim is small, paid when it is big.
	late := concat(pods("web", 95, 0.5, allZones), []pod{{"pinned-b", 0.25, zoneB}})
	early := concat([]pod{late[0], late[len(late)-1]}, late[1:len(late)-1])
	tLate := logTrace("Zone b costs 25% more; the pod that needs zone b arrives last", late, priceGuard, zoneBDearer)
	tEarly := logTrace("The same pods; the pod that needs zone b arrives second", early, priceGuard, zoneBDearer)
	tRule := logTrace("The pod that needs zone b arrives second, three rules", early, threeRules, zoneBDearer)
	assertPrice(t, "pinned pod last, guard", tLate, 0.5910)
	assertPrice(t, "pinned pod second, guard", tEarly, 0.7200)
	assertPrice(t, "pinned pod second, three rules", tRule, 0.5910)
	t.Logf("guard, pinned pod last %.4f; guard, pinned pod second %.4f (%+.0f%%); three rules, pinned pod second %.4f", tLate, tEarly, 100*(tEarly/tLate-1), tRule)

	// Step by step, each step compared with a node of its own.
	ps = []pod{{"big", 7.0, allZones}, {"x", 0.25, zones("bc")}, {"y", 0.25, zoneC}}
	tGuard := logTrace("Zones cost 1.0, 1.1, 1.2; a 7-CPU pod (any zone), then x (zone b or c), then y (zone c)", ps, priceGuard, stairs)
	tRule = logTrace("The same, three rules", ps, threeRules, stairs)
	tKeep := logTrace("The same, narrowing allowed if as many zones stay listed and the guard holds", ps, keepBreadth, stairs)
	assertPrice(t, "steps, guard", tGuard, 0.1152)
	assertPrice(t, "steps, three rules", tRule, 0.1236)
	assertPrice(t, "steps, keeping breadth", tKeep, 0.1152)
	direct := cost(8, zoneC, stairs)
	oneStep := direct <= cost(8, allZones, stairs)+cost(1, zoneC, stairs)+eps
	if oneStep {
		t.Errorf("steps: checked in one step against the claim as it started, the guard should fail: %.4f <= %.4f + %.4f", direct, cost(8, allZones, stairs), cost(1, zoneC, stairs))
	}
	t.Logf("guard %.4f; three rules %.4f. Checked in one step against the claim as it started: %.4f <= %.4f + %.4f ? %s",
		tGuard, tRule, direct, cost(8, allZones, stairs), cost(1, zoneC, stairs), yesNo(oneStep))

	// A pod with every zone open grows a claim that has one.
	ps = []pod{{"x", 0.25, zones("bc")}, {"y", 0.25, zoneC}, {"big", 7.0, allZones}}
	tGuard = logTrace("The same pods in another order: x, y, then the 7-CPU pod", ps, priceGuard, stairs)
	tNever := logTrace("The same, never narrow, without the other two rules", ps, ruleNeverChangeRequirements, stairs)
	tRule = logTrace("The same, three rules", ps, threeRules, stairs)
	tKeep = logTrace("The same, narrowing allowed if as many zones stay listed and the guard holds", ps, keepBreadth, stairs)
	assertPrice(t, "open pod last, guard", tGuard, 0.1152)
	assertPrice(t, "open pod last, never narrow", tNever, 0.1200)
	assertPrice(t, "open pod last, three rules", tRule, 0.1236)
	assertPrice(t, "open pod last, keeping breadth", tKeep, 0.1104)
	t.Logf("guard %.4f; never narrow alone %.4f; three rules %.4f; keeping breadth %.4f; best possible 0.1104 (7-CPU pod in zone a, x and y together in zone c)", tGuard, tNever, tRule, tKeep)
}

type workload struct {
	name   string
	pods   []pod
	prices multipliers
}

func workloads() []workload {
	var pinned []pod
	for _, z := range zoneNames {
		for i := range 2 {
			pinned = append(pinned, pod{fmt.Sprintf("pin-%c%d", z, i), 0.25, zones(string(z))})
		}
	}
	burst := concat(pods("web", 400, 0.5, allZones), pinned)
	mixed := concat(pods("web", 200, 0.5, allZones), pods("db", 200, 0.5, zoneB))
	var mixedSizes []pod
	for i := range 150 {
		mixedSizes = append(mixedSizes, pod{fmt.Sprintf("job-%d", i), choice(newPyRandom(uint64(i)), []float64{0.25, 0.5, 1, 2, 4}), allZones})
	}
	for _, z := range zoneNames {
		for i := range 5 {
			mixedSizes = append(mixedSizes, pod{fmt.Sprintf("pin-%c%d", z, i), choice(newPyRandom(uint64(100+i)), []float64{0.25, 1}), zones(string(z))})
		}
	}
	const (
		small   = "400 pods of 0.5 CPU that accept any zone + 6 pods of 0.25 CPU pinned to a zone (2 per zone)"
		halves  = "200 pods that accept any zone + 200 pods that need zone b (0.5 CPU each)"
		varied  = "150 pods of mixed sizes (0.25 to 4 CPU) that accept any zone + 15 pinned pods (5 per zone)"
		equal   = "; same price in every zone"
		bDearer = "; zone b 25% dearer"
	)
	return []workload{
		{small + equal, burst, equalPrices},
		{small + bDearer, burst, zoneBDearer},
		{halves + equal, mixed, equalPrices},
		{halves + bDearer, mixed, zoneBDearer},
		{varied + equal, mixedSizes, equalPrices},
		{varied + bDearer, mixedSizes, zoneBDearer},
	}
}

const (
	orders = 300
	seed   = 7
)

// TestArrivalOrders places the pods of three workloads in 300 random arrival
// orders under every policy and checks what the tables show.
func TestArrivalOrders(t *testing.T) {
	ws := workloads()
	results := make([]experimentResult, len(ws))
	var wg sync.WaitGroup
	for i, w := range ws {
		wg.Go(func() { results[i] = experiment(w.name, w.pods, w.prices, orders, seed) })
	}
	wg.Wait()
	for _, r := range results {
		t.Log(r.markdown())
	}
	smallEqual, smallDearer := results[0], results[1]
	t.Logf("claims are held for the next %d pods; %d arrival orders, seed %d", window, orders, seed)

	// With equal prices narrowing cannot change a price, so the guard never
	// objects: in this workload it is always narrowing, order for order.
	if same := smallEqual.sameClaims(alwaysNarrow, priceGuard); same != orders {
		t.Errorf("%s: the price guard and always narrowing agree in %d of %d orders, want all", smallEqual.title, same, orders)
	}
	for _, r := range results[1:] {
		if same := r.sameClaims(alwaysNarrow, priceGuard); same == orders {
			t.Errorf("%s: the price guard and always narrowing agree in every order; want some difference", r.title)
		}
	}

	for _, r := range results {
		guard, rules, never := r.of(priceGuard), r.of(threeRules), r.of(ruleNeverChangeRequirements)

		// The three rules have the lowest or equal median price among the
		// policies that take pods in arrival order.
		for _, other := range []policy{alwaysNarrow, priceGuard, ruleNeverChangeRequirements} {
			if rules.price.median > r.of(other).price.median+eps {
				t.Errorf("%s: three rules median price %.3f > %s %.3f", r.title, rules.price.median, other.name, r.of(other).price.median)
			}
		}
		// They leave almost no pod with one zone; the guard leaves most.
		if rules.pinnedFree.median > 11 {
			t.Errorf("%s: three rules leave %v pods with one zone (median), want at most 11", r.title, rules.pinnedFree.median)
		}
		if guard.pinnedFree.median < 10*max(rules.pinnedFree.median, 1) {
			t.Errorf("%s: the guard leaves %v pods with one zone (median), want far more than the three rules' %v", r.title, guard.pinnedFree.median, rules.pinnedFree.median)
		}
		// Never narrowing alone is not enough: open pods still join and grow
		// claims that have one zone.
		if never.pinnedFree.median <= rules.pinnedFree.median {
			t.Errorf("%s: never narrowing alone leaves %v pods with one zone, want more than the three rules' %v", r.title, never.pinnedFree.median, rules.pinnedFree.median)
		}
		// Their cost: more, smaller nodes.
		if rules.nodes.median <= guard.nodes.median {
			t.Errorf("%s: three rules use %v nodes (median), want more than the guard's %v", r.title, rules.nodes.median, guard.nodes.median)
		}
		// Keeping breadth adds a price comparison for no gain here.
		if same := r.sameClaims(threeRules, keepBreadth); same != orders {
			t.Errorf("%s: narrowing that keeps breadth differs from the three rules in %d orders, want none", r.title, orders-same)
		}
	}

	// The result depends on arrival order: with zone b dearer the guard's
	// total ranges widely, the three rules' much less.
	if w := smallDearer.of(priceGuard).price.width(); w < 0.3 {
		t.Errorf("%s: the guard's price ranges over %.3f, want at least 0.3", smallDearer.title, w)
	}
	for _, r := range []experimentResult{results[0], results[1], results[4], results[5]} {
		guard, rules := r.of(priceGuard).price.width(), r.of(threeRules).price.width()
		if rules > 0.11 || rules >= guard {
			t.Errorf("%s: three rules' price ranges over %.3f, guard's over %.3f; want at most 0.11 and narrower", r.title, rules, guard)
		}
	}
	// With equal prices and pinned pods, the guard decides the zone of
	// almost every open pod.
	if got := smallEqual.of(priceGuard).pinnedFree.median; got < 390 {
		t.Errorf("%s: the guard leaves %v of 400 open pods with one zone, want at least 390", smallEqual.title, got)
	}

	// The arrival orders and pod sizes come from the same generator as the
	// first run of this model, which used Python's random module, so the
	// figures are not just alike but equal. A few of them, per workload:
	// orders in which the guard and always narrowing agree, and total price
	// under the guard and under the three rules.
	recorded := []struct {
		same        int
		guard, rule string
	}{
		{300, "2.508 [2.448 .. 2.616]", "2.472 [2.460 .. 2.556]"},
		{159, "2.604 [2.460 .. 2.844]", "2.478 [2.463 .. 2.562]"},
		{222, "2.496 [2.436 .. 2.604]", "2.496 [2.448 .. 2.688]"},
		{62, "3.120 [2.928 .. 3.270]", "2.832 [2.760 .. 3.120]"},
		{288, "3.096 [2.940 .. 3.120]", "3.000 [2.988 .. 3.024]"},
		{205, "3.291 [3.120 .. 3.504]", "3.012 [2.997 .. 3.036]"},
	}
	price := func(s spread) string { return fmt.Sprintf("%.3f [%.3f .. %.3f]", s.median, s.low, s.high) }
	for i, want := range recorded {
		r := results[i]
		if same := r.sameClaims(alwaysNarrow, priceGuard); same != want.same {
			t.Errorf("%s: the guard and always narrowing agree in %d orders, recorded %d", r.title, same, want.same)
		}
		if got := price(r.of(priceGuard).price); got != want.guard {
			t.Errorf("%s: price under the guard %s, recorded %s", r.title, got, want.guard)
		}
		if got := price(r.of(threeRules).price); got != want.rule {
			t.Errorf("%s: price under the three rules %s, recorded %s", r.title, got, want.rule)
		}
	}
}

// TestPythonRandom checks the generator against values printed by CPython:
// random.Random(7).getrandbits(32) three times, random.Random(3).choice over
// range(5), and a seed of more than 32 bits.
func TestPythonRandom(t *testing.T) {
	r := newPyRandom(7)
	for i, want := range []uint32{1390851128, 4071050724, 647892279} {
		if got := r.uint32(); got != want {
			t.Errorf("random.Random(7) draw %d: %d, want %d", i, got, want)
		}
	}
	if got := choice(newPyRandom(3), []int{0, 1, 2, 3, 4}); got != 1 {
		t.Errorf("random.Random(3).choice(range(5)) = %d, want 1", got)
	}
	if got := newPyRandom(1<<40 + 5).uint32(); got != 2166296868 {
		t.Errorf("random.Random(2**40 + 5).getrandbits(32) = %d, want 2166296868", got)
	}
}
