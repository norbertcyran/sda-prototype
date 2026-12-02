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

// Package narrowing is a small model of how pods join claims (nodes being
// planned), used to ask what a price guard on narrowing lets through.
//
// Narrowing is when a pod joins a claim that is still open to several zones
// but the pod accepts fewer, so the claim's zones shrink to what both accept.
// Karpenter narrows whenever the result is still launchable. The price guard
// narrows only if
//
//	price(claim after) <= price(claim before) + price(a node of its own for the pod)
//
// where each price is the cheapest machine the claim, or the pod alone, could
// get. The guard compares prices, but what narrowing destroys is mostly not
// price: it is the number of zones a node can be launched in.
//
// The model is not the scheduler. Pods have a CPU request and a set of zones
// they accept; a claim has the zones every pod on it accepts and a machine
// size. Fit is CPU only, three zones, machine sizes from 1 to 64 CPU at a
// price proportional to size times a multiplier per zone, and 0.25 CPU of
// every node taken by the system. A claim can be narrowed or grown only while
// it is held, here for the next 100 pods after it was created; afterwards
// pods can only use room it already has. Growing follows one rule in every
// policy: grow to the next size that takes the pod only if the price per pod
// of a full node does not get worse. When a claim is written it lists the
// zones, among those all its pods accept, where its machine costs least, so
// it lists several zones only where they cost the same. A launch fails if
// every listed zone is out of stock; zones are out of stock independently.
//
// The tests show, with fixed seeds over 300 random arrival orders of three
// workloads, each with equal zone prices and with one zone 25% dearer:
//
//   - With equal prices the guard is the same as no guard: narrowing never
//     changes the price, so the guard always says yes, and a handful of pinned
//     pods decide the zone of almost every other pod.
//   - Where prices differ, the guard helps a little and unpredictably: the
//     total depends strongly on arrival order.
//   - Three price-free rules do better: never change a claim's requirements
//     (ruleNeverChangeRequirements), try the claim that lists the most zones
//     first (ruleMostOpenFirst), and let a pod that accepts more than a claim
//     lists fill room the claim has but not grow it (ruleFillButDontGrow).
//     They have the lowest median price among the policies that take pods in
//     arrival order, leave almost no pod with one zone, depend less on order,
//     and cost a few more small nodes.
//
// The worked examples reproduce, pod by pod, the cases where the guard admits
// a narrowing that removes every alternative zone, where the answer to a
// question asked of a small claim binds everything that joins later, and
// where steps that each pass the guard together do not.
package narrowing

import (
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"
)

const (
	// overhead is the CPU of every node taken by system reservations and
	// DaemonSets.
	overhead = 0.25
	// basePrice is the price of one CPU in a zone with multiplier 1.
	basePrice = 0.012
	// window is how many pods after its creation a claim stays held, that
	// is, can still be narrowed or grown.
	window = 100
	eps    = 1e-12
)

// sizes are the machine sizes, in CPU.
var sizes = []int{1, 2, 4, 8, 16, 32, 48, 64}

// zoneSet is a set of the zones a, b and c.
type zoneSet uint8

const (
	zoneA zoneSet = 1 << iota
	zoneB
	zoneC
	allZones = zoneA | zoneB | zoneC
)

const zoneNames = "abc"

func zones(names string) zoneSet {
	var z zoneSet
	for _, n := range names {
		z |= 1 << strings.IndexRune(zoneNames, n)
	}
	return z
}

func (z zoneSet) len() int { return bits.OnesCount8(uint8(z)) }

func (z zoneSet) String() string {
	var names []string
	for i := range zoneNames {
		if z&(1<<i) != 0 {
			names = append(names, zoneNames[i:i+1])
		}
	}
	return strings.Join(names, ",")
}

// properSuperset reports whether z holds every zone of o and more.
func (z zoneSet) properSuperset(o zoneSet) bool { return z&o == o && z != o }

