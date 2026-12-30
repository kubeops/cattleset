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
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
)

// resolvedRefs carries the cluster reads the validator needs. Keeping it a value
// the caller supplies lets the rules run as a pure function in tests, with the
// webhook filling it from the live client. Everything here may be absent: an
// object can be applied before its PlacementPolicy or FailoverGroup exists, and a
// rule that needs a missing reference is skipped, then enforced by the controller
// (which closes the gate), rather than rejecting.
type resolvedRefs struct {
	// pp is the referenced PlacementPolicy, or nil when none is referenced or it
	// cannot be resolved.
	pp *petsetapi.PlacementPolicy

	// group is the FailoverGroup the policy references, nil when unresolved.
	group *petsetapi.FailoverGroup

	// depMembers are the members of the groups the herd's group dependsOn, when
	// every one of them resolved. Nil means unknown, not empty.
	depMembers []petsetapi.FailoverGroupMember
}

// memberSet returns the set of Member cluster names in the PlacementPolicy's
// clusterSpreadConstraint. A Witness rule is treated exactly as Arbiter (a herd
// holds no data), so only Member clusters ever appear here.
func memberSet(pp *petsetapi.PlacementPolicy) map[string]bool {
	out := map[string]bool{}
	if pp == nil || pp.Spec.ClusterSpreadConstraint == nil {
		return out
	}
	for _, r := range pp.Spec.ClusterSpreadConstraint.DistributionRules {
		if r.Role == "" || r.Role == petsetapi.DCRoleMember {
			out[r.ClusterName] = true
		}
	}
	return out
}

// clusterSet returns every cluster named in the clusterSpreadConstraint,
// regardless of role.
func clusterSet(pp *petsetapi.PlacementPolicy) map[string]bool {
	out := map[string]bool{}
	if pp == nil || pp.Spec.ClusterSpreadConstraint == nil {
		return out
	}
	for _, r := range pp.Spec.ClusterSpreadConstraint.DistributionRules {
		out[r.ClusterName] = true
	}
	return out
}

// failoverGroupRefOf is the FailoverGroup name a PlacementPolicy references.
func failoverGroupRefOf(pp *petsetapi.PlacementPolicy) string {
	if pp == nil || pp.Spec.ClusterSpreadConstraint == nil || pp.Spec.ClusterSpreadConstraint.FailoverPolicy == nil {
		return ""
	}
	if ref := pp.Spec.ClusterSpreadConstraint.FailoverPolicy.FailoverGroupRef; ref != nil {
		return ref.Name
	}
	return ""
}

// effectiveMode is the mode a herd asked for: Auto when unset.
func effectiveMode(cs *api.CattleSet) api.CattleMode { return cs.Mode() }

// ValidateCattleSet runs every create-time rule that does not compare against a
// prior object. It is pure: all cluster state arrives in refs.
func ValidateCattleSet(cs *api.CattleSet, refs resolvedRefs) field.ErrorList {
	var errs field.ErrorList
	spec := field.NewPath("spec")

	// Stateless template: reject PVC volume sources. No volumeClaimTemplates
	// field exists.
	for i, v := range cs.Spec.Template.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			errs = append(errs, field.Invalid(
				spec.Child("template", "spec", "volumes").Index(i),
				v.Name,
				"a CattleSet template must be stateless: PersistentVolumeClaim volume sources are not allowed (use PetSet or a KubeDB Database for stateful workloads)",
			))
		}
	}

	errs = append(errs, validateRemoved(cs, spec)...)
	errs = append(errs, validateAdmissionLabel(cs, spec)...)
	errs = append(errs, validateTraffic(cs, spec)...)
	errs = append(errs, validateAdmission(cs, spec)...)
	errs = append(errs, validateSyncResources(cs, spec)...)
	errs = append(errs, validateDisruptionBudget(cs, spec)...)
	if cs.Spec.Distributed && cs.Spec.RolloutOnSyncChange {
		hasData := false
		for _, r := range cs.Spec.SyncResources {
			if ptr.Deref(r.APIGroup, "") == "" && (r.Kind == "ConfigMap" || r.Kind == "Secret") {
				hasData = true
			}
		}
		if !hasData {
			errs = append(errs, field.Invalid(spec.Child("rolloutOnSyncChange"), true, "needs a ConfigMap or Secret in syncResources: the other kinds carry no data the pods read"))
		}
	}

	if cs.Spec.Distributed {
		errs = append(errs, validateDistributed(cs, refs, spec)...)
	} else {
		errs = append(errs, validateNonDistributed(cs, spec)...)
	}
	return errs
}

