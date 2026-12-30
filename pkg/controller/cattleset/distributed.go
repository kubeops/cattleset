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
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
	apiworkv1 "open-cluster-management.io/api/work/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// DefaultHeartbeatStaleAfter is how old a site's admission heartbeat may look
	// on the hub before the gate agent is considered gone.
	//
	// The hub never sees the heartbeat directly: the OCM work agent copies it into
	// the ManifestWork's status feedback on its own status sync period (about 60 s
	// on the lab's v1.3.1 agent), and the gate agent rewrites it every 20 s. Seen
	// from the hub, a healthy heartbeat is therefore up to sync period plus 20 s
	// old (104 s measured on the lab). The old 60 s bound made GateAgentStale flap
	// with every agent running, and every flap read the serving site as not
	// admitted and its member as not ready. Admission itself is spoke-local and
	// never depends on this bound; it only decides how soon the hub notices a dead
	// agent.
	DefaultHeartbeatStaleAfter = 180 * time.Second
	// minRequeue and maxRequeue bound the timer that re-reads Leases for expiry.
	minRequeue = 2 * time.Second
	maxRequeue = 30 * time.Second
)

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reconciler) heartbeatStaleAfter() time.Duration {
	if r.HeartbeatStaleAfter > 0 {
		return r.HeartbeatStaleAfter
	}
	return DefaultHeartbeatStaleAfter
}

func (r *Reconciler) lease(ctx context.Context, name string) LeaseObservation {
	if r.Coord == nil {
		return LeaseObservation{}
	}
	return r.Coord.Lease(ctx, name)
}

// siteView is one Member site as the hub sees it: its desired state, the
// ManifestWork feedback, and the health and admission derived from it.
type siteView struct {
	Site SiteDesired
	// Feedback is what the ManifestWork reported, zeroed when the site is not
	// healthy: a dead spoke's feedback keeps its last value forever, and must
	// never be read as ready (review R3, G7).
	Feedback siteFeedback
	Health   Health
	// HealthExpired is when the DC's health Lease expired, zero unless it is
	// HealthDead with a known deadline.
	HealthExpired time.Time
	Healthy       bool
	// Admitted is the Service selecting endpoints: the agent said Admitted and its
	// heartbeat is fresh, or the herd has no gate and the site has pods.
	Admitted        bool
	AdmissionReason string
	HeartbeatStale  bool
	DepsApplied     bool
	// WhyUnhealthy says what keeps the site from being healthy, or "" when it is.
	WhyUnhealthy string
	ManifestWork *apiworkv1.ManifestWork
	depsWork     *apiworkv1.ManifestWork
}

