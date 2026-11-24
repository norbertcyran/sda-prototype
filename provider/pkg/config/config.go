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

// Package config is the kwok provider's source of truth: which nodes it can
// provision, what they look like and what they cost. Both the published
// capacity objects and the nodes the actuator creates are rendered from it.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
)

const (
	// CapacityTypeOnDemand is the default capacity type.
	CapacityTypeOnDemand = "on-demand"

	defaultMaxPods = 110
)

// Config describes everything the provider can provision.
type Config struct {
	// Zones are all zones; pools use all of them unless they list their own.
	Zones         []string       `json:"zones"`
	InstanceTypes []InstanceType `json:"instanceTypes"`
	Pools         []Pool         `json:"pools"`
}

// InstanceType is a hardware shape.
type InstanceType struct {
	Name   string            `json:"name"`
	CPU    resource.Quantity `json:"cpu"`
	Memory resource.Quantity `json:"memory"`
	// Pods is the maximum number of pods per node. Default: 110.
	Pods int64 `json:"pods,omitempty"`
	// Price is the on-demand hourly price.
	Price float64 `json:"price"`
}

// Capacity is the raw capacity of a node of this type, the same in every pool.
func (it *InstanceType) Capacity() corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    it.CPU.DeepCopy(),
		corev1.ResourceMemory: it.Memory.DeepCopy(),
		corev1.ResourcePods:   *resource.NewQuantity(it.Pods, resource.DecimalSI),
	}
}

// HardwareLabels are the labels a node of this type carries in every pool.
// The factorized model publishes them in the shared catalog.
func (it *InstanceType) HardwareLabels() map[string]string {
	return map[string]string{
		corev1.LabelInstanceTypeStable: it.Name,
		corev1.LabelOSStable:           "linux",
		corev1.LabelArchStable:         "amd64",
	}
}

