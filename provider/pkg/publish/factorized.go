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

package publish

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	factorizedv1alpha1 "example.com/sda-prototype/api/factorized/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
)

// Factorized publishes the factorized capacity model: one catalog InstanceType
// per instance type, with the offerings of every pool that has it, and one
// CapacityPool per pool, with the allocatable of its instance types in its
// status.
type Factorized struct {
	Client client.Client
	Config *config.Config
}

// FactorizedObjects are the objects of the factorized model.
type FactorizedObjects struct {
	InstanceTypes []*factorizedv1alpha1.InstanceType
	CapacityPools []*factorizedv1alpha1.CapacityPool
}

// Start publishes and then keeps the objects in sync until ctx is done. It
// implements manager.Runnable.
func (p *Factorized) Start(ctx context.Context) error {
	return keepPublished(ctx, "factorized", p.Publish)
}

// Publish creates or updates the objects the config describes and deletes the
// ones it no longer does. Instance types are written before the pools that
// list them, and deleted after.
func (p *Factorized) Publish(ctx context.Context) error {
	desired, err := p.Desired()
	if err != nil {
		return err
	}
	for _, want := range desired.InstanceTypes {
		got := &factorizedv1alpha1.InstanceType{ObjectMeta: metav1.ObjectMeta{Name: want.Name}}
		if _, err := controllerutil.CreateOrUpdate(ctx, p.Client, got, func() error {
			got.Labels = want.Labels
			got.Spec = want.Spec
			return nil
		}); err != nil {
			return fmt.Errorf("publishing InstanceType %s: %w", want.Name, err)
		}
	}
	for _, want := range desired.CapacityPools {
		if err := p.publishPool(ctx, want); err != nil {
			return err
		}
	}
	if err := prune(ctx, p.Client, "CapacityPool", &factorizedv1alpha1.CapacityPoolList{}, names(desired.CapacityPools)); err != nil {
		return err
	}
	return prune(ctx, p.Client, "InstanceType", &factorizedv1alpha1.InstanceTypeList{}, names(desired.InstanceTypes))
}

// publishPool writes the spec and then the status, which is a subresource and
// can't be written together with the spec. Until the status is written, the
// scheduler doesn't offer the pool's instance types.
func (p *Factorized) publishPool(ctx context.Context, want *factorizedv1alpha1.CapacityPool) error {
	got := &factorizedv1alpha1.CapacityPool{ObjectMeta: metav1.ObjectMeta{Name: want.Name}}
	if _, err := controllerutil.CreateOrUpdate(ctx, p.Client, got, func() error {
		got.Labels = want.Labels
		got.Spec = want.Spec
		return nil
	}); err != nil {
		return fmt.Errorf("publishing CapacityPool %s: %w", want.Name, err)
	}
	if equality.Semantic.DeepEqual(got.Status.InstanceTypes, want.Status.InstanceTypes) {
		return nil
	}
	// Only the instance types are the publisher's; unavailable entries and
	// conditions are written by whoever observes them.
	got.Status.InstanceTypes = want.Status.InstanceTypes
	if err := p.Client.Status().Update(ctx, got); err != nil {
		return fmt.Errorf("publishing CapacityPool %s status: %w", want.Name, err)
	}
	return nil
}

// Desired renders the objects of the factorized model from the config.
func (p *Factorized) Desired() (*FactorizedObjects, error) {
	objects := &FactorizedObjects{}
	for i := range p.Config.InstanceTypes {
		it := &p.Config.InstanceTypes[i]
		catalogEntry := &factorizedv1alpha1.InstanceType{
			ObjectMeta: metav1.ObjectMeta{Name: it.Name, Labels: map[string]string{managedByLabel: managedByValue}},
			Spec: factorizedv1alpha1.InstanceTypeSpec{
				Capacity: it.Capacity(),
				Labels:   it.HardwareLabels(),
			},
		}
		for _, o := range p.Config.InstanceTypeOfferings(it.Name) {
			catalogEntry.Spec.Offerings = append(catalogEntry.Spec.Offerings, factorizedv1alpha1.Offering{
				Zone:         o.Zone,
				CapacityType: o.CapacityType,
				Weight:       formatDecimal(o.Price),
			})
		}
		objects.InstanceTypes = append(objects.InstanceTypes, catalogEntry)
	}
	for _, pool := range p.Config.Pools {
		cp := capacityPool(pool)
		for _, typeName := range slices.Sorted(slices.Values(pool.InstanceTypes)) {
			tmpl, err := p.Config.Template(pool.Name, typeName)
			if err != nil {
				return nil, err
			}
			cp.Status.InstanceTypes = append(cp.Status.InstanceTypes, factorizedv1alpha1.PoolInstanceType{
				Name:        typeName,
				Allocatable: tmpl.Allocatable,
			})
		}
		objects.CapacityPools = append(objects.CapacityPools, cp)
	}
	return objects, nil
}

// capacityPool renders a pool's spec. The config lists the pool's instance
// types by name, which the pool requires through the instance type label.
func capacityPool(pool config.Pool) *factorizedv1alpha1.CapacityPool {
	capacityTypes := make([]string, 0, len(pool.CapacityTypes))
	for _, ct := range pool.CapacityTypes {
		capacityTypes = append(capacityTypes, ct.Name)
	}
	return &factorizedv1alpha1.CapacityPool{
		ObjectMeta: metav1.ObjectMeta{Name: pool.Name, Labels: map[string]string{managedByLabel: managedByValue}},
		Spec: factorizedv1alpha1.CapacityPoolSpec{
			Requirements: []corev1.NodeSelectorRequirement{
				{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: slices.Clone(pool.InstanceTypes)},
				{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: slices.Clone(pool.Zones)},
				{Key: sdav1alpha1.LabelCapacityType, Operator: corev1.NodeSelectorOpIn, Values: capacityTypes},
			},
			Template: factorizedv1alpha1.NodeTemplate{
				Labels: maps.Clone(pool.Labels),
				Taints: slices.Clone(pool.Taints),
			},
		},
	}
}

// formatDecimal formats a price as the shortest decimal string that parses
// back to the same float.
func formatDecimal(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}
