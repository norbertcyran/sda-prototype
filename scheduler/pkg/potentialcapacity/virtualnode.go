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
	"maps"
	"slices"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/pkg/scheduler/framework"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
)

// newVirtualNode builds the Node a candidate would produce if it were
// provisioned under the given name. The provider renders real nodes from the
// same facts, so pod constraints evaluated here hold on the real node.
func newVirtualNode(name string, c *Candidate) *v1.Node {
	nodeLabels := make(map[string]string, len(c.Labels)+1)
	maps.Copy(nodeLabels, c.Labels)
	nodeLabels[v1.LabelHostname] = name
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      nodeLabels,
			Annotations: map[string]string{sdav1alpha1.AnnotationVirtual: "true"},
		},
		Spec: v1.NodeSpec{
			Taints: slices.Clone(c.Taints),
		},
		Status: v1.NodeStatus{
			Capacity:    c.Capacity.DeepCopy(),
			Allocatable: c.Allocatable.DeepCopy(),
			Conditions:  []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}},
		},
	}
}

// newVirtualNodeInfo wraps a virtual node into the NodeInfo that Filter plugins
// evaluate, together with the DaemonSet pods that would run on it. Counting
// those pods up front is what makes the free space match the real node.
func newVirtualNodeInfo(node *v1.Node, daemonSetPods []*v1.Pod) *framework.NodeInfo {
	nodeInfo := framework.NewNodeInfo(daemonSetPods...)
	nodeInfo.SetNode(node)
	return nodeInfo
}