// validateRemoved rejects the fields that no longer exist, naming what replaces
// them. They are still in the Go type so the rejection can say so: a structural
// schema would otherwise drop them silently.
func validateRemoved(cs *api.CattleSet, spec *field.Path) field.ErrorList {
	var errs field.ErrorList
	if cs.Spec.Gates != nil {
		errs = append(errs, field.Forbidden(spec.Child("gates"),
			"gates was removed: declare what the herd depends on with dependsOn on the FailoverGroup its placement policy references (failoverPolicy.failoverGroupRef)"))
	}
	if cs.Spec.Traffic != nil && cs.Spec.Traffic.Export {
		errs = append(errs, field.Forbidden(spec.Child("traffic", "export"),
			"traffic.export was removed: a stateless CattleSet does not use KubeSlice"))
	}
	return errs
}

// validateTraffic checks the rendered Service's shape.
func validateTraffic(cs *api.CattleSet, spec *field.Path) field.ErrorList {
	var errs field.ErrorList
	t := cs.Spec.Traffic
	if t == nil {
		return errs
	}
	p := spec.Child("traffic")
	if t.ServiceName == "" {
		errs = append(errs, field.Required(p.Child("serviceName"), "serviceName is required when traffic is set"))
	}
	if len(t.Ports) == 0 {
		errs = append(errs, field.Required(p.Child("ports"), "ports is required when traffic is set: the controller does not assume a port mapping"))
	}
	seen := map[string]bool{}
	for i, port := range t.Ports {
		pp := p.Child("ports").Index(i)
		if port.Port <= 0 || port.Port > 65535 {
			errs = append(errs, field.Invalid(pp.Child("port"), port.Port, "must be between 1 and 65535"))
		}
		if len(t.Ports) > 1 && port.Name == "" {
			errs = append(errs, field.Required(pp.Child("name"), "a port needs a name when the Service has more than one"))
		}
		if port.Name != "" {
			if seen[port.Name] {
				errs = append(errs, field.Duplicate(pp.Child("name"), port.Name))
			}
			seen[port.Name] = true
		}
	}
	errs = append(errs, validateService(t, p.Child("service"))...)
	// The Service selector is a plain label map: matchExpressions cannot be
	// expressed in it and would be dropped silently, serving the wrong pods.
	if cs.Spec.Selector != nil && len(cs.Spec.Selector.MatchExpressions) > 0 {
		errs = append(errs, field.Forbidden(spec.Child("selector", "matchExpressions"),
			"a CattleSet with traffic must select with matchLabels only: the Service selector cannot express matchExpressions"))
	}
	// k8gb reads the herd's HTTPRoute through spec.resourceRef; the Gslb no longer
	// embeds an ingress (which made k8gb create an Ingress of its own), so a Gslb
	// without a route has nothing to point at.
	if t.GSLB != nil && t.HTTPRoute == nil {
		errs = append(errs, field.Required(p.Child("httpRoute"),
			"traffic.gslb needs traffic.httpRoute: the Gslb points at the HTTPRoute with spec.resourceRef and embeds no ingress"))
	}
	errs = append(errs, validateNetwork(t, p, p.Child("network"))...)
	return errs
}

// validateNetwork keeps the settings of one network type out of any other: an Istio
// setting under a herd that steers with something else would be silently ignored.
func validateNetwork(t *api.CattleTraffic, traffic, p *field.Path) field.ErrorList {
	var errs field.ErrorList
	n := t.Network
	if n == nil {
		return errs
	}
	switch n.Type {
	case "", api.NetworkTypeNone, api.NetworkTypeIstio, api.NetworkTypeAnycast:
	default:
		errs = append(errs, field.NotSupported(p.Child("type"), n.Type, []string{api.NetworkTypeNone, api.NetworkTypeIstio, api.NetworkTypeAnycast}))
	}
	if n.Istio != nil && n.Type != api.NetworkTypeIstio {
		errs = append(errs, field.Forbidden(p.Child("istio"), "istio is only allowed when type is Istio"))
	}
	if n.Anycast != nil && n.Type != api.NetworkTypeAnycast {
		errs = append(errs, field.Forbidden(p.Child("anycast"), "anycast is only allowed when type is Anycast"))
	}
	if n.Type == api.NetworkTypeAnycast {
		errs = append(errs, validateAnycast(t, traffic, p)...)
	}
	return errs
}

