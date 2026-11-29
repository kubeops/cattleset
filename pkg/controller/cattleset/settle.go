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
	"time"

	"kubeops.dev/cattleset/pkg/controller/gate"
)

// ReasonSettling is a site's admission reason on the hub while its last report
// predates a move of a Lease its gate follows.
const ReasonSettling = "Settling"

// holdAdmissionSettling is the rollout hold reason while any site's admission
// report predates such a move.
const holdAdmissionSettling = "AdmissionSettling"

// markerClockSkew mirrors the gate agent's tolerance for a marker stamped in
// another DC: Lease times and heartbeats come from different clocks.
const markerClockSkew = 10 * time.Second

// gateLeases are the Leases a gate's admission follows: each tier's Lease, or the
// herd's own Lease in AppMarker mode. A leaderless tier follows no Lease.
func gateLeases(spec *gate.GateSpec) []string {
	if spec == nil {
		return nil
	}
	switch spec.Mode {
	case gate.GateModeAppMarker:
		if spec.AppLease != "" {
			return []string{spec.AppLease}
		}
	case gate.GateModeTiers:
		var out []string
		for _, t := range spec.Tiers {
			if t.Camp != gate.CampLeaderlessGeoNative && t.Lease != "" {
				out = append(out, t.Lease)
			}
		}
		return out
	}
	return nil
}

// settleAdmission corrects the hub's view of admission for the lag of OCM status
// feedback (design Section 4): a site's report reaches the hub up to one work
// agent sync period late, so right after a gated Lease moves the old site can
// still read as admitted and the new one as not, and both would steer the GSLB
// primary, the rollout order, and servingDCs.
//
// A gated Lease that moved at Acquired forces every other site's agent to revoke
// within the marker window (the marker either names the new DC or goes stale), so
// a report whose heartbeat is older than Acquired + window + skew is from before
// the move. Such a report saying Admitted on a site the Lease no longer names is
// discounted. A newer report is trusted as is, so a break-glass override, which
// admits against the Lease, still shows.
//
// It returns true while any site's report predates the settle point: the
// rollout order cannot be trusted then and template propagation is held.
// Capacity is decided before this and keeps the raw reports, where reading a
// site as admitted only keeps pods.
func settleAdmission(views map[string]siteView, spec *gate.GateSpec, leases map[string]LeaseObservation) bool {
	names := gateLeases(spec)
	if len(names) == 0 {
		return false
	}
	window := gate.EffectiveMaxAge(*spec) + markerClockSkew
	unsettled := false
	for _, name := range names {
		obs, ok := leases[name]
		if !ok || !obs.HolderKnown() || obs.Acquired.IsZero() {
			continue
		}
		settleAt := obs.Acquired.Add(window)
		for site, v := range views {
			if !v.Healthy || v.HeartbeatStale || v.Feedback.heartbeat.IsZero() || !v.Feedback.heartbeat.Before(settleAt) {
				continue
			}
			unsettled = true
			if v.Admitted && site != obs.Holder {
				v.Admitted = false
				v.AdmissionReason = ReasonSettling
				views[site] = v
			}
		}
	}
	return unsettled
}
