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
| Rolling update across sites | Standby first, serving last; a bad image stops at the standby and is reported `ProgressDeadlineExceeded` (verified). |
| `paused`, restart through a pod-template change | Verified. `kubectl rollout` verbs do not apply to a CattleSet. |
| Scale (`kubectl scale cattleset`, `spec.replicas`) | Verified, both ways. `status.replicas` is the total across sites. |
| Config change rolls the pods | `spec.rolloutOnSyncChange` (verified: 0 failed requests with maxSurge 1, maxUnavailable 0). |
| Autoscaling | `spec.autoscaling` renders an HPA per site whose floor follows the posture (verified: floors, ignoring replicas, the floor moving on a failover). CPU-driven scaling needs metrics-server on the spokes (not verified: the lab has none). |
| PodDisruptionBudget | One per site, configurable with `spec.disruptionBudget`; never allows zero disruptions by default (verified). |
| Service | `spec.traffic.service`: type (ClusterIP, NodePort, LoadBalancer), annotations, labels, session affinity, external traffic policy (verified for NodePort, with traffic through it). |
| Routes | HTTPRoute and Gslb, opt-in per spoke (the OCM work agent needs a grant). |
| Per-site differences | `sitePatches` (verified: a per-site env value). |
| ConfigMap, Secret, ServiceAccount on every site | `spec.syncResources` (verified). |
| Database-free, active-active herds | `topology.mode: ActiveActive` with no data-tier dependency (verified: both DCs serve, rolling update with 0 failed requests). |
| Two tiers | A frontend calling a gated backend in the same DC (verified). |

Not supported: a second or headless Service; any synced kind other than ConfigMap, Secret and ServiceAccount (no
NetworkPolicy, RBAC, PVC, ExternalSecret, ServiceMonitor); rollout history and undo (revert the spec); cross-DC calls
between applications.

## What you must provide

- **Synchronised clocks across all DCs and the hub.** On the lab a spoke's VM clock drifted 112 s behind during a
  failover test: the hub treated the running DC as down, `MarkerStale` kept its gate closed, and the database could not
  promote. `SitesHealthy` names this case; fix the clock (chronyc makestep, or restart the time service).
- **Healthy storage under the data tier.** After a network drop to a node, Longhorn left both Postgres pods of the
  surviving DC `Running` with an unreadable data directory (stale mount); nothing restarted them and the database had no
  primary for 37 minutes until the pods were deleted. This is outside CattleSet, but it is the failure that decides
  whether a failover is seamless.
- metrics-server on the spokes if you use CPU autoscaling; dr-controlplane on every spoke; OCM; petset's CRDs.
- Prometheus scraping the hub controller and every spoke's gate agent, and the rules in `deploy/alerts.yaml`.

## What to expect when a DC fails

Measured on the lab, always with the database fencing writes:

| Event | Write outage | Lost acknowledged writes | Both DCs answering |
|---|---|---|---|
| Planned database switchover (several runs) | 8 to 12 s | 0 | never |
| VM stopped (several runs, no storage or clock fault) | 75 to 88 s | 0 | never |

The hub's `servingDCs` is empty for a minute or two around a move and never lists two DCs for a gated herd. A
restarted spoke keeps its last admission until its gate agent runs again (14 to 47 s measured with the old 15 s
leader lease; a gate agent alone now uses a 6 s lease). The database refused the writes in every case.

## What your application must do

- Retry, with idempotent writes: a failover is seconds to about a minute of errors.
- Treat a revoked site's pods as draining. Closing a Service stops **new** connections only; an established keep-alive
  connection keeps reaching the pod until it closes (seen on the lab for hours). Pods carry
  `apps.k8s.appscode.com/serving=false|true`; close long-lived connections when it turns false.
- Reconnect to the database through the local Service name after a move; do not cache the primary's address.

## Operating it

Conditions on the CattleSet: `Available`, `Progressing` (`RolloutHeld`, `RollingOut`, `ProgressDeadlineExceeded`,
`Converged`), `Admitted`, `SitesHealthy` (names each unhealthy site and why), `GateAgentStale`, `DataTierStalled`,
`CapacityHeld`, `DependenciesSynced`. The same state is exported as metrics (`cattleset_*`).

| Symptom | Look at |
|---|---|
| No DC serving for minutes | `DataTierStalled`, the data tier's FailoverGroup, the gate agents (`cattleset_gate_admitted{reason}`), `SitesHealthy`. |
| `SitesHealthy` False: "health Lease expired" while the DC runs | The DC's clock. |
| Gate agent silent | `cattleset_gate_last_evaluation_timestamp_seconds`; also fires on clock skew. |
| Rollout stuck | `Progressing` reason, `cattleset_rollout_held{reason}`, the site's ManifestWork conditions (an apply conflict shows there). |
| Database has no primary, pods Running | The pods' data directory (`ls /var/pv/data`); delete pods with a stale mount. |

## Not verified

Gate takeover after a hard crash with the 6 s lease; CPU-driven HPA scaling; LoadBalancer Services; the
application-group planned move (needs dr-controlplane#14 and petset#66 deployed); behaviour at scale or over a long soak.