// reconcileDistributed renders one ManifestWork per Member site, decides capacity
// and admission, takes part in the FailoverGroup ordering, and projects the
// result into status.
func (r *Reconciler) reconcileDistributed(ctx context.Context, cs *api.CattleSet) (ctrl.Result, error) {
	log := klog.FromContext(ctx)
	if !cs.DeletionTimestamp.IsZero() {
		return r.finalizeDistributed(ctx, cs)
	}
	if !controllerutil.ContainsFinalizer(cs, api.CleanupFinalizer) {
		controllerutil.AddFinalizer(cs, api.CleanupFinalizer)
		if err := r.Update(ctx, cs); err != nil {
			return ctrl.Result{}, err
		}
	}

	// A herd that rolls on a synced change carries the hash of its synced data on
	// its pod template. It is stamped on this reconcile's copy only: the status
	// write below goes to the status subresource, so the stored spec is untouched.
	if cs.Spec.RolloutOnSyncChange {
		if err := r.stampSyncHash(ctx, cs); err != nil {
			return ctrl.Result{}, err
		}
	}

	pp, err := r.resolvePlacementPolicy(ctx, cs)
	if err != nil {
		return ctrl.Result{}, err
	}
	if pp == nil || pp.Spec.ClusterSpreadConstraint == nil {
		// The webhook rejects this at admission; if it slips through, render nothing
		// rather than an empty herd, and say so.
		setCond(cs, r.now(), api.ConditionOrderingConfigured, false, "PlacementPolicyMissing", "the referenced PlacementPolicy does not exist or has no clusterSpreadConstraint")
		return ctrl.Result{RequeueAfter: maxRequeue}, r.Status().Update(ctx, cs)
	}
	rules := pp.Spec.ClusterSpreadConstraint.DistributionRules
	members := memberClusters(rules)
	memberSet := map[string]bool{}
	for _, m := range members {
		memberSet[m] = true
	}
	now := r.now()

	// What the hub knows about ordering, and what the coordination plane says.
	groupName := groupNameFor(pp)
	ord, err := r.resolveOrdering(ctx, cs, groupName)
	if err != nil {
		return ctrl.Result{}, err
	}
	var appObs LeaseObservation
	if groupName != "" {
		appObs = r.lease(ctx, primaryLeaseName(groupName))
	}
	var depObs []LeaseObservation
	for _, dg := range foundDepGroups(ord) {
		depObs = append(depObs, r.lease(ctx, primaryLeaseName(dg.Name)))
	}
	health := map[string]LeaseObservation{}
	for _, m := range members {
		health[m] = r.lease(ctx, healthLeaseName(m))
	}

	// Posture and gate. The derived mode tightens by itself and never loosens.
	specChanged := cs.Status.ObservedGeneration != cs.Generation
	d := deriveGate(cs, ord, priorDerivedMode(cs), specChanged)

	views := r.readSiteViews(ctx, cs, members, health, d.Gate != nil, groupName != "", now)

	prev := previousSites(cs)
	in := postureInput(cs, rules, d.Mode)
	in.Stale = staleMembers(health)
	in.Previous = prev
	if d.Mode == api.CattleModeActiveActive {
		in.Stale = holdSurgeWhileRecovering(cs, in, members, in.Stale, views, d.Gate != nil)
	}
	hold := false
	if d.Mode == api.CattleModeActivePassive {
		admitted := map[string]bool{}
		for c, v := range views {
			admitted[c] = v.Admitted
		}
		in.Active, hold = activeSet(members, appObs, depObs, admitted, prev, ord.Group)
		// A planned switchover waits for capacity on its target before it asks for
		// the Lease, so the target must be scaled up first. Without a data
		// dependency nothing else would do it, and a cold standby never became
		// ready. Capacity only: admission stays with the target's gate agent.
		if t := switchoverTarget(cs, members); t != "" {
			in.Active[t] = true
		}
		in.Previous = prev
		in.Hold = hold
		if appObs.HolderKnown() {
			in.Holder = appObs.Holder
		}
	}
	desired := ComputePosture(in)

	// Capacity is decided; from here on the hub's view of admission is corrected
	// for the feedback lag after a gated Lease moved.
	settling := false
	if d.Gate != nil {
		leases := map[string]LeaseObservation{}
		if groupName != "" {
			leases[primaryLeaseName(groupName)] = appObs
		}
		for i, dg := range foundDepGroups(ord) {
			leases[primaryLeaseName(dg.Name)] = depObs[i]
		}
		for _, name := range gateLeases(d.Gate) {
			if _, ok := leases[name]; !ok {
				leases[name] = r.lease(ctx, name)
			}
		}
		settling = settleAdmission(views, d.Gate, leases)
	}

	// Distribution flip (false to true): keep the incumbent site active until
	// every site is ready, so enabling DR under load drops no endpoints.
	incumbent, enabling := r.adoptionState(ctx, cs, in, desired)
	if !enabling {
		setCond(cs, now, api.ConditionAdoptionComplete, true, "AllSitesReady", "every Member site has been ready at its desired count")
	}
	applyAdoption(desired, incumbent, in.Replicas, enabling)

	sites := sortedSites(desired)
	for i := range sites {
		if v, ok := views[sites[i].ClusterName]; ok {
			v.Site = sites[i]
			views[sites[i].ClusterName] = v
		}
	}

	// Rollout sequencing. A paused herd, a switchover or an unsettled failover
	// holds template propagation; capacity and admission are never held.
	holdReason := rolloutHoldReason(cs, ord)
	if holdReason == holdSwitchover && r.handoffKnownUnsupported(cs) {
		// The switchover cannot finish (the FailoverGroup CRD cannot carry the
		// handoff request), and dr-controlplane re-requests it every time it
		// times out: holding for it would freeze rollouts for good. The serving
		// site can then change only by failover, as when no switchover runs.
		holdReason = ""
	}
	if holdReason == "" && settling {
		holdReason = holdAdmissionSettling
	}
	maxUnavailable := r.maxUnavailableOf(cs)
	rollSites := r.gatherRolloutSites(cs, sites, views)
	// A pilot-light standby would converge at once on a template it never ran. With
	// standbyCanary it is judged at one replica instead, so the serving site waits
	// until the new template has a pod available in the standby.
	canary := wantCanaries(cs, d.Mode, sites, views, rollSites)
	for i := range rollSites {
		if canary[rollSites[i].ClusterName] {
			rollSites[i].Desired = 1
		}
	}
	plan := rolloutPlan(cs.Spec.RolloutOrder, maxUnavailable, rollSites, holdReason != "")
	canaryRunning := map[string]bool{}

	servingDC := firstAdmitted(views, members)
	// The GSLB primary is where traffic is admitted now; while no site is
	// admitted (mid-move) it stays on the herd's Lease holder rather than being
	// rendered empty, which k8gb's failover strategy does not accept.
	primaryDC := servingDC
	if primaryDC == "" && appObs.HolderKnown() {
		primaryDC = appObs.Holder
	}
	var depsErr error
	missing := map[syncRef]bool{}
	refused := map[string]bool{}
	for _, site := range sites {
		if site.Role != petsetapi.DCRoleMember {
			continue
		}
		v := views[site.ClusterName]
		// Dependencies first: the workload cannot start without them.
		allowUpdate := plan[site.ClusterName]
		res, err := r.applyDeps(ctx, cs, site.ClusterName, v.depsWork)
		if err != nil {
			depsErr = err
		} else {
			for _, m := range res.Missing {
				missing[m] = true
			}
			for _, why := range res.Refused {
				refused[why] = true
			}
		}
		// A herd that rolls on a synced change must not start new pods before the
		// spoke has applied the copies they will read: the template waits, like
		// any held rollout, until the work agent reports the current generation.
		if cs.Spec.RolloutOnSyncChange && allowUpdate && (err != nil || !depsCurrent(res.Work)) {
			allowUpdate = false
		}
		// The canary starts only when the template is allowed to move, and a started
		// one is kept while the rollout is held: its pod is the evidence.
		target := siteRevision(cs, site.ClusterName)
		runCanary := canary[site.ClusterName] && (allowUpdate || v.hubRevision() == target)
		if runCanary {
			canaryRunning[site.ClusterName] = true
			if v.hubRevision() != target {
				r.event(cs, core.EventTypeNormal, "StandbyCanaryStarted", fmt.Sprintf("running one replica of the new template in standby %s before the serving site takes it", site.ClusterName))
			}
		}
		if err := r.applySiteManifestWork(ctx, cs, site, d.Gate, d.Mode, primaryDC, allowUpdate, runCanary, v); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.pruneManifestWorks(ctx, cs, memberSet); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.retireHubLocal(ctx, cs, memberSet, servingDC != ""); err != nil {
		log.Error(err, "retiring the hub-local workload")
	}

	// The planned switchover, and what this herd tells its FailoverGroup.
	swPlan := r.handleSwitchover(ctx, cs, ord, appObs, views, members)
	switch {
	case groupName == "" || ord.Group == nil:
	case cs.OwnerReportsMember():
		// The owner reports; an entry left from memberReport Self would keep the group waiting.
		if hasOwnEntry(ord.Group, cs) {
			if err := r.withdrawMember(ctx, cs, groupName); err != nil {
				log.Error(err, "withdrawing the herd's own entry from the FailoverGroup")
			}
		}
	case appObs.HolderKnown():
		if err := r.reportMember(ctx, cs, ord, appObs.Holder, views, swPlan.HandoffTo, now); err != nil {
			if errors.Is(err, ErrHandoffUnsupported) {
				// The report went through without the request. Surface it on the
				// switchover condition and as an event; the switchover then ends
				// by its timeout and the annotation is cleared.
				swPlan.Message = swPlan.Message + "; " + ErrHandoffUnsupported.Error()
				if err != errHandoffStillUnsupported { //nolint:errorlint // identity: only a fresh write records an event
					r.event(cs, core.EventTypeWarning, "HandoffUnsupported", err.Error())
				}
			} else {
				log.Error(err, "reporting to the FailoverGroup")
			}
		}
	}

	stalled, stalledKnown := r.dataTierStalled(ctx, ord)
	r.writeStatus(cs, statusFacts{
		pp: pp, rules: rules, ord: ord, derived: d, appObs: appObs, health: health,
		views: views, sites: sites, hold: hold, swPlan: swPlan,
		rollout: rollSites, rolloutHold: holdReason, maxUnavailable: maxUnavailable, canary: canaryRunning,
		missing: missing, refused: refused, depsErr: depsErr, now: now,
		stalled: stalled, stalledKnown: stalledKnown,
		heartbeatStaleAfter: r.heartbeatStaleAfter(),
	})
	if err := r.Status().Update(ctx, cs); err != nil {
		return ctrl.Result{}, err
	}
	wake := nextWake(now, append(append([]LeaseObservation{appObs}, depObs...), healthList(health)...))
	if len(canaryRunning) > 0 && wake > minRequeue {
		// The canary goes back to zero in the pass after its proof is recorded.
		wake = minRequeue
	}
	return ctrl.Result{RequeueAfter: wake}, nil
}

// holdSwitchover is the rollout hold reason while a planned switchover runs.
const holdSwitchover = "SwitchoverInProgress"

// rolloutHoldReason says why template propagation is held, or "" when it is not.
//
// It holds while the herd is paused, while a planned switchover is under way, and
// while a data tier the herd depends on is moving (a dependency group that is not
// Steady): those are the windows in which the site about to serve may change.
//
// It never holds on the herd's own group phase. The herd's own group is not
// Steady exactly when the herd is not ready, and the most common reason a herd
// is not ready is its own template (a bad image or setting). Holding on that
// would keep the fix from ever reaching the sites, and only deleting the herd
// would recover.
func rolloutHoldReason(cs *api.CattleSet, ord Ordering) string {
	switch {
	case cs.Spec.Paused:
		return "Paused"
	case cs.Annotations[api.AnnSwitchoverTo] != "":
		return holdSwitchover
	}
	for _, dg := range ord.DepGroups {
		if dg.Found && dg.Phase != "" && dg.Phase != petsetapi.FailoverGroupPhaseSteady {
			return "DependencyMoving"
		}
	}
	return ""
}

// memberClusters returns the Member cluster names (a Witness rule is an Arbiter).
func memberClusters(rules []petsetapi.DistributionRule) []string {
	var out []string
	for _, r := range rules {
		if effectiveRole(r.Role) == petsetapi.DCRoleMember {
			out = append(out, r.ClusterName)
		}
	}
	sort.Strings(out)
	return out
}

func healthList(h map[string]LeaseObservation) []LeaseObservation {
	out := make([]LeaseObservation, 0, len(h))
	for _, o := range h {
		out = append(out, o)
	}
	return out
}

// staleMembers marks Members whose health Lease is dead or unreadable: their
// share is absorbed by survivors. (Surge only adds capacity, so over-reporting on
// a read error is the cautious side.) A Member with no health Lease at all is a
// cluster without DC-DR coordination and is treated as healthy.
func staleMembers(health map[string]LeaseObservation) map[string]bool {
	stale := map[string]bool{}
	for c, o := range health {
		if h := o.Health(); h == HealthDead || h == HealthUnknown {
			stale[c] = true
		}
	}
	if len(stale) == 0 {
		return nil
	}
	return stale
}

// previousSurge says whether the previous pass left the herd surged: some Member
// above its base share while another is at or below it. A lost site is fail-static,
// so it stays at its base while the survivors take its share. A sum above replicas
// is not the same thing: a plain scale-down (a user, KEDA) leaves every site above
// its new base, and must not make a site that is merely mid-rollout look lost. The
// bases are the current ones, so a herd resized during a surge keeps its hold as
// long as the survivors are still above the new share.
func previousSurge(prev map[string]SiteDesired, base map[string]int32, members []string) bool {
	above, atOrBelow := false, false
	for _, c := range members {
		if prev[c].Replicas > base[c] {
			above = true
		} else {
			atOrBelow = true
		}
	}
	return above && atOrBelow
}

// holdSurgeWhileRecovering keeps a returning Member counted as lost, so the
// survivors keep the surge they took when it went down, until the Member is
// serving again. Capacity scales down late: the health Lease of a returning DC
// is fresh long before its pods are up (the kubelet restarts them, the work agent
// reports again a minute later), and the survivors carry all the traffic until
// its gate admits. Dropping the surge on the Lease alone cut them back to their
// base share while they were still the only site serving.
//
// A Member is recovering when it is alive but was reported unhealthy on the last
// pass, or when the herd is still surged and the Member is not serving at its
// base share yet (that many available pods, and admitted when there is a gate).
// The surge is what the previous pass rendered, see previousSurge.
func holdSurgeWhileRecovering(cs *api.CattleSet, in PostureInput, members []string, stale map[string]bool, views map[string]siteView, gated bool) map[string]bool {
	prevHealthy := map[string]bool{}
	for _, s := range cs.Status.Sites {
		prevHealthy[s.ClusterName] = s.Healthy
	}
	base := activeActiveBase(in, members)
	surged := previousSurge(in.Previous, base, members)
	var out map[string]bool
	mark := func(c string) {
		if out == nil {
			out = map[string]bool{}
			for k, v := range stale {
				out[k] = v
			}
		}
		out[c] = true
	}
	for _, c := range members {
		if stale[c] {
			continue
		}
		wasDown := false
		if h, known := prevHealthy[c]; known && !h {
			wasDown = true
		}
		v := views[c]
		serving := v.Healthy && v.Feedback.available >= base[c]
		if gated {
			// Admission does not look at pods: a returning DC's agent admits as soon as
			// its local instance is ready, with no application pod up yet.
			serving = serving && v.Admitted
		}
		// A Member the previous pass rendered above its base is a survivor carrying
		// the surge: short of pods is not the same as coming back.
		survivor := in.Previous[c].Replicas > base[c]
		if surged && (wasDown || (!serving && !survivor && base[c] > 0)) {
			mark(c)
		}
	}
	if out == nil {
		return stale
	}
	return out
}

// nextWake is when the reconcile must run again for lack of any event: just after
// the earliest Lease expires. A plain Lease renewal produces no event (it would
// reconcile every herd every few seconds), so expiry is detected by this timer.
func nextWake(now time.Time, obs []LeaseObservation) time.Duration {
	next := maxRequeue
	for _, o := range obs {
		if !o.Found || o.Expires.IsZero() {
			continue
		}
		if d := o.Expires.Sub(now) + time.Second; d > 0 && d < next {
			next = d
		}
	}
	if next < minRequeue {
		next = minRequeue
	}
	return next
}

func firstAdmitted(views map[string]siteView, members []string) string {
	for _, m := range members {
		if views[m].Admitted {
			return m
		}
	}
	return ""
}

func previousSites(cs *api.CattleSet) map[string]SiteDesired {
	out := map[string]SiteDesired{}
	for _, s := range cs.Status.Sites {
		out[s.ClusterName] = SiteDesired{ClusterName: s.ClusterName, Role: s.Role, Posture: s.Posture, Replicas: s.Desired}
	}
	return out
}

func (r *Reconciler) resolvePlacementPolicy(ctx context.Context, cs *api.CattleSet) (*petsetapi.PlacementPolicy, error) {
	if cs.Spec.PodPlacementPolicy == nil {
		return nil, nil
	}
	pp := &petsetapi.PlacementPolicy{}
	if err := r.Get(ctx, client.ObjectKey{Name: cs.Spec.PodPlacementPolicy.Name}, pp); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return pp, nil
}

func postureInput(cs *api.CattleSet, rules []petsetapi.DistributionRule, mode api.CattleMode) PostureInput {
	in := PostureInput{
		Mode:     mode,
		Replicas: valueOr(cs.Spec.Replicas, 1),
		Rules:    rules,
		Surge:    intstr.FromString("100%"),
	}
	in.StandbyReplicas = in.Replicas
	if t := cs.Spec.Topology; t != nil {
		in.StandbyReplicas = valueOr(t.StandbyReplicas, in.Replicas)
		in.Distribution = t.Distribution
		if t.SurgeOnFailover != nil {
			in.Surge = *t.SurgeOnFailover
		}
	}
	return in
}

// applySiteManifestWork renders the site's Deployment, Service, PDB and traffic
// objects, packs them into a ManifestWork, and server-side-applies it to the hub
// with a single field manager.
//
// canary runs one replica of the Deployment in a standby that is at zero: the
// Deployment alone. The HPA and the PDB follow the site's posture count (none at
// zero), and the Service gate is rendered Closed, so the canary never receives
// traffic whatever the data tier says.
func (r *Reconciler) applySiteManifestWork(ctx context.Context, cs *api.CattleSet, site SiteDesired, spec *gate.GateSpec, mode api.CattleMode, primaryDC string, allowUpdate, canary bool, v siteView) error {
	hpa := renderHPA(cs, site)
	raw := siteFeedback{}
	if v.ManifestWork != nil {
		raw = readFeedbackFromMW(v.ManifestWork)
	}
	live := raw.replicas > 0

	// How the Deployment is applied: plainly while the site has no pods, with the
	// ignore rule on replicas once it has, and through the one-time ownership move
	// for a Deployment that an older controller created (replicas_claim.go).
	phase := replicasPlain
	var dec claimDecision
	if hpa != nil && live {
		dec = decideReplicasClaim(claimInput{
			Owner:   v.annotation(api.ReplicasOwnerAnnotation),
			Since:   v.annotationTime(api.ReplicasClaimSinceAnnotation),
			FB:      ifHealthy(v, raw),
			Healthy: v.Healthy,
			Floor:   site.Replicas,
			Now:     r.now(),
		})
		phase = dec.Phase
	}

	rendered := site
	if canary {
		rendered.Replicas = 1
	}
	dep, err := r.siteDeployment(ctx, cs, rendered, allowUpdate, dec.Freeze)
	if err != nil {
		return err
	}
	if phase == replicasClaim {
		n := dec.Replicas
		dep.Spec.Replicas = &n
	}
	objs := []client.Object{dep}

	gateSpec := spec
	if canary && spec != nil {
		gateSpec = closedGate(spec)
	}
	svc, err := renderService(cs, gateSpec)
	if err != nil {
		return err
	}
	if svc != nil {
		objs = append(objs, svc)
	}
	if pdb := renderPDB(cs, site); pdb != nil {
		objs = append(objs, pdb)
	}
	if hpa != nil {
		objs = append(objs, hpa)
	}

	mw, err := buildManifestWork(cs, site, objs, spec != nil, phase)
	if err != nil {
		return err
	}
	// The ownership move's state is carried from the ManifestWork as it is: the
	// apply below owns the annotations, so one left out would be removed.
	ann := map[string]string{}
	if phase == replicasPlain {
		if o := v.annotation(api.ReplicasOwnerAnnotation); o != "" {
			ann[api.ReplicasOwnerAnnotation] = o
		}
	} else {
		if dec.Owner != "" {
			ann[api.ReplicasOwnerAnnotation] = dec.Owner
		}
		if dec.Since != "" {
			ann[api.ReplicasClaimSinceAnnotation] = dec.Since
		}
	}
	if len(ann) > 0 {
		mw.Annotations = ann
	}
	if err := r.Patch(ctx, mw, client.Apply, client.FieldOwner(api.FieldManager), client.ForceOwnership); err != nil {
		return err
	}
	if dec.EventReason != "" {
		r.event(cs, dec.EventType, dec.EventReason, dec.EventMessage)
	}
	return r.applyTrafficWork(ctx, cs, site.ClusterName, mode, primaryDC)
}

// ifHealthy is the site's feedback, or nothing when the site cannot be read: a
// spoke that stopped answering keeps its last values.
func ifHealthy(v siteView, fb siteFeedback) siteFeedback {
	if !v.Healthy {
		return siteFeedback{}
	}
	return fb
}

// annotation reads one annotation of the site's ManifestWork.
func (v siteView) annotation(key string) string {
	if v.ManifestWork == nil {
		return ""
	}
	return v.ManifestWork.Annotations[key]
}

func (v siteView) annotationTime(key string) time.Time {
	t, err := time.Parse(time.RFC3339, v.annotation(key))
	if err != nil {
		return time.Time{}
	}
	return t
}

// hubRevision is the revision the hub last wrote into the site's ManifestWork.
// It is kept even for a site that cannot be read.
func (v siteView) hubRevision() string {
	return v.Feedback.revision
}

// applyTrafficWork applies the site's optional traffic objects (HTTPRoute, k8gb
// Gslb, Istio DestinationRule) in a ManifestWork of their own, or deletes it when there are none.
//
// They are kept out of the site's main ManifestWork on purpose: a site's health
// is read from that work's Applied and Available conditions, and OCM reports
// Applied=False for a whole work when any one manifest cannot be applied (the
// Gateway API or k8gb CRD missing on a spoke, or a rejected object). One optional
// object would then make the site read as unhealthy, so the herd would report
// nothing ready or admitted there.
func (r *Reconciler) applyTrafficWork(ctx context.Context, cs *api.CattleSet, cluster string, mode api.CattleMode, primaryDC string) error {
	var objs []client.Object
	if t := cs.Spec.Traffic; t != nil && t.GSLB != nil && t.HTTPRoute == nil {
		// Herds admitted before the webhook required a route can still carry this.
		// Nothing is rendered for the Gslb (k8gb has nothing to point at), and the
		// herd says so rather than going quiet.
		r.event(cs, core.EventTypeWarning, "GSLBNeedsHTTPRoute", "traffic.gslb needs traffic.httpRoute; no Gslb is rendered")
	}
	if hr := renderHTTPRoute(cs); hr != nil {
		objs = append(objs, hr)
	}
	if gslb := renderGslb(cs, mode, primaryDC); gslb != nil {
		objs = append(objs, gslb)
		// A site that an earlier release gave a legacy-group Gslb keeps it, marked
		// for k8gb's migration, until k8gb reports it migrated. Dropping it from the
		// work earlier would delete it before the canonical object has taken over
		// the host, and a k8gb without the new group would never migrate it, so the
		// legacy object would stay for as long as that is true (the safe side).
		live := &apiworkv1.ManifestWork{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: cluster, Name: trafficWorkName(cs)}, live); err == nil {
			if carried, migrated := legacyGslbCarried(live); carried && !migrated {
				objs = append(objs, legacyGslbFor(gslb))
			}
		}
	}
	if dr := renderDestinationRule(cs); dr != nil {
		objs = append(objs, dr)
	}
	if len(objs) == 0 {
		mw := &apiworkv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Namespace: cluster, Name: trafficWorkName(cs)}}
		return client.IgnoreNotFound(r.Delete(ctx, mw))
	}
	mw, err := buildTrafficManifestWork(cs, cluster, objs)
	if err != nil {
		return err
	}
	return r.Patch(ctx, mw, client.Apply, client.FieldOwner(api.FieldManager), client.ForceOwnership)
}

