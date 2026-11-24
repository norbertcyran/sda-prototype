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

package actuator

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
)

const testConfig = `
zones: [zone-a, zone-b]
instanceTypes:
- {name: s-2, cpu: "2", memory: 8Gi, price: 0.10}
- {name: s-4, cpu: "4", memory: 16Gi, price: 0.20}
pools:
- name: general
  instanceTypes: [s-4]
  zones: [zone-a]
  reserved: {cpu: 100m}
  taints: [{key: dedicated, value: general, effect: NoSchedule}]
  provisioningDelay: 10s
- name: mixed
  instanceTypes: [s-2, s-4]
  capacityTypes:
  - {name: on-demand, priceMultiplier: 1}
  - {name: spot, priceMultiplier: 0.3}
- name: first-short
  instanceTypes: [s-4]
  underDeliver: {resources: {memory: 2Gi}, nodes: 1}
- name: always-short
  instanceTypes: [s-4]
  underDeliver: {resources: {memory: 2Gi}}
`

func newReconciler(t *testing.T, now time.Time, claims ...*sdav1alpha1.NodeClaim) *Reconciler {
	t.Helper()
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sdav1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	builder := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&sdav1alpha1.NodeClaim{})
	for _, claim := range claims {
		builder = builder.WithObjects(claim)
	}
	c := builder.Build()
	return &Reconciler{Client: c, Reader: c, Scheme: scheme, Config: cfg, Now: func() time.Time { return now }}
}

// newClaim returns a claim for s-4 in a zone, on-demand, as the scheduler
// creates them.
func newClaim(name, pool, zone string, created time.Time) *sdav1alpha1.NodeClaim {
	return &sdav1alpha1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), CreationTimestamp: metav1.NewTime(created), Generation: 1},
		Spec: sdav1alpha1.NodeClaimSpec{
			Pool:      pool,
			Resources: sdav1alpha1.NodeClaimResources{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("1")}},
			Requirements: []corev1.NodeSelectorRequirement{
				in(corev1.LabelInstanceTypeStable, "s-4"),
				in(corev1.LabelTopologyZone, zone),
				in(sdav1alpha1.LabelCapacityType, config.CapacityTypeOnDemand),
			},
		},
	}
}

func in(key string, values ...string) corev1.NodeSelectorRequirement {
	return corev1.NodeSelectorRequirement{Key: key, Operator: corev1.NodeSelectorOpIn, Values: values}
}

func reconcile(t *testing.T, r *Reconciler, name string) (ctrl.Result, *sdav1alpha1.NodeClaim) {
	t.Helper()
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	claim := &sdav1alpha1.NodeClaim{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: name}, claim); err != nil {
		t.Fatal(err)
	}
	return result, claim
}

func TestReconcileWaitsForProvisioningDelay(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := newReconciler(t, created.Add(4*time.Second), newClaim("nc-a", "general", "zone-a", created))

	result, claim := reconcile(t, r, "nc-a")
	if result.RequeueAfter != 6*time.Second {
		t.Errorf("RequeueAfter = %v, want 6s", result.RequeueAfter)
	}
	if claim.Status.Phase != sdav1alpha1.NodeClaimPending {
		t.Errorf("phase = %q, want Pending", claim.Status.Phase)
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "nc-a"}, &corev1.Node{}); err == nil {
		t.Error("node exists before the provisioning delay passed")
	}
}

