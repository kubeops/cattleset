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
	"strings"

	api "kubeops.dev/cattleset/apis/apps/v1"

	apps "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/utils/ptr"
	apiworkv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Names of the ManifestWork status feedback values. The first three come from the
// Deployment, the last two are the gate agent's scalar annotations on the Service.
const (
	feedbackReady     = "readyReplicas"
	feedbackUpdated   = "updatedReplicas"
	feedbackAvailable = "availableReplicas"
	feedbackAdmission = "admission"
	feedbackHeartbeat = "admissionObservedAt"

	feedbackReplicas           = "replicas"
	feedbackObservedGeneration = "observedGeneration"
	feedbackGeneration         = "generation"
	feedbackSpokeRevision      = "revision"
	// feedbackProgressing is the reason of the spoke Deployment's Progressing
	// condition, so a rollout that outlived progressDeadlineSeconds is visible.
	feedbackProgressing = "progressingReason"
	// feedbackSpecReplicas, feedbackUID and feedbackReplicasClaim are what the
	// replicas ownership move reads back (replicas_claim.go): the live count, the
	// Deployment instance, and whether the claim manager's server-side-apply entry
	// exists in its managedFields. A JSONPath filter takes one condition, hence the
	// manager name and nothing else.
	feedbackSpecReplicas  = "specReplicas"
	feedbackUID           = "uid"
	feedbackReplicasClaim = "replicasClaim"
)

// manifestWorkName is the per-CattleSet, per-cluster ManifestWork name. Its
// namespace is the OCM managed-cluster name (the site).
func manifestWorkName(cs *api.CattleSet) string {
	return fmt.Sprintf("cattleset-%s-%s", cs.Namespace, cs.Name)
}

// renderSiteDeployment renders the Deployment for one Member site: the spec core
// with the site's replica count, then the site's strategic-merge sitePatch (its
// scope already validated by the webhook).
func renderSiteDeployment(cs *api.CattleSet, site SiteDesired) (*apps.Deployment, error) {
	dep := renderDeployment(cs)
	dep.Labels = renderedLabels(cs, &site.ClusterName)
	dep.Labels[api.RevisionLabel] = siteRevision(cs, site.ClusterName)
	replicas := site.Replicas
	dep.Spec.Replicas = &replicas

	patch := sitePatchFor(cs, site.ClusterName)
	if len(patch) == 0 {
		return dep, nil
	}
	merged, err := applyStrategicMerge(dep, patch)
	if err != nil {
		return nil, fmt.Errorf("applying sitePatch for %s: %w", site.ClusterName, err)
	}
	// The site replica count is the controller's, never the patch's (the webhook
	// forbids a patch touching replicas, but re-assert to be safe).
	merged.Spec.Replicas = &replicas
	return merged, nil
}

func sitePatchFor(cs *api.CattleSet, cluster string) []byte {
	for _, sp := range cs.Spec.SitePatches {
		if sp.ClusterName == cluster {
			return sp.Patch.Raw
		}
	}
	return nil
}

func applyStrategicMerge(dep *apps.Deployment, patch []byte) (*apps.Deployment, error) {
	orig, err := json.Marshal(dep)
	if err != nil {
		return nil, err
	}
	merged, err := strategicpatch.StrategicMergePatch(orig, patch, apps.Deployment{})
	if err != nil {
		return nil, err
	}
	out := &apps.Deployment{}
	if err := json.Unmarshal(merged, out); err != nil {
		return nil, err
	}
	return out, nil
}

