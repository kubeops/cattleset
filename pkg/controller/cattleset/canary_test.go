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
	"strings"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// The standby canary, driven through the real reconciler. spoke-1 serves 6 pods,
// spoke-2 is a pilot-light standby at 0 with topology.standbyCanary.

const (
	servingSite = "spoke-1"
	standbySite = "spoke-2"
)

// canaryHerd builds the hub with the herd settled on revision r1: spoke-1 serving,
// spoke-2 at zero, both on the same template.
func canaryHerd(t *testing.T, mutate func(*api.CattleSet)) (*harness, string) {
	t.Helper()
	h := newHarness(t, servingSite, servingSite)
	cs := h.cs()
	cs.Spec.Topology = &api.CattleTopology{Mode: api.CattleModeActivePassive, StandbyReplicas: ptr.To[int32](0), StandbyCanary: true}
	cs.Spec.Strategy.RollingUpdate = nil
	if mutate != nil {
		mutate(cs)
	}
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.leaseHeld("primary-dc-orders-app", servingSite)
	h.leaseHeld("primary-dc-pg-docs", servingSite)
	h.dcHealthy(servingSite, standbySite)
	h.reconcile()
	r1 := siteRevision(h.cs(), servingSite)
	h.report(servingSite, r1, 6, 6)
	h.report(standbySite, r1, valueOr(h.cs().Spec.Topology.StandbyReplicas, 0), valueOr(h.cs().Spec.Topology.StandbyReplicas, 0))
	h.reconcile()
	h.reconcile()
	if want := valueOr(h.cs().Spec.Topology.StandbyReplicas, 0); h.desired(standbySite) != want {
		t.Fatalf("settled: the standby is rendered with %d replicas, want %d", h.desired(standbySite), want)
	}
	return h, r1
}

// report is what the spoke says about its Deployment: it runs revision rev with n
// pods, all available. The serving site reports Admitted, the standby not.
func (h *harness) report(site, rev string, n, available int32) {
	h.t.Helper()
	st := siteState{available: available, pods: n, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second)}
	if site == servingSite {
		st.admission = gate.ReasonAdmitted
	}
	h.siteUp(site, st)
	h.spokeDeployment(site, rev, "NewReplicaSetAvailable", n, n, available)
}

// reportStuck is a standby whose new pod cannot start: updated, not available.
func (h *harness) reportStuck(site, rev string, progressing string) {
	h.t.Helper()
	h.siteUp(site, siteState{admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second), pods: 1})
	h.spokeDeployment(site, rev, progressing, 1, 1, 0)
}

// newTemplate changes the pod template, which is a new revision.
func (h *harness) newTemplate(image string) string {
	h.t.Helper()
	cs := h.cs()
	cs.Spec.Template.Spec.Containers[0].Image = image
	cs.Generation++
	if err := h.c.Update(ctx, cs); err != nil {
		h.t.Fatal(err)
	}
	return siteRevision(h.cs(), servingSite)
}

func (h *harness) provenOf(site string) string {
	for _, s := range h.cs().Status.Sites {
		if s.ClusterName == site {
			return s.ProvenRevision
		}
	}
	return ""
}

func (h *harness) gateMode(site string) gate.GateMode {
	spec, _ := h.gateOf(site)
	return spec.Mode
}

