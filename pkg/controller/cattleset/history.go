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
	"encoding/json"
	"fmt"
	"sort"

	api "kubeops.dev/cattleset/apis/apps/v1"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// Rollout history. Each distinct pod template a CattleSet has carried is kept as
// an apps/v1 ControllerRevision in the CattleSet's namespace, owned by it, the way
// StatefulSet and DaemonSet keep theirs. The per-site Deployments keep their own
// ReplicaSets, but those are per site and the controller would revert a rollback
// made there; the hub's history is the one that can be rolled back to.
//
// The controller only records history. Rolling back replaces spec.template with a
// recorded one, which is a client-side spec edit exactly like
// `kubectl rollout undo deployment` (see `cattleset rollout undo`): the controller
// never writes the CattleSet spec.

// ChangeCauseAnnotation is the annotation kubectl and Deployments use for a
// revision's change cause. It is copied from the CattleSet onto the revision.
const ChangeCauseAnnotation = "kubernetes.io/change-cause"

// revisionData is the ControllerRevision payload: the pod template, in the shape
// of the CattleSet spec it came from.
type revisionData struct {
	Spec struct {
		Template core.PodTemplateSpec `json:"template"`
	} `json:"spec"`
}

// RevisionName is the ControllerRevision name for a pod template: the CattleSet
// name and a content hash, so the same template always maps to the same object.
func RevisionName(csName string, tmpl core.PodTemplateSpec) string {
	raw, _ := json.Marshal(tmpl)
	sum := sha256.Sum256(raw)
	prefix := csName
	if len(prefix) > 241 {
		prefix = prefix[:241]
	}
	return prefix + "-" + hex.EncodeToString(sum[:])[:10]
}

// RevisionTemplate decodes the pod template a ControllerRevision recorded.
func RevisionTemplate(cr *apps.ControllerRevision) (core.PodTemplateSpec, error) {
	var d revisionData
	if err := json.Unmarshal(cr.Data.Raw, &d); err != nil {
		return core.PodTemplateSpec{}, fmt.Errorf("revision %s: %w", cr.Name, err)
	}
	return d.Spec.Template, nil
}

// OwnedRevisions lists the ControllerRevisions recorded for cs, oldest first.
func OwnedRevisions(ctx context.Context, rd client.Reader, cs *api.CattleSet) ([]apps.ControllerRevision, error) {
	list := &apps.ControllerRevisionList{}
	if err := rd.List(ctx, list, client.InNamespace(cs.Namespace), client.MatchingLabels{api.CattleSetNameLabel: cs.Name}); err != nil {
		return nil, err
	}
	var out []apps.ControllerRevision
	for _, cr := range list.Items {
		if metav1.IsControlledBy(&cr, cs) {
			out = append(out, cr)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Revision < out[j].Revision })
	return out, nil
}

func historyLimit(cs *api.CattleSet) int {
	if cs.Spec.RevisionHistoryLimit != nil && *cs.Spec.RevisionHistoryLimit >= 0 {
		return int(*cs.Spec.RevisionHistoryLimit)
	}
	return 10
}

// historyKey is what was last recorded for a herd: a template change or a new
// limit is what makes recording necessary again.
type historyKey struct {
	uid   types.UID
	name  string
	limit int
}

// syncHistory records the current pod template as the newest revision and trims
// old ones beyond revisionHistoryLimit (the current revision is never counted or
// trimmed). It reads and writes the API only when the template or the limit
// changed since the last successful pass.
func (r *Reconciler) syncHistory(ctx context.Context, cs *api.CattleSet) error {
	if cs.DeletionTimestamp != nil {
		return nil
	}
	key := client.ObjectKeyFromObject(cs)
	want := historyKey{uid: cs.UID, name: RevisionName(cs.Name, cs.Spec.Template), limit: historyLimit(cs)}
	if last, ok := r.historySynced.Load(key); ok && last.(historyKey) == want {
		return nil
	}

	revs, err := OwnedRevisions(ctx, r.reader(), cs)
	if err != nil {
		return err
	}
	var maxRev int64
	var cur *apps.ControllerRevision
	for i := range revs {
		if revs[i].Revision > maxRev {
			maxRev = revs[i].Revision
		}
		if revs[i].Name == want.name {
			cur = &revs[i]
		}
	}

	switch {
	case cur == nil:
		cr, err := newRevision(cs, want.name, maxRev+1, r.Scheme)
		if err != nil {
			return err
		}
		if err := r.Create(ctx, cr); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return err
			}
			// Same name, not ours (another CattleSet's leftover with our name):
			// leave it alone and say so once; the next template change records
			// normally.
			r.historySynced.Store(key, want)
			return fmt.Errorf("controllerrevision %s/%s exists and is not owned by this CattleSet", cs.Namespace, want.name)
		}
		revs = append(revs, *cr)
	case cur.Revision < maxRev:
		// Back to an earlier template (a rollback): it becomes the newest revision,
		// as with StatefulSet and Deployment.
		orig := cur.DeepCopy()
		cur.Revision = maxRev + 1
		if cause, ok := cs.Annotations[ChangeCauseAnnotation]; ok {
			if cur.Annotations == nil {
				cur.Annotations = map[string]string{}
			}
			cur.Annotations[ChangeCauseAnnotation] = cause
		}
		if err := r.Patch(ctx, cur, client.MergeFrom(orig)); err != nil {
			return err
		}
	}

	sort.Slice(revs, func(i, j int) bool { return revs[i].Revision < revs[j].Revision })
	var old []apps.ControllerRevision
	for _, cr := range revs {
		if cr.Name != want.name {
			old = append(old, cr)
		}
	}
	for i := 0; i < len(old)-want.limit; i++ {
		if err := r.Delete(ctx, &old[i]); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	r.historySynced.Store(key, want)
	return nil
}

func newRevision(cs *api.CattleSet, name string, revision int64, scheme *runtime.Scheme) (*apps.ControllerRevision, error) {
	var d revisionData
	d.Spec.Template = cs.Spec.Template
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	cr := &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cs.Namespace,
			Name:      name,
			Labels: map[string]string{
				api.CattleSetNameLabel: cs.Name,
				api.RevisionLabel:      revisionHash(cs.Spec.Template),
			},
		},
		Data:     runtime.RawExtension{Raw: raw},
		Revision: revision,
	}
	if cause, ok := cs.Annotations[ChangeCauseAnnotation]; ok {
		cr.Annotations = map[string]string{ChangeCauseAnnotation: cause}
	}
	if err := controllerutil.SetControllerReference(cs, cr, scheme); err != nil {
		return nil, err
	}
	return cr, nil
}
