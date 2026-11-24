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

// Package actuator fulfills NodeClaims by creating kwok nodes.
package actuator

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
)

// kwokNodeAnnotation makes the kwok controller manage the node: it marks it
// ready, renews its lease and runs the pods bound to it.
const kwokNodeAnnotation = "kwok.x-k8s.io/node"

// Reasons of the Launched condition when a claim fails.
const (
	reasonUnknownPool         = "UnknownPool"
	reasonInvalidRequirements = "InvalidRequirements"
	reasonNoOffering          = "NoOffering"
	reasonTooSmall            = "RequestsExceedAllocatable"
)

// Reconciler turns a NodeClaim into a kwok Node named after the claim, after
// the pool's provisioning delay, and marks the claim Ready once the node is
// Ready and has room for the claim's requests.
type Reconciler struct {
	Client client.Client
	// Reader lists nodes around the cache, for pools that under-deliver to
	// their first nodes (see otherPoolNodes). Default: the manager's API reader.
	Reader client.Reader
	Scheme *runtime.Scheme
	Config *config.Config
	// Now returns the current time; tests override it.
	Now func() time.Time
}

// SetupWithManager registers the reconciler.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Reader == nil {
		r.Reader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&sdav1alpha1.NodeClaim{}).
		// Nodes are owned by their claims; their readiness moves claims to
		// Ready. Only updates that can do that count: the node's creation
		// would requeue the claim before the cache has its Launched status.
		Owns(&corev1.Node{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return false },
			GenericFunc: func(event.GenericEvent) bool { return false },
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldNode, oldOK := e.ObjectOld.(*corev1.Node)
				newNode, newOK := e.ObjectNew.(*corev1.Node)
				return oldOK && newOK && nodeReady(newNode) &&
					(!nodeReady(oldNode) || !equality.Semantic.DeepEqual(oldNode.Status.Allocatable, newNode.Status.Allocatable))
			},
		})).
		Named("nodeclaim-actuator").
		Complete(r)
}