// validateAnycast keeps the shared address and the Service that carries it consistent.
// The fields that name one provider are rejected under the other, so a Cilium herd cannot
// carry a MetalLB pool that is silently ignored.
func validateAnycast(t *api.CattleTraffic, traffic, p *field.Path) field.ErrorList {
	var errs field.ErrorList
	a := t.Network.Anycast
	ap := p.Child("anycast")
	if a == nil {
		return append(errs, field.Required(ap, "traffic.network.type Anycast needs the provider and the shared address"))
	}
	switch a.Provider {
	case api.AnycastProviderMetalLB:
	case api.AnycastProviderCilium:
		if a.Pool != "" {
			errs = append(errs, field.Forbidden(ap.Child("pool"), "pool names a MetalLB IPAddressPool; Cilium takes the address from the CiliumLoadBalancerIPPool that holds it"))
		}
	default:
		errs = append(errs, field.NotSupported(ap.Child("provider"), a.Provider, []string{api.AnycastProviderMetalLB, api.AnycastProviderCilium}))
	}
	ip, err := netip.ParseAddr(a.VIP)
	switch {
	case err != nil:
		errs = append(errs, field.Invalid(ap.Child("vip"), a.VIP, "must be an IP address"))
	case ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() || ip.IsLinkLocalUnicast():
		errs = append(errs, field.Invalid(ap.Child("vip"), a.VIP, "must be a routable unicast address"))
	}
	if t.Service != nil {
		s := t.Service
		sp := traffic.Child("service")
		if s.Type != "" && s.Type != core.ServiceTypeLoadBalancer {
			errs = append(errs, field.Invalid(sp.Child("type"), s.Type, "traffic.network.type Anycast needs a LoadBalancer Service"))
		}
		// Measured: Cilium advertises an externalTrafficPolicy Cluster address from every
		// node whether or not the Service has an endpoint, so the closed site would attract
		// traffic it drops. MetalLB withdraws it in both policies.
		if a.Provider == api.AnycastProviderCilium && s.ExternalTrafficPolicy == core.ServiceExternalTrafficPolicyCluster {
			errs = append(errs, field.Forbidden(sp.Child("externalTrafficPolicy"), "Cilium advertises a Cluster-policy address from a site that has no endpoint, so a closed site would attract traffic; use Local"))
		}
		for _, k := range []string{"metallb.io/loadBalancerIPs", "metallb.io/address-pool", "lbipam.cilium.io/ips", "io.cilium/lb-ipam-ips"} {
			if _, ok := s.Annotations[k]; ok {
				errs = append(errs, field.Forbidden(sp.Child("annotations").Key(k), "the address comes from traffic.network.anycast"))
			}
		}
	}
	return errs
}

// validateAdmissionLabel keeps the gate's admission label off the herd's pods. The
// gate closes a site by adding that label to the Service selector, which works
// only because no pod carries it: a pod that does is selected by a closed Service,
// and the standby DC serves.
func validateAdmissionLabel(cs *api.CattleSet, spec *field.Path) field.ErrorList {
	var errs field.ErrorList
	const msg = "belongs to the gate: a pod carrying it is selected by a closed Service"
	if _, ok := cs.Spec.Template.Labels[api.AdmittedSelectorKey]; ok {
		errs = append(errs, field.Forbidden(spec.Child("template", "metadata", "labels").Key(api.AdmittedSelectorKey), msg))
	}
	if sel := cs.Spec.Selector; sel != nil {
		if _, ok := sel.MatchLabels[api.AdmittedSelectorKey]; ok {
			errs = append(errs, field.Forbidden(spec.Child("selector", "matchLabels").Key(api.AdmittedSelectorKey), msg))
		}
		for i, e := range sel.MatchExpressions {
			if e.Key == api.AdmittedSelectorKey {
				errs = append(errs, field.Forbidden(spec.Child("selector", "matchExpressions").Index(i).Child("key"), msg))
			}
		}
	}
	return errs
}