// multipliers are the zone price multipliers, by zone a, b, c.
type multipliers [3]float64

func (m multipliers) String() string {
	return fmt.Sprintf("a: %.2f, b: %.2f, c: %.2f", m[0], m[1], m[2])
}

func usable(size int) float64 { return float64(size) - overhead }

// fitSize is the smallest machine of at least atLeast CPU whose usable CPU
// takes cpu, or 0 if there is none.
func fitSize(cpu float64, atLeast int) int {
	for _, s := range sizes {
		if s >= atLeast && usable(s) >= cpu-1e-9 {
			return s
		}
	}
	return 0
}

func zonePrice(size, zone int, m multipliers) float64 {
	return basePrice * float64(size) * m[zone]
}

// cost is the price of the cheapest machine of the size in the zones.
func cost(size int, z zoneSet, m multipliers) float64 {
	least := math.Inf(1)
	for i := range zoneNames {
		if z&(1<<i) != 0 {
			least = min(least, zonePrice(size, i, m))
		}
	}
	return least
}

// listed is the zones a written claim lists: where its machine costs least.
func listed(size int, z zoneSet, m multipliers) zoneSet {
	least := cost(size, z, m)
	var out zoneSet
	for i := range zoneNames {
		if z&(1<<i) != 0 && zonePrice(size, i, m) <= least+eps {
			out |= 1 << i
		}
	}
	return out
}

type pod struct {
	name  string
	cpu   float64
	zones zoneSet
}

type claim struct {
	pods  []pod
	used  float64
	zones zoneSet
	born  int
	size  int
}

func newClaim(p pod, born int) *claim {
	return &claim{pods: []pod{p}, used: p.cpu, zones: p.zones, born: born, size: fitSize(p.cpu, 0)}
}

func (c *claim) describe(m multipliers) string {
	return fmt.Sprintf("%d-CPU, zones {%s}, %d pods, price %.4f", c.size, c.zones, len(c.pods), cost(c.size, c.zones, m))
}

// narrowing is what a policy does when a pod accepts fewer zones than the
// claim it would join.
type narrowing int

const (
	// narrowAlways narrows whenever the claim is still held (Karpenter's rule).
	narrowAlways narrowing = iota
	// narrowWithPriceGuard narrows only if the narrowed claim costs no more
	// than the claim as it was plus a node of its own for the pod.
	narrowWithPriceGuard
	// narrowNever never narrows: ruleNeverChangeRequirements.
	narrowNever
	// narrowKeepingBreadth narrows only if the claim would still list as many
	// zones and the price guard holds.
	narrowKeepingBreadth
)

type policy struct {
	name      string
	narrowing narrowing
	// largestFirst places pods largest first, as Karpenter sorts a batch,
	// instead of in arrival order.
	largestFirst bool
	// mostOpenFirst is ruleMostOpenFirst: try the claim that lists the most
	// zones first, the oldest among equals.
	mostOpenFirst bool
	// fillButDontGrow is ruleFillButDontGrow: a pod that accepts more zones
	// than a claim has may fill room the claim has but not grow it.
	fillButDontGrow bool
}

var (
	alwaysNarrow       = policy{name: "always narrow (Karpenter's rule), arrival order", narrowing: narrowAlways}
	alwaysNarrowSorted = policy{name: "always narrow, largest pods first (Karpenter's order)", narrowing: narrowAlways, largestFirst: true}
	priceGuard         = policy{name: "price guard, arrival order", narrowing: narrowWithPriceGuard}
	priceGuardSorted   = policy{name: "price guard, largest pods first", narrowing: narrowWithPriceGuard, largestFirst: true}
	// ruleNeverChangeRequirements alone.
	ruleNeverChangeRequirements = policy{name: "never narrow", narrowing: narrowNever}
	// threeRules is ruleNeverChangeRequirements, ruleMostOpenFirst and
	// ruleFillButDontGrow together. None of them compares prices.
	threeRules = policy{name: "never narrow; most open claim first; a more open pod may fill a claim but not grow it",
		narrowing: narrowNever, mostOpenFirst: true, fillButDontGrow: true}
	keepBreadth = policy{name: "as the previous, but narrow if the claim would still list as many zones and the price guard holds",
		narrowing: narrowKeepingBreadth, mostOpenFirst: true, fillButDontGrow: true}

	policies = []policy{alwaysNarrow, alwaysNarrowSorted, priceGuard, priceGuardSorted, ruleNeverChangeRequirements, threeRules, keepBreadth}
)

