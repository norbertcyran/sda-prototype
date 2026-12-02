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

// Package burstgrow is an experiment about bursts of pods that fit no real
// node, and when PostFilter should grow a claim (a node being planned) rather
// than order another node.
//
// # The simulator
//
// Pods are decided one by one, as PostFilter would for pods that fit no real
// node, with three choices, tried in order:
//
//   - join: put the pod on a claim that has room;
//   - grow: change the instance type of a claim that hasn't launched yet
//     (it is held for the next 100 pods, unless the policy says otherwise)
//     to a bigger type of the same pool, zone and capacity type;
//   - new: order the cheapest node the pod fits, found by walking the
//     catalog's candidates cheapest first.
//
// Every choice is confirmed by the real kube-scheduler Filter plugins
// (TaintToleration, NodeAffinity, NodeResourcesFit, NodePorts) on a NodeInfo
// that holds the claim's DaemonSet pods and every pod already on it, so fit
// is cumulative and host ports are respected. Arithmetic on allocatable only
// ranks options and skips machines that are too small. The catalog is 10
// broad pools over 968 instance types in 4 zones, on-demand and spot, priced
// either in proportion to size or with bigger machines costing 4% more per
// CPU with each doubling. Cost is the sum of the claims' offering weights.
//
// # The growth rules compared
//
//   - no growing: the cheapest node for each pod that fits no claim;
//   - one pod ahead: grow if price(grown) <= price(current) + price(a node
//     for this pod alone);
//   - always grow a held claim to the smallest type that takes the pod;
//   - the full-node rule, the one proposed: grow a held claim to the
//     smallest type that takes the pod only if that type's price per pod,
//     when full of pods like this one (after DaemonSets and the pod-count
//     limit), is no worse than the current type's.
//
// # What the tests show
//
// TestGrowthRulesOnSmallBursts (4 and 30 pods of 500m CPU, 1Gi): looking one
// pod ahead stalls on 2-CPU nodes, because going from 2 to 4 CPU for one more
// pod costs more than a 1-CPU node, and with a size premium it never grows.
// Always growing overpays when bigger machines cost more per CPU. From 30
// pods on, the full-node rule is never dearer than not growing, and with the
// premium never dearer than always growing. Its only regret is the burst's
// last claim, grown for pods that never came: at 4 pods with the premium it
// costs 0.051 against 0.047 for four 1-CPU nodes.
//
// TestHostPortsNeverShareAClaim and TestMixedWorkloads: no two pods with the
// same host port share a claim, a pod never lands where a DaemonSet pod holds
// its port, and on mixed bursts every growing policy costs no more than
// ordering a node per pod.
//
// TestBurstOf2000 and TestBurstOf2000HoldAndBacklog (run with
// SDA_EXPERIMENTS=1) measure the 2,000-pod burst. The full-node rule is the
// cheapest of the four on both catalogs: 21 claims of 48 CPU and one of 4 on
// the linear catalog (56 CPU would hit the 110-pod limit before its CPU is
// full), 87 of 12 CPU with the premium. Always growing orders 19 claims but
// costs more; looking one pod ahead orders 667 claims of 2 CPU, or never
// grows with the premium. Deciding all 2,000 pods with the full-node rule or
// always growing takes about 0.1 s, under 0.1 ms per pod, with about 2,300
// Filter calls.
//
// # Limits
//
// The simulator has no queue, no API server and no real nodes: every pod is
// pending and decided once, in arrival order. A grown claim is checked by
// Filter for the incoming pod only; the pods already on it have no node
// affinity in these workloads, so they accept every type of the pool.
package burstgrow