// Reconcile moves a NodeClaim through Pending and Launched to Ready, or to
// Failed.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	claim := &sdav1alpha1.NodeClaim{}
	if err := r.Client.Get(ctx, req.NamespacedName, claim); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	switch {
	case claim.DeletionTimestamp != nil,
		claim.Status.Phase == sdav1alpha1.NodeClaimReady,
		claim.Status.Phase == sdav1alpha1.NodeClaimFailed:
		return ctrl.Result{}, nil
	case claim.Status.Phase == sdav1alpha1.NodeClaimLaunched:
		return ctrl.Result{}, r.markReady(ctx, claim)
	}

	l, reason, err := r.resolve(claim)
	if err != nil {
		logger.Info("Rejecting NodeClaim", "nodeClaim", claim.Name, "reason", err.Error())
		claim.Status.Phase = sdav1alpha1.NodeClaimFailed
		meta.SetStatusCondition(&claim.Status.Conditions, metav1.Condition{
			Type: sdav1alpha1.ConditionLaunched, Status: metav1.ConditionFalse, Reason: reason, Message: err.Error(),
			ObservedGeneration: claim.Generation,
		})
		return ctrl.Result{}, r.updateStatus(ctx, claim)
	}
	pool, _ := r.Config.Pool(claim.Spec.Pool)
	if wait := claim.CreationTimestamp.Add(pool.ProvisioningDelay.Duration).Sub(r.now()); wait > 0 {
		if claim.Status.Phase == "" {
			claim.Status.Phase = sdav1alpha1.NodeClaimPending
			if err := r.updateStatus(ctx, claim); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	poolNodes, err := r.otherPoolNodes(ctx, pool, claim.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	delivered, err := r.Config.Delivered(pool.Name, l.instanceType, poolNodes)
	if err != nil {
		return ctrl.Result{}, err
	}
	node, err := r.newNode(claim, l, delivered)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Client.Create(ctx, node); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, fmt.Errorf("creating node %s: %w", node.Name, err)
	}
	logger.Info("Launched node", "nodeClaim", claim.Name, "pool", claim.Spec.Pool, "instanceType", l.instanceType,
		"zone", l.zone, "capacityType", l.capacityType, "generation", claim.Generation)
	if pool.UnderDeliver.Affects(poolNodes) {
		logger.Info("Node has less allocatable than advertised, on purpose", "node", node.Name,
			"advertised", l.template.Allocatable, "delivered", delivered.Allocatable)
	}

	claim.Status.Phase = sdav1alpha1.NodeClaimLaunched
	claim.Status.ObservedGeneration = claim.Generation
	claim.Status.NodeName = node.Name
	claim.Status.ProviderID = node.Spec.ProviderID
	// What the provider believes the node has. A pool that under-delivers on
	// purpose doesn't know it does, so the node can have less.
	claim.Status.Allocatable = l.template.Allocatable
	claim.Status.Resolved = &sdav1alpha1.ResolvedOffering{InstanceType: l.instanceType, Zone: l.zone, CapacityType: l.capacityType}
	meta.SetStatusCondition(&claim.Status.Conditions, metav1.Condition{
		Type: sdav1alpha1.ConditionLaunched, Status: metav1.ConditionTrue, Reason: "NodeCreated",
		Message: fmt.Sprintf("Created node %s: %s in %s, %s", node.Name, l.instanceType, l.zone, l.capacityType), ObservedGeneration: claim.Generation,
	})
	return ctrl.Result{}, r.updateStatus(ctx, claim)
}

// launch is the offering the provider picked for a claim.
type launch struct {
	instanceType, zone, capacityType string
	// template is what the provider advertises for the instance type in the
	// claim's pool.
	template *config.NodeTemplate
	price    float64
}

// resolve picks the cheapest offering of the claim's pool whose node labels
// satisfy the claim's requirements and whose advertised allocatable covers
// the claim's requests. On failure it also returns the reason for the claim's
// Launched condition.
func (r *Reconciler) resolve(claim *sdav1alpha1.NodeClaim) (*launch, string, error) {
	pool, ok := r.Config.Pool(claim.Spec.Pool)
	if !ok {
		return nil, reasonUnknownPool, fmt.Errorf("unknown pool %q", claim.Spec.Pool)
	}
	selector, err := sdav1alpha1.RequirementsSelector(claim.Spec.Requirements)
	if err != nil {
		return nil, reasonInvalidRequirements, fmt.Errorf("invalid requirements: %w", err)
	}
	var matching, fitting []*launch
	for _, typeName := range pool.InstanceTypes {
		tmpl, err := r.Config.Template(pool.Name, typeName)
		if err != nil {
			return nil, reasonNoOffering, err
		}
		offerings, err := r.Config.Offerings(pool.Name, typeName)
		if err != nil {
			return nil, reasonNoOffering, err
		}
		for _, o := range offerings {
			if !selector.Matches(labels.Set(config.NodeLabels(tmpl, o.Zone, o.CapacityType, claim.Name))) {
				continue
			}
			l := &launch{instanceType: typeName, zone: o.Zone, capacityType: o.CapacityType, template: tmpl, price: o.Price}
			matching = append(matching, l)
			if covers(tmpl.Allocatable, claim.Spec.Resources.Requests) {
				fitting = append(fitting, l)
			}
		}
	}
	switch {
	case len(matching) == 0:
		return nil, reasonNoOffering, fmt.Errorf("pool %s has no offering that satisfies the requirements %v", pool.Name, selector)
	case len(fitting) == 0:
		return nil, reasonTooSmall, fmt.Errorf("no offering of pool %s that satisfies the requirements has room for the requests %v", pool.Name, claim.Spec.Resources.Requests)
	}
	return slices.MinFunc(fitting, func(a, b *launch) int {
		return cmp.Or(cmp.Compare(a.price, b.price), cmp.Compare(a.instanceType, b.instanceType),
			cmp.Compare(a.zone, b.zone), cmp.Compare(a.capacityType, b.capacityType))
	}), "", nil
}

// markReady moves a launched claim to Ready once its node is Ready and its
// allocatable covers the claim's requests. Until then, resources that appear
// late, such as GPUs, keep the claim Launched.
func (r *Reconciler) markReady(ctx context.Context, claim *sdav1alpha1.NodeClaim) error {
	node := &corev1.Node{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: claim.Status.NodeName}, node); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !nodeReady(node) || !covers(node.Status.Allocatable, claim.Spec.Resources.Requests) {
		return nil
	}
	claim.Status.Phase = sdav1alpha1.NodeClaimReady
	meta.SetStatusCondition(&claim.Status.Conditions, metav1.Condition{
		Type: sdav1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "NodeReady",
		Message: "The node is Ready and its allocatable covers the requests", ObservedGeneration: claim.Generation,
	})
	return r.updateStatus(ctx, claim)
}

