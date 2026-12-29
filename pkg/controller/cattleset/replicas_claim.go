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
	"fmt"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"

	apiworkv1 "open-cluster-management.io/api/work/v1"
)

// The replicas ownership move.
//
// An autoscaled site's Deployment is applied by the OCM work agent with
// server-side apply and an ignore rule on spec.replicas, so the HPA owns the
// count. Released work agents (v1.3.1, v1.4.0) honor the rule by leaving the field
// out of the payload. That is harmless only when some other manager owns the field:
// a server-side apply removes a field its manager owned and stopped sending, and
// the API server then defaults replicas to 1. A Deployment that the previous
// controller created through that path is owned by the work agent's apply entry
// alone, until an HPA writes the scale once (which hands the field to the
// autoscaler's entry). Until then any template or label change resets the site to
// one pod. Reproduced on OCM v1.4.0: 3 replicas became 1 on the next template change.
//
// An update that writes an unchanged value does not make its writer an owner, so
// the move is a server-side apply by a second manager, the claim manager, that
// sends spec.replicas with the live value. Both appliers then own the field with
// the same value, and the work agent's later payloads, which leave it out, no
// longer remove it. The claim manager must own nothing else: a field that it
// co-owned could never be removed by a later template change (a removed env var
// would stay), so the claim strategy ignores every other field of the Deployment
// (claimIgnorePaths, pinned against the Deployment spec by a test).
//
// The state is all on the hub ManifestWork and in its status feedback, so a
// controller restart or a leader change resumes the move, and every site moves on
// its own:
//
//   - the annotation ReplicasOwnerAnnotation holds the UID of the spoke Deployment
//     that is known to be safe, so a Deployment that is deleted and created again
//     is checked again;
//   - the claim is confirmed by the feedback, never assumed: the work agent
//     reports whether the claim manager's entry exists in the Deployment's
//     managedFields;
//   - until the live count and the UID have been reported, the Deployment's
//     manifest is frozen as it is, because any change to it is an apply that would
//     take the field away;
//   - a claim that is not confirmed within replicasClaimTimeout is given up with a
//     warning event (the OCM version may not report managedFields), and the site
//     falls back to the previous behavior rather than holding its rollouts for good.

// replicasPhase is how a site's Deployment is applied.
type replicasPhase int

const (
	// replicasPlain: the site has no pods, or no autoscaler. The Update strategy
	// writes the count.
	replicasPlain replicasPhase = iota
	// replicasIgnore: server-side apply with the ignore rule on spec.replicas.
	replicasIgnore
	// replicasClaim: server-side apply by the claim manager, sending only the live
	// count (every other field is ignored).
	replicasClaim
)

// replicasClaimTimeout bounds the claim: past it the move is given up.
const replicasClaimTimeout = 10 * time.Minute

// claimIgnorePaths is every field of a Deployment that the claim manager must not
// own. DeploymentSpec has these fields besides replicas, and TestClaimIgnoresEveryOtherField
// fails when a new Kubernetes release adds one.
var claimIgnorePaths = []string{
	"$.spec.selector",
	"$.spec.template",
	"$.spec.strategy",
	"$.spec.minReadySeconds",
	"$.spec.revisionHistoryLimit",
	"$.spec.paused",
	"$.spec.progressDeadlineSeconds",
	"$.metadata.labels",
	"$.metadata.annotations",
}

// claimUpdateStrategy applies the Deployment as the claim manager. Force: the
// count is the live one, so a conflict with the work agent's own entry is not a
// disagreement.
func claimUpdateStrategy() *apiworkv1.UpdateStrategy {
	return &apiworkv1.UpdateStrategy{
		Type: apiworkv1.UpdateStrategyTypeServerSideApply,
		ServerSideApply: &apiworkv1.ServerSideApplyConfig{
			Force:        true,
			FieldManager: api.ReplicasClaimManager,
			IgnoreFields: []apiworkv1.IgnoreField{{
				Condition: apiworkv1.IgnoreFieldsConditionOnSpokePresent,
				JSONPaths: claimIgnorePaths,
			}},
		},
	}
}

