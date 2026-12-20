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
	"sync"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	apps "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	apiworkv1 "open-cluster-management.io/api/work/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// Reconciler realizes a CattleSet. In non-distributed mode (this file) it owns
// one local Deployment (plus the traffic Service and HTTPRoute if set) and
// behaves exactly like a Deployment. The distributed path is added in C4.
//
// The reconciler does not fork the Deployment controller: it renders and owns
// plain apps/v1 Deployments, and stock Kubernetes reconciles their pods.
type Reconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// Coord reads the Leases dr-controlplane publishes. Nil reads nothing, which
	// holds capacity and closes every gate.
	Coord Coordination

	// Reader is an uncached reader, used for the objects syncResources copies, so
	// the controller does not hold a cluster-wide Secret and ConfigMap cache.
	Reader client.Reader

	// convergePending holds, per herd, the time of a flip not yet observed as
	// converged (key: client.ObjectKey, value: time.Time).
	convergePending sync.Map

	// historySynced holds, per herd, the historyKey last recorded, so history is
	// read and written only when the template or the limit changes.
	historySynced sync.Map

	// LocalClusterName is the OCM managed cluster name of the cluster this
	// controller runs in. When set and not a Member of a herd's placement policy
	// (the stretched hub is the Arbiter DC), the herd's hub-local workload is
	// retired once a Member serves instead of being adopted.
	LocalClusterName string

	// HeartbeatStaleAfter is how old a site's admission heartbeat may look on
	// the hub before its gate agent is reported stale. Zero means
	// DefaultHeartbeatStaleAfter. It must exceed the OCM work agent's status
	// sync period plus the gate agent's heartbeat interval.
	HeartbeatStaleAfter time.Duration

	// Now is injectable for tests.
	Now func() time.Time

	mu         sync.Mutex
	lastReport map[types.NamespacedName]reportState
}

func (r *Reconciler) reader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

func (r *Reconciler) event(cs *api.CattleSet, eventtype, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Event(cs, eventtype, reason, message)
	}
}

// +kubebuilder:rbac:groups=apps.k8s.appscode.com,resources=cattlesets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps.k8s.appscode.com,resources=cattlesets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps.k8s.appscode.com,resources=cattlesets/scale,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;create;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=work.open-cluster-management.io,resources=manifestworks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps.k8s.appscode.com,resources=placementpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps.k8s.appscode.com,resources=failovergroups,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps.k8s.appscode.com,resources=failovergroups/status,verbs=get;patch
// +kubebuilder:rbac:groups="",resources=configmaps;secrets;serviceaccounts,verbs=get
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=kubedb.com,resources=*,verbs=get

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := klog.FromContext(ctx)

	cs := &api.CattleSet{}
	if err := r.Get(ctx, req.NamespacedName, cs); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// History is bookkeeping: a failure to record it is reported and retried on
	// the next pass, never allowed to hold a rollout or a failover.
	if err := r.syncHistory(ctx, cs); err != nil {
		log.Error(err, "recording rollout history")
		r.event(cs, core.EventTypeWarning, "HistoryNotRecorded", err.Error())
	}

	if cs.IsDistributed() {
		log.V(4).Info("reconciling distributed CattleSet")
		return r.reconcileDistributed(ctx, cs)
	}

	return r.reconcileLocal(ctx, cs)
}

