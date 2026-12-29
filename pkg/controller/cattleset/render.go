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
	"kubeops.dev/cattleset/pkg/controller/gate"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// renderDeployment renders the local Deployment for a non-distributed CattleSet
// (and the base object each Member site's ManifestWork carries in distributed
// mode). The spec core is a literal field copy from the CattleSet, the mirror
// making it byte-identical to the input: adopting an existing same-spec
// Deployment by name produces no server-side-apply diff and restarts no pods.
func renderDeployment(cs *api.CattleSet) *apps.Deployment {
	return &apps.Deployment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cs.Name,
			Namespace: cs.Namespace,
			Labels:    renderedLabels(cs, nil),
		},
		Spec: cs.DeploymentSpecCore(),
	}
}

// renderService renders the herd's Service. A non-nil gate makes the Service
// start unadmitted: the controller-owned admission term is added to the selector
// so no pod matches and the Service selects no endpoints, and the gate spec is
// stored in the annotation the spoke gate agent reads. The agent is then the
// selector's only writer. A nil gate renders an ordinary Service.
func renderService(cs *api.CattleSet, spec *gate.GateSpec) (*core.Service, error) {
	if !cs.HasTraffic() {
		return nil, nil
	}
	selector := map[string]string{}
	if cs.Spec.Selector != nil {
		for k, v := range cs.Spec.Selector.MatchLabels {
			selector[k] = v
		}
	}
	var annotations map[string]string
	if spec != nil {
		// The gate agent restores any key of the herd's own selector that a later apply
		// removed (see GateSpec.Selector).
		withSelector := *spec
		withSelector.Selector = make(map[string]string, len(selector))
		for k, v := range selector {
			withSelector.Selector[k] = v
		}
		selector[api.AdmittedSelectorKey] = api.AdmittedSelectorValue
		raw, err := withSelector.Encode()
		if err != nil {
			return nil, err
		}
		annotations = map[string]string{api.GateAnnotation: raw}
	}
	ports := make([]core.ServicePort, len(cs.Spec.Traffic.Ports))
	for i := range cs.Spec.Traffic.Ports {
		cs.Spec.Traffic.Ports[i].DeepCopyInto(&ports[i])
	}
	labels := renderedLabels(cs, nil)
	svcSpec := core.ServiceSpec{Selector: selector, Ports: ports}
	if t := cs.Spec.Traffic.Service; t != nil {
		// The user's keys first: the controller's labels and annotations, which
		// the webhook keeps out of the template, are written over them.
		for k, v := range t.Labels {
			if _, taken := labels[k]; !taken {
				labels[k] = v
			}
		}
		if len(t.Annotations) > 0 {
			merged := map[string]string{}
			for k, v := range t.Annotations {
				merged[k] = v
			}
			for k, v := range annotations {
				merged[k] = v
			}
			annotations = merged
		}
		svcSpec.Type = t.Type
		svcSpec.SessionAffinity = t.SessionAffinity
		svcSpec.ExternalTrafficPolicy = t.ExternalTrafficPolicy
		svcSpec.LoadBalancerClass = t.LoadBalancerClass
	}
	annotations = applyAnycast(cs, &svcSpec, annotations)
	return &core.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        cs.Spec.Traffic.ServiceName,
			Namespace:   cs.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: svcSpec,
	}, nil
}

// renderedLabels stamps the CattleSet identity labels onto a rendered object,
// optionally recording the target cluster (distributed mode).
func renderedLabels(cs *api.CattleSet, cluster *string) map[string]string {
	out := map[string]string{
		api.CattleSetNameLabel:      cs.Name,
		api.CattleSetNamespaceLabel: cs.Namespace,
	}
	if cluster != nil {
		out[api.ClusterNameLabel] = *cluster
	}
	return out
}

// Annotations of the BGP providers that pin a LoadBalancer Service to one address.
const (
	metallbIPsAnnotation  = "metallb.io/loadBalancerIPs"
	metallbPoolAnnotation = "metallb.io/address-pool"
	ciliumIPsAnnotation   = "lbipam.cilium.io/ips"
)

// applyAnycast shapes the Service of a herd with traffic.network.type Anycast: a
// LoadBalancer holding the shared address, with externalTrafficPolicy Local unless the
// user chose otherwise. Local is the safe default, measured on both providers: Cilium
// advertises a Cluster-policy address from every node whether or not the Service has an
// endpoint, so a closed site still attracts traffic and drops it; with Local it
// advertises only from a node that holds a local endpoint, and a closed site has none.
// MetalLB withdraws the address in both policies, but Local also keeps the client
// address. The webhook rejects Cluster for Cilium. Nothing else changes for a herd
// without the Anycast network.
func applyAnycast(cs *api.CattleSet, spec *core.ServiceSpec, annotations map[string]string) map[string]string {
	n := cs.Spec.Traffic.Network
	if n == nil || n.Type != api.NetworkTypeAnycast || n.Anycast == nil {
		return annotations
	}
	a := n.Anycast
	spec.Type = core.ServiceTypeLoadBalancer
	if spec.ExternalTrafficPolicy == "" {
		spec.ExternalTrafficPolicy = core.ServiceExternalTrafficPolicyLocal
	}
	out := map[string]string{}
	for k, v := range annotations {
		out[k] = v
	}
	switch a.Provider {
	case api.AnycastProviderMetalLB:
		out[metallbIPsAnnotation] = a.VIP
		if a.Pool != "" {
			out[metallbPoolAnnotation] = a.Pool
		}
	case api.AnycastProviderCilium:
		out[ciliumIPsAnnotation] = a.VIP
	}
	return out
}
