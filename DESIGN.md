# CattleSet design

CattleSet is the application layer of KubeDB's stretched-hub DC/DR design. It runs one stateless application across the data centers named by a `PlacementPolicy`, as one object with one spec, and it follows the failover of the databases the application writes to.

This is the one current design document. The reasoning behind it, the review that shaped it, and the proposals made to other repositories are kept with the DC/DR project notes (`projects/dc-dr/cattleset-refresh/` in the prompt library).

## 1. Principles

1. **Ordering comes from dr-controlplane, unchanged.** An application is its own FailoverGroup that `dependsOn` the groups of the databases it writes to. CattleSet takes part in that machinery. It never invents an ordering mechanism of its own.
2. **Admission is decided on the spoke, from local facts, and fails closed.** A site's Service gets endpoints only while the databases the application depends on are active and writable in that same cluster. No hub call is involved, and anything unreadable means unadmitted.
3. **Capacity is fail-static.** Missing information never scales a serving site down. Admission and capacity are different decisions and fail in opposite directions.
4. **The posture is derived, and only ever tightens by itself.** The spec declares both postures up front; a failover changes no field of it and so touches no Git.
5. **No new authority.** CattleSet never writes a Lease, a database object, or a FailoverGroup spec. It writes its own member entry in its own group's status.

## 2. Shape

```
                 hub (stretched; ManagedCluster "hub", Arbiter DC)
   +----------------------------------------------------------------+
   | dr-controlplane: topology controller, FailoverGroup controller |
   | KubeDB: PetSet controller, Postgres orchestrator               |
   | CattleSet hub controller (HA, leader elected)                  |
   |   renders ManifestWorks, reports its FailoverGroup member,     |
   |   honors switchover-to, requests the app Lease handoff         |
   +-------------+--------------------------------+-----------------+
                 | ManifestWork                   | ManifestWork
          spoke-1 (DC A)                    spoke-2 (DC B)
   +--------------------------+     +--------------------------+
   | ns orders (no slice)     |     | ns orders (no slice)     |
   |   Deployment             |     |   Deployment             |
   |   Service (gated)        |     |   Service (gated)        |
   | ns demo (DB, on slice)   |     | ns demo (DB, on slice)   |
   |   Service pg-docs        |     |   Service pg-docs        |
   |   DB pods (role label)   |     |   DB pods (role label)   |
   | dc-failover: markers     |     | dc-failover: markers     |
   | gate agent (2 replicas)  |     | gate agent (2 replicas)  |
   +--------------------------+     +--------------------------+
```

- **Decides** the Leases and the FailoverGroup ordering: dr-controlplane.
- **Follows**, on the hub: the CattleSet controller, for capacity, reporting and the planned handoff request.
- **Follows**, on each spoke: the gate agent, for admission only, from local objects only.

A stateless CattleSet's database path never uses KubeSlice. The application reaches its database through the database's own Service in the same cluster, so there is no cross-DC data path from the application, and a standby DC's application has no database to talk to. That is exactly what the gate encodes. The application therefore runs in its own namespace, not the database's: a pod in a slice namespace gets a slice address that any pod on the slice can connect to, so a database namespace on the slice lets a standby application write to the primary of the other DC (measured, `design/07-kubeslice.md`).

The application's own namespace may be on a slice, for application-to-application traffic across DCs. The gate does not reach that traffic by itself: a KubeSlice `ServiceExport` selects pods by label, not the Service, so an export that selects only the application label puts a closed site's pods into the slice's DNS answer. The export must also select `apps.k8s.appscode.com/serving: "true"`, the label the gate agent keeps on pods. CattleSet does not render the export (`traffic.export` stays removed): it is the platform team's object, like a mesh's, and the label already exists.

## 3. Modeling an application

```yaml
apiVersion: apps.k8s.appscode.com/v1
kind: FailoverGroup
metadata: { name: orders-app }
spec:
  dependsOn: [pg-docs]          # the database's own group
---
apiVersion: apps.k8s.appscode.com/v1
kind: PlacementPolicy
metadata: { name: orders-app-geo }
spec:
  clusterSpreadConstraint:
    distributionRules:           # the same Member and Arbiter DCs as the database
      - { clusterName: spoke-1, replicaIndices: [], role: Member }
      - { clusterName: spoke-2, replicaIndices: [], role: Member }
      - { clusterName: hub,     replicaIndices: [], role: Arbiter }
    failoverPolicy:
      mode: TwoDC
      failoverGroupRef: { name: orders-app }
```

- The user creates the FailoverGroup. The controller never writes its spec.
- A database an application gates on must have its own `failoverGroupRef`: `dependsOn` names groups, and the global scope has no group.
- The application's Member DCs must include wherever the database group can be active, or its group goes `Blocked`.
- The application must not be a member of the database's group; the controller flags that (`OrderingConfigured=False`, reason `AppSharesDataGroup`).
- `replicaIndices` is not meaningful for an application and is left empty. CattleSet does not call the PlacementPolicy validation that requires it for database Members.

