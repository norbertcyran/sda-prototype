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

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const testConfig = `
zones: [zone-a, zone-b]
instanceTypes:
- {name: s-2, cpu: "2", memory: 8Gi, price: 0.10}
- {name: s-4, cpu: "4", memory: 16Gi, price: 0.20}
pools:
- name: general
  instanceTypes: [s-2, s-4]
  reserved: {cpu: 100m, memory: 512Mi}
- name: batch
  instanceTypes: [s-4]
  zones: [zone-a]
  capacityTypes:
  - {name: spot, priceMultiplier: 0.3}
  labels: {workload: batch}
  taints:
  - {key: workload, value: batch, effect: NoSchedule}
`

func TestTemplate(t *testing.T) {
	cfg, err := Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := cfg.Template("general", "s-4")
	if err != nil {
		t.Fatal(err)
	}
	wantAllocatable := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("3900m"),
		corev1.ResourceMemory: resource.MustParse("15872Mi"),
		corev1.ResourcePods:   resource.MustParse("110"),
	}
	for name, want := range wantAllocatable {
		if got := tmpl.Allocatable[name]; got.Cmp(want) != 0 {
			t.Errorf("allocatable %s = %s, want %s", name, got.String(), want.String())
		}
	}
	if got := tmpl.Labels[corev1.LabelInstanceTypeStable]; got != "s-4" {
		t.Errorf("instance type label = %q, want s-4", got)
	}

	batch, err := cfg.Template("batch", "s-4")
	if err != nil {
		t.Fatal(err)
	}
	if batch.Labels["workload"] != "batch" || len(batch.Taints) != 1 {
		t.Errorf("batch template labels %v taints %v, want the pool's label and taint", batch.Labels, batch.Taints)
	}
	if _, err := cfg.Template("batch", "s-2"); err == nil {
		t.Error("Template(batch, s-2) succeeded, but the pool doesn't offer s-2")
	}
}

func TestOfferings(t *testing.T) {
	cfg, err := Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	general, err := cfg.Offerings("general", "s-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(general) != 2 || general[0].CapacityType != CapacityTypeOnDemand || general[0].Price != 0.1 {
		t.Errorf("general offerings = %+v, want on-demand at 0.1 in both zones", general)
	}
	batch, err := cfg.Offerings("batch", "s-4")
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 1 || batch[0].Zone != "zone-a" || batch[0].Price != 0.06 {
		t.Errorf("batch offerings = %+v, want spot in zone-a at exactly 0.06", batch)
	}
	// general offers s-4 on-demand in both zones, batch spot in zone-a.
	want := []Offering{
		{Zone: "zone-a", CapacityType: "on-demand", Price: 0.2},
		{Zone: "zone-a", CapacityType: "spot", Price: 0.06},
		{Zone: "zone-b", CapacityType: "on-demand", Price: 0.2},
	}
	if got := cfg.InstanceTypeOfferings("s-4"); !slices.Equal(got, want) {
		t.Errorf("InstanceTypeOfferings(s-4) = %+v, want %+v", got, want)
	}
}

func TestDelivered(t *testing.T) {
	cfg, err := Parse([]byte(`
zones: [zone-a]
instanceTypes:
- {name: s-4, cpu: "4", memory: 16Gi, price: 0.20}
pools:
- name: general
  instanceTypes: [s-4]
- name: first-short
  instanceTypes: [s-4]
  underDeliver: {resources: {memory: 2Gi}, nodes: 2}
- name: always-short
  instanceTypes: [s-4]
  underDeliver: {resources: {memory: 2Gi}}
`))
	if err != nil {
		t.Fatal(err)
	}
	full, short := resource.MustParse("16Gi"), resource.MustParse("14Gi")
	tests := []struct {
		pool      string
		poolNodes int
		want      resource.Quantity
	}{
		{pool: "general", poolNodes: 0, want: full},
		{pool: "first-short", poolNodes: 0, want: short},
		{pool: "first-short", poolNodes: 1, want: short},
		{pool: "first-short", poolNodes: 2, want: full},
		{pool: "always-short", poolNodes: 0, want: short},
		{pool: "always-short", poolNodes: 5, want: short},
	}
	for _, tc := range tests {
		delivered, err := cfg.Delivered(tc.pool, "s-4", tc.poolNodes)
		if err != nil {
			t.Fatal(err)
		}
		if got := delivered.Allocatable[corev1.ResourceMemory]; got.Cmp(tc.want) != 0 {
			t.Errorf("%s with %d other nodes: allocatable memory = %s, want %s", tc.pool, tc.poolNodes, got.String(), tc.want.String())
		}
		if got := delivered.Capacity[corev1.ResourceMemory]; got.Cmp(full) != 0 {
			t.Errorf("%s with %d other nodes: capacity memory = %s, want the instance type's %s", tc.pool, tc.poolNodes, got.String(), full.String())
		}
		// The publisher keeps advertising the full allocatable.
		advertised, err := cfg.Template(tc.pool, "s-4")
		if err != nil {
			t.Fatal(err)
		}
		if got := advertised.Allocatable[corev1.ResourceMemory]; got.Cmp(full) != 0 {
			t.Errorf("%s: advertised allocatable memory = %s, want %s", tc.pool, got.String(), full.String())
		}
	}
}