// applyDeps applies the namespace and the synced objects to one cluster. A failure
// to read a source never removes what the spoke already has.
func (r *Reconciler) applyDeps(ctx context.Context, cs *api.CattleSet, cluster string, existing *apiworkv1.ManifestWork) (depsResult, error) {
	res, err := r.buildDeps(ctx, cs, existing)
	if err != nil {
		return res, err
	}
	mw, err := buildDepsManifestWork(cs, cluster, res.Objects)
	if err != nil {
		return res, err
	}
	if err := r.Patch(ctx, mw, client.Apply, client.FieldOwner(api.FieldManager), client.ForceOwnership); err != nil {
		return res, err
	}
	res.Work = mw
	return res, nil
}

// siteDeployment renders the site's Deployment. When a rollout is holding this
// site back (allowUpdate false) it keeps the pod template and revision the site
// currently runs, so the new template does not reach it yet, while the new
// replica count (posture) still applies: a failover is never held.
//
// freeze keeps the replica count the site's ManifestWork has as well. It is the
// state in which an apply could take the count away (see replicas_claim.go), so the
// Deployment manifest is not to change at all.
func (r *Reconciler) siteDeployment(ctx context.Context, cs *api.CattleSet, site SiteDesired, allowUpdate, freeze bool) (*apps.Deployment, error) {
	dep, err := renderSiteDeployment(cs, site)
	if err != nil {
		return nil, err
	}
	if allowUpdate && !freeze {
		return dep, nil
	}
	mw := &apiworkv1.ManifestWork{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: site.ClusterName, Name: manifestWorkName(cs)}, mw); err != nil {
		return dep, nil // no existing site (first apply): nothing to hold
	}
	old, ok := deploymentFromManifestWork(mw)
	if !ok {
		return dep, nil
	}
	// Hold the old template and revision; keep the new replica count.
	dep.Spec.Template = old.Spec.Template
	if rev, has := old.Labels[api.RevisionLabel]; has {
		dep.Labels[api.RevisionLabel] = rev
	}
	if freeze && old.Spec.Replicas != nil {
		n := *old.Spec.Replicas
		dep.Spec.Replicas = &n
	}
	return dep, nil
}

