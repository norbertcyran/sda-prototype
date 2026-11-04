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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// notNodeConfig lists the pool fields (by JSON name) known not to affect
// allocatable. Every other field counts as node configuration, so a field
// added later changes the hash and splits profiles instead of silently
// sharing a wrong shape. Today that leaves only reserved. underDeliver is
// excluded because it simulates the provider breaking its contract: what it
// advertises must not reflect it.
var notNodeConfig = []string{"name", "instanceTypes", "zones", "capacityTypes", "labels", "taints", "provisioningDelay", "underDeliver"}

// Factorized publishes the factorized capacity model: one catalog InstanceType
// per instance type, one CapacityPool per pool and one ShapeProfile per
// distinct node configuration.
type Factorized struct {
	Client client.Client
	Config *config.Config
}

// FactorizedObjects are the objects of the factorized model.
type FactorizedObjects struct {
	InstanceTypes []*factorizedv1alpha1.InstanceType
	CapacityPools []*factorizedv1alpha1.CapacityPool
	ShapeProfiles []*factorizedv1alpha1.ShapeProfile
}

// Start publishes and then keeps the objects in sync until ctx is done. It
// implements manager.Runnable.
func (p *Factorized) Start(ctx context.Context) error {
	return keepPublished(ctx, "factorized", p.Publish)
}

// Publish creates or updates the objects the config describes and deletes the
// ones it no longer does. Profiles are written before pools reference them and
// deleted only after no pool does, so a pool's reference never dangles for
// longer than it takes to create the pool and then set its status.
func (p *Factorized) Publish(ctx context.Context) error {
	desired, err := p.Desired()
	if err != nil {
		return err
	}
	for _, want := range desired.ShapeProfiles {
		got := &factorizedv1alpha1.ShapeProfile{ObjectMeta: metav1.ObjectMeta{Name: want.Name}}
		if _, err := controllerutil.CreateOrUpdate(ctx, p.Client, got, func() error {
			got.Labels = want.Labels
			got.Status = want.Status
			return nil
		}); err != nil {
			return fmt.Errorf("publishing ShapeProfile %s: %w", want.Name, err)
		}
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
	if err := prune(ctx, p.Client, "ShapeProfile", &factorizedv1alpha1.ShapeProfileList{}, names(desired.ShapeProfiles)); err != nil {
		return err
	}
	return prune(ctx, p.Client, "InstanceType", &factorizedv1alpha1.InstanceTypeList{}, names(desired.InstanceTypes))
}

// publishPool writes the spec and then the status, which is a subresource and
// can't be written together with the spec.
func (p *Factorized) publishPool(ctx context.Context, want *factorizedv1alpha1.CapacityPool) error {
	got := &factorizedv1alpha1.CapacityPool{ObjectMeta: metav1.ObjectMeta{Name: want.Name}}
	if _, err := controllerutil.CreateOrUpdate(ctx, p.Client, got, func() error {
		got.Labels = want.Labels
		got.Spec = want.Spec
		return nil
	}); err != nil {
		return fmt.Errorf("publishing CapacityPool %s: %w", want.Name, err)
	}
	if equality.Semantic.DeepEqual(got.Status, want.Status) {
		return nil
	}
	got.Status = want.Status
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
		objects.InstanceTypes = append(objects.InstanceTypes, &factorizedv1alpha1.InstanceType{
			ObjectMeta: metav1.ObjectMeta{Name: it.Name, Labels: map[string]string{managedByLabel: managedByValue}},
			Spec: factorizedv1alpha1.InstanceTypeSpec{
				Capacity:  it.Capacity(),
				Labels:    it.HardwareLabels(),
				BasePrice: formatDecimal(it.Price),
			},
		})
	}

	type renderedShape struct {
		allocatable corev1.ResourceList
		pool        string
	}
	// shapes holds the allocatable of each instance type per profile name.
	shapes := map[string]map[string]renderedShape{}
	for _, pool := range p.Config.Pools {
		profileName, err := nodeConfigHash(pool)
		if err != nil {
			return nil, fmt.Errorf("pool %s: hashing the node configuration: %w", pool.Name, err)
		}
		if shapes[profileName] == nil {
			shapes[profileName] = map[string]renderedShape{}
		}
		for _, typeName := range pool.InstanceTypes {
			tmpl, err := p.Config.Template(pool.Name, typeName)
			if err != nil {
				return nil, err
			}
			rendered, ok := shapes[profileName][typeName]
			switch {
			case !ok:
				shapes[profileName][typeName] = renderedShape{allocatable: tmpl.Allocatable, pool: pool.Name}
			case !equality.Semantic.DeepEqual(rendered.allocatable, tmpl.Allocatable):
				// Sharing a profile is only correct if the configurations really
				// are the same; a field missing from the hash shows up here.
				return nil, fmt.Errorf("pools %s and %s have the same node configuration hash %s but different allocatable for %s",
					rendered.pool, pool.Name, profileName, typeName)
			}
		}
		objects.CapacityPools = append(objects.CapacityPools, capacityPool(pool, profileName))
	}
	for _, profileName := range slices.Sorted(maps.Keys(shapes)) {
		profile := &factorizedv1alpha1.ShapeProfile{
			ObjectMeta: metav1.ObjectMeta{Name: profileName, Labels: map[string]string{managedByLabel: managedByValue}},
		}
		for _, typeName := range slices.Sorted(maps.Keys(shapes[profileName])) {
			profile.Status.Shapes = append(profile.Status.Shapes, factorizedv1alpha1.Shape{
				InstanceType: typeName,
				Allocatable:  shapes[profileName][typeName].allocatable,
			})
		}
		objects.ShapeProfiles = append(objects.ShapeProfiles, profile)
	}
	return objects, nil
}

