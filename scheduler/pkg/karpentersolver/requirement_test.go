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

// Adapted from sigs.k8s.io/karpenter v1.14.1 pkg/scheduling/requirement_test.go; see doc.go for what changed.
// The Ginkgo tables are kept as plain Go tables; the minValues and Gte/Lte cases are dropped.

package karpentersolver

import (
	"math"
	"reflect"
	"strconv"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

var (
	exists       = NewRequirement("key", v1.NodeSelectorOpExists)
	doesNotExist = NewRequirement("key", v1.NodeSelectorOpDoesNotExist)
	inA          = NewRequirement("key", v1.NodeSelectorOpIn, "A")
	inB          = NewRequirement("key", v1.NodeSelectorOpIn, "B")
	inAB         = NewRequirement("key", v1.NodeSelectorOpIn, "A", "B")
	notInA       = NewRequirement("key", v1.NodeSelectorOpNotIn, "A")
	in1          = NewRequirement("key", v1.NodeSelectorOpIn, "1")
	in9          = NewRequirement("key", v1.NodeSelectorOpIn, "9")
	in19         = NewRequirement("key", v1.NodeSelectorOpIn, "1", "9")
	notIn12      = NewRequirement("key", v1.NodeSelectorOpNotIn, "1", "2")
	greaterThan1 = NewRequirement("key", v1.NodeSelectorOpGt, "1")
	greaterThan9 = NewRequirement("key", v1.NodeSelectorOpGt, "9")
	lessThan1    = NewRequirement("key", v1.NodeSelectorOpLt, "1")
	lessThan9    = NewRequirement("key", v1.NodeSelectorOpLt, "9")
)

func TestRequirementIntersection(t *testing.T) {
	for i, tc := range []struct{ existing, incoming, want *Requirement }{
		{exists, exists, exists},
		{exists, doesNotExist, doesNotExist},
		{exists, inA, inA},
		{exists, inB, inB},
		{exists, inAB, inAB},
		{exists, notInA, notInA},
		{exists, in1, in1},
		{exists, in9, in9},
		{exists, in19, in19},
		{exists, notIn12, notIn12},
		{exists, greaterThan1, greaterThan1},
		{exists, greaterThan9, greaterThan9},
		{exists, lessThan1, lessThan1},
		{exists, lessThan9, lessThan9},
		{doesNotExist, exists, doesNotExist},
		{doesNotExist, doesNotExist, doesNotExist},
		{doesNotExist, inA, doesNotExist},
		{doesNotExist, inB, doesNotExist},
		{doesNotExist, inAB, doesNotExist},
		{doesNotExist, notInA, doesNotExist},
		{doesNotExist, in1, doesNotExist},
		{doesNotExist, in9, doesNotExist},
		{doesNotExist, in19, doesNotExist},
		{doesNotExist, notIn12, doesNotExist},
		{doesNotExist, greaterThan1, doesNotExist},
		{doesNotExist, greaterThan9, doesNotExist},
		{doesNotExist, lessThan1, doesNotExist},
		{doesNotExist, lessThan9, doesNotExist},
		{inA, exists, inA},
		{inA, doesNotExist, doesNotExist},
		{inA, inA, inA},
		{inA, inB, doesNotExist},
		{inA, inAB, inA},
		{inA, notInA, doesNotExist},
		{inA, in1, doesNotExist},
		{inA, in9, doesNotExist},
		{inA, in19, doesNotExist},
		{inA, notIn12, inA},
		{inA, greaterThan1, doesNotExist},
		{inA, greaterThan9, doesNotExist},
		{inA, lessThan1, doesNotExist},
		{inA, lessThan9, doesNotExist},
		{inB, exists, inB},
		{inB, doesNotExist, doesNotExist},
		{inB, inA, doesNotExist},
		{inB, inB, inB},
		{inB, inAB, inB},
		{inB, notInA, inB},
		{inB, in1, doesNotExist},
		{inB, in9, doesNotExist},
		{inB, in19, doesNotExist},
		{inB, notIn12, inB},
		{inB, greaterThan1, doesNotExist},
		{inB, greaterThan9, doesNotExist},
		{inB, lessThan1, doesNotExist},
		{inB, lessThan9, doesNotExist},
		{inAB, exists, inAB},
		{inAB, doesNotExist, doesNotExist},
		{inAB, inA, inA},
		{inAB, inB, inB},
		{inAB, inAB, inAB},
		{inAB, notInA, inB},
		{inAB, in1, doesNotExist},
		{inAB, in9, doesNotExist},
		{inAB, in19, doesNotExist},
		{inAB, notIn12, inAB},
		{inAB, greaterThan1, doesNotExist},
		{inAB, greaterThan9, doesNotExist},
		{inAB, lessThan1, doesNotExist},
		{inAB, lessThan9, doesNotExist},
		{notInA, exists, notInA},
		{notInA, doesNotExist, doesNotExist},
		{notInA, inA, doesNotExist},
		{notInA, inB, inB},
		{notInA, inAB, inB},
		{notInA, notInA, notInA},
		{notInA, in1, in1},
		{notInA, in9, in9},
		{notInA, in19, in19},
		{notInA, notIn12, &Requirement{Key: "key", complement: true, values: sets.New("A", "1", "2")}},
		{notInA, greaterThan1, greaterThan1},
		{notInA, greaterThan9, greaterThan9},
		{notInA, lessThan1, lessThan1},
		{notInA, lessThan9, lessThan9},
		{in1, exists, in1},
		{in1, doesNotExist, doesNotExist},
		{in1, inA, doesNotExist},
		{in1, inB, doesNotExist},
		{in1, inAB, doesNotExist},
		{in1, notInA, in1},
		{in1, in1, in1},
		{in1, in9, doesNotExist},
		{in1, in19, in1},
		{in1, notIn12, doesNotExist},
		{in1, greaterThan1, doesNotExist},
		{in1, greaterThan9, doesNotExist},
		{in1, lessThan1, doesNotExist},
		{in1, lessThan9, in1},
		{in9, exists, in9},
		{in9, doesNotExist, doesNotExist},
		{in9, inA, doesNotExist},
		{in9, inB, doesNotExist},
		{in9, inAB, doesNotExist},
		{in9, notInA, in9},
		{in9, in1, doesNotExist},
		{in9, in9, in9},
		{in9, in19, in9},
		{in9, notIn12, in9},
		{in9, greaterThan1, in9},
		{in9, greaterThan9, doesNotExist},
		{in9, lessThan1, doesNotExist},
		{in9, lessThan9, doesNotExist},
		{in19, exists, in19},
		{in19, doesNotExist, doesNotExist},
		{in19, inA, doesNotExist},
		{in19, inB, doesNotExist},
		{in19, inAB, doesNotExist},
		{in19, notInA, in19},
		{in19, in1, in1},
		{in19, in9, in9},
		{in19, in19, in19},
		{in19, notIn12, in9},
		{in19, greaterThan1, in9},
		{in19, greaterThan9, doesNotExist},
		{in19, lessThan1, doesNotExist},
		{in19, lessThan9, in1},
		{notIn12, exists, notIn12},
		{notIn12, doesNotExist, doesNotExist},
		{notIn12, inA, inA},
		{notIn12, inB, inB},
		{notIn12, inAB, inAB},
		{notIn12, notInA, &Requirement{Key: "key", complement: true, values: sets.New("A", "1", "2")}},
		{notIn12, in1, doesNotExist},
		{notIn12, in9, in9},
		{notIn12, in19, in9},
		{notIn12, notIn12, notIn12},
		{notIn12, greaterThan1, &Requirement{Key: "key", complement: true, gte: greaterThan1.gte, values: sets.New("2")}},
		{notIn12, greaterThan9, &Requirement{Key: "key", complement: true, gte: greaterThan9.gte, values: sets.New[string]()}},
		{notIn12, lessThan1, &Requirement{Key: "key", complement: true, lte: lessThan1.lte, values: sets.New[string]()}},
		{notIn12, lessThan9, &Requirement{Key: "key", complement: true, lte: lessThan9.lte, values: sets.New("1", "2")}},
		{greaterThan1, exists, greaterThan1},
		{greaterThan1, doesNotExist, doesNotExist},
		{greaterThan1, inA, doesNotExist},
		{greaterThan1, inB, doesNotExist},
		{greaterThan1, inAB, doesNotExist},
		{greaterThan1, notInA, greaterThan1},
		{greaterThan1, in1, doesNotExist},
		{greaterThan1, in9, in9},
		{greaterThan1, in19, in9},
		{greaterThan1, notIn12, &Requirement{Key: "key", complement: true, gte: greaterThan1.gte, values: sets.New("2")}},
		{greaterThan1, greaterThan1, greaterThan1},
		{greaterThan1, greaterThan9, greaterThan9},
		{greaterThan1, lessThan1, doesNotExist},
		{greaterThan1, lessThan9, &Requirement{Key: "key", complement: true, gte: greaterThan1.gte, lte: lessThan9.lte, values: sets.New[string]()}},
		{greaterThan9, exists, greaterThan9},
		{greaterThan9, doesNotExist, doesNotExist},
		{greaterThan9, inA, doesNotExist},
		{greaterThan9, inB, doesNotExist},
		{greaterThan9, inAB, doesNotExist},
		{greaterThan9, notInA, greaterThan9},
		{greaterThan9, in1, doesNotExist},
		{greaterThan9, in9, doesNotExist},
		{greaterThan9, in19, doesNotExist},
		{greaterThan9, notIn12, greaterThan9},
		{greaterThan9, greaterThan1, greaterThan9},
		{greaterThan9, greaterThan9, greaterThan9},
		{greaterThan9, lessThan1, doesNotExist},
		{greaterThan9, lessThan9, doesNotExist},
		{lessThan1, exists, lessThan1},
		{lessThan1, doesNotExist, doesNotExist},
		{lessThan1, inA, doesNotExist},
		{lessThan1, inB, doesNotExist},
		{lessThan1, inAB, doesNotExist},
		{lessThan1, notInA, lessThan1},
		{lessThan1, in1, doesNotExist},
		{lessThan1, in9, doesNotExist},
		{lessThan1, in19, doesNotExist},
		{lessThan1, notIn12, lessThan1},
		{lessThan1, greaterThan1, doesNotExist},
		{lessThan1, greaterThan9, doesNotExist},
		{lessThan1, lessThan1, lessThan1},
		{lessThan1, lessThan9, lessThan1},
		{lessThan9, exists, lessThan9},
		{lessThan9, doesNotExist, doesNotExist},
		{lessThan9, inA, doesNotExist},
		{lessThan9, inB, doesNotExist},
		{lessThan9, inAB, doesNotExist},
		{lessThan9, notInA, lessThan9},
		{lessThan9, in1, in1},
		{lessThan9, in9, doesNotExist},
		{lessThan9, in19, in1},
		{lessThan9, notIn12, &Requirement{Key: "key", complement: true, lte: lessThan9.lte, values: sets.New("1", "2")}},
		{lessThan9, greaterThan1, &Requirement{Key: "key", complement: true, gte: greaterThan1.gte, lte: lessThan9.lte, values: sets.New[string]()}},
		{lessThan9, greaterThan9, doesNotExist},
		{lessThan9, lessThan1, lessThan1},
		{lessThan9, lessThan9, lessThan9},
	} {
		if got := tc.existing.Intersection(tc.incoming); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%d: %s ∩ %s = %s, want %s", i, tc.existing, tc.incoming, got, tc.want)
		}
		// HasIntersection must agree with a non-empty Intersection.
		if got, want := tc.existing.HasIntersection(tc.incoming), tc.want.Len() > 0; got != want {
			t.Errorf("%d: %s HasIntersection %s = %v, want %v", i, tc.existing, tc.incoming, got, want)
		}
	}
}