func TestCanaryProvesTheTemplateInTheStandbyBeforeTheServingSiteTakesIt(t *testing.T) {
	h, r1 := canaryHerd(t, nil)

	r2 := h.newTemplate("harbor.local/orders/api:2")
	h.reconcile()
	// The standby runs one replica of the new template, closed; the serving site
	// has not been touched.
	if got := h.desired(standbySite); got != 1 {
		t.Fatalf("canary: the standby is rendered with %d replicas, want 1", got)
	}
	if img := siteImage(t, h, standbySite); !strings.HasSuffix(img, ":2") {
		t.Fatalf("canary: the standby carries %s, want the new template", img)
	}
	if img := siteImage(t, h, servingSite); !strings.HasSuffix(img, ":1") {
		t.Fatalf("the serving site took the template before the canary was proven: %s", img)
	}
	if m := h.gateMode(standbySite); m != gate.GateModeClosed {
		t.Fatalf("the canary's gate is %q, want Closed: it must never receive traffic", m)
	}
	if c := h.cond(api.ConditionProgressing); c == nil || c.Reason != "RollingOut" || !strings.Contains(c.Message, "canary") {
		t.Fatalf("Progressing = %+v, want RollingOut naming the canary", c)
	}
	for _, ss := range h.cs().Status.Sites {
		if ss.ClusterName == standbySite && ss.Desired != 0 {
			t.Fatalf("status desired of the standby = %d: the canary is not a posture count", ss.Desired)
		}
	}

	// The canary pod is not available yet: nothing moves.
	h.reportStuck(standbySite, r2, "ReplicaSetUpdated")
	h.reconcile()
	if img := siteImage(t, h, servingSite); !strings.HasSuffix(img, ":1") {
		t.Fatalf("the serving site moved while the canary had no available pod: %s", img)
	}
	if got := h.desired(standbySite); got != 1 {
		t.Fatalf("the canary was taken down before it was proven: %d", got)
	}

	// The pod is available. This pass records the proof and still keeps the pod.
	h.report(standbySite, r2, 1, 1)
	h.reconcile()
	if h.provenOf(standbySite) != r2 {
		t.Fatalf("proven revision = %q, want %q recorded before the canary goes down", h.provenOf(standbySite), r2)
	}
	if got := h.desired(standbySite); got != 1 {
		t.Fatalf("the canary pod was taken down in the pass that proved it (%d): the proof was not persisted yet", got)
	}
	if img := siteImage(t, h, servingSite); !strings.HasSuffix(img, ":2") {
		t.Fatalf("the serving site did not receive the proven template: %s", img)
	}

	// Next pass: the standby returns to zero, with its normal gate.
	h.reconcile()
	if got := h.desired(standbySite); got != 0 {
		t.Fatalf("after the proof the standby is rendered with %d replicas, want 0", got)
	}
	if m := h.gateMode(standbySite); m == gate.GateModeClosed {
		t.Fatalf("the standby's gate stayed Closed after the canary")
	}
	_ = r1
}

func TestCanaryStopsAtTheStandbyOnABadImageAndRecovers(t *testing.T) {
	h, _ := canaryHerd(t, nil)
	rBad := h.newTemplate("harbor.local/orders/api:bad")
	h.reconcile()
	h.reportStuck(standbySite, rBad, "ReplicaSetUpdated")
	h.reconcile()
	if c := h.cond(api.ConditionProgressing); c == nil || c.Reason != "RollingOut" {
		t.Fatalf("before the deadline Progressing = %+v", c)
	}
	h.reportStuck(standbySite, rBad, reasonProgressDeadlineExceeded)
	h.reconcile()
	c := h.cond(api.ConditionProgressing)
	if c == nil || c.Status != "False" || c.Reason != reasonProgressDeadlineExceeded || !strings.Contains(c.Message, standbySite) {
		t.Fatalf("Progressing = %+v, want False/ProgressDeadlineExceeded naming the standby", c)
	}
	for i := 0; i < 3; i++ {
		h.reconcile()
	}
	if img := siteImage(t, h, servingSite); !strings.HasSuffix(img, ":1") {
		t.Fatalf("the bad image reached the serving site: %s", img)
	}
	if got := h.desired(standbySite); got != 1 {
		t.Fatalf("the failing canary was taken down (%d): the evidence went with it", got)
	}
	if h.provenOf(standbySite) != "" && h.provenOf(standbySite) == rBad {
		t.Fatalf("a failed revision was recorded as proven")
	}

	// A fixed template: the canary continues with it, and the herd recovers.
	rFix := h.newTemplate("harbor.local/orders/api:3")
	h.reconcile()
	if img := siteImage(t, h, standbySite); !strings.HasSuffix(img, ":3") {
		t.Fatalf("the fix did not reach the standby canary: %s", img)
	}
	h.report(standbySite, rFix, 1, 1)
	h.reconcile()
	h.reconcile()
	h.reconcile()
	if img := siteImage(t, h, servingSite); !strings.HasSuffix(img, ":3") {
		t.Fatalf("the serving site did not take the fixed template: %s", img)
	}
	if got := h.desired(standbySite); got != 0 {
		t.Fatalf("the standby did not return to zero after the fix: %d", got)
	}
}

