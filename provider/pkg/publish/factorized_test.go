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
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	factorizedv1alpha1 "example.com/sda-prototype/api/factorized/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
)

// general and batch reserve the same resources, written differently, so they
// must share a profile; big reserves more memory and gets its own.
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
  instanceTypes: [s-4, s-8]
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
		WithStatusSubresource(&factorizedv1alpha1.CapacityPool{}).
		WithObjects(objects...).
		Build()
	return &Factorized{Client: c, Config: cfg}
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
		BasePrice: "0.2",
	}
	if s4.Name != "s-4" || !equality.Semantic.DeepEqual(s4.Spec, wantS4) {
		t.Errorf("catalog entry %s = %+v, want %+v", s4.Name, s4.Spec, wantS4)
	}

	pools := map[string]*factorizedv1alpha1.CapacityPool{}
	for _, pool := range desired.CapacityPools {
		pools[pool.Name] = pool
	}
	general, batch, big := pools["general"], pools["batch"], pools["big"]
	if general == nil || batch == nil || big == nil {
		t.Fatalf("pools = %v, want general, batch and big", desired.CapacityPools)
	}
	if general.Status.ShapeProfile != batch.Status.ShapeProfile {
		t.Errorf("general and batch reference profiles %s and %s; the same reserved resources must share one",
			general.Status.ShapeProfile, batch.Status.ShapeProfile)
	}
	if big.Status.ShapeProfile == general.Status.ShapeProfile {
		t.Errorf("big shares profile %s with general despite reserving more memory", big.Status.ShapeProfile)
	}

	wantBatch := factorizedv1alpha1.CapacityPoolSpec{
		InstanceTypeSelector: []corev1.NodeSelectorRequirement{
			{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"s-4", "s-8"}},
		},
		Requirements: []corev1.NodeSelectorRequirement{
			{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"zone-a"}},
			{Key: sdav1alpha1.LabelCapacityType, Operator: corev1.NodeSelectorOpIn, Values: []string{"on-demand", "spot"}},
		},
		Template: factorizedv1alpha1.NodeTemplate{
			Labels: map[string]string{"workload": "batch"},
			Taints: []corev1.Taint{{Key: "workload", Value: "batch", Effect: corev1.TaintEffectNoSchedule}},
		},
		// No modifier for on-demand: its multiplier is 1.
		PriceModifiers: []factorizedv1alpha1.PriceModifier{{
			Requirements: []corev1.NodeSelectorRequirement{
				{Key: sdav1alpha1.LabelCapacityType, Operator: corev1.NodeSelectorOpIn, Values: []string{"spot"}},
			},
			Multiplier: "0.3",
		}},
	}
	if !equality.Semantic.DeepEqual(batch.Spec, wantBatch) {
		t.Errorf("batch spec = %+v\nwant %+v", batch.Spec, wantBatch)
	}

	profiles := map[string]*factorizedv1alpha1.ShapeProfile{}
	for _, profile := range desired.ShapeProfiles {
		profiles[profile.Name] = profile
	}
	if len(profiles) != 2 {
		t.Fatalf("got %d ShapeProfiles, want 2", len(profiles))
	}
	allocatable := func(cpu, memory string) corev1.ResourceList {
		return corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpu),
			corev1.ResourceMemory: resource.MustParse(memory),
			corev1.ResourcePods:   resource.MustParse("110"),
		}
	}
	// The shared profile covers the types of both pools that use it.
	wantShared := []factorizedv1alpha1.Shape{
		{InstanceType: "s-2", Allocatable: allocatable("1900m", "7680Mi")},
		{InstanceType: "s-4", Allocatable: allocatable("3900m", "15872Mi")},
		{InstanceType: "s-8", Allocatable: allocatable("7900m", "32256Mi")},
	}
	if got := profiles[general.Status.ShapeProfile].Status.Shapes; !equality.Semantic.DeepEqual(got, wantShared) {
		t.Errorf("shared profile shapes = %+v\nwant %+v", got, wantShared)
	}
	wantBig := []factorizedv1alpha1.Shape{{InstanceType: "s-8", Allocatable: allocatable("7900m", "30Gi")}}
	if got := profiles[big.Status.ShapeProfile].Status.Shapes; !equality.Semantic.DeepEqual(got, wantBig) {
		t.Errorf("big profile shapes = %+v\nwant %+v", got, wantBig)
	}
}

func TestFactorizedPublish(t *testing.T) {
	managed := map[string]string{managedByLabel: managedByValue}
	stalePool := &factorizedv1alpha1.CapacityPool{
		ObjectMeta: metav1.ObjectMeta{Name: "removed", Labels: managed},
		Status:     factorizedv1alpha1.CapacityPoolStatus{ShapeProfile: "old-config"},
	}
	staleProfile := &factorizedv1alpha1.ShapeProfile{ObjectMeta: metav1.ObjectMeta{Name: "old-config", Labels: managed}}
	staleType := &factorizedv1alpha1.InstanceType{ObjectMeta: metav1.ObjectMeta{Name: "s-64", Labels: managed}}
	foreignType := &factorizedv1alpha1.InstanceType{ObjectMeta: metav1.ObjectMeta{Name: "someone-elses"}}
	p := newFactorized(t, stalePool, staleProfile, staleType, foreignType)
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
		if !equality.Semantic.DeepEqual(got.Spec, want.Spec) || got.Status != want.Status {
			t.Errorf("CapacityPool %s = %+v %+v, want %+v %+v", want.Name, got.Spec, got.Status, want.Spec, want.Status)
		}
	}
	for _, want := range desired.ShapeProfiles {
		got := &factorizedv1alpha1.ShapeProfile{}
		if err := p.Client.Get(ctx, client.ObjectKeyFromObject(want), got); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(got.Status, want.Status) {
			t.Errorf("ShapeProfile %s = %+v, want %+v", want.Name, got.Status, want.Status)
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
	for _, stale := range []client.Object{stalePool, staleProfile} {
		if err := p.Client.Get(ctx, client.ObjectKeyFromObject(stale), stale); err == nil {
			t.Errorf("stale %T %s wasn't deleted", stale, stale.GetName())
		}
	}
}
