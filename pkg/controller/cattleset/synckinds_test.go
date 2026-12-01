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
	"reflect"
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"

	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
)

// The API's list of syncable kinds (what the webhook accepts) and the
// controller's copy rules must be the same set.
func TestSyncableKindsMatchTheCopyRules(t *testing.T) {
	want := map[schema.GroupKind]bool{}
	for _, k := range api.SyncableKinds {
		want[schema.GroupKind{Group: k.Group, Kind: k.Kind}] = true
		obj := syncKinds[schema.GroupKind{Group: k.Group, Kind: k.Kind}]
		if obj.newObj == nil {
			t.Errorf("%s is syncable but has no copy rule", k)
			continue
		}
		if _, err := copyForSpoke(historyHerd("x", 1), obj.newObj()); err != nil {
			t.Errorf("%s: %v", k, err)
		}
	}
	for gk := range syncKinds {
		if !want[gk] {
			t.Errorf("%s has a copy rule but is not in api.SyncableKinds", gk)
		}
	}
}

func TestReconcileDeliversRBACAndNetworkPolicies(t *testing.T) {
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "reader", UID: "u1", ResourceVersion: "5"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}},
	}
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "reader"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "reader"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "orders", Namespace: "orders"}},
	}
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "only-frontend"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "orders-api"}},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}}}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		},
	}
	h := newHarness(t, "spoke-1", "spoke-1", role, rb, np)
	cs := h.cs()
	cs.Spec.SyncResources = []api.CattleSyncRef{
		{APIGroup: ptr.To(rbacv1.GroupName), Kind: "Role", Name: "reader"},
		{APIGroup: ptr.To(rbacv1.GroupName), Kind: "RoleBinding", Name: "reader"},
		{APIGroup: ptr.To(networkingv1.GroupName), Kind: "NetworkPolicy", Name: "only-frontend"},
		// Same kind name, wrong group: never copied.
		{APIGroup: ptr.To("example.com"), Kind: "Role", Name: "reader"},
	}
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.leaseHeld("primary-dc-orders-app", "spoke-1")
	h.dcHealthy("spoke-1", "spoke-2")
	h.reconcile()

	for _, site := range []string{"spoke-1", "spoke-2"} {
		got := syncedObjects(t, h, site)
		for _, want := range []string{"Role/reader", "RoleBinding/reader", "NetworkPolicy/only-frontend"} {
			if !got[want] {
				t.Errorf("%s: %s is not delivered: %v", site, want, got)
			}
		}
		if len(got) != 4 { // plus the Namespace
			t.Errorf("%s: unexpected objects %v", site, got)
		}
	}

	for _, u := range manifestsOf(t, h.mw("spoke-2", depsWorkName(h.cs()))) {
		if u.GetUID() != "" || u.GetResourceVersion() != "" {
			t.Errorf("%s carries the hub object's identity", u.GetKind())
		}
		switch u.GetKind() {
		case "Role":
			if u.GetAPIVersion() != "rbac.authorization.k8s.io/v1" {
				t.Errorf("Role apiVersion %q", u.GetAPIVersion())
			}
			got := &rbacv1.Role{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Rules, role.Rules) {
				t.Errorf("rules = %+v", got.Rules)
			}
		case "RoleBinding":
			got := &rbacv1.RoleBinding{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, got); err != nil {
				t.Fatal(err)
			}
			if got.RoleRef != rb.RoleRef || !reflect.DeepEqual(got.Subjects, rb.Subjects) {
				t.Errorf("binding = %+v %+v", got.RoleRef, got.Subjects)
			}
		case "NetworkPolicy":
			if u.GetAPIVersion() != "networking.k8s.io/v1" {
				t.Errorf("NetworkPolicy apiVersion %q", u.GetAPIVersion())
			}
			got := &networkingv1.NetworkPolicy{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Spec, np.Spec) {
				t.Errorf("spec = %+v", got.Spec)
			}
		}
	}

	// The source disappears from the hub: the copy stays on the spokes (it is
	// carried forward from the existing ManifestWork, by group and kind).
	if err := h.c.Delete(ctx, np); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := syncedObjects(t, h, "spoke-1"); !got["NetworkPolicy/only-frontend"] {
		t.Errorf("a missing source must not remove the copy: %v", got)
	}

	// Removed from the list: removed from the spokes.
	cs = h.cs()
	cs.Spec.SyncResources = cs.Spec.SyncResources[:1]
	if err := h.c.Update(ctx, cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := syncedObjects(t, h, "spoke-1"); got["RoleBinding/reader"] || got["NetworkPolicy/only-frontend"] || !got["Role/reader"] {
		t.Errorf("after trimming the list: %v", got)
	}
}
