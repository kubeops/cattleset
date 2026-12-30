# TEST.md

How to test `kubeops.dev/cattleset`.

## Unit tests

```
go test ./...
```

Or via the Docker harness: `make test` (alias `make unit-tests`). Key suites:

- `apis/apps/v1/deployment_pin_test.go` the DeploymentSpec mirror pin (reflection over the vendored `apps/v1.DeploymentSpec` and `DeploymentStatus`).
- `pkg/controller/gate`: `admit_test.go` is the admission function, one case per check of the design (marker active here and fresh, not quiescing, a writable primary here, break-glass), the camps, the 15 s primary-loss hysteresis, and the closed-by-default parsing of the gate annotation. `agent_test.go` runs the agent against a fake spoke: admit, marker going stale mid-run, quiesce, an intra-DC primary change inside the grace, an agent restart during a loss, break-glass, closed without a usable gate, a leaderless tier, the heartbeat write rate, and the event mapping.
- `pkg/controller/cattleset`:
  - `ordering_test.go`: the camp table, the derived mode and gate (every path that must render **Closed**, and the tighten-only rule), ordering resolution, and the capacity rules (an unreadable or expired Lease holds capacity).
  - `switchover_test.go`: the planned-switchover plan, every exit clearing its annotation, and the `ready` definition with the full planned-switchover trace.
  - `reconcile_test.go`: the real `Reconcile` against a fake hub (`harness_test.go`): closed gates, held capacity, scale up early and down late, finalizer and deletion, pruning, pod-dependency delivery and the missing-source case, a dead DC never ready, the old holder staying ready after the database moves, the handoff request, abort and timeout, retiring the hub-local workload, and the Lease event filter and mapping.
  - `posture_test.go`, `rollout_test.go`, `render_test.go`, `traffic_test.go`, `manifest_work_control_test.go`, `adopt_test.go`: the pure engines, including the serving site always rolling last and a sitePatch-only change being sequenced.
- `pkg/webhooks/apps/v1` table-driven accept and reject per rule (removed fields, ports, marker age, `matchLabels`, `syncResources`, ActiveActive over a single writer), defaulting, update rules, and the warnings.

The fake client cannot do server-side apply, so the reconcile tests use a small shim that applies as create-or-replace and merges the herd's FailoverGroup member entry. It is a stand-in for the part of server-side apply the tests rely on, not a model of field ownership.

## The design reference architectures

