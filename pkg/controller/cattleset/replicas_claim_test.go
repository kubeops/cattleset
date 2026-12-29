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
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"

	apps "k8s.io/api/apps/v1"
	"k8s.io/utils/ptr"
	apiworkv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// claimIgnorePaths must name every field of a Deployment that the claim manager
// is not to own, so a field a new Kubernetes release adds cannot become co-owned
// by it (a removal of that field by a later template change would then be blocked).
func TestClaimIgnoresEveryOtherField(t *testing.T) {
	ignored := append([]string(nil), claimIgnorePaths...)
	spec := reflect.TypeOf(apps.DeploymentSpec{})
	var want []string
	for i := 0; i < spec.NumField(); i++ {
		name := strings.Split(spec.Field(i).Tag.Get("json"), ",")[0]
		if name == "replicas" {
			continue
		}
		want = append(want, "$.spec."+name)
	}
	want = append(want, "$.metadata.labels", "$.metadata.annotations")
	sort.Strings(ignored)
	sort.Strings(want)
	if !reflect.DeepEqual(ignored, want) {
		t.Fatalf("claimIgnorePaths = %v\nwant every other Deployment field: %v", ignored, want)
	}
	if st := claimUpdateStrategy().ServerSideApply; st.FieldManager != api.ReplicasClaimManager || !strings.HasPrefix(st.FieldManager, "work-agent") || !st.Force {
		t.Fatalf("claim strategy = %+v: OCM accepts only a work-agent prefixed manager", st)
	}
}

func TestDecideReplicasClaim(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	fb := func(uid string, n int32, claimed bool) siteFeedback {
		return siteFeedback{uid: uid, specReplicas: n, hasSpecReplicas: uid != "" && n >= 0, replicasClaimed: claimed}
	}
	cases := []struct {
		name string
		in   claimInput
		want claimDecision
	}{
		{
			"known safe instance",
			claimInput{Owner: "u1", FB: fb("u1", 4, false), Healthy: true, Floor: 4, Now: now},
			claimDecision{Phase: replicasIgnore, Owner: "u1"},
		},
		{
			"safe marker is kept while the site cannot be read",
			claimInput{Owner: "u1", Healthy: false, Floor: 4, Now: now},
			claimDecision{Phase: replicasIgnore, Owner: "u1"},
		},
		{
			"unverified is final",
			claimInput{Owner: api.ReplicasOwnerUnverified, FB: fb("u9", 4, false), Healthy: true, Floor: 4, Now: now},
			claimDecision{Phase: replicasIgnore, Owner: api.ReplicasOwnerUnverified},
		},
		{
			"feedback not reported yet: the manifest is frozen",
			claimInput{FB: siteFeedback{}, Healthy: true, Floor: 4, Now: now},
			claimDecision{Phase: replicasIgnore, Freeze: true, Since: now.Format(time.RFC3339)},
		},
		{
			"a count of zero is a count: it is not the same as not reported",
			claimInput{FB: fb("u1", 0, false), Healthy: true, Floor: 0, Now: now},
			claimDecision{Phase: replicasClaim, Replicas: 0, Since: now.Format(time.RFC3339)},
		},
		{
			"site unreadable: frozen",
			claimInput{FB: fb("u1", 4, false), Healthy: false, Floor: 4, Now: now},
			claimDecision{Phase: replicasIgnore, Freeze: true, Since: now.Format(time.RFC3339)},
		},
		{
			"live count at the floor: claim it",
			claimInput{FB: fb("u1", 4, false), Healthy: true, Floor: 4, Now: now},
			claimDecision{Phase: replicasClaim, Replicas: 4, Since: now.Format(time.RFC3339)},
		},
		{
			"live count above the floor is kept, not reset to the floor",
			claimInput{FB: fb("u1", 9, false), Healthy: true, Floor: 4, Now: now},
			claimDecision{Phase: replicasClaim, Replicas: 9, Since: now.Format(time.RFC3339)},
		},
		{
			"a scale-up in flight is not claimed",
			claimInput{FB: fb("u1", 3, false), Healthy: true, Floor: 6, Now: now},
			claimDecision{Phase: replicasIgnore, Freeze: true, Since: now.Format(time.RFC3339)},
		},
		{
			"claim in progress keeps its start",
			claimInput{Since: now.Add(-time.Minute), FB: fb("u1", 4, false), Healthy: true, Floor: 4, Now: now},
			claimDecision{Phase: replicasClaim, Replicas: 4, Since: now.Add(-time.Minute).Format(time.RFC3339)},
		},
		{
			"claim confirmed",
			claimInput{Since: now.Add(-time.Minute), FB: fb("u1", 4, true), Healthy: true, Floor: 4, Now: now},
			claimDecision{Phase: replicasIgnore, Owner: "u1", EventType: "Normal", EventReason: "ReplicasClaimed"},
		},
		{
			"a marker of another instance is not trusted",
			claimInput{Owner: "old", FB: fb("new", 4, false), Healthy: true, Floor: 4, Now: now},
			claimDecision{Phase: replicasClaim, Replicas: 4, Since: now.Format(time.RFC3339)},
		},
	}
	for _, c := range cases {
		got := decideReplicasClaim(c.in)
		got.EventMessage = ""
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}

	// Not confirmed within the timeout: given up with a warning, for good.
	got := decideReplicasClaim(claimInput{Since: now.Add(-replicasClaimTimeout - time.Second), FB: fb("u1", 4, false), Healthy: true, Floor: 4, Now: now})
	if got.Phase != replicasIgnore || got.Owner != api.ReplicasOwnerUnverified || got.EventType != "Warning" || got.Freeze {
		t.Errorf("timeout: %+v", got)
	}
}

