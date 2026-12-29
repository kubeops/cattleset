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

// Regression tests for the faults the 2026-11-28 lab drill found (CattleSet app
// plus Postgres on a stretched hub with a real OCM work agent).

import (
	"fmt"
	"strings"
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/jsonpath"
)

// resolve evaluates a feedback path the way the OCM work agent does (v1.3.1,
// statusfeedback.getValueByJsonPath): client-go jsonpath over the whole object.
func resolve(t *testing.T, path string, obj map[string]any) (any, bool) {
	t.Helper()
	j := jsonpath.New("feedback").AllowMissingKeys(true)
	if err := j.Parse(fmt.Sprintf("{%s}", path)); err != nil {
		t.Fatalf("parse %q: %v", path, err)
	}
	res, err := j.FindResults(obj)
	if err != nil {
		t.Fatalf("find %q: %v", path, err)
	}
	if len(res) == 0 || len(res[0]) == 0 {
		return nil, false
	}
	return res[0][0].Interface(), true
}

// The hub never saw admission on the lab: the bracketed ['key'] form resolves to
// nothing in client-go jsonpath, so every gated site read as Unknown.
func TestFeedbackPathsResolveOnTheWorkAgent(t *testing.T) {
	svc := map[string]any{"metadata": map[string]any{"annotations": map[string]any{
		api.AdmissionAnnotation:          "Admitted",
		api.AdmissionHeartbeatAnnotation: "2026-11-28T02:16:39Z",
	}}}
	cfg := gatedServiceConfig(&core.Service{})
	want := map[string]string{feedbackAdmission: "Admitted", feedbackHeartbeat: "2026-11-28T02:16:39Z"}
	for _, p := range cfg.FeedbackRules[0].JsonPaths {
		got, ok := resolve(t, p.Path, svc)
		if !ok || got != want[p.Name] {
			t.Errorf("%s (%s) = %v, %v; want %q", p.Name, p.Path, got, ok, want[p.Name])
		}
	}

	dep := map[string]any{
		"metadata": map[string]any{
			"generation": int64(4), "labels": map[string]any{api.RevisionLabel: "abc123"}, "uid": "3f1c",
			"managedFields": []any{
				map[string]any{"manager": "work-agent", "operation": "Apply"},
				map[string]any{"manager": api.ReplicasClaimManager, "operation": "Apply"},
			},
		},
		"spec": map[string]any{"replicas": int64(2)},
		"status": map[string]any{
			"observedGeneration": int64(4), "readyReplicas": int64(2), "updatedReplicas": int64(2), "availableReplicas": int64(2), "replicas": int64(2),
			"conditions": []any{map[string]any{"type": "Available", "reason": "MinimumReplicasAvailable"}, map[string]any{"type": "Progressing", "reason": "ProgressDeadlineExceeded"}},
		},
	}
	for _, p := range deploymentFeedbackConfig(&apps.Deployment{}).FeedbackRules[0].JsonPaths {
		if _, ok := resolve(t, p.Path, dep); !ok {
			t.Errorf("deployment feedback %s (%s) did not resolve", p.Name, p.Path)
		}
	}
	// The Progressing reason is the one of the Progressing condition, not of the first.
	for _, p := range deploymentFeedbackConfig(&apps.Deployment{}).FeedbackRules[0].JsonPaths {
		if p.Name != feedbackProgressing {
			continue
		}
		if got, _ := resolve(t, p.Path, dep); got != "ProgressDeadlineExceeded" {
			t.Errorf("%s = %v, want ProgressDeadlineExceeded", p.Name, got)
		}
	}
}

// A herd whose own group is not Steady (its first template is broken) must still
// receive a template fix; only a moving dependency or a switchover holds.
func TestRolloutHoldNeverOnOwnGroup(t *testing.T) {
	cs := distributedHerd()
	own := &petsetapi.FailoverGroup{}
	own.Status.Phase = petsetapi.FailoverGroupPhaseWaitingForMembers

	steadyDep := Ordering{Group: own, DepGroups: []DepGroup{{Name: "pg", Found: true, Phase: petsetapi.FailoverGroupPhaseSteady}}}
	if r := rolloutHoldReason(cs, steadyDep); r != "" {
		t.Fatalf("own group WaitingForMembers held the rollout: %q", r)
	}
	moving := Ordering{Group: own, DepGroups: []DepGroup{{Name: "pg", Found: true, Phase: petsetapi.FailoverGroupPhaseWaitingForMembers}}}
	if r := rolloutHoldReason(cs, moving); r != "DependencyMoving" {
		t.Fatalf("a moving dependency must hold, got %q", r)
	}
	cs.Annotations = map[string]string{api.AnnSwitchoverTo: "spoke-2"}
	if r := rolloutHoldReason(cs, steadyDep); r != "SwitchoverInProgress" {
		t.Fatalf("a switchover must hold, got %q", r)
	}
}

