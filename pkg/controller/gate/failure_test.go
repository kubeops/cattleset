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
	"math/rand"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// These tests cover the ways a site comes back from a crash or loses contact
// with the coordination plane. The Service keeps whatever selector it had when
// the DC died, so the agent's first pass after a reboot must close a site that is
// no longer the primary, before any grace applies.

// setMarkerAt writes the scope marker with an explicit renewTime, as a marker
// left over from before a crash (or stamped by a DC whose clock differs) looks.
func (s *spoke) setMarkerAt(lease, activeDC string, renew time.Time) {
	s.t.Helper()
	key := types.NamespacedName{Namespace: api.CoordNamespace, Name: lease}
	data := map[string]string{"activeDC": activeDC, "renewTime": renew.UTC().Format(time.RFC3339)}
	cm := &core.ConfigMap{}
	if err := s.c.Get(context.Background(), key, cm); err != nil {
		cm = &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Data: data}
		if err := s.c.Create(context.Background(), cm); err != nil {
			s.t.Fatal(err)
		}
		return
	}
	cm.Data = data
	if err := s.c.Update(context.Background(), cm); err != nil {
		s.t.Fatal(err)
	}
}

// admittedHerdService is the Service as a crashed primary DC left it: admitted.
func admittedHerdService(t *testing.T, spec GateSpec) *core.Service {
	svc := herdService(t, spec)
	delete(svc.Spec.Selector, api.AdmittedSelectorKey)
	svc.Annotations[api.AdmissionAnnotation] = ReasonAdmitted
	return svc
}

func TestAgentBootAfterACrash(t *testing.T) {
	cases := []struct {
		name string
		// marker is what the spoke holds when the agent first runs after boot;
		// renewAgo is measured on this spoke's (possibly wrong) clock.
		markerDC string
		renewAgo time.Duration
		noMarker bool
		want     string
	}{
		// The DC was off for minutes. Its marker was last renewed before the
		// crash: stale, even though it still names this DC and the old primary pod
		// still carries its role label.
		{name: "down for 3 minutes, marker not yet re-projected", markerDC: here, renewAgo: 3 * time.Minute, want: ReasonMarkerStale},
		// The DC's dr-controlplane agent already projected the hub Lease, which
		// now names the other DC.
		{name: "marker re-projected to the new primary", markerDC: "spoke-2", renewAgo: time.Second, want: ReasonNotActiveHere},
		// The spoke's clock came back far behind the hub's (seen on the lab: -112 s):
		// the renewTime is in the future and must not be trusted.
		{name: "clock behind after boot", markerDC: here, renewAgo: -2 * time.Minute, want: ReasonMarkerStale},
		// The ConfigMap is gone or not readable yet.
		{name: "no marker", noMarker: true, want: ReasonMarkerMissing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSpoke(t, admittedHerdService(t, herdSpec(15)), herdPod("api-0"))
			if !tc.noMarker {
				s.setMarkerAt("primary-dc-pg-docs", tc.markerDC, s.now.Add(-tc.renewAgo))
			}
			// The old primary pod is Ready again with its role label: C3 passes.
			// Only the marker can close the site, and it must on the first pass.
			s.setPrimaryEndpoint(true)

			s.reconcile()
			if s.admitted() {
				t.Fatalf("a restarted ex-primary must be closed on the first pass, reason=%q", s.reason())
			}
			if s.reason() != tc.want {
				t.Fatalf("reason = %q, want %q", s.reason(), tc.want)
			}
			if got := s.podLabel("api-0"); got != "false" {
				t.Fatalf("the serving label must be cleared on boot, got %q", got)
			}
		})
	}
}