// A restart or a leader change mid-canary: a fresh Reconciler over the same hub
// state decides the same, because the state is the ManifestWork, its feedback and
// the status, never memory.
func TestCanarySurvivesAControllerRestart(t *testing.T) {
	h, _ := canaryHerd(t, nil)
	r2 := h.newTemplate("harbor.local/orders/api:2")
	h.reconcile()

	restart := func() {
		old := h.r
		h.r = &Reconciler{Client: old.Client, Reader: old.Reader, Scheme: old.Scheme, Recorder: old.Recorder, Coord: old.Coord, Now: old.Now}
	}
	restart()
	h.reportStuck(standbySite, r2, "ReplicaSetUpdated")
	h.reconcile()
	if got := h.desired(standbySite); got != 1 {
		t.Fatalf("after a restart the canary is rendered with %d replicas, want 1", got)
	}
	if img := siteImage(t, h, servingSite); !strings.HasSuffix(img, ":1") {
		t.Fatalf("a restart let the serving site take an unproven template: %s", img)
	}

	h.report(standbySite, r2, 1, 1)
	h.reconcile() // records the proof
	restart()     // dies before the next pass
	h.reconcile()
	if got := h.desired(standbySite); got != 0 {
		t.Fatalf("a restart after the proof was recorded: the standby is rendered with %d replicas, want 0", got)
	}
	if h.provenOf(standbySite) != r2 {
		t.Fatalf("the proof was lost over a restart: %q", h.provenOf(standbySite))
	}
	if img := siteImage(t, h, servingSite); !strings.HasSuffix(img, ":2") {
		t.Fatalf("serving site: %s", img)
	}
}

// If the status write of the proof is lost, the canary is run again: the pod is
// never taken down on a proof that was only in memory.
func TestCanaryIsNotTakenDownOnAProofThatWasNotPersisted(t *testing.T) {
	h, _ := canaryHerd(t, nil)
	r2 := h.newTemplate("harbor.local/orders/api:2")
	h.reconcile()
	h.report(standbySite, r2, 1, 1)
	h.reconcile()
	// The status of that pass is lost.
	cs := h.cs()
	for i := range cs.Status.Sites {
		cs.Status.Sites[i].ProvenRevision = ""
	}
	if err := h.c.Status().Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.desired(standbySite); got != 1 {
		t.Fatalf("the canary was taken down without a recorded proof: %d", got)
	}
}

func TestCanaryDoesNotHoldAFailover(t *testing.T) {
	h, _ := canaryHerd(t, nil)
	r2 := h.newTemplate("harbor.local/orders/api:2")
	h.reconcile()
	h.reportStuck(standbySite, r2, "ReplicaSetUpdated")
	h.reconcile()

	// The database and the application's Lease move to the standby mid-canary.
	h.leaseHeld("primary-dc-orders-app", standbySite)
	h.leaseHeld("primary-dc-pg-docs", standbySite)
	h.setDepActive(standbySite)
	g := h.group("orders-app")
	g.Status.ActiveDC = standbySite
	if err := h.c.Status().Update(ctx, g); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.desired(standbySite); got != 6 {
		t.Fatalf("failover during the canary: the new serving site is rendered with %d replicas, want 6 (capacity is never held)", got)
	}
	if m := h.gateMode(standbySite); m == gate.GateModeClosed {
		t.Fatalf("failover during the canary: the gate of the new serving site stayed Closed")
	}
	if spec, _ := h.gateOf(standbySite); len(spec.Tiers) == 0 {
		t.Fatalf("the new serving site lost its tiers: %+v", spec)
	}
}

func TestCanaryDoesNotHoldASwitchover(t *testing.T) {
	h, _ := canaryHerd(t, nil)
	r2 := h.newTemplate("harbor.local/orders/api:2")
	h.reconcile()
	h.reportStuck(standbySite, r2, "ReplicaSetUpdated")
	h.reconcile()

	cs := h.cs()
	if cs.Annotations == nil {
		cs.Annotations = map[string]string{}
	}
	cs.Annotations[api.AnnSwitchoverTo] = standbySite
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	// The target is scaled up for the handoff; the held rollout keeps what the
	// sites carry (the canary's template stays, nothing else moves).
	if got := h.desired(standbySite); got != 6 {
		t.Fatalf("switchover during the canary: the target is rendered with %d replicas, want 6", got)
	}
	if img := siteImage(t, h, servingSite); !strings.HasSuffix(img, ":1") {
		t.Fatalf("a switchover let the serving site take the template: %s", img)
	}
	if m := h.gateMode(standbySite); m == gate.GateModeClosed {
		t.Fatalf("switchover during the canary: the target's gate stayed Closed")
	}
}

