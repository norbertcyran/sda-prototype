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

// Package karpentersolver is Karpenter's provisioning solver, mirrored from
// sigs.k8s.io/karpenter v1.14.1 and adapted to a flat list of Offerings (one
// per pool, instance type, zone and capacity type).
//
// There is no dependency on sigs.k8s.io/karpenter: the code is copied.
// samber/lo is replaced by slices/maps, multierr by errors.Join,
// operatorpkg/option by plain parameters, controller-runtime logging by klog.
//
// # Provenance
//
//	requirement.go     pkg/scheduling/requirement.go
//	requirements.go    pkg/scheduling/requirements.go
//	taints.go          pkg/scheduling/taints.go
//	preferences.go     pkg/controllers/provisioning/scheduling/preferences.go
//	daemonoverhead.go  pkg/controllers/provisioning/scheduling/scheduler.go (DaemonOverheadGroup and friends)
//	claim.go           pkg/controllers/provisioning/scheduling/nodeclaim.go
//	solver.go          pkg/controllers/provisioning/scheduling/scheduler.go (trySchedule, add, addToInflightNode, addToNewNodeClaim)
//	catalog.go, resources.go, doc.go are new.
//
// # What changed
//
// requirement.go, requirements.go:
//   - MinValues, NewRequirementWithFlexibility and label/value normalisation are gone.
//   - The Gte/Lte operators (Karpenter API only) are gone; bounds come from Gt/Lt
//     and are written back as Gt/Lt, since core/v1 has nothing else.
//   - Lt MinInt yields DoesNotExist, like Gt MaxInt (no underflow).
//   - Compatible takes the keys that may be undefined as an argument instead of
//     the global v1.WellKnownLabels; the catalog supplies Catalog.WellKnown.
//   - NewPodRequirements picks the heaviest preferred term (the first one on ties,
//     matching the stable sort in Relax) without sorting the pod in place: the
//     pod may be an informer object. Karpenter sorts it with sort.Slice.
//   - Requirements.NodeSelectorRequirements returns core/v1 requirements sorted by key.
//   - String no longer hides Karpenter's restricted labels.
//   - An allocation-free intersects is added for the offering filter.
//
// taints.go: only Tolerates/ToleratesPod are kept (no ephemeral taints, no
// Merge). ToleratesHard is new: it ignores PreferNoSchedule, as the
// scheduler's TaintToleration Filter does; karpenter-verified uses it.
//
// preferences.go: Relax keeps Karpenter's order. The pod-affinity,
// pod-anti-affinity and ScheduleAnyway-spread steps drop nothing, since there
// is no topology port; dropping them would only cost an identical retry.
// Logging is klog at V(5). Adding the PreferNoSchedule toleration copies the
// slice first.
//
// daemonoverhead.go:
//   - A group holds offerings, not instance types; each offering carries the
//     1-based index of its group (0 = no overhead).
//   - The overhead includes pods: <number of DaemonSet pods>.
//   - Host ports and DRA are dropped.
//   - DaemonSet pods are built once by daemon.NewPod (the DaemonSet
//     controller's), and the test runs once per (pool, distinct label set),
//     not once per offering. It does not mutate the pod: PreferNoSchedule
//     taints are skipped (ToleratesHard, equivalent to Karpenter's added
//     toleration) and the required terms are tried in turn, as Karpenter's
//     loop of removeRequiredNodeAffinityTerm does.
//
// claim.go:
//   - Volumes, DRA, reserved offerings, minValues and topology are gone; the
//     topology call site is a comment.
//   - filterOfferings replaces filterInstanceTypesByRequirements: per offering,
//     the label test and the resource test (requests plus the offering's group
//     overhead); offerings marked unavailable until a later time are skipped.
//     The inner loop over an instance type's offerings and the "has an
//     offering" flag disappear. The label test additionally requires every
//     claim key that is not the hostname, not a pool-template key and not in
//     the offering, to be NotIn or DoesNotExist: Karpenter's instance types
//     define every well-known key (DoesNotExist when absent), whereas an
//     Offering only carries the keys it sets. The DaemonSet test does the same.
//   - Catalog.Memo caches the label test per shared Requirements within one call.
//   - A Frozen (written) claim applies a join rule in CanAdd: a pod may join
//     only if it excludes no offering that has room. Add keeps its
//     requirements, which are immutable once written.
//   - DaemonOverhead takes the minimum over the survivors' groups (Karpenter's
//     addDaemonRequests) or the maximum. Unlike Karpenter, a group with no
//     overhead makes the minimum empty instead of being skipped.
//   - NodeClaimSpec is new, with Karpenter's bound of 600 instance types.
//   - RemovePod is new.
//
// solver.go: Solve, the queue, existing nodes, limits and parallelizeUntil
// are gone. One pod per call; pools are tried in name order (no pool weights).
// NewClaimOptions is new (karpenter-verified). HasPodToPodRules is new.
//
// # Known quirk, kept on purpose
//
// A pod whose own requirements contradict each other on one key (In{2} and
// In{1}, or NotIn{v} and In{v}, in one term) collapses to DoesNotExist
// through Karpenter's Intersection rather than being refused. The key is
// then met by any offering and pool that lack the label, so karpenter-pure
// can open a claim that the scheduler's Filter would reject; the pod never
// binds there. Karpenter behaves the same way. karpenter-verified catches it
// through Filter, at the cost of walking every such survivor (up to
// maxFilterCalls).
package karpentersolver
