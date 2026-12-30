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

package gate

import (
	"context"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// DefaultSweepRetry is how long the startup sweep waits before it looks again at a
// Service it could not settle: a read or the write failed, or the primary-loss
// grace is still running and has no sooner time to be looked at again. A failure
// that repeats doubles the wait, up to maxSweepBackoff, so a sweep that cannot
// finish (a missing permission, an API server that is down) neither floods the log
// nor loads the API server it is waiting for.
const DefaultSweepRetry = 500 * time.Millisecond

// maxSweepBackoff caps the wait between looks while failures repeat.
const maxSweepBackoff = 10 * time.Second

// Sweeper is the gate agent's first pass: it closes, and only closes, a herd Service
// that was left open and that this spoke's own reads say is not admitted. It runs on
// every replica of the agent, from the moment the process starts, and does not wait
// for the leader lease.
//
// Why it exists: the open state is persisted. A site that was serving, and then
// lost its node or its power, comes back with its Service still selecting the pods,
// and its application pods can become Ready, and so put an endpoint behind the
// Service, before any gate agent runs. A provider that announces a shared address
// as soon as the Service has an endpoint (Cilium, for externalTrafficPolicy Local)
// then attracts traffic to a site that is not the open one. The restarted agent used
// to close that Service only after it won the lease its dead predecessor still held,
// which is a whole lease duration (about 7 s) of the window on top of everything
// else. Closing is the safe direction: it can only withdraw traffic, so it needs no
// lease. Opening still needs one, and is never done here. Only one writer may open a
// site, and that is the elected leader.
//
// What it does not do, deliberately:
//   - It never opens a Service, and writes nothing to one it leaves alone: no
//     repair of a selector, no heartbeat. The write it makes when it closes is the
//     leader's own (apply). It exports none of the leader's metrics (the alert on a
//     silent agent reads those, and they are the leader's).
//   - It looks at each Service until it has taken one decision that is final (see
//     sweepOne), then stops looking at it. It is not a second controller: two
//     replicas deciding from two caches at every change would take a healthy site
//     down for the milliseconds one of them is behind the other. At start there is
//     no such change in flight, and the Service is exactly what was persisted.
//   - It does not soften the rules. A read it cannot make is the absence of the
//     fact and closes, as in the leader's pass. A spec it cannot parse is Closed.
//
// A routine restart, an upgrade or a leader change does not take a serving site
// down: for a site that is admitted, the sweep evaluates the same facts the leader
// does, finds it admitted, and writes nothing.
//
// What it cannot do is close a Service before the agent is running at all. See the
// design's account of the residual window.
type Sweeper struct {
	// Agent does the reading and the writing. Give it a client that does not go
	// through the manager's cache, so that the first pass does not wait for any
	// informer to sync, and keep it apart from the agent the controller uses: the
	// sweep keeps its own primary-loss grace state.
	Agent *Agent
	// Retry is the wait before another look at a Service that is not settled.
	Retry time.Duration
	// Elected, when closed, ends the sweep: this replica holds the lease, and its
	// controller owns every Service from then on.
	Elected <-chan struct{}

	// after is time.After unless a test replaces it.
	after func(time.Duration) <-chan time.Time
}

var _ manager.LeaderElectionRunnable = (*Sweeper)(nil)

// NeedLeaderElection is false: the sweep runs on every replica, whether or not it
// ever becomes the leader.
func (s *Sweeper) NeedLeaderElection() bool { return false }

// Start runs the sweep. It implements manager.Runnable and returns when the sweep
// has settled every Service, the replica has been elected, or the context ends. It
// never returns an error: a sweep that cannot finish must not stop the agent.
func (s *Sweeper) Start(ctx context.Context) error {
	s.Sweep(ctx)
	return nil
}

func (s *Sweeper) sleep(d time.Duration) <-chan time.Time {
	if s.after != nil {
		return s.after(d)
	}
	return time.After(d)
}

func (s *Sweeper) retry() time.Duration {
	if s.Retry > 0 {
		return s.Retry
	}
	return DefaultSweepRetry
}

// Sweep looks at every managed herd Service once, and again those it could not
// settle, until there are none left.
func (s *Sweeper) Sweep(ctx context.Context) {
	started := time.Now()
	var pending map[types.NamespacedName]struct{}
	graces := map[types.NamespacedName]*Grace{}
	var wait time.Duration
	closed, failures := 0, 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.Elected:
		case <-s.sleep(wait):
		}
		// select picks at random among the cases that are ready, so a replica that
		// was elected while the timer also fired is asked again.
		select {
		case <-s.Elected:
			klog.InfoS("gate sweep ends: this replica holds the lease", "pending", len(pending))
			return
		default:
		}

		wait = s.retry()
		if pending == nil {
			keys, err := s.Agent.managedServices(ctx)
			if err != nil {
				klog.ErrorS(err, "gate sweep: listing the herd Services, will retry")
				failures++
				wait = s.backoff(failures)
				continue
			}
			pending = make(map[types.NamespacedName]struct{}, len(keys))
			for _, k := range keys {
				pending[k] = struct{}{}
			}
		}

		recheck := time.Duration(0)
		failed := false
		for key := range pending {
			g, ok := graces[key]
			if !ok {
				g = &Grace{}
				graces[key] = g
			}
			settled, closedNow, after, err := s.Agent.sweepOne(ctx, key, g)
			switch {
			case err != nil:
				// a conflict is the leader (or the other replica) writing the same Service
				// at the same moment: look again at once, it is not a failure
				if !apierrors.IsConflict(err) {
					klog.ErrorS(err, "gate sweep: will retry", "service", key)
					failed = true
				}
			case settled:
				delete(pending, key)
				delete(graces, key)
				if closedNow {
					closed++
				}
			case after > 0 && (recheck == 0 || after < recheck):
				recheck = after
			}
		}
		if len(pending) == 0 {
			klog.InfoS("gate sweep done", "closed", closed, "took", time.Since(started).Round(time.Millisecond).String())
			return
		}
		switch {
		case failed:
			failures++
			wait = s.backoff(failures)
		case recheck > 0:
			failures = 0
			wait = recheck
		default:
			failures = 0
		}
	}
}