func (r *Reconciler) maxUnavailableOf(cs *api.CattleSet) int32 {
	if ru := cs.Spec.Strategy.RollingUpdate; ru != nil && ru.MaxUnavailable != nil {
		v, err := intstr.GetScaledValueFromIntOrPercent(ru.MaxUnavailable, int(valueOr(cs.Spec.Replicas, 1)), true)
		if err == nil {
			return int32(v)
		}
	}
	return 1
}

// whyUnhealthy names the first thing that keeps a site from being healthy. An
// expired DC health Lease is the one a person cannot see from the herd: the DC may
// be running, with its clock behind the hub's, so the age is part of the message.
func whyUnhealthy(v siteView, hl LeaseObservation, applied, available, healthOK bool, now time.Time) string {
	switch {
	case !healthOK && v.Health == HealthDead:
		age := ""
		if !hl.Expires.IsZero() && now.After(hl.Expires) {
			age = fmt.Sprintf(" %s ago", now.Sub(hl.Expires).Round(time.Second))
		}
		return "the DC's health Lease expired" + age + " (the DC stopped renewing it; if it is running, check that its clock matches the hub's)"
	case !healthOK:
		return "the DC has no health Lease"
	case v.ManifestWork == nil:
		return "no ManifestWork on the hub for the site"
	case !applied:
		return "the ManifestWork is not applied (the OCM work agent has not reported it)"
	case !available:
		return "the ManifestWork's resources are not available"
	}
	return "unknown"
}

