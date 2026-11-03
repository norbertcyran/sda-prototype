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
	"cmp"
	"fmt"
	"slices"

	v1 "k8s.io/api/core/v1"
)

// Candidate is one way to provision a node: a pool, an instance type and a
// pinned offering (zone, capacity type), with everything needed to build the
// virtual node it would produce. Every capacity model is translated into
// candidates, so the rest of the plugin doesn't depend on the model.
type Candidate struct {
	Pool         string
	InstanceType string
	Zone         string
	CapacityType string

	// Labels are the node's labels, including zone, capacity type and pool,
	// but not the hostname.
	Labels      map[string]string
	Taints      []v1.Taint
	Capacity    v1.ResourceList
	Allocatable v1.ResourceList

	// Price is the hourly price; only its order across candidates matters.
	Price float64
}

// String identifies the candidate in logs and messages.
func (c *Candidate) String() string {
	return fmt.Sprintf("%s/%s/%s/%s", c.Pool, c.InstanceType, c.Zone, c.CapacityType)
}

// CandidateSource translates one representation of potential capacity into
// candidates. There is one implementation per capacity model.
type CandidateSource interface {
	// Candidates lists every candidate for a new NodeClaim.
	Candidates() ([]*Candidate, error)
	// Lookup returns the candidate with the given pinned choices, or nil if it
	// isn't offered anymore. It's used to rebuild the virtual node of an
	// in-flight NodeClaim.
	Lookup(pool, instanceType, zone, capacityType string) (*Candidate, error)
}

// sortCandidates orders candidates cheapest first. Ties are broken by name so
// the result doesn't depend on informer ordering.
func sortCandidates(candidates []*Candidate) {
	slices.SortStableFunc(candidates, func(a, b *Candidate) int {
		return cmp.Or(
			cmp.Compare(a.Price, b.Price),
			cmp.Compare(a.Pool, b.Pool),
			cmp.Compare(a.InstanceType, b.InstanceType),
			cmp.Compare(a.Zone, b.Zone),
			cmp.Compare(a.CapacityType, b.CapacityType),
		)
	})
}