`design/` holds nine DC/DR reference architectures with their manifests. `pkg/controller/cattleset/design_test.go`, `design_world_test.go` and `design_scenarios_test.go` load every file under `design/manifests` (strictly), run each CattleSet through the real webhook defaulting and validation, and drive the real reconciler through steady state, unplanned DC loss, planned switchover and failback, with the gate decision made by the real `gate.Evaluate`. The world around the reconciler (dr-controlplane's Lease moves, KubeDB's writable database, the work agent's feedback) is played by the test. `TestDesignDocsEmbedTheManifests` fails when a document's embedded manifest differs from its file. Set `DESIGN_DUMP_DIR` to write the rendered Gslb and HTTPRoute objects, for a server-side dry-run against the real k8gb and Gateway API CRDs.

`ocm_replicas_e2e_test.go` (build tag `ocm`) runs the controller's ManifestWorks through a real OCM work agent: create a kind cluster, make it both OCM hub and managed cluster `spoke-1` (`clusteradm init`, `join --cluster-name spoke-1 --force-internal-endpoint-lookup`, `accept`), then `KUBECONFIG=<it> go test -tags ocm ./pkg/controller/cattleset -run OCM -v`. It checks that a pilot-light promotion scales up, and that a rollout of a fresh site never dips the replica count. `ocm_controller_e2e_test.go` (same tag) also needs the CattleSet, PlacementPolicy and FailoverGroup CRDs on the hub (`kubectl apply --server-side -f crds/apps.k8s.appscode.com_cattlesets.yaml -f vendor/kubeops.dev/petset/crds/apps.k8s.appscode.com_placementpolicies.yaml -f vendor/kubeops.dev/petset/crds/apps.k8s.appscode.com_failovergroups.yaml`) and runs the real reconciler against it: the standby canary (success, bad image, failover during it) and the replicas ownership move of a Deployment created by the previous controller.

## What the unit tests do not cover

These need a real cluster, and are listed in `DESIGN.md` section 14: the database's Service being empty on the standby spoke, a non-slice pod reaching the database Service, the OCM work agent resolving the annotation JSONPath feedback, the joined planned-move path with dr-controlplane and the agents, and every timing figure.

## Running the gate agent and hub controller against a real API server

`hack/e2e-kind.sh` stands up one kind cluster as a hub and a spoke at once, with the OCM `ManifestWork` CRD and petset's CRDs installed but no OCM agents, and plays the parts nothing else supplies: it applies the ManifestWork's Service the way the work agent would, writes the marker ConfigMaps by hand, and fakes the database Service and its EndpointSlice. It exercises what fakes cannot: real server-side apply of the FailoverGroup member entry, the agent's label-scoped cache and RBAC, leader election, and real patch semantics. With `DRC_BIN` pointing at a `dr-controlplane` built from its `dc-dr-refresh` branch it also runs phase B: the database group moves, the FailoverGroup controller asks the herd to switch over, the herd sets `handoffTo`, dr-controlplane writes `handoff-to`, and the script (standing in for the per-DC agents) moves the Lease. It is not the joined DC-DR path; that needs OCM, the per-DC agents and a database. Do not edit the script while it runs: bash reads a script incrementally, so run a copy if you are changing it.

CI runs phase A on every pull request and on master (`.github/workflows/e2e-kind.yml`, a workflow of its own so `ci.yml` keeps its job list in parity with petset). The script deletes its kind cluster on exit; `KEEP=1` keeps it for inspection.

## The reference architectures on real clusters

`hack/e2e-arch.sh` runs each architecture of `design/` (01 to 09) as an e2e case (09 is two cases, one per BGP speaker), on kind clusters with real OCM v1.4.0, the hub controller and its webhook, and the gate agents, built from the checkout and deployed from `deploy/`; the architecture's own manifests from `design/manifests` are applied to the hub, and the case fails on a violation of what the design document says. It reuses `hack/mesh-lab` (the clusters, OCM, MetalLB, the lab application, the played dr-controlplane `drc.sh`, Istio and KubeSlice), `hack/traffic-lab` (Envoy Gateway, k8gb, bind, and the FRRouting router and the BGP objects of the anycast cases). `hack/e2e-kind.sh` and `e2e-kind.yml` (the per-PR phase A job) are unchanged.

```
hack/e2e-arch.sh list [--json]     # name, document, platform, job timeout, title
hack/e2e-arch.sh <name|number>...  # one or several cases, one at a time
hack/e2e-arch.sh anycast           # a word that begins several names runs all of them: anycast-metallb and anycast-cilium (so does the number, 09)
hack/e2e-arch.sh all               # every case; a failure does not stop the next one; a table of results at the end
hack/e2e-arch.sh check             # the registry, the case files, the documents and the workflow's choice list agree
hack/e2e-arch.sh versions          # the pinned tool, chart and image versions
hack/e2e-arch.sh clean             # delete this entry point's clusters, containers and network (names start cattleset-e2e-)
```

| Case | Document | Platform | What is asserted beyond steady state, planned switchover, loss of a Member and failback |
|---|---|---|---|
| `hot-standby` | 01 | base | the standby runs its full 6 pods closed; the Gslb follows the holder |
| `warm-standby` | 02 | base | 6 and 2 replicas, the HPA floors, promotion to 6, `minReadyReplicas` before the handoff, settling back to 2 |
| `pilot-light` | 03 | base | 6 and 0 replicas (plain, then autoscaled with floors 6 and -1), a cold start, the handoff waits for 3 pods |
| `active-active` | 04 | base | both sites open, the survivor surges (3 to 6, stateless, and 3 to 5, leaderless), the surge is held until the returning Member serves, `NoInstanceHere` closes a Member whose instance is gone |
| `mutual-dr` | 05 | base | two applications over two databases (6 and 3, 4 and 2), the loss of dc-a leaves ledger-api untouched and dc-b carries 10 pods |
| `istio` | 06 | Istio 1.32 multi-primary | the DestinationRule CattleSet renders and its outlier detection in the callers' sidecars, mesh callers and ingress callers, a standby pod cannot write to the database |
| `kubeslice` | 07 | KubeSlice 1.5 on Calico | the ServiceExport selects the serving label, the ServiceImport lists only the open site, the control that selects the application label alone leaks the closed site |
| `k8gb-gslb` | 08 | Envoy Gateway and k8gb v1.1 | the name resolves to the open site's Gateway only, the closed Gateway answers 503, k8gb creates no Ingress |
| `anycast-metallb` | 09 | MetalLB v0.16.2 in BGP mode and an FRRouting 10.3.0 router | the router's own BGP table: the address is heard from the open Member only (its AS path, one route), the closed Member's session is up and has announced nothing, a request sent straight to the closed node is not answered, and the route follows each planned move, the loss of the serving Member and the failback; a Member that returns announces nothing while another is open; the webhook's rules; `externalTrafficPolicy` Cluster still withdraws |
| `anycast-cilium` | 09 | Cilium 1.19.12 as CNI and BGP speaker, the same router | the same, and Cilium's own limit: under `externalTrafficPolicy` Cluster it advertises the address from the closed site, which is why the webhook rejects Cluster |

What is played, per case (it is in each job summary too): dr-controlplane (the Leases `primary-dc-<group>` and `dc-health-<dc>`, the scope markers, the FailoverGroup statuses, the order of a planned move: quiesce, database Lease, the herd asked with `switchover-to`, `handoffTo`, promotion, application Lease) and the database operator (a plain PostgreSQL pod per Member that is promoted by relabeling; there is no replication). The failure detector is a fixed wait. So a case shows that the herd follows the documented dr-controlplane contract; it does not run dr-controlplane or a real database failover. HPA floors are asserted on the rendered objects and, where an autoscaler is applied, on the Member's HorizontalPodAutoscaler; there is no metrics-server, so a case never asserts a live scale-down.

The two anycast cases judge the router, not only the clients: FRRouting's own BGP table per peer (who announced the address, with which AS path, how many routes), its forwarding table sampled twice a second while the clients run, and a probe per Member that asks the Member's node for the address directly, past the router. Both pass the lifecycle and a frozen Member (the 9 s hold time of the design's manifests drops the route, not the speakers' default of 90 s). A Member that returns after being lost is also judged under load, with soft assertions: a failure is recorded, the failback and the freeze still run, and the case fails at its end, with a timeline of the return (when the node, the CNI, the application pods and the gate agent started, when the agent closed the Service, when the router held a route to the Member). On the recorded runs `anycast-metallb` passes and `anycast-cilium` fails the one check that the router held no route to a Member that is not admitted: Cilium announces the address from the returning Member 13 to 16 s after its node starts, from endpoints the API server persisted as Ready, before the CNI lets any pod, the gate agent included, run (17 to 24 s), and the returned control plane's endpoint controller removes them only when it starts (2 to 8 s after the gate agent closed the Service). Before the gate agent closed Services without the leader lease (`gate.Sweeper`) the route was held for 14 s and the returning Member answered 25 to 27 requests per affected client; it is held for 9.5 to 11.7 s now and answers none (5 runs). It is a finding about the product that the agent alone cannot close (design/09, Limits), so the case stays red until the design closes that window or says otherwise; the assertion has not been loosened. Every active-passive case also restarts the serving Member's gate agent and kills its leader under load (`ap_agent_restart`): the serving site must never lose an endpoint, close, or record a revoke.

The least reliable part is KubeSlice's own bring-up, not the herd: its controller refuses the first applies, creates a worker's secret before it is complete, and a worker's operator that asks for the cluster's CNI subnet too early backs off for many minutes. `hack/mesh-lab/kubeslice.sh` waits, retries and restarts the operator for each of these, so a slow registration costs minutes (a cold `kubeslice` case took 28 minutes here, the others 13 to 17), but a new race in a KubeSlice release would fail the `kubeslice` job before any assertion of the design runs: the job log says which step.

Time-sensitive assertions wait with a bound and a justification in `hack/e2e-arch/lib.sh` (the 45 s health Lease duration, the OCM work agent's leader election after a restart, a pod pull on a shared runner, a DNS TTL and a cache); they are generous on purpose and `E2E_TIME_FACTOR=2` doubles them. They are bounds on "it happens", not the measured numbers of the design documents.

Host requirements: Linux x86_64 with docker. A standard GitHub runner (4 vCPUs, 16 GB, a 14 GB SSD with about 30 GB free on `/`) is the size the bounds are chosen for. The preflight refuses to start below 2 CPUs, 5 GB of available memory, 8 GB of free disk for docker, `fs.inotify.max_user_watches` of 65536 or `fs.inotify.max_user_instances` of 128, and says when the memory is under 8 GB (the Istio and KubeSlice cases may be OOM-killed). With `max_user_instances` of 512 or more it uses three clusters (hub, dc-a, dc-b); with fewer, two (the hub and its controller run on dc-b, so the loss is always of dc-a). `hack/e2e-arch/install-tools.sh` installs the pinned kind, kubectl and helm into `~/.cache/cattleset-e2e/bin` (sha256 checked; the script puts it first in `PATH`). The pins are in `hack/e2e-arch/versions.sh`; the lab downloads of clusteradm, istioctl and MetalLB are checked against sha256 sums in `hack/mesh-lab/lib.sh`. `KEEP=1` keeps the clusters, `REUSE=1` reuses a kept set, `E2E_SKIP_BUILD=1` reuses the images, `E2E_OUT` is where the logs go (`$E2E_OUT/<case>/run.log`, `assertions.txt`, `summary.md`, request logs and, on a failure, `dump/` with every cluster's objects, events and logs).

The workflow `.github/workflows/e2e-arch.yml` (`workflow_dispatch`, a `choice` of `all` and the case names) runs the same script, one job per case with `fail-fast: false`, uploads `$E2E_OUT` when a job fails or is cancelled, and always deletes the clusters. It sets the inotify limits on the runner, frees disk, and installs the pinned tools. It has not been run on GitHub yet; every case has been run through the entry point on a workstation only. To add an architecture (09 anycast BGP was the last, as two cases): a line in `hack/e2e-arch/cases.txt`, an `options:` entry of the workflow in the same order, and a word that begins several names is offered too (`hack/e2e-arch.sh check` and the workflow's plan job fail until they agree), and `hack/e2e-arch/case-<name>.sh`, which defines `case_run` (and `case_up` when the platform is not one of the registry's).

## The three-cluster e2e matrix

Two Member clusters plus the Arbiter hub, OCM, dr-controlplane (hub controller and per-DC agents), and a DC-DR Postgres. To run once the harness is up:

1. Non-distributed parity: the corpus behaves identically to Deployment; HPA binds; scale works.
2. A herd over Postgres: the standby DC unadmitted, the active DC admitted only once the primary is `role=primary`.
3. Unplanned DC loss: the survivor scales up early, admits when the database is writable, the group reaches `Steady`; record the timings.
4. Planned database switchover and failback: the old holder stays ready, the FailoverGroup controller sets `switchover-to`, the herd sets `handoffTo`, the Lease moves.
5. Intra-DC primary failure: the gate holds through the grace.
6. A hub outage: admission keeps working, capacity and reporting freeze.
7. Break-glass on one DC: the application follows.
8. Aborted switchover and a stalled promotion.
9. Gate agent down: the last state persists and `GateAgentStale` is raised.
10. Rollouts: the serving site last; a bad image contained; a switchover holds propagation.
11. Distribution flip: adoption without pod restarts under load.
12. Pod dependencies: namespace and secrets reach a fresh spoke; a missing source keeps the copies.

Each task that adds a suite updates this file.
