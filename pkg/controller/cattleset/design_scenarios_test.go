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
	"os"
	"path/filepath"
	"strings"
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	apiworkv1 "open-cluster-management.io/api/work/v1"
	sigsyaml "sigs.k8s.io/yaml"
)

// The scenarios of design/NN-*.md, run against the unit's own manifests. Every number
// a document states about replicas, floors, where traffic is and which step comes
// before which is asserted here, so a change of code that falsifies a document fails.

// apCase is one active-passive architecture: what each site renders in each phase.
type apCase struct {
	unit string
	// steady: dc-a serving, dc-b standby.
	steady map[string]int32
	// promoted: the Leases have moved to dc-b and the database is not writable yet.
	promoted map[string]int32
	// settled: dc-b serving and the application's group Steady there.
	settled map[string]int32
	// floors are the HPA floors (-1: no HPA) in steady, and once settled on dc-b.
	steadyFloors, settledFloors map[string]int32
	// podLag is how many steps dc-b needs to start the pods it is scaled up to.
	podLag int
	// noGslb is true for an architecture that steers traffic with something other than
	// a Gslb (here the mesh), so none must be rendered.
	noGslb bool
	// cold is true when the standby has fewer pods than admission.minReadyReplicas,
	// so the handoff has to wait for the scale-up.
	cold bool
}

var apCases = []apCase{
	{
		unit:   "01-hot-standby",
		steady: map[string]int32{"dc-a": 6, "dc-b": 6}, promoted: map[string]int32{"dc-a": 6, "dc-b": 6}, settled: map[string]int32{"dc-a": 6, "dc-b": 6},
		steadyFloors: map[string]int32{"dc-a": -1, "dc-b": -1}, settledFloors: map[string]int32{"dc-a": -1, "dc-b": -1},
	},
	{
		unit: "06-istio", noGslb: true,
		steady: map[string]int32{"dc-a": 2, "dc-b": 2}, promoted: map[string]int32{"dc-a": 2, "dc-b": 2}, settled: map[string]int32{"dc-a": 2, "dc-b": 2},
		steadyFloors: map[string]int32{"dc-a": -1, "dc-b": -1}, settledFloors: map[string]int32{"dc-a": -1, "dc-b": -1},
	},
	{
		unit: "07-kubeslice", noGslb: true,
		steady: map[string]int32{"dc-a": 2, "dc-b": 2}, promoted: map[string]int32{"dc-a": 2, "dc-b": 2}, settled: map[string]int32{"dc-a": 2, "dc-b": 2},
		steadyFloors: map[string]int32{"dc-a": -1, "dc-b": -1}, settledFloors: map[string]int32{"dc-a": -1, "dc-b": -1},
	},
	{
		unit:   "08-k8gb-gslb",
		steady: map[string]int32{"dc-a": 2, "dc-b": 2}, promoted: map[string]int32{"dc-a": 2, "dc-b": 2}, settled: map[string]int32{"dc-a": 2, "dc-b": 2},
		steadyFloors: map[string]int32{"dc-a": -1, "dc-b": -1}, settledFloors: map[string]int32{"dc-a": -1, "dc-b": -1},
	},
	{
		unit: "09-anycast-bgp/metallb", noGslb: true,
		steady: map[string]int32{"dc-a": 2, "dc-b": 2}, promoted: map[string]int32{"dc-a": 2, "dc-b": 2}, settled: map[string]int32{"dc-a": 2, "dc-b": 2},
		steadyFloors: map[string]int32{"dc-a": -1, "dc-b": -1}, settledFloors: map[string]int32{"dc-a": -1, "dc-b": -1},
	},
	{
		unit: "09-anycast-bgp/cilium", noGslb: true,
		steady: map[string]int32{"dc-a": 2, "dc-b": 2}, promoted: map[string]int32{"dc-a": 2, "dc-b": 2}, settled: map[string]int32{"dc-a": 2, "dc-b": 2},
		steadyFloors: map[string]int32{"dc-a": -1, "dc-b": -1}, settledFloors: map[string]int32{"dc-a": -1, "dc-b": -1},
	},
	{
		unit: "02-warm-standby", podLag: 2,
		steady: map[string]int32{"dc-a": 6, "dc-b": 2}, promoted: map[string]int32{"dc-a": 6, "dc-b": 6}, settled: map[string]int32{"dc-a": 2, "dc-b": 6},
		steadyFloors: map[string]int32{"dc-a": 6, "dc-b": 2}, settledFloors: map[string]int32{"dc-a": 2, "dc-b": 6},
	},
	{
		unit: "03-pilot-light/plain", podLag: 3, cold: true,
		steady: map[string]int32{"dc-a": 6, "dc-b": 0}, promoted: map[string]int32{"dc-a": 6, "dc-b": 6}, settled: map[string]int32{"dc-a": 0, "dc-b": 6},
		steadyFloors: map[string]int32{"dc-a": -1, "dc-b": -1}, settledFloors: map[string]int32{"dc-a": -1, "dc-b": -1},
	},
	{
		unit: "03-pilot-light/autoscaled", podLag: 3, cold: true,
		steady: map[string]int32{"dc-a": 6, "dc-b": 0}, promoted: map[string]int32{"dc-a": 6, "dc-b": 6}, settled: map[string]int32{"dc-a": 0, "dc-b": 6},
		steadyFloors: map[string]int32{"dc-a": 6, "dc-b": -1}, settledFloors: map[string]int32{"dc-a": -1, "dc-b": 6},
	},
}