// legacyHerd is a site the previous controller created through the old path: a
// live autoscaled Deployment, with no ownership marker on its ManifestWork. The
// herd is at its own floor and has two sites.
func legacyHerd(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, servingSite, servingSite)
	cs := h.cs()
	cs.Spec.Topology = &api.CattleTopology{Mode: api.CattleModeActivePassive, StandbyReplicas: ptr.To[int32](2)}
	cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 12}
	cs.Spec.Strategy.RollingUpdate = nil
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.leaseHeld("primary-dc-orders-app", servingSite)
	h.leaseHeld("primary-dc-pg-docs", servingSite)
	h.dcHealthy(servingSite, standbySite)
	h.reconcile()
	return h
}

func (h *harness) deployConfig(site string) apiworkv1.ManifestConfigOption {
	h.t.Helper()
	for _, c := range h.mw(site, manifestWorkName(h.cs())).Spec.ManifestConfigs {
		if c.ResourceIdentifier.Resource == "deployments" {
			return c
		}
	}
	h.t.Fatalf("%s: no Deployment config", site)
	return apiworkv1.ManifestConfigOption{}
}

func (h *harness) ownerMarker(site string) string {
	return h.mw(site, manifestWorkName(h.cs())).Annotations[api.ReplicasOwnerAnnotation]
}

// live reports a live Deployment: n pods, the spec.replicas the HPA left, the
// instance, and the revision it runs.
func (h *harness) live(site, uid string, n int32, claimed bool) {
	h.t.Helper()
	h.liveAt(site, uid, n, claimed, "")
}

func (h *harness) liveAt(site, uid string, n int32, claimed bool, rev string) {
	h.t.Helper()
	st := siteState{available: n, pods: n, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second), uid: uid, spec: &n, claimed: claimed}
	if site == servingSite {
		st.admission = gate.ReasonAdmitted
	}
	h.siteUp(site, st)
	if rev != "" {
		h.spokeDeployment(site, rev, "NewReplicaSetAvailable", n, n, n)
	}
}

