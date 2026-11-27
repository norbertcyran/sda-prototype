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

package potentialcapacity

import (
	"context"
	"fmt"

	v1 "k8s.io/api/core/v1"
	resourcehelper "k8s.io/component-helpers/resource"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
)

// planner finds room for a pod that fits no existing node: on a claim whose
// node does not exist yet, or on a new claim. It returns the claim's name, or
// "" with the reason.
type planner interface {
	plan(ctx context.Context, state fwk.CycleState, pod *v1.Pod) (claimName string, status *fwk.Status)
}

// scanPlanner is P1's search, used for the factorized model: pack the pod
// onto a written claim that pins its offering, or create a claim for the
// cheapest candidate of the catalog that passes Filter.
type scanPlanner struct {
	pl *PotentialCapacity
}

func (p *scanPlanner) plan(ctx context.Context, state fwk.CycleState, pod *v1.Pod) (string, *fwk.Status) {
	pl := p.pl
	logger := klog.FromContext(ctx)
	claims, err := pl.liveClaims()
	if err != nil {
		return "", fwk.AsStatus(err)
	}
	catalog, err := pl.source.Catalog()
	if err != nil {
		return "", fwk.AsStatus(err)
	}

	// Pack the pod onto an in-flight claim with room for it. Pods already
	// nominated to the claim are added by RunFilterPluginsWithNominatedPods.
	for _, claim := range claims {
		if pl.nodeReadyInCycle(claim.Name) {
			continue // Regular filtering already evaluated the claim's node.
		}
		instanceType, zone, capacityType, ok := claimOffering(claim)
		if !ok {
			logger.V(2).Info("Skipping NodeClaim that leaves its offering open; packing onto it isn't supported yet", "nodeClaim", claim.Name)
			continue
		}
		c := catalog.Lookup(claim.Spec.Pool, instanceType, zone, capacityType)
		if c == nil || !pl.fits(ctx, state, pod, claim.Name, c) {
			continue
		}
		logger.V(2).Info("Nominating pod to in-flight NodeClaim", "pod", klog.KObj(pod), "nodeClaim", claim.Name, "candidate", c.String())
		return claim.Name, fwk.NewStatus(fwk.Unschedulable, fmt.Sprintf("nominated to in-flight NodeClaim %s", claim.Name))
	}

	// Otherwise order the cheapest potential node the pod fits.
	candidates := catalog.Candidates()
	requests := resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{})
	for _, c := range candidates {
		// Cheap check before building a node; Filter does the exact one,
		// including DaemonSet pods.
		if !fitsAllocatable(requests, c.Allocatable) || !pl.fits(ctx, state, pod, virtualNodeName(c), c) {
			continue
		}
		claim, err := pl.createClaim(ctx, pod, c)
		if err != nil {
			return "", fwk.AsStatus(fmt.Errorf("creating NodeClaim for %s: %w", c, err))
		}
		logger.V(2).Info("Created NodeClaim", "pod", klog.KObj(pod), "nodeClaim", claim.Name, "candidate", c.String(), "price", c.Price)
		pl.handle.EventRecorder().Eventf(pod, nil, v1.EventTypeNormal, "NodeClaimCreated", "Scheduling", "Created NodeClaim %s for %s", claim.Name, c)
		return claim.Name, fwk.NewStatus(fwk.Unschedulable, fmt.Sprintf("created NodeClaim %s for %s", claim.Name, c))
	}
	return "", fwk.NewStatus(fwk.Unschedulable, fmt.Sprintf("no potential node fits the pod (%d candidates)", len(candidates)))
}