// readSiteViews reads each Member's two ManifestWorks and derives health and
// admission. A site is healthy only if its DC's health Lease is alive, and its
// ManifestWork is Applied and Available. An unhealthy site reports zero: feedback
// from a spoke that stopped answering keeps its last values, and counting them
// would report a dead DC as ready.
func (r *Reconciler) readSiteViews(ctx context.Context, cs *api.CattleSet, members []string, health map[string]LeaseObservation, gated, hasGroup bool, now time.Time) map[string]siteView {
	out := make(map[string]siteView, len(members))
	for _, c := range members {
		v := siteView{Health: health[c].Health()}
		if v.Health == HealthDead {
			v.HealthExpired = health[c].Expires
		}
		mw := &apiworkv1.ManifestWork{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: c, Name: manifestWorkName(cs)}, mw); err == nil {
			v.ManifestWork = mw
		}
		dmw := &apiworkv1.ManifestWork{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: c, Name: depsWorkName(cs)}, dmw); err == nil {
			v.depsWork = dmw
			v.DepsApplied = depsApplied(dmw)
		}

		// A cluster with no health Lease at all is one without DC-DR coordination;
		// that is only acceptable for a herd that has no group to follow.
		healthOK := v.Health == HealthAlive || (v.Health == HealthAbsent && !hasGroup)
		applied := mw.Name != "" && meta.IsStatusConditionTrue(mw.Status.Conditions, apiworkv1.WorkApplied)
		available := mw.Name != "" && meta.IsStatusConditionTrue(mw.Status.Conditions, apiworkv1.WorkAvailable)
		v.Healthy = v.ManifestWork != nil && applied && available && healthOK
		if !v.Healthy {
			v.WhyUnhealthy = whyUnhealthy(v, health[c], applied, available, healthOK, now)
		}

		if v.ManifestWork != nil {
			fb := readFeedbackFromMW(v.ManifestWork)
			if v.Healthy {
				v.Feedback = fb
			} else {
				v.Feedback = siteFeedback{revision: fb.revision}
			}
		}

		switch {
		case !v.Healthy:
			v.AdmissionReason = "Unknown"
		case !gated:
			v.Admitted = v.Feedback.available > 0
			if v.Admitted {
				v.AdmissionReason = gate.ReasonAdmitted
			} else {
				v.AdmissionReason = "NoPods"
			}
		default:
			fresh := !v.Feedback.heartbeat.IsZero() && now.Sub(v.Feedback.heartbeat) <= r.heartbeatStaleAfter()
			v.HeartbeatStale = !fresh
			switch {
			case !fresh:
				v.AdmissionReason = "Unknown"
			case v.Feedback.admission == gate.ReasonAdmitted:
				v.Admitted, v.AdmissionReason = true, gate.ReasonAdmitted
			default:
				v.AdmissionReason = nonEmpty(v.Feedback.admission, "Unknown")
			}
		}
		out[c] = v
	}
	return out
}

