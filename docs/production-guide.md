# Running applications on CattleSet

What runs well, what does not, what you must provide, and what to expect when a DC fails. Everything marked
"verified" was run on the lab (2 spokes, 1 hub, KubeDB Postgres with DC-DR) in November 2026.

## Fit

CattleSet runs a **stateless application** across the data centers of a PlacementPolicy, as one object. With
`distributed: false` it is a Deployment. With `distributed: true` it renders one Deployment per Member DC and opens
or closes each DC's Service from the state of the data tiers it depends on (`FailoverGroup.dependsOn`), spoke-locally.

It is not for stateful workloads (use PetSet), batch jobs, or services that call each other across DCs: a tier and
everything it calls synchronously are admitted in the same DC.

## What is supported

| Deployment feature | Status |
|---|---|
| Pod template, replicas, selector, strategy (maxSurge, maxUnavailable), minReadySeconds, revisionHistoryLimit, progressDeadlineSeconds, paused | Copied field for field into each site's Deployment (verified: every field reached both sites). |
| Probes, init containers, env, envFrom, secrets and ConfigMaps as env or files, downward API, resources, security context, topology spread | Part of the pod template (verified in running pods on both sites). |
| Rolling update across sites | Standby first, serving last; a bad image stops at the standby and is reported `ProgressDeadlineExceeded` (verified). A DC that has been down for more than 5 minutes no longer holds the rollout back: the serving site takes the template, and the down DC takes it when it returns (still closed until its marker says otherwise). |
| `paused`, restart through a pod-template change | Verified. `kubectl rollout` verbs do not apply to a CattleSet; see the next row. |
| Rollout history and undo | The hub records each pod template as a ControllerRevision (trimmed to `revisionHistoryLimit`). `cattleset rollout history NAME` and `cattleset rollout undo NAME [--to-revision N]` (also `kubectl cattleset ...` when installed as `kubectl-cattleset`) replace the template like `kubectl rollout undo deployment`, change cause included. Verified: a template change and its undo both rolled site by site with 0 failed requests. With GitOps, revert in Git instead. |
| Scale (`kubectl scale cattleset`, `spec.replicas`) | Verified, both ways. `status.replicas` is the total across sites. |
| Config change rolls the pods | `spec.rolloutOnSyncChange` (verified: 0 failed requests with maxSurge 1, maxUnavailable 0). |
| Autoscaling | `spec.autoscaling` renders an HPA per site whose floor follows the posture (verified: floors, ignoring replicas, the floor moving on a failover). CPU-driven scaling needs metrics-server on the spokes (not verified: the lab has none). |
| PodDisruptionBudget | One per site, configurable with `spec.disruptionBudget`; never allows zero disruptions by default (verified). |
| Service | `spec.traffic.service`: type (ClusterIP, NodePort, LoadBalancer), annotations, labels, session affinity, external traffic policy (verified for NodePort, with traffic through it). |
| Routes | HTTPRoute and Gslb, opt-in per spoke (the OCM work agent needs a grant). |
| Per-site differences | `sitePatches` (verified: a per-site env value). |
| ConfigMap, Secret, ServiceAccount, Role, RoleBinding, NetworkPolicy on every site | `spec.syncResources` (verified: copies reach both sites in about a second and are removed when dropped from the list). A Role or RoleBinding is accepted only from a user who may create one in the namespace (verified: refused for a user who may edit the CattleSet but not create RoleBindings). A RoleBinding that binds a Role is copied only when that Role is listed too, so every spoke binds the hub's Role and not a different one of the same name (`DependenciesSynced` False, reason `CopyRefused`, otherwise). |
| Database-free, active-active herds | `topology.mode: ActiveActive` with no data-tier dependency (verified: both DCs serve, rolling update with 0 failed requests). |
| Two tiers | A frontend calling a gated backend in the same DC (verified). |

Not supported: a second or headless Service; syncing a PVC (a bound claim cannot be copied to another DC),
ExternalSecret or ServiceMonitor; cross-DC calls between applications.

## What you must provide

- **Synchronised clocks across all DCs and the hub.** On the lab a spoke's VM clock drifted 112 s behind during a
  failover test: the hub treated the running DC as down, `MarkerStale` kept its gate closed, and the database could not
  promote. `SitesHealthy` names this case; fix the clock (chronyc makestep, or restart the time service).
- **Healthy storage under the data tier.** After a network drop to a node, Longhorn left both Postgres pods of the
  surviving DC `Running` with an unreadable data directory (stale mount); nothing restarted them and the database had no
  primary for 37 minutes until the pods were deleted. This is outside CattleSet, but it is the failure that decides
  whether a failover is seamless.
- metrics-server on the spokes if you use CPU autoscaling; dr-controlplane on every spoke; OCM; petset's CRDs.
- **Matching dr-controlplane and petset versions.** A dr-controlplane that asks application groups to follow their
  database needs the FailoverGroup CRD with `status.members[].handoffTo` (petset#66). With an older CRD (seen on the
  lab), the application keeps serving from the database's DC, but its group's Lease stays on the old DC and the group
  stays `WaitingForMembers`; CattleSet reports `HandoffUnsupported` and does not let the stuck switchover hold
  rollouts.
