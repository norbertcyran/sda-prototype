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

package publish

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	factorizedv1alpha1 "example.com/sda-prototype/api/factorized/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
)

// batch reserves the same resources as general, written differently; big
// reserves more memory. Each pool publishes its own allocatable.
const testConfig = `
zones: [zone-a, zone-b]
instanceTypes:
- {name: s-2, cpu: "2", memory: 8Gi, price: 0.10}
- {name: s-4, cpu: "4", memory: 16Gi, price: 0.20}
- {name: s-8, cpu: "8", memory: 32Gi, price: 0.40}
pools:
- name: general
  instanceTypes: [s-2, s-4]
  reserved: {cpu: 100m, memory: 512Mi}
- name: batch
  instanceTypes: [s-8, s-4]
  zones: [zone-a]
  capacityTypes:
  - {name: on-demand, priceMultiplier: 1}
  - {name: spot, priceMultiplier: 0.3}
  labels: {workload: batch}
  taints:
  - {key: workload, value: batch, effect: NoSchedule}
  reserved: {memory: 512Mi, cpu: "0.1"}
  provisioningDelay: 5s
- name: big
  instanceTypes: [s-8]
  reserved: {cpu: 100m, memory: 2Gi}
`

func newFactorized(t *testing.T, objects ...client.Object) *Factorized {
	t.Helper()
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := factorizedv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&factorizedv1alpha1.CapacityPool{}, &factorizedv1alpha1.InstanceType{}).
		WithObjects(objects...).
		Build()
	return &Factorized{Client: c, Config: cfg}
}

func allocatable(cpu, memory string) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse(cpu),
		corev1.ResourceMemory: resource.MustParse(memory),
		corev1.ResourcePods:   resource.MustParse("110"),
	}
}

func TestFactorizedDesired(t *testing.T) {
	desired, err := newFactorized(t).Desired()
	if err != nil {
		t.Fatal(err)
	}

	if len(desired.InstanceTypes) != 3 {
		t.Fatalf("got %d catalog InstanceTypes, want one per instance type", len(desired.InstanceTypes))
	}
	s4 := desired.InstanceTypes[1]
	wantS4 := factorizedv1alpha1.InstanceTypeSpec{
		Capacity: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		},
		Labels: map[string]string{
			corev1.LabelInstanceTypeStable: "s-4",
			corev1.LabelOSStable:           "linux",
			corev1.LabelArchStable:         "amd64",
		},
		// Every place some pool offers s-4 in, priced the same for all pools.
		Offerings: []factorizedv1alpha1.Offering{
			{Zone: "zone-a", CapacityType: "on-demand", Weight: "0.2"},
			{Zone: "zone-a", CapacityType: "spot", Weight: "0.06"},
			{Zone: "zone-b", CapacityType: "on-demand", Weight: "0.2"},
		},
	}
	if s4.Name != "s-4" || !equality.Semantic.DeepEqual(s4.Spec, wantS4) {
		t.Errorf("catalog entry %s = %+v\nwant %+v", s4.Name, s4.Spec, wantS4)
	}

	pools := map[string]*factorizedv1alpha1.CapacityPool{}
	for _, pool := range desired.CapacityPools {
		pools[pool.Name] = pool
	}
	general, batch, big := pools["general"], pools["batch"], pools["big"]
	if general == nil || batch == nil || big == nil {
		t.Fatalf("pools = %v, want general, batch and big", desired.CapacityPools)
	}

	wantBatch := factorizedv1alpha1.CapacityPoolSpec{
		Requirements: []corev1.NodeSelectorRequirement{
			{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"s-8", "s-4"}},
			{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"zone-a"}},
			{Key: sdav1alpha1.LabelCapacityType, Operator: corev1.NodeSelectorOpIn, Values: []string{"on-demand", "spot"}},
		},
		Template: factorizedv1alpha1.NodeTemplate{
			Labels: map[string]string{"workload": "batch"},
			Taints: []corev1.Taint{{Key: "workload", Value: "batch", Effect: corev1.TaintEffectNoSchedule}},
		},
	}
	if !equality.Semantic.DeepEqual(batch.Spec, wantBatch) {
		t.Errorf("batch spec = %+v\nwant %+v", batch.Spec, wantBatch)
	}

	for _, tc := range []struct {
		pool *factorizedv1alpha1.CapacityPool
		want []factorizedv1alpha1.PoolInstanceType
	}{
		{pool: general, want: []factorizedv1alpha1.PoolInstanceType{
			{Name: "s-2", Allocatable: allocatable("1900m", "7680Mi")},
			{Name: "s-4", Allocatable: allocatable("3900m", "15872Mi")},
		}},
		// Sorted by name.
		{pool: batch, want: []factorizedv1alpha1.PoolInstanceType{
			{Name: "s-4", Allocatable: allocatable("3900m", "15872Mi")},
			{Name: "s-8", Allocatable: allocatable("7900m", "32256Mi")},
		}},
		{pool: big, want: []factorizedv1alpha1.PoolInstanceType{{Name: "s-8", Allocatable: allocatable("7900m", "30Gi")}}},
	} {
		if got := tc.pool.Status.InstanceTypes; !equality.Semantic.DeepEqual(got, tc.want) {
			t.Errorf("%s status.instanceTypes = %+v\nwant %+v", tc.pool.Name, got, tc.want)
		}
	}
}