// gatherRolloutSites builds the rollout view of every Member site.
func (r *Reconciler) gatherRolloutSites(cs *api.CattleSet, sites []SiteDesired, views map[string]siteView) []rolloutSite {
	var out []rolloutSite
	for _, site := range sites {
		if site.Role != petsetapi.DCRoleMember {
			continue
		}
		v := views[site.ClusterName]
		// The current revision is what the spoke's Deployment carries, once its
		// controller has observed that spec. The ManifestWork's own copy is only
		// what the hub asked for; trusting it let the next site move before the
		// previous one had rolled. Unknown reads as not converged: a rollout that
		// waits is safe, one that advances on a guess is not.
		rs := rolloutSite{
			ClusterName:    site.ClusterName,
			Posture:        site.Posture,
			Desired:        site.Replicas,
			Admitted:       v.Admitted,
			TargetRevision: siteRevision(cs, site.ClusterName),
			Updated:        v.Feedback.updated,
			Available:      v.Feedback.available,
			Replicas:       v.Feedback.replicas,
			Unreachable:    dcDownFor(v, r.now(), rolloutSkipDownAfter),
		}
		if fb := v.Feedback; fb.generation > 0 && fb.observedGeneration >= fb.generation {
			rs.CurrentRevision = fb.spokeRevision
			rs.ProgressReason = fb.progressing
		}
		out = append(out, rs)
	}
	return out
}