func TestCanaryHasNoAutoscalerAndNothingIsLeftBehind(t *testing.T) {
	h, _ := canaryHerd(t, func(cs *api.CattleSet) {
		cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 12}
	})
	hasHPA := func(site string) bool {
		for _, u := range manifestsOf(t, h.mw(site, manifestWorkName(h.cs()))) {
			if u.GetKind() == "HorizontalPodAutoscaler" {
				return true
			}
		}
		return false
	}
	if !hasHPA(servingSite) || hasHPA(standbySite) {
		t.Fatalf("steady: serving HPA %v, standby HPA %v; want true, false", hasHPA(servingSite), hasHPA(standbySite))
	}
	r2 := h.newTemplate("harbor.local/orders/api:2")
	h.reconcile()
	if got := h.desired(standbySite); got != 1 {
		t.Fatalf("canary replicas = %d", got)
	}
	if hasHPA(standbySite) {
		t.Fatalf("the canary has an HPA: it would scale the canary and, at zero later, be disabled")
	}
	// The Deployment is written by the Update strategy, so the count 1 and the
	// return to 0 are the controller's.
	for _, c := range h.mw(standbySite, manifestWorkName(h.cs())).Spec.ManifestConfigs {
		if c.ResourceIdentifier.Resource == "deployments" && c.UpdateStrategy != nil {
			t.Fatalf("the canary's Deployment has strategy %+v: the count must be written plainly", c.UpdateStrategy)
		}
	}
	h.report(standbySite, r2, 1, 1)
	h.reconcile()
	h.reconcile()
	if got := h.desired(standbySite); got != 0 || hasHPA(standbySite) {
		t.Fatalf("after the canary: replicas %d, HPA %v; want 0, false", got, hasHPA(standbySite))
	}
	_ = autoscalingv2.SchemeGroupVersion
}

func TestCanaryNeverStartsWhileHeldAndKeepsRunningWhenHeld(t *testing.T) {
	h, _ := canaryHerd(t, nil)
	cs := h.cs()
	cs.Spec.Paused = true
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	r2 := h.newTemplate("harbor.local/orders/api:2")
	h.reconcile()
	if got := h.desired(standbySite); got != 0 {
		t.Fatalf("a paused herd started a canary: %d", got)
	}
	if img := siteImage(t, h, standbySite); !strings.HasSuffix(img, ":1") {
		t.Fatalf("a paused herd moved the standby's template: %s", img)
	}

	cs = h.cs()
	cs.Spec.Paused = false
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.desired(standbySite); got != 1 {
		t.Fatalf("resumed: canary replicas = %d, want 1", got)
	}

	// Paused again with the canary running: it keeps its pod, and nothing else moves.
	cs = h.cs()
	cs.Spec.Paused = true
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.reportStuck(standbySite, r2, "ReplicaSetUpdated")
	h.reconcile()
	if got := h.desired(standbySite); got != 1 {
		t.Fatalf("a running canary was taken down by a pause: %d", got)
	}
	h.report(standbySite, r2, 1, 1)
	h.reconcile()
	h.reconcile()
	if img := siteImage(t, h, servingSite); !strings.HasSuffix(img, ":1") {
		t.Fatalf("a paused herd moved the serving site: %s", img)
	}
}

func TestCanaryWaitsForSyncedDataOfARolloutOnSyncChange(t *testing.T) {
	cm := &core.ConfigMap{}
	cm.Name, cm.Namespace, cm.Data = "orders-cfg", "orders", map[string]string{"k": "v1"}
	h := newHarness(t, servingSite, servingSite, cm)
	cs := h.cs()
	cs.Spec.Topology = &api.CattleTopology{Mode: api.CattleModeActivePassive, StandbyReplicas: ptr.To[int32](0), StandbyCanary: true}
	cs.Spec.RolloutOnSyncChange = true
	cs.Spec.SyncResources = []api.CattleSyncRef{{Kind: "ConfigMap", Name: "orders-cfg"}}
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.leaseHeld("primary-dc-orders-app", servingSite)
	h.leaseHeld("primary-dc-pg-docs", servingSite)
	h.dcHealthy(servingSite, standbySite)
	h.reconcile()
	r1 := siteRevision(withSyncHash(t, h), servingSite)
	h.report(servingSite, r1, 6, 6)
	h.report(standbySite, r1, 0, 0)
	h.reconcile()
	h.reconcile()

	// The synced data changes: a new revision. Until the standby's copies are
	// applied, no canary pod starts against the old data.
	cm.Data = map[string]string{"k": "v2"}
	if err := h.c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.desired(standbySite); got != 0 {
		t.Fatalf("the canary started before the synced data was applied on the standby: %d", got)
	}
}

