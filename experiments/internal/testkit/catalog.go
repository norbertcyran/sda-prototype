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

// Package testkit holds what the design experiments share: synthetic
// catalogs shaped like node auto-provisioning, the test pods, the real
// kube-scheduler Filter plugins, virtual nodes with their DaemonSet pods, and
// measuring helpers. It only reads the production packages.
package testkit

import (
	"fmt"
	"math"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"example.com/sda-prototype/provider/pkg/config"
	"example.com/sda-prototype/provider/pkg/publish"
)

// Kinds of pools in a synthetic catalog.
const (
	// Broad pools offer every instance type (968).
	Broad = "broad"
	// Narrow pools offer one family: 22 sizes.
	Narrow = "narrow"
	// Single pools offer one instance type.
	Single = "single"
)

// Sizes are the CPU counts of each family's instance types.
var Sizes = []int64{1, 2, 4, 6, 8, 12, 16, 20, 24, 30, 32, 36, 40, 48, 56, 60, 64, 72, 80, 88, 96, 128}

const (
	// Families of instance types; with 22 sizes each, 968 types, about the
	// size of a node auto-provisioning catalog.
	Families = 44
	// Zones of every catalog.
	Zones = 4
)

// TypeName names an instance type of a family.
func TypeName(family int, cpus int64) string {
	return fmt.Sprintf("f%02d-%d", family, cpus)
}

// Scale is a synthetic catalog: a number of pools of one kind, over 968
// instance types in 4 zones, on-demand and spot.
type Scale struct {
	Pools int
	Kind  string
}

// Name is how tables show the scale, e.g. "128 narrow".
func (s Scale) Name() string {
	return fmt.Sprintf("%d %s", s.Pools, s.Kind)
}

// Config renders the scale as a provider config. Pools cycle through four
// node configurations (reserved memory), so the same instance type has up to
// four allocatables. The last fifth of the pools is tainted and labeled for
// dedicated workloads, as compute classes are.
func (s Scale) Config() *config.Config {
	cfg := &config.Config{}
	for zone := range Zones {
		cfg.Zones = append(cfg.Zones, fmt.Sprintf("zone-%d", zone))
	}
	var all []string
	for family := range Families {
		memoryPerCPU := int64(2 + family%4*2)
		for _, cpus := range Sizes {
			name := TypeName(family, cpus)
			all = append(all, name)
			price := (float64(cpus)*0.031 + float64(cpus*memoryPerCPU)*0.0042) * (1 + float64(family)*0.01)
			cfg.InstanceTypes = append(cfg.InstanceTypes, config.InstanceType{
				Name:   name,
				CPU:    *resource.NewQuantity(cpus, resource.DecimalSI),
				Memory: *resource.NewQuantity(cpus*memoryPerCPU<<30, resource.BinarySI),
				Pods:   110,
				// Four decimals keep spot prices exact, so both models price alike.
				Price: math.Round(price*1e4) / 1e4,
			})
		}
	}
	reservedMemory := []string{"256Mi", "512Mi", "768Mi", "1Gi"}
	dedicated := max(1, s.Pools/5)
	for i := range s.Pools {
		pool := config.Pool{
			Name:          fmt.Sprintf("pool-%d", i),
			InstanceTypes: all,
			Zones:         cfg.Zones,
			CapacityTypes: []config.CapacityType{{Name: "on-demand", PriceMultiplier: 1}, {Name: "spot", PriceMultiplier: 0.3}},
			Reserved:      v1.ResourceList{v1.ResourceCPU: resource.MustParse("100m"), v1.ResourceMemory: resource.MustParse(reservedMemory[i%len(reservedMemory)])},
		}
		switch s.Kind {
		case Narrow:
			var family []string
			for _, cpus := range Sizes {
				family = append(family, TypeName(i%Families, cpus))
			}
			pool.InstanceTypes = family
		case Single:
			pool.InstanceTypes = []string{all[i%len(all)]}
		}
		if i >= s.Pools-dedicated {
			workload := fmt.Sprintf("dedicated-%d", i)
			pool.Labels = map[string]string{"workload": workload}
			pool.Taints = []v1.Taint{{Key: "workload", Value: workload, Effect: v1.TaintEffectNoSchedule}}
		}
		cfg.Pools = append(cfg.Pools, pool)
	}
	return cfg
}

// Offerings counts the possible nodes, (pool, type, zone, capacity type),
// without rendering them.
func (s Scale) Offerings() int {
	n := 0
	for _, pool := range s.Config().Pools {
		n += len(pool.InstanceTypes) * len(pool.Zones) * len(pool.CapacityTypes)
	}
	return n
}

// Factorized renders the scale's factorized objects, as the provider
// publishes them.
func (s Scale) Factorized() (*config.Config, *publish.FactorizedObjects, error) {
	cfg := s.Config()
	objects, err := (&publish.Factorized{Config: cfg}).Desired()
	return cfg, objects, err
}
