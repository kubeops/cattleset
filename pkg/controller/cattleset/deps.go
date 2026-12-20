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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	api "kubeops.dev/cattleset/apis/apps/v1"

	core "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apiworkv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// depsWorkName is the per-CattleSet, per-cluster ManifestWork that carries the
// namespace and the objects the pods need (syncResources). It is separate from
// the workload ManifestWork so one unreadable Secret cannot block a Deployment
// update, and Deployment feedback does not carry user data.
func depsWorkName(cs *api.CattleSet) string { return manifestWorkName(cs) + "-deps" }

// syncKind is one allowed syncResources kind.
type syncKind struct {
	newObj func() client.Object
}

// syncKinds are the kinds syncResources may copy, by API group and kind. Every
// one is a namespaced object the OCM work agent can apply with its stock
// permissions (the admin ClusterRole), so none needs a grant on the spokes. A
// PersistentVolumeClaim is not here: a bound claim cannot be copied to another
// DC.
var syncKinds = map[schema.GroupKind]syncKind{
	{Kind: "ConfigMap"}:                                    {func() client.Object { return &core.ConfigMap{} }},
	{Kind: "Secret"}:                                       {func() client.Object { return &core.Secret{} }},
	{Kind: "ServiceAccount"}:                               {func() client.Object { return &core.ServiceAccount{} }},
	{Group: rbacv1.GroupName, Kind: "Role"}:                {func() client.Object { return &rbacv1.Role{} }},
	{Group: rbacv1.GroupName, Kind: "RoleBinding"}:         {func() client.Object { return &rbacv1.RoleBinding{} }},
	{Group: networkingv1.GroupName, Kind: "NetworkPolicy"}: {func() client.Object { return &networkingv1.NetworkPolicy{} }},
}

// syncRef is a validated syncResources entry.
type syncRef struct {
	Group string
	Kind  string
	Name  string
}

func (s syncRef) groupKind() schema.GroupKind { return schema.GroupKind{Group: s.Group, Kind: s.Kind} }

func (s syncRef) String() string {
	if s.Group == "" {
		return s.Kind + "/" + s.Name
	}
	return s.Kind + "." + s.Group + "/" + s.Name
}

