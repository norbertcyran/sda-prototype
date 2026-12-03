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

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
)

// nodeClaimResource is how the scheduler names NodeClaims in cluster events:
// <plural>.<version>.<group>.
const nodeClaimResource fwk.EventResource = "nodeclaims.v1alpha1." + sdav1alpha1.GroupName

// PreEnqueue keeps a pod that waits for a claim's node out of the active
// queue until the node is ready, so that unrelated cluster events don't retry
// it. It runs with the scheduling queue's lock held: two map lookups and one
// node lookup, no listing.
func (pl *PotentialCapacity) PreEnqueue(_ context.Context, pod *v1.Pod) *fwk.Status {
	if !pl.args.gate() {
		return nil
	}
	name := pl.gatingClaim(pod)
	if name == "" || pl.nodeReadyInInformer(name) {
		return nil
	}
	return fwk.NewStatus(fwk.UnschedulableAndUnresolvable, "waiting for NodeClaim "+name)
}

// gatingClaim returns the claim a pod waits for: the store's claim for the
// pod, or, after a restart, the written claim it is nominated to. "" when the
// pod waits for nothing, or its claim failed or was deleted.
//
// It runs under the scheduling queue's lock, so it must not take the store's
// mu, which the planner holds while Filter takes the queue's lock.
func (pl *PotentialCapacity) gatingClaim(pod *v1.Pod) string {
	if name := pl.inflight.claimName(pod.UID); name != "" {
		return name
	}
	name := pod.Status.NominatedNodeName
	if name == "" {
		return ""
	}
	claim, err := pl.claims.Get(name)
	if err != nil || claim.DeletionTimestamp != nil || claim.Status.Phase == sdav1alpha1.NodeClaimFailed {
		return ""
	}
	return name
}

// nodeReadyInInformer reports whether a claim's node exists and is Ready. Its
// allocatable isn't compared with the claim's requests: a node that came up
// smaller than promised (S6) must let its pods through so that Filter rejects
// it and they plan again. Telling late extended resources, such as GPUs,
// from such a shortfall is left for later.
func (pl *PotentialCapacity) nodeReadyInInformer(name string) bool {
	node, err := pl.nodes.Get(name)
	return err == nil && nodeReady(node)
}

// EventsToRegister lists the events that can open the gate: an update or
// deletion of the pod's claim, and its node appearing or turning ready.
func (pl *PotentialCapacity) EventsToRegister(context.Context) ([]fwk.ClusterEventWithHint, error) {
	return []fwk.ClusterEventWithHint{
		{Event: fwk.ClusterEvent{Resource: nodeClaimResource, ActionType: fwk.Update | fwk.Delete}, QueueingHintFn: pl.isPodsClaim},
		{
			// nodeReady checks the not-ready and unreachable taints too.
			Event:          fwk.ClusterEvent{Resource: fwk.Node, ActionType: fwk.Add | fwk.UpdateNodeCondition | fwk.UpdateNodeTaint | fwk.UpdateNodeAllocatable},
			QueueingHintFn: pl.isPodsClaim,
		},
	}, nil
}

// isPodsClaim queues a gated pod only for events about its own claim or the
// claim's node, which share a name. NodeClaim events come from a dynamic
// informer as unstructured objects, so only the name is read.
func (pl *PotentialCapacity) isPodsClaim(_ klog.Logger, pod *v1.Pod, oldObj, newObj interface{}) (fwk.QueueingHint, error) {
	obj := newObj
	if obj == nil {
		obj = oldObj
	}
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return fwk.Queue, err
	}
	if name := pl.gatingClaim(pod); name == "" || name == accessor.GetName() {
		return fwk.Queue, nil
	}
	return fwk.QueueSkip, nil
}
