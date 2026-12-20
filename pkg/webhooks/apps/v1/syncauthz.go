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
	"fmt"

	api "kubeops.dev/cattleset/apis/apps/v1"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// AccessChecker answers whether user may perform verb on group/resource in a
// namespace. The webhook's default asks the API server (SubjectAccessReview).
type AccessChecker func(ctx context.Context, user authenticationv1.UserInfo, namespace, verb, group, resource string) (bool, error)

// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// SubjectAccessReviewChecker is the AccessChecker backed by the API server.
func SubjectAccessReviewChecker(c client.Client) AccessChecker {
	return func(ctx context.Context, user authenticationv1.UserInfo, namespace, verb, group, resource string) (bool, error) {
		extra := map[string]authorizationv1.ExtraValue{}
		for k, v := range user.Extra {
			extra[k] = authorizationv1.ExtraValue(v)
		}
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   user.Username,
			Groups: user.Groups,
			UID:    user.UID,
			Extra:  extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: namespace, Verb: verb, Group: group, Resource: resource,
			},
		}}
		if err := c.Create(ctx, sar); err != nil {
			return false, err
		}
		return sar.Status.Allowed, nil
	}
}

var rbacResources = map[string]string{"Role": "roles", "RoleBinding": "rolebindings"}

// authorizeSyncedRBAC lets a CattleSet list a Role or RoleBinding in
// syncResources only when its author may create one in the namespace. Copying
// RBAC to every spoke must not be a way around the hub's own RBAC: someone who
// may edit the CattleSet but not create RoleBindings could otherwise copy an
// existing binding (an admin's, say) to all the DCs. Only entries added by this
// request are checked, so an unrelated edit by a less privileged user (or a
// controller) does not fail on entries an administrator added earlier. A check
// that cannot be made rejects the entry.
func authorizeSyncedRBAC(ctx context.Context, check AccessChecker, oldCS, newCS *api.CattleSet) field.ErrorList {
	before := map[string]bool{}
	if oldCS != nil {
		for _, r := range oldCS.Spec.SyncResources {
			before[normalized(r)] = true
		}
	}
	var errs field.ErrorList
	asked := map[string]error{}
	var user *authenticationv1.UserInfo
	for i, r := range newCS.Spec.SyncResources {
		resource, ok := rbacResources[r.Kind]
		if !ok || ptr.Deref(r.APIGroup, "") != rbacv1.GroupName || before[normalized(r)] {
			continue
		}
		p := field.NewPath("spec", "syncResources").Index(i)
		if user == nil {
			req, err := admission.RequestFromContext(ctx)
			if err != nil {
				return append(errs, field.Forbidden(p, "cannot tell who is asking, so cannot check that they may create "+resource))
			}
			user = &req.UserInfo
		}
		err, done := asked[resource]
		if !done {
			allowed, cerr := check(ctx, *user, newCS.Namespace, "create", rbacv1.GroupName, resource)
			switch {
			case cerr != nil:
				err = fmt.Errorf("checking whether %s may create %s: %w", user.Username, resource, cerr)
			case !allowed:
				err = fmt.Errorf("%s may not create %s in namespace %s, so may not copy them to the spokes", user.Username, resource, newCS.Namespace)
			}
			asked[resource] = err
		}
		if err != nil {
			errs = append(errs, field.Forbidden(p, err.Error()))
		}
	}
	return errs
}

// normalized is an entry's identity: an absent and an empty apiGroup are the same.
func normalized(r api.CattleSyncRef) string {
	return ptr.Deref(r.APIGroup, "") + "/" + r.Kind + "/" + r.Name
}