## 4. Admission

The gate agent runs on every spoke. For each herd Service that carries the admission selector term, it decides from the gate spec the hub rendered into the Service annotation `apps.k8s.appscode.com/gate` and from local objects.

For a database `D` in group lease `L`, on spoke `S`:

| Check | Local source | Purpose |
|---|---|---|
| C1 active here | marker ConfigMap `dc-failover/<L>`: `activeDC == S`, `renewTime` within 30 s | The database fence's own rule. Closes the gate within 30 s of losing the coordination plane. |
| C2 not quiescing | marker `quiesce` does not name `S` | A planned switchover has frozen writes. |
| C3 writable here | the database's local Service has a ready endpoint; fallback: a Ready pod of the database with `kubedb.com/role=primary` | The database is serving at the address the application uses. |
| C4 break-glass | ConfigMap `dc-failover/<L>-override` exists on `S` | The operator forced this DC writable without the hub. The application follows. |

`admit = (C1 or C4) and C2 and C3`, for every tier.

- The marker alone is not enough: the Lease moves about 40 s before the database is writable. The role label or endpoint alone is not enough either: it outlives a stale marker by 30 to 60 s. Both are required.
- A marker renewed in the future by more than 10 s is distrusted, and the window can only shrink (`admission.markerMaxAge` above 30 s is rejected). `renewTime` is stamped in another DC and compared with the local clock, so NTP across DCs is a requirement.
- **Hysteresis.** Losing only C3 while the marker still names this DC is held for `admission.primaryLossGrace` (15 s by default), because a primary pod failure inside a DC is healed by local raft in 4 to 6 s and flapping the endpoints would also flap the drain label and the group's ready bit. Marker loss, another DC named, and quiesce are never graced. Recovery admits at once.
- **Camps.** What "active" means depends on the engine. Only Postgres is documented and tested. Leaderless engines (Cassandra, Weaviate, YugabyteDB) need only a local ready instance. Every other engine, including async-mirror and quorum engines and anything not in the table, gets the full set of checks. The default for an unknown kind is the restrictive one.
- **Draining.** On revoke the agent sets the pod label `apps.k8s.appscode.com/serving=false` on the herd's pods in that site (and `true` on admit) so an application can close long-lived sessions through the downward API. A pod created between two labeling passes carries no label until the next, so an absent label means unknown, never serving. No pod is restarted.

### What the gate guarantees

- While a gate agent runs on the spoke, admission fails closed: unknown means unadmitted. The Service is created with the unmatched selector term and applied with ServerSideApply and `ignoreFields` on `spec.selector`, so the agent is the selector's single writer.
- If no agent is running, the last admission state persists. After a node restart that state is stale for as long as it takes the agent to start and win the leader election: on the lab (VM stop drills, 2026-11-30) a restarted spoke kept admitting for 14 to 47 s while the other DC held the Lease, about 15 s of it waiting for the dead leader's lease. The database refuses the writes, but an app that serves reads from its local database does not notice. **The startup sweep** (`gate.Sweeper`) takes the lease out of the way of closing: from the moment a replica starts, leader or not, it reads the spoke directly (no informer, no lease) and closes every herd Service that is open while the same facts the leader uses say the site is not admitted, with the leader's own write (the selector term, the reason, the heartbeat, the drain label). Closing is the safe direction, so it needs no lease; opening still does, and the sweep never opens a Service, writes to one it leaves alone, or exports the leader's metrics. It settles each Service with one final decision and then stops looking at it, so two replicas never take a healthy site down by reading from two caches at every change; an admitted site is found admitted and not written to, so a restart, an upgrade or a leader change does not close a serving site (the primary-loss grace holds an open site that has lost only its primary, as for the leader). A read it cannot make still means unadmitted. **What it does not close:** a Service cannot be closed before an agent runs, and the agent is a pod, which does not run before the CNI, and closing a Service takes effect on its endpoints only when the endpoint controller runs. On the lab (Cilium, a whole DC stopped and started under load; 2 runs before the change and 5 after) the provider announced the shared address 13 to 16 s after the node started, from endpoints the API server had persisted as Ready, while the gate agent could first run at 17 to 24 s, when the CNI was ready. The sweep brought the close forward by the lease wait (6 to 8 s) and took the requests the returning site answered from 25 to 27 per affected client to none in all 5 runs. The route was held for 9.5 to 11.7 s instead of 14, not for less, because the returned control plane's endpoint controller removed the endpoints of the closed Service only when it started, 2 to 8 s after the close; the 4 to 8 s before any agent can run remain (design/09, Limits). A gate agent running alone defaults to a 6 s lease (4 s renew, 1 s retry; `--leader-election-lease-duration`, `--leader-election-renew-deadline`, `--leader-election-retry-period`), and both roles release the lease on a graceful stop, so a rollout or drain hands over at once. The hub controller keeps 15 s. Mitigation: two replicas with leader election and a PodDisruptionBudget, and a `GateAgentStale` condition when a site's heartbeat annotation goes silent. The agent re-evaluates every 5 s but rewrites the heartbeat only every 20 s (or when admission changes), so a steady site does not write to the API server, and through ManifestWork feedback to the hub, on every pass; the hub treats a heartbeat older than 180 s as stale (`--gate-heartbeat-stale-after`), and a site whose heartbeat is stale is not reported as admitted. The hub sees the heartbeat only through the OCM work agent's status feedback, which it syncs about every 60 s, so a healthy heartbeat looks up to that period plus 20 s old there (104 s measured on the lab); the bound must exceed that sum or the condition flaps with every agent running. The same lag means that right after a gated Lease moves, the old site's last report can still say admitted and the new site's can still say not. The hub reads the Lease's `acquireTime`: a report whose heartbeat is older than that plus the marker window and clock skew (30 s + 10 s, by when every other site's agent must have revoked) is from before the move, so an admitted report from a site the Lease no longer names is read as `Settling`, not admitted. A newer report is trusted as is, so a break-glass admission still shows. Until every site has reported after that point, template propagation is held (`AdmissionSettling`), since the rollout order would come from the stale view. Capacity keeps the raw reports: reading a site as admitted there only keeps pods.
- **Data safety never depends on the gate.** It rests on the database fence and on the database's local Service having no endpoints in a DC that is not active. The gate protects ordering and user experience: it keeps users from being routed to a site that cannot serve.

