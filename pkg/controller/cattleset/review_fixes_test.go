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
	"fmt"
	"strings"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"

	core "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// noDepsColdStandby turns the harness herd into one with no data dependency
// (AppMarker gate), ActivePassive, and a cold standby (standbyReplicas 0).
func noDepsColdStandby(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, "spoke-1", "spoke-1")
	g := h.group("orders-app")
	g.Spec.DependsOn = nil
	if err := h.c.Update(ctx, g); err != nil {
		t.Fatal(err)
	}
	cs := h.cs()
	cs.Spec.Topology = &api.CattleTopology{Mode: api.CattleModeActivePassive, StandbyReplicas: ptr.To[int32](0)}
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.leaseHeld("primary-dc-orders-app", "spoke-1")
	h.dcHealthy("spoke-1", "spoke-2")
	h.reconcile()
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now})
	h.siteUp("spoke-2", siteState{available: 0, admission: gate.ReasonNotActiveHere, beat: h.now})
	h.reconcile()
	if got := h.desired("spoke-2"); got != 0 {
		t.Fatalf("setup: the cold standby must start at 0 replicas, got %d", got)
	}
	return h
}

// Review R4: a planned switchover to a cold standby scales the target up, so it
// can reach the capacity the handoff waits for.
func TestReconcileSwitchoverScalesUpAColdStandbyTarget(t *testing.T) {
	h := noDepsColdStandby(t)
	cs := h.cs()
	cs.Annotations = map[string]string{api.AnnSwitchoverTo: "spoke-2"}
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.desired("spoke-2"); got != 6 {
		t.Fatalf("the switchover target must be scaled to the full count before the handoff, got %d", got)
	}
	if got := h.desired("spoke-1"); got != 6 {
		t.Fatalf("the serving site keeps its capacity until the Lease moves, got %d", got)
	}
	if c := h.cond(api.ConditionSwitchoverInProgress); c == nil || c.Reason != string(StepWaitCapacity) {
		t.Fatalf("SwitchoverInProgress = %+v", c)
	}

	// The target's pods come up: the herd asks for the handoff.
	h.siteUp("spoke-2", siteState{available: 6, admission: gate.ReasonNotActiveHere, beat: h.now})
	h.reconcile()
	if m := h.member(); m == nil || m.HandoffTo != "spoke-2" {
		t.Fatalf("with capacity on the target the herd must ask for the handoff: %+v", m)
	}

	// An aborted switchover no longer holds capacity on the target.
	cs = h.cs()
	cs.Annotations[api.AnnSwitchoverAbort] = "true"
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	if got := switchoverTarget(h.cs(), []string{"spoke-1", "spoke-2"}); got != "" {
		t.Fatalf("an aborting switchover has no target, got %q", got)
	}
}

func TestSwitchoverTarget(t *testing.T) {
	members := []string{"spoke-1", "spoke-2"}
	for _, tc := range []struct {
		ann  map[string]string
		want string
	}{
		{nil, ""},
		{map[string]string{api.AnnSwitchoverTo: "spoke-2"}, "spoke-2"},
		{map[string]string{api.AnnSwitchoverTo: "hub"}, ""}, // not a Member
		{map[string]string{api.AnnSwitchoverTo: "spoke-2", api.AnnSwitchoverAbort: "true"}, ""},
	} {
		cs := &api.CattleSet{ObjectMeta: metav1.ObjectMeta{Annotations: tc.ann}}
		if got := switchoverTarget(cs, members); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.ann, got, tc.want)
		}
	}
}

// Review R5: an Auto herd whose first passes ran before its FailoverGroup
// existed must not stay ActivePassive once the ordering resolves.
func TestReconcileAutoIsNotLatchedByAnUnresolvedStart(t *testing.T) {
	h := newHarness(t, "spoke-1", "spoke-1")
	// No data dependency: Auto resolves to ActiveActive.
	g := h.group("orders-app")
	if err := h.c.Delete(ctx, g); err != nil {
		t.Fatal(err)
	}
	h.leaseHeld("primary-dc-orders-app", "spoke-1")
	h.dcHealthy("spoke-1", "spoke-2")
	h.reconcile()
	if got := h.cs().Status.DerivedMode; got != api.CattleModeActivePassive {
		t.Fatalf("setup: with no FailoverGroup the herd is closed ActivePassive, got %q", got)
	}
	h.reconcile() // a second pass with an unchanged spec

	g.ResourceVersion = ""
	g.Spec.DependsOn = nil
	if err := h.c.Create(ctx, g); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	cs := h.cs()
	if cs.Status.DerivedMode != api.CattleModeActiveActive {
		c := h.cond(api.ConditionOrderingConfigured)
		t.Fatalf("once the FailoverGroup exists Auto must derive ActiveActive, got %q (%+v)", cs.Status.DerivedMode, c)
	}
}

