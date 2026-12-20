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
	"strings"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"
)

func settleView(admitted bool, beat time.Time) siteView {
	v := siteView{Healthy: true, Admitted: admitted, AdmissionReason: gate.ReasonNotActiveHere}
	if admitted {
		v.AdmissionReason = gate.ReasonAdmitted
	}
	v.Feedback.heartbeat = beat
	return v
}

func TestSettleAdmission(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	tiers := &gate.GateSpec{Mode: gate.GateModeTiers, Tiers: []gate.GateTier{{Lease: "primary-dc-pg", Camp: gate.CampSingleWriter}}}
	movedTo := func(holder string, ago time.Duration) map[string]LeaseObservation {
		return map[string]LeaseObservation{"primary-dc-pg": {Found: true, Fresh: true, Holder: holder, Expires: now.Add(45 * time.Second), Acquired: now.Add(-ago)}}
	}

	cases := map[string]struct {
		spec      *gate.GateSpec
		leases    map[string]LeaseObservation
		views     map[string]siteView
		admitted  map[string]bool
		unsettled bool
	}{
		// The lab's N5: the DB moved to spoke-2 20 s ago; spoke-1's last report
		// still says admitted and spoke-2's says not.
		"report from before the move": {
			spec: tiers, leases: movedTo("spoke-2", 20*time.Second),
			views:     map[string]siteView{"spoke-1": settleView(true, now.Add(-50*time.Second)), "spoke-2": settleView(false, now.Add(-55*time.Second))},
			admitted:  map[string]bool{"spoke-1": false, "spoke-2": false},
			unsettled: true,
		},
		"reports from after the move": {
			spec: tiers, leases: movedTo("spoke-2", 3*time.Minute),
			views:    map[string]siteView{"spoke-1": settleView(false, now.Add(-30*time.Second)), "spoke-2": settleView(true, now.Add(-40*time.Second))},
			admitted: map[string]bool{"spoke-1": false, "spoke-2": true},
		},
		// A break-glass override admits against the Lease. A report taken after
		// the settle point is the agent's real answer and is kept.
		"break-glass after the move is trusted": {
			spec: tiers, leases: movedTo("spoke-2", 2*time.Minute),
			views:    map[string]siteView{"spoke-1": settleView(true, now.Add(-10*time.Second)), "spoke-2": settleView(true, now.Add(-10*time.Second))},
			admitted: map[string]bool{"spoke-1": true, "spoke-2": true},
		},
		"the new holder's old admitted report is kept": {
			spec: tiers, leases: movedTo("spoke-2", 20*time.Second),
			views:     map[string]siteView{"spoke-2": settleView(true, now.Add(-60*time.Second))},
			admitted:  map[string]bool{"spoke-2": true},
			unsettled: true,
		},
		"Lease without acquireTime": {
			spec:     tiers,
			leases:   map[string]LeaseObservation{"primary-dc-pg": {Found: true, Fresh: true, Holder: "spoke-2", Expires: now.Add(time.Minute)}},
			views:    map[string]siteView{"spoke-1": settleView(true, now.Add(-50*time.Second))},
			admitted: map[string]bool{"spoke-1": true},
		},
		"unknown holder decides nothing": {
			spec:     tiers,
			leases:   map[string]LeaseObservation{"primary-dc-pg": {Found: true, Holder: "spoke-2", Acquired: now.Add(-time.Second)}},
			views:    map[string]siteView{"spoke-1": settleView(true, now.Add(-50*time.Second))},
			admitted: map[string]bool{"spoke-1": true},
		},
		"leaderless tier follows no Lease": {
			spec:     &gate.GateSpec{Mode: gate.GateModeTiers, Tiers: []gate.GateTier{{Lease: "primary-dc-pg", Camp: gate.CampLeaderlessGeoNative}}},
			leases:   movedTo("spoke-2", time.Second),
			views:    map[string]siteView{"spoke-1": settleView(true, now.Add(-50*time.Second))},
			admitted: map[string]bool{"spoke-1": true},
		},
		"AppMarker follows the herd's Lease": {
			spec:      &gate.GateSpec{Mode: gate.GateModeAppMarker, AppLease: "primary-dc-pg"},
			leases:    movedTo("spoke-2", 5*time.Second),
			views:     map[string]siteView{"spoke-1": settleView(true, now.Add(-50*time.Second))},
			admitted:  map[string]bool{"spoke-1": false},
			unsettled: true,
		},
		"a stale heartbeat is left to the stale check": {
			spec:   tiers,
			leases: movedTo("spoke-2", 20*time.Second),
			views: map[string]siteView{"spoke-1": func() siteView {
				v := settleView(false, now.Add(-5*time.Minute))
				v.HeartbeatStale = true
				return v
			}()},
			admitted: map[string]bool{"spoke-1": false},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := settleAdmission(tc.views, tc.spec, tc.leases)
			if got != tc.unsettled {
				t.Errorf("unsettled = %v, want %v", got, tc.unsettled)
			}
			for site, want := range tc.admitted {
				v := tc.views[site]
				if v.Admitted != want {
					t.Errorf("%s admitted = %v (%s), want %v", site, v.Admitted, v.AdmissionReason, want)
				}
				if !want && v.AdmissionReason == gate.ReasonAdmitted {
					t.Errorf("%s: reason still Admitted", site)
				}
			}
		})
	}
}

