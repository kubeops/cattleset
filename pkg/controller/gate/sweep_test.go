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
	"errors"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A site that was serving and lost its node comes back with its Service still
// selecting the pods. These tests are about that Service, and about the sweep that
// closes it without the leader lease its dead predecessor still holds. None of them
// has a lease, an elector or a controller: the sweep must not need one.

var herdKey = types.NamespacedName{Namespace: "orders", Name: "orders-api"}

// persistedOpen is the Service as the last agent left it: admitted, no term in the
// selector, and what an admission leaves behind.
func persistedOpen(t *testing.T, spec GateSpec) *core.Service {
	t.Helper()
	svc := herdService(t, spec)
	delete(svc.Spec.Selector, api.AdmittedSelectorKey)
	svc.Annotations[api.AdmissionAnnotation] = ReasonAdmitted
	svc.Annotations[api.AdmissionHeartbeatAnnotation] = t0.Add(-time.Hour).UTC().Format(time.RFC3339)
	return svc
}

// sweeper is the sweep over this spoke, on its own agent, with time that only the
// test moves: the sweep's waits move the spoke's clock instead of sleeping.
func (s *spoke) sweeper() *Sweeper {
	return &Sweeper{
		Agent: s.newAgent(),
		Retry: time.Millisecond,
		after: func(d time.Duration) <-chan time.Time {
			s.advance(d)
			c := make(chan time.Time, 1)
			c <- s.now
			return c
		},
	}
}

func (s *spoke) sweep() {
	s.t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.sweeper().Sweep(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		s.t.Fatal("the sweep did not settle")
	}
}

func newSpokeWith(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *spoke {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	sp := &spoke{t: t, c: c, now: t0}
	sp.a = sp.newAgent()
	return sp
}

// The finding: the sweep closes a Service the last agent left open when this spoke's
// own facts say it is not admitted, whatever the reason, and does it with what the
// leader would have written, so that nothing is left for the leader to flip.
func TestSweepClosesAServiceTheLastAgentLeftOpen(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(s *spoke)
		reason string
	}{
		{"the marker names the other DC (the failover happened while this site was down)", func(s *spoke) {
			s.setMarker("primary-dc-pg-docs", "spoke-2", "")
			s.setPrimaryEndpoint(true)
		}, ReasonNotActiveHere},
		{"the marker is the one the dead site left, and is stale", func(s *spoke) {
			s.setMarker("primary-dc-pg-docs", here, "")
			s.advance(10 * time.Minute)
			s.setPrimaryEndpoint(true)
		}, ReasonMarkerStale},
		{"there is no marker at all", func(s *spoke) {
			s.setPrimaryEndpoint(true)
		}, ReasonMarkerMissing},
		{"a planned switchover froze writes here", func(s *spoke) {
			s.setMarker("primary-dc-pg-docs", here, here)
			s.setPrimaryEndpoint(true)
		}, ReasonQuiescing},
		{"the marker is fresh but the database has no primary here and there is no grace", func(s *spoke) {
			s.setMarker("primary-dc-pg-docs", here, "")
		}, ReasonNoPrimaryHere},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSpoke(t, persistedOpen(t, herdSpec(0)), herdPod("api-0"))
			if err := s.c.Get(context.Background(), types.NamespacedName{Namespace: "orders", Name: "api-0"}, &core.Pod{}); err != nil {
				t.Fatal(err)
			}
			tc.setup(s)
			if !s.admitted() {
				t.Fatal("setup: the Service must start open, as it was persisted")
			}

			s.sweep()

			if s.admitted() {
				t.Fatalf("the Service the last agent left open is still open: selector=%v", s.svc().Spec.Selector)
			}
			if got := s.reason(); got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
			if s.svc().Spec.Selector["app"] != "orders-api" {
				t.Fatalf("the real selector must survive: %v", s.svc().Spec.Selector)
			}
			if s.svc().Annotations[api.AdmissionHeartbeatAnnotation] == t0.Add(-time.Hour).UTC().Format(time.RFC3339) {
				t.Fatal("a flip writes the heartbeat")
			}
			if got := s.podLabel("api-0"); got != "false" {
				t.Fatalf("pod serving label = %q, want false: the drain label follows the close", got)
			}

			// The leader's first pass, whenever it gets the lease, has nothing to flip.
			rv := s.svc().ResourceVersion
			s.reconcile()
			if s.svc().ResourceVersion != rv {
				t.Fatalf("the leader had to write after the sweep: %v", s.svc().Annotations)
			}
		})
	}
}