// syncRefs returns the valid, de-duplicated entries of spec.syncResources in a
// stable order. A kind outside syncKinds is dropped (the webhook rejects it; the
// controller never copies another kind).
func syncRefs(cs *api.CattleSet) []syncRef {
	seen := map[syncRef]bool{}
	var out []syncRef
	for _, r := range cs.Spec.SyncResources {
		ref := syncRef{Kind: r.Kind, Name: r.Name}
		if r.APIGroup != nil {
			ref.Group = *r.APIGroup
		}
		if _, ok := syncKinds[ref.groupKind()]; !ok || r.Name == "" {
			continue
		}
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// copyForSpoke strips everything that belongs to the hub object (identity,
// ownership, resourceVersion, managed fields) and keeps what the pods need. A
// ServiceAccount is copied by name, labels and annotations only: its token
// Secrets and secrets list are not copied.
func copyForSpoke(cs *api.CattleSet, src client.Object) (client.Object, error) {
	labels := map[string]string{}
	for k, v := range src.GetLabels() {
		labels[k] = v
	}
	for k, v := range renderedLabels(cs, nil) {
		labels[k] = v
	}
	annotations := map[string]string{}
	for k, v := range src.GetAnnotations() {
		annotations[k] = v
	}
	delete(annotations, "kubectl.kubernetes.io/last-applied-configuration")
	meta := metav1.ObjectMeta{Name: src.GetName(), Namespace: cs.Namespace, Labels: labels}
	if len(annotations) > 0 {
		meta.Annotations = annotations
	}
	switch o := src.(type) {
	case *core.ConfigMap:
		return &core.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: meta, Data: o.Data, BinaryData: o.BinaryData, Immutable: o.Immutable}, nil
	case *core.Secret:
		return &core.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: meta, Type: o.Type, Data: o.Data, Immutable: o.Immutable}, nil
	case *core.ServiceAccount:
		return &core.ServiceAccount{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: meta}, nil
	case *rbacv1.Role:
		return &rbacv1.Role{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"}, ObjectMeta: meta, Rules: o.Rules}, nil
	case *rbacv1.RoleBinding:
		return &rbacv1.RoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"}, ObjectMeta: meta, Subjects: o.Subjects, RoleRef: o.RoleRef}, nil
	case *networkingv1.NetworkPolicy:
		return &networkingv1.NetworkPolicy{TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"}, ObjectMeta: meta, Spec: o.Spec}, nil
	}
	return nil, fmt.Errorf("syncResources: unsupported kind %T", src)
}

// refuseCopy says why a source must not be copied to the spokes, or "" when it
// may be. A RoleBinding that binds a Role is copied only with that Role: the
// hub's API server checked the binding against the hub's Role, and a spoke may
// already hold a different, broader Role of the same name, which the copy would
// otherwise bind. Listing the Role too makes the spoke's Role the hub's.
func refuseCopy(cs *api.CattleSet, src client.Object) string {
	rb, ok := src.(*rbacv1.RoleBinding)
	if !ok || rb.RoleRef.Kind != "Role" {
		return ""
	}
	for _, ref := range syncRefs(cs) {
		if ref.Group == rbacv1.GroupName && ref.Kind == "Role" && ref.Name == rb.RoleRef.Name {
			return ""
		}
	}
	return "RoleBinding " + rb.Name + " binds Role " + rb.RoleRef.Name + ", which is not in syncResources: list the Role too, so every spoke binds the hub's Role and not one that happens to share its name"
}

// depsResult is the outcome of building a herd's dependency ManifestWork.
type depsResult struct {
	// Work is the ManifestWork to apply to every Member cluster (its namespace is
	// set per cluster by the caller).
	Objects []client.Object
	// Missing names the entries whose source is not on the hub. Their copies on the
	// spokes are kept.
	Missing []syncRef
	// Refused says why an entry that exists on the hub was not copied. Its copy
	// is not carried either, so it is removed from the spokes.
	Refused []string
	// Work is the deps ManifestWork as the hub holds it after the apply, with the
	// work agent's last reported status.
	Work *apiworkv1.ManifestWork
}

// buildDeps reads every listed object from the hub namespace. A source that is
// not there is not deleted from the spokes: the copy already in the existing
// ManifestWork is carried forward, and the entry is reported as missing. Nothing
// is removed because of a read error. An entry removed from the list is simply
// not carried, which removes it from the spokes.
func (r *Reconciler) buildDeps(ctx context.Context, cs *api.CattleSet, existing *apiworkv1.ManifestWork) (depsResult, error) {
	var res depsResult
	res.Objects = append(res.Objects, &core.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: cs.Namespace, Labels: renderedLabels(cs, nil)},
	})
	carried := carriedManifests(existing)
	for _, ref := range syncRefs(cs) {
		k := syncKinds[ref.groupKind()]
		src := k.newObj()
		err := r.reader().Get(ctx, client.ObjectKey{Namespace: cs.Namespace, Name: ref.Name}, src)
		switch {
		case err == nil:
			if why := refuseCopy(cs, src); why != "" {
				res.Refused = append(res.Refused, why)
				continue
			}
			cp, cerr := copyForSpoke(cs, src)
			if cerr != nil {
				return res, cerr
			}
			res.Objects = append(res.Objects, cp)
		case apierrors.IsNotFound(err):
			res.Missing = append(res.Missing, ref)
			if u, ok := carried[ref]; ok {
				res.Objects = append(res.Objects, u)
			}
		default:
			// A read error is neither "present" nor "gone": keep what is there.
			res.Missing = append(res.Missing, ref)
			if u, ok := carried[ref]; ok {
				res.Objects = append(res.Objects, u)
			}
			return res, err
		}
	}
	return res, nil
}

// carriedManifests indexes the synced objects already in a deps ManifestWork.
func carriedManifests(mw *apiworkv1.ManifestWork) map[syncRef]client.Object {
	out := map[syncRef]client.Object{}
	if mw == nil {
		return out
	}
	for _, m := range mw.Spec.Workload.Manifests {
		u := &unstructured.Unstructured{}
		raw := m.Raw
		if raw == nil && m.Object != nil {
			if un, ok := m.Object.(*unstructured.Unstructured); ok {
				u = un.DeepCopy()
				raw = nil
			}
		}
		if raw != nil {
			if err := u.UnmarshalJSON(raw); err != nil {
				continue
			}
		}
		gk := u.GroupVersionKind().GroupKind()
		if _, ok := syncKinds[gk]; !ok {
			continue
		}
		out[syncRef{Group: gk.Group, Kind: gk.Kind, Name: u.GetName()}] = u
	}
	return out
}

// buildDepsManifestWork packs the namespace and the synced objects for one
// cluster. The Namespace is never deleted with the work (Orphan): other
// workloads may share it.
func buildDepsManifestWork(cs *api.CattleSet, cluster string, objs []client.Object) (*apiworkv1.ManifestWork, error) {
	manifests := make([]apiworkv1.Manifest, 0, len(objs))
	var configs []apiworkv1.ManifestConfigOption
	for _, obj := range objs {
		u, err := toUnstructured(obj)
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, apiworkv1.Manifest{RawExtension: rawOf(u)})
		if ns, ok := obj.(*core.Namespace); ok {
			configs = append(configs, apiworkv1.ManifestConfigOption{
				ResourceIdentifier: apiworkv1.ResourceIdentifier{Group: "", Resource: "namespaces", Name: ns.Name},
			})
		}
	}
	labels := renderedLabels(cs, &cluster)
	labels[api.ManifestWorkClusterNameLabel] = cluster
	return &apiworkv1.ManifestWork{
		TypeMeta:   metav1.TypeMeta{APIVersion: "work.open-cluster-management.io/v1", Kind: "ManifestWork"},
		ObjectMeta: metav1.ObjectMeta{Name: depsWorkName(cs), Namespace: cluster, Labels: labels},
		Spec: apiworkv1.ManifestWorkSpec{
			Workload:        apiworkv1.ManifestsTemplate{Manifests: manifests},
			ManifestConfigs: configs,
			DeleteOption:    &apiworkv1.DeleteOption{PropagationPolicy: apiworkv1.DeletePropagationPolicyTypeSelectivelyOrphan, SelectivelyOrphan: &apiworkv1.SelectivelyOrphan{OrphaningRules: []apiworkv1.OrphaningRule{{Resource: "namespaces", Name: cs.Namespace}}}},
		},
	}, nil
}