// siteFeedback is what a site's ManifestWork reports.
type siteFeedback struct {
	ready, updated, available int32
	// replicas is every pod of the site's Deployment, old revisions included.
	replicas int32
	// revision is the revision the hub last wrote into the site's ManifestWork.
	revision string
	// spokeRevision, generation and observedGeneration are read from the spoke's
	// Deployment: the revision it carries and whether its controller has seen
	// its latest spec. Only these say what the site really runs.
	spokeRevision string
	// progressing is the reason of the spoke Deployment's Progressing condition.
	progressing                    string
	generation, observedGeneration int64
	// admission and heartbeat are the gate agent's scalar annotations, projected
	// back by a JSONPath feedback rule on the Service.
	admission string
	heartbeat time.Time

	// uid is the spoke Deployment instance, specReplicas its spec.replicas, and
	// replicasClaimed whether the claim manager's entry is in its managedFields.
	// hasSpecReplicas tells a count of zero from a count not reported yet.
	uid             string
	specReplicas    int32
	hasSpecReplicas bool
	replicasClaimed bool
}

// readSiteFeedback pulls a site's rollout aggregates from its ManifestWork
// status feedback. A missing ManifestWork reads as zeros.
func (r *Reconciler) readSiteFeedback(ctx context.Context, cs *api.CattleSet, cluster string) siteFeedback {
	mw := &apiworkv1.ManifestWork{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: cluster, Name: manifestWorkName(cs)}, mw); err != nil {
		return siteFeedback{}
	}
	return readFeedbackFromMW(mw)
}