// What the sweep cannot read or parse is not admitted, as for the leader.
func TestSweepFailsClosed(t *testing.T) {
	t.Run("a gate spec it cannot parse is Closed", func(t *testing.T) {
		svc := persistedOpen(t, herdSpec(15))
		svc.Annotations[api.GateAnnotation] = "{not json"
		s := newSpoke(t, svc)
		s.setMarker("primary-dc-pg-docs", here, "")
		s.setPrimaryEndpoint(true)
		s.sweep()
		if s.admitted() || s.reason() != ReasonClosed {
			t.Fatalf("admitted=%v reason=%q", s.admitted(), s.reason())
		}
	})
	t.Run("a marker it cannot read is a missing marker", func(t *testing.T) {
		funcs := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*core.ConfigMap); ok {
				return errors.New("etcd is slow")
			}
			return c.Get(ctx, key, obj, opts...)
		}}
		s := newSpokeWith(t, funcs, persistedOpen(t, herdSpec(15)))
		s.setPrimaryEndpoint(true)
		s.sweep()
		if s.admitted() || s.reason() != ReasonMarkerMissing {
			t.Fatalf("admitted=%v reason=%q", s.admitted(), s.reason())
		}
	})
}

// Opening is the leader's alone. A closed Service whose facts all say "admit" stays
// closed under the sweep, and is written not at all.
func TestSweepNeverOpens(t *testing.T) {
	s := newSpoke(t, herdService(t, herdSpec(15)), herdPod("api-0"))
	s.setMarker("primary-dc-pg-docs", here, "")
	s.setPrimaryEndpoint(true)
	rv := s.svc().ResourceVersion

	s.sweep()

	if s.admitted() {
		t.Fatal("the sweep opened a Service")
	}
	if s.svc().ResourceVersion != rv {
		t.Fatal("the sweep wrote to a Service that was already closed")
	}
	// The leader does open it, on its own pass.
	s.reconcile()
	if !s.admitted() {
		t.Fatal("the leader must still open it")
	}
}

// A routine restart, an upgrade and a leader change do not take a serving site down:
// the new process finds the site admitted, as the old one left it, and writes
// nothing, however many times it looks.
func TestSweepDoesNotTakeAServingSiteDown(t *testing.T) {
	s := newSpoke(t, herdService(t, herdSpec(15)), herdPod("api-0"))
	s.setMarker("primary-dc-pg-docs", here, "")
	s.setPrimaryEndpoint(true)
	s.reconcile() // the first leader admits the site
	if !s.admitted() {
		t.Fatal("setup: the site must be serving")
	}
	rv := s.svc().ResourceVersion

	for i := 0; i < 3; i++ { // the agent is restarted three times in a row
		s.advance(2 * time.Second)
		s.setMarker("primary-dc-pg-docs", here, "")
		rv = s.svc().ResourceVersion
		s.sweep()
		if !s.admitted() || s.svc().ResourceVersion != rv {
			t.Fatalf("restart %d: the sweep touched a serving site: admitted=%v selector=%v", i, s.admitted(), s.svc().Spec.Selector)
		}
		if got := s.podLabel("api-0"); got != "true" {
			t.Fatalf("restart %d: pod serving label = %q, want true", i, got)
		}
		// and the elected replica after it, a new Agent with no memory of the first
		s.a = s.newAgent()
		s.reconcile()
		if !s.admitted() {
			t.Fatalf("restart %d: the new leader closed a serving site", i)
		}
	}
}