// Pool is a set of nodes that share labels, taints and node configuration.
type Pool struct {
	Name string `json:"name"`
	// InstanceTypes the pool can provision.
	InstanceTypes []string `json:"instanceTypes"`
	// Zones the pool can provision in. Default: all zones.
	Zones []string `json:"zones,omitempty"`
	// CapacityTypes the pool can provision. Default: on-demand at list price.
	CapacityTypes []CapacityType    `json:"capacityTypes,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Taints        []corev1.Taint    `json:"taints,omitempty"`
	// Reserved is subtracted from capacity to get allocatable. It stands in for
	// the pool's node configuration (system and kube reserved, eviction
	// thresholds), which is why the same instance type can have a different
	// allocatable in another pool.
	Reserved corev1.ResourceList `json:"reserved,omitempty"`
	// ProvisioningDelay is how long a node takes to appear after its claim is created.
	ProvisioningDelay metav1.Duration `json:"provisioningDelay,omitempty"`
	// UnderDeliver breaks the allocatable contract on purpose: affected nodes
	// get less allocatable than the pool advertises, as when the provider's
	// model of node overhead misses something. For demos and tests only.
	UnderDeliver *UnderDeliver `json:"underDeliver,omitempty"`
}

// UnderDeliver describes nodes that get less allocatable than advertised.
type UnderDeliver struct {
	// Resources is how much less allocatable than advertised an affected node gets.
	Resources corev1.ResourceList `json:"resources"`
	// Nodes limits the shortfall to the pool's first nodes: a new node is
	// affected while the pool has fewer than Nodes other nodes. 0 affects
	// every node.
	Nodes int `json:"nodes,omitempty"`
}

// Affects reports whether a new node gets less allocatable than advertised,
// given how many other nodes the pool has.
func (u *UnderDeliver) Affects(poolNodes int) bool {
	return u != nil && (u.Nodes == 0 || poolNodes < u.Nodes)
}

// CapacityType is a purchasing option, priced relative to on-demand.
type CapacityType struct {
	Name            string  `json:"name"`
	PriceMultiplier float64 `json:"priceMultiplier"`
}

// Offering is a zone and capacity type an instance type can be provisioned in.
type Offering struct {
	Zone         string
	CapacityType string
	Price        float64
}

// NodeTemplate is what every node of a pool and instance type looks like,
// apart from zone, capacity type and hostname.
type NodeTemplate struct {
	Labels      map[string]string
	Taints      []corev1.Taint
	Capacity    corev1.ResourceList
	Allocatable corev1.ResourceList
}

// Load reads, defaults and validates a config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse defaults and validates a config.
func Parse(data []byte) (*Config, error) {
	var c Config
	if err := yaml.UnmarshalStrict(data, &c); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	c.setDefaults()
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return &c, nil
}

func (c *Config) setDefaults() {
	for i := range c.InstanceTypes {
		if c.InstanceTypes[i].Pods == 0 {
			c.InstanceTypes[i].Pods = defaultMaxPods
		}
	}
	for i := range c.Pools {
		pool := &c.Pools[i]
		if len(pool.Zones) == 0 {
			pool.Zones = slices.Clone(c.Zones)
		}
		if len(pool.CapacityTypes) == 0 {
			pool.CapacityTypes = []CapacityType{{Name: CapacityTypeOnDemand, PriceMultiplier: 1}}
		}
	}
}

func (c *Config) validate() error {
	var errs []error
	types := map[string]bool{}
	for _, it := range c.InstanceTypes {
		if it.Name == "" || types[it.Name] {
			errs = append(errs, fmt.Errorf("instance type names must be unique and non-empty: %q", it.Name))
		}
		types[it.Name] = true
		if it.CPU.Sign() <= 0 || it.Memory.Sign() <= 0 || it.Price < 0 {
			errs = append(errs, fmt.Errorf("instance type %s: cpu and memory must be positive and price non-negative", it.Name))
		}
	}
	pools := map[string]bool{}
	// Offerings and their weights belong to the instance type, not the pool,
	// so a capacity type must cost the same in every pool.
	pricedIn := map[string]string{} // capacity type -> first pool that prices it
	multipliers := map[string]float64{}
	for _, pool := range c.Pools {
		for _, ct := range pool.CapacityTypes {
			first, seen := pricedIn[ct.Name]
			if !seen {
				pricedIn[ct.Name], multipliers[ct.Name] = pool.Name, ct.PriceMultiplier
			} else if multipliers[ct.Name] != ct.PriceMultiplier {
				errs = append(errs, fmt.Errorf("capacity type %s has price multiplier %v in pool %s but %v in pool %s; offerings are priced per instance type, the same in every pool",
					ct.Name, multipliers[ct.Name], first, ct.PriceMultiplier, pool.Name))
			}
		}
	}
	for _, pool := range c.Pools {
		if pool.Name == "" || pools[pool.Name] {
			errs = append(errs, fmt.Errorf("pool names must be unique and non-empty: %q", pool.Name))
		}
		pools[pool.Name] = true
		for _, name := range pool.InstanceTypes {
			if !types[name] {
				errs = append(errs, fmt.Errorf("pool %s: unknown instance type %q", pool.Name, name))
			}
		}
		for _, zone := range pool.Zones {
			if !slices.Contains(c.Zones, zone) {
				errs = append(errs, fmt.Errorf("pool %s: unknown zone %q", pool.Name, zone))
			}
		}
		for _, ct := range pool.CapacityTypes {
			if ct.Name == "" || ct.PriceMultiplier <= 0 {
				errs = append(errs, fmt.Errorf("pool %s: capacity types need a name and a positive price multiplier", pool.Name))
			}
		}
		for key := range pool.Labels {
			if wellKnownLabel(key) {
				errs = append(errs, fmt.Errorf("pool %s: label %q is set by the provider", pool.Name, key))
			}
		}
		if u := pool.UnderDeliver; u != nil {
			if len(u.Resources) == 0 || u.Nodes < 0 {
				errs = append(errs, fmt.Errorf("pool %s: underDeliver needs resources and a non-negative node count", pool.Name))
			}
			for name, quantity := range u.Resources {
				if quantity.Sign() <= 0 {
					errs = append(errs, fmt.Errorf("pool %s: underDeliver.resources[%s] must be positive", pool.Name, name))
				}
			}
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	// Rendering the first node of each pool checks reserved against capacity
	// and under-delivered resources against allocatable.
	for _, pool := range c.Pools {
		for _, name := range pool.InstanceTypes {
			if _, err := c.Delivered(pool.Name, name, 0); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Pool returns the named pool.
func (c *Config) Pool(name string) (*Pool, bool) {
	i := slices.IndexFunc(c.Pools, func(p Pool) bool { return p.Name == name })
	if i < 0 {
		return nil, false
	}
	return &c.Pools[i], true
}

// InstanceType returns the named instance type.
func (c *Config) InstanceType(name string) (*InstanceType, bool) {
	i := slices.IndexFunc(c.InstanceTypes, func(it InstanceType) bool { return it.Name == name })
	if i < 0 {
		return nil, false
	}
	return &c.InstanceTypes[i], true
}

// Template renders the node template of an instance type in a pool. The
// publisher advertises it and the actuator creates nodes from it, so the
// advertised allocatable and the real one come from the same code, unless the
// pool under-delivers on purpose (see Delivered).
func (c *Config) Template(poolName, typeName string) (*NodeTemplate, error) {
	pool, ok := c.Pool(poolName)
	if !ok {
		return nil, fmt.Errorf("unknown pool %q", poolName)
	}
	if !slices.Contains(pool.InstanceTypes, typeName) {
		return nil, fmt.Errorf("pool %s doesn't offer instance type %q", poolName, typeName)
	}
	it, ok := c.InstanceType(typeName)
	if !ok {
		return nil, fmt.Errorf("unknown instance type %q", typeName)
	}
	capacity := it.Capacity()
	allocatable := capacity.DeepCopy()
	for name, reserved := range pool.Reserved {
		available, ok := allocatable[name]
		if !ok {
			return nil, fmt.Errorf("pool %s reserves %s, which instance type %s doesn't have", poolName, name, typeName)
		}
		available.Sub(reserved)
		if available.Sign() < 0 {
			return nil, fmt.Errorf("pool %s reserves more %s than instance type %s has", poolName, name, typeName)
		}
		allocatable[name] = available
	}
	nodeLabels := it.HardwareLabels()
	nodeLabels[sdav1alpha1.LabelPool] = pool.Name
	maps.Copy(nodeLabels, pool.Labels)
	return &NodeTemplate{
		Labels:      nodeLabels,
		Taints:      slices.Clone(pool.Taints),
		Capacity:    capacity,
		Allocatable: allocatable,
	}, nil
}

// Delivered renders the template of a new node of a pool and instance type,
// given how many other nodes the pool has. It's Template unless the pool
// under-delivers to the node; the publisher keeps advertising Template either
// way, which is what breaks the contract.
func (c *Config) Delivered(poolName, typeName string, poolNodes int) (*NodeTemplate, error) {
	tmpl, err := c.Template(poolName, typeName)
	if err != nil {
		return nil, err
	}
	pool, _ := c.Pool(poolName)
	if !pool.UnderDeliver.Affects(poolNodes) {
		return tmpl, nil
	}
	for name, shortfall := range pool.UnderDeliver.Resources {
		available, ok := tmpl.Allocatable[name]
		if !ok {
			return nil, fmt.Errorf("pool %s under-delivers %s, which instance type %s doesn't have", poolName, name, typeName)
		}
		available.Sub(shortfall)
		if available.Sign() < 0 {
			return nil, fmt.Errorf("pool %s under-delivers more %s than instance type %s has allocatable", poolName, name, typeName)
		}
		tmpl.Allocatable[name] = available
	}
	return tmpl, nil
}

// Offerings lists the zones and capacity types an instance type can be
// provisioned in within a pool, with prices.
func (c *Config) Offerings(poolName, typeName string) ([]Offering, error) {
	pool, ok := c.Pool(poolName)
	if !ok {
		return nil, fmt.Errorf("unknown pool %q", poolName)
	}
	it, ok := c.InstanceType(typeName)
	if !ok || !slices.Contains(pool.InstanceTypes, typeName) {
		return nil, fmt.Errorf("pool %s doesn't offer instance type %q", poolName, typeName)
	}
	var offerings []Offering
	for _, zone := range pool.Zones {
		for _, ct := range pool.CapacityTypes {
			offerings = append(offerings, Offering{
				Zone:         zone,
				CapacityType: ct.Name,
				// Rounded so 0.2*0.3 publishes as 0.06, not 0.06000000000000001.
				Price: math.Round(it.Price*ct.PriceMultiplier*1e6) / 1e6,
			})
		}
	}
	return offerings, nil
}

// InstanceTypeOfferings lists every zone and capacity type an instance type
// can be provisioned in by some pool, with prices, sorted by zone and then
// capacity type. Validation guarantees that the price doesn't depend on the
// pool.
func (c *Config) InstanceTypeOfferings(typeName string) []Offering {
	var all []Offering
	for _, pool := range c.Pools {
		offerings, err := c.Offerings(pool.Name, typeName)
		if err != nil {
			continue // The pool doesn't offer the type.
		}
		for _, o := range offerings {
			if !slices.ContainsFunc(all, func(seen Offering) bool { return seen.Zone == o.Zone && seen.CapacityType == o.CapacityType }) {
				all = append(all, o)
			}
		}
	}
	slices.SortFunc(all, func(a, b Offering) int {
		return cmp.Or(cmp.Compare(a.Zone, b.Zone), cmp.Compare(a.CapacityType, b.CapacityType))
	})
	return all
}

// NodeLabels returns all labels of a node: the template labels plus zone,
// capacity type and hostname.
func NodeLabels(t *NodeTemplate, zone, capacityType, nodeName string) map[string]string {
	nodeLabels := maps.Clone(t.Labels)
	nodeLabels[corev1.LabelTopologyZone] = zone
	nodeLabels[sdav1alpha1.LabelCapacityType] = capacityType
	nodeLabels[corev1.LabelHostname] = nodeName
	return nodeLabels
}

func wellKnownLabel(key string) bool {
	switch key {
	case corev1.LabelInstanceTypeStable, corev1.LabelOSStable, corev1.LabelArchStable, corev1.LabelHostname,
		corev1.LabelTopologyZone, sdav1alpha1.LabelPool, sdav1alpha1.LabelCapacityType:
		return true
	}
	return false
}
