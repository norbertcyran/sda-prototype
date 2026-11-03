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

// Package publish turns the provider config into the API objects of a
// capacity model.
package publish

import (
	"context"
	"fmt"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/config"
)

const (
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "sda-kwok-provider"

	// resyncPeriod is how often published objects are reconciled with the
	// config, which also reverts manual edits.
	resyncPeriod = 30 * time.Second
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
	logger := log.FromContext(ctx).WithName("publisher")
	ticker := time.NewTicker(resyncPeriod)
	defer ticker.Stop()
	for {
		if err := p.Publish(ctx); err != nil {
			logger.Error(err, "Publishing InstanceTypes failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Publish creates or updates the InstanceTypes the config describes and
// deletes the ones it no longer does.
func (p *Expanded) Publish(ctx context.Context) error {
	desired, err := p.desired()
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
	var published expandedv1alpha1.InstanceTypeList
	if err := p.Client.List(ctx, &published, client.MatchingLabels{managedByLabel: managedByValue}); err != nil {
		return err
	}
	for i := range published.Items {
		stale := &published.Items[i]
		if _, ok := desired[stale.Name]; ok {
			continue
		}
		if err := p.Client.Delete(ctx, stale); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting stale InstanceType %s: %w", stale.Name, err)
		}
	}
	return nil
}

func (p *Expanded) desired() (map[string]*expandedv1alpha1.InstanceType, error) {
	desired := map[string]*expandedv1alpha1.InstanceType{}
	for _, pool := range p.Config.Pools {
		for _, typeName := range pool.InstanceTypes {
			tmpl, err := p.Config.Template(pool.Name, typeName)
			if err != nil {
				return nil, err
			}
			offerings, err := p.Config.Offerings(pool.Name, typeName)
			if err != nil {
				return nil, err
			}
			it := &expandedv1alpha1.InstanceType{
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
					Labels:       tmpl.Labels,
					Taints:       tmpl.Taints,
					Capacity:     tmpl.Capacity,
					Allocatable:  tmpl.Allocatable,
				},
			}
			for _, o := range offerings {
				it.Spec.Offerings = append(it.Spec.Offerings, expandedv1alpha1.Offering{
					Zone:         o.Zone,
					CapacityType: o.CapacityType,
					Price:        strconv.FormatFloat(o.Price, 'f', -1, 64),
				})
			}
			desired[it.Name] = it
		}
	}
	return desired, nil
}
