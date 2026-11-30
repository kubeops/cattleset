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
	"strings"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	// postureFlipsTotal counts primary-DC (holder) changes realized per herd.
	postureFlipsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cattleset_posture_flips_total",
		Help: "Total number of primary-DC posture flips realized, per CattleSet.",
	}, []string{"namespace", "name"})

	// observeToConvergeSeconds measures the time from a holder change to the
	// herd reporting PostureConverged.
	observeToConvergeSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "cattleset_observe_to_converge_seconds",
		Help:    "Seconds from a Lease holder change to PostureConverged, per CattleSet.",
		Buckets: prometheus.ExponentialBuckets(1, 2, 10),
	}, []string{"namespace", "name"})

	// siteReady is the per-site ready replica gauge.
	siteReady = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cattleset_site_ready_replicas",
		Help: "Ready replicas per site, per CattleSet.",
	}, []string{"namespace", "name", "cluster"})

	// siteDesired is the per-site desired replica gauge.
	siteDesired = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cattleset_site_desired_replicas",
		Help: "Desired replicas per site, per CattleSet.",
	}, []string{"namespace", "name", "cluster"})
)

var (
	siteAdmitted = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cattleset_site_admitted",
		Help: "1 when the hub sees the site's Service admitting traffic (a report older than a gated Lease move does not count), else 0.",
	}, []string{"namespace", "name", "cluster"})

	siteHealthy = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cattleset_site_healthy",
		Help: "1 when the site's ManifestWork is applied and available and its cluster is healthy, else 0. An unhealthy site reports nothing ready or admitted.",
	}, []string{"namespace", "name", "cluster"})

	siteHeartbeatAge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cattleset_site_gate_heartbeat_age_seconds",
		Help: "Seconds since the gate agent's last heartbeat on the site's Service, as the hub sees it (OCM feedback adds up to about 60 s). -1 when the site has none.",
	}, []string{"namespace", "name", "cluster"})

	servingDCs = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cattleset_serving_dcs",
		Help: "Number of sites admitting traffic. 0 for longer than a failover takes means the application is down everywhere.",
	}, []string{"namespace", "name"})

	rolloutHeld = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cattleset_rollout_held",
		Help: "1 while template propagation is held, by reason (Paused, SwitchoverInProgress, DependencyMoving, AdmissionSettling).",
	}, []string{"namespace", "name", "reason"})

	rolloutFailed = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cattleset_rollout_failed",
		Help: "1 while a site's rollout is past its progress deadline (Progressing=False, ProgressDeadlineExceeded).",
	}, []string{"namespace", "name"})

	sitesBehind = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cattleset_sites_behind_revision",
		Help: "Number of Member sites not yet on the current pod-template revision.",
	}, []string{"namespace", "name"})

	conditionStatus = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cattleset_condition",
		Help: "1 for the status a condition currently has (true, false or unknown), 0 for the others.",
	}, []string{"namespace", "name", "condition", "status"})
)

func init() {
	metrics.Registry.MustRegister(postureFlipsTotal, observeToConvergeSeconds, siteReady, siteDesired,
		siteAdmitted, siteHealthy, siteHeartbeatAge, servingDCs, rolloutHeld, rolloutFailed, sitesBehind, conditionStatus)
}

// herdVecs are the gauge vectors that carry a namespace and name, so a herd's
// series can be dropped together.
func herdVecs() []*prometheus.GaugeVec {
	return []*prometheus.GaugeVec{
		siteReady, siteDesired, siteAdmitted, siteHealthy, siteHeartbeatAge,
		servingDCs, rolloutHeld, rolloutFailed, sitesBehind, conditionStatus,
	}
}

// forgetHerdMetrics drops every series of a herd that no longer exists, so a
// deleted CattleSet does not keep reporting its last values.
func forgetHerdMetrics(namespace, name string) {
	for _, v := range herdVecs() {
		v.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "name": name})
	}
	postureFlipsTotal.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "name": name})
	observeToConvergeSeconds.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "name": name})
}

// recordHerdMetrics publishes what a herd's status says, so the state an operator
// reads with kubectl is also what an alert can fire on. Sites and held reasons
// are cleared first: a site that left the placement, or a hold that ended, must
// not linger at its last value.
func recordHerdMetrics(cs *api.CattleSet, now time.Time, hold string, behind int) {
	ns, name := cs.Namespace, cs.Name
	for _, v := range []*prometheus.GaugeVec{siteReady, siteDesired, siteAdmitted, siteHealthy, siteHeartbeatAge, rolloutHeld, conditionStatus} {
		v.DeletePartialMatch(prometheus.Labels{"namespace": ns, "name": name})
	}
	for _, s := range cs.Status.Sites {
		if s.Role != petsetapi.DCRoleMember {
			continue
		}
		siteReady.WithLabelValues(ns, name, s.ClusterName).Set(float64(s.Ready))
		siteDesired.WithLabelValues(ns, name, s.ClusterName).Set(float64(s.Desired))
		siteAdmitted.WithLabelValues(ns, name, s.ClusterName).Set(boolFloat(s.Admitted))
		siteHealthy.WithLabelValues(ns, name, s.ClusterName).Set(boolFloat(s.Healthy))
		age := -1.0
		if s.ObservedAt != nil {
			age = now.Sub(s.ObservedAt.Time).Seconds()
		}
		siteHeartbeatAge.WithLabelValues(ns, name, s.ClusterName).Set(age)
	}
	servingDCs.WithLabelValues(ns, name).Set(float64(len(cs.Status.ServingDCs)))
	sitesBehind.WithLabelValues(ns, name).Set(float64(behind))
	if hold != "" {
		rolloutHeld.WithLabelValues(ns, name, hold).Set(1)
	}
	failed := false
	for _, c := range cs.Status.Conditions {
		for _, st := range []metav1.ConditionStatus{metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionUnknown} {
			conditionStatus.WithLabelValues(ns, name, c.Type, strings.ToLower(string(st))).Set(boolFloat(c.Status == st))
		}
		if c.Type == api.ConditionProgressing && c.Reason == reasonProgressDeadlineExceeded {
			failed = true
		}
	}
	rolloutFailed.WithLabelValues(ns, name).Set(boolFloat(failed))
}

func boolFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
