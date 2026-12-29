//go:build ocm

/*
Copyright AppsCode Inc. and Contributors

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
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	apps "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	apiworkv1 "open-cluster-management.io/api/work/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// These tests run the real reconciler against a real hub API server, with a real
// OCM work agent on managed cluster spoke-1 (the same kind cluster, see
// ocm_replicas_e2e_test.go for the setup), plus the CRDs of CattleSet and of
// petset's PlacementPolicy and FailoverGroup:
//
//	kubectl apply --server-side -f crds/apps.k8s.appscode.com_cattlesets.yaml \
//	  -f vendor/kubeops.dev/petset/crds/apps.k8s.appscode.com_placementpolicies.yaml \
//	  -f vendor/kubeops.dev/petset/crds/apps.k8s.appscode.com_failovergroups.yaml
//	KUBECONFIG=<it> go test -tags ocm ./pkg/controller/cattleset -run OCMController -v
//
// spoke-1 is real. spoke-2 has no work agent: the test plays it (the ManifestWork
// status the agent would write, and the gate agent's admission), and the Leases are
// the test's. The herd's Deployment on spoke-1 and its CattleSet share the cluster,
// so the namespaces are per test.

const e2eOtherSite = "spoke-2"

type e2eHub struct {
	t     *testing.T
	c     client.Client
	r     *Reconciler
	coord *fakeCoord
	name  string
	ns    string
	group string
	// serving is the site that holds the herd's Lease: spoke-2 unless a test moves it.
	serving string
	// bornAt is the start of the test, so a Lease never reads as expired.
	mu sync.Mutex
}

func newE2EReconciler(c client.Client, coord Coordination) *Reconciler {
	return &Reconciler{Client: c, Reader: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(1000), Coord: coord}
}

// newE2EHub creates the herd: an ActivePassive CattleSet over spoke-1 (real) and
// spoke-2 (played), serving on spoke-2.
func newE2EHub(t *testing.T, name string, mutate func(*api.CattleSet)) *e2eHub {
	t.Helper()
	ocmClient(t) // skips without a cluster
	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	scheme := harnessScheme(t) // CattleSet, petset, the work API, apps and core
	for _, add := range []func(*runtime.Scheme) error{autoscalingv2.AddToScheme, discoveryv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	e := &e2eHub{t: t, c: c, name: name, ns: "e2e-" + name, group: name + "-app", serving: e2eOtherSite, coord: &fakeCoord{leases: map[string]LeaseObservation{}}}
	e.r = newE2EReconciler(c, e.coord)
	ctx := context.Background()

	for _, ns := range []string{e.ns, e2eOtherSite} {
		o := &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		if err := c.Create(ctx, o); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
	}
	pp := &petsetapi.PlacementPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-geo"},
		Spec: petsetapi.PlacementPolicySpec{ClusterSpreadConstraint: &petsetapi.ClusterSpreadConstraint{
			DistributionRules: []petsetapi.DistributionRule{
				{ClusterName: ocmCluster, Role: petsetapi.DCRoleMember, ReplicaIndices: []int32{}},
				{ClusterName: e2eOtherSite, Role: petsetapi.DCRoleMember, ReplicaIndices: []int32{}},
			},
			FailoverPolicy: &petsetapi.FailoverPolicy{FailoverGroupRef: &core.LocalObjectReference{Name: e.group}},
		}},
	}
	fg := &petsetapi.FailoverGroup{ObjectMeta: metav1.ObjectMeta{Name: e.group}}
	cs := &api.CattleSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.ns},
		Spec: api.CattleSetSpec{
			Distributed: true,
			Replicas:    ptr.To[int32](4),
			Selector:    &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: core.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: core.PodSpec{
					TerminationGracePeriodSeconds: ptr.To[int64](0),
					Containers:                    []core.Container{{Name: "c", Image: "registry.k8s.io/pause:3.10", Env: []core.EnvVar{{Name: "REV", Value: "1"}}}},
				},
			},
			ProgressDeadlineSeconds: ptr.To[int32](30),
			PodPlacementPolicy:      &core.LocalObjectReference{Name: pp.Name},
			Topology:                &api.CattleTopology{Mode: api.CattleModeActivePassive, StandbyReplicas: ptr.To[int32](0), StandbyCanary: true},
			RolloutOrder:            api.CattleRolloutStandbyFirst,
			Traffic:                 &api.CattleTraffic{ServiceName: name, Ports: []core.ServicePort{{Name: "http", Port: 80}}},
		},
	}
	if mutate != nil {
		mutate(cs)
	}
	for _, o := range []client.Object{pp, fg, cs} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	fg.Status = petsetapi.FailoverGroupStatus{ActiveDC: e2eOtherSite, Phase: petsetapi.FailoverGroupPhaseSteady}
	if err := c.Status().Update(ctx, fg); err != nil {
		t.Fatal(err)
	}
	// No adoption: the Deployment on spoke-1 is the work agent's, not a local one.
	got := e.cs()
	got.Status.Conditions = []metav1.Condition{{Type: api.ConditionAdoptionComplete, Status: metav1.ConditionTrue, Reason: "Test", LastTransitionTime: metav1.Now()}}
	if err := c.Status().Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	e.holdLease(e2eOtherSite)
	t.Cleanup(e.cleanup)
	return e
}

func (e *e2eHub) holdLease(site string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.serving = site
	exp := time.Now().Add(24 * time.Hour)
	e.coord.leases["primary-dc-"+e.group] = LeaseObservation{Found: true, Fresh: true, Holder: site, Expires: exp}
	for _, dc := range []string{ocmCluster, e2eOtherSite} {
		e.coord.leases[healthLeaseName(dc)] = LeaseObservation{Found: true, Fresh: true, Holder: dc, Expires: exp}
	}
	fg := &petsetapi.FailoverGroup{}
	if err := e.c.Get(context.Background(), types.NamespacedName{Name: e.group}, fg); err == nil {
		fg.Status.ActiveDC = site
		_ = e.c.Status().Update(context.Background(), fg)
	}
}

func (e *e2eHub) cleanup() {
	ctx := context.Background()
	cs := e.cs()
	if cs != nil {
		_ = e.c.Delete(ctx, cs)
		for i := 0; i < 20; i++ {
			if _, err := e.r.Reconcile(ctx, reqOf(e.ns, e.name)); err != nil {
				break
			}
			if e.cs() == nil {
				break
			}
			time.Sleep(time.Second)
		}
	}
	for _, site := range []string{ocmCluster, e2eOtherSite} {
		_ = e.c.Delete(ctx, &apiworkv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Namespace: site, Name: "cattleset-" + e.ns + "-" + e.name}})
		_ = e.c.Delete(ctx, &apiworkv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Namespace: site, Name: "cattleset-" + e.ns + "-" + e.name + "-traffic"}})
	}
	_ = e.c.Delete(ctx, &petsetapi.PlacementPolicy{ObjectMeta: metav1.ObjectMeta{Name: e.name + "-geo"}})
	_ = e.c.Delete(ctx, &petsetapi.FailoverGroup{ObjectMeta: metav1.ObjectMeta{Name: e.group}})
	_ = e.c.Delete(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: e.ns}})
}

func (e *e2eHub) cs() *api.CattleSet {
	cs := &api.CattleSet{}
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: e.ns, Name: e.name}, cs); err != nil {
		return nil
	}
	return cs
}

// update changes the CattleSet spec, as a user would.
func (e *e2eHub) update(mutate func(*api.CattleSet)) {
	e.t.Helper()
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		cs := e.cs()
		mutate(cs)
		err := e.c.Update(ctx, cs)
		if err == nil {
			return
		}
		if !apierrors.IsConflict(err) {
			e.t.Fatal(err)
		}
	}
	e.t.Fatal("could not update the CattleSet")
}

func (e *e2eHub) rev(v string) {
	e.update(func(cs *api.CattleSet) {
		cs.Spec.Template.Spec.Containers[0].Env = []core.EnvVar{{Name: "REV", Value: v}}
	})
}

func (e *e2eHub) image(img string) {
	e.update(func(cs *api.CattleSet) { cs.Spec.Template.Spec.Containers[0].Image = img })
}

func (e *e2eHub) restartController() {
	e.r = newE2EReconciler(e.c, e.coord)
}

func (e *e2eHub) work(site string) *apiworkv1.ManifestWork {
	mw := &apiworkv1.ManifestWork{}
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: site, Name: "cattleset-" + e.ns + "-" + e.name}, mw); err != nil {
		return nil
	}
	return mw
}

func (e *e2eHub) hubReplicas(site string) int32 {
	mw := e.work(site)
	if mw == nil {
		return -1
	}
	dep, _ := deploymentFromManifestWork(mw)
	return *dep.Spec.Replicas
}

func (e *e2eHub) hubRevision(site string) string {
	mw := e.work(site)
	if mw == nil {
		return ""
	}
	dep, _ := deploymentFromManifestWork(mw)
	return dep.Labels[api.RevisionLabel]
}

func (e *e2eHub) spokeDeployment() *apps.Deployment {
	d := &apps.Deployment{}
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: e.ns, Name: e.name}, d); err != nil {
		return nil
	}
	return d
}

// pass is one reconcile of the controller and one report of the played spoke.
func (e *e2eHub) pass() {
	e.t.Helper()
	if _, err := e.r.Reconcile(context.Background(), reqOf(e.ns, e.name)); err != nil && !apierrors.IsConflict(err) {
		e.t.Fatalf("Reconcile: %v", err)
	}
	e.playSpoke2()
}

func reqOf(ns, name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
}

// playSpoke2 writes the status the work agent and the gate agent of spoke-2 would:
// it runs whatever its ManifestWork says at once, and admits when it holds the Lease.
func (e *e2eHub) playSpoke2() {
	mw := e.work(e2eOtherSite)
	if mw == nil {
		return
	}
	dep, ok := deploymentFromManifestWork(mw)
	if !ok {
		return
	}
	n := int64(*dep.Spec.Replicas)
	i := func(name string, v int64) apiworkv1.FeedbackValue {
		return apiworkv1.FeedbackValue{Name: name, Value: apiworkv1.FieldValue{Type: apiworkv1.Integer, Integer: ptr.To(v)}}
	}
	s := func(name, v string) apiworkv1.FeedbackValue {
		return apiworkv1.FeedbackValue{Name: name, Value: apiworkv1.FieldValue{Type: apiworkv1.String, String: ptr.To(v)}}
	}
	vals := []apiworkv1.FeedbackValue{
		i(feedbackReady, n), i(feedbackUpdated, n), i(feedbackAvailable, n), i(feedbackReplicas, n),
		i(feedbackGeneration, 1), i(feedbackObservedGeneration, 1), i(feedbackSpecReplicas, n),
		s(feedbackSpokeRevision, dep.Labels[api.RevisionLabel]), s(feedbackUID, "played-"+e.name),
		s(feedbackProgressing, "NewReplicaSetAvailable"),
	}
	if usesClaimManager(mw) {
		vals = append(vals, s(feedbackReplicasClaim, "Apply"))
	}
	e.mu.Lock()
	admitted := e.serving == e2eOtherSite
	e.mu.Unlock()
	reason := gate.ReasonNotActiveHere
	if admitted {
		reason = gate.ReasonAdmitted
	}
	vals = append(vals, s(feedbackAdmission, reason), s(feedbackHeartbeat, time.Now().UTC().Format(time.RFC3339)))
	now := metav1.Now()
	mw.Status.Conditions = []metav1.Condition{
		{Type: apiworkv1.WorkApplied, Status: metav1.ConditionTrue, Reason: "Applied", LastTransitionTime: now},
		{Type: apiworkv1.WorkAvailable, Status: metav1.ConditionTrue, Reason: "Available", LastTransitionTime: now},
	}
	mw.Status.ResourceStatus.Manifests = []apiworkv1.ManifestCondition{{
		ResourceMeta:    apiworkv1.ManifestResourceMeta{Ordinal: 0, Group: "apps", Resource: "deployments", Name: e.name, Namespace: e.ns},
		StatusFeedbacks: apiworkv1.StatusFeedbackResult{Values: vals},
		Conditions:      []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "Applied", LastTransitionTime: now}},
	}}
	if err := e.c.Status().Update(context.Background(), mw); err != nil && !apierrors.IsConflict(err) {
		e.t.Fatal(err)
	}
}

// until runs passes until cond holds.
func (e *e2eHub) until(what string, timeout time.Duration, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		e.pass()
		if cond() {
			e.t.Logf("%s", what)
			return
		}
		time.Sleep(2 * time.Second)
	}
	e.t.Fatalf("timed out waiting for: %s\n%s", what, e.dump())
}

// holds runs passes for d and fails the moment cond is false.
func (e *e2eHub) holds(what string, d time.Duration, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		e.pass()
		if !cond() {
			e.t.Fatalf("%s no longer holds\n%s", what, e.dump())
		}
		time.Sleep(2 * time.Second)
	}
}

func (e *e2eHub) dump() string {
	var b strings.Builder
	if cs := e.cs(); cs != nil {
		for _, s := range cs.Status.Sites {
			fmt.Fprintf(&b, "site %s desired=%d ready=%d updated=%d rev=%s proven=%s admitted=%v\n", s.ClusterName, s.Desired, s.Ready, s.Updated, s.Revision, s.ProvenRevision, s.Admitted)
		}
		for _, c := range cs.Status.Conditions {
			if c.Type == api.ConditionProgressing || c.Type == api.ConditionSitesHealthy {
				fmt.Fprintf(&b, "cond %s=%s %s: %s\n", c.Type, c.Status, c.Reason, c.Message)
			}
		}
	}
	for _, site := range []string{ocmCluster, e2eOtherSite} {
		fmt.Fprintf(&b, "hub %s: replicas=%d rev=%s\n", site, e.hubReplicas(site), e.hubRevision(site))
	}
	if d := e.spokeDeployment(); d != nil {
		fmt.Fprintf(&b, "spoke Deployment: replicas=%d rev=%s status=%+v\n", *d.Spec.Replicas, d.Labels[api.RevisionLabel], d.Status)
	}
	return b.String()
}

// replicasWatch records every spec.replicas value the spoke Deployment takes, so a
// dip that the autoscaler repairs in seconds is still seen.
type replicasWatch struct {
	mu   sync.Mutex
	seen []int32
	stop context.CancelFunc
}

func (e *e2eHub) watchReplicas() *replicasWatch {
	ctx, cancel := context.WithCancel(context.Background())
	w := &replicasWatch{stop: cancel}
	go func() {
		wc, ok := e.c.(client.WithWatch)
		if !ok {
			return
		}
		list := &apps.DeploymentList{}
		wi, err := wc.Watch(ctx, list, client.InNamespace(e.ns))
		if err != nil {
			return
		}
		defer wi.Stop()
		for ev := range wi.ResultChan() {
			if d, ok := ev.Object.(*apps.Deployment); ok && d.Name == e.name && d.Spec.Replicas != nil {
				w.mu.Lock()
				if n := len(w.seen); n == 0 || w.seen[n-1] != *d.Spec.Replicas {
					w.seen = append(w.seen, *d.Spec.Replicas)
				}
				w.mu.Unlock()
			}
		}
	}()
	e.t.Cleanup(cancel)
	return w
}

func (w *replicasWatch) min() int32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := int32(1 << 30)
	for _, v := range w.seen {
		if v < m {
			m = v
		}
	}
	return m
}

func (w *replicasWatch) values() []int32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]int32(nil), w.seen...)
}

func (w *replicasWatch) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = nil
}

// managedBy lists the managedFields entries of the spoke Deployment that own spec.replicas.
func (e *e2eHub) replicasOwners() []string {
	d := e.spokeDeployment()
	if d == nil {
		return nil
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(apps.SchemeGroupVersion.WithKind("Deployment"))
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: e.ns, Name: e.name}, u); err != nil {
		return nil
	}
	var out []string
	for _, mf := range u.GetManagedFields() {
		if mf.FieldsV1 == nil {
			continue
		}
		if strings.Contains(string(mf.FieldsV1.Raw), `"f:replicas":{}`) && strings.Contains(string(mf.FieldsV1.Raw), `"f:spec"`) {
			out = append(out, fmt.Sprintf("%s/%s/%s", mf.Manager, mf.Operation, mf.Subresource))
		}
	}
	return out
}

func (e *e2eHub) claimEntryFields() string {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(apps.SchemeGroupVersion.WithKind("Deployment"))
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: e.ns, Name: e.name}, u); err != nil {
		return ""
	}
	for _, mf := range u.GetManagedFields() {
		if mf.Manager == api.ReplicasClaimManager && mf.FieldsV1 != nil {
			return string(mf.FieldsV1.Raw)
		}
	}
	return ""
}

func (e *e2eHub) status(site string) (api.CattleSiteStatus, bool) {
	if cs := e.cs(); cs != nil {
		for _, s := range cs.Status.Sites {
			if s.ClusterName == site {
				return s, true
			}
		}
	}
	return api.CattleSiteStatus{}, false
}

func (e *e2eHub) progressing() *metav1.Condition {
	if cs := e.cs(); cs != nil {
		for _, c := range cs.Status.Conditions {
			if c.Type == api.ConditionProgressing {
				c := c
				return &c
			}
		}
	}
	return nil
}

// serviceEndpoints is how many endpoints the spoke Service has in its EndpointSlices.
func (e *e2eHub) serviceEndpoints() int {
	list := &discoveryv1.EndpointSliceList{}
	if err := e.c.List(context.Background(), list, client.InNamespace(e.ns), client.MatchingLabels{discoveryv1.LabelServiceName: e.name}); err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, sl := range list.Items {
		n += len(sl.Endpoints)
	}
	return n
}

func (e *e2eHub) spokeService() *core.Service {
	s := &core.Service{}
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: e.ns, Name: e.name}, s); err != nil {
		return nil
	}
	return s
}

// ---------------------------------------------------------------------------
// The standby canary, on a real work agent.

// settleOnSpoke2 brings the herd to its steady state: spoke-2 serves 4, spoke-1 is a
// pilot light at 0, both on revision 1.
func (e *e2eHub) settle() {
	e.t.Helper()
	e.until("the standby's Deployment exists on the spoke at 0 replicas", 3*time.Minute, func() bool {
		d := e.spokeDeployment()
		return d != nil && *d.Spec.Replicas == 0 && d.Labels[api.RevisionLabel] == siteRevision(e.cs(), ocmCluster)
	})
	e.until("the herd is converged on the first revision", 3*time.Minute, func() bool {
		c := e.progressing()
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == "Converged"
	})
}

func TestOCMControllerCanaryProvesTheTemplateInTheStandby(t *testing.T) {
	e := newE2EHub(t, "canary", nil)
	e.settle()
	first := siteRevision(e.cs(), ocmCluster)

	// A new template. The standby runs one replica of it; spoke-2 keeps the old one.
	e.rev("2")
	second := siteRevision(e.cs(), ocmCluster)
	e.until("spoke-1 runs the canary: one replica, the new revision", 90*time.Second, func() bool {
		d := e.spokeDeployment()
		return d != nil && *d.Spec.Replicas == 1 && d.Labels[api.RevisionLabel] == second
	})
	if got := e.hubRevision(e2eOtherSite); got != first {
		t.Fatalf("the serving site was given revision %s before the canary was proven (it had %s)", got, first)
	}
	e.until("the canary pod is available on the spoke", 2*time.Minute, func() bool {
		d := e.spokeDeployment()
		return d != nil && d.Status.AvailableReplicas == 1 && d.Status.UpdatedReplicas == 1
	})
	e.t.Logf("the canary's Service: %v", e.spokeService() != nil)
	if svc := e.spokeService(); svc != nil {
		spec := gate.ParseSpec(svc.Annotations[api.GateAnnotation], true)
		if spec.Mode != gate.GateModeClosed {
			t.Fatalf("the canary's Service gate is %q, want Closed", spec.Mode)
		}
		// With no gate agent on the kind cluster the Service keeps the selector it
		// was created with (the work agent leaves it to the agent), which selects
		// nothing: the canary pod has no endpoint.
		if n := e.serviceEndpoints(); n != 0 {
			t.Fatalf("the canary's Service has %d endpoints", n)
		}
	}

	// Proven: the serving site takes the template and the standby goes back to zero.
	e.until("the standby proof is recorded and spoke-2 has the new revision", 3*time.Minute, func() bool {
		s, _ := e.status(ocmCluster)
		return s.ProvenRevision == second && e.hubRevision(e2eOtherSite) == second
	})
	e.until("spoke-1 is back at 0 replicas on the new revision", 3*time.Minute, func() bool {
		d := e.spokeDeployment()
		return d != nil && *d.Spec.Replicas == 0 && d.Labels[api.RevisionLabel] == second
	})
	e.until("the herd converged", 2*time.Minute, func() bool {
		c := e.progressing()
		return c != nil && c.Reason == "Converged"
	})
	if svc := e.spokeService(); svc != nil {
		if spec := gate.ParseSpec(svc.Annotations[api.GateAnnotation], true); spec.Mode == gate.GateModeClosed {
			t.Fatalf("the standby's Service gate stayed Closed after the canary")
		}
	}
}

func TestOCMControllerCanaryStopsAtTheStandbyOnABadImage(t *testing.T) {
	e := newE2EHub(t, "badimg", nil)
	e.settle()
	first := siteRevision(e.cs(), ocmCluster)

	e.image("registry.invalid/nope:1")
	bad := siteRevision(e.cs(), ocmCluster)
	e.until("the bad canary reaches the standby", 90*time.Second, func() bool {
		d := e.spokeDeployment()
		return d != nil && *d.Spec.Replicas == 1 && d.Labels[api.RevisionLabel] == bad
	})
	e.until("Progressing reports ProgressDeadlineExceeded for the standby", 4*time.Minute, func() bool {
		c := e.progressing()
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == reasonProgressDeadlineExceeded && strings.Contains(c.Message, ocmCluster)
	})
	// A restart changes nothing: the serving site never gets the bad template.
	e.restartController()
	e.holds("the serving site still has the first revision", 20*time.Second, func() bool {
		return e.hubRevision(e2eOtherSite) == first && e.hubReplicas(ocmCluster) == 1
	})

	// The fix recovers the herd.
	e.image("registry.k8s.io/pause:3.10")
	e.rev("fixed")
	fixed := siteRevision(e.cs(), ocmCluster)
	e.until("the canary of the fixed template is available", 3*time.Minute, func() bool {
		d := e.spokeDeployment()
		return d != nil && d.Labels[api.RevisionLabel] == fixed && d.Status.AvailableReplicas == 1 && d.Status.UpdatedReplicas == 1
	})
	e.until("the serving site has the fixed template and the standby is at 0", 4*time.Minute, func() bool {
		d := e.spokeDeployment()
		return e.hubRevision(e2eOtherSite) == fixed && d != nil && *d.Spec.Replicas == 0 && d.Labels[api.RevisionLabel] == fixed
	})
	e.until("Progressing recovers", 2*time.Minute, func() bool {
		c := e.progressing()
		return c != nil && c.Reason == "Converged"
	})
}

func TestOCMControllerFailoverDuringTheCanaryIsNotHeld(t *testing.T) {
	e := newE2EHub(t, "failover", func(cs *api.CattleSet) {
		cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 8}
		cs.Spec.Replicas = ptr.To[int32](3)
	})
	e.settle()

	e.rev("2")
	second := siteRevision(e.cs(), ocmCluster)
	e.until("the canary runs", 90*time.Second, func() bool {
		d := e.spokeDeployment()
		return d != nil && *d.Spec.Replicas == 1 && d.Labels[api.RevisionLabel] == second
	})
	e.until("the canary pod is up", 2*time.Minute, func() bool {
		d := e.spokeDeployment()
		return d != nil && d.Status.AvailableReplicas == 1 && d.Status.UpdatedReplicas == 1
	})
	// The serving DC is lost: spoke-1 holds the Lease now. Capacity is not held.
	e.holdLease(ocmCluster)
	e.until("spoke-1 scales to its share (3) through the HPA floor", 3*time.Minute, func() bool {
		d := e.spokeDeployment()
		return d != nil && d.Status.AvailableReplicas >= 3 && *d.Spec.Replicas >= 3
	})
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: e.ns, Name: e.name}, hpa); err != nil {
		t.Fatalf("the promoted site has no HPA: %v", err)
	}
	if hpa.Spec.MinReplicas == nil || *hpa.Spec.MinReplicas != 3 {
		t.Fatalf("HPA floor = %v, want 3", hpa.Spec.MinReplicas)
	}
	if svc := e.spokeService(); svc != nil {
		if spec := gate.ParseSpec(svc.Annotations[api.GateAnnotation], true); spec.Mode == gate.GateModeClosed {
			t.Fatalf("the new serving site's Service gate is still Closed")
		}
	}
}

// ---------------------------------------------------------------------------
// The replicas ownership move, on a real work agent.

// masterManifestWork is the ManifestWork the previous controller (master) rendered
// for a site: the Deployment applied by server-side apply with the ignore rule on
// replicas whenever an HPA is present, from the first apply, and the feedback rules
// it had then (none of the ownership move's).
func masterManifestWork(t *testing.T, cs *api.CattleSet, site SiteDesired, objs []client.Object) *apiworkv1.ManifestWork {
	t.Helper()
	phase := replicasPlain
	for _, o := range objs {
		if _, ok := o.(*autoscalingv2.HorizontalPodAutoscaler); ok {
			phase = replicasIgnore
		}
	}
	mw, err := buildManifestWork(cs, site, objs, false, phase)
	if err != nil {
		t.Fatal(err)
	}
	for i := range mw.Spec.ManifestConfigs {
		for j := range mw.Spec.ManifestConfigs[i].FeedbackRules {
			rule := &mw.Spec.ManifestConfigs[i].FeedbackRules[j]
			var keep []apiworkv1.JsonPath
			for _, p := range rule.JsonPaths {
				if p.Name != feedbackSpecReplicas && p.Name != feedbackUID && p.Name != feedbackReplicasClaim {
					keep = append(keep, p)
				}
			}
			rule.JsonPaths = keep
		}
	}
	return mw
}

// applyLegacy writes the site's ManifestWork the way the previous controller did.
func (e *e2eHub) applyLegacy(replicas int32) {
	e.t.Helper()
	cs := e.cs()
	site := SiteDesired{ClusterName: ocmCluster, Role: petsetapi.DCRoleMember, Posture: api.CattlePostureActive, Replicas: replicas}
	dep, err := renderSiteDeployment(cs, site)
	if err != nil {
		e.t.Fatal(err)
	}
	objs := []client.Object{dep}
	if hpa := renderHPA(cs, site); hpa != nil {
		objs = append(objs, hpa)
	}
	mw := masterManifestWork(e.t, cs, site, objs)
	if err := e.c.Patch(context.Background(), mw, client.Apply, client.FieldOwner(api.FieldManager), client.ForceOwnership); err != nil {
		e.t.Fatal(err)
	}
}

func (e *e2eHub) waitSpoke(what string, timeout time.Duration, cond func(*apps.Deployment) bool) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if d := e.spokeDeployment(); d != nil && cond(d) {
			e.t.Logf("%s", what)
			return
		}
		time.Sleep(2 * time.Second)
	}
	e.t.Fatalf("timed out waiting for: %s\n%s", what, e.dump())
}

// waitFeedback waits until the site's ManifestWork reports the Deployment's pods.
func (e *e2eHub) waitFeedback(timeout time.Duration) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if mw := e.work(ocmCluster); mw != nil && readFeedbackFromMW(mw).replicas > 0 {
			return
		}
		time.Sleep(2 * time.Second)
	}
	e.t.Fatalf("%s: the ManifestWork never reported the pods", e.name)
}

func legacyHerdMutator(replicas int32) func(*api.CattleSet) {
	return func(cs *api.CattleSet) {
		cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 12}
		cs.Spec.Replicas = ptr.To(replicas)
		cs.Spec.Traffic = nil
		cs.Spec.Topology = &api.CattleTopology{Mode: api.CattleModeActivePassive, StandbyReplicas: ptr.To[int32](replicas)}
	}
}

// The reproduction: a Deployment that the previous controller created loses its count
// at the next template change when it is applied the way master applies it.
func TestOCMLegacyDeploymentLosesItsCountOnMaster(t *testing.T) {
	e := newE2EHub(t, "repro", legacyHerdMutator(4))
	e.holdLease(ocmCluster)
	e.applyLegacy(4)
	e.waitSpoke("the legacy Deployment is up at 4", 2*time.Minute, func(d *apps.Deployment) bool {
		return *d.Spec.Replicas == 4 && d.Status.AvailableReplicas == 4
	})
	t.Logf("owners of spec.replicas before the change: %v", e.replicasOwners())
	w := e.watchReplicas()
	time.Sleep(2 * time.Second)
	w.reset()

	e.rev("2")
	e.applyLegacy(4) // master's pass after the template change
	e.waitSpoke("the new revision is applied", time.Minute, func(d *apps.Deployment) bool {
		return d.Spec.Template.Spec.Containers[0].Env[0].Value == "2"
	})
	time.Sleep(3 * time.Second)
	t.Logf("spec.replicas seen across the template change: %v (min %d); owners now: %v", w.values(), w.min(), e.replicasOwners())
	if w.min() >= 4 {
		t.Fatalf("expected the legacy Deployment to lose its count (the bug this change fixes), saw %v", w.values())
	}
}

// The fix: the same legacy Deployments, taken over by this controller, keep their
// live count across the move and the template changes that follow, with two herds
// at once and a controller restart in the middle.
func TestOCMControllerMovesTheReplicasOfALegacyDeployment(t *testing.T) {
	a := newE2EHub(t, "mv-a", legacyHerdMutator(4))
	b := newE2EHub(t, "mv-b", legacyHerdMutator(4))
	for _, e := range []*e2eHub{a, b} {
		e.holdLease(ocmCluster)
		e.applyLegacy(4)
	}
	for _, e := range []*e2eHub{a, b} {
		e.waitSpoke(e.name+": the legacy Deployment is up at 4", 2*time.Minute, func(d *apps.Deployment) bool {
			return *d.Spec.Replicas == 4 && d.Status.AvailableReplicas == 4
		})
		// The upgrade happens to a ManifestWork that has had its status for a while.
		e.waitFeedback(2 * time.Minute)
		if o := e.replicasOwners(); len(o) != 1 || o[0] != "work-agent/Apply/" {
			t.Fatalf("%s: precondition: spec.replicas is owned by %v, want only the work agent's apply entry", e.name, o)
		}
	}
	// Herd B's floor is below its live count: the move must keep the live 4.
	b.update(func(cs *api.CattleSet) {
		cs.Spec.Replicas = ptr.To[int32](2)
		cs.Spec.Topology.StandbyReplicas = ptr.To[int32](2)
	})
	wa, wb := a.watchReplicas(), b.watchReplicas()
	time.Sleep(2 * time.Second)
	wa.reset()
	wb.reset()

	// The new controller takes over, and a template change arrives at once.
	a.rev("2")
	b.rev("2")
	restarted := false
	deadline := time.Now().Add(6 * time.Minute)
	for time.Now().Before(deadline) {
		a.pass()
		b.pass()
		if !restarted {
			for _, e := range []*e2eHub{a, b} {
				if mw := e.work(ocmCluster); mw != nil && usesClaimManager(mw) {
					a.restartController()
					b.restartController()
					restarted = true
					t.Logf("controller restarted while %s is claiming", e.name)
					break
				}
			}
		}
		done := true
		for _, e := range []*e2eHub{a, b} {
			mw := e.work(ocmCluster)
			d := e.spokeDeployment()
			if mw == nil || d == nil || mw.Annotations[api.ReplicasOwnerAnnotation] != string(d.UID) || d.Labels[api.RevisionLabel] != siteRevision(e.cs(), ocmCluster) {
				done = false
			}
		}
		if done {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if !restarted {
		t.Fatalf("no site was seen claiming")
	}
	for _, e := range []*e2eHub{a, b} {
		mw := e.work(ocmCluster)
		d := e.spokeDeployment()
		if mw.Annotations[api.ReplicasOwnerAnnotation] != string(d.UID) {
			t.Fatalf("%s: marker %q, Deployment uid %s\n%s", e.name, mw.Annotations[api.ReplicasOwnerAnnotation], d.UID, e.dump())
		}
		if f := e.claimEntryFields(); f != `{"f:spec":{"f:replicas":{}}}` {
			t.Fatalf("%s: the claim manager owns %s, want spec.replicas and nothing else", e.name, f)
		}
		t.Logf("%s: owners of spec.replicas: %v", e.name, e.replicasOwners())
	}
	if wa.min() < 4 {
		t.Fatalf("herd A dipped: spec.replicas took %v", wa.values())
	}
	if got := wb.values(); len(got) > 1 || (len(got) == 1 && got[0] != 4) {
		t.Fatalf("herd B: spec.replicas took %v, want the live 4 kept (the floor is 2)", got)
	}

	// Afterwards: a later template change keeps the count, with no further move.
	before := a.work(ocmCluster).ResourceVersion
	_ = before
	wa.reset()
	wb.reset()
	a.rev("3")
	b.rev("3")
	for _, e := range []*e2eHub{a, b} {
		e := e
		e.until(e.name+": revision 3 rolled", 2*time.Minute, func() bool {
			d := e.spokeDeployment()
			return d != nil && d.Labels[api.RevisionLabel] == siteRevision(e.cs(), ocmCluster) && d.Status.UpdatedReplicas == *d.Spec.Replicas
		})
	}
	if wa.min() < 4 || wb.min() < 4 {
		t.Fatalf("after the move a template change dipped: A %v, B %v", wa.values(), wb.values())
	}
	if m := a.work(ocmCluster).Annotations; m[api.ReplicasClaimSinceAnnotation] != "" {
		t.Fatalf("a finished move left its start behind: %v", m)
	}
}
