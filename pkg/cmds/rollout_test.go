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

package cmds

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/cattleset"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func template(image string, env ...core.EnvVar) core.PodTemplateSpec {
	return core.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
		Spec:       core.PodSpec{Containers: []core.Container{{Name: "web", Image: image, Env: env}}},
	}
}

func revision(t *testing.T, cs *api.CattleSet, tmpl core.PodTemplateSpec, n int64) *apps.ControllerRevision {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"spec": map[string]any{"template": tmpl}})
	if err != nil {
		t.Fatal(err)
	}
	return &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cs.Namespace, Name: cattleset.RevisionName(cs.Name, tmpl),
			Labels:          map[string]string{api.CattleSetNameLabel: cs.Name},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeGroupVersion.String(), Kind: api.ResourceKindCattleSet, Name: cs.Name, UID: cs.UID, Controller: ptr.To(true)}},
		},
		Data:     runtime.RawExtension{Raw: raw},
		Revision: n,
	}
}

// rolloutWorld is a CattleSet currently at v3, with v1, v2 and v3 recorded. v3
// added an env var that v1 and v2 do not have.
func rolloutWorld(t *testing.T) (client.Client, *api.CattleSet) {
	t.Helper()
	cs := &api.CattleSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web", UID: "uid-web"},
		Spec:       api.CattleSetSpec{Template: template("web:v3", core.EnvVar{Name: "NEW_FLAG", Value: "on"})},
	}
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, apps.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(
		cs,
		revision(t, cs, template("web:v1"), 1),
		revision(t, cs, template("web:v2"), 2),
		revision(t, cs, cs.Spec.Template, 3),
	).Build()
	return c, cs
}

func current(t *testing.T, c client.Client) core.PodTemplateSpec {
	t.Helper()
	cs := &api.CattleSet{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "shop", Name: "web"}, cs); err != nil {
		t.Fatal(err)
	}
	return cs.Spec.Template
}

func TestRolloutUndoGoesToThePreviousRevision(t *testing.T) {
	c, _ := rolloutWorld(t)
	var out bytes.Buffer
	if err := RolloutUndo(context.Background(), c, "shop", "web", 0, &out); err != nil {
		t.Fatal(err)
	}
	got := current(t, c)
	if got.Spec.Containers[0].Image != "web:v2" {
		t.Fatalf("image = %q, want web:v2", got.Spec.Containers[0].Image)
	}
	// The whole template is replaced: a field only the newer revision had must
	// not survive the rollback.
	if len(got.Spec.Containers[0].Env) != 0 {
		t.Fatalf("env from v3 survived the rollback: %v", got.Spec.Containers[0].Env)
	}
	if !strings.Contains(out.String(), "rolled back to revision 2") {
		t.Fatalf("output: %q", out.String())
	}
}

func TestRolloutUndoRestoresTheChangeCause(t *testing.T) {
	c, cs := rolloutWorld(t)
	v1 := revision(t, cs, template("web:v1"), 1)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(v1), v1); err != nil {
		t.Fatal(err)
	}
	v1.Annotations = map[string]string{cattleset.ChangeCauseAnnotation: "release 1"}
	if err := c.Update(context.Background(), v1); err != nil {
		t.Fatal(err)
	}
	live := &api.CattleSet{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(cs), live); err != nil {
		t.Fatal(err)
	}
	live.Annotations = map[string]string{cattleset.ChangeCauseAnnotation: "release 3"}
	if err := c.Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}

	if err := RolloutUndo(context.Background(), c, "shop", "web", 1, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(cs), live); err != nil {
		t.Fatal(err)
	}
	if got := live.Annotations[cattleset.ChangeCauseAnnotation]; got != "release 1" {
		t.Fatalf("change cause = %q, want the target revision's", got)
	}
	// A target without a cause removes the current one rather than keep a
	// cause that describes another template.
	if err := RolloutUndo(context.Background(), c, "shop", "web", 2, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(cs), live); err != nil {
		t.Fatal(err)
	}
	if got, has := live.Annotations[cattleset.ChangeCauseAnnotation]; has {
		t.Fatalf("change cause = %q, want none", got)
	}
}

func TestRolloutUndoToARevision(t *testing.T) {
	c, _ := rolloutWorld(t)
	if err := RolloutUndo(context.Background(), c, "shop", "web", 1, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if img := current(t, c).Spec.Containers[0].Image; img != "web:v1" {
		t.Fatalf("image = %q, want web:v1", img)
	}
}

func TestRolloutUndoRefusals(t *testing.T) {
	c, _ := rolloutWorld(t)
	if err := RolloutUndo(context.Background(), c, "shop", "web", 9, &bytes.Buffer{}); err == nil {
		t.Fatal("an unknown revision must be an error")
	}
	var out bytes.Buffer
	if err := RolloutUndo(context.Background(), c, "shop", "web", 3, &out); err != nil || !strings.Contains(out.String(), "already at revision 3") {
		t.Fatalf("rolling back to the current revision is a no-op: err=%v out=%q", err, out.String())
	}
	if img := current(t, c).Spec.Containers[0].Image; img != "web:v3" {
		t.Fatalf("a refused undo changed the template: %q", img)
	}
}

func TestRolloutUndoWithNoHistory(t *testing.T) {
	cs := &api.CattleSet{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web", UID: "uid-web"}, Spec: api.CattleSetSpec{Template: template("web:v1")}}
	s := runtime.NewScheme()
	_ = api.AddToScheme(s)
	_ = apps.AddToScheme(s)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cs, revision(t, cs, cs.Spec.Template, 1)).Build()
	if err := RolloutUndo(context.Background(), c, "shop", "web", 0, &bytes.Buffer{}); err == nil {
		t.Fatal("no earlier revision must be an error")
	}
}

func TestRolloutHistoryMarksTheCurrentRevision(t *testing.T) {
	c, _ := rolloutWorld(t)
	var out bytes.Buffer
	if err := RolloutHistory(context.Background(), c, "shop", "web", &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("want a header and three revisions:\n%s", out.String())
	}
	if f := strings.Fields(lines[3]); len(f) < 2 || f[0] != "3" || f[1] != "*" {
		t.Fatalf("revision 3 must be marked current:\n%s", out.String())
	}
	if f := strings.Fields(lines[1]); len(f) > 1 && f[1] == "*" {
		t.Fatalf("revision 1 is not current:\n%s", out.String())
	}
}
