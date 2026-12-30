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
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	apiworkv1 "open-cluster-management.io/api/work/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// world is the rest of the system around the hub controller, for one design unit.
// The reconciler under test is the real one, against the unit's real manifests. What
// the world plays is what the repository does not contain: dr-controlplane (it moves
// the Leases and the group phases), KubeDB (it makes a database writable), the OCM
// work agent (it reports the Deployments back), and the gate agent on each spoke,
// which is the real gate.Evaluate fed with what the world says is true there.
type world struct {
	t     *testing.T
	unit  *designUnit
	c     client.Client
	r     *Reconciler
	coord *fakeCoord
	now   time.Time
	rec   *record.FakeRecorder

	members []string
	alive   map[string]bool
	tiers   map[string]*tierState // by data-tier group
	herds   []*herdRef

	// podLag is how many steps a site's new pods need before they are available.
	podLag  map[string]int
	pods    map[string]int32 // herd/dc -> available pods
	pending map[string]int   // herd/dc -> steps until the pods the site is waiting for are up
	// claimed is the herd/dc sites whose Deployment the played work agent has applied
	// as the claim manager once: its entry stays in the managedFields.
	claimed map[string]bool
	wasAdm  map[string]bool
	grace   map[string]*gate.Grace
}

// tierState is one data tier: where its Lease is, and whether it is writable there.
type tierState struct {
	fx       tierFixture
	leaseDC  string
	writable bool
	quiesce  string
	// leaderless tiers run an instance in every live DC and need no Lease move.
	leaderless bool
}

type herdRef struct {
	key    types.NamespacedName
	group  string   // the application's FailoverGroup, "" when none
	deps   []string // the data-tier groups it depends on
	holder string   // who holds the application's own Lease
}

func (h *herdRef) k(dc string) string { return h.key.String() + "/" + dc }

// newWorld builds the hub for a unit, with every data tier active and writable on
// activeDC and the application's Lease there, and runs it to a steady state.
func newWorld(t *testing.T, unitName, activeDC string) *world {
	t.Helper()
	u := loadDesign(t)[unitName]
	if u == nil {
		t.Fatalf("no design unit %q", unitName)
	}
	objs := u.hubObjects(t, activeDC)
	c := &applyShim{Client: fake.NewClientBuilder().WithScheme(harnessScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&api.CattleSet{}, &petsetapi.FailoverGroup{}, &apiworkv1.ManifestWork{}).Build()}
	w := &world{
		t: t, unit: u, c: c,
		coord:   &fakeCoord{leases: map[string]LeaseObservation{}},
		rec:     record.NewFakeRecorder(1000),
		now:     time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
		alive:   map[string]bool{},
		tiers:   map[string]*tierState{},
		podLag:  map[string]int{},
		pods:    map[string]int32{},
		pending: map[string]int{},
		claimed: map[string]bool{},
		wasAdm:  map[string]bool{},
		grace:   map[string]*gate.Grace{},
	}
	t.Cleanup(func() {
		for _, h := range u.herds {
			forgetHerdMetrics(h.Namespace, h.Name)
		}
	})
	// The hub controller runs in the Arbiter cluster, as deploy/hub.yaml does.
	w.r = &Reconciler{Client: c, Reader: c, Scheme: c.Scheme(), Recorder: w.rec, Coord: w.coord, Now: func() time.Time { return w.now }, LocalClusterName: "arbiter"}

	for _, rule := range u.policies[0].Spec.ClusterSpreadConstraint.DistributionRules {
		if effectiveRole(rule.Role) == petsetapi.DCRoleMember {
			w.members = append(w.members, rule.ClusterName)
			w.alive[rule.ClusterName] = true
		}
	}
	for g, fx := range designTiers[unitName] {
		ts := &tierState{fx: fx, leaseDC: activeDC, writable: true}
		ts.leaderless = gate.CampFor(fx.apiGroup, fx.kind) == gate.CampLeaderlessGeoNative
		w.tiers[g] = ts
	}
	for _, h := range u.herds {
		ref := &herdRef{key: client.ObjectKeyFromObject(h), holder: activeDC}
		for _, p := range u.policies {
			if p.Name == h.Spec.PodPlacementPolicy.Name {
				ref.group = groupNameFor(p)
			}
		}
		for _, g := range u.groups {
			if g.Name == ref.group {
				ref.deps = g.Spec.DependsOn
			}
		}
		w.herds = append(w.herds, ref)
	}
	return w
}