func TestReconcileCreatesNode(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := newReconciler(t, created.Add(time.Minute), newClaim("nc-a", "general", "zone-a", created))

	_, claim := reconcile(t, r, "nc-a")
	wantStatus := sdav1alpha1.NodeClaimStatus{
		Phase:              sdav1alpha1.NodeClaimLaunched,
		ObservedGeneration: 1,
		NodeName:           "nc-a",
		ProviderID:         "kwok://nc-a",
		Allocatable: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("3900m"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		},
		Resolved: &sdav1alpha1.ResolvedOffering{InstanceType: "s-4", Zone: "zone-a", CapacityType: config.CapacityTypeOnDemand},
	}
	gotStatus := claim.Status.DeepCopy()
	gotStatus.Conditions = nil
	if !equality.Semantic.DeepEqual(*gotStatus, wantStatus) {
		t.Fatalf("status = %+v\nwant %+v", *gotStatus, wantStatus)
	}
	if !meta.IsStatusConditionTrue(claim.Status.Conditions, sdav1alpha1.ConditionLaunched) {
		t.Errorf("conditions = %v, want Launched", claim.Status.Conditions)
	}
	node := &corev1.Node{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "nc-a"}, node); err != nil {
		t.Fatal(err)
	}
	wantLabels := map[string]string{
		corev1.LabelInstanceTypeStable: "s-4",
		corev1.LabelTopologyZone:       "zone-a",
		corev1.LabelHostname:           "nc-a",
		sdav1alpha1.LabelPool:          "general",
		sdav1alpha1.LabelCapacityType:  config.CapacityTypeOnDemand,
	}
	for key, value := range wantLabels {
		if node.Labels[key] != value {
			t.Errorf("label %s = %q, want %q", key, node.Labels[key], value)
		}
	}
	if node.Annotations[kwokNodeAnnotation] != "fake" {
		t.Errorf("node isn't marked for kwok: annotations %v", node.Annotations)
	}
	if len(node.Spec.Taints) != 1 || node.Spec.Taints[0].Key != "dedicated" {
		t.Errorf("taints = %v, want the pool's taint", node.Spec.Taints)
	}
	if cpu := node.Status.Allocatable[corev1.ResourceCPU]; cpu.MilliValue() != 3900 {
		t.Errorf("allocatable cpu = %s, want 3900m", cpu.String())
	}
	if len(node.OwnerReferences) != 1 || node.OwnerReferences[0].Name != "nc-a" {
		t.Errorf("owner references = %v, want the claim", node.OwnerReferences)
	}
}

func TestReconcileFailsUnofferedClaims(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tooBig := newClaim("too-big", "general", "zone-a", created)
	tooBig.Spec.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("4")
	badOperator := newClaim("bad-operator", "general", "zone-a", created)
	badOperator.Spec.Requirements[0].Operator = "Near"
	wrongType := newClaim("wrong-type", "general", "zone-a", created)
	wrongType.Spec.Requirements[0] = in(corev1.LabelInstanceTypeStable, "s-2")
	r := newReconciler(t, created.Add(time.Minute),
		newClaim("unknown-pool", "nope", "zone-a", created),
		newClaim("unknown-zone", "general", "zone-z", created),
		wrongType, tooBig, badOperator)

	for name, wantReason := range map[string]string{
		"unknown-pool": reasonUnknownPool,
		"unknown-zone": reasonNoOffering,
		// general has s-2's in its config's catalog, but not in its pool.
		"wrong-type":   reasonNoOffering,
		"too-big":      reasonTooSmall,
		"bad-operator": reasonInvalidRequirements,
	} {
		_, claim := reconcile(t, r, name)
		condition := meta.FindStatusCondition(claim.Status.Conditions, sdav1alpha1.ConditionLaunched)
		if claim.Status.Phase != sdav1alpha1.NodeClaimFailed || condition == nil || condition.Status != metav1.ConditionFalse ||
			condition.Reason != wantReason || condition.Message == "" {
			t.Errorf("%s: status = %+v, want Failed with reason %s and a message", name, claim.Status, wantReason)
		}
		if err := r.Client.Get(context.Background(), types.NamespacedName{Name: name}, &corev1.Node{}); err == nil {
			t.Errorf("%s: a node was created for a failed claim", name)
		}
	}
}

func TestReconcileResolvesOpenRequirements(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	claimFor := func(name, cpu string, requirements ...corev1.NodeSelectorRequirement) *sdav1alpha1.NodeClaim {
		claim := newClaim(name, "mixed", "", created)
		claim.Spec.Resources.Requests[corev1.ResourceCPU] = resource.MustParse(cpu)
		claim.Spec.Requirements = requirements
		return claim
	}
	tests := []struct {
		claim *sdav1alpha1.NodeClaim
		want  sdav1alpha1.ResolvedOffering
	}{
		{
			// Cheapest first, then by zone.
			claim: claimFor("any", "1", in(corev1.LabelInstanceTypeStable, "s-2", "s-4")),
			want:  sdav1alpha1.ResolvedOffering{InstanceType: "s-2", Zone: "zone-a", CapacityType: "spot"},
		},
		{
			// s-2's 1900m allocatable is too small.
			claim: claimFor("big", "3", in(corev1.LabelInstanceTypeStable, "s-2", "s-4")),
			want:  sdav1alpha1.ResolvedOffering{InstanceType: "s-4", Zone: "zone-a", CapacityType: "spot"},
		},
		{
			claim: claimFor("on-demand-in-b", "1",
				in(corev1.LabelTopologyZone, "zone-b"),
				corev1.NodeSelectorRequirement{Key: sdav1alpha1.LabelCapacityType, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"spot"}}),
			want: sdav1alpha1.ResolvedOffering{InstanceType: "s-2", Zone: "zone-b", CapacityType: config.CapacityTypeOnDemand},
		},
	}
	var claims []*sdav1alpha1.NodeClaim
	for _, tc := range tests {
		claims = append(claims, tc.claim)
	}
	r := newReconciler(t, created.Add(time.Minute), claims...)
	for _, tc := range tests {
		_, claim := reconcile(t, r, tc.claim.Name)
		if claim.Status.Resolved == nil || *claim.Status.Resolved != tc.want {
			t.Errorf("%s: resolved %+v, want %+v (status %+v)", tc.claim.Name, claim.Status.Resolved, tc.want, claim.Status)
			continue
		}
		node := &corev1.Node{}
		if err := r.Client.Get(context.Background(), types.NamespacedName{Name: tc.claim.Name}, node); err != nil {
			t.Fatal(err)
		}
		if node.Labels[corev1.LabelInstanceTypeStable] != tc.want.InstanceType || node.Labels[corev1.LabelTopologyZone] != tc.want.Zone ||
			node.Labels[sdav1alpha1.LabelCapacityType] != tc.want.CapacityType {
			t.Errorf("%s: node labels %v, want the resolved offering %+v", tc.claim.Name, node.Labels, tc.want)
		}
	}
}