// After the database moves, the hub must not report the old site as serving from
// a report taken before the move, and must not roll the template while the
// reports cannot tell which site serves. Once both sites have reported after the
// move, servingDCs names the new site and the rollout starts at the standby.
func TestReconcileSettlesAdmissionAfterAMove(t *testing.T) {
	h := steady(t)
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now.Add(-30 * time.Second)})
	h.siteUp("spoke-2", siteState{available: 3, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-30 * time.Second)})
	h.reconcile()

	// The database and the app move to spoke-2 20 s ago; the feedback has not caught up.
	h.now = h.now.Add(time.Minute)
	for _, l := range []string{"primary-dc-orders-app", "primary-dc-pg-docs"} {
		h.leaseHeld(l, "spoke-2")
		o := h.coord.leases[l]
		o.Acquired = h.now.Add(-20 * time.Second)
		h.coord.leases[l] = o
	}
	h.setDepActive("spoke-2")
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now.Add(-50 * time.Second)})
	h.siteUp("spoke-2", siteState{available: 3, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-50 * time.Second)})

	cs := h.cs()
	cs.Spec.Template.Spec.Containers[0].Image = "harbor.local/orders/api:2"
	cs.Generation++
	if err := h.c.Update(context.Background(), cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()

	st := h.cs().Status
	if len(st.ServingDCs) != 0 {
		t.Errorf("servingDCs = %v from reports older than the move", st.ServingDCs)
	}
	for _, s := range st.Sites {
		if s.ClusterName == "spoke-1" && s.Admitted {
			t.Error("spoke-1 reported admitted from a report older than the move")
		}
	}
	for _, site := range []string{"spoke-1", "spoke-2"} {
		if img := siteImage(t, h, site); img != "harbor.local/orders/api:1" {
			t.Errorf("%s rolled to %s while admission was settling", site, img)
		}
	}
	if c := h.cond(api.ConditionProgressing); c == nil || !strings.Contains(c.Message, holdAdmissionSettling) {
		t.Errorf("Progressing = %+v, want a hold naming %s", c, holdAdmissionSettling)
	}

	// Both spokes report after the settle point.
	h.now = h.now.Add(time.Minute)
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-10 * time.Second)})
	h.siteUp("spoke-2", siteState{available: 3, admission: gate.ReasonAdmitted, beat: h.now.Add(-10 * time.Second)})
	h.reconcile()

	st = h.cs().Status
	if strings.Join(st.ServingDCs, ",") != "spoke-2" {
		t.Errorf("servingDCs = %v, want [spoke-2]", st.ServingDCs)
	}
	if img := siteImage(t, h, "spoke-2"); img != "harbor.local/orders/api:1" {
		t.Errorf("the serving site spoke-2 rolled first (%s)", img)
	}
	if img := siteImage(t, h, "spoke-1"); img != "harbor.local/orders/api:2" {
		t.Errorf("the standby spoke-1 did not roll first (%s)", img)
	}
}

func siteImage(t *testing.T, h *harness, site string) string {
	t.Helper()
	dep, ok := deploymentFromManifestWork(h.mw(site, manifestWorkName(h.cs())))
	if !ok {
		t.Fatalf("%s: no Deployment in the ManifestWork", site)
	}
	return dep.Spec.Template.Spec.Containers[0].Image
}