func (w *world) herd(name string) *herdRef {
	for _, h := range w.herds {
		if h.key.Name == name {
			return h
		}
	}
	w.t.Fatalf("no herd %q", name)
	return nil
}

func (w *world) cs(h *herdRef) *api.CattleSet {
	w.t.Helper()
	cs := &api.CattleSet{}
	if err := w.c.Get(context.Background(), h.key, cs); err != nil {
		w.t.Fatal(err)
	}
	return cs
}

func (w *world) group(name string) *petsetapi.FailoverGroup {
	w.t.Helper()
	g := &petsetapi.FailoverGroup{}
	if err := w.c.Get(context.Background(), types.NamespacedName{Name: name}, g); err != nil {
		w.t.Fatal(err)
	}
	return g
}

func (w *world) mw(h *herdRef, dc string) *apiworkv1.ManifestWork {
	w.t.Helper()
	mw := &apiworkv1.ManifestWork{}
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: dc, Name: manifestWorkName(w.cs(h))}, mw); err != nil {
		w.t.Fatalf("ManifestWork %s for %s: %v", dc, h.key.Name, err)
	}
	return mw
}

// desired is the replica count the controller put into a site's Deployment.
func (w *world) desired(h *herdRef, dc string) int32 {
	w.t.Helper()
	dep, ok := deploymentFromManifestWork(w.mw(h, dc))
	if !ok {
		w.t.Fatalf("no Deployment for %s in %s", h.key.Name, dc)
	}
	return *dep.Spec.Replicas
}

// hpaFloor is the minReplicas of a site's HorizontalPodAutoscaler, -1 when it has none.
func (w *world) hpaFloor(h *herdRef, dc string) int32 {
	w.t.Helper()
	for _, u := range manifestsOf(w.t, w.mw(h, dc)) {
		if u.GetKind() == "HorizontalPodAutoscaler" {
			hpa := &autoscalingv2.HorizontalPodAutoscaler{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, hpa); err != nil {
				w.t.Fatal(err)
			}
			return *hpa.Spec.MinReplicas
		}
	}
	return -1
}

// trafficObjects returns the site's traffic ManifestWork objects by kind.
func (w *world) trafficObjects(h *herdRef, dc string) map[string]map[string]any {
	w.t.Helper()
	mw := &apiworkv1.ManifestWork{}
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: dc, Name: trafficWorkName(w.cs(h))}, mw); err != nil {
		return nil
	}
	out := map[string]map[string]any{}
	for _, u := range manifestsOf(w.t, mw) {
		out[u.GetKind()] = u.Object
	}
	return out
}

func (w *world) gateSpec(h *herdRef, dc string) (gate.GateSpec, bool) {
	w.t.Helper()
	for _, u := range manifestsOf(w.t, w.mw(h, dc)) {
		if u.GetKind() != "Service" {
			continue
		}
		svc := &core.Service{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, svc); err != nil {
			w.t.Fatal(err)
		}
		raw, present := svc.Annotations[api.GateAnnotation]
		return gate.ParseSpec(raw, present), present
	}
	return gate.GateSpec{}, false
}

