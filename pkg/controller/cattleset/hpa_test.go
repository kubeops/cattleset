/*
Copyright AppsCode Inc. and Contributors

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
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestRenderHPA(t *testing.T) {
	cs := distributedHerd()
	if renderHPA(cs, SiteDesired{ClusterName: "spoke-1", Replicas: 3}) != nil {
		t.Fatal("a herd without autoscaling rendered an HPA")
	}
	cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 10}

	serving := renderHPA(cs, SiteDesired{ClusterName: "spoke-1", Replicas: 6})
	if serving == nil || *serving.Spec.MinReplicas != 6 || serving.Spec.MaxReplicas != 10 {
		t.Fatalf("serving site HPA = %+v", serving)
	}
	standby := renderHPA(cs, SiteDesired{ClusterName: "spoke-2", Replicas: 2})
	if *standby.Spec.MinReplicas != 2 {
		t.Errorf("the standby's floor is its posture count, got %d", *standby.Spec.MinReplicas)
	}
	if ref := serving.Spec.ScaleTargetRef; ref.Kind != "Deployment" || ref.Name != cs.Name || ref.APIVersion != "apps/v1" {
		t.Errorf("scaleTargetRef = %+v", ref)
	}
	if len(serving.Spec.Metrics) != 1 || serving.Spec.Metrics[0].Resource == nil ||
		serving.Spec.Metrics[0].Resource.Name != core.ResourceCPU || *serving.Spec.Metrics[0].Resource.Target.AverageUtilization != 80 {
		t.Errorf("default metric = %+v, want CPU 80%%", serving.Spec.Metrics)
	}
	if serving.Labels[api.ClusterNameLabel] != "spoke-1" {
		t.Errorf("labels = %v", serving.Labels)
	}

	// A floor above the configured ceiling is its own ceiling, never an invalid HPA.
	if low := renderHPA(&api.CattleSet{ObjectMeta: cs.ObjectMeta, Spec: api.CattleSetSpec{Autoscaling: &api.CattleAutoscaling{MaxReplicas: 3}}}, SiteDesired{ClusterName: "spoke-1", Replicas: 6}); low.Spec.MaxReplicas != 6 {
		t.Errorf("max below the floor: %d, want 6", low.Spec.MaxReplicas)
	}
	// Explicit metrics and behavior are kept, and the herd's own are not aliased.
	cs.Spec.Autoscaling.Metrics = []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: core.ResourceMemory, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: new(int32)}}}}
	if got := renderHPA(cs, SiteDesired{ClusterName: "spoke-1", Replicas: 1}); got.Spec.Metrics[0].Resource.Name != core.ResourceMemory {
		t.Errorf("explicit metrics were replaced: %+v", got.Spec.Metrics)
	}
	if renderHPA(cs, SiteDesired{ClusterName: "spoke-1", Replicas: 0}) != nil {
		t.Error("a site with no replicas got an HPA")
	}
}

// With an HPA the work agent must leave the Deployment's replicas to the
// autoscaler: ignoreFields on spec.replicas, only once the Deployment exists.
func TestManifestWorkIgnoresReplicasWithAnHPA(t *testing.T) {
	cs := distributedHerd()
	cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 8}
	site := SiteDesired{ClusterName: "spoke-1", Replicas: 3}
	dep, _ := renderSiteDeployment(cs, site)

	with, err := buildManifestWork(cs, site, []client.Object{dep, renderHPA(cs, site)}, false, replicasIgnore)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, c := range with.Spec.ManifestConfigs {
		if c.ResourceIdentifier.Resource != "deployments" {
			continue
		}
		u := c.UpdateStrategy
		found = u != nil && u.Type == "ServerSideApply" && u.ServerSideApply != nil && u.ServerSideApply.Force && len(u.ServerSideApply.IgnoreFields) == 1 &&
			u.ServerSideApply.IgnoreFields[0].Condition == "OnSpokePresent" && u.ServerSideApply.IgnoreFields[0].JSONPaths[0] == "$.spec.replicas"
	}
	if !found {
		t.Fatalf("the Deployment does not ignore replicas: %+v", with.Spec.ManifestConfigs)
	}

	without, _ := buildManifestWork(cs, site, []client.Object{dep}, false, replicasIgnore)
	for _, c := range without.Spec.ManifestConfigs {
		if c.UpdateStrategy != nil {
			t.Errorf("replicas are ignored although there is no HPA: %+v", c.UpdateStrategy)
		}
	}
}

// A failover moves the floors: the new serving site's HPA minimum rises, and the
// Deployment replicas are no longer the controller's to set after creation.
func TestReconcileRendersHPAsAndMovesTheFloor(t *testing.T) {
	h := steady(t)
	cs := h.cs()
	cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 12}
	cs.Spec.Topology.StandbyReplicas = ptrInt32(2)
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
	h.siteUp("spoke-2", siteState{available: 2, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second)})
	h.reconcile()

	floor := func(site string) int32 {
		t.Helper()
		for _, u := range manifestsOf(t, h.mw(site, manifestWorkName(h.cs()))) {
			if u.GetKind() != "HorizontalPodAutoscaler" {
				continue
			}
			hpa := &autoscalingv2.HorizontalPodAutoscaler{}
			if err := runtimeConvert(u.Object, hpa); err != nil {
				t.Fatal(err)
			}
			return *hpa.Spec.MinReplicas
		}
		t.Fatalf("%s: no HPA in the ManifestWork", site)
		return 0
	}
	if a, b := floor("spoke-1"), floor("spoke-2"); a != 6 || b != 2 {
		t.Fatalf("floors serving/standby = %d/%d, want 6/2", a, b)
	}

	h.now = h.now.Add(time.Minute)
	h.leaseHeld("primary-dc-orders-app", "spoke-2")
	h.leaseHeld("primary-dc-pg-docs", "spoke-2")
	h.setDepActive("spoke-2")
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second)})
	h.siteUp("spoke-2", siteState{available: 2, admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
	h.reconcile()
	// The new serving site's floor rises at once; the old one keeps its capacity
	// until the new one is ready (surge), then drops to the standby count.
	if a, b := floor("spoke-1"), floor("spoke-2"); b != 6 || a != 6 {
		t.Fatalf("right after the failover the floors old/new = %d/%d, want 6/6", a, b)
	}
	h.now = h.now.Add(10 * time.Second)
	g := h.group("orders-app")
	g.Status.Phase, g.Status.ActiveDC = petsetapi.FailoverGroupPhaseSteady, "spoke-2"
	if err := h.c.Status().Update(ctx, g); err != nil {
		t.Fatal(err)
	}
	h.siteUp("spoke-2", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
	h.reconcile()
	if a, b := floor("spoke-1"), floor("spoke-2"); b != 6 || a != 2 {
		t.Fatalf("once the new site is ready the floors old/new = %d/%d, want 2/6", a, b)
	}
}

func ptrInt32(v int32) *int32 { return &v }

func runtimeConvert(in map[string]any, out any) error {
	return runtime.DefaultUnstructuredConverter.FromUnstructured(in, out)
}