### What the hub renders

`mode` is `Tiers` (AND over the tiers), `AppMarker` (the herd's own marker must name this DC), or `Closed` (never admitted). A herd with nothing to depend on renders a Service with no admission term at all. An absent, unparsable, or unknown-version annotation, or `Tiers` with no tiers, all mean `Closed`. **No dependency members is never read as "nothing to wait for"**: it is also exactly what the controller sees before the database operator has reported, or when the FailoverGroup is missing, so those render `Closed`.

## 5. Posture

`topology.mode` is `Auto` (the default), `ActivePassive` or `ActiveActive`. `status.derivedMode` reports the result.

| Situation | Derived mode | Gate |
|---|---|---|
| No `failoverGroupRef`, explicit `ActiveActive` | ActiveActive | none |
| The group exists, `dependsOn` empty | ActiveActive under `Auto`; ActivePassive if explicit | none, or `AppMarker` |
| Any dependency is a single writer, async mirror, quorum engine or unknown | ActivePassive | `Tiers` |
| All dependencies are leaderless | ActiveActive | `Tiers` (a local instance is ready) |
| `Auto`, and the group is missing or a dependency has no members | ActivePassive | `Closed` |
| The herd shares a group with a database, or the policy names no group under `Auto` | ActivePassive | `Closed` |

- An explicit `ActivePassive` is always allowed. An explicit `ActiveActive` over a non-leaderless dependency is rejected by the webhook when the dependencies resolve, and otherwise tightened by the controller with `OrderingConfigured=False`, reason `ModeConflict`.
- An explicit `ActiveActive` is ungated only when there is nothing to depend on (no group, or a group with empty `dependsOn`). With `dependsOn` set and not yet resolved it renders `Closed`: an explicit mode is not an invitation to open the gate during the window in which the dependencies have not reported.
- The derived mode only tightens by itself. Once `ActivePassive`, it stays until the CattleSet spec changes, so a dependency whose members disappear cannot open a gate.
- There is no standby-DC serving: a standby site is hot but unadmitted. If cross-DC serving is ever wanted it needs a database-side cross-DC endpoint and its own design.

### Capacity per site (ActivePassive)

| Rule | Why |
|---|---|
| **Scale up early.** A Member gets `replicas` as soon as it holds the herd's Lease, or holds the Lease of any dependency group, or is admitted. | The dependency's Lease moves about 40 s before the database is writable. A warm or cold standby uses that window to start pods. |
| **Scale down late.** A Member drops to `standbyReplicas` only when the herd's group is `Steady` on another DC. | Never remove capacity on a guess. |
| **Hold on unknown.** If the holder cannot be established (an unreadable or expired Lease), keep the last computed counts and set `CapacityHeld`. | An unreadable Lease used to turn every site into a standby and scale the serving DC down. Fail-closed is for admission, not capacity. |

For a hot standby all three rules are no-ops; they matter for warm and cold standbys.

## 6. The FailoverGroup member

The controller applies one entry per CattleSet to its group's `status.members[]`, server-side, with a field manager of its own per CattleSet (`cattleset-failovergroup/<namespace>/<name>`): server-side apply treats one manager's applied list as everything it owns, so a manager shared by several herds in one group would drop the others' entries on every report. It refreshes `observedAt` at least every 60 s, far inside the five minute `MemberReportTTL`.

`ready` is reported for the DC where the herd's own Lease is held, and is the conjunction of:

1. **healthy**: the DC's health Lease is fresh and the site's ManifestWork is Applied and Available. A dead DC is never ready, whatever its stale feedback still says.
2. **capacity**: available replicas at least `admission.minReadyReplicas`.
3. **serving**: the site is admitted, **or** it is unadmitted only because a direct dependency is active on another DC.

The third clause is what makes planned switchovers work. The FailoverGroup controller asks for a switchover only when every member is ready on the current Lease holder. Once the database has moved, the application on the old holder is correctly unadmitted; if that counted as not ready, the switchover would never be requested and the application's group would wait forever. On the target the dependency is local, so ready still requires real admission and `Steady` keeps its strict meaning.

With `memberReport: Owner` the herd's controller owner writes the entry instead, as a KubeDB operator does for its PetSet: a workload with a leader (one active node, such as Vault) is ready on a DC only once the leader runs there, which pod readiness doesn't show. The controller then writes no entry and withdraws one left from `Self`, its ordering accepts the owner's entry in the herd's own group (any other non-CattleSet member still means `AppSharesDataGroup`), and a planned switchover on the herd is rejected, since it has no entry to carry `handoffTo`. The webhook requires a controller owner reference.

## 7. Planned switchover and failback

A planned move arrives as `dr.kubedb.com/switchover-to=<dc>` on the CattleSet, set by the FailoverGroup controller or by a user. The handler is driven only by annotations and status, so a leader change resumes it:

1. **Validate.** The target must be a Member DC. With dependencies, it must be where they are active; otherwise the request is rejected (event `SwitchoverRejected`) because the group could never converge.
2. **Wait for capacity** on the target: `minReadyReplicas` available (immediate with a hot standby).
3. **Request the handoff.** Set `handoffTo: <target>` on the herd's own member entry. CattleSet does not touch the Lease. The FailoverGroup controller, which already annotates Leases, sets `handoff-to` on the group's Lease once every member of the group asks for the same DC and the target is a Member, alive, and where the dependencies are.
4. **Finish.** When the Lease holder is the target, remove `switchover-to` and withdraw `handoffTo`.
5. **Abort or timeout.** On `dr.kubedb.com/switchover-abort`, or after 10 minutes, withdraw `handoffTo` and remove the annotation. Removal on every exit is mandatory: the FailoverGroup controller leaves a member that already carries `switchover-to` alone, so a leftover annotation means the group can never be asked again.

A planned application move costs pod readiness plus one Lease handoff; there is no data to catch up. Admission does not wait for the application's Lease: the Lease is the ordering device, the gate is the safety device.

Failback is a planned database switchover. A returning DC has its pods up and its database Service empty, so it is unadmitted by construction, and the application follows through the same path with no manual step.

## 8. Failure behavior

| Event | Database | Application tier |
|---|---|---|
| Hub controllers down; spokes up | Unchanged | Admission keeps working from local state. Capacity and reporting freeze at last values. After five minutes the member report expires, which only blocks planned moves. |
| One spoke loses the coordination plane | Marker stale at 30 s, write-lock at about 40 s | That site's gate closes at 30 s, about 10 s before the database locks. |
| Both DCs lose it | Both write-lock | All gated sites close. Herds with no gate keep serving. Break-glass on one DC reopens that DC. |
| Intra-DC primary failure | Healed by local raft in 4 to 6 s | The gate holds through the grace; the application sees connection errors for those seconds and nothing else moves. |
| Aborted switchover | Writes resume on the original DC | The gate reopens when the quiesce clears. |
| `DCDRPromotionStalled` | Promotion held by the loss budget | Nothing is admitted in the survivor, `DataTierStalled=True`. The application never overrides the budget. |

Gated applications go dark when their database goes read-only, although reads could continue. A degraded read-only mode is possible later.

## 9. Repairs and lifecycle

- **Pod dependencies.** `spec.syncResources` lists ConfigMaps, Secrets and ServiceAccounts in the CattleSet's namespace on the hub. They go to every Member in a second ManifestWork per site (`<name>-deps`), which also creates the namespace and leaves it in place on delete (other workloads may share it). Updates are copied and pods are not restarted, unless the herd sets `rolloutOnSyncChange`: the controller then hashes the data of every synced ConfigMap and Secret (salted with the CattleSet's UID; a ServiceAccount has no data), stamps it on the pod template as `apps.k8s.appscode.com/sync-hash`, and a data change is a new revision that rolls the sites in the usual order. A site's template waits until the work agent reports its deps ManifestWork applied for the current generation, so new pods never start against the old copies; a source missing on the hub hashes as missing and a read error aborts the pass rather than counting as a change. The hash is on the rendered pod template only, never in the stored spec. A source that is missing on the hub keeps its copies on the spokes and sets `DependenciesSynced=False`; nothing is deleted because of a read. A ServiceAccount is copied by name, labels and annotations only. A synced Secret is stored inside a ManifestWork on the hub, so whoever can read ManifestWorks in that cluster namespace can read it; not listing the Secret keeps an external secret store available.
- **Deletion.** A finalizer removes the herd's ManifestWorks and withdraws its member entry. ManifestWorks of clusters that are no longer Members are pruned.
- **Autoscaling.** An HPA on the hub object cannot see pods that live on spokes. Two ways to scale: an external-metric scaler (KEDA and similar) on the hub object writing `spec.replicas`, or `spec.autoscaling`, which renders a HorizontalPodAutoscaler in every Member site (`maxReplicas`, optional `metrics`, default CPU at 80%, and `behavior`). Each site's HPA floor (`minReplicas`) is its posture count, the serving site's `replicas` or the standby's `standbyReplicas`, so a failover raises the new serving site's floor and the autoscaler brings it up to its share; the old site's floor drops only when the herd's group is Steady elsewhere, as capacity does. A site whose floor is above `maxReplicas` uses its floor as its ceiling. Once the site's Deployment has pods the work agent ignores `spec.replicas` of the site's Deployment (server-side-apply `ignoreFields`, `OnSpokePresent`), so a resync does not put the hub's count back. Until then (a new site, or a pilot-light standby at 0 that has just been promoted) the ManifestWork uses the Update strategy, which writes the count; `ignoreFields` from the first apply would leave a Deployment that is live at 0 at 0, and released OCM agents (v1.3.1, v1.4.0) strip an ignored field from the apply payload, which hands its ownership back and resets it to 1 on the next change of the template. Writing the count through Update first gives the field to the work agent's Update entry, which survives. A site at 0 replicas has no HPA (an HPA cannot hold a Deployment at 0). A Deployment that an older controller created through the first-apply ignore path is owned by the work agent's apply entry alone, so its next template change would reset the count to 1. For such a site (live pods, HPA rendered) the controller makes a one-time ownership move: it reads the Deployment's uid, `spec.replicas` and managedFields through feedback, holds the Deployment manifest exactly as it is while the count is not known or an HPA scale-up is in flight, then applies once as a second server-side-apply manager (`work-agent-cattleset-claim`, ignoring every other field) with the live count pinned, so that manager co-owns `spec.replicas` and the field survives the work agent's next payload. The move is recorded on the ManifestWork (`apps.k8s.appscode.com/replicas-owner-uid`: the uid of the Deployment instance it is safe for, or `unverified` after ten minutes without confirmation; `replicas-claim-since`), so it is idempotent, resumes after a restart, repeats for a recreated Deployment, and is independent per site. A stale count can be written over a concurrent HPA step in the one apply; the HPA corrects it within a sync period. The spoke needs a metrics source for the HPA's metrics (metrics-server for CPU); the minimum is enforced without one. Distributed herds only.
- **Lease watching.** Leases are watched on the coordination plane and only a holder or annotation change is an event, mapped only to the herds that use that Lease (their group, a dependency's group, or a site's health Lease). Plain renewals are ignored; expiry is caught by a timer set to the earliest expiry.
- **ActiveActive surge.** When a Member's health Lease expires, each survivor's count rises by `surgeOnFailover` (default 100%) of the lost share. The surge is held while the returning Member is not yet serving at its base share (available pods at its base count, and admitted when the herd is gated), so the survivor does not drop its capacity while it still carries the traffic. For an ungated herd the hub sees the returning site's pods only through ManifestWork feedback, which can lag by one status sync (about 60 s), so the surge can be released that much early.
- **Adoption.** On the flip to distributed, a Member cluster adopts its local Deployment in place. When the controller runs in the Arbiter hub (`--cluster-name` names a cluster that is not a Member), nothing is adopted and the hub-local objects are removed once a Member serves. The webhook warns about a non-distributed CattleSet on an Arbiter hub (`--arbiter-hub`). Adoption is a start-up state: once every Member site has been ready once, the controller sets the condition `AdoptionComplete` and never re-enters it, so a later scale-up, rollout or DC return does not snap the incumbent to full replicas.
- **Rollouts.** Sites are ordered by observed admission, so the serving site is always last. A site's patch is part of its revision, so a patch-only change is sequenced like any other. A site counts as rolled out only from its spoke Deployment's own feedback (its revision label, with `observedGeneration` caught up), never from what the hub last wrote. Template propagation is held while the herd is paused, during a switchover, and while a dependency group is not `Steady` (the data tier is moving); capacity and admission are never held. It is never held on the herd's own group phase: that group is not `Steady` exactly when the herd is not ready, usually because of its own template, and holding would keep the fix from ever rolling out. With `topology.standbyCanary` a pilot-light standby (ActivePassive, base 0, not Parallel) runs one replica of a pending template, behind a `Closed` gate and without HPA or PDB, and the serving site waits until that pod is available; the proof is stored in `status.sites[].provenRevision` before the pod is dropped to 0 (a restart or leader change decides from the stored proof only). Paused, a waiting `rolloutOnSyncChange` and a switchover do not start a canary, a failover makes the site serving so nothing is held, and a site that is new or whose DC has been down for five minutes is not canaried. `Progressing` reports `RolloutHeld` (with the reason) or `RollingOut` while any site runs an older revision. A site on the target revision that is not converged and whose Deployment reports `ProgressDeadlineExceeded` (read through the ManifestWork feedback, and only after the spoke has seen the current spec) turns `Progressing` False with that reason, as a Deployment does; the sequence already waits at that site, so the next one does not receive the template.
- **Disruption budget.** Each Member site with replicas gets a PodDisruptionBudget over that site's own pods: `maxUnavailable` from the rollout strategy (1 by default, and also 1 when the strategy's is 0: a maxSurge-only rollout is common, and a budget that allows no disruption would block every node drain on the site). `spec.disruptionBudget` sets `minAvailable` or `maxUnavailable` (a number or a percentage, never both), or `disabled: true` for a user who supplies their own. A percentage follows each site's replica count; an absolute `minAvailable` above a site's replicas blocks every voluntary eviction there. Distributed herds only.