// renderHPA renders a site's HorizontalPodAutoscaler. The floor is the site's
// posture replica count and moves with it on a failover, so the new serving site
// scales up to its share without the controller writing Deployment replicas.
func renderHPA(cs *api.CattleSet, site SiteDesired) *autoscalingv2.HorizontalPodAutoscaler {
	a := cs.Spec.Autoscaling
	if a == nil || site.Replicas == 0 {
		return nil
	}
	floor := site.Replicas
	ceiling := a.MaxReplicas
	if ceiling < floor {
		ceiling = floor
	}
	metrics := a.Metrics
	if len(metrics) == 0 {
		metrics = []autoscalingv2.MetricSpec{{
			Type: autoscalingv2.ResourceMetricSourceType,
			Resource: &autoscalingv2.ResourceMetricSource{
				Name:   core.ResourceCPU,
				Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr.To[int32](80)},
			},
		}}
	}
	return &autoscalingv2.HorizontalPodAutoscaler{
		TypeMeta:   metav1.TypeMeta{APIVersion: "autoscaling/v2", Kind: "HorizontalPodAutoscaler"},
		ObjectMeta: metav1.ObjectMeta{Name: cs.Name, Namespace: cs.Namespace, Labels: renderedLabels(cs, &site.ClusterName)},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: cs.Name},
			MinReplicas:    &floor,
			MaxReplicas:    ceiling,
			Metrics:        metrics,
			Behavior:       a.Behavior.DeepCopy(),
		},
	}
}

// zeroIntOrPercent reports whether a rollout bound is zero (0 or "0%").
func zeroIntOrPercent(v intstr.IntOrString) bool {
	if v.Type == intstr.Int {
		return v.IntVal == 0
	}
	return strings.TrimSuffix(v.StrVal, "%") == "0"
}

// renderPDB renders a per-site PodDisruptionBudget from the site's desired count
// and the strategy's maxUnavailable, so availability math is bounded per site.
// A strategy maxUnavailable of zero (maxSurge only, a common production setting
// that never lowers capacity while rolling) is not copied: a budget that allows
// no disruption would block every node drain on the site for good, so the
// default budget then allows one.
func renderPDB(cs *api.CattleSet, site SiteDesired) *policyv1.PodDisruptionBudget {
	if site.Replicas == 0 {
		return nil
	}
	spec := policyv1.PodDisruptionBudgetSpec{Selector: cs.Spec.Selector}
	switch b := cs.Spec.DisruptionBudget; {
	case b != nil && b.Disabled:
		return nil
	case b != nil && b.MinAvailable != nil:
		v := *b.MinAvailable
		spec.MinAvailable = &v
	case b != nil && b.MaxUnavailable != nil:
		v := *b.MaxUnavailable
		spec.MaxUnavailable = &v
	default:
		maxUnavailable := intstr.FromInt32(1)
		if ru := cs.Spec.Strategy.RollingUpdate; ru != nil && ru.MaxUnavailable != nil && !zeroIntOrPercent(*ru.MaxUnavailable) {
			maxUnavailable = *ru.MaxUnavailable
		}
		spec.MaxUnavailable = &maxUnavailable
	}
	return &policyv1.PodDisruptionBudget{
		TypeMeta: metav1.TypeMeta{APIVersion: "policy/v1", Kind: "PodDisruptionBudget"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cs.Name,
			Namespace: cs.Namespace,
			Labels:    renderedLabels(cs, &site.ClusterName),
		},
		Spec: spec,
	}
}