// validateAdmission bounds the gate's tuning in the safe direction only.
func validateAdmission(cs *api.CattleSet, spec *field.Path) field.ErrorList {
	var errs field.ErrorList
	a := cs.Spec.Admission
	if a == nil {
		return errs
	}
	p := spec.Child("admission")
	if a.MarkerMaxAge != nil {
		if a.MarkerMaxAge.Duration < time.Second {
			errs = append(errs, field.Invalid(p.Child("markerMaxAge"), a.MarkerMaxAge.Duration.String(), "must be at least 1s: the gate counts the window in whole seconds"))
		}
		if a.MarkerMaxAge.Duration > api.DefaultMarkerMaxAge {
			errs = append(errs, field.Invalid(p.Child("markerMaxAge"), a.MarkerMaxAge.Duration.String(),
				fmt.Sprintf("must not exceed %s, the marker TTL the database fence uses: admitting an application in a DC the database already considers inactive defeats the ordering", api.DefaultMarkerMaxAge)))
		}
	}
	if a.PrimaryLossGrace != nil && a.PrimaryLossGrace.Duration < 0 {
		errs = append(errs, field.Invalid(p.Child("primaryLossGrace"), a.PrimaryLossGrace.Duration.String(), "must not be negative"))
	}
	if a.PrimaryLossGrace != nil && a.PrimaryLossGrace.Duration > time.Minute {
		errs = append(errs, field.Invalid(p.Child("primaryLossGrace"), a.PrimaryLossGrace.Duration.String(),
			"must not exceed 1m: it only has to ride out a local re-election (4 to 6 s for Postgres)"))
	}
	return errs
}

// validateSyncResources limits what the controller will copy to the spokes.
func validateSyncResources(cs *api.CattleSet, spec *field.Path) field.ErrorList {
	var errs field.ErrorList
	supported := make([]string, 0, len(api.SyncableKinds))
	for _, k := range api.SyncableKinds {
		supported = append(supported, k.String())
	}
	type key struct{ group, kind, name string }
	seen := map[key]bool{}
	for i, r := range cs.Spec.SyncResources {
		p := spec.Child("syncResources").Index(i)
		group := ptr.Deref(r.APIGroup, "")
		if !api.IsSyncable(group, r.Kind) {
			errs = append(errs, field.NotSupported(p.Child("kind"), api.SyncableKind{Group: group, Kind: r.Kind}.String(), supported))
		}
		if r.Name == "" {
			errs = append(errs, field.Required(p.Child("name"), ""))
		}
		k := key{group, r.Kind, r.Name}
		if seen[k] {
			errs = append(errs, field.Duplicate(p, api.SyncableKind{Group: group, Kind: r.Kind}.String()+"/"+r.Name))
		}
		seen[k] = true
	}
	return errs
}

// validateDisruptionBudget keeps the per-site PodDisruptionBudget well formed:
// the API server rejects a budget with both bounds, and a rejected budget would
// fail the whole site's ManifestWork instead of the herd's own admission.
func validateDisruptionBudget(cs *api.CattleSet, spec *field.Path) field.ErrorList {
	b := cs.Spec.DisruptionBudget
	if b == nil {
		return nil
	}
	var errs field.ErrorList
	p := spec.Child("disruptionBudget")
	if b.Disabled && (b.MinAvailable != nil || b.MaxUnavailable != nil) {
		errs = append(errs, field.Invalid(p.Child("disabled"), true, "cannot be combined with minAvailable or maxUnavailable"))
	}
	if b.MinAvailable != nil && b.MaxUnavailable != nil {
		errs = append(errs, field.Invalid(p.Child("maxUnavailable"), b.MaxUnavailable.String(), "minAvailable and maxUnavailable are mutually exclusive"))
	}
	for _, f := range []struct {
		name string
		v    *intstr.IntOrString
	}{{"minAvailable", b.MinAvailable}, {"maxUnavailable", b.MaxUnavailable}} {
		name, v := f.name, f.v
		if v == nil {
			continue
		}
		if _, err := intstr.GetScaledValueFromIntOrPercent(v, 100, true); err != nil {
			errs = append(errs, field.Invalid(p.Child(name), v.String(), "must be a non-negative integer or a percentage such as 50%"))
		} else if v.Type == intstr.Int && v.IntVal < 0 {
			errs = append(errs, field.Invalid(p.Child(name), v.String(), "must not be negative"))
		}
	}
	return errs
}

// controllerOwnedPrefixes are the annotation and label key prefixes the
// controller, the gate agent and the OCM work agent write on a Service.
var controllerOwnedPrefixes = []string{"apps.k8s.appscode.com/", "open-cluster-management.io/"}

