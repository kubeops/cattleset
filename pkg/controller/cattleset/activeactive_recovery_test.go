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

	"k8s.io/utils/ptr"
)

// activeActiveHerd is a database-free herd over two Member DCs, six replicas.
func activeActiveHerd(t *testing.T) *harness {
	h := newHarness(t, "spoke-1", "spoke-1")
	g := h.group("orders-app")
	g.Spec.DependsOn = nil
	if err := h.c.Update(ctx, g); err != nil {
		t.Fatal(err)
	}
	cs := h.cs()
	cs.Spec.Topology = &api.CattleTopology{Mode: api.CattleModeActiveActive}
	cs.Spec.RolloutOrder = api.CattleRolloutOneSiteAtATime
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.leaseHeld("primary-dc-orders-app", "spoke-1")
	h.dcHealthy("spoke-1", "spoke-2")
	h.reconcile()
	h.siteUp("spoke-1", siteState{available: 3, pods: 3})
	h.siteUp("spoke-2", siteState{available: 3, pods: 3})
	h.reconcile()
	return h
}

func (h *harness) wantDesired(what string, a, b int32) {
	h.t.Helper()
	if x, y := h.desired("spoke-1"), h.desired("spoke-2"); x != a || y != b {
		h.t.Fatalf("%s: desired spoke-1/spoke-2 = %d/%d, want %d/%d", what, x, y, a, b)
	}
}

// Capacity scales down late. When a lost DC comes back, its health Lease is fresh
// long before its pods serve, and the survivor carries all the traffic until they
// do: it must keep its surge until the returning site is serving at its share.
func TestActiveActiveSurgeStaysUntilTheReturningSiteServes(t *testing.T) {
	h := activeActiveHerd(t)
	h.wantDesired("steady", 3, 3)

	h.now = h.now.Add(2 * time.Minute)
	h.dcDead("spoke-1")
	h.reconcile()
	h.wantDesired("spoke-1 lost: the survivor absorbs its share", 3, 6)

	// The DC returns. Its Lease is fresh; its ManifestWork still carries the
	// feedback of the pods it had before it went down.
	h.now = h.now.Add(5 * time.Minute)
	h.dcHealthy("spoke-1", "spoke-2")
	h.reconcile()
	h.wantDesired("spoke-1 back, work agent not reporting yet", 3, 6)

	// Its pods are restarting.
	h.siteUp("spoke-1", siteState{available: 0, pods: 3})
	h.reconcile()
	h.wantDesired("spoke-1 back, pods not ready", 3, 6)

	// Two of three are ready: still below its share.
	h.siteUp("spoke-1", siteState{available: 2, pods: 3})
	h.reconcile()
	h.wantDesired("spoke-1 below its share", 3, 6)

	h.siteUp("spoke-1", siteState{available: 3, pods: 3})
	h.reconcile()
	h.wantDesired("spoke-1 serving at its share: the surge is released", 3, 3)
}

// A herd that never lost a site has nothing to hold, whatever its readiness.
func TestActiveActiveWithoutASurgeHoldsNothing(t *testing.T) {
	h := activeActiveHerd(t)
	h.siteUp("spoke-2", siteState{available: 0, pods: 3})
	h.reconcile()
	h.wantDesired("a site that is not ready, but nobody was lost", 3, 3)
}

// A hub that is itself a Member (two clusters, the hub on one of them) adopts the
// local Deployment when distribution is turned on. That protection must end with
// the enablement: a later site that is merely not ready (a rollout, a scale-up)
// must not pull the local site back up to full replicas.
func TestAdoptionEndsWhenEveryoneHasBeenReadyOnce(t *testing.T) {
	h := steady(t)
	h.r.LocalClusterName = "spoke-1"
	h.siteUp("spoke-1", siteState{available: 6, pods: 6, admission: "Admitted", beat: h.now})
	h.siteUp("spoke-2", siteState{available: 3, pods: 3, admission: "NotActiveHere", beat: h.now})
	h.reconcile()
	if c := h.cond(api.ConditionAdoptionComplete); c == nil || c.Status != "True" {
		t.Fatalf("every site is ready at its count, adoption must be complete: %+v", c)
	}

	// DC B takes over; it is only partly ready while it scales up.
	h.now = h.now.Add(time.Minute)
	h.leaseHeld("primary-dc-orders-app", "spoke-2")
	h.leaseHeld("primary-dc-pg-docs", "spoke-2")
	h.setDepActive("spoke-2")
	g := h.group("orders-app")
	g.Status.Phase, g.Status.ActiveDC = "Steady", "spoke-2"
	if err := h.c.Status().Update(ctx, g); err != nil {
		t.Fatal(err)
	}
	h.siteUp("spoke-2", siteState{available: 4, pods: 4, admission: "Admitted", beat: h.now})
	h.siteUp("spoke-1", siteState{available: 6, pods: 6, admission: "NotActiveHere", beat: h.now})
	h.reconcile()
	h.wantDesired("A is the local incumbent but adoption is over", 3, 6)
}

// A plain scale-down of a healthy herd (a user, KEDA) leaves every site above its
// new base share. It is not a surge, so a site that is mid-rollout (fewer available
// pods than its new share) must not be treated as lost and make the other surge.
func TestActiveActiveScaleDownIsNotASurge(t *testing.T) {
	h := activeActiveHerd(t)
	h.wantDesired("steady", 3, 3)

	h.siteUp("spoke-2", siteState{available: 1, pods: 3}) // mid-rollout
	cs := h.cs()
	cs.Spec.Replicas = ptr.To[int32](4)
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.wantDesired("scaled down 6 to 4 while spoke-2 is below its new share", 2, 2)
}

// A genuine surge survives a change of replicas made during it, as long as the
// survivor is still above its new share.
func TestActiveActiveSurgeSurvivesAScaleUpDuringIt(t *testing.T) {
	h := activeActiveHerd(t)
	h.now = h.now.Add(2 * time.Minute)
	h.dcDead("spoke-1")
	h.reconcile()
	h.wantDesired("spoke-1 lost", 3, 6)

	h.now = h.now.Add(5 * time.Minute)
	h.dcHealthy("spoke-1", "spoke-2")
	h.siteUp("spoke-1", siteState{available: 0, pods: 3})
	cs := h.cs()
	cs.Spec.Replicas = ptr.To[int32](8) // new shares 4 and 4, the survivor runs 6
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.desired("spoke-2"); got <= 4 {
		t.Fatalf("the surge was dropped while spoke-1 is not serving: spoke-2 desired %d, want above its share of 4", got)
	}
}