func TestRequirementHas(t *testing.T) {
	for i, tc := range []struct {
		requirement *Requirement
		value       string
		want        bool
	}{
		{exists, "A", true},
		{doesNotExist, "A", false},
		{inA, "A", true},
		{inB, "A", false},
		{inAB, "A", true},
		{notInA, "A", false},
		{in1, "A", false},
		{in9, "A", false},
		{in19, "A", false},
		{notIn12, "A", true},
		{greaterThan1, "A", false},
		{greaterThan9, "A", false},
		{lessThan1, "A", false},
		{lessThan9, "A", false},
		{exists, "B", true},
		{doesNotExist, "B", false},
		{inA, "B", false},
		{inB, "B", true},
		{inAB, "B", true},
		{notInA, "B", true},
		{in1, "B", false},
		{in9, "B", false},
		{in19, "B", false},
		{notIn12, "B", true},
		{greaterThan1, "B", false},
		{greaterThan9, "B", false},
		{lessThan1, "B", false},
		{lessThan9, "B", false},
		{exists, "1", true},
		{doesNotExist, "1", false},
		{inA, "1", false},
		{inB, "1", false},
		{inAB, "1", false},
		{notInA, "1", true},
		{in1, "1", true},
		{in9, "1", false},
		{in19, "1", true},
		{notIn12, "1", false},
		{greaterThan1, "1", false},
		{greaterThan9, "1", false},
		{lessThan1, "1", false},
		{lessThan9, "1", true},
		{exists, "2", true},
		{doesNotExist, "2", false},
		{inA, "2", false},
		{inB, "2", false},
		{inAB, "2", false},
		{notInA, "2", true},
		{in1, "2", false},
		{in9, "2", false},
		{in19, "2", false},
		{notIn12, "2", false},
		{greaterThan1, "2", true},
		{greaterThan9, "2", false},
		{lessThan1, "2", false},
		{lessThan9, "2", true},
		{exists, "9", true},
		{doesNotExist, "9", false},
		{inA, "9", false},
		{inB, "9", false},
		{inAB, "9", false},
		{notInA, "9", true},
		{in1, "9", false},
		{in9, "9", true},
		{in19, "9", true},
		{notIn12, "9", true},
		{greaterThan1, "9", true},
		{greaterThan9, "9", false},
		{lessThan1, "9", false},
		{lessThan9, "9", false},
	} {
		if got := tc.requirement.Has(tc.value); got != tc.want {
			t.Errorf("%d: %s Has(%q) = %v, want %v", i, tc.requirement, tc.value, got, tc.want)
		}
	}
}