// validateService keeps the Service template to what a user may own. A key under
// a controller prefix would be overwritten or, worse, read by the gate agent or
// the work agent as theirs.
func validateService(t *api.CattleTraffic, p *field.Path) field.ErrorList {
	s := t.Service
	if s == nil {
		return nil
	}
	var errs field.ErrorList
	for _, m := range []struct {
		name string
		kv   map[string]string
	}{{"annotations", s.Annotations}, {"labels", s.Labels}} {
		keys := make([]string, 0, len(m.kv))
		for k := range m.kv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			for _, pre := range controllerOwnedPrefixes {
				if strings.HasPrefix(k, pre) {
					errs = append(errs, field.Forbidden(p.Child(m.name).Key(k), "keys under "+pre+" belong to the controller"))
				}
			}
		}
	}
	typ := s.Type
	if typ == "" && t.Network != nil && t.Network.Type == api.NetworkTypeAnycast {
		typ = core.ServiceTypeLoadBalancer // Anycast makes the Service a LoadBalancer
	}
	switch typ {
	case "", core.ServiceTypeClusterIP:
		if s.ExternalTrafficPolicy != "" {
			errs = append(errs, field.Forbidden(p.Child("externalTrafficPolicy"), "only for type NodePort or LoadBalancer"))
		}
		if s.LoadBalancerClass != nil {
			errs = append(errs, field.Forbidden(p.Child("loadBalancerClass"), "only for type LoadBalancer"))
		}
	case core.ServiceTypeNodePort:
		if s.LoadBalancerClass != nil {
			errs = append(errs, field.Forbidden(p.Child("loadBalancerClass"), "only for type LoadBalancer"))
		}
	case core.ServiceTypeLoadBalancer:
	default:
		errs = append(errs, field.NotSupported(p.Child("type"), s.Type, []string{"ClusterIP", "NodePort", "LoadBalancer"}))
	}
	return errs
}

func validateNonDistributed(cs *api.CattleSet, spec *field.Path) field.ErrorList {
	var errs field.ErrorList
	// distributed:false forbids the whole DC/DR extension except a
	// PlacementPolicy reference carrying only local constraints.
	if cs.Spec.Topology != nil {
		errs = append(errs, field.Forbidden(spec.Child("topology"), "topology is only allowed when distributed is true"))
	}
	if len(cs.Spec.SitePatches) > 0 {
		errs = append(errs, field.Forbidden(spec.Child("sitePatches"), "sitePatches is only allowed when distributed is true"))
	}
	if cs.Spec.RolloutOrder != "" {
		errs = append(errs, field.Forbidden(spec.Child("rolloutOrder"), "rolloutOrder is only allowed when distributed is true"))
	}
	if cs.Spec.Admission != nil {
		errs = append(errs, field.Forbidden(spec.Child("admission"), "admission is only allowed when distributed is true"))
	}
	if len(cs.Spec.SyncResources) > 0 {
		errs = append(errs, field.Forbidden(spec.Child("syncResources"), "syncResources is only allowed when distributed is true: a non-distributed herd runs in the namespace the objects are in"))
	}
	if cs.Spec.Autoscaling != nil {
		errs = append(errs, field.Forbidden(spec.Child("autoscaling"), "autoscaling is only allowed when distributed is true: a non-distributed herd is one Deployment, which takes an HPA of its own"))
	}
	if cs.Spec.RolloutOnSyncChange {
		errs = append(errs, field.Forbidden(spec.Child("rolloutOnSyncChange"), "rolloutOnSyncChange is only allowed when distributed is true: there is nothing to sync"))
	}
	if cs.Spec.DisruptionBudget != nil {
		errs = append(errs, field.Forbidden(spec.Child("disruptionBudget"), "disruptionBudget is only allowed when distributed is true: a non-distributed herd renders no PodDisruptionBudget"))
	}
	if cs.Spec.MemberReport != "" {
		errs = append(errs, field.Forbidden(spec.Child("memberReport"), "memberReport is only allowed when distributed is true: a non-distributed herd has no FailoverGroup"))
	}
	if t := cs.Spec.Traffic; t != nil {
		if t.GSLB != nil {
			errs = append(errs, field.Forbidden(spec.Child("traffic", "gslb"), "traffic.gslb is only allowed when distributed is true"))
		}
		if t.Network != nil {
			errs = append(errs, field.Forbidden(spec.Child("traffic", "network"), "traffic.network is only allowed when distributed is true"))
		}
		if t.Signal {
			errs = append(errs, field.Forbidden(spec.Child("traffic", "signal"), "traffic.signal is only allowed when distributed is true"))
		}
	}
	return errs
}

