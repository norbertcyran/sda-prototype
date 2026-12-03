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
	"errors"
	"fmt"
	"maps"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
)

// defaultWorkers is how many objects the expanded publisher writes at once.
// One at a time, tens of thousands of Offerings would take most of an hour.
const defaultWorkers = 16

// Expanded publishes the expanded capacity model: one Offering per (pool,
// instance type, zone, capacity type), named
// "<pool>.<instance type>.<zone>.<capacity type>".
type Expanded struct {
	Client client.Client
	Config *config.Config
	// Workers is how many objects are written at once. Default: 16.
	Workers int
}

// Start publishes and then keeps the objects in sync until ctx is done. It
// implements manager.Runnable.
func (p *Expanded) Start(ctx context.Context) error {
	return keepPublished(ctx, "expanded", p.Publish)
}

// Publish creates or updates the Offerings the config describes and deletes
// the ones it no longer does.
func (p *Expanded) Publish(ctx context.Context) error {
	desired, err := p.Desired()
	if err != nil {
		return err
	}
	work := make(chan *expandedv1alpha1.Offering)
	errs := make(chan error, len(desired))
	workers := p.Workers
	if workers <= 0 {
		workers = defaultWorkers
	}
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for want := range work {
				got := &expandedv1alpha1.Offering{ObjectMeta: metav1.ObjectMeta{Name: want.Name}}
				if _, err := controllerutil.CreateOrUpdate(ctx, p.Client, got, func() error {
					got.Labels = want.Labels
					got.Spec = want.Spec
					return nil
				}); err != nil {
					errs <- fmt.Errorf("publishing Offering %s: %w", want.Name, err)
				}
			}
		}()
	}
	for _, want := range desired {
		work <- want
	}
	close(work)
	wg.Wait()
	close(errs)
	var all []error
	for err := range errs {
		all = append(all, err)
	}
	if len(all) > 0 {
		return errors.Join(all...)
	}
	return prune(ctx, p.Client, "Offering", &expandedv1alpha1.OfferingList{}, sets.KeySet(desired))
}

// Desired renders the Offerings of the expanded model from the config, by
// name: one per entry of Config.Offerings(pool, instance type).
func (p *Expanded) Desired() (map[string]*expandedv1alpha1.Offering, error) {
	desired := map[string]*expandedv1alpha1.Offering{}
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
			for _, o := range offerings {
				name := OfferingName(pool.Name, typeName, o.Zone, o.CapacityType)
				desired[name] = &expandedv1alpha1.Offering{
					ObjectMeta: metav1.ObjectMeta{
						Name: name,
						Labels: map[string]string{
							managedByLabel:        managedByValue,
							sdav1alpha1.LabelPool: pool.Name,
						},
					},
					Spec: expandedv1alpha1.OfferingSpec{
						Pool:         pool.Name,
						InstanceType: typeName,
						Zone:         o.Zone,
						CapacityType: o.CapacityType,
						Labels:       it.HardwareLabels(),
						Template: expandedv1alpha1.NodeTemplate{
							Labels: maps.Clone(pool.Labels),
							Taints: tmpl.Taints,
						},
						Capacity:    tmpl.Capacity,
						Allocatable: tmpl.Allocatable,
						Weight:      formatDecimal(o.Price),
					},
				}
			}
		}
	}
	return desired, nil
}

// OfferingName is the name the provider gives the Offering of a pool,
// instance type, zone and capacity type. It is a convention for readability;
// nothing parses it.
func OfferingName(pool, instanceType, zone, capacityType string) string {
	return pool + "." + instanceType + "." + zone + "." + capacityType
}