// publish writes what dr-controlplane and KubeDB hold: Leases, the data tiers'
// groups, and the DC health Leases.
func (w *world) publish() {
	w.t.Helper()
	ctx := context.Background()
	lease := func(name, holder string) {
		w.coord.leases[name] = LeaseObservation{Found: true, Fresh: true, Holder: holder, Expires: w.now.Add(45 * time.Second), Acquired: w.now.Add(-time.Hour)}
	}
	for _, dc := range w.members {
		if w.alive[dc] {
			w.coord.leases[healthLeaseName(dc)] = LeaseObservation{Found: true, Fresh: true, Holder: dc, Expires: w.now.Add(45 * time.Second)}
		} else {
			w.coord.leases[healthLeaseName(dc)] = LeaseObservation{Found: true, Fresh: false, Holder: dc, Expires: w.now.Add(-time.Minute)}
		}
	}
	for name, ts := range w.tiers {
		g := w.group(name)
		g.Status.ActiveDC = ts.leaseDC
		g.Status.Members = []petsetapi.FailoverGroupMember{{APIGroup: ts.fx.apiGroup, Kind: ts.fx.kind, Namespace: ts.fx.namespace, Name: ts.fx.name, DC: ts.leaseDC, Ready: ts.writable}}
		if err := w.c.Status().Update(ctx, g); err != nil {
			w.t.Fatal(err)
		}
		if !ts.leaderless {
			lease(primaryLeaseName(name), ts.leaseDC)
		}
	}
	for _, h := range w.herds {
		if h.group != "" {
			lease(primaryLeaseName(h.group), h.holder)
		}
	}
}

// groupPhases plays dr-controlplane's FailoverGroup controller for the applications:
// a group is Steady on its Lease holder once the herd's own report says it is ready
// there, and waits for its members otherwise.
func (w *world) groupPhases() {
	w.t.Helper()
	for _, h := range w.herds {
		if h.group == "" {
			continue
		}
		g := w.group(h.group)
		phase := petsetapi.FailoverGroupPhaseWaitingForMembers
		for _, m := range g.Status.Members {
			if m.Kind == api.ResourceKindCattleSet && m.Name == h.key.Name && m.DC == h.holder && m.Ready {
				phase = petsetapi.FailoverGroupPhaseSteady
			}
		}
		g.Status.ActiveDC, g.Status.Phase = h.holder, phase
		if err := w.c.Status().Update(context.Background(), g); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *world) reconcile(h *herdRef) {
	w.t.Helper()
	if _, err := w.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: h.key}); err != nil {
		w.t.Fatalf("Reconcile %s: %v", h.key, err)
	}
}

// feedback plays the work agent and the gate agent of one live spoke: the pods its
// Deployment now has, and the admission the real gate decides from what is true there.
func (w *world) feedback(h *herdRef) {
	w.t.Helper()
	for _, dc := range w.members {
		if !w.alive[dc] {
			continue // a dead spoke reports nothing: the hub keeps its last, stale, feedback
		}
		want := w.desired(h, dc)
		key := h.k(dc)
		have := w.pods[key]
		switch {
		case want < have:
			have = want // scaling down is immediate
		case want > have:
			if w.pending[key] == 0 {
				w.pending[key] = w.podLag[dc]
			}
			if w.pending[key] > 0 {
				w.pending[key]--
			}
			if w.pending[key] == 0 {
				have = want
			}
		}
		w.pods[key] = have

		st := siteState{available: have, pods: have, beat: w.now}
		if spec, gated := w.gateSpec(h, dc); gated {
			st.admission = w.admission(h, dc, spec)
		}
		w.siteFeedback(h, dc, st, have)
	}
}

// admission is the real gate decision: the spec the hub rendered, evaluated against
// the markers, the database Services and the Leases as they are in this DC.
func (w *world) admission(h *herdRef, dc string, spec gate.GateSpec) string {
	obs := make([]gate.TierObservation, len(spec.Tiers))
	for i, t := range spec.Tiers {
		var ts *tierState
		for g, cand := range w.tiers {
			if primaryLeaseName(g) == t.Lease {
				ts = cand
			}
		}
		if ts == nil {
			w.t.Fatalf("the gate names a tier Lease %q the world does not have", t.Lease)
		}
		obs[i] = gate.TierObservation{
			Marker:           gate.Marker{Present: true, ActiveDC: ts.leaseDC, Renew: w.now.Add(-2 * time.Second), Quiesce: ts.quiesce},
			PrimaryReady:     ts.writable && ts.leaseDC == dc,
			AnyInstanceReady: w.alive[dc],
		}
	}
	key := h.k(dc)
	if w.grace[key] == nil {
		w.grace[key] = &gate.Grace{}
	}
	d := gate.Evaluate(spec, obs, gate.TierObservation{}, dc, w.wasAdm[key], w.grace[key], w.now)
	w.wasAdm[key] = d.Admit
	return d.Reason
}