// Two herds in one group must report with different field managers.
func TestMemberFieldManagerPerHerd(t *testing.T) {
	a, b := distributedHerd(), distributedHerd()
	b.Name = a.Name + "-2"
	if memberFieldManager(a) == memberFieldManager(b) {
		t.Fatalf("two herds share field manager %q", memberFieldManager(a))
	}
	long := distributedHerd()
	long.Namespace = strings.Repeat("n", 63)
	long.Name = strings.Repeat("x", 200)
	if m := memberFieldManager(long); len(m) > 128 {
		t.Fatalf("field manager is %d bytes, over the 128 limit", len(m))
	}
}

// The site's rollout state comes from the spoke's Deployment, not from what the
// hub wrote into the ManifestWork.
func TestRolloutSiteReadsTheSpoke(t *testing.T) {
	s := rolloutSite{ClusterName: "a", TargetRevision: "new", Desired: 2, Updated: 2, Available: 2}
	if siteConverged(s, 1) {
		t.Fatal("a site with an unknown spoke revision read as converged")
	}
	s.CurrentRevision = "new"
	if !siteConverged(s, 1) {
		t.Fatal("a site on the target revision with all replicas updated read as not converged")
	}

	// Seen on the lab: one replica, maxUnavailable 1, a new pod that cannot pull
	// its image. The Deployment reports updated=1 available=1 (the old pod) and
	// replicas=2. That is not a finished rollout.
	stuck := rolloutSite{ClusterName: "a", TargetRevision: "new", CurrentRevision: "new", Desired: 1, Updated: 1, Available: 1, Replicas: 2}
	if siteConverged(stuck, 1) {
		t.Fatal("a site whose new pod is not available (old pod still serving) read as converged")
	}
	// The old pod already gone and the new one not available: still not done.
	if siteConverged(rolloutSite{ClusterName: "a", TargetRevision: "new", CurrentRevision: "new", Desired: 1, Updated: 1, Available: 0, Replicas: 1}, 1) {
		t.Fatal("a site with no available pod read as converged")
	}
}

func TestTrafficObjectsAreValid(t *testing.T) {
	cs := trafficHerd()
	cs.Spec.Traffic.Ports = []core.ServicePort{{Name: "http", Port: 8080}}

	hr := renderHTTPRoute(cs)
	if got := hr.Spec.Rules[0].BackendRefs[0].Port; got == nil || *got != 8080 {
		t.Fatalf("HTTPRoute backend port = %v, want the Service port 8080", got)
	}

	// Without a route the Gslb embeds the ingress rules k8gb builds its Ingress from
	// (with a route it points at the route instead, see traffic_test.go).
	cs.Spec.Traffic.HTTPRoute = nil
	g := renderGslb(cs, api.CattleModeActivePassive, "spoke-1")
	rules, found, err := unstructured.NestedSlice(g.Object, "spec", "ingress", "rules")
	if err != nil || !found || len(rules) != 1 {
		t.Fatalf("Gslb spec.ingress.rules must be a list of one rule: %v %v %v", rules, found, err)
	}
	paths, _, _ := unstructured.NestedSlice(rules[0].(map[string]any), "http", "paths")
	if len(paths) != 1 {
		t.Fatalf("Gslb rule has no backend path: %v", rules[0])
	}
	n, _, _ := unstructured.NestedInt64(paths[0].(map[string]any), "backend", "service", "port", "number")
	if n != 8080 {
		t.Fatalf("Gslb backend port = %d, want 8080", n)
	}

	mw, err := buildTrafficManifestWork(cs, "spoke-1", nil)
	if err != nil || mw.Name != trafficWorkName(cs) || mw.Name == manifestWorkName(cs) {
		t.Fatalf("traffic objects must go to their own ManifestWork, got %v %v", mw, err)
	}
}
