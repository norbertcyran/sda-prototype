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
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/labels"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	sdalisters "example.com/sda-prototype/pkg/client/listers/sda/v1alpha1"
)

// assumeCache remembers NodeClaims this scheduler created until the informer
// has them. Without it, consecutive scheduling cycles that run before the
// informer catches up would not see the new claim and would create duplicates.
type assumeCache struct {
	mu     sync.Mutex
	claims map[string]assumedClaim
	ttl    time.Duration
	now    func() time.Time
}

type assumedClaim struct {
	claim   *sdav1alpha1.NodeClaim
	created time.Time
}

func newAssumeCache(ttl time.Duration) *assumeCache {
	return &assumeCache{
		claims: map[string]assumedClaim{},
		ttl:    ttl,
		now:    time.Now,
	}
}

func (c *assumeCache) add(claim *sdav1alpha1.NodeClaim) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claims[claim.Name] = assumedClaim{claim: claim, created: c.now()}
}

// forget drops a claim once the informer has seen it. Without it, a claim
// deleted right after creation would be served from the cache until the TTL.
func (c *assumeCache) forget(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.claims, name)
}

// list returns the claims known to the informer plus the assumed ones it
// doesn't have yet. Assumed claims are dropped once the informer has them, or
// after the TTL (e.g. when a claim was deleted right after creation).
func (c *assumeCache) list(lister sdalisters.NodeClaimLister) ([]*sdav1alpha1.NodeClaim, error) {
	claims, err := lister.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	known := make(map[string]bool, len(claims))
	for _, claim := range claims {
		known[claim.Name] = true
	}
	for name, a := range c.claims {
		switch {
		case known[name], c.now().Sub(a.created) > c.ttl:
			delete(c.claims, name)
		default:
			claims = append(claims, a.claim)
		}
	}
	return claims, nil
}
