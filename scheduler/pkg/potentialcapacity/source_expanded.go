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
	"fmt"
	"maps"
	"slices"
	"strconv"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	expandedlisters "example.com/sda-prototype/pkg/client/listers/expanded/v1alpha1"
)

// expandedSource reads the expanded model: one InstanceType per (pool,
// instance type), each with its offerings. A candidate is one offering.
type expandedSource struct {
	instanceTypes expandedlisters.InstanceTypeLister
}

var _ CandidateSource = &expandedSource{}

func (s *expandedSource) Candidates() ([]*Candidate, error) {
	its, err := s.instanceTypes.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	var candidates []*Candidate
	for _, it := range its {
		for _, o := range it.Spec.Offerings {
			c, err := candidateFromExpanded(it, o)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, c)
		}
	}
	return candidates, nil
}

func (s *expandedSource) Lookup(pool, instanceType, zone, capacityType string) (*Candidate, error) {
	its, err := s.instanceTypes.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	for _, it := range its {
		if it.Spec.Pool != pool || it.Spec.InstanceType != instanceType {
			continue
		}
		for _, o := range it.Spec.Offerings {
			if o.Zone == zone && o.CapacityType == capacityType {
				return candidateFromExpanded(it, o)
			}
		}
	}
	return nil, nil
}

func candidateFromExpanded(it *expandedv1alpha1.InstanceType, o expandedv1alpha1.Offering) (*Candidate, error) {
	price, err := strconv.ParseFloat(o.Price, 64)
	if err != nil {
		return nil, fmt.Errorf("InstanceType %s: invalid price %q: %w", it.Name, o.Price, err)
	}
	nodeLabels := make(map[string]string, len(it.Spec.Labels)+4)
	maps.Copy(nodeLabels, it.Spec.Labels)
	nodeLabels[v1.LabelInstanceTypeStable] = it.Spec.InstanceType
	nodeLabels[sdav1alpha1.LabelPool] = it.Spec.Pool
	nodeLabels[v1.LabelTopologyZone] = o.Zone
	nodeLabels[sdav1alpha1.LabelCapacityType] = o.CapacityType
	return &Candidate{
		Pool:         it.Spec.Pool,
		InstanceType: it.Spec.InstanceType,
		Zone:         o.Zone,
		CapacityType: o.CapacityType,
		Labels:       nodeLabels,
		Taints:       slices.Clone(it.Spec.Taints),
		Capacity:     it.Spec.Capacity.DeepCopy(),
		Allocatable:  it.Spec.Allocatable.DeepCopy(),
		Price:        price,
	}, nil
}