func validateDistributed(cs *api.CattleSet, refs resolvedRefs, spec *field.Path) field.ErrorList {
	var errs field.ErrorList

	// distributed:true requires podPlacementPolicy with a clusterSpreadConstraint.
	if cs.Spec.PodPlacementPolicy == nil {
		errs = append(errs, field.Required(spec.Child("podPlacementPolicy"), "distributed CattleSet requires a podPlacementPolicy with a clusterSpreadConstraint"))
	} else if refs.pp != nil && refs.pp.Spec.ClusterSpreadConstraint == nil {
		errs = append(errs, field.Invalid(spec.Child("podPlacementPolicy"), cs.Spec.PodPlacementPolicy.Name,
			"the referenced PlacementPolicy has no clusterSpreadConstraint (required for a distributed CattleSet)"))
	}

	if cs.OwnerReportsMember() && metav1.GetControllerOf(cs) == nil {
		errs = append(errs, field.Invalid(spec.Child("memberReport"), cs.Spec.MemberReport,
			"Owner needs a controller owner reference: the owner reports the herd in its FailoverGroup"))
	}

	mode := effectiveMode(cs)
	members := memberSet(refs.pp)
	clusters := clusterSet(refs.pp)

	// Posture-specific PlacementPolicy requirements (only when resolvable).
	if refs.pp != nil && refs.pp.Spec.ClusterSpreadConstraint != nil {
		csc := refs.pp.Spec.ClusterSpreadConstraint
		group := failoverGroupRefOf(refs.pp)
		switch mode {
		case api.CattleModeActivePassive:
			if csc.FailoverPolicy == nil {
				errs = append(errs, field.Invalid(spec.Child("topology", "mode"), mode,
					"ActivePassive requires the referenced PlacementPolicy to carry a failoverPolicy (a FailoverGroup to follow)"))
			}
		case api.CattleModeActiveActive:
			if len(members) < 2 {
				errs = append(errs, field.Invalid(spec.Child("topology", "mode"), mode,
					"ActiveActive requires at least two Member clusters in the referenced PlacementPolicy"))
			}
		}
		// Anything that is not an explicit ActiveActive follows a FailoverGroup: it is
		// the only source of the herd's Lease and of its ordering.
		if mode != api.CattleModeActiveActive && group == "" {
			errs = append(errs, field.Required(spec.Child("podPlacementPolicy"),
				"the referenced PlacementPolicy needs failoverPolicy.failoverGroupRef: a herd that follows a data tier must be a member of a FailoverGroup that dependsOn it (set topology.mode to ActiveActive for a herd with no data dependency)"))
		}
	}

	// An explicit ActiveActive cannot sit over a database whose standby DC has no
	// writable endpoint: the application reaches the database only through its local
	// Service. Only checkable when the dependencies resolve; otherwise the
	// controller reports it and fails closed.
	if mode == api.CattleModeActiveActive {
		for _, m := range refs.depMembers {
			if c := gate.CampFor(m.APIGroup, m.Kind); c != gate.CampLeaderlessGeoNative {
				errs = append(errs, field.Invalid(spec.Child("topology", "mode"), mode,
					fmt.Sprintf("ActiveActive over a %s dependency (%s %s/%s) is not supported: the application reaches the database only through its local Service, which has no endpoints in a standby DC; use Auto or ActivePassive", c, m.Kind, m.Namespace, m.Name)))
				break
			}
		}
	}

	// distribution may name only Member clusters present in the distributionRules.
	if cs.Spec.Topology != nil {
		for i, share := range cs.Spec.Topology.Distribution {
			p := spec.Child("topology", "distribution").Index(i).Child("clusterName")
			if refs.pp == nil {
				continue
			}
			if !clusters[share.ClusterName] {
				errs = append(errs, field.Invalid(p, share.ClusterName, "not a cluster in the referenced PlacementPolicy's distributionRules"))
			} else if !members[share.ClusterName] {
				errs = append(errs, field.Invalid(p, share.ClusterName, "distribution may weight only Member clusters"))
			}
		}
	}

	// sitePatches may name only clusters in the distributionRules, and may not
	// touch replicas, selector, the selector labels, or the admission gate.
	for i, sp := range cs.Spec.SitePatches {
		p := spec.Child("sitePatches").Index(i)
		if refs.pp != nil && !clusters[sp.ClusterName] {
			errs = append(errs, field.Invalid(p.Child("clusterName"), sp.ClusterName, "not a cluster in the referenced PlacementPolicy's distributionRules"))
		}
		errs = append(errs, validateSitePatchScope(cs, sp, p.Child("patch"))...)
	}
	return errs
}