func capacityPool(pool config.Pool, profileName string) *factorizedv1alpha1.CapacityPool {
	capacityTypes := make([]string, 0, len(pool.CapacityTypes))
	var modifiers []factorizedv1alpha1.PriceModifier
	for _, ct := range pool.CapacityTypes {
		capacityTypes = append(capacityTypes, ct.Name)
		if ct.PriceMultiplier == 1 {
			continue
		}
		modifiers = append(modifiers, factorizedv1alpha1.PriceModifier{
			Requirements: []corev1.NodeSelectorRequirement{
				{Key: sdav1alpha1.LabelCapacityType, Operator: corev1.NodeSelectorOpIn, Values: []string{ct.Name}},
			},
			Multiplier: formatDecimal(ct.PriceMultiplier),
		})
	}
	return &factorizedv1alpha1.CapacityPool{
		ObjectMeta: metav1.ObjectMeta{Name: pool.Name, Labels: map[string]string{managedByLabel: managedByValue}},
		Spec: factorizedv1alpha1.CapacityPoolSpec{
			InstanceTypeSelector: []corev1.NodeSelectorRequirement{
				{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: slices.Clone(pool.InstanceTypes)},
			},
			Requirements: []corev1.NodeSelectorRequirement{
				{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: slices.Clone(pool.Zones)},
				{Key: sdav1alpha1.LabelCapacityType, Operator: corev1.NodeSelectorOpIn, Values: capacityTypes},
			},
			Template: factorizedv1alpha1.NodeTemplate{
				Labels: maps.Clone(pool.Labels),
				Taints: slices.Clone(pool.Taints),
			},
			PriceModifiers: modifiers,
		},
		Status: factorizedv1alpha1.CapacityPoolStatus{ShapeProfile: profileName},
	}
}

// nodeConfigHash names a pool's ShapeProfile: a fingerprint of the pool's node
// configuration, so pools with the same configuration share a profile.
func nodeConfigHash(pool config.Pool) (string, error) {
	data, err := json.Marshal(pool)
	if err != nil {
		return "", err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return "", err
	}
	for _, name := range notNodeConfig {
		delete(fields, name)
	}
	// encoding/json sorts map keys, so equal configurations encode equally.
	canonical, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:8]), nil
}

// formatDecimal formats a price or multiplier as the shortest decimal string
// that parses back to the same float.
func formatDecimal(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}
