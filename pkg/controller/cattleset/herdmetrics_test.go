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
	"strings"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRecordHerdMetrics(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	beat := metav1.NewTime(now.Add(-25 * time.Second))
	cs := &api.CattleSet{ObjectMeta: metav1.ObjectMeta{Namespace: "metrics-ns", Name: "m"}}
	cs.Status.ServingDCs = []string{"a"}
	cs.Status.Sites = []api.CattleSiteStatus{
		{ClusterName: "a", Role: petsetapi.DCRoleMember, Desired: 3, Ready: 3, Admitted: true, Healthy: true, ObservedAt: &beat},
		{ClusterName: "b", Role: petsetapi.DCRoleMember, Desired: 1, Ready: 0},
		{ClusterName: "hub", Role: petsetapi.DCRoleArbiter},
	}
	cs.Status.Conditions = []metav1.Condition{
		{Type: api.ConditionProgressing, Status: metav1.ConditionFalse, Reason: reasonProgressDeadlineExceeded},
		{Type: api.ConditionAdmitted, Status: metav1.ConditionTrue},
	}
	recordHerdMetrics(cs, now, "Paused", 2)

	check := func(what string, got, want float64) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %v, want %v", what, got, want)
		}
	}
	check("site a admitted", testutil.ToFloat64(siteAdmitted.WithLabelValues("metrics-ns", "m", "a")), 1)
	check("site b admitted", testutil.ToFloat64(siteAdmitted.WithLabelValues("metrics-ns", "m", "b")), 0)
	check("site a healthy", testutil.ToFloat64(siteHealthy.WithLabelValues("metrics-ns", "m", "a")), 1)
	check("site a heartbeat age", testutil.ToFloat64(siteHeartbeatAge.WithLabelValues("metrics-ns", "m", "a")), 25)
	check("site b has no heartbeat", testutil.ToFloat64(siteHeartbeatAge.WithLabelValues("metrics-ns", "m", "b")), -1)
	check("serving dcs", testutil.ToFloat64(servingDCs.WithLabelValues("metrics-ns", "m")), 1)
	check("sites behind", testutil.ToFloat64(sitesBehind.WithLabelValues("metrics-ns", "m")), 2)
	check("held Paused", testutil.ToFloat64(rolloutHeld.WithLabelValues("metrics-ns", "m", "Paused")), 1)
	check("rollout failed", testutil.ToFloat64(rolloutFailed.WithLabelValues("metrics-ns", "m")), 1)
	check("Admitted true", testutil.ToFloat64(conditionStatus.WithLabelValues("metrics-ns", "m", api.ConditionAdmitted, "true")), 1)
	check("Admitted false", testutil.ToFloat64(conditionStatus.WithLabelValues("metrics-ns", "m", api.ConditionAdmitted, "false")), 0)
	check("Progressing false", testutil.ToFloat64(conditionStatus.WithLabelValues("metrics-ns", "m", api.ConditionProgressing, "false")), 1)
	if n := testutil.CollectAndCount(siteAdmitted); n < 2 {
		t.Errorf("both Member sites should be exported, the Arbiter not: %d series", n)
	}

	// A hold that ended, and a site that left the placement, must not linger.
	cs.Status.Sites = cs.Status.Sites[:1]
	cs.Status.Conditions = cs.Status.Conditions[1:]
	recordHerdMetrics(cs, now, "", 0)
	if n := testutil.CollectAndCount(rolloutHeld); n != 0 {
		t.Errorf("a ended hold is still exported: %d series", n)
	}
	check("rollout failed cleared", testutil.ToFloat64(rolloutFailed.WithLabelValues("metrics-ns", "m")), 0)
	if testutil.CollectAndCount(siteAdmitted) != 1 {
		t.Errorf("a removed site is still exported")
	}

	forgetHerdMetrics("metrics-ns", "m")
	for name, v := range map[string]int{"siteAdmitted": testutil.CollectAndCount(siteAdmitted), "servingDCs": testutil.CollectAndCount(servingDCs), "condition": testutil.CollectAndCount(conditionStatus)} {
		if v != 0 {
			t.Errorf("%s: %d series left after the herd was forgotten", name, v)
		}
	}
}

// A reconcile publishes the same state the status carries.
func TestReconcilePublishesMetrics(t *testing.T) {
	h := steady(t)
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
	h.siteUp("spoke-2", siteState{available: 3, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second)})
	h.reconcile()
	cs := h.cs()
	if got := testutil.ToFloat64(servingDCs.WithLabelValues(cs.Namespace, cs.Name)); got != 1 {
		t.Errorf("serving dcs = %v, want 1", got)
	}
	if got := testutil.ToFloat64(siteAdmitted.WithLabelValues(cs.Namespace, cs.Name, "spoke-1")); got != 1 {
		t.Errorf("spoke-1 admitted = %v, want 1", got)
	}
	if got := testutil.ToFloat64(siteAdmitted.WithLabelValues(cs.Namespace, cs.Name, "spoke-2")); got != 0 {
		t.Errorf("spoke-2 admitted = %v, want 0", got)
	}
}

// Time-to-converge is observed once per flip. It used to be observed on every
// reconcile that found the herd converged, so its sum grew without bound.
func TestConvergeSecondsObservedOncePerFlip(t *testing.T) {
	h := steady(t)
	count := func() uint64 {
		cs := h.cs()
		m := &dto.Metric{}
		if err := observeToConvergeSeconds.WithLabelValues(cs.Namespace, cs.Name).(prometheus.Metric).Write(m); err != nil {
			t.Fatal(err)
		}
		return m.GetHistogram().GetSampleCount()
	}
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
	h.siteUp("spoke-2", siteState{available: 6, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second)})
	h.reconcile()

	// A realized flip: the Lease moves, the herd takes a reconcile or two to converge.
	h.now = h.now.Add(time.Minute)
	h.leaseHeld("primary-dc-orders-app", "spoke-2")
	h.setDepActive("spoke-2")
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second)})
	h.siteUp("spoke-2", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
	for i := 0; i < 4 && count() == 0; i++ {
		h.now = h.now.Add(5 * time.Second)
		h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second)})
		h.siteUp("spoke-2", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
		h.reconcile()
	}
	after := count()
	if h.cs().Status.LastFailoverTime == nil || after == 0 {
		t.Fatalf("the flip was not observed: lastFailover=%v count=%d", h.cs().Status.LastFailoverTime, after)
	}
	for i := 0; i < 5; i++ {
		h.now = h.now.Add(10 * time.Second)
		h.reconcile()
	}
	if got := count(); got != after {
		t.Fatalf("converge time observed %d more times while nothing changed", got-after)
	}
}

// An unhealthy site says why: a DC whose health Lease expired is named with how long
// ago, since the DC may be running with a clock behind the hub's.
func TestSitesHealthyConditionNamesTheReason(t *testing.T) {
	h := steady(t)
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
	h.siteUp("spoke-2", siteState{available: 3, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second)})
	h.reconcile()
	if c := h.cond(api.ConditionSitesHealthy); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("all sites healthy: %+v", c)
	}

	h.dcDead("spoke-2")
	h.reconcile()
	c := h.cond(api.ConditionSitesHealthy)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "SiteUnhealthy" {
		t.Fatalf("a dead DC: %+v", c)
	}
	for _, want := range []string{"spoke-2", "health Lease expired", "ago", "clock"} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("message %q does not mention %q", c.Message, want)
		}
	}
	if strings.Contains(c.Message, "spoke-1") {
		t.Errorf("a healthy site is named: %q", c.Message)
	}
}