// siteFeedback is the harness's siteUp for any herd, with the pod count and the
// revision the spoke runs (it tracks the ManifestWork).
func (w *world) siteFeedback(h *herdRef, dc string, st siteState, pods int32) {
	w.t.Helper()
	ctx := context.Background()
	mw := w.mw(h, dc)
	conds := []metav1.Condition{
		{Type: apiworkv1.WorkApplied, Status: metav1.ConditionTrue, Reason: "Applied", LastTransitionTime: metav1.Now()},
		{Type: apiworkv1.WorkAvailable, Status: metav1.ConditionTrue, Reason: "Available", LastTransitionTime: metav1.Now()},
	}
	i := func(n string, v int64) apiworkv1.FeedbackValue {
		return apiworkv1.FeedbackValue{Name: n, Value: apiworkv1.FieldValue{Type: apiworkv1.Integer, Integer: ptr.To(v)}}
	}
	s := func(n, v string) apiworkv1.FeedbackValue {
		return apiworkv1.FeedbackValue{Name: n, Value: apiworkv1.FieldValue{Type: apiworkv1.String, String: ptr.To(v)}}
	}
	vals := []apiworkv1.FeedbackValue{
		i(feedbackReady, int64(pods)), i(feedbackUpdated, int64(pods)), i(feedbackAvailable, int64(pods)),
		i(feedbackReplicas, int64(pods)), i(feedbackGeneration, 1), i(feedbackObservedGeneration, 1),
	}
	if dep, ok := deploymentFromManifestWork(mw); ok {
		vals = append(vals, s(feedbackSpokeRevision, dep.Labels[api.RevisionLabel]))
		// What the work agent reads of the live Deployment for the ownership move: its
		// instance, its count (the played agent applies the count the hub rendered, as
		// the rest of this world does), and the claim manager's entry once the work
		// is applied by it.
		if dep.Spec.Replicas != nil {
			vals = append(vals, i(feedbackSpecReplicas, int64(*dep.Spec.Replicas)))
		}
		vals = append(vals, s(feedbackUID, "uid-"+h.key.Name+"-"+dc))
		if usesClaimManager(mw) {
			w.claimed[h.k(dc)] = true
		}
		if w.claimed[h.k(dc)] {
			vals = append(vals, s(feedbackReplicasClaim, "Apply"))
		}
	}
	if st.admission != "" {
		vals = append(vals, s(feedbackAdmission, st.admission), s(feedbackHeartbeat, st.beat.UTC().Format(time.RFC3339)))
	}
	mw.Status.Conditions = conds
	mw.Status.ResourceStatus.Manifests = []apiworkv1.ManifestCondition{{StatusFeedbacks: apiworkv1.StatusFeedbackResult{Values: vals}}}
	if err := w.c.Status().Update(ctx, mw); err != nil {
		w.t.Fatal(err)
	}
	// The deps ManifestWork is applied.
	dmw := &apiworkv1.ManifestWork{}
	if err := w.c.Get(ctx, types.NamespacedName{Namespace: dc, Name: depsWorkName(w.cs(h))}, dmw); err == nil {
		dmw.Status.Conditions = conds[:1]
		if err := w.c.Status().Update(ctx, dmw); err != nil {
			w.t.Fatal(err)
		}
	}
}

// step is one pass of the whole system, 15 simulated seconds long: the world
// publishes, the hub reconciles, the spokes report, the hub reconciles again.
func (w *world) step() {
	w.t.Helper()
	w.publish()
	for _, h := range w.herds {
		w.reconcile(h)
	}
	for _, h := range w.herds {
		w.feedback(h)
	}
	w.groupPhases()
	for _, h := range w.herds {
		w.reconcile(h)
	}
	w.now = w.now.Add(15 * time.Second)
}

func (w *world) steps(n int) {
	w.t.Helper()
	for i := 0; i < n; i++ {
		w.step()
	}
}

