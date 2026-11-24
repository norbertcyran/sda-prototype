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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
)

// Expanded publishes the expanded capacity model: one InstanceType per (pool,
// instance type), named "<pool>.<instance type>".
type Expanded struct {
	Client client.Client
	Config *config.Config
}

// Start publishes and then keeps the objects in sync until ctx is done. It
// implements manager.Runnable.
func (p *Expanded) Start(ctx context.Context) error {
	return keepPublished(ctx, "expanded", p.Publish)
}

// Publish creates or updates the InstanceTypes the config describes and
// deletes the ones it no longer does.
func (p *Expanded) Publish(ctx context.Context) error {
	desired, err := p.Desired()
	if err != nil {
		return err
	}
	for _, want := range desired {
		got := &expandedv1alpha1.InstanceType{ObjectMeta: metav1.ObjectMeta{Name: want.Name}}
		if _, err := controllerutil.CreateOrUpdate(ctx, p.Client, got, func() error {
			got.Labels = want.Labels
			got.Spec = want.Spec
			return nil
		}); err != nil {
			return fmt.Errorf("publishing InstanceType %s: %w", want.Name, err)
		}
	}
	return prune(ctx, p.Client, "InstanceType", &expandedv1alpha1.InstanceTypeList{}, sets.KeySet(desired))
}

// Desired renders the InstanceTypes of the expanded model from the config,
// by name.
func (p *Expanded) Desired() (map[string]*expandedv1alpha1.InstanceType, error) {
	desired := map[string]*expandedv1alpha1.InstanceType{}
	for _, pool := range p.Config.Pools {
		for _, typeName := range pool.InstanceTypes {
			tmpl, err := p.Config.Template(pool.Name, typeName)
			if err != nil {
				return nil, err
			}
			it, _ := p.Config.InstanceType(typeName)
			offerings, err := p.Config.Offerings(pool.Name, typeName)
			if err != nil {
				return nil, err
			}
			eit := &expandedv1alpha1.InstanceType{
				ObjectMeta: metav1.ObjectMeta{
					Name: pool.Name + "." + typeName,
					Labels: map[string]string{
						managedByLabel:        managedByValue,
						sdav1alpha1.LabelPool: pool.Name,
					},
				},
				Spec: expandedv1alpha1.InstanceTypeSpec{
					Pool:         pool.Name,
					InstanceType: typeName,
					Labels:       it.HardwareLabels(),
					Template: expandedv1alpha1.NodeTemplate{
						Labels: maps.Clone(pool.Labels),
						Taints: tmpl.Taints,
					},
					Capacity:    tmpl.Capacity,
					Allocatable: tmpl.Allocatable,
				},
			}
			for _, o := range offerings {
				eit.Spec.Offerings = append(eit.Spec.Offerings, expandedv1alpha1.Offering{
					Zone:         o.Zone,
					CapacityType: o.CapacityType,
					Weight:       formatDecimal(o.Price),
				})
			}
			desired[eit.Name] = eit
		}
	}
	return desired, nil
}
