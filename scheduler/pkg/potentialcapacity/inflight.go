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
	"strconv"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/scheduler/pkg/karpentersolver"
)

// claimState is where a claim of the store is in its life (006 §3.1).
type claimState int

const (
	// stateHeld: in memory only; pods may join and narrow it.
	stateHeld claimState = iota
	// stateWriting: the creator is writing it; it no longer narrows.
	stateWriting
	// stateWritten: the NodeClaim exists; pods may join while it has room.
	stateWritten
)

func (s claimState) String() string {
	switch s {
	case stateHeld:
		return "held"
	case stateWriting:
		return "writing"
	default:
		return "written"
	}
}

// record is one claim of the store.
type record struct {
	claim   *karpentersolver.Claim
	state   claimState
	created time.Time
	// changed is when a pod last joined or left.
	changed time.Time
	// object is the written NodeClaim, as last seen.
	object *sdav1alpha1.NodeClaim
	// writtenRequests are the requests last written, by Create or a patch.
	writtenRequests v1.ResourceList
	// patching is set while a patch of the requests is in flight.
	patching bool
	// forceDown lets the next patch lower the requests of a launched claim:
	// pods that joined too late were released.
	forceDown bool
	// verified is the offering Filter last accepted the claim's pods on
	// (karpenter-verified).
	verified *karpentersolver.Offering
}

// observe records a newer version of the written NodeClaim. Create and patch
// responses race with informer events, so an older version, or our own
// object without a resourceVersion, never replaces a newer one. Caller holds
// the store's mu.
func (r *record) observe(claim *sdav1alpha1.NodeClaim) {
	if r.object == nil || newerVersion(claim.ResourceVersion, r.object.ResourceVersion) {
		r.object = claim
	}
}

// newerVersion reports whether resourceVersion a is newer than b. They are
// opaque, but etcd's are increasing integers; an unparsable one is never
// newer.
func newerVersion(a, b string) bool {
	av, aErr := strconv.ParseUint(a, 10, 64)
	bv, bErr := strconv.ParseUint(b, 10, 64)
	return aErr == nil && (bErr != nil || av > bv)
}

// launched reports whether the provider launched the claim's node.
func (r *record) launched() bool {
	if r.object == nil {
		return false
	}
	phase := r.object.Status.Phase
	return phase == sdav1alpha1.NodeClaimLaunched || phase == sdav1alpha1.NodeClaimReady
}

// store is the plugin's own record of the claims whose node isn't usable yet,
// and of the pods planned on them.
//
// Locking: mu guards the claims and the solver's catalog. The planner holds
// it while it runs Filter, and Filter takes the scheduling queue's lock to
// read nominated pods. PreEnqueue and the queueing hints run with the queue's
// lock held, so they must not wait for mu: they read podClaim under podMu,
// which nothing holds while taking another lock. Order: mu before podMu;
// never call the API or handle.Activate while holding either.
type store struct {
	mu     sync.Mutex
	claims map[string]*record

	podMu    sync.RWMutex
	podClaim map[types.UID]string
}

func newStore() *store {
	return &store{claims: map[string]*record{}, podClaim: map[types.UID]string{}}
}

// claimOf returns the store's claim for a pod. Caller holds mu.
func (s *store) claimOf(uid types.UID) (string, *record) {
	name := s.claimName(uid)
	if name == "" {
		return "", nil
	}
	return name, s.claims[name]
}

// claimName returns the name of the store's claim for a pod, or "". It only
// takes podMu, so it is safe under the scheduling queue's lock.
func (s *store) claimName(uid types.UID) string {
	s.podMu.RLock()
	defer s.podMu.RUnlock()
	return s.podClaim[uid]
}

func (s *store) setPodClaim(uid types.UID, name string) {
	s.podMu.Lock()
	defer s.podMu.Unlock()
	s.podClaim[uid] = name
}

// deletePodClaim forgets a pod's claim, if it is the given one ("" for any).
func (s *store) deletePodClaim(uid types.UID, name string) {
	s.podMu.Lock()
	defer s.podMu.Unlock()
	if name == "" || s.podClaim[uid] == name {
		delete(s.podClaim, uid)
	}
}

// add records a new held claim. Caller holds mu.
func (s *store) add(c *karpentersolver.Claim, now time.Time) *record {
	r := &record{claim: c, state: stateHeld, created: now, changed: now}
	s.claims[c.Name] = r
	for _, pod := range c.Pods {
		s.setPodClaim(pod.UID, c.Name)
	}
	return r
}

// joined records that a pod joined a claim. Caller holds mu.
func (s *store) joined(r *record, pod *v1.Pod, now time.Time) {
	r.changed = now
	s.setPodClaim(pod.UID, r.claim.Name)
}

// releasePod removes a pod from its claim. A held claim left without pods is
// dropped; it was never written. Caller holds mu.
func (s *store) releasePod(uid types.UID, now time.Time) (claimName string, released bool) {
	name, r := s.claimOf(uid)
	s.deletePodClaim(uid, "")
	if r == nil {
		return name, false
	}
	released = r.claim.RemovePod(uid)
	r.changed = now
	if r.state == stateHeld && len(r.claim.Pods) == 0 {
		delete(s.claims, name)
	}
	return name, released
}

// drop forgets a claim and returns its pods, to be activated by the caller
// once it has released mu. Caller holds mu.
func (s *store) drop(name string) []*v1.Pod {
	r, ok := s.claims[name]
	if !ok {
		return nil
	}
	delete(s.claims, name)
	for _, pod := range r.claim.Pods {
		s.deletePodClaim(pod.UID, name)
	}
	return r.claim.Pods
}

// needsPatch reports whether a written claim's requests should be patched to
// the given ones: they differ from what was last written and no patch is in
// flight. Once the node is launched, requests are only raised, by joins, or
// lowered after a late join didn't fit (forceDown); a pod that left a launched
// claim doesn't shrink it. Caller holds mu.
func (r *record) needsPatch(requests v1.ResourceList) bool {
	if r.state != stateWritten || r.patching || equality.Semantic.DeepEqual(requests, r.writtenRequests) {
		return false
	}
	if !r.launched() || r.forceDown {
		return true
	}
	for name, q := range requests {
		if written, ok := r.writtenRequests[name]; !ok || q.Cmp(written) > 0 {
			return true
		}
	}
	return false
}