func TestRequirementOperator(t *testing.T) {
	for i, tc := range []struct {
		requirement *Requirement
		want        v1.NodeSelectorOperator
	}{
		{exists, v1.NodeSelectorOpExists},
		{doesNotExist, v1.NodeSelectorOpDoesNotExist},
		{inA, v1.NodeSelectorOpIn},
		{inB, v1.NodeSelectorOpIn},
		{inAB, v1.NodeSelectorOpIn},
		{notInA, v1.NodeSelectorOpNotIn},
		{in1, v1.NodeSelectorOpIn},
		{in9, v1.NodeSelectorOpIn},
		{in19, v1.NodeSelectorOpIn},
		{notIn12, v1.NodeSelectorOpNotIn},
		{greaterThan1, v1.NodeSelectorOpExists},
		{greaterThan9, v1.NodeSelectorOpExists},
		{lessThan1, v1.NodeSelectorOpExists},
		{lessThan9, v1.NodeSelectorOpExists},
	} {
		if got := tc.requirement.Operator(); got != tc.want {
			t.Errorf("%d: %s Operator() = %v, want %v", i, tc.requirement, got, tc.want)
		}
	}
}

func TestRequirementLen(t *testing.T) {
	for i, tc := range []struct {
		requirement *Requirement
		want        int
	}{
		{exists, math.MaxInt64},
		{doesNotExist, 0},
		{inA, 1},
		{inB, 1},
		{inAB, 2},
		{notInA, math.MaxInt64 - 1},
		{in1, 1},
		{in9, 1},
		{in19, 2},
		{notIn12, math.MaxInt64 - 2},
		{greaterThan1, math.MaxInt64},
		{greaterThan9, math.MaxInt64},
		{lessThan1, math.MaxInt64},
		{lessThan9, math.MaxInt64},
	} {
		if got := tc.requirement.Len(); got != tc.want {
			t.Errorf("%d: %s Len() = %v, want %v", i, tc.requirement, got, tc.want)
		}
	}
}