func perPodWhenFull(size int, cpu float64, z zoneSet, m multipliers) float64 {
	n := math.Floor(usable(size)/cpu + 1e-9)
	if n == 0 {
		return math.Inf(1)
	}
	return cost(size, z, m) / n
}

// tryJoin puts the pod on the claim if the policy lets it, and says so.
// log, if not nil, collects what was decided.
func tryJoin(c *claim, p pod, pol policy, m multipliers, now int, log *[]string) bool {
	z := c.zones & p.zones
	if z == 0 {
		return false
	}
	size := fitSize(c.used+p.cpu, c.size)
	if size == 0 {
		return false
	}
	narrows, grows := z != c.zones, size != c.size
	if (narrows || grows) && now-c.born >= window {
		return false // written: its shape is final
	}
	if grows && perPodWhenFull(size, p.cpu, z, m) > perPodWhenFull(c.size, p.cpu, z, m)+eps {
		return false
	}
	if grows && pol.fillButDontGrow && p.zones.properSuperset(c.zones) {
		return false
	}
	if narrows {
		switch pol.narrowing {
		case narrowNever:
			return false
		case narrowKeepingBreadth:
			if listed(size, z, m).len() < listed(c.size, c.zones, m).len() {
				return false
			}
		}
		if pol.narrowing == narrowWithPriceGuard || pol.narrowing == narrowKeepingBreadth {
			alone := cost(fitSize(p.cpu, 0), p.zones, m)
			before, after := cost(c.size, c.zones, m), cost(size, z, m)
			ok := after <= before+alone+eps
			if log != nil {
				*log = append(*log, fmt.Sprintf("guard for %s: changed claim %.4f <= claim as it was %.4f + own node %.4f ? %s", p.name, after, before, alone, yesNo(ok)))
			}
			if !ok {
				return false
			}
		}
	}
	if log != nil && (narrows || grows) {
		*log = append(*log, fmt.Sprintf("%s joins: zones {%s} -> {%s}, size %d -> %d CPU", p.name, c.zones, z, c.size, size))
	}
	c.pods = append(c.pods, p)
	c.used += p.cpu
	c.zones, c.size = z, size
	return true
}

func yesNo(ok bool) string {
	if ok {
		return "yes"
	}
	return "no"
}

// run places the pods one after another and returns the claims.
func run(pods []pod, pol policy, m multipliers, log *[]string) []*claim {
	if pol.largestFirst {
		pods = slices.Clone(pods)
		slices.SortStableFunc(pods, func(a, b pod) int { return -compareFloat(a.cpu, b.cpu) })
	}
	var claims []*claim
	for now, p := range pods {
		order := claims
		if pol.mostOpenFirst {
			order = slices.Clone(claims)
			slices.SortStableFunc(order, func(a, b *claim) int {
				if d := b.zones.len() - a.zones.len(); d != 0 {
					return d
				}
				return a.born - b.born
			})
		}
		joined := false
		for _, c := range order {
			if tryJoin(c, p, pol, m, now, log) {
				joined = true
				break
			}
		}
		if !joined {
			c := newClaim(p, now)
			claims = append(claims, c)
			if log != nil {
				*log = append(*log, fmt.Sprintf("%s: new claim, %s", p.name, c.describe(m)))
			}
		}
	}
	return claims
}

func compareFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// stockOutProbabilities are the chances that a zone is out of stock, for
// which delayed pods are counted.
var stockOutProbabilities = []float64{0.05, 0.30}

// stockOutPowers holds, per stock-out probability q, q^n for n zones: the
// chance that a launch over n zones fails.
var stockOutPowers = func() [][]float64 {
	out := make([][]float64, len(stockOutProbabilities))
	for i, q := range stockOutProbabilities {
		for n := range len(zoneNames) + 1 {
			out[i] = append(out[i], math.Pow(q, float64(n)))
		}
	}
	return out
}()

// outcome is what one placement of the pods leads to.
type outcome struct {
	price float64
	nodes int
	// pinnedFree counts pods whose own node could be launched in several
	// zones but whose claim lists one.
	pinnedFree int
	// delayed is, per stock-out probability, the expected number of pods hit
	// by a failed launch beyond what their own node would have risked.
	delayed []float64
	// util is used CPU over usable CPU.
	util float64
}

func measure(claims []*claim, m multipliers) outcome {
	out := outcome{nodes: len(claims), delayed: make([]float64, len(stockOutProbabilities))}
	var used, room float64
	for _, c := range claims {
		out.price += cost(c.size, c.zones, m)
		n := listed(c.size, c.zones, m).len()
		used += c.used
		room += usable(c.size)
		// What each pod's own node would list, had it been planned alone.
		own := make([]int, len(c.pods))
		for i, p := range c.pods {
			own[i] = listed(fitSize(p.cpu, 0), p.zones, m).len()
		}
		if n == 1 {
			for _, k := range own {
				if k > 1 {
					out.pinnedFree++
				}
			}
		}
		for i, q := range stockOutPowers {
			var sum compensatedSum
			for _, k := range own {
				sum.add(q[n] - q[k])
			}
			out.delayed[i] += sum.value()
		}
	}
	out.util = used / room
	return out
}

// compensatedSum adds floats with Neumaier's compensation, as Python's sum()
// does since 3.12. Without it a few medians in the tables differ from the
// first recorded run in the last printed digit.
type compensatedSum struct{ sum, c float64 }

func (s *compensatedSum) add(x float64) {
	t := s.sum + x
	if math.Abs(s.sum) >= math.Abs(x) {
		s.c += (s.sum - t) + x
	} else {
		s.c += (x - t) + s.sum
	}
	s.sum = t
}

func (s *compensatedSum) value() float64 {
	if s.c != 0 && !math.IsInf(s.c, 0) && !math.IsNaN(s.c) {
		return s.sum + s.c
	}
	return s.sum
}

// shape is a claim as compared between policies: size, zones, pod count.
type shape struct {
	size  int
	zones zoneSet
	pods  int
}

func shapes(claims []*claim) []shape {
	out := make([]shape, len(claims))
	for i, c := range claims {
		out[i] = shape{c.size, c.zones, len(c.pods)}
	}
	slices.SortFunc(out, func(a, b shape) int {
		if a.size != b.size {
			return a.size - b.size
		}
		if a.zones.String() != b.zones.String() {
			return strings.Compare(a.zones.String(), b.zones.String())
		}
		return a.pods - b.pods
	})
	return out
}

// spread is the median, lowest and highest of a quantity over arrival orders.
type spread struct{ median, low, high float64 }

func spreadOf(values []float64) spread {
	s := slices.Clone(values)
	slices.Sort(s)
	n := len(s)
	median := s[n/2]
	if n%2 == 0 {
		median = (s[n/2-1] + s[n/2]) / 2
	}
	return spread{median, s[0], s[n-1]}
}

func (s spread) width() float64 { return s.high - s.low }

// policyResult sums up one policy over every arrival order.
type policyResult struct {
	policy     policy
	price      spread
	nodes      spread
	pinnedFree spread
	delayed    []spread
	util       spread
	shapes     [][]shape
}

// experimentResult is every policy over the same arrival orders.
type experimentResult struct {
	title    string
	orders   int
	policies []policyResult
}

