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

package v1

import (
	"strings"
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"

	core "k8s.io/api/core/v1"
)

// traffic.network.type Anycast: the provider, the shared address and the Service that carries
// it must agree, and the fields of one provider must not hide under the other.
func TestValidateAnycast(t *testing.T) {
	good := resolvedRefs{pp: policyWithGroup("orders-app", "dc-a", "dc-b")}
	any := func(a *api.CattleAnycast, svc *api.CattleService) *api.CattleSet {
		cs := herd(api.CattleModeAuto)
		cs.Spec.Traffic = &api.CattleTraffic{
			ServiceName: "s", Ports: httpPorts(), Service: svc,
			Network: &api.CattleNetwork{Type: api.NetworkTypeAnycast, Anycast: a},
		}
		return cs
	}
	tests := []struct {
		name    string
		cs      *api.CattleSet
		wantErr string
	}{
		{"MetalLB with a pool", any(&api.CattleAnycast{Provider: "MetalLB", VIP: "10.200.0.10", Pool: "anycast"}, nil), ""},
		{"Cilium", any(&api.CattleAnycast{Provider: "Cilium", VIP: "10.200.0.10"}, nil), ""},
		{"an IPv6 address", any(&api.CattleAnycast{Provider: "MetalLB", VIP: "2001:db8::10"}, nil), ""},
		{"a policy without a type is a LoadBalancer's", any(&api.CattleAnycast{Provider: "MetalLB", VIP: "10.200.0.10"}, &api.CattleService{ExternalTrafficPolicy: core.ServiceExternalTrafficPolicyCluster}), ""},
		{"Cluster policy under Cilium", any(&api.CattleAnycast{Provider: "Cilium", VIP: "10.200.0.10"}, &api.CattleService{ExternalTrafficPolicy: core.ServiceExternalTrafficPolicyCluster}), "Cilium advertises a Cluster-policy address"},
		{"Cluster policy under MetalLB is fine", any(&api.CattleAnycast{Provider: "MetalLB", VIP: "10.200.0.10"}, &api.CattleService{ExternalTrafficPolicy: core.ServiceExternalTrafficPolicyCluster}), ""},
		{"no anycast settings", any(nil, nil), "needs the provider"},
		{"a pool under Cilium", any(&api.CattleAnycast{Provider: "Cilium", VIP: "10.200.0.10", Pool: "p"}, nil), "pool names a MetalLB"},
		{"an unknown provider", any(&api.CattleAnycast{Provider: "Calico", VIP: "10.200.0.10"}, nil), "provider"},
		{"an address that is not one", any(&api.CattleAnycast{Provider: "MetalLB", VIP: "orders"}, nil), "must be an IP address"},
		{"the unspecified address", any(&api.CattleAnycast{Provider: "MetalLB", VIP: "0.0.0.0"}, nil), "routable unicast"},
		{"a ClusterIP Service", any(&api.CattleAnycast{Provider: "MetalLB", VIP: "10.200.0.10"}, &api.CattleService{Type: core.ServiceTypeClusterIP}), "needs a LoadBalancer"},
		{"the address annotated by hand", any(&api.CattleAnycast{Provider: "MetalLB", VIP: "10.200.0.10"},
			&api.CattleService{Annotations: map[string]string{"metallb.io/loadBalancerIPs": "10.200.0.11"}}), "comes from traffic.network.anycast"},
		{"anycast settings under another type", func() *api.CattleSet {
			cs := herd(api.CattleModeAuto)
			cs.Spec.Traffic = &api.CattleTraffic{ServiceName: "s", Ports: httpPorts(), Network: &api.CattleNetwork{Anycast: &api.CattleAnycast{Provider: "MetalLB", VIP: "10.200.0.10"}}}
			return cs
		}(), "anycast is only allowed when type is Anycast"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := ValidateCattleSet(tc.cs, good)
			switch {
			case tc.wantErr == "" && len(errs) > 0:
				t.Fatalf("expected the object to be accepted, got %v", errs)
			case tc.wantErr != "" && len(errs) == 0:
				t.Fatalf("expected an error containing %q, got none", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(errs.ToAggregate().Error(), tc.wantErr):
				t.Fatalf("error %q does not contain %q", errs.ToAggregate().Error(), tc.wantErr)
			}
		})
	}
}
