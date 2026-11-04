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
zones: [zone-a]
instanceTypes:
- {name: s-4, cpu: "4", memory: 16Gi, price: 0.20}
pools:
- name: general
  instanceTypes: [s-4]
  reserved: {cpu: 100m}
  taints: [{key: dedicated, value: general, effect: NoSchedule}]
  provisioningDelay: 10s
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

func newClaim(name, pool, zone string, created time.Time) *sdav1alpha1.NodeClaim {
	return &sdav1alpha1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), CreationTimestamp: metav1.NewTime(created)},
		Spec:       sdav1alpha1.NodeClaimSpec{Pool: pool, InstanceType: "s-4", Zone: zone, CapacityType: config.CapacityTypeOnDemand},
	}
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
	if claim.Status.Phase != sdav1alpha1.NodeClaimProvisioned || claim.Status.NodeName != "nc-a" {
		t.Fatalf("status = %+v, want Provisioned on node nc-a", claim.Status)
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
	r := newReconciler(t, created.Add(time.Minute),
		newClaim("unknown-pool", "nope", "zone-a", created),
		newClaim("unknown-zone", "general", "zone-z", created))

	for _, name := range []string{"unknown-pool", "unknown-zone"} {
		_, claim := reconcile(t, r, name)
		if claim.Status.Phase != sdav1alpha1.NodeClaimFailed || claim.Status.Message == "" {
			t.Errorf("%s: status = %+v, want Failed with a message", name, claim.Status)
		}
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