func TestRequirementString(t *testing.T) {
	for i, tc := range []struct {
		requirement *Requirement
		want        string
	}{
		{exists, "key Exists"},
		{doesNotExist, "key DoesNotExist"},
		{inA, "key In [A]"},
		{inB, "key In [B]"},
		{inAB, "key In [A B]"},
		{notInA, "key NotIn [A]"},
		{in1, "key In [1]"},
		{in9, "key In [9]"},
		{in19, "key In [1 9]"},
		{notIn12, "key NotIn [1 2]"},
		{greaterThan1, "key Exists >=2"},
		{greaterThan9, "key Exists >=10"},
		{lessThan1, "key Exists <=0"},
		{lessThan9, "key Exists <=8"},
		{greaterThan1.Intersection(lessThan9), "key Exists >=2 <=8"},
		{greaterThan9.Intersection(lessThan1), "key DoesNotExist"},
	} {
		if got := tc.requirement.String(); got != tc.want {
			t.Errorf("%d: String() = %q, want %q", i, got, tc.want)
		}
	}
}

func TestRequirementAny(t *testing.T) {
	if exists.Any() == "" {
		t.Error("exists.Any() is empty")
	}
	if got := doesNotExist.Any(); got != "" {
		t.Errorf("doesNotExist.Any() = %q", got)
	}
	if got := inA.Any(); got != "A" {
		t.Errorf("inA.Any() = %q", got)
	}
	if got := inAB.Any(); got != "A" && got != "B" {
		t.Errorf("inAB.Any() = %q", got)
	}
	if got := notInA.Any(); got == "" || got == "A" {
		t.Errorf("notInA.Any() = %q", got)
	}
	if got := notIn12.Any(); got == "" || got == "1" || got == "2" {
		t.Errorf("notIn12.Any() = %q", got)
	}
	if v, err := strconv.Atoi(greaterThan1.Any()); err != nil || v < 1 {
		t.Errorf("greaterThan1.Any() = %d, %v", v, err)
	}
	if v, err := strconv.Atoi(greaterThan9.Any()); err != nil || v < 9 || v == math.MaxInt64 {
		t.Errorf("greaterThan9.Any() = %d, %v", v, err)
	}
	if got := lessThan1.Any(); got != "0" {
		t.Errorf("lessThan1.Any() = %q", got)
	}
	if v, err := strconv.Atoi(lessThan9.Any()); err != nil || v < 0 || v >= 9 {
		t.Errorf("lessThan9.Any() = %d, %v", v, err)
	}
}

