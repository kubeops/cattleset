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
	"reflect"
	"strings"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	apiworkv1 "open-cluster-management.io/api/work/v1"
)

func TestRolloutFailedSites(t *testing.T) {
	stuck := rolloutSite{
		ClusterName: "b", Desired: 2, Updated: 2, Replicas: 3, Available: 1,
		TargetRevision: "r2", CurrentRevision: "r2", ProgressReason: reasonProgressDeadlineExceeded,
	}
	cases := []struct {
		name  string
		sites []rolloutSite
		want  []string
	}{
		{"stuck on the target revision", []rolloutSite{stuck}, []string{"b"}},
		{"failure of an older generation is not this rollout's", []rolloutSite{func() rolloutSite { s := stuck; s.CurrentRevision = "r1"; return s }()}, nil},
		{"converged site is never failed", []rolloutSite{func() rolloutSite { s := stuck; s.Replicas, s.Available = 2, 2; return s }()}, nil},
		{"other reasons are not failures", []rolloutSite{func() rolloutSite { s := stuck; s.ProgressReason = "ReplicaSetUpdated"; return s }()}, nil},
		{"sorted", []rolloutSite{func() rolloutSite { s := stuck; s.ClusterName = "z"; return s }(), stuck}, []string{"b", "z"}},
	}
	for _, c := range cases {
		if got := rolloutFailedSites(c.sites, 1); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// spokeDeployment adds what the spoke's Deployment reports about a rollout to a
// site's ManifestWork feedback: its generation, revision, pod counts and the
// reason of its Progressing condition.
func (h *harness) spokeDeployment(cluster, revision, progressing string, updated, replicas, available int32) {
	h.t.Helper()
	mw := h.mw(cluster, manifestWorkName(h.cs()))
	i := func(n string, v int64) apiworkv1.FeedbackValue {
		return apiworkv1.FeedbackValue{Name: n, Value: apiworkv1.FieldValue{Type: apiworkv1.Integer, Integer: ptr.To(v)}}
	}
	s := func(n, v string) apiworkv1.FeedbackValue {
		return apiworkv1.FeedbackValue{Name: n, Value: apiworkv1.FieldValue{Type: apiworkv1.String, String: ptr.To(v)}}
	}
	vals := []apiworkv1.FeedbackValue{
		i(feedbackUpdated, int64(updated)), i(feedbackReplicas, int64(replicas)), i(feedbackAvailable, int64(available)), i(feedbackReady, int64(available)),
		i(feedbackGeneration, 2), i(feedbackObservedGeneration, 2), s(feedbackSpokeRevision, revision),
	}
	if progressing != "" {
		vals = append(vals, s(feedbackProgressing, progressing))
	}
	cur := mw.Status.ResourceStatus.Manifests[0].StatusFeedbacks.Values
	for _, v := range cur {
		switch v.Name {
		case feedbackAdmission, feedbackHeartbeat, feedbackUID, feedbackSpecReplicas, feedbackReplicasClaim:
			vals = append(vals, v)
		}
	}
	mw.Status.ResourceStatus.Manifests[0].StatusFeedbacks.Values = vals
	if err := h.c.Status().Update(context.Background(), mw); err != nil {
		h.t.Fatal(err)
	}
}

// A standby that cannot take the new template (a bad image) is reported as failed
// once its Deployment passes progressDeadlineSeconds, like kubectl rollout status,
// and the serving site never gets the template.
func TestReconcileReportsAFailedRollout(t *testing.T) {
	h := steady(t)
	h.siteUp("spoke-1", siteState{available: 6, admission: gate.ReasonAdmitted, beat: h.now.Add(-5 * time.Second)})
	h.siteUp("spoke-2", siteState{available: 3, admission: gate.ReasonNotActiveHere, beat: h.now.Add(-5 * time.Second)})
	h.reconcile()

	cs := h.cs()
	cs.Spec.Template.Spec.Containers[0].Image = "harbor.local/orders/api:bad"
	cs.Generation++
	if err := h.c.Update(context.Background(), cs); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	target := siteRevision(h.cs(), "spoke-2")
	desired := h.desired("spoke-2")

	// The standby took the revision, its new pods never became available.
	h.spokeDeployment("spoke-2", target, "ReplicaSetUpdated", desired, desired+1, 1)
	h.reconcile()
	if c := h.cond(api.ConditionProgressing); c == nil || c.Reason != "RollingOut" {
		t.Fatalf("before the deadline Progressing = %+v, want RollingOut", c)
	}

	h.spokeDeployment("spoke-2", target, reasonProgressDeadlineExceeded, desired, desired+1, 1)
	h.reconcile()
	c := h.cond(api.ConditionProgressing)
	if c == nil || c.Status != "False" || c.Reason != reasonProgressDeadlineExceeded || !strings.Contains(c.Message, "spoke-2") {
		t.Fatalf("Progressing = %+v, want False/ProgressDeadlineExceeded naming spoke-2", c)
	}
	if img := siteImage(t, h, "spoke-1"); img != "harbor.local/orders/api:1" {
		t.Errorf("the serving site spoke-1 got the failed template (%s)", img)
	}
}

func TestRenderPDBFollowsTheBudget(t *testing.T) {
	site := SiteDesired{ClusterName: "spoke-1", Replicas: 3}
	pct := intstr.FromString("50%")
	two := intstr.FromInt32(2)

	cs := distributedHerd()
	if p := renderPDB(cs, site); p == nil || p.Spec.MaxUnavailable == nil || p.Spec.MaxUnavailable.IntVal != 1 || p.Spec.MinAvailable != nil {
		t.Fatalf("default budget = %+v, want maxUnavailable 1", p)
	}

	cs.Spec.Strategy.RollingUpdate = &apps.RollingUpdateDeployment{MaxUnavailable: &two}
	if p := renderPDB(cs, site); p.Spec.MaxUnavailable.IntVal != 2 {
		t.Fatalf("strategy maxUnavailable not used: %+v", p.Spec)
	}

	// maxSurge-only rollouts set maxUnavailable to 0; a budget of 0 would block every drain.
	zero, zeroPct := intstr.FromInt32(0), intstr.FromString("0%")
	for _, z := range []intstr.IntOrString{zero, zeroPct} {
		cs.Spec.Strategy.RollingUpdate = &apps.RollingUpdateDeployment{MaxUnavailable: &z}
		if p := renderPDB(cs, site); p.Spec.MaxUnavailable == nil || p.Spec.MaxUnavailable.IntVal != 1 {
			t.Fatalf("strategy maxUnavailable %s produced a budget of %+v, want 1", z.String(), p.Spec.MaxUnavailable)
		}
	}
	cs.Spec.Strategy.RollingUpdate = &apps.RollingUpdateDeployment{MaxUnavailable: &two}

	cs.Spec.DisruptionBudget = &api.CattleDisruptionBudget{MinAvailable: &pct}
	p := renderPDB(cs, site)
	if p.Spec.MinAvailable == nil || p.Spec.MinAvailable.StrVal != "50%" || p.Spec.MaxUnavailable != nil {
		t.Fatalf("minAvailable budget = %+v", p.Spec)
	}

	cs.Spec.DisruptionBudget = &api.CattleDisruptionBudget{Disabled: true}
	if p := renderPDB(cs, site); p != nil {
		t.Fatalf("a disabled budget still rendered a PodDisruptionBudget")
	}

	cs.Spec.DisruptionBudget = nil
	if p := renderPDB(cs, SiteDesired{ClusterName: "spoke-2"}); p != nil {
		t.Fatalf("a site with no replicas got a PodDisruptionBudget")
	}
}

func TestRenderServiceTemplate(t *testing.T) {
	cs := trafficHerd()
	lbc := "internal-lb"
	cs.Spec.Traffic.Service = &api.CattleService{
		Type:                  core.ServiceTypeLoadBalancer,
		Annotations:           map[string]string{"service.beta.kubernetes.io/aws-load-balancer-type": "nlb"},
		Labels:                map[string]string{"team": "orders", api.CattleSetNameLabel: "spoofed"},
		SessionAffinity:       core.ServiceAffinityClientIP,
		ExternalTrafficPolicy: core.ServiceExternalTrafficPolicyLocal,
		LoadBalancerClass:     &lbc,
	}
	closed := gate.GateSpec{Mode: gate.GateModeTiers}
	svc, err := renderService(cs, &closed)
	if err != nil {
		t.Fatal(err)
	}
	if svc.Spec.Type != core.ServiceTypeLoadBalancer || svc.Spec.SessionAffinity != core.ServiceAffinityClientIP ||
		svc.Spec.ExternalTrafficPolicy != core.ServiceExternalTrafficPolicyLocal || *svc.Spec.LoadBalancerClass != lbc {
		t.Fatalf("service spec not applied: %+v", svc.Spec)
	}
	if svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-type"] != "nlb" {
		t.Errorf("user annotation lost: %v", svc.Annotations)
	}
	if _, ok := svc.Annotations[api.GateAnnotation]; !ok {
		t.Errorf("the gate annotation was dropped by the template: %v", svc.Annotations)
	}
	if svc.Labels["team"] != "orders" || svc.Labels[api.CattleSetNameLabel] != cs.Name {
		t.Errorf("labels = %v: user label missing or the controller's label overridden", svc.Labels)
	}
	if _, ok := svc.Spec.Selector[api.AdmittedSelectorKey]; !ok {
		t.Errorf("the closed selector term was dropped: %v", svc.Spec.Selector)
	}

	cs.Spec.Traffic.Service = nil
	plain, _ := renderService(cs, nil)
	if plain.Spec.Type != "" || plain.Spec.SessionAffinity != "" {
		t.Errorf("an unset template must render a plain Service: %+v", plain.Spec)
	}
}