// claimInput is what the decision reads: the hub ManifestWork's annotations and
// the spoke's feedback.
type claimInput struct {
	// Owner and Since are the two annotations of the ManifestWork.
	Owner string
	Since time.Time
	// FB is the feedback of the site's Deployment. It is the zero value, and Healthy
	// false, while the site cannot be read.
	FB      siteFeedback
	Healthy bool
	// Floor is the count the controller wants the site at (its HPA floor).
	Floor int32
	Now   time.Time
}

// claimDecision is what the next ManifestWork must carry.
type claimDecision struct {
	Phase replicasPhase
	// Freeze keeps the Deployment manifest exactly as the ManifestWork has it.
	Freeze bool
	// Replicas is the count the claim sends (the live one), set in replicasClaim.
	Replicas int32
	// Owner and Since are the annotation values to write; "" removes one.
	Owner string
	Since string
	// Event, when set, is a one-time notice for the herd.
	EventType, EventReason, EventMessage string
}

// decideReplicasClaim moves a live autoscaled site's Deployment through
// wait, claim and safe. It is pure: every input is read from the hub.
func decideReplicasClaim(in claimInput) claimDecision {
	owner := in.Owner
	switch {
	case owner == api.ReplicasOwnerUnverified:
		return claimDecision{Phase: replicasIgnore, Owner: owner}
	case owner != "" && !in.Healthy:
		// The instance cannot be read right now; the marker was written for one that
		// was, and losing it would repeat the move for nothing.
		return claimDecision{Phase: replicasIgnore, Owner: owner}
	case owner != "" && owner == in.FB.uid:
		return claimDecision{Phase: replicasIgnore, Owner: owner}
	}

	since := in.Since
	if since.IsZero() {
		since = in.Now
	}
	if !in.Healthy {
		// Only time in which the site could be read counts toward the timeout: a DC
		// that is down for an hour during the upgrade must not come back already
		// given up on. The clock restarts at every pass the site cannot be read, so
		// it measures the readable stretch since, and the manifest stays frozen.
		return claimDecision{Phase: replicasIgnore, Freeze: true, Since: in.Now.UTC().Format(time.RFC3339)}
	}
	sinceStr := since.UTC().Format(time.RFC3339)
	if in.Now.Sub(since) > replicasClaimTimeout {
		return claimDecision{
			Phase: replicasIgnore, Owner: api.ReplicasOwnerUnverified,
			EventType: "Warning", EventReason: "ReplicasClaimUnverified",
			EventMessage: fmt.Sprintf("the work agent did not confirm within %s that the autoscaler can keep the replica count of an existing Deployment; the site is applied as before, and a template change may reset it to one replica until the HPA has written the scale once", replicasClaimTimeout),
		}
	}

	fb := in.FB
	switch {
	case !in.Healthy || fb.uid == "" || !fb.hasSpecReplicas:
		// The count and the instance are not known yet: an apply now could take the
		// field away, so the manifest stays exactly as it is.
		return claimDecision{Phase: replicasIgnore, Freeze: true, Since: sinceStr}
	case fb.replicasClaimed:
		return claimDecision{
			Phase: replicasIgnore, Owner: fb.uid,
			EventType: "Normal", EventReason: "ReplicasClaimed",
			EventMessage: fmt.Sprintf("the autoscaler's replica count of a site's Deployment is now kept across template changes (Deployment %s)", fb.uid),
		}
	case fb.specReplicas < in.Floor:
		// A scale-up is under way (a failover raised the floor). The claim writes the
		// live count, and a stale one would scale the site down.
		return claimDecision{Phase: replicasIgnore, Freeze: true, Since: sinceStr}
	}
	return claimDecision{Phase: replicasClaim, Replicas: fb.specReplicas, Since: sinceStr}
}