func TestPriorDerivedModeIgnoresAPlaceholder(t *testing.T) {
	cs := &api.CattleSet{Status: api.CattleSetStatus{DerivedMode: api.CattleModeActivePassive}}
	if got := priorDerivedMode(cs); got != api.CattleModeActivePassive {
		t.Fatalf("no condition yet: the recorded mode stands, got %q", got)
	}
	for reason, want := range map[string]api.CattleMode{
		ReasonFailoverGroupMissing: "",
		ReasonDependencyUnresolved: "",
		ReasonNoFailoverGroup:      "",
		"PlacementPolicyMissing":   "",
		ReasonConfigured:           api.CattleModeActivePassive,
		ReasonTightened:            api.CattleModeActivePassive,
	} {
		cs.Status.Conditions = []metav1.Condition{{Type: api.ConditionOrderingConfigured, Status: metav1.ConditionFalse, Reason: reason}}
		if got := priorDerivedMode(cs); got != want {
			t.Errorf("reason %s: got %q, want %q", reason, got, want)
		}
	}
}

// Review R6: a DC that has been down for minutes no longer blocks a rollout
// from reaching the serving site; a short blip still does.
func TestRolloutStepsPastADownDC(t *testing.T) {
	serving := rolloutSite{ClusterName: "spoke-1", Posture: api.CattlePostureActive, Admitted: true, TargetRevision: "r2", CurrentRevision: "r1", Desired: 6, Available: 6, Replicas: 6}
	dead := rolloutSite{ClusterName: "spoke-2", Posture: api.CattlePostureStandby, TargetRevision: "r2", Desired: 3}
	for _, o := range []api.CattleRolloutOrder{api.CattleRolloutStandbyFirst, ""} {
		p := rolloutPlan(o, 0, []rolloutSite{serving, dead}, false)
		if p["spoke-1"] {
			t.Fatalf("order %q: a DC that is only briefly unreachable still goes first", o)
		}
		down := dead
		down.Unreachable = true
		p = rolloutPlan(o, 0, []rolloutSite{serving, down}, false)
		if !p["spoke-1"] || !p["spoke-2"] {
			t.Fatalf("order %q: a down DC must not block the serving site: %v", o, p)
		}
		if p = rolloutPlan(o, 0, []rolloutSite{serving, down}, true); p["spoke-1"] || p["spoke-2"] {
			t.Fatalf("order %q: a hold still holds every site: %v", o, p)
		}
	}
}

func TestDCDownFor(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		v    siteView
		want bool
	}{
		{siteView{Health: HealthDead, HealthExpired: now.Add(-6 * time.Minute)}, true},
		{siteView{Health: HealthDead, HealthExpired: now.Add(-time.Minute)}, false},  // a blip
		{siteView{Health: HealthDead}, false},                                        // no deadline known
		{siteView{Health: HealthUnknown, HealthExpired: now.Add(-time.Hour)}, false}, // unreadable is not down
		{siteView{Health: HealthAlive}, false},
	} {
		if got := dcDownFor(tc.v, now, rolloutSkipDownAfter); got != tc.want {
			t.Errorf("%+v: got %v, want %v", tc.v, got, tc.want)
		}
	}
}

// Review R6 through Reconcile: the standby DC dies mid-rollout and stays down;
// after five minutes the serving site takes the template.
func TestReconcileRolloutReachesTheServingSiteWhileTheStandbyIsDown(t *testing.T) {
	h := steady(t)
	admittedUp(h, h.now)
	h.reconcile()
	cs := h.cs()
	cs.Spec.Template.Spec.Containers[0].Image = "harbor.local/orders/api:2"
	cs.Generation++
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	image := func(cluster string) string {
		for _, u := range manifestsOf(t, h.mw(cluster, manifestWorkName(h.cs()))) {
			if u.GetKind() == "Deployment" {
				c, _, _ := unstructured.NestedSlice(u.Object, "spec", "template", "spec", "containers")
				return fmt.Sprint(c)
			}
		}
		return ""
	}
	h.dcDead("spoke-2")
	h.coord.leases[healthLeaseName("spoke-2")] = LeaseObservation{Found: true, Fresh: false, Expires: h.now.Add(-time.Minute)}
	h.reconcile()
	if strings.Contains(image("spoke-1"), "api:2") {
		t.Fatal("a DC down for a minute still goes first: the serving site must wait")
	}
	h.now = h.now.Add(10 * time.Minute)
	h.dcHealthy("spoke-1")
	h.leaseHeld("primary-dc-orders-app", "spoke-1")
	h.leaseHeld("primary-dc-pg-docs", "spoke-1")
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now})
	h.reconcile()
	if !strings.Contains(image("spoke-1"), "api:2") {
		t.Fatalf("with the standby down for minutes the serving site must take the new template: %s", image("spoke-1"))
	}
}