// A DC that was down for less than the marker window comes back with a marker
// that still looks fresh. The worst case is bounded: admission can last at most
// until the marker crosses its maximum age, never longer, even when the primary
// is gone and the grace would allow more.
func TestAgentShortOutageIsBoundedByTheMarkerAge(t *testing.T) {
	s := newSpoke(t, admittedHerdService(t, herdSpec(30)))
	crash := s.now
	s.setMarkerAt("primary-dc-pg-docs", here, crash)
	s.advance(20 * time.Second) // back after 20 s, the database primary is not
	s.setPrimaryEndpoint(false)

	held := time.Duration(0)
	for i := 0; i < 20; i++ {
		s.reconcile()
		if !s.admitted() {
			break
		}
		held = s.now.Sub(crash)
		s.advance(time.Second)
	}
	if s.admitted() {
		t.Fatal("never revoked")
	}
	if maxAge := time.Duration(DefaultMarkerMaxAgeSeconds) * time.Second; held > maxAge {
		t.Fatalf("held admission %v after the last renew, more than the %v marker window", held, maxAge)
	}
	if s.reason() != ReasonMarkerStale {
		t.Fatalf("reason = %q, want %q", s.reason(), ReasonMarkerStale)
	}
}

// A DC cut off from the coordination plane (hub down, WAN down) stops getting
// marker renewals. The agent must close by itself within the marker window, with
// no hub call: it has no hub client to make one.
func TestAgentClosesWhenRenewalsStopWithoutAnyHub(t *testing.T) {
	s := newSpoke(t, herdService(t, herdSpec(15)))
	s.setMarker("primary-dc-pg-docs", here, "")
	s.setPrimaryEndpoint(true)
	s.reconcile()
	if !s.admitted() {
		t.Fatal("setup: should be admitted")
	}
	last := s.now
	for s.admitted() {
		s.advance(DefaultResync)
		s.reconcile()
		if s.now.Sub(last) > 2*time.Minute {
			t.Fatal("still admitted two minutes after the last renewal")
		}
	}
	if d := s.now.Sub(last); d > time.Duration(DefaultMarkerMaxAgeSeconds)*time.Second+DefaultResync {
		t.Fatalf("closed %v after the last renewal, want within the marker window plus one resync", d)
	}
}

// The break-glass override keeps a site writable without the hub; removing it
// with no fresh marker closes the site at once.
func TestAgentOverrideRemovalCloses(t *testing.T) {
	override := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: api.CoordNamespace, Name: "primary-dc-pg-docs" + api.OverrideSuffix}}
	s := newSpoke(t, herdService(t, herdSpec(15)), override)
	s.setPrimaryEndpoint(true)
	s.reconcile()
	if !s.admitted() {
		t.Fatal("setup: the override admits")
	}
	if err := s.c.Delete(context.Background(), override); err != nil {
		t.Fatal(err)
	}
	s.advance(time.Second)
	s.reconcile()
	if s.admitted() || s.reason() != ReasonMarkerMissing {
		t.Fatalf("admitted=%v reason=%q", s.admitted(), s.reason())
	}
}

