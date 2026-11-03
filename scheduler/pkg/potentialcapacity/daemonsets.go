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
	"slices"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	appslisters "k8s.io/client-go/listers/apps/v1"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/controller/daemon"
)

// daemonSetOverhead simulates the DaemonSet pods a new node would get.
//
// It uses the DaemonSet controller's own predicate, so the set of DaemonSets
// matches what the controller will create once the node registers. Static
// pods aren't visible to the scheduler before a node exists; providers must
// account for them in the allocatable they advertise.
type daemonSetOverhead struct {
	daemonSets appslisters.DaemonSetLister
}

// podsFor returns the DaemonSet pods that would run on the node, sorted by name.
func (d *daemonSetOverhead) podsFor(logger klog.Logger, node *v1.Node) ([]*v1.Pod, error) {
	daemonSets, err := d.daemonSets.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	var pods []*v1.Pod
	for _, ds := range daemonSets {
		if ds.DeletionTimestamp != nil {
			continue
		}
		if shouldRun, _ := daemon.NodeShouldRunDaemonPod(logger, node, ds); !shouldRun {
			continue
		}
		pod := daemon.NewPod(ds, node.Name)
		// NewPod leaves name and UID empty; NodeInfo and some plugins key pods by them.
		pod.Name = ds.Name + "-" + node.Name
		pod.UID = types.UID("virtual-" + ds.Namespace + "-" + ds.Name + "-" + node.Name)
		pods = append(pods, pod)
	}
	slices.SortFunc(pods, func(a, b *v1.Pod) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return pods, nil
}