// buildManifestWork packs one site's rendered objects into a ManifestWork,
// wiring the Deployment's status feedback and, for a gated Service, the
// ServerSideApply + ignoreFields on spec.selector so the OCM work agent never
// reverts the spoke gate agent's admission flip (design Section 6).
//
// phase says how the site's Deployment is applied, see replicasPhase. It exists
// because the replicas ignore rule is unsafe in three situations, reproduced on a
// real OCM work agent (v1.4.0, which strips an ignored field from the applied
// payload on every update):
//
//   - The Deployment sits at zero (a pilot-light standby that is being promoted).
//     OnSpokePresent ignores the hub's new count, so the site stays at zero, and
//     Kubernetes disables an HPA whose target has no replicas: the site never
//     scales up. While the site has no pods (replicasPlain) the Deployment keeps
//     the plain Update strategy, which writes the count; the rule starts once
//     pods exist.
//   - The Deployment was created by a server-side apply that carried replicas.
//     The work agent's apply then owns the field, and the next apply without it
//     (any template or label change) removes the field, so the API server defaults
//     it to 1 and the site drops to one pod until the HPA climbs back. The Update
//     strategy creates the Deployment instead, so the field belongs to an Update
//     entry that a later server-side apply never removes.
//   - A Deployment that an older controller created that way, and that no HPA has
//     written the scale of yet, is still in that state. replicasClaim moves the
//     field to a second server-side-apply manager once, keeping the live count
//     (replicas_claim.go).
func buildManifestWork(cs *api.CattleSet, site SiteDesired, objs []client.Object, gated bool, phase replicasPhase) (*apiworkv1.ManifestWork, error) {
	manifests := make([]apiworkv1.Manifest, 0, len(objs))
	var configs []apiworkv1.ManifestConfigOption
	autoscaled := false
	for _, obj := range objs {
		if _, ok := obj.(*autoscalingv2.HorizontalPodAutoscaler); ok {
			autoscaled = phase != replicasPlain
		}
	}

	for _, obj := range objs {
		u, err := toUnstructured(obj)
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, apiworkv1.Manifest{
			RawExtension: runtime.RawExtension{Object: u},
		})

		switch typed := obj.(type) {
		case *apps.Deployment:
			cfg := deploymentFeedbackConfig(typed)
			switch {
			case autoscaled && phase == replicasClaim:
				cfg.UpdateStrategy = claimUpdateStrategy()
			case autoscaled:
				// The autoscaler owns the Deployment's replicas once it exists: the
				// work agent must not put the hub's count back on every resync.
				cfg.UpdateStrategy = &apiworkv1.UpdateStrategy{
					Type: apiworkv1.UpdateStrategyTypeServerSideApply,
					ServerSideApply: &apiworkv1.ServerSideApplyConfig{
						// Force: turning autoscaling on or off switches the Deployment between
						// a plain update and a server-side apply, both as the work agent. The
						// second applier then conflicts with the first's ownership of fields
						// that changed in between (the revision label), and without Force the
						// apply fails and the rollout never reaches the site.
						Force: true,
						IgnoreFields: []apiworkv1.IgnoreField{{
							Condition: apiworkv1.IgnoreFieldsConditionOnSpokePresent,
							JSONPaths: []string{"$.spec.replicas"},
						}},
					},
				}
			}
			configs = append(configs, cfg)
		case *core.Service:
			if _, hasTerm := typed.Spec.Selector[api.AdmittedSelectorKey]; gated && hasTerm {
				configs = append(configs, gatedServiceConfig(typed))
			}
		}
	}

	labels := renderedLabels(cs, &site.ClusterName)
	labels[api.ManifestWorkClusterNameLabel] = site.ClusterName

	return &apiworkv1.ManifestWork{
		TypeMeta: metav1.TypeMeta{APIVersion: "work.open-cluster-management.io/v1", Kind: "ManifestWork"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      manifestWorkName(cs),
			Namespace: site.ClusterName,
			Labels:    labels,
		},
		Spec: apiworkv1.ManifestWorkSpec{
			Workload:        apiworkv1.ManifestsTemplate{Manifests: manifests},
			ManifestConfigs: configs,
		},
	}, nil
}

// mapKeyPath is the client-go jsonpath of one key of a string map, such as an
// annotation or a label: the key's dots are escaped so they are not read as
// path separators.
func mapKeyPath(mapPath, key string) string {
	return mapPath + "." + strings.ReplaceAll(key, ".", `\.`)
}

// deploymentFeedbackConfig projects the rendered Deployment's rollout aggregates
// back to the hub via FeedbackRules, together with what the spoke really runs:
// the revision label and the generation, so a rollout is judged by the spoke's
// Deployment and not by what the hub last wrote.
func deploymentFeedbackConfig(dep *apps.Deployment) apiworkv1.ManifestConfigOption {
	return apiworkv1.ManifestConfigOption{
		ResourceIdentifier: apiworkv1.ResourceIdentifier{
			Group:     "apps",
			Resource:  "deployments",
			Name:      dep.Name,
			Namespace: dep.Namespace,
		},
		FeedbackRules: []apiworkv1.FeedbackRule{{
			Type: apiworkv1.JSONPathsType,
			JsonPaths: []apiworkv1.JsonPath{
				{Name: feedbackReady, Path: ".status.readyReplicas"},
				{Name: feedbackUpdated, Path: ".status.updatedReplicas"},
				{Name: feedbackAvailable, Path: ".status.availableReplicas"},
				{Name: feedbackReplicas, Path: ".status.replicas"},
				{Name: feedbackObservedGeneration, Path: ".status.observedGeneration"},
				{Name: feedbackGeneration, Path: ".metadata.generation"},
				{Name: feedbackSpokeRevision, Path: mapKeyPath(".metadata.labels", api.RevisionLabel)},
				{Name: feedbackProgressing, Path: `.status.conditions[?(@.type=="Progressing")].reason`},
				{Name: feedbackSpecReplicas, Path: ".spec.replicas"},
				{Name: feedbackUID, Path: ".metadata.uid"},
				{Name: feedbackReplicasClaim, Path: `.metadata.managedFields[?(@.manager=="` + api.ReplicasClaimManager + `")].operation`},
			},
		}},
	}
}