// TestEvaluateNeverAdmitsAgainstTheMarker drives Evaluate with random gates and
// random observation sequences and checks the safety rules on every step:
//
//   - a site is admitted only if every non-leaderless tier is named here by a
//     fresh marker (or a break-glass override), and is not quiescing here;
//   - admission without a writable primary is only ever a hold of an already
//     admitted site, inside the configured grace;
//   - Closed and unknown modes never admit.
func TestEvaluateNeverAdmitsAgainstTheMarker(t *testing.T) {
	rng := rand.New(rand.NewSource(20261201))
	dcs := []string{here, "spoke-2", ""}
	camps := []Camp{CampSingleWriter, CampLeaderlessGeoNative, CampAsyncMirror, CampQuorumNative}
	modes := []GateMode{GateModeTiers, GateModeTiers, GateModeTiers, GateModeAppMarker, GateModeOpen, GateModeClosed, "Bogus"}

	marker := func(now time.Time) Marker {
		if rng.Intn(8) == 0 {
			return Marker{}
		}
		m := Marker{Present: true, ActiveDC: dcs[rng.Intn(len(dcs))]}
		// renewTime from 60 s in the future to 60 s in the past, sometimes unparsable
		if rng.Intn(10) != 0 {
			m.Renew = now.Add(time.Duration(rng.Intn(120)-60) * time.Second)
		}
		if rng.Intn(5) == 0 {
			m.Quiesce = dcs[rng.Intn(len(dcs))]
		}
		return m
	}
	obsFor := func(now time.Time) TierObservation {
		return TierObservation{
			Marker:           marker(now),
			OverrideActive:   rng.Intn(10) == 0,
			PrimaryReady:     rng.Intn(3) != 0,
			AnyInstanceReady: rng.Intn(3) != 0,
		}
	}
	markerOK := func(o TierObservation, spec GateSpec, now time.Time) bool {
		quiescing := o.Marker.Present && o.Marker.Quiesce != "" && o.Marker.Quiesce == here
		if quiescing {
			return false
		}
		if o.OverrideActive {
			return true
		}
		// Freshness, written out independently of markerFresh and
		// EffectiveMaxAge: at most 30 s old (less if the spec says so), and not
		// more than 10 s in the future.
		secs := spec.MarkerMaxAgeSeconds
		if secs <= 0 || secs > 30 {
			secs = 30
		}
		r := o.Marker.Renew
		fresh := !r.IsZero() && !now.After(r.Add(time.Duration(secs)*time.Second)) && !r.After(now.Add(10*time.Second))
		return o.Marker.Present && o.Marker.ActiveDC == here && fresh
	}

	for run := 0; run < 2000; run++ {
		spec := GateSpec{
			Version:                 SpecVersion,
			Mode:                    modes[rng.Intn(len(modes))],
			PrimaryLossGraceSeconds: int32(rng.Intn(40) - 5),
			MarkerMaxAgeSeconds:     int32(rng.Intn(90) - 10),
		}
		for i := 0; i <= rng.Intn(3); i++ {
			tier := pgTier()
			tier.Camp = camps[rng.Intn(len(camps))]
			spec.Tiers = append(spec.Tiers, tier)
		}
		g := &Grace{}
		now := t0
		admitted := rng.Intn(2) == 0
		var lossStart time.Time

		for step := 0; step < 30; step++ {
			now = now.Add(time.Duration(rng.Intn(8000)) * time.Millisecond)
			obs := make([]TierObservation, len(spec.Tiers))
			for i := range obs {
				obs[i] = obsFor(now)
			}
			app := obsFor(now)
			d := Evaluate(spec, obs, app, here, admitted, g, now)

			fail := func(why string) {
				t.Fatalf("run %d step %d: %s\nspec=%+v\nobs=%+v\napp=%+v\nadmitted=%v decision=%+v", run, step, why, spec, obs, app, admitted, d)
			}
			if d.Admit {
				switch spec.Mode {
				case GateModeOpen:
				case GateModeAppMarker:
					if !markerOK(app, spec, now) {
						fail("AppMarker admitted against its marker")
					}
				case GateModeTiers:
					primaryMissing := false
					for i, tier := range spec.Tiers {
						if tier.Camp == CampLeaderlessGeoNative {
							if !obs[i].AnyInstanceReady {
								fail("leaderless tier admitted with no local instance")
							}
							continue
						}
						if !markerOK(obs[i], spec, now) {
							fail("tier admitted against its marker")
						}
						if !obs[i].PrimaryReady {
							primaryMissing = true
						}
					}
					if primaryMissing {
						if !d.Holding {
							fail("admitted without a primary and not marked as holding")
						}
						if !admitted {
							fail("a closed site was opened by the grace")
						}
						if lossStart.IsZero() {
							lossStart = now
						}
						if grace := time.Duration(spec.PrimaryLossGraceSeconds) * time.Second; now.Sub(lossStart) >= grace {
							fail("held past the grace")
						}
					} else if d.Holding {
						fail("holding with every primary present")
					}
				default:
					fail("closed or unknown mode admitted")
				}
			}
			if !d.Holding {
				lossStart = time.Time{}
			}
			admitted = d.Admit
		}
	}
}
