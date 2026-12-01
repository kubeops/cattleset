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
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func historyHerd(image string, limit int32) *api.CattleSet {
	return &api.CattleSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: "orders-api", UID: "uid-orders-api"},
		Spec: api.CattleSetSpec{
			RevisionHistoryLimit: ptr.To(limit),
			Template: core.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "orders-api"}},
				Spec:       core.PodSpec{Containers: []core.Container{{Name: "api", Image: image}}},
			},
		},
	}
}

func historyReconciler(t *testing.T, objs ...client.Object) *Reconciler {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{core.AddToScheme, apps.AddToScheme, api.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	return &Reconciler{Client: c, Reader: c, Scheme: s}
}

// revisions returns image -> revision number for cs's recorded history.
func revisions(t *testing.T, r *Reconciler, cs *api.CattleSet) map[string]int64 {
	t.Helper()
	revs, err := OwnedRevisions(context.Background(), r.Client, cs)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for i := range revs {
		tmpl, err := RevisionTemplate(&revs[i])
		if err != nil {
			t.Fatal(err)
		}
		out[tmpl.Spec.Containers[0].Image] = revs[i].Revision
	}
	return out
}

func (r *Reconciler) mustSyncHistory(t *testing.T, cs *api.CattleSet) {
	t.Helper()
	if err := r.syncHistory(context.Background(), cs); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryRecordsEachTemplateOnce(t *testing.T) {
	r := historyReconciler(t)
	cs := historyHerd("api:v1", 10)
	r.mustSyncHistory(t, cs)
	r.mustSyncHistory(t, cs) // no change, no new revision

	cs.Spec.Template.Spec.Containers[0].Image = "api:v2"
	r.mustSyncHistory(t, cs)

	got := revisions(t, r, cs)
	if len(got) != 2 || got["api:v1"] != 1 || got["api:v2"] != 2 {
		t.Fatalf("history = %v, want v1=1 v2=2", got)
	}

	// Going back to v1 (a rollback) makes v1 the newest revision; it is not
	// recorded twice.
	cs.Spec.Template.Spec.Containers[0].Image = "api:v1"
	r.mustSyncHistory(t, cs)
	got = revisions(t, r, cs)
	if len(got) != 2 || got["api:v1"] != 3 || got["api:v2"] != 2 {
		t.Fatalf("after rollback history = %v, want v1=3 v2=2", got)
	}
}

func TestHistoryKeepsTheCurrentPlusTheLimit(t *testing.T) {
	r := historyReconciler(t)
	cs := historyHerd("api:v1", 2)
	for _, img := range []string{"api:v1", "api:v2", "api:v3", "api:v4", "api:v5"} {
		cs.Spec.Template.Spec.Containers[0].Image = img
		r.mustSyncHistory(t, cs)
	}
	got := revisions(t, r, cs)
	if len(got) != 3 || got["api:v3"] != 3 || got["api:v4"] != 4 || got["api:v5"] != 5 {
		t.Fatalf("history = %v, want v3, v4 and the current v5", got)
	}

	// A limit of zero keeps only the current template.
	cs.Spec.RevisionHistoryLimit = ptr.To[int32](0)
	r.mustSyncHistory(t, cs)
	got = revisions(t, r, cs)
	if len(got) != 1 || got["api:v5"] != 5 {
		t.Fatalf("history = %v, want only the current v5", got)
	}
}

func TestHistoryLeavesOtherOwnersAlone(t *testing.T) {
	// A revision with our name label but another owner (a deleted and recreated
	// CattleSet's leftover, or someone else's object) is neither ours to count
	// nor ours to trim.
	stranger := &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "orders", Name: "orders-api-stranger",
			Labels:          map[string]string{api.CattleSetNameLabel: "orders-api"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeGroupVersion.String(), Kind: api.ResourceKindCattleSet, Name: "orders-api", UID: "uid-old", Controller: ptr.To(true)}},
		},
		Revision: 41,
	}
	r := historyReconciler(t, stranger)
	cs := historyHerd("api:v1", 0)
	r.mustSyncHistory(t, cs)
	cs.Spec.Template.Spec.Containers[0].Image = "api:v2"
	r.mustSyncHistory(t, cs)

	if got := revisions(t, r, cs); len(got) != 1 || got["api:v2"] != 2 {
		t.Fatalf("history = %v, want only v2 numbered from our own revisions", got)
	}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(stranger), &apps.ControllerRevision{}); err != nil {
		t.Fatalf("another owner's revision must not be deleted: %v", err)
	}
}

func TestHistoryCopiesTheChangeCause(t *testing.T) {
	r := historyReconciler(t)
	cs := historyHerd("api:v1", 10)
	cs.Annotations = map[string]string{ChangeCauseAnnotation: "release 1.0"}
	r.mustSyncHistory(t, cs)
	revs, err := OwnedRevisions(context.Background(), r.Client, cs)
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 1 || revs[0].Annotations[ChangeCauseAnnotation] != "release 1.0" {
		t.Fatalf("change cause not recorded: %+v", revs)
	}
	if revs[0].Labels[api.RevisionLabel] != revisionHash(cs.Spec.Template) {
		t.Fatalf("revision label %q must match the site revision hash %q", revs[0].Labels[api.RevisionLabel], revisionHash(cs.Spec.Template))
	}
}

func TestHistoryReportsANameTakenByAnotherOwnerOnce(t *testing.T) {
	cs := historyHerd("api:v1", 10)
	taken := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Namespace: "orders", Name: RevisionName(cs.Name, cs.Spec.Template)}}
	r := historyReconciler(t, taken)
	if err := r.syncHistory(context.Background(), cs); err == nil {
		t.Fatal("a name owned by someone else must be reported")
	}
	if err := r.syncHistory(context.Background(), cs); err != nil {
		t.Fatalf("and reported once, not on every pass: %v", err)
	}
}

func TestHistorySkipsADeletingCattleSet(t *testing.T) {
	r := historyReconciler(t)
	cs := historyHerd("api:v1", 10)
	cs.DeletionTimestamp = ptr.To(metav1.Now())
	r.mustSyncHistory(t, cs)
	if got := revisions(t, r, cs); len(got) != 0 {
		t.Fatalf("a deleting CattleSet must record nothing, got %v", got)
	}
}