// settle runs until the system is quiet: a few passes, enough for every ordering
// the controller has (a Lease, a report, a phase).
func (w *world) settle() { w.steps(6) }

// start brings a freshly created herd to its steady state.
func (w *world) start() {
	w.t.Helper()
	w.settle()
}

func (w *world) serving(h *herdRef) []string {
	cs := w.cs(h)
	out := make([]string, 0, len(cs.Status.ServingDCs))
	out = append(out, cs.Status.ServingDCs...)
	sort.Strings(out)
	return out
}

// traffic is where requests can actually be answered: a site whose Service is
// admitted and that has pods. It is the ground truth the hub's servingDCs is checked against.
func (w *world) traffic(h *herdRef) []string {
	var out []string
	for _, dc := range w.members {
		if !w.alive[dc] {
			continue
		}
		spec, gated := w.gateSpec(h, dc)
		admitted := !gated
		if gated {
			admitted = w.wasAdm[h.k(dc)] && spec.Mode != gate.GateModeClosed
		}
		if admitted && w.pods[h.k(dc)] > 0 {
			out = append(out, dc)
		}
	}
	sort.Strings(out)
	return out
}

func (w *world) kill(dc string) {
	w.alive[dc] = false
	for _, h := range w.herds {
		delete(w.wasAdm, h.k(dc))
	}
}

func (w *world) revive(dc string) {
	w.alive[dc] = true
	// The pods of the returning DC follow its ManifestWork once the work agent is back.
}

// failoverTo is dr-controlplane's unplanned failover of everything that was active on
// the dead DC: the Leases move first (the database is not writable yet), the herds'
// Leases follow their dependencies.
func (w *world) moveLeases(from, to string) {
	for _, ts := range w.tiers {
		if !ts.leaderless && ts.leaseDC == from {
			ts.leaseDC, ts.writable = to, false
		}
	}
	for _, h := range w.herds {
		if h.holder != from {
			continue
		}
		moves := len(h.deps) == 0
		for _, d := range h.deps {
			if ts := w.tiers[d]; ts != nil && ts.leaseDC == to {
				moves = true
			}
		}
		if moves {
			h.holder = to
		}
	}
}

// writable is KubeDB finishing the promotion on a DC.
func (w *world) writable(dc string) {
	for _, ts := range w.tiers {
		if ts.leaseDC == dc {
			ts.writable = true
		}
	}
}

// requireDesired fails unless every named site has exactly this replica count.
func (w *world) requireDesired(what string, h *herdRef, want map[string]int32) {
	w.t.Helper()
	for dc, n := range want {
		if got := w.desired(h, dc); got != n {
			w.t.Errorf("%s: %s in %s is rendered with %d replicas, want %d", what, h.key.Name, dc, got, n)
		}
	}
}

func (w *world) requireServing(what string, h *herdRef, want ...string) {
	w.t.Helper()
	sort.Strings(want)
	if got := w.serving(h); fmt.Sprint(got) != fmt.Sprint(want) {
		w.t.Errorf("%s: %s status.servingDCs = %v, want %v", what, h.key.Name, got, want)
	}
	if got := w.traffic(h); fmt.Sprint(got) != fmt.Sprint(want) && fmt.Sprint(want) != "[]" {
		w.t.Errorf("%s: %s answers requests from %v, want %v", what, h.key.Name, got, want)
	}
}

func (w *world) requireCond(what string, h *herdRef, cond string, status metav1.ConditionStatus) {
	w.t.Helper()
	for _, c := range w.cs(h).Status.Conditions {
		if c.Type == cond {
			if c.Status != status {
				w.t.Errorf("%s: %s condition %s = %s (%s), want %s", what, h.key.Name, cond, c.Status, c.Reason, status)
			}
			return
		}
	}
	w.t.Errorf("%s: %s has no condition %s", what, h.key.Name, cond)
}

func (w *world) member(h *herdRef) *petsetapi.FailoverGroupMember {
	for _, m := range w.group(h.group).Status.Members {
		if m.APIGroup == api.GroupName && m.Kind == api.ResourceKindCattleSet && m.Name == h.key.Name {
			m := m
			return &m
		}
	}
	return nil
}