func TestRequirementNodeSelectorRequirement(t *testing.T) {
	for i, tc := range []struct {
		requirement *Requirement
		want        v1.NodeSelectorRequirement
	}{
		{exists, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpExists}},
		{doesNotExist, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpDoesNotExist}},
		{inA, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpIn, Values: []string{"A"}}},
		{inAB, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpIn, Values: []string{"A", "B"}}},
		{notInA, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpNotIn, Values: []string{"A"}}},
		{in19, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpIn, Values: []string{"1", "9"}}},
		{notIn12, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpNotIn, Values: []string{"1", "2"}}},
		// Karpenter writes Gte/Lte; core/v1 only has Gt/Lt, so the original operator comes back.
		{greaterThan1, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpGt, Values: []string{"1"}}},
		{greaterThan9, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpGt, Values: []string{"9"}}},
		{lessThan1, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpLt, Values: []string{"1"}}},
		{lessThan9, v1.NodeSelectorRequirement{Key: "key", Operator: v1.NodeSelectorOpLt, Values: []string{"9"}}},
	} {
		if got := tc.requirement.NodeSelectorRequirement(); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%d: %s NodeSelectorRequirement() = %v, want %v", i, tc.requirement, got, tc.want)
		}
	}
	bounded := NewRequirements(greaterThan1, lessThan9).NodeSelectorRequirements()
	want := []v1.NodeSelectorRequirement{
		{Key: "key", Operator: v1.NodeSelectorOpGt, Values: []string{"1"}},
		{Key: "key", Operator: v1.NodeSelectorOpLt, Values: []string{"9"}},
	}
	if !reflect.DeepEqual(bounded, want) {
		t.Errorf("bounded NodeSelectorRequirements() = %v, want %v", bounded, want)
	}
}

func TestRequirementBounds(t *testing.T) {
	gtMaxInt := NewRequirement("key", v1.NodeSelectorOpGt, strconv.Itoa(math.MaxInt))
	if gtMaxInt.Operator() != v1.NodeSelectorOpDoesNotExist || gtMaxInt.Len() != 0 {
		t.Errorf("Gt MaxInt = %s, want DoesNotExist", gtMaxInt)
	}
	intersection := greaterThan1.Intersection(lessThan9)
	for v, want := range map[string]bool{"1": false, "2": true, "8": true, "9": false, "x": false} {
		if got := intersection.Has(v); got != want {
			t.Errorf("(Gt 1 ∩ Lt 9).Has(%q) = %v, want %v", v, got, want)
		}
	}
}