func TestParseRejectsInvalidConfigs(t *testing.T) {
	tests := map[string]string{
		"unknown instance type": `
zones: [a]
instanceTypes: [{name: s-2, cpu: "2", memory: 8Gi, price: 1}]
pools: [{name: p, instanceTypes: [s-9]}]`,
		"reserved exceeds capacity": `
zones: [a]
instanceTypes: [{name: s-2, cpu: "2", memory: 8Gi, price: 1}]
pools: [{name: p, instanceTypes: [s-2], reserved: {cpu: "3"}}]`,
		"well-known label": `
zones: [a]
instanceTypes: [{name: s-2, cpu: "2", memory: 8Gi, price: 1}]
pools: [{name: p, instanceTypes: [s-2], labels: {sda.x-k8s.io/pool: other}}]`,
		"unknown field": `
zones: [a]
instanceTypes: [{name: s-2, cpu: "2", memory: 8Gi, price: 1, gpus: 1}]
pools: [{name: p, instanceTypes: [s-2]}]`,
		"under-delivery exceeds allocatable": `
zones: [a]
instanceTypes: [{name: s-2, cpu: "2", memory: 8Gi, price: 1}]
pools: [{name: p, instanceTypes: [s-2], reserved: {memory: 1Gi}, underDeliver: {resources: {memory: 7.5Gi}}}]`,
		"under-delivery of a resource the instance type doesn't have": `
zones: [a]
instanceTypes: [{name: s-2, cpu: "2", memory: 8Gi, price: 1}]
pools: [{name: p, instanceTypes: [s-2], underDeliver: {resources: {nvidia.com/gpu: "1"}}}]`,
		"under-delivery without resources": `
zones: [a]
instanceTypes: [{name: s-2, cpu: "2", memory: 8Gi, price: 1}]
pools: [{name: p, instanceTypes: [s-2], underDeliver: {nodes: 1}}]`,
		"zero under-delivery": `
zones: [a]
instanceTypes: [{name: s-2, cpu: "2", memory: 8Gi, price: 1}]
pools: [{name: p, instanceTypes: [s-2], underDeliver: {resources: {memory: "0"}}}]`,
		"negative under-delivery node count": `
zones: [a]
instanceTypes: [{name: s-2, cpu: "2", memory: 8Gi, price: 1}]
pools: [{name: p, instanceTypes: [s-2], underDeliver: {resources: {memory: 1Gi}, nodes: -1}}]`,
		"capacity type priced differently in two pools": `
zones: [a]
instanceTypes: [{name: s-2, cpu: "2", memory: 8Gi, price: 1}]
pools:
- {name: p, instanceTypes: [s-2], capacityTypes: [{name: spot, priceMultiplier: 0.3}]}
- {name: q, instanceTypes: [s-2], capacityTypes: [{name: spot, priceMultiplier: 0.5}]}`,
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(data)); err == nil {
				t.Error("Parse succeeded, want an error")
			}
		})
	}
}

func TestDemoConfigIsValid(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(file), "..", "..", "config", "demo.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(data); err != nil {
		t.Fatalf("%s: %v", strings.TrimPrefix(path, filepath.Dir(file)), err)
	}
}
