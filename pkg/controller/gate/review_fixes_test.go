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

package gate

import (
	"context"
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Review: the agent computes its Service patch against the cached object. When
// the cache has not yet seen the agent's own admit, a revoke computed from it is
// a no-op diff on the selector; without an optimistic lock that patch succeeds
// and the Service stays admitted. With the lock it conflicts, the pass fails, and
// the retry reads the current Service.
func TestApplyRevokeFromAStaleCacheIsNotLost(t *testing.T) {
	ctx := context.Background()
	closed := &core.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "orders-api"},
		Spec:       core.ServiceSpec{Selector: map[string]string{"app": "orders-api", api.AdmittedSelectorKey: api.AdmittedSelectorValue}},
	}
	sp := newSpoke(t, closed)
	stale := sp.svc() // the cache: still closed

	// The agent admits; the live Service loses the term.
	live := sp.svc()
	delete(live.Spec.Selector, api.AdmittedSelectorKey)
	if err := sp.c.Update(ctx, live); err != nil {
		t.Fatal(err)
	}

	// The next decision is a revoke, computed from the stale copy.
	_, err := sp.a.apply(ctx, stale, Decision{Admit: false, Reason: ReasonNotActiveHere}, GateSpec{}, sp.now)
	if err == nil && sp.admitted() {
		t.Fatal("a revoke computed from a stale Service was silently lost: the live Service is still admitted")
	}
	if err != nil && !apierrors.IsConflict(err) {
		t.Fatalf("want a conflict, got %v", err)
	}

	// The retry reads the current Service and revokes.
	if _, err := sp.a.apply(ctx, sp.svc(), Decision{Admit: false, Reason: ReasonNotActiveHere}, GateSpec{}, sp.now); err != nil {
		t.Fatal(err)
	}
	if sp.admitted() {
		t.Fatal("the retry must revoke")
	}
}
