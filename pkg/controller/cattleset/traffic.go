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
	"encoding/json"
	"fmt"
	"time"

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

// k8gb serves two API groups for the same kind. The canonical one is k8gb.io;
// the legacy k8gb.absa.oss is still installed by the chart during k8gb's own
// transition and is only ever rendered here to carry an old object over.
const (
	k8gbGroupVersion       = "k8gb.io/v1beta1"
	k8gbLegacyGroupVersion = "k8gb.absa.oss/v1beta1"
	k8gbLegacyGroup        = "k8gb.absa.oss"

	// k8gbMigrationRequested is the label k8gb's migration controller acts on: on a
	// legacy object it pauses the legacy reconcile and creates the canonical object.
	k8gbMigrationRequested = "k8gb.io/migration-requested"
	// k8gbMigrated is what that controller sets on the legacy object when it is done.
	k8gbMigrated = "k8gb.io/migrated-to-k8gb-io"

	feedbackLegacyMigrated = "legacyGslbMigrated"
)

// renderGslb renders the k8gb Gslb (unstructured, no k8gb module dependency) per
// site: strategy failover with primaryGeoTag following the Lease holder for
// ActivePassive, or roundRobin for ActiveActive. Retagging on a holder change is
// a hub-side render update, ordered after promotion.
//
// It points at the herd's HTTPRoute with spec.resourceRef and embeds no ingress:
// k8gb then reads the hostnames and backends from the route and the addresses
// from its Gateway. An embedded ingress spec makes k8gb create an Ingress of its
// own, which needs an Ingress controller and publishes that controller's
// addresses instead of the Gateway's. So the Gslb exists only with an HTTPRoute
// (the webhook rejects traffic.gslb without traffic.httpRoute).
func renderGslb(cs *api.CattleSet, mode api.CattleMode, holder string) *unstructured.Unstructured {
	if cs.Spec.Traffic == nil || cs.Spec.Traffic.GSLB == nil || cs.Spec.Traffic.GSLB.Host == "" || cs.Spec.Traffic.HTTPRoute == nil {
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
	u.SetAPIVersion(k8gbGroupVersion)
	u.SetKind("Gslb")
	u.SetName(cs.Spec.Traffic.ServiceName)
	u.SetNamespace(cs.Namespace)
	u.SetLabels(renderedLabels(cs, nil))
	_ = unstructured.SetNestedMap(u.Object, strategy, "spec", "strategy")
	ref := map[string]any{
		"apiVersion": gwv1.GroupVersion.String(),
		"kind":       "HTTPRoute",
		"name":       cs.Spec.Traffic.ServiceName,
	}
	_ = unstructured.SetNestedMap(u.Object, ref, "spec", "resourceRef")
	return u
}

// legacyGslbFor is the legacy-group twin of a canonical Gslb, used only while a
// site still has the legacy object from an earlier CattleSet release. It carries
// k8gb's migration request label, so k8gb's own migration controller hands the
// object over (it pauses the legacy reconcile, then creates or finds the
// canonical one) and the two groups never reconcile the same host at once.
func legacyGslbFor(canonical *unstructured.Unstructured) *unstructured.Unstructured {
	u := canonical.DeepCopy()
	u.SetAPIVersion(k8gbLegacyGroupVersion)
	labels := u.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[k8gbMigrationRequested] = "true"
	u.SetLabels(labels)
	return u
}

// legacyGslbCarried reports whether a site's traffic ManifestWork, as the hub
// last wrote it, still carries a Gslb of the legacy group, and whether k8gb has
// finished migrating it (the feedback rule reads its migrated label).
func legacyGslbCarried(mw *apiworkv1.ManifestWork) (carried, migrated bool) {
	if mw == nil {
		return false, false
	}
	for _, m := range mw.Spec.Workload.Manifests {
		raw := m.Raw
		if raw == nil && m.Object != nil {
			b, err := json.Marshal(m.Object)
			if err != nil {
				continue
			}
			raw = b
		}
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON(raw); err != nil {
			continue
		}
		if u.GetKind() == "Gslb" && u.GetAPIVersion() == k8gbLegacyGroupVersion {
			carried = true
		}
	}
	if !carried {
		return false, false
	}
	for _, m := range mw.Status.ResourceStatus.Manifests {
		if m.ResourceMeta.Group != k8gbLegacyGroup {
			continue
		}
		for _, v := range m.StatusFeedbacks.Values {
			if v.Name == feedbackLegacyMigrated && v.Value.String != nil && *v.Value.String == "true" {
				migrated = true
			}
		}
	}
	return carried, migrated
}

// trafficPort is the herd Service's first port, the one routes point at.
func trafficPort(cs *api.CattleSet) int32 {
	if t := cs.Spec.Traffic; t != nil && len(t.Ports) > 0 {
		return t.Ports[0].Port
	}
	return 80
}

// Istio looks a DestinationRule up by the host a caller uses: first in the caller's
// namespace, then in the Service's, then in the mesh's root namespace. With the default
// exportTo (every namespace) a rule in the herd's namespace therefore covers callers in
// other namespaces too, unless a caller's namespace has a rule of its own for the host.
const (
	istioNetworkingVersion = "networking.istio.io/v1"
	defaultOutlierInterval = time.Second
	defaultOutlierEjection = 30 * time.Second
	// defaultOutlierConnectTimeout: see CattleOutlierDetection.ConnectTimeout.
	defaultOutlierConnectTimeout = time.Second
)

// renderDestinationRule renders the per site DestinationRule of a herd on an Istio
// multicluster mesh, in the herd's namespace: outlier detection on the herd's Service
// host. Without it a caller keeps sending to the endpoints of a Member that is gone,
// because istiod cannot learn that a remote cluster stopped (design/06-istio.md,
// measured: about one request in three failed until the end of the run).
func renderDestinationRule(cs *api.CattleSet) *unstructured.Unstructured {
	t := cs.Spec.Traffic
	if t == nil || t.Network == nil || t.Network.Type != api.NetworkTypeIstio || t.ServiceName == "" {
		return nil
	}
	var od *api.CattleOutlierDetection
	if t.Network.Istio != nil {
		od = t.Network.Istio.OutlierDetection
	}
	if od != nil && od.Disabled {
		return nil
	}
	if od == nil {
		od = &api.CattleOutlierDetection{}
	}
	interval, eject := defaultOutlierInterval, defaultOutlierEjection
	if od.Interval != nil {
		interval = od.Interval.Duration
	}
	if od.BaseEjectionTime != nil {
		eject = od.BaseEjectionTime.Duration
	}
	gw := int64(1)
	if od.ConsecutiveGatewayErrors != nil {
		gw = int64(*od.ConsecutiveGatewayErrors)
	}
	// Both counters are on by default, as measured: a caller that sends to a Member that
	// is gone gets connection timeouts, which Envoy counts under consecutive 5xx and not
	// under gateway errors, so gateway errors alone left one request in three failing
	// until the end of the run (design/06-istio.md).
	fiveXX := int64(1)
	if od.Consecutive5xxErrors != nil {
		fiveXX = int64(*od.Consecutive5xxErrors)
	}
	detect := map[string]any{
		"consecutive5xxErrors":     fiveXX,
		"consecutiveGatewayErrors": gw,
		"interval":                 interval.String(),
		"baseEjectionTime":         eject.String(),
	}
	if od.MaxEjectionPercent != nil {
		detect["maxEjectionPercent"] = int64(*od.MaxEjectionPercent)
	}
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(istioNetworkingVersion)
	u.SetKind("DestinationRule")
	u.SetName(t.ServiceName)
	u.SetNamespace(cs.Namespace)
	u.SetLabels(renderedLabels(cs, nil))
	_ = unstructured.SetNestedField(u.Object, fmt.Sprintf("%s.%s.svc.cluster.local", t.ServiceName, cs.Namespace), "spec", "host")
	_ = unstructured.SetNestedSlice(u.Object, []any{"*"}, "spec", "exportTo")
	_ = unstructured.SetNestedMap(u.Object, detect, "spec", "trafficPolicy", "outlierDetection")
	// The connect timeout is part of detection, not tuning: see CattleOutlierDetection.
	connect := defaultOutlierConnectTimeout
	if od.ConnectTimeout != nil {
		connect = od.ConnectTimeout.Duration
	}
	_ = unstructured.SetNestedField(u.Object, connect.String(), "spec", "trafficPolicy", "connectionPool", "tcp", "connectTimeout")
	return u
}

func trafficWorkName(cs *api.CattleSet) string { return manifestWorkName(cs) + "-traffic" }

// buildTrafficManifestWork packs one site's optional traffic objects.
func buildTrafficManifestWork(cs *api.CattleSet, cluster string, objs []client.Object) (*apiworkv1.ManifestWork, error) {
	manifests := make([]apiworkv1.Manifest, 0, len(objs))
	var configs []apiworkv1.ManifestConfigOption
	for _, obj := range objs {
		u, err := toUnstructured(obj)
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, apiworkv1.Manifest{RawExtension: rawOf(u)})
		if u.GetKind() == "Gslb" && u.GetAPIVersion() == k8gbLegacyGroupVersion {
			configs = append(configs, legacyGslbConfig(u))
		}
	}
	labels := renderedLabels(cs, &cluster)
	labels[api.ManifestWorkClusterNameLabel] = cluster
	return &apiworkv1.ManifestWork{
		TypeMeta:   metav1.TypeMeta{APIVersion: "work.open-cluster-management.io/v1", Kind: "ManifestWork"},
		ObjectMeta: metav1.ObjectMeta{Name: trafficWorkName(cs), Namespace: cluster, Labels: labels},
		Spec: apiworkv1.ManifestWorkSpec{
			Workload:        apiworkv1.ManifestsTemplate{Manifests: manifests},
			ManifestConfigs: configs,
		},
	}, nil
}

// legacyGslbConfig reports k8gb's migrated label back to the hub, and applies the
// legacy object server side so the work agent's resync leaves what k8gb's
// migration controller wrote (the migrated label, its finalizer) alone: with the
// default Update strategy a resync could rewrite the object under k8gb.
func legacyGslbConfig(u *unstructured.Unstructured) apiworkv1.ManifestConfigOption {
	return apiworkv1.ManifestConfigOption{
		ResourceIdentifier: apiworkv1.ResourceIdentifier{
			Group: k8gbLegacyGroup, Resource: "gslbs", Name: u.GetName(), Namespace: u.GetNamespace(),
		},
		FeedbackRules: []apiworkv1.FeedbackRule{{
			Type: apiworkv1.JSONPathsType,
			JsonPaths: []apiworkv1.JsonPath{
				{Name: feedbackLegacyMigrated, Path: mapKeyPath(".metadata.labels", k8gbMigrated)},
			},
		}},
		UpdateStrategy: &apiworkv1.UpdateStrategy{
			Type:            apiworkv1.UpdateStrategyTypeServerSideApply,
			ServerSideApply: &apiworkv1.ServerSideApplyConfig{Force: true},
		},
	}
}