// WarnCattleSet returns the advisories that should not block an object: it may be
// applied before what it refers to exists, and some users deliver pod
// dependencies by GitOps.
func WarnCattleSet(cs *api.CattleSet, refs resolvedRefs, arbiterHub bool) []string {
	var warns []string
	if !cs.Spec.Distributed {
		if arbiterHub {
			warns = append(warns, "this cluster is an Arbiter DC and runs no workloads; a non-distributed CattleSet created here runs nowhere else. Set distributed: true, or create it on a Member cluster")
		}
		return warns
	}
	if refs.pp != nil && failoverGroupRefOf(refs.pp) != "" && refs.group == nil {
		warns = append(warns, fmt.Sprintf("FailoverGroup %q does not exist yet: the Service stays closed (unadmitted) until it does and its dependencies have reported", failoverGroupRefOf(refs.pp)))
	}
	if t := cs.Spec.Topology; t != nil && t.StandbyCanary {
		switch {
		case t.Mode == api.CattleModeActiveActive:
			warns = append(warns, "topology.standbyCanary applies to ActivePassive only: every site of an ActiveActive herd serves, so there is no standby to prove a template in")
		case t.StandbyReplicas != nil && *t.StandbyReplicas != 0:
			warns = append(warns, "topology.standbyCanary has no effect unless standbyReplicas is 0: a standby with pods already proves the new template before the serving site takes it")
		}
	}
	warns = append(warns, warnNetwork(cs)...)
	listed := map[string]bool{}
	for _, r := range cs.Spec.SyncResources {
		listed[r.Kind+"/"+r.Name] = true
	}
	for _, ref := range podReferences(cs) {
		if !listed[ref] {
			warns = append(warns, ref+" is referenced by the pod template but not listed in syncResources: it must already exist on every Member cluster, or the pods will not start there")
		}
	}
	return warns
}