## 10. Packaging

CattleSet is two roles, installed separately, from one binary and one chart.

- **Hub controller:** the reconciler and the webhooks, once, on the OCM hub. Two or more replicas, leader election on, gate agent off (the binary defaults match). It reads the coordination plane (`--coord-kubeconfig`, read only; empty means the hub's own API server) and needs no write access to Leases. `--cluster-name` names the cluster it runs in, so a hub that is not a Member can retire a herd's hub-local workload instead of adopting it; `--arbiter-hub` makes the webhook warn about a non-distributed herd created there.
- **Gate agent:** its own Deployment on every Member spoke, two replicas with leader election, started with `--hub-controller=false --gate-agent --dc-name=<managed cluster name>`. It needs no hub credential, and its cache is limited to herd Services, the marker ConfigMaps in `dc-failover`, and EndpointSlices (all of them: a gated tier's Service can be in any namespace). `--dc-name` is required: an agent that does not know which DC it is would never admit. dr-controlplane's agent must already be on the spoke, since it creates the `dc-failover` namespace.
- **Chart.** `charts/cattleset` in `kubeops.dev/installer` has the same two modes: `hubController.*` and `coordination.kubeconfigSecret` for the hub, and on each spoke `--set hubController.enabled=false --set gateAgent.enabled=true --set gateAgent.dcName=<spoke>`. In agent mode it renders only the agent's Deployment and RBAC (no webhooks, certificates or petset CRDs). The CRDs come from the petset and CattleSet release tags. Delivering the agent to spokes as an OCM add-on is not done.
- Reference manifests for both roles, with the exact RBAC each needs, are in `deploy/`.
- **Traffic objects on the spokes.** The HTTPRoute and the k8gb Gslb go to each site in a ManifestWork of their own (`<work>-traffic`), so a spoke that lacks the Gateway API or k8gb CRD, or refuses the object, cannot make the site read unhealthy. The OCM work agent applies them, so each spoke must grant it `httproutes` (and `gslbs` when used) through a ClusterRole aggregated to the work agent (label `open-cluster-management.io/aggregate-to-work: "true"`); a stock klusterlet is forbidden to create them. The Gslb is `k8gb.io/v1beta1` and points at the herd's HTTPRoute with `spec.resourceRef` (k8gb's Gateway API contract), and embeds no `ingress`, which would make k8gb create an Ingress: `traffic.gslb` therefore requires `traffic.httpRoute` (the webhook rejects it otherwise), and the embedded-ingress path is gone. A site that an earlier release gave a legacy `k8gb.absa.oss` Gslb keeps it, carrying k8gb's `k8gb.io/migration-requested` label and applied server side, until the work reports k8gb's `migrated-to-k8gb-io` label back; only then does the controller stop rendering it. k8gb's migration controller owns the handover, so the two groups never reconcile one host together, and a k8gb without the new group leaves the legacy object in place. The work agent needs `gslbs` in `k8gb.io`, and in `k8gb.absa.oss` while a legacy object remains. The Gslb's `primaryGeoTag` is the DC name, so k8gb's cluster geo tag on each spoke must equal its managed cluster name.

The design depends on changes in two other repositories: petset's `FailoverGroupMember.handoffTo` and an optional `clusterSpreadConstraint.slice`, and dr-controlplane's FailoverGroup controller turning `handoffTo` into a Lease handoff (its chart also gains `get, patch` on `cattlesets`, so it can ask a herd to follow its dependencies). Until those are released and pinned here, planned moves of an application group cannot complete; unplanned failover, admission and capacity do not need them. `go.mod` pins petset as a pseudo-version of the branch that carries them until it is tagged.

## 11. Status and conditions

- `status.derivedMode`: what `Auto` resolved to. `status.servingDCs`: the Member DCs whose Service is admitted now (where traffic is, which can briefly differ from the Lease holder; reports older than a gated Lease move do not count). `status.failoverGroup`: the herd's group (`phase`, `leaseHolder`, `activeDC`). `status.dependencies`: the data tiers resolved from `dependsOn`, with their camp and active DC.
- `status.sites[]`: `desired` (also what capacity holds at; it never carries the canary's 1), `ready`, `updated`, `revision`, `provenRevision` (the last revision the standby canary proved), and `admitted`, `admissionReason`, `healthy`, `observedAt`. An unhealthy site reports nothing ready or admitted.
- Conditions: `Available`, `Progressing`, `PostureConverged`, `FailoverInProgress`, `LeaseAccessible`, `Admitted`, `OrderingConfigured` (reasons `Configured`, `NoFailoverGroup`, `FailoverGroupMissing`, `DependencyUnresolved`, `AppSharesDataGroup`, `ModeConflict`, `Tightened`), `DependenciesReady`, `GroupBlocked`, `DataTierStalled` (Unknown when a member's kind cannot be resolved or read), `SwitchoverInProgress`, `CapacityHeld`, `GateAgentStale`, `DependenciesSynced`, `AdoptionComplete` (True once every Member site has been ready at its desired count; sticky, and it ends the adoption incumbent's hold at full replicas), `SitesHealthy` (False names each unhealthy site and why: its DC's health Lease expired and how long ago, which a DC running with a clock behind the hub's also causes; or its ManifestWork not applied, not available, or missing). Conditions are stamped with the reconciler's clock.

## 12. The webhook

Rejects: `gates` and `traffic.export` (removed; the message names `FailoverGroup.dependsOn`); `traffic` without `ports`, a port out of range, unnamed or duplicate names with several ports; `matchExpressions` in the selector when there is traffic (the Service selector cannot express them); `admission.markerMaxAge` above 30 s or under 1 s (the gate counts whole seconds), the gate's admission label `apps.k8s.appscode.com/admitted` in the pod template or the selector (a pod carrying it would be selected by a closed Service), a negative or over-one-minute `primaryLossGrace`; `syncResources` of a kind other than ConfigMap, Secret or ServiceAccount, with an API group, or duplicated; `traffic.gslb` without `traffic.httpRoute`; `traffic.network.type` other than `None`, `Istio` or `Anycast`, `traffic.network.istio` or `.anycast` under another type, an `Anycast` herd with no provider, an unroutable address, a Service that is not a `LoadBalancer`, its own address annotations, or `externalTrafficPolicy: Cluster` under Cilium; and, on a non-distributed herd, anything of the DC/DR extension. When the references resolve it also rejects `Auto` or `ActivePassive` without a `failoverGroupRef`, `ActivePassive` without a failover policy, and `ActiveActive` over a dependency that is not leaderless. A reference that cannot be resolved is never itself a reason to reject: the object may be applied before its PlacementPolicy or FailoverGroup, and the controller closes the gate until they exist.

Defaults: a distributed herd with no `topology` gets `{mode: Auto}`; `standbyReplicas` defaults to `replicas`; the rollout order is `StandbyFirst` unless the mode is `ActiveActive`. `topology.mode` is mutable (the controller re-derives it, and only a spec change may relax it); `selector` is immutable; disabling `distributed` is rejected.

Warns, without rejecting: a FailoverGroup that does not exist yet (the Service stays closed until it does), pod-template references to a ConfigMap, Secret, ServiceAccount or pull secret that is not in `syncResources` (some users deliver those by GitOps), and a non-distributed herd on an Arbiter hub.

## 13. Networking

Endpoint admission is the base layer: it composes with a GSLB health check, with route health injection for anycast, and with a mesh's endpoint discovery. The application layer owns whether a DC may receive traffic and publishes that state; it does not own the steering mechanism. `traffic.signal` is a reserved placeholder. `traffic.network.type` is `None` (the default: endpoint admission only) or `Istio`, which renders, through the optional-objects ManifestWork, a `DestinationRule` with outlier detection and a 1 s connect timeout for the herd's Service so that callers of a mesh stop sending to a Member that is gone ([design/06-istio.md](design/06-istio.md)); the sidecar and the database namespace stay the user's, and the webhook warns about both. `Anycast` (provider `MetalLB` or `Cilium`, and the shared `vip`) renders every site's Service as a `LoadBalancer` holding that address with `externalTrafficPolicy: Local`: the BGP speaker advertises the address only from a node with an endpoint, which a closed site has none of, so only the admitted site attracts traffic ([design/09-anycast-bgp.md](design/09-anycast-bgp.md)). The peering, the address pool and the router are the platform's. How the options compare: [design/networking.md](design/networking.md). `traffic.service` shapes the Service each site renders: `type` (ClusterIP, NodePort or LoadBalancer; each site gets its own, and a closed site's load balancer has no backend), `annotations` and `labels` (for a cloud load balancer or a mesh), `sessionAffinity`, `externalTrafficPolicy` and `loadBalancerClass`. The selector, the ports and the admission annotations stay with the controller and the gate agent, so the webhook rejects annotation and label keys under `apps.k8s.appscode.com/` and `open-cluster-management.io/`. A headless Service and a second Service (metrics, for example) are not provided. Cross-DC application-to-application traffic is not provided: a tier and everything it calls synchronously are admitted in the same DC.

## 14. What is verified, and what is not

Verified by unit tests against fakes: the admission function and its hysteresis (one case per check), the closed-by-default parsing, the agent against a fake spoke (marker going stale mid-run, restart during a loss, the 15 s grace, break-glass, quiesce), ordering resolution and the derived mode, capacity holding on a read error, the ready definition and the full planned-switchover trace, the switchover handler, the finalizer, pruning, pod-dependency delivery, the Lease event filter, the webhook rules.

Verified on a real API server by `hack/e2e-kind.sh` (one kind cluster as hub and spoke-1, both roles deployed from `deploy/`, and dr-controlplane's FailoverGroup controller built from its `dc-dr-refresh` branch; 51 checks): the RBAC of both roles, leader election, server-side apply of the herd's member entry and its release on delete, the gate agent admitting, revoking on a stale marker (27 s after the last renewal), on another DC named, and after the 15 s primary-loss grace, riding out a 4 s primary change, break-glass, capacity held with both Leases gone, the old holder staying ready after the database moved, the FailoverGroup controller asking for the switchover, the herd's `handoffTo`, dr-controlplane writing `handoff-to` and removing its companion, the group reaching `Steady` on the target, and the finalizer. That run **plays** the OCM work agent, dr-controlplane's per-DC agents (including the Lease release and acquire of a handoff) and the database, and has no spoke-2, so it is not the joined DC-DR path.

Found on the lab (2026-11-28, OCM work agent v1.3.1): the work agent evaluates a feedback path with client-go jsonpath over the whole object, and the bracketed `.metadata.annotations['<key>']` form resolves to nothing there, so the hub saw no admission at all. The paths now escape the key's dots (`.metadata.annotations.apps\.k8s\.appscode\.com/admission`), and a unit test evaluates every feedback path the way the work agent does.

Verified on a real OCM v1.4.0 work agent (kind, `ocm_controller_e2e_test.go` and `ocm_replicas_e2e_test.go`, build tag `ocm`; the real reconciler against a real hub API server with spoke-1 real and spoke-2 played): the standby canary succeeding with a closed Service and no endpoints, a bad image stopping at the standby with `ProgressDeadlineExceeded` across a controller restart and recovering when fixed, a failover during the canary raising the site to its floor with an open gate, and the ownership move (reproduction of 4 to 1 with the previous controller's ManifestWork, then two herds moved with a restart midway, live count 4 kept above a floor of 2, the claim manager owning only `spec.replicas`, no dip across a later template change). Not run: OCM v1.3.1 for these paths, and a real HPA against the claimed field under load (the unit tests and the API-server checks cover the ownership, not the HPA's behavior).

Not verified, and needing the lab or a kind-and-OCM environment:

- The canary on an application that needs its database (it stalls by design, which is why it is opt-in), and a patch-specific revision rollback (the proof is cluster-wide per revision).

- That the `<db>` Service delivered to a standby spoke has no ready endpoint, and which pod labels select one database's pods (the C3 fallback uses `app.kubernetes.io/instance`).
- That a pod in a namespace outside the slice can reach the database's ClusterIP Service.
- The joined planned-move path end to end: the herd's `handoffTo`, the FailoverGroup controller moving the Lease, the agents handing over.
- Timings: database writable to application admitted, and database group active to application Lease moved. The figures in this document are estimates from loop intervals.
- Every camp row other than Postgres. No source shows a dependent Redis or MongoDB end to end, and Redis has no camp, so it is a single writer.