// depsCurrent reports whether the work agent has applied the deps ManifestWork's
// current generation: Applied is True and was recorded for this generation, not
// for an earlier one that the hub has since changed.
func depsCurrent(mw *apiworkv1.ManifestWork) bool {
	if mw == nil {
		return false
	}
	c := meta.FindStatusCondition(mw.Status.Conditions, apiworkv1.WorkApplied)
	return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration >= mw.Generation
}

// syncHash hashes the data of every synced ConfigMap and Secret. The hash is
// salted with the CattleSet's UID and covers keys and values, so any data change
// changes it, a ServiceAccount (which has no data) does not, and key order does
// not. A source that is not on the hub hashes as missing, so a deleted Secret
// whose copy the spokes keep does not churn the pods more than once. A read
// error is returned, never hashed: it must not look like a change.
func (r *Reconciler) syncHash(ctx context.Context, cs *api.CattleSet) (string, error) {
	h := sha256.New()
	put := func(format string, args ...any) { _, _ = fmt.Fprintf(h, format, args...) }
	put("%s\n", cs.UID)
	for _, ref := range syncRefs(cs) {
		if ref.Group != "" || ref.Kind != "ConfigMap" && ref.Kind != "Secret" {
			continue
		}
		put("%s\n", ref.String())
		var data map[string][]byte
		src := syncKinds[ref.groupKind()].newObj()
		err := r.reader().Get(ctx, client.ObjectKey{Namespace: cs.Namespace, Name: ref.Name}, src)
		switch {
		case apierrors.IsNotFound(err):
			put("missing\n")
			continue
		case err != nil:
			return "", err
		}
		switch o := src.(type) {
		case *core.ConfigMap:
			data = map[string][]byte{}
			for k, v := range o.Data {
				data["d/"+k] = []byte(v)
			}
			for k, v := range o.BinaryData {
				data["b/"+k] = v
			}
		case *core.Secret:
			data = map[string][]byte{}
			for k, v := range o.Data {
				data["d/"+k] = v
			}
		}
		keys := make([]string, 0, len(data))
		for k := range data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			sum := sha256.Sum256(data[k])
			put("%s=%x\n", k, sum)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// stampSyncHash puts the synced-data hash on this reconcile's pod template, so it
// is part of the template revision.
func (r *Reconciler) stampSyncHash(ctx context.Context, cs *api.CattleSet) error {
	hash, err := r.syncHash(ctx, cs)
	if err != nil {
		return err
	}
	ann := map[string]string{}
	for k, v := range cs.Spec.Template.Annotations {
		ann[k] = v
	}
	ann[api.SyncHashAnnotation] = hash
	cs.Spec.Template.Annotations = ann
	return nil
}

// depsApplied reports whether the deps ManifestWork is applied on its cluster.
func depsApplied(mw *apiworkv1.ManifestWork) bool {
	return mw != nil && meta.IsStatusConditionTrue(mw.Status.Conditions, apiworkv1.WorkApplied)
}

// --- finalizer and pruning (review G5) ---

// ownedManifestWorks lists every ManifestWork this CattleSet owns, in any cluster
// namespace, by identity label: they cannot carry an owner reference because they
// live in the managed-cluster namespaces on the hub.
func (r *Reconciler) ownedManifestWorks(ctx context.Context, cs *api.CattleSet) ([]apiworkv1.ManifestWork, error) {
	list := &apiworkv1.ManifestWorkList{}
	if err := r.List(ctx, list, client.MatchingLabels(cs.OffsetLabels())); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// pruneManifestWorks deletes the ManifestWorks of clusters that are no longer
// Member sites, so removing a cluster from the PlacementPolicy removes the
// workload from it.
func (r *Reconciler) pruneManifestWorks(ctx context.Context, cs *api.CattleSet, members map[string]bool) error {
	owned, err := r.ownedManifestWorks(ctx, cs)
	if err != nil {
		return err
	}
	for i := range owned {
		mw := &owned[i]
		if members[mw.Namespace] {
			continue
		}
		if err := r.Delete(ctx, mw); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		r.event(cs, "Normal", "SitePruned", "removed the workload from "+mw.Namespace+", which is no longer a Member cluster")
	}
	return nil
}

// deleteManifestWorks removes every ManifestWork this CattleSet owns.
func (r *Reconciler) deleteManifestWorks(ctx context.Context, cs *api.CattleSet) error {
	return r.pruneManifestWorks(ctx, cs, nil)
}
