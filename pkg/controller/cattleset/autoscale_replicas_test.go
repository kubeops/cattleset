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

	apps "k8s.io/api/apps/v1"
	apiworkv1 "open-cluster-management.io/api/work/v1"
)

// replicasIgnored reports whether the site's ManifestWork tells the work agent
// to leave the Deployment's spec.replicas alone (the autoscaler's field).
func replicasIgnored(t *testing.T, mw *apiworkv1.ManifestWork) bool {
	t.Helper()
	for _, c := range mw.Spec.ManifestConfigs {
		if c.ResourceIdentifier.Resource != "deployments" || c.UpdateStrategy == nil || c.UpdateStrategy.ServerSideApply == nil {
			continue
		}
		for _, f := range c.UpdateStrategy.ServerSideApply.IgnoreFields {
			for _, p := range f.JSONPaths {
				if p == "$.spec.replicas" {
					return true
				}
			}
		}
	}
	return false
}

func hasHPA(t *testing.T, mw *apiworkv1.ManifestWork) bool {
	t.Helper()
	for _, u := range manifestsOf(t, mw) {
		if u.GetKind() == "HorizontalPodAutoscaler" {
			return true
		}
	}
	return false
}

func siteReplicas(t *testing.T, mw *apiworkv1.ManifestWork) int32 {
	t.Helper()
	var dep *apps.Deployment
	dep, ok := deploymentFromManifestWork(mw)
	if !ok {
		t.Fatal("no Deployment in the ManifestWork")
	}
	return *dep.Spec.Replicas
}

// pilotLightHerd is a herd with a pilot-light standby and per-site autoscaling.
func pilotLightHerd(t *testing.T) *harness {
	h := newHarness(t, "spoke-1", "spoke-1")
	cs := h.cs()
	cs.Spec.Topology.StandbyReplicas = ptrInt32(0)
	cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 12}
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.leaseHeld("primary-dc-orders-app", "spoke-1")
	h.leaseHeld("primary-dc-pg-docs", "spoke-1")
	h.dcHealthy("spoke-1", "spoke-2")
	h.reconcile()
	return h
}

// Gap A. A pilot-light standby sits at zero replicas and has no HPA. On
// failover the HPA appears with the site's floor, but the work agent ignores a
// Deployment's spec.replicas once it exists, so the site stayed at zero and
// Kubernetes disabled the HPA of an empty target: the site never scaled up
// (reproduced on a real OCM work agent). While a site has no pods the work must
// write the count, and the ignore rule starts only once pods exist.
func TestPilotLightPromotionWritesTheCountBeforeTheAutoscalerTakesOver(t *testing.T) {
	h := pilotLightHerd(t)
	name := manifestWorkName(h.cs())

	// Steady state: the serving site runs 6 pods, the pilot light is empty.
	h.siteUp("spoke-1", siteState{available: 6, pods: 6, admission: gate.ReasonAdmitted, beat: h.now})
	h.siteUp("spoke-2", siteState{admission: gate.ReasonNotActiveHere, beat: h.now})
	h.reconcile()
	if got := siteReplicas(t, h.mw("spoke-2", name)); got != 0 {
		t.Fatalf("the pilot light renders %d replicas, want 0", got)
	}
	if hasHPA(t, h.mw("spoke-2", name)) {
		t.Fatal("a site with no replicas must not have an HPA (it would be disabled)")
	}
	if !replicasIgnored(t, h.mw("spoke-1", name)) {
		t.Fatal("the serving site has pods and an HPA: the work agent must leave its replicas to the autoscaler")
	}

	// DC A is lost, the survivor is promoted.
	h.now = h.now.Add(2 * time.Minute)
	h.dcDead("spoke-1")
	h.leaseHeld("primary-dc-orders-app", "spoke-2")
	h.leaseHeld("primary-dc-pg-docs", "spoke-2")
	h.setDepActive("spoke-2")
	h.reconcile()
	mw := h.mw("spoke-2", name)
	if got := siteReplicas(t, mw); got != 6 {
		t.Fatalf("the promoted site renders %d replicas, want 6", got)
	}
	if !hasHPA(t, mw) {
		t.Fatal("the promoted site must get its HPA")
	}
	if replicasIgnored(t, mw) {
		t.Fatal("gap A: the work agent is told to ignore replicas while the Deployment sits at zero, so the site would never scale up")
	}

	// The pods exist now: from here the autoscaler owns the count.
	h.siteUp("spoke-2", siteState{available: 6, pods: 6, admission: gate.ReasonAdmitted, beat: h.now})
	h.reconcile()
	if !replicasIgnored(t, h.mw("spoke-2", name)) {
		t.Fatal("once the site has pods the autoscaler must own spec.replicas again")
	}
}

