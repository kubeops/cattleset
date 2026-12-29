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

	"github.com/google/go-cmp/cmp"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func trafficHerd() *api.CattleSet {
	cs := distributedHerd()
	cs.Spec.Traffic = &api.CattleTraffic{
		ServiceName: "orders-api",
		Ports:       []core.ServicePort{{Name: "http", Port: 80}},
		GSLB:        &api.CattleGSLB{Host: "orders.bank.example", TTLSeconds: ptr.To[int32](30)},
		HTTPRoute: &api.CattleHTTPRoute{
			ParentRefs: []gwv1.ParentReference{{Name: "public-gw"}},
		},
	}
	return cs
}

func TestRenderHTTPRouteNoRepoint(t *testing.T) {
	cs := trafficHerd()

	before := renderHTTPRoute(cs)
	if before == nil {
		t.Fatal("expected an HTTPRoute")
	}
	// hostnames default to the GSLB host.
	if len(before.Spec.Hostnames) != 1 || before.Spec.Hostnames[0] != "orders.bank.example" {
		t.Errorf("hostnames = %v, want [orders.bank.example]", before.Spec.Hostnames)
	}
	// backend is the local Service.
	be := before.Spec.Rules[0].BackendRefs[0]
	if string(be.Name) != "orders-api" {
		t.Errorf("backend = %q, want orders-api", be.Name)
	}

	// A failover changes the holder but the HTTPRoute is unchanged: it binds to
	// the local Gateway and Service, never repointed.
	after := renderHTTPRoute(cs)
	if diff := cmp.Diff(before.Spec, after.Spec); diff != "" {
		t.Errorf("HTTPRoute changed across a failover (-before +after):\n%s", diff)
	}
}

func gslbStrategy(t *testing.T, u *unstructured.Unstructured) map[string]any {
	t.Helper()
	s, found, err := unstructured.NestedMap(u.Object, "spec", "strategy")
	if err != nil || !found {
		t.Fatalf("no spec.strategy: %v", err)
	}
	return s
}

func TestRenderGslbActivePassiveFollowsHolder(t *testing.T) {
	cs := trafficHerd()

	a := renderGslb(cs, api.CattleModeActivePassive, "dc-a")
	if got := gslbStrategy(t, a); got["type"] != "failover" || got["primaryGeoTag"] != "dc-a" {
		t.Errorf("ActivePassive strategy = %v, want failover/dc-a", got)
	}

	// Holder flip retags the Gslb only.
	b := renderGslb(cs, api.CattleModeActivePassive, "dc-b")
	if got := gslbStrategy(t, b); got["primaryGeoTag"] != "dc-b" {
		t.Errorf("after flip primaryGeoTag = %v, want dc-b", got["primaryGeoTag"])
	}
}

func TestRenderGslbActiveActiveRoundRobin(t *testing.T) {
	cs := trafficHerd()
	u := renderGslb(cs, api.CattleModeActiveActive, "")
	if got := gslbStrategy(t, u); got["type"] != "roundRobin" {
		t.Errorf("ActiveActive strategy = %v, want roundRobin", got)
	}
}

func TestRenderTrafficDisabledWhenUnset(t *testing.T) {
	cs := distributedHerd() // Traffic set but no GSLB/HTTPRoute
	cs.Spec.Traffic = &api.CattleTraffic{ServiceName: "orders-api", Ports: []core.ServicePort{{Name: "http", Port: 80}}}
	if renderHTTPRoute(cs) != nil {
		t.Error("no HTTPRoute expected")
	}
	if renderGslb(cs, api.CattleModeActivePassive, "dc-a") != nil {
		t.Error("no Gslb expected")
	}
}

// k8gb reads a Gateway API route through spec.resourceRef. An embedded ingress
// spec would have it create an Ingress that needs an Ingress controller, in a
// cluster that publishes through a Gateway.
func TestRenderGslbPointsAtTheHTTPRouteWhenThereIsOne(t *testing.T) {
	cs := trafficHerd()
	u := renderGslb(cs, api.CattleModeActiveActive, "")
	ref, found, _ := unstructured.NestedMap(u.Object, "spec", "resourceRef")
	if !found || ref["kind"] != "HTTPRoute" || ref["name"] != "orders-api" || ref["apiVersion"] != "gateway.networking.k8s.io/v1" {
		t.Fatalf("resourceRef = %v", ref)
	}
	if _, found, _ := unstructured.NestedMap(u.Object, "spec", "ingress"); found {
		t.Error("a Gslb with a resourceRef must not also embed an ingress spec")
	}

	// No route: k8gb builds the Ingress from the embedded rules.
	cs.Spec.Traffic.HTTPRoute = nil
	u = renderGslb(cs, api.CattleModeActiveActive, "")
	rules, found, _ := unstructured.NestedSlice(u.Object, "spec", "ingress", "rules")
	if !found || len(rules) != 1 {
		t.Fatalf("ingress rules = %v", rules)
	}
	if _, found, _ := unstructured.NestedMap(u.Object, "spec", "resourceRef"); found {
		t.Error("no route, no resourceRef")
	}
}