// backoff is the wait after n failures in a row: the retry, doubled for each failure
// after the first, up to maxSweepBackoff.
func (s *Sweeper) backoff(n int) time.Duration {
	d := s.retry()
	for i := 1; i < n && d < maxSweepBackoff; i++ {
		d *= 2
	}
	return min(d, maxSweepBackoff)
}

// managedServices lists the Services this agent owns the admission of.
func (a *Agent) managedServices(ctx context.Context) ([]types.NamespacedName, error) {
	list := &core.ServiceList{}
	if err := a.List(ctx, list, client.HasLabels{api.CattleSetNameLabel}); err != nil {
		return nil, err
	}
	var keys []types.NamespacedName
	for i := range list.Items {
		if managed(&list.Items[i]) {
			keys = append(keys, client.ObjectKeyFromObject(&list.Items[i]))
		}
	}
	return keys, nil
}

// sweepOne takes the startup decision for one Service. settled says the sweep has
// nothing more to do with it; closedNow that this call closed it; after, when the
// Service is not settled because the primary-loss grace is running, is when to look
// again.
//
// A Service the sweep leaves alone:
//   - one that is already closed (the leader opens it, if it should be open);
//   - one that is admitted: the facts say what the persisted state says, the site is
//     serving, and nothing is written.
//
// A Service that is open and not admitted is closed with the leader's own write
// (apply), so the selector term, the reason, the heartbeat and the drain label are
// what the leader would have written, and the leader's first pass finds nothing to
// flip.
//
// The primary-loss grace holds an open site that has lost only its primary while
// every marker check still passes, as it does for the leader. It is counted from
// this first look, which is what an agent restart does to it anyway (see Grace).
func (a *Agent) sweepOne(ctx context.Context, key types.NamespacedName, g *Grace) (settled, closedNow bool, after time.Duration, err error) {
	svc := &core.Service{}
	if err := a.Get(ctx, key, svc); err != nil {
		if apierrors.IsNotFound(err) {
			return true, false, 0, nil
		}
		return false, false, 0, err
	}
	if !managed(svc) {
		return true, false, 0, nil
	}
	if _, closed := svc.Spec.Selector[api.AdmittedSelectorKey]; closed {
		return true, false, 0, nil
	}

	raw, present := svc.Annotations[api.GateAnnotation]
	spec := ParseSpec(raw, present)
	now := a.now()
	obs, app := a.observe(ctx, spec)
	d := Evaluate(spec, obs, app, a.DC, true, g, now)
	if d.Admit {
		if d.Holding {
			return false, false, max(d.RecheckIn, time.Millisecond), nil
		}
		return true, false, 0, nil
	}

	changed, err := a.apply(ctx, svc, d, spec, now)
	if err != nil {
		return false, false, 0, err
	}
	if changed {
		a.record(svc, d)
		klog.InfoS("gate sweep closed a Service the last agent left open", "service", key, "reason", d.Reason)
	}
	return true, changed, 0, nil
}