func (r experimentResult) of(pol policy) policyResult {
	for _, p := range r.policies {
		if p.policy.name == pol.name {
			return p
		}
	}
	panic("no result for policy " + pol.name)
}

// sameClaims counts the arrival orders in which two policies produce the
// same claims.
func (r experimentResult) sameClaims(a, b policy) int {
	sa, sb := r.of(a).shapes, r.of(b).shapes
	same := 0
	for i := range sa {
		if slices.Equal(sa[i], sb[i]) {
			same++
		}
	}
	return same
}

// experiment places the pods in orders random arrival orders, drawn from
// seed, under every policy.
func experiment(title string, pods []pod, m multipliers, orders int, seed uint64) experimentResult {
	rng := newPyRandom(seed)
	shuffles := make([][]pod, orders)
	for i := range shuffles {
		shuffles[i] = slices.Clone(pods)
		shuffle(rng, shuffles[i])
	}
	res := experimentResult{title: title, orders: orders}
	for _, pol := range policies {
		pr := policyResult{policy: pol}
		var price, nodes, pinned, util []float64
		delayed := make([][]float64, len(stockOutProbabilities))
		for _, order := range shuffles {
			claims := run(order, pol, m, nil)
			pr.shapes = append(pr.shapes, shapes(claims))
			o := measure(claims, m)
			price = append(price, o.price)
			nodes = append(nodes, float64(o.nodes))
			pinned = append(pinned, float64(o.pinnedFree))
			util = append(util, o.util)
			for i, d := range o.delayed {
				delayed[i] = append(delayed[i], d)
			}
		}
		pr.price, pr.nodes, pr.pinnedFree, pr.util = spreadOf(price), spreadOf(nodes), spreadOf(pinned), spreadOf(util)
		for _, d := range delayed {
			pr.delayed = append(pr.delayed, spreadOf(d))
		}
		res.policies = append(res.policies, pr)
	}
	return res
}

// markdown renders the result as a table, one row per policy.
func (r experimentResult) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n#### %s\n\n", r.title)
	b.WriteString("| Policy | Total price: median [min .. max] | Nodes: median [min .. max] | Pods left with one zone that alone would have several | Extra pods delayed by a failed launch, q = 5% | Same, q = 30% | Used / usable CPU |\n")
	b.WriteString("|---|---|---|---|---|---|---|\n")
	for _, p := range r.policies {
		fmt.Fprintf(&b, "| %s | %.3f [%.3f .. %.3f] | %d [%d .. %d] | %d [%d .. %d] | %.2f | %.2f | %.2f |\n",
			p.policy.name, p.price.median, p.price.low, p.price.high,
			int(p.nodes.median), int(p.nodes.low), int(p.nodes.high),
			int(p.pinnedFree.median), int(p.pinnedFree.low), int(p.pinnedFree.high),
			p.delayed[0].median, p.delayed[1].median, p.util.median)
	}
	fmt.Fprintf(&b, "\nThe price guard and always narrowing produce the same claims in %d of %d arrival orders.\n", r.sameClaims(alwaysNarrow, priceGuard), r.orders)
	return b.String()
}

// trace places the pods with a log, and returns the log and total price.
func trace(title string, pods []pod, pol policy, m multipliers) (string, float64) {
	var log []string
	claims := run(pods, pol, m, &log)
	var b strings.Builder
	fmt.Fprintf(&b, "\n-- %s --\n   policy: %s; zone price multipliers %s\n", title, pol.name, m)
	for _, line := range log {
		fmt.Fprintf(&b, "  %s\n", line)
	}
	total := 0.0
	for _, c := range claims {
		total += cost(c.size, c.zones, m)
		fmt.Fprintf(&b, "   => claim: %s; written with zones {%s}\n", c.describe(m), listed(c.size, c.zones, m))
	}
	fmt.Fprintf(&b, "   => total price %.4f\n", total)
	return b.String(), total
}
