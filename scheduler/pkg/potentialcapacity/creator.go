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
	"encoding/json"
	"fmt"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
)

const (
	// creatorTick is how often the creator looks for claims to write.
	creatorTick = 25 * time.Millisecond
	// maxConcurrentWrites bounds the Creates and patches in flight.
	maxConcurrentWrites = 8
	// createAttempts and createRetryDelay bound the retries of one Create.
	createAttempts   = 3
	createRetryDelay = 100 * time.Millisecond
)

// runCreator writes held claims once they stop changing, and patches the
// requests of written claims that pods joined or left (006 §3.4).
func (p *karpenterPlanner) runCreator(ctx context.Context) {
	logger := klog.FromContext(ctx).WithName("creator")
	writes := make(chan struct{}, maxConcurrentWrites)
	ticker := time.NewTicker(creatorTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		creates, patches := p.due()
		for _, claim := range creates {
			writes <- struct{}{}
			go func() {
				defer func() { <-writes }()
				p.create(ctx, logger, claim)
			}()
		}
		for _, patch := range patches {
			writes <- struct{}{}
			go func() {
				defer func() { <-writes }()
				p.patch(ctx, logger, patch)
			}()
		}
	}
}

// requestsPatch is a patch of one written claim's requests.
type requestsPatch struct {
	name     string
	requests v1.ResourceList
	previous v1.ResourceList
}

// due moves held claims that are ready to be written to writing and returns
// their NodeClaims, plus the requests patches written claims need.
func (p *karpenterPlanner) due() ([]*sdav1alpha1.NodeClaim, []requestsPatch) {
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	now := p.now()
	holdIdle, holdMax := p.pl.args.HoldIdle.Duration, p.pl.args.HoldMax.Duration
	var creates []*sdav1alpha1.NodeClaim
	var patches []requestsPatch
	for _, r := range p.store.claims {
		switch r.state {
		case stateHeld:
			if now.Sub(r.changed) < holdIdle && now.Sub(r.created) < holdMax {
				continue
			}
			// From now on the claim can't narrow: its requirements are
			// about to be written, and they are immutable.
			r.state = stateWriting
			r.claim.Frozen = true
			creates = append(creates, p.nodeClaimFor(r))
		case stateWritten:
			if requests := r.claim.NodeClaimSpec(p.verified).Resources.Requests; r.needsPatch(requests) {
				r.patching = true
				patches = append(patches, requestsPatch{name: r.claim.Name, requests: requests, previous: r.writtenRequests})
			}
		}
	}
	return creates, patches
}

// nodeClaimFor builds the NodeClaim of a claim (006 §2.5). Caller holds the
// store's lock.
func (p *karpenterPlanner) nodeClaimFor(r *record) *sdav1alpha1.NodeClaim {
	claim := &sdav1alpha1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:   r.claim.Name,
			Labels: map[string]string{sdav1alpha1.LabelPool: r.claim.Pool.Name},
		},
		Spec: r.claim.NodeClaimSpec(p.verified),
	}
	if len(r.claim.Pods) > 0 {
		first := r.claim.Pods[0]
		claim.Annotations = map[string]string{sdav1alpha1.AnnotationFirstPod: first.Namespace + "/" + first.Name}
	}
	return claim
}

// create writes a claim, retrying a few times. If it can't, the claim is
// dropped and its pods plan again.
func (p *karpenterPlanner) create(ctx context.Context, logger klog.Logger, claim *sdav1alpha1.NodeClaim) {
	var err error
	for attempt := range createAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(createRetryDelay):
			}
		}
		var created *sdav1alpha1.NodeClaim
		created, err = p.pl.client.SdaV1alpha1().NodeClaims().Create(ctx, claim, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			created, err = claim, nil
		}
		if err == nil {
			p.store.mu.Lock()
			if r, ok := p.store.claims[claim.Name]; ok {
				r.state, r.writtenRequests = stateWritten, created.Spec.Resources.Requests
				r.observe(created)
			}
			p.store.mu.Unlock()
			p.pl.assumed.add(created)
			logger.V(2).Info("Created NodeClaim", "nodeClaim", claim.Name, "pool", claim.Spec.Pool, "requests", claim.Spec.Resources.Requests)
			return
		}
	}
	p.createFailures.Add(1)
	logger.Error(err, "Creating NodeClaim failed; its pods plan again", "nodeClaim", claim.Name)
	p.store.mu.Lock()
	pods := p.store.drop(claim.Name)
	p.store.mu.Unlock()
	for _, pod := range pods {
		p.pl.handle.EventRecorder().Eventf(pod, nil, v1.EventTypeWarning, "NodeClaimCreateFailed", "Scheduling", "Creating NodeClaim %s failed: %v", claim.Name, err)
	}
	p.pl.activate(logger, pods)
}

// patch writes a claim's requests with a merge patch. Resources that were
// requested before and aren't anymore are removed explicitly.
func (p *karpenterPlanner) patch(ctx context.Context, logger klog.Logger, patch requestsPatch) {
	requests := map[v1.ResourceName]interface{}{}
	for name := range patch.previous {
		requests[name] = nil
	}
	for name, q := range patch.requests {
		requests[name] = q.String()
	}
	data, err := json.Marshal(map[string]interface{}{"spec": map[string]interface{}{"resources": map[string]interface{}{"requests": requests}}})
	if err == nil {
		var patched *sdav1alpha1.NodeClaim
		patched, err = p.pl.client.SdaV1alpha1().NodeClaims().Patch(ctx, patch.name, types.MergePatchType, data, metav1.PatchOptions{})
		if err == nil {
			p.store.mu.Lock()
			if r, ok := p.store.claims[patch.name]; ok {
				r.writtenRequests = patch.requests
				r.observe(patched)
				// A late join may have been released while this patch was in
				// flight; then the next patch must still lower the requests.
				if equality.Semantic.DeepEqual(r.claim.NodeClaimSpec(p.verified).Resources.Requests, patch.requests) {
					r.forceDown = false
				}
			}
			p.store.mu.Unlock()
		}
	}
	p.store.mu.Lock()
	if r, ok := p.store.claims[patch.name]; ok {
		r.patching = false
	}
	p.store.mu.Unlock()
	if err != nil && !apierrors.IsNotFound(err) {
		logger.Error(fmt.Errorf("patching requests of NodeClaim %s: %w", patch.name, err), "Will retry")
	} else if err == nil {
		logger.V(2).Info("Patched NodeClaim requests", "nodeClaim", patch.name, "requests", patch.requests)
	}
}
