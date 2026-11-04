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
	"testing"

	v1 "k8s.io/api/core/v1"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
)

// Pins down the failure mode of a provider that under-delivers every node (see
// the README): the scheduler trusts the advertised allocatable, so each node
// that arrives too small makes it order another node of the same type, without
// bound. Violation detection in the provider, which lowers the advertised
// bound, is what should end the loop; this test changes when it exists.
func TestPostFilterReordersUnderDeliveredTypeWithoutBound(t *testing.T) {
	pod := testPod("p", "3")
	var claims []*sdav1alpha1.NodeClaim
	var nodes []*v1.Node
	for attempt := 1; attempt <= 5; attempt++ {
		// PostFilter only runs when the pod fits no node, so every node
		// delivered so far was too small for it.
		pl, client := fixture{instanceTypes: generalPool(), claims: claims, nodes: nodes}.plugin(t)
		nominated, status := runPostFilter(t, pl, pod)
		created := createdClaims(client)
		if len(created) != 1 || nominated != created[0].Name {
			t.Fatalf("attempt %d: nominated to %q with %d new claims, want one new claim (status: %v)", attempt, nominated, len(created), status.Message())
		}
		if got := created[0].Spec.InstanceType; got != "s-4" {
			t.Fatalf("attempt %d: new claim for %s, want s-4, the cheapest type by advertised allocatable", attempt, got)
		}
		delivered := created[0].DeepCopy()
		delivered.Status.Phase = sdav1alpha1.NodeClaimProvisioned
		claims = append(claims, delivered)
		nodes = append(nodes, readyNode(delivered.Name))
		pod = nominatedPod(pod, delivered.Name)
	}
}