// otherPoolNodes counts the nodes of a pool besides the claim's own, for pools
// that under-deliver only to their first nodes. Counting nodes instead of
// keeping a counter keeps the actuator stateless: the count survives provider
// restarts and starts over once the pool's nodes are deleted, which makes the
// demo repeatable. Claims are reconciled one at a time and Reader bypasses the
// cache, so the node the previous reconcile created is always counted.
func (r *Reconciler) otherPoolNodes(ctx context.Context, pool *config.Pool, claimName string) (int, error) {
	if pool.UnderDeliver == nil || pool.UnderDeliver.Nodes == 0 {
		return 0, nil
	}
	var nodes corev1.NodeList
	if err := r.Reader.List(ctx, &nodes, client.MatchingLabels{sdav1alpha1.LabelPool: pool.Name}); err != nil {
		return 0, fmt.Errorf("listing nodes of pool %s: %w", pool.Name, err)
	}
	count := 0
	for _, node := range nodes.Items {
		if node.Name != claimName && node.DeletionTimestamp == nil && node.Annotations[sdav1alpha1.AnnotationNodeClaim] != "" {
			count++
		}
	}
	return count, nil
}

// newNode renders the node from the provider's own pool template; the claim's
// labels and taints record what the scheduler planned with.
func (r *Reconciler) newNode(claim *sdav1alpha1.NodeClaim, l *launch, tmpl *config.NodeTemplate) (*corev1.Node, error) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   claim.Name,
			Labels: config.NodeLabels(tmpl, l.zone, l.capacityType, claim.Name),
			Annotations: map[string]string{
				kwokNodeAnnotation:              "fake",
				sdav1alpha1.AnnotationNodeClaim: claim.Name,
			},
		},
		Spec: corev1.NodeSpec{
			Taints:     tmpl.Taints,
			ProviderID: "kwok://" + claim.Name,
		},
		Status: corev1.NodeStatus{
			Capacity:    tmpl.Capacity,
			Allocatable: tmpl.Allocatable,
		},
	}
	// Deleting the claim deletes the node.
	if err := controllerutil.SetControllerReference(claim, node, r.Scheme); err != nil {
		return nil, err
	}
	return node, nil
}

func (r *Reconciler) updateStatus(ctx context.Context, claim *sdav1alpha1.NodeClaim) error {
	if err := r.Client.Status().Update(ctx, claim); err != nil {
		return fmt.Errorf("updating NodeClaim %s status to %s: %w", claim.Name, claim.Status.Phase, err)
	}
	return nil
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// covers reports whether allocatable has at least the requested amount of
// every resource.
func covers(allocatable, requests corev1.ResourceList) bool {
	for name, request := range requests {
		if available, ok := allocatable[name]; request.Sign() > 0 && (!ok || available.Cmp(request) < 0) {
			return false
		}
	}
	return true
}

func nodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
