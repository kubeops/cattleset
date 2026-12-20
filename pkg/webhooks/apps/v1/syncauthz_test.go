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

package v1

import (
	"context"
	"errors"
	"strings"
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// checker allows exactly the (user, resource) pairs it is given, and records
// what it was asked.
type checker struct {
	allow map[string]bool
	err   error
	asked []string
}

func (c *checker) check(_ context.Context, u authenticationv1.UserInfo, ns, verb, group, resource string) (bool, error) {
	c.asked = append(c.asked, u.Username+" "+verb+" "+group+"/"+resource+" in "+ns)
	if c.err != nil {
		return false, c.err
	}
	return c.allow[u.Username+" "+resource], nil
}

func asUser(name string) context.Context {
	return admission.NewContextWithRequest(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{UserInfo: authenticationv1.UserInfo{Username: name}}})
}

func withSync(refs ...api.CattleSyncRef) *api.CattleSet {
	cs := herd(api.CattleModeAuto)
	cs.Spec.SyncResources = refs
	return cs
}

var (
	roleBinding = api.CattleSyncRef{APIGroup: ptr.To("rbac.authorization.k8s.io"), Kind: "RoleBinding", Name: "admins"}
	role        = api.CattleSyncRef{APIGroup: ptr.To("rbac.authorization.k8s.io"), Kind: "Role", Name: "reader"}
	configMap   = api.CattleSyncRef{Kind: "ConfigMap", Name: "cfg"}
	netpol      = api.CattleSyncRef{APIGroup: ptr.To("networking.k8s.io"), Kind: "NetworkPolicy", Name: "deny"}
)

func TestSyncedRBACNeedsTheAuthorsPermission(t *testing.T) {
	c := &checker{allow: map[string]bool{"admin rolebindings": true, "admin roles": true}}

	if errs := authorizeSyncedRBAC(asUser("admin"), c.check, nil, withSync(roleBinding, role)); len(errs) != 0 {
		t.Fatalf("an author who may create both must be accepted: %v", errs)
	}
	errs := authorizeSyncedRBAC(asUser("dev"), c.check, nil, withSync(configMap, roleBinding))
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "dev may not create rolebindings") || !strings.Contains(errs[0].Field, "syncResources[1]") {
		t.Fatalf("an author who may not create RoleBindings must be refused on that entry: %v", errs)
	}
}

func TestSyncedRBACChecksOnlyAddedEntries(t *testing.T) {
	c := &checker{allow: map[string]bool{}}
	old := withSync(roleBinding)
	// A user without RBAC rights changes something else (here: adds a ConfigMap
	// and a NetworkPolicy). The RoleBinding an administrator added earlier is
	// not re-checked against them.
	if errs := authorizeSyncedRBAC(asUser("dev"), c.check, old, withSync(roleBinding, configMap, netpol)); len(errs) != 0 {
		t.Fatalf("existing RBAC entries must not be re-checked: %v", errs)
	}
	if len(c.asked) != 0 {
		t.Fatalf("no access check was needed, asked %v", c.asked)
	}
	// The old object's entry is a different pointer to an equal group: still the
	// same entry.
	same := api.CattleSyncRef{APIGroup: ptr.To("rbac.authorization.k8s.io"), Kind: "RoleBinding", Name: "admins"}
	if errs := authorizeSyncedRBAC(asUser("dev"), c.check, old, withSync(same)); len(errs) != 0 {
		t.Fatalf("an equal entry is not a new one: %v", errs)
	}
	// A newly added Role is checked.
	if errs := authorizeSyncedRBAC(asUser("dev"), c.check, old, withSync(roleBinding, role)); len(errs) != 1 {
		t.Fatalf("a newly added Role must be checked: %v", errs)
	}
}

func TestSyncedRBACFailsClosed(t *testing.T) {
	c := &checker{err: errors.New("apiserver unavailable")}
	if errs := authorizeSyncedRBAC(asUser("admin"), c.check, nil, withSync(role)); len(errs) != 1 {
		t.Fatalf("a check that cannot be made must reject: %v", errs)
	}
	// No admission request in the context: we cannot tell who is asking.
	if errs := authorizeSyncedRBAC(context.Background(), (&checker{allow: map[string]bool{"admin roles": true}}).check, nil, withSync(role)); len(errs) != 1 {
		t.Fatalf("an unknown author must be refused: %v", errs)
	}
}

func TestSyncedRBACAsksOncePerKind(t *testing.T) {
	c := &checker{allow: map[string]bool{"admin roles": true}}
	two := api.CattleSyncRef{APIGroup: ptr.To("rbac.authorization.k8s.io"), Kind: "Role", Name: "writer"}
	if errs := authorizeSyncedRBAC(asUser("admin"), c.check, nil, withSync(role, two)); len(errs) != 0 {
		t.Fatal(errs)
	}
	if len(c.asked) != 1 || c.asked[0] != "admin create rbac.authorization.k8s.io/roles in "+withSync().Namespace {
		t.Fatalf("asked %v", c.asked)
	}
}