// Review R8: a sub-second marker window never becomes 0, which the gate reads as
// the 30 s default.
func TestMarkerMaxAgeSeconds(t *testing.T) {
	for d, want := range map[time.Duration]int32{
		500 * time.Millisecond:  1,
		time.Second:             1,
		1500 * time.Millisecond: 1,
		10 * time.Second:        10,
		30 * time.Second:        30,
	} {
		if got := markerMaxAgeSeconds(d); got != want {
			t.Errorf("%v: got %d, want %d", d, got, want)
		}
		if got := gate.EffectiveMaxAge(gate.GateSpec{MarkerMaxAgeSeconds: markerMaxAgeSeconds(d)}); got > 30*time.Second || (d < 30*time.Second && got == 30*time.Second) {
			t.Errorf("%v: the gate would use %v", d, got)
		}
	}
}

// Review R9: a RoleBinding that binds a Role is copied only with that Role.
func TestReconcileRefusesARoleBindingWithoutItsRole(t *testing.T) {
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "orders"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "reader"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "default", Namespace: "orders"}},
	}
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "orders"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}}}
	h := steady(t, rb, role)
	admittedUp(h, h.now)
	cs := h.cs()
	cs.Spec.SyncResources = []api.CattleSyncRef{{APIGroup: ptr.To(rbacv1.GroupName), Kind: "RoleBinding", Name: "reader"}}
	cs.Generation++
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	carried := func() map[string]bool {
		out := map[string]bool{}
		for ref := range carriedManifests(h.mw("spoke-1", depsWorkName(h.cs()))) {
			out[ref.Kind+"/"+ref.Name] = true
		}
		return out
	}
	if carried()["RoleBinding/reader"] {
		t.Fatal("a RoleBinding whose Role is not synced must not reach the spokes")
	}
	if c := h.cond(api.ConditionDependenciesSynced); c == nil || c.Reason != "CopyRefused" || !strings.Contains(c.Message, "binds Role reader") {
		t.Fatalf("DependenciesSynced = %+v", c)
	}

	cs = h.cs()
	cs.Spec.SyncResources = append(cs.Spec.SyncResources, api.CattleSyncRef{APIGroup: ptr.To(rbacv1.GroupName), Kind: "Role", Name: "reader"})
	cs.Generation++
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := carried(); !got["RoleBinding/reader"] || !got["Role/reader"] {
		t.Fatalf("with its Role listed the binding is copied: %v", got)
	}
	if c := h.cond(api.ConditionDependenciesSynced); c != nil && c.Reason == "CopyRefused" {
		t.Fatalf("DependenciesSynced = %+v", c)
	}
}

func TestRefuseCopy(t *testing.T) {
	cs := &api.CattleSet{Spec: api.CattleSetSpec{SyncResources: []api.CattleSyncRef{{APIGroup: ptr.To(rbacv1.GroupName), Kind: "Role", Name: "listed"}}}}
	for _, tc := range []struct {
		obj    client.Object
		refuse bool
	}{
		{&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "a"}, RoleRef: rbacv1.RoleRef{Kind: "Role", Name: "listed"}}, false},
		{&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "b"}, RoleRef: rbacv1.RoleRef{Kind: "Role", Name: "other"}}, true},
		{&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "c"}, RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: "view"}}, false},
		{&core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "d"}}, false},
	} {
		why := refuseCopy(cs, tc.obj)
		if (why != "") != tc.refuse {
			t.Errorf("%s: refused=%q, want refuse=%v", tc.obj.GetName(), why, tc.refuse)
		}
	}
}

// Review: a timed-out switchover whose annotation cannot be removed keeps its
// start time, so the next pass times out again instead of granting 10 more
// minutes.
func TestSwitchoverCleanupPendingStaysActive(t *testing.T) {
	p := SwitchoverPlan{Step: StepTimeout, ClearAnnotations: true}
	if p.Active() {
		t.Fatal("a cleaned-up timeout is over")
	}
	p.CleanupPending = true
	if !p.Active() {
		t.Fatal("a timeout whose cleanup failed must still count as running, so SwitchoverInProgress keeps its start time")
	}
}
