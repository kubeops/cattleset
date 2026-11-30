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
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiworkv1 "open-cluster-management.io/api/work/v1"
)

func rollingHerd(h *harness) *api.CattleSet {
	cs := h.cs()
	cs.Spec.RolloutOnSyncChange = true
	cs.Spec.SyncResources = []core.TypedLocalObjectReference{{Kind: "ConfigMap", Name: "orders-cfg"}, {Kind: "Secret", Name: "orders-db"}, {Kind: "ServiceAccount", Name: "orders"}}
	if err := h.c.Update(context.Background(), cs); err != nil {
		h.t.Fatal(err)
	}
	return h.cs()
}

func TestSyncHash(t *testing.T) {
	ctx := context.Background()
	cm := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "orders-cfg"}, Data: map[string]string{"a": "1", "b": "2"}}
	sec := &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "orders-db"}, Data: map[string][]byte{"password": []byte("s3cret")}}
	sa := &core.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "orders"}}
	h := newHarness(t, "spoke-1", "spoke-1", cm, sec, sa)
	cs := rollingHerd(h)

	base, err := h.r.syncHash(ctx, cs)
	if err != nil || len(base) != 16 {
		t.Fatalf("hash = %q, %v", base, err)
	}
	again, _ := h.r.syncHash(ctx, cs)
	if again != base {
		t.Fatalf("hash is not stable: %s then %s", base, again)
	}

	change := func(name string, mutate func()) {
		t.Helper()
		mutate()
		got, err := h.r.syncHash(ctx, cs)
		if err != nil {
			t.Fatal(err)
		}
		if got == base {
			t.Errorf("%s did not change the hash", name)
		}
		base = got
	}
	change("a ConfigMap value", func() {
		cm.Data["a"] = "changed"
		_ = h.c.Update(ctx, cm)
	})
	change("a new ConfigMap key", func() {
		cm.Data["c"] = "3"
		_ = h.c.Update(ctx, cm)
	})
	change("a Secret value", func() {
		sec.Data["password"] = []byte("rotated")
		_ = h.c.Update(ctx, sec)
	})
	change("a missing source", func() { _ = h.c.Delete(ctx, sec) })

	// A ServiceAccount has no data, so it never rolls the pods.
	sa.Labels = map[string]string{"x": "y"}
	_ = h.c.Update(ctx, sa)
	if got, _ := h.r.syncHash(ctx, cs); got != base {
		t.Errorf("a ServiceAccount change moved the hash")
	}

	// The same data under another CattleSet hashes differently, so the value says
	// nothing about the data to anyone who holds two templates.
	other := cs.DeepCopy()
	other.UID = "another-uid"
	if got, _ := h.r.syncHash(ctx, other); got == base {
		t.Errorf("the hash is not salted with the CattleSet's UID")
	}
}

// A ConfigMap change is a new pod-template revision, sequenced like any other:
// the standby site takes it first and the serving site waits.
func TestReconcileRollsOnASyncedChange(t *testing.T) {
	ctx := context.Background()
	cm := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "orders-cfg"}, Data: map[string]string{"k": "v1"}}
	sec := &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "orders-db"}, Data: map[string][]byte{"p": []byte("x")}}
	sa := &core.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "orders"}}
	h := newHarness(t, "spoke-1", "spoke-1", cm, sec, sa)
	rollingHerd(h)
	h.leaseHeld("primary-dc-orders-app", "spoke-1")
	h.dcHealthy("spoke-1", "spoke-2")
	h.reconcile()
	for _, s := range []string{"spoke-1", "spoke-2"} {
		h.siteUp(s, siteState{available: map[string]int32{"spoke-1": 6, "spoke-2": 3}[s], applied: true, admission: map[string]string{"spoke-1": gate.ReasonAdmitted, "spoke-2": gate.ReasonNotActiveHere}[s], beat: h.now.Add(-5 * time.Second)})
	}
	h.reconcile()

	annotation := func(site string) string {
		t.Helper()
		dep, ok := deploymentFromManifestWork(h.mw(site, manifestWorkName(h.cs())))
		if !ok {
			t.Fatalf("%s: no Deployment", site)
		}
		return dep.Spec.Template.Annotations[api.SyncHashAnnotation]
	}
	before := annotation("spoke-2")
	if before == "" {
		t.Fatal("the pod template carries no sync hash")
	}
	if got := annotation("spoke-1"); got != before {
		t.Fatalf("sites disagree on the hash: %s and %s", got, before)
	}
	if stored := h.cs().Spec.Template.Annotations[api.SyncHashAnnotation]; stored != "" {
		t.Fatalf("the hash leaked into the stored spec: %q", stored)
	}

	cm.Data["k"] = "v2"
	if err := h.c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := annotation("spoke-2"); got == before {
		t.Errorf("the standby spoke-2 did not take the new hash")
	}
	if got := annotation("spoke-1"); got != before {
		t.Errorf("the serving spoke-1 took the new hash before the standby had rolled")
	}
}

func TestDepsCurrent(t *testing.T) {
	mw := &apiworkv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Generation: 3}}
	if depsCurrent(nil) || depsCurrent(mw) {
		t.Error("a work with no Applied condition read as current")
	}
	set := func(status metav1.ConditionStatus, observed int64) {
		mw.Status.Conditions = []metav1.Condition{{Type: apiworkv1.WorkApplied, Status: status, ObservedGeneration: observed}}
	}
	set(metav1.ConditionTrue, 2)
	if depsCurrent(mw) {
		t.Error("Applied for generation 2 read as current at generation 3")
	}
	set(metav1.ConditionFalse, 3)
	if depsCurrent(mw) {
		t.Error("Applied=False read as current")
	}
	set(metav1.ConditionTrue, 3)
	if !depsCurrent(mw) {
		t.Error("Applied for the current generation read as stale")
	}
}
