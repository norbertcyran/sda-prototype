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
	"math/big"
	"slices"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

	factorizedv1alpha1 "example.com/sda-prototype/api/factorized/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	factorizedlisters "example.com/sda-prototype/pkg/client/listers/factorized/v1alpha1"
)

// factorizedSource reads the factorized model and joins it into candidates:
// each pool with the catalog InstanceTypes its selector matches, their
// allocatable from the pool's ShapeProfile, and one candidate per zone and
// capacity type the pool allows, priced with the pool's modifiers. Like the
// expanded source, it reads the listers on every call, so it never serves an
// outdated join; an index maintained on informer events is the next step if
// the scale benchmarks ask for it.
type factorizedSource struct {
	instanceTypes factorizedlisters.InstanceTypeLister
	pools         factorizedlisters.CapacityPoolLister
	profiles      factorizedlisters.ShapeProfileLister
}

var _ CandidateSource = &factorizedSource{}

func (s *factorizedSource) Candidates() ([]*Candidate, error) {
	pools, err := s.pools.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	its, err := s.instanceTypes.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	var candidates []*Candidate
	for _, pool := range pools {
		p, err := s.resolve(pool)
		if err != nil {
			return nil, err
		}
		if p == nil {
			continue
		}
		for _, it := range its {
			cs, err := p.candidates(it)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, cs...)
		}
	}
	return candidates, nil
}

func (s *factorizedSource) Lookup(pool, instanceType, zone, capacityType string) (*Candidate, error) {
	cp, err := s.pools.Get(pool)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p, err := s.resolve(cp)
	if err != nil || p == nil {
		return nil, err
	}
	it, err := s.instanceTypes.Get(instanceType)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cs, err := p.candidates(it)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		if c.Zone == zone && c.CapacityType == capacityType {
			return c, nil
		}
	}
	return nil, nil
}

// resolvedPool is a CapacityPool joined with its ShapeProfile, with its
// requirements parsed.
type resolvedPool struct {
	name          string
	selector      labels.Selector
	zones         []string
	capacityTypes []string
	template      factorizedv1alpha1.NodeTemplate
	modifiers     []priceModifier
	// allocatable by instance type, from the ShapeProfile.
	allocatable map[string]v1.ResourceList
}

type priceModifier struct {
	selector   labels.Selector
	multiplier *big.Rat
}

// resolve joins a pool with the ShapeProfile its status references. It returns
// nil while that profile doesn't exist: the pool's allocatable is unknown then,
// and any other profile may describe a configuration the pool no longer has.
func (s *factorizedSource) resolve(pool *factorizedv1alpha1.CapacityPool) (*resolvedPool, error) {
	if pool.Status.ShapeProfile == "" {
		return nil, nil
	}
	profile, err := s.profiles.Get(pool.Status.ShapeProfile)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	selector, err := selectorFor(pool.Spec.InstanceTypeSelector)
	if err != nil {
		return nil, fmt.Errorf("CapacityPool %s: invalid instanceTypeSelector: %w", pool.Name, err)
	}
	zones, capacityTypes, err := openDimensions(pool.Spec.Requirements)
	if err != nil {
		return nil, fmt.Errorf("CapacityPool %s: %w", pool.Name, err)
	}
	p := &resolvedPool{
		name:          pool.Name,
		selector:      selector,
		zones:         zones,
		capacityTypes: capacityTypes,
		template:      pool.Spec.Template,
		allocatable:   make(map[string]v1.ResourceList, len(profile.Status.Shapes)),
	}
	for _, m := range pool.Spec.PriceModifiers {
		modifierSelector, err := selectorFor(m.Requirements)
		if err != nil {
			return nil, fmt.Errorf("CapacityPool %s: invalid price modifier requirements: %w", pool.Name, err)
		}
		multiplier, err := parseDecimal(m.Multiplier)
		if err != nil {
			return nil, fmt.Errorf("CapacityPool %s: invalid price modifier multiplier: %w", pool.Name, err)
		}
		p.modifiers = append(p.modifiers, priceModifier{selector: modifierSelector, multiplier: multiplier})
	}
	for _, shape := range profile.Status.Shapes {
		p.allocatable[shape.InstanceType] = shape.Allocatable
	}
	return p, nil
}