func TestReconcileMarksReady(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	claim := newClaim("nc-a", "general", "zone-a", created)
	r := newReconciler(t, created.Add(time.Minute), claim)
	if _, got := reconcile(t, r, "nc-a"); got.Status.Phase != sdav1alpha1.NodeClaimLaunched {
		t.Fatalf("phase = %q, want Launched", got.Status.Phase)
	}
	ctx := context.Background()
	node := &corev1.Node{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: "nc-a"}, node); err != nil {
		t.Fatal(err)
	}

	// Not ready yet.
	if _, got := reconcile(t, r, "nc-a"); got.Status.Phase != sdav1alpha1.NodeClaimLaunched {
		t.Fatalf("phase = %q before the node is ready, want Launched", got.Status.Phase)
	}
	// Ready, but missing a requested resource, like a GPU before its device
	// plugin runs. The claim asks for it only now, so that it launched.
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if err := r.Client.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	got := &sdav1alpha1.NodeClaim{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: "nc-a"}, got); err != nil {
		t.Fatal(err)
	}
	got.Spec.Resources.Requests["example.com/gpu"] = resource.MustParse("1")
	if err := r.Client.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if _, got := reconcile(t, r, "nc-a"); got.Status.Phase != sdav1alpha1.NodeClaimLaunched {
		t.Fatalf("phase = %q while the node lacks a requested resource, want Launched", got.Status.Phase)
	}
	node.Status.Allocatable["example.com/gpu"] = resource.MustParse("1")
	if err := r.Client.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	_, got = reconcile(t, r, "nc-a")
	if got.Status.Phase != sdav1alpha1.NodeClaimReady || !meta.IsStatusConditionTrue(got.Status.Conditions, sdav1alpha1.ConditionReady) {
		t.Errorf("status = %+v, want Ready", got.Status)
	}
}

func TestReconcileUnderDelivers(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	full, short := resource.MustParse("16Gi"), resource.MustParse("14Gi")
	// Reconciled in this order. A pool's first nodes are counted within the
	// pool: general-1 doesn't make first-1 the pool's second node.
	steps := []struct {
		claim, pool string
		want        resource.Quantity
	}{
		{claim: "general-1", pool: "general", want: full},
		{claim: "first-1", pool: "first-short", want: short},
		{claim: "always-1", pool: "always-short", want: short},
		{claim: "first-2", pool: "first-short", want: full},
		{claim: "always-2", pool: "always-short", want: short},
		{claim: "general-2", pool: "general", want: full},
	}
	var claims []*sdav1alpha1.NodeClaim
	for _, step := range steps {
		claims = append(claims, newClaim(step.claim, step.pool, "zone-a", created))
	}
	r := newReconciler(t, created.Add(time.Minute), claims...)

	for _, step := range steps {
		reconcile(t, r, step.claim)
		node := &corev1.Node{}
		if err := r.Client.Get(context.Background(), types.NamespacedName{Name: step.claim}, node); err != nil {
			t.Fatal(err)
		}
		if got := node.Status.Allocatable[corev1.ResourceMemory]; got.Cmp(step.want) != 0 {
			t.Errorf("%s: allocatable memory = %s, want %s", step.claim, got.String(), step.want.String())
		}
		if got := node.Status.Capacity[corev1.ResourceMemory]; got.Cmp(full) != 0 {
			t.Errorf("%s: capacity memory = %s, want the instance type's %s", step.claim, got.String(), full.String())
		}
	}
}