- Prometheus scraping the hub controller and every spoke's gate agent, and the rules in `deploy/alerts.yaml`.

## What to expect when a DC fails

Measured on the lab, always with the database fencing writes:

| Event | Write outage | Lost acknowledged writes | Both DCs answering |
|---|---|---|---|
| Planned database switchover (6 runs, one during a rolling update) | 7 to 26 s (23 s with the rollout) | 0 | never |
| VM stopped (several runs, no storage or clock fault) | 75 to 88 s | 0 | never |

A rolling update started before a database switchover pauses while the database moves and resumes once its group is
Steady (verified: converged on both sites about 75 s after the move). The hub's `servingDCs` is empty for a minute or two around a move and never lists two DCs for a gated herd. A
restarted spoke keeps its last admission until its gate agent runs again (14 to 47 s measured with the old 15 s
leader lease; a gate agent alone now uses a 6 s lease, and closes a Service it finds open and not admitted without
waiting for the lease). A whole DC that comes back from a power loss can still attract traffic, through a provider that
announces a shared address from persisted endpoints (Cilium), for the 4 to 8 s before any pod of the DC can run (and the endpoint controller
of its control plane, 2 to 8 s more): see design/09, Limits. The database refused the writes in every case.

## Choosing a standby size

`standbyReplicas` trades cost for failover time. `design/` has the five architectures with manifests. Things to know before you pick one:

- With `standbyReplicas: 0` (pilot light) a rollout has no canary in the standby DC: the standby converges trivially, so a bad image meets the serving DC first. Use `standbyReplicas: 1` if you need that protection and your pod can start without the database.
- Set `admission.minReadyReplicas` on a warm or pilot-light herd. Without it a promoted site is admitted with no pods.
- Standby pods must pass readiness without a writable database; the gate, not readiness, keeps traffic out of the standby.
- A Deployment created by an older controller with `spec.autoscaling` may lose its replica count on a rollout until its HPA has written the scale once.
- Two herds that sync the same ConfigMap work; the `herd` label on the object shows the last writer.

## What your application must do

- Retry, with idempotent writes: a failover is seconds to about a minute of errors, and a request that timed out may
  still have committed (4 such rows in one switchover run on the lab, none lost among 2171 acknowledged).
- Treat a revoked site's pods as draining. Closing a Service stops **new** connections only; an established keep-alive
  connection keeps reaching the pod until it closes (seen on the lab for hours). Pods carry
  `apps.k8s.appscode.com/serving=false|true`; close long-lived connections when it turns false.
- Reconnect to the database through the local Service name after a move; do not cache the primary's address.

## Operating it

Metrics: the hub (Service `cattleset`) and each spoke's gate agent (Service `cattleset-gate-agent`) serve
`/metrics` over HTTPS on 8443 with a self-signed certificate. Every scrape is authenticated and authorized: bind the
ClusterRole `cattleset-metrics-reader` to Prometheus's ServiceAccount on the hub and on each spoke, and load
`deploy/alerts.yaml` into the Prometheus of each. Only the gate agent's leader exports gate metrics;
`CattleSetGateAgentDown` watches the scrape itself, so it fires when no agent pod is left.

Conditions on the CattleSet: `Available`, `Progressing` (`RolloutHeld`, `RollingOut`, `ProgressDeadlineExceeded`,
`Converged`), `Admitted`, `SitesHealthy` (names each unhealthy site and why), `GateAgentStale`, `DataTierStalled`,
`CapacityHeld`, `DependenciesSynced`, `AdoptionComplete`. The same state is exported as metrics (`cattleset_*`).

| Symptom | Look at |
|---|---|
| No DC serving for minutes | `DataTierStalled`, the data tier's FailoverGroup, the gate agents (`cattleset_gate_admitted{reason}`), `SitesHealthy`. |
| `SitesHealthy` False: "health Lease expired" while the DC runs | The DC's clock. |
| Gate agent silent | `cattleset_gate_last_evaluation_timestamp_seconds`; also fires on clock skew. `CattleSetGateAgentDown` when no agent pod is up at all. |
| `DependenciesSynced` False, `CopyRefused` | A synced RoleBinding binds a Role that is not in `syncResources`; list the Role too. |
| Rollout stuck | `Progressing` reason, `cattleset_rollout_held{reason}`, the site's ManifestWork conditions (an apply conflict shows there). |
| Database has no primary, pods Running | The pods' data directory (`ls /var/pv/data`); delete pods with a stale mount, one at a time (seen twice on the lab after a node network drop; each pod came back about 4 minutes after deletion and the DC promoted). |
| Group `WaitingForMembers` after a failover, event `HandoffUnsupported` | Upgrade petset's FailoverGroup CRD (see "What you must provide"). |

## Not verified

A hub outage was verified (5 min 44 s without the hub controller: admission unchanged on both spokes, 0 errors on the
serving site, caught up in about 20 s), and so was a stopped gate agent on the standby site (it stays closed; the hub
reports `GateAgentStale` naming the site after the 3 minute heartbeat bound).

Gate takeover after a hard crash with the 6 s lease; CPU-driven HPA scaling; LoadBalancer Services; the
application-group planned move (needs dr-controlplane#14 and petset#66 deployed); behaviour at scale or over a long soak.
