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
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
)

// kwokNodeAnnotation makes the kwok controller manage the node: it marks it
// ready, renews its lease and runs the pods bound to it.
const kwokNodeAnnotation = "kwok.x-k8s.io/node"

// Reconciler turns a NodeClaim into a kwok Node named after the claim, after
// the pool's provisioning delay.
type Reconciler struct {
	Client client.Client
	Scheme *runtime.Scheme
	Config *config.Config
	// Now returns the current time; tests override it.
	Now func() time.Time
}

// SetupWithManager registers the reconciler.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&sdav1alpha1.NodeClaim{}).
		Named("nodeclaim-actuator").
		Complete(r)
}

// Reconcile moves a NodeClaim towards Provisioned or Failed.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	claim := &sdav1alpha1.NodeClaim{}
	if err := r.Client.Get(ctx, req.NamespacedName, claim); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	switch {
	case claim.DeletionTimestamp != nil,
		claim.Status.Phase == sdav1alpha1.NodeClaimProvisioned,
		claim.Status.Phase == sdav1alpha1.NodeClaimFailed:
		return ctrl.Result{}, nil
	}

	tmpl, err := r.Config.Template(claim.Spec.Pool, claim.Spec.InstanceType)
	if err == nil && !r.Config.Offers(claim.Spec.Pool, claim.Spec.InstanceType, claim.Spec.Zone, claim.Spec.CapacityType) {
		err = fmt.Errorf("pool %s doesn't offer %s in %s as %s", claim.Spec.Pool, claim.Spec.InstanceType, claim.Spec.Zone, claim.Spec.CapacityType)
	}
	if err != nil {
		logger.Info("Rejecting NodeClaim", "nodeClaim", claim.Name, "reason", err.Error())
		return ctrl.Result{}, r.setStatus(ctx, claim, sdav1alpha1.NodeClaimFailed, "", err.Error())
	}
	if claim.Status.Phase == "" {
		if err := r.setStatus(ctx, claim, sdav1alpha1.NodeClaimPending, "", ""); err != nil {
			return ctrl.Result{}, err
		}
	}

	pool, _ := r.Config.Pool(claim.Spec.Pool)
	if wait := claim.CreationTimestamp.Add(pool.ProvisioningDelay.Duration).Sub(r.now()); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	node, err := r.newNode(claim, tmpl)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Client.Create(ctx, node); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, fmt.Errorf("creating node %s: %w", node.Name, err)
	}
	logger.Info("Provisioned node", "nodeClaim", claim.Name, "pool", claim.Spec.Pool, "instanceType", claim.Spec.InstanceType,
		"zone", claim.Spec.Zone, "capacityType", claim.Spec.CapacityType)
	return ctrl.Result{}, r.setStatus(ctx, claim, sdav1alpha1.NodeClaimProvisioned, node.Name, "")
}

func (r *Reconciler) newNode(claim *sdav1alpha1.NodeClaim, tmpl *config.NodeTemplate) (*corev1.Node, error) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   claim.Name,
			Labels: config.NodeLabels(tmpl, claim.Spec.Zone, claim.Spec.CapacityType, claim.Name),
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

func (r *Reconciler) setStatus(ctx context.Context, claim *sdav1alpha1.NodeClaim, phase sdav1alpha1.NodeClaimPhase, nodeName, message string) error {
	claim.Status = sdav1alpha1.NodeClaimStatus{Phase: phase, NodeName: nodeName, Message: message}
	if err := r.Client.Status().Update(ctx, claim); err != nil {
		return fmt.Errorf("updating NodeClaim %s status to %s: %w", claim.Name, phase, err)
	}
	return nil
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}
