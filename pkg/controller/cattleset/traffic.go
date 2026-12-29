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
	api "kubeops.dev/cattleset/apis/apps/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	apiworkv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// Traffic objects bind locally in every site and never need repointing at
// failover. The GSLB primary tag follows the holder, but that is a
// client-experience action ordered after promotion, never a fence: an
// unadmitted site's Service is endpointless regardless of what DNS says.

// renderHTTPRoute renders the per site HTTPRoute: parentRefs as given (the same
// Gateway name in every cluster), hostnames defaulting to the GSLB host, and the
// backend the local Service. It is identical in every site and unchanged by a
// failover (the no-repoint property).
func renderHTTPRoute(cs *api.CattleSet) *gwv1.HTTPRoute {
	if cs.Spec.Traffic == nil || cs.Spec.Traffic.HTTPRoute == nil || cs.Spec.Traffic.ServiceName == "" {
		return nil
	}
	hr := cs.Spec.Traffic.HTTPRoute

	hostnames := make([]gwv1.Hostname, 0, len(hr.Hostnames))
	for _, h := range hr.Hostnames {
		hostnames = append(hostnames, gwv1.Hostname(h))
	}
	if len(hostnames) == 0 && cs.Spec.Traffic.GSLB != nil && cs.Spec.Traffic.GSLB.Host != "" {
		hostnames = []gwv1.Hostname{gwv1.Hostname(cs.Spec.Traffic.GSLB.Host)}
	}

	// The backend port is the Service's own port (its first one), not a fixed 80.
	port := gwv1.PortNumber(trafficPort(cs))
	svcKind := gwv1.Kind("Service")
	return &gwv1.HTTPRoute{
		TypeMeta: metav1.TypeMeta{APIVersion: gwv1.GroupVersion.String(), Kind: "HTTPRoute"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cs.Spec.Traffic.ServiceName,
			Namespace: cs.Namespace,
			Labels:    renderedLabels(cs, nil),
		},
		Spec: gwv1.HTTPRouteSpec{
			CommonRouteSpec: gwv1.CommonRouteSpec{ParentRefs: hr.ParentRefs},
			Hostnames:       hostnames,
			Rules: []gwv1.HTTPRouteRule{{
				BackendRefs: []gwv1.HTTPBackendRef{{
					BackendRef: gwv1.BackendRef{
						BackendObjectReference: gwv1.BackendObjectReference{
							Kind: &svcKind,
							Name: gwv1.ObjectName(cs.Spec.Traffic.ServiceName),
							Port: &port,
						},
					},
				}},
			}},
		},
	}
}

// renderGslb renders the k8gb Gslb (unstructured, no k8gb module dependency) per
// site: strategy failover with primaryGeoTag following the Lease holder for
// ActivePassive, or roundRobin for ActiveActive. Retagging on a holder change is
// a hub-side render update, ordered after promotion.
func renderGslb(cs *api.CattleSet, mode api.CattleMode, holder string) *unstructured.Unstructured {
	if cs.Spec.Traffic == nil || cs.Spec.Traffic.GSLB == nil || cs.Spec.Traffic.GSLB.Host == "" {
		return nil
	}
	g := cs.Spec.Traffic.GSLB

	strategy := map[string]any{}
	if mode == api.CattleModeActivePassive {
		strategy["type"] = "failover"
		strategy["primaryGeoTag"] = holder
	} else {
		strategy["type"] = "roundRobin"
	}
	if g.TTLSeconds != nil {
		strategy["dnsTtlSeconds"] = int64(*g.TTLSeconds)
	}

	u := &unstructured.Unstructured{}
	u.SetAPIVersion("k8gb.absa.oss/v1beta1")
	u.SetKind("Gslb")
	u.SetName(cs.Spec.Traffic.ServiceName)
	u.SetNamespace(cs.Namespace)
	u.SetLabels(renderedLabels(cs, nil))
	_ = unstructured.SetNestedMap(u.Object, strategy, "spec", "strategy")
	if cs.Spec.Traffic.HTTPRoute != nil {
		// A herd that publishes through the Gateway API points k8gb at its HTTPRoute
		// (spec.resourceRef): k8gb then reads the hostnames and backends from the
		// route and the addresses from its Gateway. An embedded ingress spec would
		// make k8gb create an Ingress of its own, which needs an Ingress controller
		// and publishes that controller's addresses instead of the Gateway's.
		ref := map[string]any{
			"apiVersion": gwv1.GroupVersion.String(),
			"kind":       "HTTPRoute",
			"name":       cs.Spec.Traffic.ServiceName,
		}
		_ = unstructured.SetNestedMap(u.Object, ref, "spec", "resourceRef")
		return u
	}
	// Without a route k8gb builds an Ingress from the embedded spec, which routes
	// the host to the local Service; the resolved geo tags follow from the healthy
	// endpoints, which the gate controls. The rules are networking.k8s.io/v1 ones.
	rule := map[string]any{
		"host": g.Host,
		"http": map[string]any{
			"paths": []any{map[string]any{
				"path":     "/",
				"pathType": "Prefix",
				"backend": map[string]any{
					"service": map[string]any{
						"name": cs.Spec.Traffic.ServiceName,
						"port": map[string]any{"number": int64(trafficPort(cs))},
					},
				},
			}},
		},
	}
	_ = unstructured.SetNestedSlice(u.Object, []any{rule}, "spec", "ingress", "rules")
	return u
}

// trafficPort is the herd Service's first port, the one routes point at.
func trafficPort(cs *api.CattleSet) int32 {
	if t := cs.Spec.Traffic; t != nil && len(t.Ports) > 0 {
		return t.Ports[0].Port
	}
	return 80
}

func trafficWorkName(cs *api.CattleSet) string { return manifestWorkName(cs) + "-traffic" }

// buildTrafficManifestWork packs one site's optional traffic objects.
func buildTrafficManifestWork(cs *api.CattleSet, cluster string, objs []client.Object) (*apiworkv1.ManifestWork, error) {
	manifests := make([]apiworkv1.Manifest, 0, len(objs))
	for _, obj := range objs {
		u, err := toUnstructured(obj)
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, apiworkv1.Manifest{RawExtension: rawOf(u)})
	}
	labels := renderedLabels(cs, &cluster)
	labels[api.ManifestWorkClusterNameLabel] = cluster
	return &apiworkv1.ManifestWork{
		TypeMeta:   metav1.TypeMeta{APIVersion: "work.open-cluster-management.io/v1", Kind: "ManifestWork"},
		ObjectMeta: metav1.ObjectMeta{Name: trafficWorkName(cs), Namespace: cluster, Labels: labels},
		Spec:       apiworkv1.ManifestWorkSpec{Workload: apiworkv1.ManifestsTemplate{Manifests: manifests}},
	}, nil
}
