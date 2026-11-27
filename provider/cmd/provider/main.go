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

// Command provider is a kwok-based capacity provider. It publishes potential
// capacity from its config file and fulfills NodeClaims with kwok nodes.
package main

import (
	"flag"
	"fmt"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	expandedv1alpha1 "example.com/sda-prototype/api/expanded/v1alpha1"
	factorizedv1alpha1 "example.com/sda-prototype/api/factorized/v1alpha1"
	sdav1alpha1 "example.com/sda-prototype/api/sda/v1alpha1"
	"example.com/sda-prototype/provider/pkg/actuator"
	"example.com/sda-prototype/provider/pkg/config"
	"example.com/sda-prototype/provider/pkg/publish"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "provider/config/demo.yaml", "Path to the provider config.")
	capacityModel := flag.String("capacity-model", "expanded", "Capacity model to publish: expanded or factorized.")
	// The expanded model publishes one object per offering; at client-go's
	// default of 5 requests per second that takes hours.
	qps := flag.Float64("kube-api-qps", 200, "Requests per second to the API server.")
	burst := flag.Int("kube-api-burst", 400, "Burst of requests to the API server.")
	countOfferings := flag.Bool("count-offerings", false, "Print how many objects the config publishes under -capacity-model and exit.")
	zapOpts := zap.Options{Development: true}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if *countOfferings {
		return printObjectCount(cfg, *capacityModel)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(sdav1alpha1.AddToScheme(scheme))
	utilruntime.Must(expandedv1alpha1.AddToScheme(scheme))
	utilruntime.Must(factorizedv1alpha1.AddToScheme(scheme))

	restConfig := ctrl.GetConfigOrDie()
	restConfig.QPS, restConfig.Burst = float32(*qps), *burst
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}

	var publisher manager.Runnable
	switch *capacityModel {
	case "expanded":
		publisher = &publish.Expanded{Client: mgr.GetClient(), Config: cfg}
	case "factorized":
		publisher = &publish.Factorized{Client: mgr.GetClient(), Config: cfg}
	default:
		return fmt.Errorf("unknown capacity model %q, supported: expanded, factorized", *capacityModel)
	}
	if err := mgr.Add(publisher); err != nil {
		return err
	}
	if err := (&actuator.Reconciler{Client: mgr.GetClient(), Scheme: scheme, Config: cfg}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up actuator: %w", err)
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}

// printObjectCount prints how many objects the config publishes in a capacity
// model: Offerings (expanded), or InstanceTypes plus CapacityPools
// (factorized). hack/burst.sh waits for that many.
func printObjectCount(cfg *config.Config, capacityModel string) error {
	switch capacityModel {
	case "expanded":
		desired, err := (&publish.Expanded{Config: cfg}).Desired()
		if err != nil {
			return err
		}
		fmt.Println(len(desired))
	case "factorized":
		desired, err := (&publish.Factorized{Config: cfg}).Desired()
		if err != nil {
			return err
		}
		fmt.Println(len(desired.InstanceTypes) + len(desired.CapacityPools))
	default:
		return fmt.Errorf("unknown capacity model %q, supported: expanded, factorized", capacityModel)
	}
	return nil
}