// podReferences lists the ConfigMaps, Secrets and ServiceAccounts the pod
// template refers to by name, as "Kind/name".
func podReferences(cs *api.CattleSet) []string {
	pod := cs.Spec.Template.Spec
	set := map[string]bool{}
	add := func(kind, name string) {
		if name != "" {
			set[kind+"/"+name] = true
		}
	}
	if pod.ServiceAccountName != "" && pod.ServiceAccountName != "default" {
		add("ServiceAccount", pod.ServiceAccountName)
	}
	for _, s := range pod.ImagePullSecrets {
		add("Secret", s.Name)
	}
	for _, v := range pod.Volumes {
		switch {
		case v.ConfigMap != nil:
			add("ConfigMap", v.ConfigMap.Name)
		case v.Secret != nil:
			add("Secret", v.Secret.SecretName)
		case v.Projected != nil:
			for _, src := range v.Projected.Sources {
				if src.ConfigMap != nil {
					add("ConfigMap", src.ConfigMap.Name)
				}
				if src.Secret != nil {
					add("Secret", src.Secret.Name)
				}
			}
		}
	}
	containers := append(append([]core.Container{}, pod.InitContainers...), pod.Containers...)
	for _, c := range containers {
		for _, e := range c.EnvFrom {
			if e.ConfigMapRef != nil {
				add("ConfigMap", e.ConfigMapRef.Name)
			}
			if e.SecretRef != nil {
				add("Secret", e.SecretRef.Name)
			}
		}
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				continue
			}
			if e.ValueFrom.ConfigMapKeyRef != nil {
				add("ConfigMap", e.ValueFrom.ConfigMapKeyRef.Name)
			}
			if e.ValueFrom.SecretKeyRef != nil {
				add("Secret", e.ValueFrom.SecretKeyRef.Name)
			}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && strings.Compare(s[j-1], s[j]) > 0; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

// validateSitePatchScope rejects a strategic merge patch that reaches into
// replicas, selector, the labels the selector matches, or the admission gate.
func validateSitePatchScope(cs *api.CattleSet, sp api.SitePatch, p *field.Path) field.ErrorList {
	var errs field.ErrorList
	if len(sp.Patch.Raw) == 0 {
		return errs
	}
	patch, ok := decodeSpecPatch(sp.Patch.Raw)
	if !ok {
		return errs // a malformed patch is caught by the strategic merge at render time
	}
	if _, present := patch["replicas"]; present {
		errs = append(errs, field.Forbidden(p.Child("spec", "replicas"), "a sitePatch may not touch replicas (the controller is the single writer of per-site replica counts)"))
	}
	if _, present := patch["selector"]; present {
		errs = append(errs, field.Forbidden(p.Child("spec", "selector"), "a sitePatch may not touch the selector"))
	}
	// selector labels and the admission gate live under template.metadata.labels.
	selLabels := map[string]bool{}
	if cs.Spec.Selector != nil {
		for k := range cs.Spec.Selector.MatchLabels {
			selLabels[k] = true
		}
	}
	if tmplLabels := patchedTemplateLabels(patch); tmplLabels != nil {
		for k := range tmplLabels {
			if selLabels[k] {
				errs = append(errs, field.Forbidden(p.Child("spec", "template", "metadata", "labels", k), "a sitePatch may not touch a label the selector matches"))
			}
			if k == api.AdmittedSelectorKey {
				errs = append(errs, field.Forbidden(p.Child("spec", "template", "metadata", "labels", k), "a sitePatch may not touch the admission gate label"))
			}
		}
	}
	return errs
}

// ValidateCattleSetUpdate enforces the update rules: the selector is immutable,
// and flipping distributed true to false is rejected. topology.mode is mutable:
// Auto makes the mode a policy, not an identity, and changing it never recreates
// objects (the controller re-derives it, and only a spec change may relax it).
func ValidateCattleSetUpdate(oldCS, newCS *api.CattleSet) field.ErrorList {
	var errs field.ErrorList
	spec := field.NewPath("spec")

	if !selectorEqual(oldCS.Spec.Selector, newCS.Spec.Selector) {
		errs = append(errs, field.Forbidden(spec.Child("selector"), "selector is immutable"))
	}
	if oldCS.Spec.Distributed && !newCS.Spec.Distributed {
		errs = append(errs, field.Forbidden(spec.Child("distributed"), "disabling distribution (true to false) is rejected in v1"))
	}
	return errs
}

func selectorEqual(a, b *metav1.LabelSelector) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if len(a.MatchLabels) != len(b.MatchLabels) || len(a.MatchExpressions) != len(b.MatchExpressions) {
		return false
	}
	for k, v := range a.MatchLabels {
		if b.MatchLabels[k] != v {
			return false
		}
	}
	// MatchExpressions comparison kept simple: length plus per-index key/op/values.
	for i := range a.MatchExpressions {
		ax, bx := a.MatchExpressions[i], b.MatchExpressions[i]
		if ax.Key != bx.Key || ax.Operator != bx.Operator || len(ax.Values) != len(bx.Values) {
			return false
		}
		for j := range ax.Values {
			if ax.Values[j] != bx.Values[j] {
				return false
			}
		}
	}
	return true
}

// warnNetwork says what CattleSet cannot do for a mesh: it does not own the namespaces
// of the pods' neighbours, so it can only name what must be true there.
func warnNetwork(cs *api.CattleSet) []string {
	t := cs.Spec.Traffic
	if t == nil || t.Network == nil || t.Network.Type != api.NetworkTypeIstio {
		return nil
	}
	var warns []string
	l := cs.Spec.Template.Labels
	if l["sidecar.istio.io/inject"] == "" && l["istio.io/rev"] == "" && l["istio.io/dataplane-mode"] == "" {
		warns = append(warns, "traffic.network.type Istio: the pod template carries none of sidecar.istio.io/inject, istio.io/rev or istio.io/dataplane-mode. CattleSet does not inject the sidecar (a label it added would change the template outside the rollout order), so the namespace must be injected, or the label put in spec.template")
	}
	warns = append(warns, "traffic.network.type Istio: the database must stay outside the mesh (its namespace not injected) or its host must be cluster-local in the mesh config (serviceSettings clusterLocal). CattleSet does not own that namespace and cannot check it; otherwise a standby application can write to the primary of the other Member")
	return warns
}
