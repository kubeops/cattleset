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
	"sort"
	"strings"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"
	petsetapi "kubeops.dev/petset/apis/apps/v1"
)

// The standby canary (topology.standbyCanary).
//
// A pilot-light standby (standbyReplicas 0) has no pods, so a rollout reads it as
// converged the moment its Deployment carries the new template, and the serving
// site takes a template that nothing has ever run. With standbyCanary the standby
// is judged at one replica instead: it runs one pod of the new template, held
// unadmitted, and the serving site waits until that pod is available. A bad image
// then stops at the standby, where Progressing reports ProgressDeadlineExceeded,
// and the serving site is never touched.
//
// Nothing about it is stored outside what the controller already reads:
//
//   - whether a canary is wanted comes from the spoke's feedback and the hub
//     ManifestWork (a rollout is pending somewhere, this standby sits at zero, and
//     no site has proven the revision), so a restart or a leader change decides
//     the same thing;
//   - what has been proven is persisted in status.sites[].provenRevision before the
//     canary is taken down: the pass that first sees the pod available keeps it
//     running and records the proof, and the next pass returns the standby to zero.
//     A proof lost with the status is only a canary run again.
//
// Capacity and admission are never held for it. A failover or a switchover makes
// the standby an Active site, which is no canary, and the herd's normal count and
// gate apply in that same pass. The canary has no HPA (an HPA cannot hold a
// Deployment at zero, and the canary is not to scale) and its Service gate is
// rendered Closed, so it receives no traffic even when the data tier would admit
// a standby (a leaderless tier does).

// wantCanaries returns the standby Member sites that must run a canary for the
// template they are rolling to. rollSites is the rollout view with the posture
// counts, before a canary count is applied.
func wantCanaries(cs *api.CattleSet, mode api.CattleMode, sites []SiteDesired, views map[string]siteView, rollSites []rolloutSite) map[string]bool {
	if !cs.StandbyCanaryEnabled() || mode != api.CattleModeActivePassive || cs.Spec.RolloutOrder == api.CattleRolloutParallel {
		return nil
	}
	byCluster := make(map[string]rolloutSite, len(rollSites))
	for _, rs := range rollSites {
		byCluster[rs.ClusterName] = rs
	}

	// A rollout is pending when a site's ManifestWork, or the Deployment the spoke
	// reports, carries a revision other than the one wanted. A site with no
	// ManifestWork yet is being created, not rolled: nothing to protect.
	pending := false
	for _, rs := range rollSites {
		v := views[rs.ClusterName]
		if v.ManifestWork == nil {
			continue
		}
		if hub := v.hubRevision(); hub != "" && hub != rs.TargetRevision {
			pending = true
		}
		if rs.CurrentRevision != "" && rs.CurrentRevision != rs.TargetRevision {
			pending = true
		}
	}
	if !pending {
		return nil
	}

	var out map[string]bool
	for _, site := range sites {
		rs := byCluster[site.ClusterName]
		switch {
		case site.Role != petsetapi.DCRoleMember, site.Posture != api.CattlePostureStandby, site.Replicas != 0:
			continue
		case rs.Unreachable:
			// A DC that has been down for minutes cannot prove anything, and the
			// rollout already steps past it.
			continue
		case revisionProven(cs, rs.TargetRevision):
			continue
		}
		if out == nil {
			out = map[string]bool{}
		}
		out[site.ClusterName] = true
	}
	return out
}

// revisionProven reports whether any site has recorded the revision as proven.
// It reads the status of the previous pass: a proof in hand this pass is not
// acted on until it is written, so the canary pod, which is the evidence, is not
// taken down before the proof is persisted.
func revisionProven(cs *api.CattleSet, revision string) bool {
	if revision == "" {
		return false
	}
	for _, s := range cs.Status.Sites {
		if s.ProvenRevision == revision {
			return true
		}
	}
	return false
}

// siteProvesRevision reports whether a site, as the spoke reports it now, runs its
// target revision with at least one available pod and none of an older one. That
// is a template that has run, whatever the site's count.
func siteProvesRevision(rs rolloutSite) bool {
	return rs.CurrentRevision != "" && rs.CurrentRevision == rs.TargetRevision &&
		rs.Updated >= 1 && rs.Available >= 1 && rs.Replicas <= rs.Updated
}

// provenRevisions is each Member site's proven revision for the next status: what
// the previous status holds, advanced by what the spoke reports now. It returns
// the clusters whose proof is new this pass.
func provenRevisions(cs *api.CattleSet, rollout []rolloutSite) (proven map[string]string, fresh []string) {
	proven = map[string]string{}
	if !cs.StandbyCanaryEnabled() {
		return proven, nil
	}
	for _, s := range cs.Status.Sites {
		if s.ProvenRevision != "" {
			proven[s.ClusterName] = s.ProvenRevision
		}
	}
	for _, rs := range rollout {
		if siteProvesRevision(rs) && proven[rs.ClusterName] != rs.TargetRevision {
			proven[rs.ClusterName] = rs.TargetRevision
			fresh = append(fresh, rs.ClusterName)
		}
	}
	sort.Strings(fresh)
	return proven, fresh
}

// closedGate is the gate spec rendered for a canary site: never admit.
func closedGate(spec *gate.GateSpec) *gate.GateSpec {
	c := *spec
	c.Mode = gate.GateModeClosed
	c.Tiers = nil
	c.AppLease = ""
	return &c
}

// canaryMessage names the canary sites for the Progressing condition.
func canaryMessage(canary map[string]bool) string {
	if len(canary) == 0 {
		return ""
	}
	names := make([]string, 0, len(canary))
	for c := range canary {
		names = append(names, c)
	}
	sort.Strings(names)
	return "; standby canary: running one replica of the new template in " + strings.Join(names, ", ") + " before the serving site takes it"
}