// readFeedbackFromMW parses the rollout aggregates, the applied revision and the
// gate agent's admission annotations from a ManifestWork.
func readFeedbackFromMW(mw *apiworkv1.ManifestWork) siteFeedback {
	var fb siteFeedback
	if dep, ok := deploymentFromManifestWork(mw); ok {
		fb.revision = dep.Labels[api.RevisionLabel]
	}
	for _, m := range mw.Status.ResourceStatus.Manifests {
		for _, v := range m.StatusFeedbacks.Values {
			switch {
			case v.Value.Integer != nil:
				switch v.Name {
				case feedbackReady:
					fb.ready = int32(*v.Value.Integer)
				case feedbackUpdated:
					fb.updated = int32(*v.Value.Integer)
				case feedbackAvailable:
					fb.available = int32(*v.Value.Integer)
				case feedbackReplicas:
					fb.replicas = int32(*v.Value.Integer)
				case feedbackGeneration:
					fb.generation = *v.Value.Integer
				case feedbackObservedGeneration:
					fb.observedGeneration = *v.Value.Integer
				case feedbackSpecReplicas:
					fb.specReplicas, fb.hasSpecReplicas = int32(*v.Value.Integer), true
				}
			case v.Value.String != nil:
				switch v.Name {
				case feedbackSpokeRevision:
					fb.spokeRevision = *v.Value.String
				case feedbackProgressing:
					fb.progressing = *v.Value.String
				case feedbackUID:
					fb.uid = *v.Value.String
				case feedbackReplicasClaim:
					fb.replicasClaimed = *v.Value.String != ""
				case feedbackAdmission:
					fb.admission = *v.Value.String
				case feedbackHeartbeat:
					if t, err := time.Parse(time.RFC3339, *v.Value.String); err == nil {
						fb.heartbeat = t
					}
				}
			}
		}
	}
	return fb
}

// setCond records a condition, stamped with the reconciler's clock (not the wall
// clock) so a bound measured from a transition, like the switchover timeout, uses
// the same time as everything else the controller decides.
func setCond(cs *api.CattleSet, at time.Time, condType string, ok bool, reason, message string) {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&cs.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             nonEmpty(reason, "Unknown"),
		Message:            message,
		ObservedGeneration: cs.Generation,
		LastTransitionTime: metav1.NewTime(at),
	})
}

func setUnknownCond(cs *api.CattleSet, at time.Time, condType, reason, message string) {
	meta.SetStatusCondition(&cs.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             metav1.ConditionUnknown,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: cs.Generation,
		LastTransitionTime: metav1.NewTime(at),
	})
}

func sortedSites(desired map[string]SiteDesired) []SiteDesired {
	out := make([]SiteDesired, 0, len(desired))
	for _, sd := range desired {
		out = append(out, sd)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ClusterName < out[j].ClusterName })
	return out
}

func valueOr(p *int32, fallback int32) int32 {
	if p == nil {
		return fallback
	}
	return *p
}

// postureFlipped reports whether the primary DC moved between two known holders
// (a realized failover). A first observation (empty prior) or a loss of the
// Lease (empty holder) is not counted as a flip.
func postureFlipped(prior, holder string) bool {
	return prior != "" && holder != "" && prior != holder
}

// switchoverTarget is the Member DC a planned switchover is moving to, or "" when
// none is requested, it is being aborted, or the target is not a Member.
func switchoverTarget(cs *api.CattleSet, members []string) string {
	target := cs.Annotations[api.AnnSwitchoverTo]
	if _, abort := cs.Annotations[api.AnnSwitchoverAbort]; abort || target == "" {
		return ""
	}
	for _, m := range members {
		if m == target {
			return target
		}
	}
	return ""
}

// rolloutSkipDownAfter is how long a DC's health Lease must have been expired
// before a rollout steps past it. A short hub-to-spoke blip must not reorder a
// rollout: the serving site would otherwise take a template the standby has not
// proven.
const rolloutSkipDownAfter = 5 * time.Minute

// dcDownFor reports whether the site's DC has been down (its health Lease expired,
// not merely unreadable) for longer than d.
func dcDownFor(v siteView, now time.Time, d time.Duration) bool {
	return v.Health == HealthDead && !v.HealthExpired.IsZero() && now.Sub(v.HealthExpired) > d
}