func TestLegacyDeploymentIsClaimedOnceKeepingTheLiveCount(t *testing.T) {
	h := legacyHerd(t)
	// The Deployment is live at 9 (the HPA took it there, it never wrote the scale
	// as far as ownership goes, as in the state the old controller leaves), and the
	// hub's floor is 6. The first reports carry no instance and no count: the old
	// ManifestWork has no such feedback rules.
	r1 := siteRevision(h.cs(), servingSite)
	h.siteUp(servingSite, siteState{available: 9, pods: 9, admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
	h.spokeDeployment(servingSite, r1, "NewReplicaSetAvailable", 9, 9, 9)
	h.siteUp(standbySite, siteState{available: 2, pods: 2, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second)})
	h.spokeDeployment(standbySite, r1, "NewReplicaSetAvailable", 2, 2, 2)
	before, _ := deploymentFromManifestWork(h.mw(servingSite, manifestWorkName(h.cs())))
	h.reconcile()

	// Waiting: not a byte of the Deployment manifest changes, including a new template.
	r2 := h.newTemplate("harbor.local/orders/api:2")
	h.reconcile()
	got, _ := deploymentFromManifestWork(h.mw(servingSite, manifestWorkName(h.cs())))
	if !reflect.DeepEqual(before.Spec, got.Spec) || !reflect.DeepEqual(before.Labels, got.Labels) {
		t.Fatalf("while the live count is not known the Deployment manifest changed:\nbefore %+v\nafter  %+v", before.Spec, got.Spec)
	}
	if h.ownerMarker(servingSite) != "" {
		t.Fatalf("marker written before anything was verified: %q", h.ownerMarker(servingSite))
	}
	if h.mw(servingSite, manifestWorkName(h.cs())).Annotations[api.ReplicasClaimSinceAnnotation] == "" {
		t.Fatalf("the start of the move is not recorded")
	}

	// The spoke reports the instance and the count: the claim, with the live count.
	h.liveAt(servingSite, "uid-A", 9, false, r1)
	h.liveAt(standbySite, "uid-B", 2, false, r1)
	h.reconcile()
	cfg := h.deployConfig(servingSite)
	if cfg.UpdateStrategy == nil || cfg.UpdateStrategy.ServerSideApply == nil || cfg.UpdateStrategy.ServerSideApply.FieldManager != api.ReplicasClaimManager {
		t.Fatalf("claim strategy not rendered: %+v", cfg.UpdateStrategy)
	}
	claim, _ := deploymentFromManifestWork(h.mw(servingSite, manifestWorkName(h.cs())))
	if *claim.Spec.Replicas != 9 {
		t.Fatalf("the claim carries %d replicas, want the live 9 (not the floor 6)", *claim.Spec.Replicas)
	}
	// The standby has 2 (its floor): it is claimed on its own, with its own count.
	if c := h.deployConfig(standbySite); c.UpdateStrategy == nil || c.UpdateStrategy.ServerSideApply.FieldManager != api.ReplicasClaimManager {
		t.Fatalf("the standby is not claimed: %+v", c.UpdateStrategy)
	}

	// Not confirmed yet: the claim is repeated unchanged.
	h.reconcile()
	if h.ownerMarker(servingSite) != "" {
		t.Fatalf("marker before the work agent confirmed")
	}

	// Confirmed on the serving site only; the standby's claim is still pending.
	h.liveAt(servingSite, "uid-A", 9, true, r1)
	h.reconcile()
	if h.ownerMarker(servingSite) != "uid-A" {
		t.Fatalf("marker = %q, want uid-A", h.ownerMarker(servingSite))
	}
	cfg = h.deployConfig(servingSite)
	if cfg.UpdateStrategy == nil || cfg.UpdateStrategy.ServerSideApply.FieldManager == api.ReplicasClaimManager ||
		len(cfg.UpdateStrategy.ServerSideApply.IgnoreFields) != 1 || cfg.UpdateStrategy.ServerSideApply.IgnoreFields[0].JSONPaths[0] != "$.spec.replicas" {
		t.Fatalf("after the claim the site must apply with the ignore rule again: %+v", cfg.UpdateStrategy)
	}
	if h.ownerMarker(standbySite) != "" {
		t.Fatalf("the standby was marked before its own claim was confirmed")
	}
	if c := h.deployConfig(standbySite); c.UpdateStrategy.ServerSideApply.FieldManager != api.ReplicasClaimManager {
		t.Fatalf("the standby's claim was ended with the serving site's")
	}

	// The template that waited goes out in the rollout's order: the standby first
	// (its claim is pending, which ignores the template for now), then, once the
	// standby runs it, the serving site, with the live count in neither.
	h.liveAt(standbySite, "uid-B", 2, true, r1)
	h.reconcile()
	h.liveAt(standbySite, "uid-B", 2, true, r2)
	h.reconcile()
	h.liveAt(servingSite, "uid-A", 9, true, r1)
	h.reconcile()
	if img := siteImage(t, h, servingSite); !strings.HasSuffix(img, ":2") {
		t.Fatalf("the template did not follow the claim: %s", img)
	}
	if dep, _ := deploymentFromManifestWork(h.mw(servingSite, manifestWorkName(h.cs()))); *dep.Spec.Replicas != 6 {
		t.Fatalf("the hub's own count (the floor) is what the ignored field carries, got %d", *dep.Spec.Replicas)
	}

	// One-time: a later pass changes nothing, and an unreadable blip keeps the marker.
	h.live(servingSite, "uid-A", 9, true)
	h.reconcile()
	mw1 := h.mw(servingSite, manifestWorkName(h.cs()))
	h.dcDead(servingSite)
	h.reconcile()
	h.dcHealthy(servingSite, standbySite)
	h.live(servingSite, "uid-A", 9, true)
	h.reconcile()
	mw2 := h.mw(servingSite, manifestWorkName(h.cs()))
	if mw2.Annotations[api.ReplicasOwnerAnnotation] != "uid-A" || mw1.Annotations[api.ReplicasOwnerAnnotation] != "uid-A" {
		t.Fatalf("the marker did not survive: %v then %v", mw1.Annotations, mw2.Annotations)
	}
	if _, has := mw2.Annotations[api.ReplicasClaimSinceAnnotation]; has {
		t.Fatalf("a finished move left its start behind: %v", mw2.Annotations)
	}
}

func TestClaimStateIsOnTheHubSoARestartResumesIt(t *testing.T) {
	h := legacyHerd(t)
	h.live(servingSite, "uid-A", 6, false)
	h.live(standbySite, "uid-B", 2, false)
	h.reconcile()
	if c := h.deployConfig(servingSite); c.UpdateStrategy.ServerSideApply.FieldManager != api.ReplicasClaimManager {
		t.Fatalf("not claiming")
	}
	old := h.r
	h.r = &Reconciler{Client: old.Client, Reader: old.Reader, Scheme: old.Scheme, Recorder: old.Recorder, Coord: old.Coord, Now: old.Now}
	h.live(servingSite, "uid-A", 6, true)
	h.reconcile()
	if h.ownerMarker(servingSite) != "uid-A" {
		t.Fatalf("a fresh controller did not finish the move: %q", h.ownerMarker(servingSite))
	}
}

func TestADeletedAndRecreatedDeploymentIsClaimedAgain(t *testing.T) {
	h := legacyHerd(t)
	h.live(servingSite, "uid-A", 6, false)
	h.live(standbySite, "uid-B", 2, false)
	h.reconcile()
	h.live(servingSite, "uid-A", 6, true)
	h.reconcile()
	if h.ownerMarker(servingSite) != "uid-A" {
		t.Fatalf("setup: marker %q", h.ownerMarker(servingSite))
	}
	// The Deployment is deleted and created again (a new instance, no claim entry).
	h.live(servingSite, "uid-C", 6, false)
	h.reconcile()
	if c := h.deployConfig(servingSite); c.UpdateStrategy.ServerSideApply.FieldManager != api.ReplicasClaimManager {
		t.Fatalf("a new Deployment instance was trusted on the old marker")
	}
}

func TestAClaimThatIsNeverConfirmedIsGivenUp(t *testing.T) {
	h := legacyHerd(t)
	h.live(servingSite, "uid-A", 6, false)
	h.live(standbySite, "uid-B", 2, false)
	h.reconcile()
	h.now = h.now.Add(replicasClaimTimeout + time.Minute)
	h.leaseHeld("primary-dc-orders-app", servingSite)
	h.leaseHeld("primary-dc-pg-docs", servingSite)
	h.dcHealthy(servingSite, standbySite)
	h.live(servingSite, "uid-A", 6, false)
	h.reconcile()
	if h.ownerMarker(servingSite) != api.ReplicasOwnerUnverified {
		t.Fatalf("marker = %q, want %q", h.ownerMarker(servingSite), api.ReplicasOwnerUnverified)
	}
	select {
	case e := <-h.rec.Events:
		if !strings.Contains(e, "ReplicasClaimUnverified") {
			t.Fatalf("event %q", e)
		}
	default:
		t.Fatalf("no warning event")
	}
	if c := h.deployConfig(servingSite); c.UpdateStrategy.ServerSideApply.FieldManager == api.ReplicasClaimManager {
		t.Fatalf("still claiming after the timeout")
	}
}

// A site that has no autoscaler, or no pods yet, never enters the move: the
// Update strategy writes its count as before.
func TestClaimIsOnlyForALiveAutoscaledSite(t *testing.T) {
	h := newHarness(t, servingSite, servingSite)
	h.leaseHeld("primary-dc-orders-app", servingSite)
	h.leaseHeld("primary-dc-pg-docs", servingSite)
	h.dcHealthy(servingSite, standbySite)
	h.reconcile() // no autoscaler
	h.live(servingSite, "uid-A", 6, false)
	h.live(standbySite, "uid-B", 3, false)
	h.reconcile()
	for _, s := range []string{servingSite, standbySite} {
		if c := h.deployConfig(s); c.UpdateStrategy != nil {
			t.Fatalf("%s: a site with no autoscaler got strategy %+v", s, c.UpdateStrategy)
		}
		if h.ownerMarker(s) != "" {
			t.Fatalf("%s: marker on a site with no autoscaler", s)
		}
	}

	// An autoscaled site with no pods (a promoted pilot light) stays on Update.
	cs := h.cs()
	cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 12}
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.siteUp(servingSite, siteState{admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
	h.reconcile()
	if c := h.deployConfig(servingSite); c.UpdateStrategy != nil {
		t.Fatalf("a site with no pods got strategy %+v", c.UpdateStrategy)
	}
}

func TestClaimStrategyOnlyForTheClaimPhase(t *testing.T) {
	cs := distributedHerd()
	cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 12}
	site := SiteDesired{ClusterName: servingSite, Replicas: 3}
	dep, err := renderSiteDeployment(cs, site)
	if err != nil {
		t.Fatal(err)
	}
	objs := func() []client.Object { return []client.Object{dep, renderHPA(cs, site)} }
	for phase, want := range map[replicasPhase]string{replicasPlain: "", replicasIgnore: "work-agent", replicasClaim: api.ReplicasClaimManager} {
		mw, err := buildManifestWork(cs, site, objs(), false, phase)
		if err != nil {
			t.Fatal(err)
		}
		var us *apiworkv1.UpdateStrategy
		for _, c := range mw.Spec.ManifestConfigs {
			if c.ResourceIdentifier.Resource == "deployments" {
				us = c.UpdateStrategy
			}
		}
		switch {
		case want == "" && us != nil:
			t.Errorf("phase %d: strategy %+v, want none", phase, us)
		case want == "work-agent" && (us == nil || us.ServerSideApply.FieldManager != ""):
			t.Errorf("phase %d: want the default manager, got %+v", phase, us)
		case want == api.ReplicasClaimManager && (us == nil || us.ServerSideApply.FieldManager != want):
			t.Errorf("phase %d: want the claim manager, got %+v", phase, us)
		}
	}
	raw, _ := json.Marshal(claimIgnorePaths)
	if !strings.Contains(string(raw), "$.spec.template") || strings.Contains(string(raw), "$.spec.replicas") {
		t.Fatalf("claimIgnorePaths = %s", raw)
	}
}

// A DC that is down longer than the timeout during the upgrade must not come back
// already given up on: the unverified marker is final, and the Deployment would
// lose its count on the next template change.
func TestClaimTimeoutOnlyCountsTimeTheSiteCouldBeRead(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	started := now.Add(-time.Hour)
	down := decideReplicasClaim(claimInput{Since: started, Healthy: false, Floor: 4, Now: now})
	if down.Owner == api.ReplicasOwnerUnverified || down.EventReason != "" {
		t.Fatalf("gave up while the site was down: %+v", down)
	}
	if !down.Freeze || down.Phase != replicasIgnore {
		t.Fatalf("the manifest must stay frozen while the site is down: %+v", down)
	}
	if down.Since != now.Format(time.RFC3339) {
		t.Fatalf("the clock must restart while unreadable, Since = %q", down.Since)
	}
	// The site returns: the next readable pass is nowhere near the timeout and claims.
	back := now.Add(time.Minute)
	fb := siteFeedback{uid: "u1", specReplicas: 4, hasSpecReplicas: true}
	got := decideReplicasClaim(claimInput{Since: now, FB: fb, Healthy: true, Floor: 4, Now: back})
	if got.Phase != replicasClaim || got.Replicas != 4 || got.Owner == api.ReplicasOwnerUnverified {
		t.Fatalf("after the return the live count was not claimed: %+v", got)
	}
	// Readable time still counts: a site that stays readable and unconfirmed gives up.
	late := decideReplicasClaim(claimInput{Since: started, FB: siteFeedback{}, Healthy: true, Floor: 4, Now: now})
	if late.Owner != api.ReplicasOwnerUnverified {
		t.Fatalf("a readable site must still give up after the timeout: %+v", late)
	}
}
