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
	if !cfg.Offers("batch", "s-4", "zone-a", "spot") || cfg.Offers("batch", "s-4", "zone-b", "spot") {
		t.Error("Offers doesn't match the batch pool's zones")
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