func TestFactorizedPublish(t *testing.T) {
	managed := map[string]string{managedByLabel: managedByValue}
	stalePool := &factorizedv1alpha1.CapacityPool{ObjectMeta: metav1.ObjectMeta{Name: "removed", Labels: managed}}
	staleType := &factorizedv1alpha1.InstanceType{ObjectMeta: metav1.ObjectMeta{Name: "s-64", Labels: managed}}
	foreignType := &factorizedv1alpha1.InstanceType{ObjectMeta: metav1.ObjectMeta{Name: "someone-elses"}}
	// Someone else marked part of general unavailable; publishing keeps it.
	outage := factorizedv1alpha1.PoolUnavailable{Reason: "IPSpaceExhausted", Until: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))}
	general := &factorizedv1alpha1.CapacityPool{
		ObjectMeta: metav1.ObjectMeta{Name: "general", Labels: managed},
		Status:     factorizedv1alpha1.CapacityPoolStatus{Unavailable: []factorizedv1alpha1.PoolUnavailable{outage}},
	}
	p := newFactorized(t, stalePool, staleType, foreignType, general)
	ctx := context.Background()

	// Twice: the second run must find everything up to date.
	for range 2 {
		if err := p.Publish(ctx); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}

	desired, err := p.Desired()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range desired.CapacityPools {
		got := &factorizedv1alpha1.CapacityPool{}
		if err := p.Client.Get(ctx, client.ObjectKeyFromObject(want), got); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(got.Spec, want.Spec) || !equality.Semantic.DeepEqual(got.Status.InstanceTypes, want.Status.InstanceTypes) {
			t.Errorf("CapacityPool %s = %+v %+v, want %+v %+v", want.Name, got.Spec, got.Status, want.Spec, want.Status)
		}
		if want.Name == "general" && !equality.Semantic.DeepEqual(got.Status.Unavailable, []factorizedv1alpha1.PoolUnavailable{outage}) {
			t.Errorf("general status.unavailable = %+v, want the outage kept", got.Status.Unavailable)
		}
	}
	var types factorizedv1alpha1.InstanceTypeList
	if err := p.Client.List(ctx, &types); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, it := range types.Items {
		names = append(names, it.Name)
	}
	slices.Sort(names)
	if want := []string{"s-2", "s-4", "s-8", "someone-elses"}; !slices.Equal(names, want) {
		t.Errorf("InstanceTypes = %v, want %v: stale published ones deleted, others kept", names, want)
	}
	if err := p.Client.Get(ctx, client.ObjectKeyFromObject(stalePool), stalePool); err == nil {
		t.Errorf("stale CapacityPool %s wasn't deleted", stalePool.Name)
	}
}

// The expanded model renders one Offering per pool, instance type, zone and
// capacity type, with the instance type's labels apart from the pool
// template's.
func TestExpandedDesired(t *testing.T) {
	f := newFactorized(t)
	desired, err := (&Expanded{Config: f.Config}).Desired()
	if err != nil {
		t.Fatal(err)
	}
	// general: 2 types x 2 zones; batch: 2 types x 1 zone x 2 capacity types;
	// big: 1 type x 2 zones.
	if len(desired) != 10 {
		t.Fatalf("got %d Offerings, want one per pool, instance type, zone and capacity type: %v", len(desired), slices.Sorted(maps.Keys(desired)))
	}
	got := desired["batch.s-4.zone-a.spot"]
	if got == nil {
		t.Fatalf("no batch.s-4.zone-a.spot in %v", slices.Sorted(maps.Keys(desired)))
	}
	want := expandedv1alpha1.OfferingSpec{
		Pool:         "batch",
		InstanceType: "s-4",
		Zone:         "zone-a",
		CapacityType: "spot",
		Labels: map[string]string{
			corev1.LabelInstanceTypeStable: "s-4",
			corev1.LabelOSStable:           "linux",
			corev1.LabelArchStable:         "amd64",
		},
		Template: expandedv1alpha1.NodeTemplate{
			Labels: map[string]string{"workload": "batch"},
			Taints: []corev1.Taint{{Key: "workload", Value: "batch", Effect: corev1.TaintEffectNoSchedule}},
		},
		Capacity:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("16Gi"), corev1.ResourcePods: resource.MustParse("110")},
		Allocatable: allocatable("3900m", "15872Mi"),
		Weight:      "0.06",
	}
	if !equality.Semantic.DeepEqual(got.Spec, want) {
		t.Errorf("batch.s-4.zone-a.spot = %+v\nwant %+v", got.Spec, want)
	}
	if got.Labels[sdav1alpha1.LabelPool] != "batch" || len(got.Labels) != 2 {
		t.Errorf("object labels = %v, want the pool and managed-by labels only", got.Labels)
	}
}

func TestExpandedPublish(t *testing.T) {
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := expandedv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	stale := &expandedv1alpha1.Offering{ObjectMeta: metav1.ObjectMeta{Name: "removed.s-2.zone-a.on-demand", Labels: map[string]string{managedByLabel: managedByValue}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stale).Build()
	p := &Expanded{Client: c, Config: cfg, Workers: 3}
	ctx := context.Background()
	for range 2 {
		if err := p.Publish(ctx); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}
	var list expandedv1alpha1.OfferingList
	if err := c.List(ctx, &list); err != nil {
		t.Fatal(err)
	}
	desired, err := p.Desired()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range list.Items {
		names = append(names, o.Name)
		if !equality.Semantic.DeepEqual(o.Spec, desired[o.Name].Spec) {
			t.Errorf("Offering %s = %+v, want %+v", o.Name, o.Spec, desired[o.Name].Spec)
		}
	}
	if want := slices.Sorted(maps.Keys(desired)); !slices.Equal(slices.Sorted(slices.Values(names)), want) {
		t.Errorf("Offerings = %v, want %v", names, want)
	}
}