// Gap B. A Deployment created by a server-side apply that carried replicas is
// owned by the work agent, and the next apply, which the work agent builds
// without the ignored field, removes it: the Deployment falls to one pod
// (reproduced on a real OCM work agent). A site is therefore created, and kept
// until it has pods, on the plain Update strategy.
func TestAutoscaledSiteIsCreatedOnTheUpdateStrategy(t *testing.T) {
	h := pilotLightHerd(t)
	name := manifestWorkName(h.cs())
	if replicasIgnored(t, h.mw("spoke-1", name)) {
		t.Fatal("gap B: the first apply of an autoscaled Deployment is a server-side apply carrying replicas, which the next apply removes")
	}
	h.siteUp("spoke-1", siteState{available: 6, pods: 6, admission: gate.ReasonAdmitted, beat: h.now})
	h.reconcile()
	if !replicasIgnored(t, h.mw("spoke-1", name)) {
		t.Fatal("with pods running the autoscaler owns replicas")
	}
}

// The mirror of promotion: a site that goes back to zero loses its HPA and takes
// the count by Update, so it is never left with an HPA over an empty target.
func TestDemotionToPilotLightDropsTheHPA(t *testing.T) {
	h := pilotLightHerd(t)
	name := manifestWorkName(h.cs())
	h.siteUp("spoke-1", siteState{available: 6, pods: 6, admission: gate.ReasonAdmitted, beat: h.now})
	h.siteUp("spoke-2", siteState{admission: gate.ReasonNotActiveHere, beat: h.now})
	h.now = h.now.Add(time.Minute)
	h.dcDead("spoke-1")
	h.leaseHeld("primary-dc-orders-app", "spoke-2")
	h.leaseHeld("primary-dc-pg-docs", "spoke-2")
	h.setDepActive("spoke-2")
	h.reconcile()
	h.siteUp("spoke-2", siteState{available: 6, pods: 6, admission: gate.ReasonAdmitted, beat: h.now})
	h.reconcile()

	// Failback: DC A returns, the database moves back, the group is Steady on A.
	h.now = h.now.Add(10 * time.Minute)
	h.dcHealthy("spoke-1", "spoke-2")
	h.leaseHeld("primary-dc-orders-app", "spoke-1")
	h.leaseHeld("primary-dc-pg-docs", "spoke-1")
	h.setDepActive("spoke-1")
	g := h.group("orders-app")
	g.Status.Phase, g.Status.ActiveDC = petsetapi.FailoverGroupPhaseSteady, "spoke-1"
	if err := h.c.Status().Update(ctx, g); err != nil {
		t.Fatal(err)
	}
	h.siteUp("spoke-1", siteState{available: 6, pods: 6, admission: gate.ReasonAdmitted, beat: h.now})
	h.siteUp("spoke-2", siteState{available: 6, pods: 6, admission: gate.ReasonNotActiveHere, beat: h.now})
	h.reconcile()
	mw := h.mw("spoke-2", name)
	if got := siteReplicas(t, mw); got != 0 || hasHPA(t, mw) || replicasIgnored(t, mw) {
		t.Fatalf("the demoted site must render 0 replicas, no HPA, no ignore rule: replicas=%d hpa=%v ignored=%v", got, hasHPA(t, mw), replicasIgnored(t, mw))
	}
}