// candidates returns one candidate per zone and capacity type for a catalog
// InstanceType, or none if the pool doesn't select it or its profile has no
// shape for it yet.
func (p *resolvedPool) candidates(it *factorizedv1alpha1.InstanceType) ([]*Candidate, error) {
	// NodeClaims pin the instance type by name, so the label must match it.
	hardware := make(labels.Set, len(it.Spec.Labels)+1)
	maps.Copy(hardware, it.Spec.Labels)
	hardware[v1.LabelInstanceTypeStable] = it.Name
	if !p.selector.Matches(hardware) {
		return nil, nil
	}
	allocatable, ok := p.allocatable[it.Name]
	if !ok {
		return nil, nil
	}
	basePrice, err := parseDecimal(it.Spec.BasePrice)
	if err != nil {
		return nil, fmt.Errorf("InstanceType %s: invalid basePrice: %w", it.Name, err)
	}
	candidates := make([]*Candidate, 0, len(p.zones)*len(p.capacityTypes))
	for _, zone := range p.zones {
		for _, capacityType := range p.capacityTypes {
			nodeLabels := make(map[string]string, len(hardware)+len(p.template.Labels)+3)
			maps.Copy(nodeLabels, hardware)
			maps.Copy(nodeLabels, p.template.Labels)
			nodeLabels[v1.LabelInstanceTypeStable] = it.Name
			nodeLabels[sdav1alpha1.LabelPool] = p.name
			nodeLabels[v1.LabelTopologyZone] = zone
			nodeLabels[sdav1alpha1.LabelCapacityType] = capacityType
			candidates = append(candidates, &Candidate{
				Pool:         p.name,
				InstanceType: it.Name,
				Zone:         zone,
				CapacityType: capacityType,
				Labels:       nodeLabels,
				Taints:       slices.Clone(p.template.Taints),
				Capacity:     it.Spec.Capacity.DeepCopy(),
				Allocatable:  allocatable.DeepCopy(),
				Price:        p.price(basePrice, nodeLabels),
			})
		}
	}
	return candidates, nil
}

// price applies the modifiers that match a node to the base price. The
// arithmetic is exact and rounded to a float once, so 0.2 × 0.3 gives the same
// float as parsing "0.06" and both models order candidates the same way.
func (p *resolvedPool) price(basePrice *big.Rat, nodeLabels map[string]string) float64 {
	price := new(big.Rat).Set(basePrice)
	for _, m := range p.modifiers {
		if m.selector.Matches(labels.Set(nodeLabels)) {
			price.Mul(price, m.multiplier)
		}
	}
	f, _ := price.Float64()
	return f
}

// openDimensions returns the zones and capacity types a pool allows.
func openDimensions(requirements []v1.NodeSelectorRequirement) (zones, capacityTypes []string, err error) {
	allowed := map[string][]string{}
	for _, r := range requirements {
		if r.Key != v1.LabelTopologyZone && r.Key != sdav1alpha1.LabelCapacityType {
			return nil, nil, fmt.Errorf("requirements on %s aren't supported, only on %s and %s", r.Key, v1.LabelTopologyZone, sdav1alpha1.LabelCapacityType)
		}
		if _, dup := allowed[r.Key]; dup || r.Operator != v1.NodeSelectorOpIn || len(r.Values) == 0 {
			return nil, nil, fmt.Errorf("%s must be listed once, with operator In and at least one value", r.Key)
		}
		allowed[r.Key] = r.Values
	}
	zones, capacityTypes = allowed[v1.LabelTopologyZone], allowed[sdav1alpha1.LabelCapacityType]
	if zones == nil || capacityTypes == nil {
		return nil, nil, fmt.Errorf("requirements must list the allowed values of %s and %s", v1.LabelTopologyZone, sdav1alpha1.LabelCapacityType)
	}
	return zones, capacityTypes, nil
}

var selectionOperators = map[v1.NodeSelectorOperator]selection.Operator{
	v1.NodeSelectorOpIn:           selection.In,
	v1.NodeSelectorOpNotIn:        selection.NotIn,
	v1.NodeSelectorOpExists:       selection.Exists,
	v1.NodeSelectorOpDoesNotExist: selection.DoesNotExist,
	v1.NodeSelectorOpGt:           selection.GreaterThan,
	v1.NodeSelectorOpLt:           selection.LessThan,
}

// selectorFor converts requirements that must all hold into a label selector.
// Unlike a node selector term, no requirements select everything.
func selectorFor(requirements []v1.NodeSelectorRequirement) (labels.Selector, error) {
	selector := labels.NewSelector()
	for _, r := range requirements {
		op, ok := selectionOperators[r.Operator]
		if !ok {
			return nil, fmt.Errorf("unsupported operator %q", r.Operator)
		}
		req, err := labels.NewRequirement(r.Key, op, r.Values)
		if err != nil {
			return nil, err
		}
		selector = selector.Add(*req)
	}
	return selector, nil
}

// parseDecimal parses a decimal string exactly.
func parseDecimal(s string) (*big.Rat, error) {
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() < 0 {
		return nil, fmt.Errorf("%q isn't a non-negative decimal", s)
	}
	return r, nil
}