// gatedServiceConfig makes the spoke gate agent the single writer of a gated
// Service's selector after creation: ServerSideApply with ignoreFields on
// spec.selector, so a work-agent resync never reverts an admitted flip.
func gatedServiceConfig(svc *core.Service) apiworkv1.ManifestConfigOption {
	return apiworkv1.ManifestConfigOption{
		ResourceIdentifier: apiworkv1.ResourceIdentifier{
			Group:     "",
			Resource:  "services",
			Name:      svc.Name,
			Namespace: svc.Namespace,
		},
		// The agent's admission and heartbeat annotations are scalars, so a JSONPath
		// feedback rule can project them back to the hub (the selector, a map,
		// cannot be). The OCM work agent evaluates the path against the whole
		// object with client-go jsonpath, which does not resolve the bracketed
		// ['key'] form for a map key: the dots of the key must be escaped instead.
		FeedbackRules: []apiworkv1.FeedbackRule{{
			Type: apiworkv1.JSONPathsType,
			JsonPaths: []apiworkv1.JsonPath{
				{Name: feedbackAdmission, Path: mapKeyPath(".metadata.annotations", api.AdmissionAnnotation)},
				{Name: feedbackHeartbeat, Path: mapKeyPath(".metadata.annotations", api.AdmissionHeartbeatAnnotation)},
			},
		}},
		UpdateStrategy: &apiworkv1.UpdateStrategy{
			Type: apiworkv1.UpdateStrategyTypeServerSideApply,
			ServerSideApply: &apiworkv1.ServerSideApplyConfig{
				IgnoreFields: []apiworkv1.IgnoreField{{
					Condition: apiworkv1.IgnoreFieldsConditionOnSpokePresent,
					JSONPaths: []string{"$.spec.selector"},
				}},
			},
		},
	}
}

// deploymentFromManifestWork extracts the rendered Deployment currently carried
// by a site's ManifestWork, used to read the site's live revision and to hold
// the old pod template when a rollout is sequencing.
func deploymentFromManifestWork(mw *apiworkv1.ManifestWork) (*apps.Deployment, bool) {
	for _, m := range mw.Spec.Workload.Manifests {
		u := &unstructured.Unstructured{}
		var raw []byte
		if m.Raw != nil {
			raw = m.Raw
		} else if m.Object != nil {
			b, err := json.Marshal(m.Object)
			if err != nil {
				continue
			}
			raw = b
		} else {
			continue
		}
		if err := u.UnmarshalJSON(raw); err != nil {
			continue
		}
		if u.GetKind() != "Deployment" {
			continue
		}
		dep := &apps.Deployment{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, dep); err != nil {
			return nil, false
		}
		return dep, true
	}
	return nil, false
}

func toUnstructured(obj client.Object) (*unstructured.Unstructured, error) {
	obj.SetOwnerReferences(nil)
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: m}, nil
}

// rawOf wraps an unstructured object as the raw extension of a manifest.
func rawOf(u *unstructured.Unstructured) runtime.RawExtension {
	return runtime.RawExtension{Object: u}
}

// usesClaimManager reports whether the site's ManifestWork applies its Deployment
// as the claim manager.
func usesClaimManager(mw *apiworkv1.ManifestWork) bool {
	for _, c := range mw.Spec.ManifestConfigs {
		if c.ResourceIdentifier.Resource != "deployments" || c.UpdateStrategy == nil || c.UpdateStrategy.ServerSideApply == nil {
			continue
		}
		return c.UpdateStrategy.ServerSideApply.FieldManager == api.ReplicasClaimManager
	}
	return false
}