func withSyncHash(t *testing.T, h *harness) *api.CattleSet {
	t.Helper()
	cs := h.cs()
	if err := h.r.stampSyncHash(ctx, cs); err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestCanaryIsNotRunWhereItDoesNotApply(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*api.CattleSet)
	}{
		{"not enabled", func(cs *api.CattleSet) { cs.Spec.Topology.StandbyCanary = false }},
		{"a warm standby has pods", func(cs *api.CattleSet) { cs.Spec.Topology.StandbyReplicas = ptr.To[int32](2) }},
		{"parallel rollout has no order to protect", func(cs *api.CattleSet) { cs.Spec.RolloutOrder = api.CattleRolloutParallel }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, _ := canaryHerd(t, c.mutate)
			base := h.desired(standbySite)
			h.newTemplate("harbor.local/orders/api:2")
			h.reconcile()
			if got := h.desired(standbySite); got != base {
				t.Fatalf("the standby went from %d to %d replicas", base, got)
			}
		})
	}
}

func TestCanaryIsNotRunForANewSiteOrTheFirstTemplate(t *testing.T) {
	h := newHarness(t, servingSite, servingSite)
	cs := h.cs()
	cs.Spec.Topology = &api.CattleTopology{Mode: api.CattleModeActivePassive, StandbyReplicas: ptr.To[int32](0), StandbyCanary: true}
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.leaseHeld("primary-dc-orders-app", servingSite)
	h.leaseHeld("primary-dc-pg-docs", servingSite)
	h.dcHealthy(servingSite, standbySite)
	h.reconcile()
	h.reconcile()
	if got := h.desired(standbySite); got != 0 {
		t.Fatalf("a site being created runs a canary: %d replicas", got)
	}
}

// A rollback to a revision a site has already run needs no canary: it is proven.
func TestCanaryIsNotRunForARevisionSomeSiteHasProven(t *testing.T) {
	h, r1 := canaryHerd(t, nil)
	// The serving site's proof of r1 is recorded.
	if h.provenOf(servingSite) != r1 {
		t.Fatalf("the serving site's proof of the settled revision is %q, want %q", h.provenOf(servingSite), r1)
	}
	rBad := h.newTemplate("harbor.local/orders/api:bad")
	h.reconcile()
	h.reportStuck(standbySite, rBad, "ReplicaSetUpdated")
	h.reconcile()
	if got := h.desired(standbySite); got != 1 {
		t.Fatalf("canary replicas = %d", got)
	}

	// Back to the serving revision: no canary, the standby rolls back at zero.
	h.newTemplate("harbor.local/orders/api:1")
	h.reconcile()
	if got := h.desired(standbySite); got != 0 {
		t.Fatalf("a rollback to a proven revision is held by a canary: %d replicas", got)
	}
	if img := siteImage(t, h, standbySite); !strings.HasSuffix(img, ":1") {
		t.Fatalf("the standby did not roll back: %s", img)
	}
}

func TestCanaryIsSkippedForAStandbyThatHasBeenDownForMinutes(t *testing.T) {
	h, _ := canaryHerd(t, nil)
	h.newTemplate("harbor.local/orders/api:2")
	h.dcDead(standbySite)
	h.now = h.now.Add(10 * time.Minute)
	h.leaseHeld("primary-dc-orders-app", servingSite)
	h.leaseHeld("primary-dc-pg-docs", servingSite)
	h.dcHealthy(servingSite)
	h.coord.leases[healthLeaseName(standbySite)] = LeaseObservation{Found: true, Fresh: false, Holder: standbySite, Expires: h.now.Add(-6 * time.Minute)}
	h.reconcile()
	if got := h.desired(standbySite); got != 0 {
		t.Fatalf("a canary was rendered for a DC that has been down for minutes: %d", got)
	}
}

func TestCanaryClosedGateKeepsTheCanaryOutOfALeaderlessTier(t *testing.T) {
	// closedGate turns any spec into Closed, whatever tiers it had.
	spec := &gate.GateSpec{Version: gate.SpecVersion, Mode: gate.GateModeTiers, Tiers: []gate.GateTier{{Lease: "l", Camp: gate.CampLeaderlessGeoNative}}, AppLease: "x", DrainPodLabel: true}
	c := closedGate(spec)
	if c.Mode != gate.GateModeClosed || len(c.Tiers) != 0 || c.AppLease != "" {
		t.Fatalf("closedGate = %+v", c)
	}
	if spec.Mode != gate.GateModeTiers || len(spec.Tiers) != 1 {
		t.Fatalf("closedGate changed its input: %+v", spec)
	}
}