// The primary-loss grace holds an open site for as long as it holds it for the
// leader, and the sweep is the one that closes it when the grace is over, lease or
// no lease. A primary that is back by then keeps the site open.
func TestSweepHoldsThroughThePrimaryLossGrace(t *testing.T) {
	setup := func(t *testing.T) *spoke {
		s := newSpoke(t, persistedOpen(t, herdSpec(15)))
		s.setMarker("primary-dc-pg-docs", here, "")
		return s // no primary endpoint: the database is still starting
	}
	t.Run("the grace runs out", func(t *testing.T) {
		s := setup(t)
		sw := s.sweeper()
		g := &Grace{}

		settled, closed, after, err := sw.Agent.sweepOne(context.Background(), herdKey, g)
		if err != nil || settled || closed || after != 15*time.Second {
			t.Fatalf("first look: settled=%v closed=%v after=%v err=%v, want held for 15s", settled, closed, after, err)
		}
		if !s.admitted() {
			t.Fatal("closed inside the grace")
		}
		s.advance(10 * time.Second)
		s.setMarker("primary-dc-pg-docs", here, "")
		if settled, _, after, _ = sw.Agent.sweepOne(context.Background(), herdKey, g); settled || after != 5*time.Second {
			t.Fatalf("second look: settled=%v after=%v, want held for 5 more seconds", settled, after)
		}
		s.advance(5 * time.Second)
		s.setMarker("primary-dc-pg-docs", here, "")
		settled, closed, _, err = sw.Agent.sweepOne(context.Background(), herdKey, g)
		if err != nil || !settled || !closed {
			t.Fatalf("end of the grace: settled=%v closed=%v err=%v", settled, closed, err)
		}
		if s.admitted() || s.reason() != ReasonNoPrimaryHere {
			t.Fatalf("admitted=%v reason=%q", s.admitted(), s.reason())
		}
	})
	t.Run("the whole sweep waits it out, with no lease", func(t *testing.T) {
		s := setup(t)
		s.sweep() // its waits move the clock by 15 s; the marker is renewed as dr-controlplane would
		if s.admitted() || s.reason() != ReasonNoPrimaryHere {
			t.Fatalf("admitted=%v reason=%q", s.admitted(), s.reason())
		}
	})
	t.Run("the primary is back inside the grace", func(t *testing.T) {
		s := setup(t)
		sw := s.sweeper()
		g := &Grace{}
		if settled, _, _, _ := sw.Agent.sweepOne(context.Background(), herdKey, g); settled {
			t.Fatal("must hold")
		}
		s.advance(4 * time.Second)
		s.setMarker("primary-dc-pg-docs", here, "")
		s.setPrimaryEndpoint(true)
		settled, closed, _, err := sw.Agent.sweepOne(context.Background(), herdKey, g)
		if err != nil || !settled || closed || !s.admitted() {
			t.Fatalf("settled=%v closed=%v err=%v admitted=%v", settled, closed, err, s.admitted())
		}
	})
}

// A Service that is not the agent's is not the sweep's: a Service with no herd
// identity, and a herd's ungated Service (rendered admitted, with no gate).
func TestSweepLeavesWhatItDoesNotOwn(t *testing.T) {
	plain := &core.Service{}
	plain.Namespace, plain.Name = "orders", "plain"
	plain.Spec.Selector = map[string]string{"app": "plain"}
	ungated := &core.Service{}
	ungated.Namespace, ungated.Name = "orders", "ungated"
	ungated.Labels = map[string]string{api.CattleSetNameLabel: "ungated"}
	ungated.Spec.Selector = map[string]string{"app": "ungated"}

	s := newSpoke(t, plain, ungated)
	before := map[string]string{}
	for _, n := range []string{"plain", "ungated"} {
		svc := &core.Service{}
		if err := s.c.Get(context.Background(), types.NamespacedName{Namespace: "orders", Name: n}, svc); err != nil {
			t.Fatal(err)
		}
		before[n] = svc.ResourceVersion
	}
	s.sweep()
	for n, rv := range before {
		svc := &core.Service{}
		if err := s.c.Get(context.Background(), types.NamespacedName{Namespace: "orders", Name: n}, svc); err != nil {
			t.Fatal(err)
		}
		if svc.ResourceVersion != rv {
			t.Fatalf("the sweep wrote to %s", n)
		}
	}
}

// At boot the API server may not answer yet, and the leader may write at the same
// moment. The sweep tries again, and does not give up with the Service open.
func TestSweepRetriesWhenTheAPIFailsOrTheLeaderWritesFirst(t *testing.T) {
	lists, patches := 0, 0
	funcs := interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*core.ServiceList); ok {
				lists++
				if lists <= 2 {
					return errors.New("connection refused")
				}
			}
			return c.List(ctx, list, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*core.Service); ok {
				patches++
				if patches == 1 {
					return apierrors.NewConflict(schema.GroupResource{Resource: "services"}, obj.GetName(), errors.New("the leader wrote first"))
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}
	s := newSpokeWith(t, funcs, persistedOpen(t, herdSpec(0)))
	s.setMarker("primary-dc-pg-docs", "spoke-2", "")
	s.setPrimaryEndpoint(true)

	s.sweep()

	if s.admitted() {
		t.Fatal("the sweep gave up with the Service open")
	}
	if lists != 3 || patches != 2 {
		t.Fatalf("service lists = %d, patches = %d, want 3 and 2", lists, patches)
	}
}