// reconcileLocal renders and owns the single local Deployment, its Service, and
// its HTTPRoute, then projects the Deployment's status back onto the CattleSet.
func (r *Reconciler) reconcileLocal(ctx context.Context, cs *api.CattleSet) (ctrl.Result, error) {
	dep := renderDeployment(cs)
	if err := r.apply(ctx, cs, dep); err != nil {
		return ctrl.Result{}, err
	}

	// A non-distributed herd is never gated (it has no data tier to follow), so
	// its Service renders admitted.
	svc, err := renderService(cs, nil)
	if err != nil {
		return ctrl.Result{}, err
	}
	if svc != nil {
		if err := r.apply(ctx, cs, svc); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Read the owned Deployment back for status projection.
	owned := &apps.Deployment{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(dep), owned); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	projectLocalStatus(cs, owned)
	if err := r.Status().Update(ctx, cs); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// apply is the single writer: it sets the CattleSet as controller owner and
// server-side-applies the object with one field manager (the single-writer
// rule). Re-applying an unchanged object produces no diff, so pods are not
// restarted when an existing same-spec Deployment is adopted by name.
func (r *Reconciler) apply(ctx context.Context, cs *api.CattleSet, obj client.Object) error {
	if err := controllerutil.SetControllerReference(cs, obj, r.Scheme); err != nil {
		return err
	}
	return r.Patch(ctx, obj, client.Apply, client.FieldOwner(api.FieldManager), client.ForceOwnership)
}

// SetupWithManager wires the reconciler to watch CattleSets and the Deployments
// and Services it owns locally, the ManifestWorks it renders per site (owned by
// identity label, not owner reference, since they live in the managed-cluster
// namespaces on the hub), and the coordination Leases.
//
// coordCache is the cache of the coordination plane's API server. It is the
// manager's own cache when the coordination plane is the hub itself.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, coordCache cache.Cache) error {
	if coordCache == nil {
		coordCache = mgr.GetCache()
	}
	leases := source.Kind(coordCache, &coordinationv1.Lease{},
		handler.TypedEnqueueRequestsFromMapFunc(r.leaseToCattleSets),
		leasePredicate())
	return ctrl.NewControllerManagedBy(mgr).
		For(&api.CattleSet{}).
		Owns(&apps.Deployment{}).
		Owns(&core.Service{}).
		Watches(&apiworkv1.ManifestWork{}, handler.EnqueueRequestsFromMapFunc(manifestWorkToCattleSet)).
		WatchesRawSource(leases).
		// A group's phase and active DC decide scale-down, rollout holds and the
		// derived gate; a placement policy decides the sites. Without these
		// watches a change waited for the requeue timer (up to 30 s).
		Watches(&petsetapi.FailoverGroup{}, handler.EnqueueRequestsFromMapFunc(r.failoverGroupToCattleSets), builder.WithPredicates(failoverGroupPredicate())).
		Watches(&petsetapi.PlacementPolicy{}, handler.EnqueueRequestsFromMapFunc(r.placementPolicyToCattleSets), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("cattleset").
		Complete(r)
}

// failoverGroupPredicate passes what a herd decides from: the group's spec, its
// phase and active DC, and whether members have reported at all. A member's
// periodic observedAt refresh is not an event.
func failoverGroupPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok1 := e.ObjectOld.(*petsetapi.FailoverGroup)
			n, ok2 := e.ObjectNew.(*petsetapi.FailoverGroup)
			if !ok1 || !ok2 {
				return false
			}
			return o.Generation != n.Generation ||
				o.Status.Phase != n.Status.Phase ||
				o.Status.ActiveDC != n.Status.ActiveDC ||
				len(o.Status.Members) != len(n.Status.Members)
		},
	}
}

// failoverGroupToCattleSets maps a FailoverGroup to the herds whose own group it
// is, or which depend on it, as their last status recorded.
func (r *Reconciler) failoverGroupToCattleSets(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &api.CattleSetList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		cs := &list.Items[i]
		if usesGroup(cs, obj.GetName()) {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: cs.Namespace, Name: cs.Name}})
		}
	}
	return reqs
}

func usesGroup(cs *api.CattleSet, group string) bool {
	if !cs.IsDistributed() {
		return false
	}
	if g := cs.Status.FailoverGroup; g != nil && g.Name == group {
		return true
	}
	for _, d := range cs.Status.Dependencies {
		if d.Group == group {
			return true
		}
	}
	return false
}

// placementPolicyToCattleSets maps a PlacementPolicy to the herds that name it.
func (r *Reconciler) placementPolicyToCattleSets(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &api.CattleSetList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		cs := &list.Items[i]
		if cs.IsDistributed() && cs.Spec.PodPlacementPolicy != nil && cs.Spec.PodPlacementPolicy.Name == obj.GetName() {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: cs.Namespace, Name: cs.Name}})
		}
	}
	return reqs
}

