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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "sda-kwok-provider"

	// resyncPeriod is how often published objects are reconciled with the
	// config, which also reverts manual edits.
	resyncPeriod = 30 * time.Second
)

// keepPublished publishes now and then every resyncPeriod until ctx is done.
func keepPublished(ctx context.Context, capacityModel string, publish func(context.Context) error) error {
	logger := log.FromContext(ctx).WithName("publisher")
	ticker := time.NewTicker(resyncPeriod)
	defer ticker.Stop()
	for {
		if err := publish(ctx); err != nil {
			logger.Error(err, "Publishing failed", "capacityModel", capacityModel)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// prune deletes the objects of one kind that this provider published and no
// longer wants.
func prune(ctx context.Context, c client.Client, kind string, list client.ObjectList, desired sets.Set[string]) error {
	if err := c.List(ctx, list, client.MatchingLabels{managedByLabel: managedByValue}); err != nil {
		return fmt.Errorf("listing published %ss: %w", kind, err)
	}
	return meta.EachListItem(list, func(item runtime.Object) error {
		obj := item.(client.Object)
		if desired.Has(obj.GetName()) {
			return nil
		}
		if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting stale %s %s: %w", kind, obj.GetName(), err)
		}
		return nil
	})
}

func names[T metav1.Object](objects []T) sets.Set[string] {
	result := sets.New[string]()
	for _, obj := range objects {
		result.Insert(obj.GetName())
	}
	return result
}
