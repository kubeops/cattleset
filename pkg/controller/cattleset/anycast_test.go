/*
Copyright AppsCode Inc. and Contributors.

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

package cattleset

import (
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"

	core "k8s.io/api/core/v1"
)

func anycastHerd(provider string) *api.CattleSet {
	cs := trafficHerd()
	cs.Spec.Traffic.Network = &api.CattleNetwork{Type: api.NetworkTypeAnycast, Anycast: &api.CattleAnycast{Provider: provider, VIP: "10.200.0.10"}}
	return cs
}

// Every Member's Service holds the same address and is a LoadBalancer with
// externalTrafficPolicy Local, the policy under which both providers advertise only from a
// node that holds an endpoint.
func TestAnycastServiceHoldsTheSharedAddress(t *testing.T) {
	for provider, key := range map[string]string{"MetalLB": metallbIPsAnnotation, "Cilium": ciliumIPsAnnotation} {
		svc, err := renderService(anycastHerd(provider), nil)
		if err != nil {
			t.Fatal(err)
		}
		if svc.Spec.Type != core.ServiceTypeLoadBalancer || svc.Spec.ExternalTrafficPolicy != core.ServiceExternalTrafficPolicyLocal {
			t.Errorf("%s: type %s, externalTrafficPolicy %s", provider, svc.Spec.Type, svc.Spec.ExternalTrafficPolicy)
		}
		if svc.Annotations[key] != "10.200.0.10" {
			t.Errorf("%s: annotation %s = %q", provider, key, svc.Annotations[key])
		}
	}
	cs := anycastHerd("MetalLB")
	cs.Spec.Traffic.Network.Anycast.Pool = "anycast"
	svc, _ := renderService(cs, nil)
	if svc.Annotations[metallbPoolAnnotation] != "anycast" {
		t.Errorf("the pool was not rendered: %v", svc.Annotations)
	}
	if _, ok := svc.Annotations[ciliumIPsAnnotation]; ok {
		t.Error("a MetalLB herd carries a Cilium annotation")
	}
}

// The user's explicit policy is kept, and the gate annotation travels with the address.
func TestAnycastKeepsTheUsersPolicyAndTheGate(t *testing.T) {
	cs := anycastHerd("MetalLB")
	cs.Spec.Traffic.Service = &api.CattleService{ExternalTrafficPolicy: core.ServiceExternalTrafficPolicyCluster}
	svc, err := renderService(cs, &gate.GateSpec{Version: gate.SpecVersion, Mode: gate.GateModeTiers, Tiers: []gate.GateTier{{Lease: "l", Camp: gate.CampLeaderlessGeoNative}}, AppLease: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if svc.Spec.ExternalTrafficPolicy != core.ServiceExternalTrafficPolicyCluster {
		t.Errorf("policy = %s, want the user's Cluster", svc.Spec.ExternalTrafficPolicy)
	}
	if svc.Annotations[api.GateAnnotation] == "" || svc.Annotations[metallbIPsAnnotation] == "" {
		t.Errorf("annotations %v lack the gate or the address", svc.Annotations)
	}
}

// A herd without the Anycast network renders the Service as before.
func TestNoAnycastWithoutTheNetwork(t *testing.T) {
	svc, _ := renderService(trafficHerd(), nil)
	if svc.Spec.Type != "" || svc.Spec.ExternalTrafficPolicy != "" || len(svc.Annotations) != 0 {
		t.Errorf("a plain herd rendered %+v %v", svc.Spec, svc.Annotations)
	}
	cs := istioHerd()
	svc, _ = renderService(cs, nil)
	if svc.Spec.Type != "" || svc.Spec.ExternalTrafficPolicy != "" {
		t.Errorf("the Istio network changed the Service: %+v", svc.Spec)
	}
}