// isCoordLease reports whether a Lease is one dr-controlplane publishes.
func isCoordLease(name string) bool {
	return name == api.GlobalPrimaryLease || strings.HasPrefix(name, api.GroupPrimaryPrefix) || strings.HasPrefix(name, api.HealthLeasePrefix)
}

// leasePredicate lets through only what changes a decision. A Lease is renewed
// every few seconds, per DC and per group; reconciling every herd on every
// renewal costs uncached reads, a ManifestWork apply per site and a status write
// each time (review G6). A holder change or an annotation change (follow-dc,
// handoff-to) passes, and so do creation and deletion. A health Lease dying is
// not an event at all (its renewals just stop), so expiry is caught by the timer
// each reconcile sets (nextWake).
func leasePredicate() predicate.TypedPredicate[*coordinationv1.Lease] {
	return predicate.TypedFuncs[*coordinationv1.Lease]{
		CreateFunc:  func(e event.TypedCreateEvent[*coordinationv1.Lease]) bool { return isCoordLease(e.Object.Name) },
		DeleteFunc:  func(e event.TypedDeleteEvent[*coordinationv1.Lease]) bool { return isCoordLease(e.Object.Name) },
		GenericFunc: func(event.TypedGenericEvent[*coordinationv1.Lease]) bool { return false },
		UpdateFunc: func(e event.TypedUpdateEvent[*coordinationv1.Lease]) bool {
			if !isCoordLease(e.ObjectNew.Name) || strings.HasPrefix(e.ObjectNew.Name, api.HealthLeasePrefix) {
				return false
			}
			return holderOf(e.ObjectOld) != holderOf(e.ObjectNew) ||
				!reflect.DeepEqual(e.ObjectOld.Annotations, e.ObjectNew.Annotations)
		},
	}
}

func holderOf(l *coordinationv1.Lease) string {
	if l.Spec.HolderIdentity == nil {
		return ""
	}
	return *l.Spec.HolderIdentity
}

// leaseToCattleSets maps a Lease to the herds that use it: the herds whose own
// group it belongs to, and the herds that depend on that group. Every other herd
// is left alone.
func (r *Reconciler) leaseToCattleSets(ctx context.Context, l *coordinationv1.Lease) []reconcile.Request {
	list := &api.CattleSetList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		if usesLease(&list.Items[i], l.Name) {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
		}
	}
	return reqs
}

// usesLease reports whether a distributed herd's last observed state names the
// Lease: its own group's, a dependency group's, or a health Lease of one of its
// sites. A herd that has never reconciled has no status and is reconciled anyway
// when it is created.
func usesLease(cs *api.CattleSet, name string) bool {
	if !cs.IsDistributed() {
		return false
	}
	if g := cs.Status.FailoverGroup; g != nil && name == primaryLeaseName(g.Name) {
		return true
	}
	for _, d := range cs.Status.Dependencies {
		if name == primaryLeaseName(d.Group) {
			return true
		}
	}
	for _, s := range cs.Status.Sites {
		if name == healthLeaseName(s.ClusterName) {
			return true
		}
	}
	return false
}

// finalizeDistributed removes everything the herd put on the spokes and withdraws
// it from its FailoverGroup, then lets the object go. Without it a deleted
// CattleSet leaves its workload running on every spoke (review G5).
func (r *Reconciler) finalizeDistributed(ctx context.Context, cs *api.CattleSet) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cs, api.CleanupFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.deleteManifestWorks(ctx, cs); err != nil {
		return ctrl.Result{}, err
	}
	group := ""
	if cs.Status.FailoverGroup != nil {
		group = cs.Status.FailoverGroup.Name
	}
	if err := r.withdrawMember(ctx, cs, group); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(cs, api.CleanupFinalizer)
	forgetHerdMetrics(cs.Namespace, cs.Name)
	r.convergePending.Delete(client.ObjectKeyFromObject(cs))
	return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, cs))
}

// manifestWorkToCattleSet maps a ManifestWork back to its owning CattleSet using
// the identity labels the controller stamped on it.
func manifestWorkToCattleSet(_ context.Context, obj client.Object) []ctrl.Request {
	labels := obj.GetLabels()
	name := labels[api.CattleSetNameLabel]
	namespace := labels[api.CattleSetNamespaceLabel]
	if name == "" || namespace == "" {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}}
}