// Once this replica holds the lease its controller owns every Service, and the sweep,
// which exists for the time before that, stops.
func TestSweepEndsWhenTheReplicaIsElected(t *testing.T) {
	s := newSpoke(t, persistedOpen(t, herdSpec(0)))
	s.setMarker("primary-dc-pg-docs", "spoke-2", "")
	elected := make(chan struct{})
	close(elected)
	sw := s.sweeper()
	sw.Elected = elected

	done := make(chan struct{})
	go func() { defer close(done); sw.Sweep(context.Background()) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep did not end")
	}
	if !s.admitted() {
		t.Fatal("the sweep acted after the replica was elected: that is the controller's")
	}
}

// The point of the whole thing: it runs on every replica, whether or not it is the
// leader and whether or not it ever will be.
func TestSweeperNeedsNoLeaderElection(t *testing.T) {
	if (&Sweeper{}).NeedLeaderElection() {
		t.Fatal("the sweep must run before, and without, the lease")
	}
}

// The returning site, end to end at the unit level: the sweep closes it at once, the
// elected leader keeps it closed while the other site is open, and opens it only when
// the Lease really is back here.
func TestReturningSiteStaysClosedUntilTheLeaderOpensIt(t *testing.T) {
	s := newSpoke(t, persistedOpen(t, herdSpec(15)), herdPod("api-0"))
	s.setMarker("primary-dc-pg-docs", "spoke-2", "")
	s.setPrimaryEndpoint(true) // the old primary pod is Ready again: its label outlived the marker

	s.sweep()
	if s.admitted() || s.reason() != ReasonNotActiveHere {
		t.Fatalf("the returning site must be closed before any lease: admitted=%v reason=%q", s.admitted(), s.reason())
	}

	s.advance(time.Minute)
	s.setMarker("primary-dc-pg-docs", "spoke-2", "")
	s.reconcile()
	if s.admitted() {
		t.Fatal("the leader opened a site the marker gives to another DC")
	}

	s.advance(time.Minute)
	s.setMarker("primary-dc-pg-docs", here, "") // a planned failback: the Lease is here again
	s.reconcile()
	if !s.admitted() {
		t.Fatalf("the leader must open the site once it is the active one: reason=%q", s.reason())
	}
}

// A sweep that cannot finish does not hammer the API server it is waiting for, or the
// log: the wait doubles with each failure in a row, up to a cap, and a conflict (the
// leader writing the same Service) is looked at again at once.
func TestSweepBacksOffWhileItFails(t *testing.T) {
	sw := &Sweeper{Retry: 500 * time.Millisecond}
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second, 10 * time.Second}
	for i, w := range want {
		if got := sw.backoff(i + 1); got != w {
			t.Fatalf("after %d failures: wait %v, want %v", i+1, got, w)
		}
	}

	var waits []time.Duration
	conflicts := 0
	funcs := interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*core.Service); ok {
				conflicts++
				if conflicts <= 3 {
					return apierrors.NewConflict(schema.GroupResource{Resource: "services"}, obj.GetName(), errors.New("the leader wrote first"))
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}
	s := newSpokeWith(t, funcs, persistedOpen(t, herdSpec(0)))
	s.setMarker("primary-dc-pg-docs", "spoke-2", "")
	sw = s.sweeper()
	sw.Retry = 100 * time.Millisecond
	inner := sw.after
	sw.after = func(d time.Duration) <-chan time.Time {
		waits = append(waits, d)
		return inner(d)
	}
	sw.Sweep(context.Background())
	if s.admitted() {
		t.Fatal("the sweep gave up with the Service open")
	}
	for i, d := range waits[1:] { // the first wait is the start
		if d != 100*time.Millisecond {
			t.Fatalf("wait %d after a conflict = %v, want the plain retry of 100ms: a conflict is not a failure", i+1, d)
		}
	}
}