// dumpTraffic writes the site's rendered Gslb and HTTPRoute into $DESIGN_DUMP_DIR, when
// set, so that hack-level checks can dry-run them against the real CRDs of k8gb and
// Gateway API. It is a no-op in a normal test run.
func (w *world) dumpTraffic(h *herdRef, dc string) {
	dir := os.Getenv("DESIGN_DUMP_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		w.t.Fatal(err)
	}
	for kind, obj := range w.trafficObjects(h, dc) {
		if kind != "Gslb" && kind != "HTTPRoute" {
			continue
		}
		raw, err := sigsyaml.Marshal(obj)
		if err != nil {
			w.t.Fatal(err)
		}
		name := strings.ReplaceAll(w.unit.name, "/", "_") + "-" + h.key.Name + "-" + dc + "-" + kind + ".yaml"
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *world) requireFloors(what string, h *herdRef, want map[string]int32) {
	w.t.Helper()
	for dc, n := range want {
		if got := w.hpaFloor(h, dc); got != n {
			w.t.Errorf("%s: HPA floor of %s in %s = %d, want %d (-1 is no HPA)", what, h.key.Name, dc, got, n)
		}
	}
}

// requireTraffic fails unless the site's Service carries a gate (every active-passive
// herd is gated on its database) and the GSLB says what a document says.
func (w *world) requireGslb(what string, h *herdRef, dc, strategy, primary string) {
	w.t.Helper()
	g := w.trafficObjects(h, dc)["Gslb"]
	if g == nil {
		w.t.Fatalf("%s: no Gslb in %s", what, dc)
	}
	s, _, _ := unstructured.NestedMap(g, "spec", "strategy")
	if s["type"] != strategy || (primary != "" && s["primaryGeoTag"] != primary) {
		w.t.Errorf("%s: the Gslb in %s has strategy %v, want %s/%s", what, dc, s, strategy, primary)
	}
	if _, found, _ := unstructured.NestedMap(g, "spec", "resourceRef"); !found {
		w.t.Errorf("%s: the Gslb in %s does not point at the HTTPRoute", what, dc)
	}
	if _, found, _ := unstructured.NestedMap(g, "spec", "ingress"); found {
		w.t.Errorf("%s: the Gslb in %s embeds an ingress, which makes k8gb create an Ingress", what, dc)
	}
	if g["apiVersion"] != "k8gb.io/v1beta1" {
		w.t.Errorf("%s: the Gslb in %s is %v, want the canonical k8gb.io/v1beta1", what, dc, g["apiVersion"])
	}
	if w.trafficObjects(h, dc)["HTTPRoute"] == nil {
		w.t.Errorf("%s: no HTTPRoute in %s", what, dc)
	}
}

func TestDesignActivePassive(t *testing.T) {
	for _, tc := range apCases {
		t.Run(tc.unit, func(t *testing.T) { runActivePassive(t, tc, "arbiter") })
	}
}

// With the hub controller on the standby Member (the two-cluster layout: there is no
// third cluster to put it on) the same scenarios hold. The controller then treats its
// own cluster as the adoption incumbent, which is what AdoptionComplete bounds. The
// hub cannot be on dc-a: losing dc-a would lose the controller, and the scenario
// where it is lost is the control-plane section of design/README.md, not a reconcile loop's.
func TestDesignActivePassiveWithTheHubOnTheStandbyMember(t *testing.T) {
	for _, tc := range apCases {
		t.Run(tc.unit, func(t *testing.T) { runActivePassive(t, tc, "dc-b") })
	}
}

func runActivePassive(t *testing.T, tc apCase, hubCluster string) {
	gslb := func(w *world, what string, h *herdRef, dc, primary string) {
		w.t.Helper()
		if tc.noGslb {
			// The one object a herd with no GSLB may render is the DestinationRule of
			// traffic.network.type Istio, on every Member whoever is open.
			objs := w.trafficObjects(h, dc)
			delete(objs, "DestinationRule")
			if len(objs) != 0 {
				w.t.Errorf("%s: %s renders traffic objects %v, want none", what, dc, objs)
			}
			return
		}
		w.requireGslb(what, h, dc, "failover", primary)
	}
	w := newWorld(t, tc.unit, "dc-a")
	w.r.LocalClusterName = hubCluster
	h := w.herds[0]
	w.start()

	// --- steady state
	w.requireDesired("steady", h, tc.steady)
	w.requireFloors("steady", h, tc.steadyFloors)
	w.requireServing("steady", h, "dc-a")
	if got := w.cs(h).Status.DerivedMode; got != api.CattleModeActivePassive {
		t.Errorf("derived mode = %s, want ActivePassive", got)
	}
	gslb(w, "steady", h, "dc-a", "dc-a")
	w.dumpTraffic(h, "dc-a")
	gslb(w, "steady", h, "dc-b", "dc-a")
	if m := w.member(h); m == nil || m.DC != "dc-a" || !m.Ready {
		t.Errorf("steady: the herd's member entry = %+v, want ready on dc-a", m)
	}
	if spec, gated := w.gateSpec(h, "dc-b"); !gated || spec.Mode != gate.GateModeTiers || spec.Tiers[0].Camp != gate.CampSingleWriter {
		t.Errorf("the standby's Service must be gated on the single-writer database: %+v", spec)
	}
	// The standby is closed by construction, whatever its pods do.
	if w.wasAdm[h.k("dc-b")] {
		t.Error("steady: the standby site is admitted")
	}

	// --- unplanned loss of dc-a
	w.kill("dc-a")
	w.steps(2)
	w.requireCond("dc-a lost, nothing moved yet", h, api.ConditionSitesHealthy, metav1.ConditionFalse)
	w.requireDesired("dc-a lost, Leases not moved", h, tc.steady) // capacity is fail-static
	w.requireServing("dc-a lost, Leases not moved", h)
	if got := w.traffic(h); len(got) != 0 {
		t.Errorf("no site can answer while the database has not moved: %v", got)
	}

	w.podLag["dc-b"] = tc.podLag
	w.moveLeases("dc-a", "dc-b")
	w.step()
	w.requireDesired("Leases on dc-b, database not writable", h, tc.promoted)
	w.requireServing("Leases on dc-b, database not writable", h)

	w.writable("dc-b")
	w.step()
	if tc.cold {
		// Admitted, but a promoted site that has to start its pods answers nothing yet.
		if got := w.traffic(h); len(got) != 0 {
			t.Errorf("a cold site cannot answer before its pods are up: %v", got)
		}
	}
	w.settle()
	w.requireServing("dc-b serving", h, "dc-b")
	w.requireDesired("settled on dc-b", h, tc.settled)
	w.requireFloors("settled on dc-b", h, tc.settledFloors)
	gslb(w, "settled on dc-b", h, "dc-b", "dc-b")
	if m := w.member(h); m == nil || m.DC != "dc-b" || !m.Ready {
		t.Errorf("settled: member = %+v", m)
	}
	if got := w.group(h.group).Status.Phase; got != petsetapi.FailoverGroupPhaseSteady {
		t.Errorf("the application's group is %s, want Steady", got)
	}

	// --- dc-a returns: failback is a planned switchover, no manual step
	w.revive("dc-a")
	w.pods[h.k("dc-a")] = 0 // its pods restart from its ManifestWork
	w.settle()
	w.requireCond("dc-a back", h, api.ConditionSitesHealthy, metav1.ConditionTrue)
	w.requireServing("dc-a back, still unadmitted", h, "dc-b")
	w.requireDesired("dc-a back", h, tc.settled)

	w.plannedMove(h, "dc-b", "dc-a", tc)
	w.requireServing("failed back", h, "dc-a")
	w.requireDesired("failed back", h, tc.steady)
	w.requireFloors("failed back", h, tc.steadyFloors)
	gslb(w, "failed back", h, "dc-b", "dc-a")
}

// plannedMove is a planned database switchover from one DC to the other and the
// application following it: the write freeze (quiesce), the Lease move, the herd
// asked by the FailoverGroup controller, its request for the application Lease, and
// the Lease handoff.
func (w *world) plannedMove(h *herdRef, from, to string, tc apCase) {
	w.t.Helper()
	// 1. writes are frozen on the old holder.
	for _, d := range h.deps {
		w.tiers[d].quiesce = from
	}
	w.step()
	if w.traffic(h) != nil && len(w.traffic(h)) != 0 {
		w.t.Fatalf("a quiesced database must close the old holder: %v", w.traffic(h))
	}
	if w.cs(h).Status.Sites == nil {
		w.t.Fatal("no site status")
	}
	for _, s := range w.cs(h).Status.Sites {
		if s.ClusterName == from && s.AdmissionReason != gate.ReasonQuiescing {
			w.t.Errorf("the old holder's admission reason = %q, want %s", s.AdmissionReason, gate.ReasonQuiescing)
		}
	}
	// 2. the database's Lease moves; it is writable on the target a little later.
	for _, d := range h.deps {
		ts := w.tiers[d]
		ts.quiesce, ts.leaseDC, ts.writable = "", to, false
	}
	// 3. dr-controlplane's FailoverGroup controller asks the herd to switch over.
	cs := w.cs(h)
	cs.Annotations = map[string]string{api.AnnSwitchoverTo: to}
	if err := w.c.Update(context.Background(), cs); err != nil {
		w.t.Fatal(err)
	}
	w.podLag[to] = tc.podLag
	asked := -1
	for i := 0; i < 12 && asked < 0; i++ {
		w.step()
		if m := w.member(h); m != nil && m.HandoffTo == to {
			asked = i
		}
	}
	if asked < 0 {
		w.t.Fatalf("the herd never asked for the Lease handoff to %s", to)
	}
	if got := w.desired(h, to); got != *w.cs(h).Spec.Replicas {
		w.t.Errorf("the target is scaled to %d before the handoff, want the full %d", got, *w.cs(h).Spec.Replicas)
	}
	if !tc.cold && asked > 1 {
		w.t.Errorf("a standby with its capacity already up: the handoff was asked for after %d steps", asked)
	}
	if tc.cold && asked < tc.podLag-1 {
		w.t.Errorf("the handoff was asked for after %d steps, before the target's pods (%d steps) could be up", asked, tc.podLag)
	}
	// 4. dr-controlplane hands the application's Lease over; the database becomes writable.
	h.holder = to
	for _, d := range h.deps {
		w.tiers[d].writable = true
	}
	w.settle()
	if _, still := w.cs(h).Annotations[api.AnnSwitchoverTo]; still {
		w.t.Error("the switchover-to annotation is still on the CattleSet: the group could never be asked again")
	}
	if m := w.member(h); m == nil || m.HandoffTo != "" || m.DC != to {
		w.t.Errorf("after the handoff the member = %+v, want DC %s and no request", m, to)
	}
}

var _ = fmt.Sprint

// aaCase is one active-active architecture.
type aaCase struct {
	unit   string
	gated  bool
	steady map[string]int32 // both sites up
	lost   map[string]int32 // dc-a lost, the survivor surged
	// floors with an autoscaler, -1 when there is none.
	steadyFloors, lostFloors map[string]int32
}

var aaCases = []aaCase{
	{
		unit: "04-active-active/stateless", gated: false,
		steady: map[string]int32{"dc-a": 3, "dc-b": 3}, lost: map[string]int32{"dc-b": 6},
		steadyFloors: map[string]int32{"dc-a": 3, "dc-b": 3}, lostFloors: map[string]int32{"dc-b": 6},
	},
	{
		unit: "04-active-active/leaderless", gated: true,
		steady: map[string]int32{"dc-a": 3, "dc-b": 3}, lost: map[string]int32{"dc-b": 5},
		steadyFloors: map[string]int32{"dc-a": -1, "dc-b": -1}, lostFloors: map[string]int32{"dc-b": -1},
	},
}

func TestDesignActiveActive(t *testing.T) {
	for _, tc := range aaCases {
		t.Run(tc.unit, func(t *testing.T) { runActiveActive(t, tc) })
	}
}

func runActiveActive(t *testing.T, tc aaCase) {
	w := newWorld(t, tc.unit, "dc-a")
	h := w.herds[0]
	w.start()

	// --- steady state: both sites serve, GSLB round robin, no Lease anywhere
	w.requireDesired("steady", h, tc.steady)
	w.requireFloors("steady", h, tc.steadyFloors)
	w.requireServing("steady", h, "dc-a", "dc-b")
	if got := w.cs(h).Status.DerivedMode; got != api.CattleModeActiveActive {
		t.Errorf("derived mode = %s, want ActiveActive", got)
	}
	w.requireGslb("steady", h, "dc-a", "roundRobin", "")
	w.dumpTraffic(h, "dc-a")
	w.requireGslb("steady", h, "dc-b", "roundRobin", "")
	if _, gated := w.gateSpec(h, "dc-a"); gated != tc.gated {
		t.Errorf("the Service is gated = %v, want %v", gated, tc.gated)
	}

	// --- unplanned loss of dc-a: nothing to fail over, the survivor surges
	w.kill("dc-a")
	w.steps(3)
	w.requireDesired("dc-a lost", h, tc.lost)
	w.requireServing("dc-a lost", h, "dc-b")
	w.requireCond("dc-a lost", h, api.ConditionSitesHealthy, metav1.ConditionFalse)
	w.requireFloors("dc-a lost", h, tc.lostFloors)
	if got := w.desired(h, "dc-a"); got != tc.steady["dc-a"] {
		t.Errorf("the dead site's Deployment is rendered with %d replicas, want its base %d (fail-static: the hub does not scale a site it cannot see)", got, tc.steady["dc-a"])
	}

	// --- dc-a returns: the surge stays until it serves, then goes
	w.revive("dc-a")
	w.pods[h.k("dc-a")] = 0
	w.podLag["dc-a"] = 3
	w.step()
	w.requireDesired("dc-a just back", h, tc.lost)
	w.settle()
	w.requireDesired("dc-a recovered", h, tc.steady)
	w.requireServing("dc-a recovered", h, "dc-a", "dc-b")
	w.requireFloors("dc-a recovered", h, tc.steadyFloors)
}

// primaryOn makes a herd, and the databases it depends on, primary in a DC.
func (w *world) primaryOn(h *herdRef, dc string) {
	h.holder = dc
	for _, d := range h.deps {
		w.tiers[d].leaseDC = dc
	}
}

func TestDesignMutualDR(t *testing.T) {
	w := newWorld(t, "05-mutual-dr", "dc-a")
	orders, ledger := w.herd("orders-api"), w.herd("ledger-api")
	w.primaryOn(ledger, "dc-b") // orders is primary in dc-a, ledger in dc-b
	w.start()

	// --- steady state: each DC is primary for one application and standby for the other
	w.requireDesired("steady", orders, map[string]int32{"dc-a": 6, "dc-b": 3})
	w.requireDesired("steady", ledger, map[string]int32{"dc-a": 2, "dc-b": 4})
	w.requireServing("steady", orders, "dc-a")
	w.requireServing("steady", ledger, "dc-b")
	w.requireGslb("steady", orders, "dc-b", "failover", "dc-a")
	w.requireGslb("steady", ledger, "dc-a", "failover", "dc-b")

	// The shared ConfigMap is in both herds' deps works and so is applied once per DC
	// with two owners (design/05-mutual-dr.md, limits).
	for _, h := range []*herdRef{orders, ledger} {
		for _, dc := range w.members {
			dmw := &apiworkv1.ManifestWork{}
			if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: dc, Name: depsWorkName(w.cs(h))}, dmw); err != nil {
				t.Fatalf("no deps work for %s in %s: %v", h.key.Name, dc, err)
			}
			found := false
			for _, u := range manifestsOf(t, dmw) {
				found = found || (u.GetKind() == "ConfigMap" && u.GetName() == "platform-config")
			}
			if !found {
				t.Errorf("the shared ConfigMap is not in %s's deps work in %s", h.key.Name, dc)
			}
		}
	}

	// --- unplanned loss of dc-a: orders fails over, ledger is untouched
	w.kill("dc-a")
	w.steps(2)
	w.requireServing("dc-a lost", ledger, "dc-b")
	w.requireServing("dc-a lost", orders)
	w.podLag["dc-b"] = 2
	w.moveLeases("dc-a", "dc-b")
	w.step()
	w.writable("dc-b")
	w.settle()
	w.requireServing("orders on dc-b", orders, "dc-b")
	w.requireServing("ledger untouched", ledger, "dc-b")
	w.requireDesired("orders on dc-b", orders, map[string]int32{"dc-b": 6})
	w.requireDesired("ledger untouched", ledger, map[string]int32{"dc-b": 4})
	// dc-b now carries both applications: the capacity needed is the sum, which is the
	// sizing rule of the document.
	if w.desired(orders, "dc-b")+w.desired(ledger, "dc-b") != 10 {
		t.Errorf("dc-b is asked for %d pods, want 10", w.desired(orders, "dc-b")+w.desired(ledger, "dc-b"))
	}

	// --- failback of orders only
	w.revive("dc-a")
	w.pods[orders.k("dc-a")], w.pods[ledger.k("dc-a")] = 0, 0
	w.settle()
	tc := apCase{podLag: 2, cold: false}
	w.plannedMove(orders, "dc-b", "dc-a", tc)
	w.requireServing("orders back", orders, "dc-a")
	w.requireServing("ledger still on dc-b", ledger, "dc-b")
	w.requireDesired("orders back", orders, map[string]int32{"dc-a": 6, "dc-b": 3})
	w.requireDesired("ledger", ledger, map[string]int32{"dc-b": 4})
}
