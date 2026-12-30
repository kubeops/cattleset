# DC/DR reference architectures for CattleSet

Nine reference architectures for one application across **two Kubernetes clusters** (two Member
workload clusters, here `dc-a` and `dc-b`), with the manifests to deploy each and an executable check
that the documents match the code.

| # | Architecture | Standby capacity | Data tier | Who serves | Failover waits for | Doc |
|---|---|---|---|---|---|---|
| 1 | Active-passive, hot standby | full copy running, closed | single writer | one DC | the database | [01](01-hot-standby.md) |
| 2 | Active-passive, warm standby | `standbyReplicas` < `replicas`, autoscaled | single writer | one DC | the database, then a scale-up | [02](02-warm-standby.md) |
| 3 | Active-passive, pilot light | none (`standbyReplicas: 0`) | single writer | one DC | the database, then a full start | [03](03-pilot-light.md) |
| 4 | Active-active | both sites carry a share, survivor surges | none, or leaderless | both DCs | nothing (no failover step) | [04](04-active-active.md) |
| 5 | Mutual DR | per application, as 1 to 3 | one per application | both DCs, different apps | per application | [05](05-mutual-dr.md) |
| 6 | Active-passive over an Istio multicluster mesh | as 1 | single writer, kept out of the mesh | one DC, reachable from both through the mesh | the database | [06](06-istio.md) |
| 7 | Active-passive over a KubeSlice slice | as 1 | single writer, kept off the slice | one DC, reachable from both through the slice, with a lag | the database, then the slice (21 s to over 78 s) | [07](07-kubeslice.md) |
| 8 | Active-passive with k8gb GSLB and the Gateway API | as 1 | single writer | one DC, named by DNS | the database, then k8gb and the TTL | [08](08-k8gb-gslb.md) |
| 9 | Active-passive with an anycast address over BGP (MetalLB or Cilium) | as 1 | single writer | one DC, by one routed address | the database, then BGP | [09](09-anycast-bgp.md) |

How traffic reaches the open site is a separate choice from the architectures above, and [networking.md](networking.md) compares every option (endpoint admission only, k8gb, Istio, anycast over BGP with MetalLB or Cilium, KubeSlice, an external load balancer) with what each needs, when to use it and what was measured.

## How to choose

1. **Is the data tier single-writer (PostgreSQL, MySQL)?** Then 4 is out for that application (the webhook rejects it). Choose 1, 2 or 3.
   A leaderless tier (Cassandra, Weaviate, YugabyteDB) or no data tier allows 4.
2. **How long may failover take?** Seconds to a minute (the database's own time): 1. A scale-up on top: 2. A full start on top: 3.
3. **How much idle capacity can you pay for?** Full: 1. Some: 2. None: 3.
4. **Do you have two applications and want both DCs working?** 5, and size each DC for both.
5. **Can you size each DC for 100% of the load?** Required for 4 to survive a loss without degrading, and for 5.

## What the control plane needs

"Two clusters" is the workload. The control plane is more than that, and automatic failover needs a third vote.

| Component | Where | Why |
|---|---|---|
| OCM hub (ManifestWork) | outside the two Members, or on one | carries every object to the spokes |
| CattleSet hub controller | with the hub | renders sites, reads feedback, sets capacity |
| dr-controlplane | with the hub, and an agent on every spoke | moves the Leases and the FailoverGroup phases |
| Arbiter (third vote) | a third location: a small cluster, or the hub cluster | breaks the tie between two Members |
| Gate agent | every spoke | admits or closes a site from local state, with no hub in the loop |

A `PlacementPolicy` in `failoverPolicy.mode: TwoDC` has two Members and one Arbiter (or Witness). All the manifests here use it.
The Arbiter runs no application pods.

| Layout | What you get | What you do not get |
|---|---|---|
| Two Members and a third location for hub, dr-controlplane and Arbiter (**recommended**) | Everything in 1 to 5, automatic failover of either DC | |
| Two clusters only, hub on one of them | Spokes keep admitting from local state when the hub is gone (a hub outage of 5 min 44 s was verified, see `docs/production-guide.md`). Architectures 1 and 4 sized for 100% per site survive losing the hub's DC | **No automatic failover** (no tie-break vote). When the hub's DC is lost, capacity is frozen and nothing is reported, so a warm or pilot-light standby **does not scale up**, and a planned switchover is impossible. Recovery is manual: break-glass Lease override `dc-failover/<lease>-override` on the surviving DC |
| Two clusters, hub on the standby one | Failover of the other DC works as long as dr-controlplane has a vote | Losing the hub's DC loses the controller |

This is derived from DESIGN.md and the production guide. dr-controlplane is not in this repository and its two-vote behavior was not run.

## Verified, and not verified

**Verified by tests that run in `go test ./...`** (`pkg/controller/cattleset/design_*_test.go`): every manifest decodes strictly and passes the real webhook defaulting
and validation without warnings; for each architecture, the real reconciler (with the real gate decision function) renders the replica counts, HPA floors, GSLB
and HTTPRoute objects and `servingDCs` the documents state, through steady state, unplanned loss (including the step where the Lease has moved but
the database is not writable), planned switchover (including to a cold site) and failback; also with the hub controller on a Member; every manifest is
embedded in the documents verbatim (`TestDesignDocsEmbedTheManifests`).

**Verified on real software:** the replica handling of a pilot-light promotion and of a rollout of a fresh site, on a real kind cluster with
real OCM v1.4.0 (`go test -tags ocm`, see TEST.md); two herds sharing a synced object on real OCM v1.4.0.

**Verified on real Istio:** architecture 6 was run on two kind clusters with Istio 1.32.2 multi-primary, real OCM v1.4.0 and the CattleSet hub controller and gate agents (build 07b3c45): who answers, planned switchover and failback under load, losing a whole Member, the database path, locality, injection. The figures are in [06](06-istio.md); the scripts are `hack/mesh-lab`. `traffic.network.type: Istio` (the DestinationRule CattleSet renders, with the connect timeout whose absence left one request in three failing after a Member was lost) was measured again on the two-cluster lab in `hack/traffic-lab`.

**Verified on real KubeSlice:** architecture 7 was run on two kind clusters with KubeSlice 1.5.0 (controller, two workers, one slice, Calico v3.33.1), real OCM v1.4.0 and the CattleSet hub controller and gate agents (build 07b3c45): that a `ServiceExport` selecting only the application label bypasses the gate, what the `serving` label in the selector does, switchover and failback under load, the gate agent down, losing a whole Member, the database path, slice injection. The figures are in [07](07-kubeslice.md); the scripts are `hack/mesh-lab`.

**Verified on real k8gb:** architecture 8 was run on two kind clusters with k8gb v1.1.0, Envoy Gateway v1.10.1, a real bind edge DNS and resolver, real OCM v1.4.0 and the CattleSet hub controller and gate agents: who answers, planned switchover and failback, losing a whole Member, and the upgrade of a legacy-group Gslb. The figures are in [08](08-k8gb-gslb.md); the scripts are `hack/traffic-lab`.

**Verified on real BGP:** architecture 9 was run on two kind clusters with real MetalLB v0.16.2 and, separately, real Cilium 1.19.12 as the BGP speaker, each peering with a real FRRouting 10.3.0 router, real OCM v1.4.0 and the CattleSet hub controller and gate agents: the address advertised by only the admitted site, `externalTrafficPolicy` Local and Cluster with a closed site (Cilium advertises it under Cluster, MetalLB does not), planned switchover and failback, stopping a Member, and freezing one with short and with default BGP timers. The figures are in [09](09-anycast-bgp.md); the scripts are `hack/traffic-lab/anycast`.

**Not verified:** the time a failover takes for architectures 2, 3, 4 and 5 (not measured); CPU-driven HPA scaling (needs metrics-server);
dr-controlplane's behavior (the test plays it); OCM main's fix for ignored fields (not in
a release as of OCM v1.4.0).

### Measured and not measured

Figures from `docs/production-guide.md` (lab, two spokes and a hub, KubeDB PostgreSQL DC-DR, November 2026, standby capacity mode not stated):

| Event | Write outage | Lost acknowledged writes |
|---|---|---|
| Planned database switchover (6 runs, one during a rollout) | 7 to 26 s (23 s with the rollout) | 0 |
| VM stopped | 75 to 88 s | 0 |

They apply to the database's part of architectures 1 to 3. **Not measured:** the scale-up time of 2 and 3, the surge time of 4, anything for 5.

## Gaps found and fixed while writing these

Each has a regression test; the evidence is in the report that accompanies the change.

1. **Pilot light never scaled up with `spec.autoscaling`** (renders `ignoreFields $.spec.replicas` from the first apply, so a Deployment live at 0 stayed at 0 and the HPA reported `ScalingDisabled`). Real OCM v1.4.0. Fixed: the ignore applies once the site has pods.
2. **A site's count was reset by the work agent** when the ignored field was dropped from the apply payload (released OCM agents strip ignored fields; upstream main overlays the live value but is not released). Real OCM v1.4.0: replicas fell 3 to 1 on a rollout. Fixed by creating the site with the Update strategy and switching to server-side apply with ignore only once the site has pods (so the count is already owned by the Update entry).
3. **Adoption re-armed on every `ready < desired`** and snapped the incumbent to full replicas during scale-ups and DC returns when the hub controller sat on a Member. Fixed with a sticky `AdoptionComplete` condition.
4. **Active-active surge was dropped as soon as the returning DC's health Lease was fresh.** Fixed: held until the returning site serves at its base share.
5. **k8gb Gslb with an HTTPRoute** rendered an embedded `ingress` block that makes k8gb create an Ingress. Fixed: `spec.resourceRef` to the HTTPRoute. Now the only rendering path: `traffic.gslb` requires `traffic.httpRoute`, the Gslb is `k8gb.io/v1beta1`, and a legacy `k8gb.absa.oss` object is handed over by k8gb's own migration ([08](08-k8gb-gslb.md)).
6. **A pilot-light standby gave no canary protection in a rollout** (0 replicas converges trivially). Fixed, opt-in: `topology.standbyCanary` runs one closed replica of the new template in the standby and records `status.sites[].provenRevision` before the serving site takes it. Real OCM v1.4.0 and the real reconciler: success, a bad image stopping at the standby with `ProgressDeadlineExceeded` and recovering, a failover during the canary.
7. **Deployments created by the previous controller lost their count at the first template change** (an SSA-created Deployment with `ignoreFields` on replicas is owned by the work agent's apply entry alone, which the next payload without the field releases; the API then defaults it to 1; observed 4 to 1 on v1.4.0). Fixed: a one-time ownership move for a live, autoscaled site, through a second server-side-apply manager (`work-agent-cattleset-claim`) that applies the live count and owns `spec.replicas` only. State is on the ManifestWork (`replicas-owner-uid`, `replicas-claim-since`), so a restart resumes it.

## Limits not fixed

- Two herds sharing a synced object: the `herd` label shows the last writer.
- A site that returns from a power loss can attract traffic for about 10 s, of which 4 to 8 s before any pod of it, the gate agent included, can run: Cilium announces the shared address from endpoints the API server persisted as Ready ([09](09-anycast-bgp.md), Limits). The gate agent closes the Service at its first look without waiting for the leader lease, which ended the requests the returning site answered; the route is still held, and `hack/e2e-arch.sh anycast-cilium` stays red on it.

## Running them on kind

Each architecture above runs as a case of one e2e entry point, `hack/e2e-arch.sh`, on real kind clusters with real OCM,
the hub controller with its webhook, and the gate agents built from the checkout, and with the manifests of this
directory deployed from `manifests/` (only the image, the downward-API `NODE_NAME` and the resource requests are
substituted, so ten pods fit a 4 vCPU runner). A case fails when the design is violated: who serves in steady state, a
closed site that gets a request, a planned switchover, the loss of a Member, the failback, and what is specific to the
architecture (the replica counts of 2 and 3, the surge of 4, the DestinationRule of 6, the KubeSlice export selector
of 7, the DNS answer of 8, the router's BGP table of 9, with MetalLB and with Cilium).

```
hack/e2e-arch.sh list                 # the cases, the document each one runs, the platform it needs
hack/e2e-arch.sh warm-standby         # one case (a name or a number: 2)
hack/e2e-arch.sh hot-standby istio    # several, one after the other
hack/e2e-arch.sh anycast              # a word that begins several names runs all of them (anycast-metallb, anycast-cilium; so does 9)
hack/e2e-arch.sh all                  # every case, one at a time, each in its own cluster set; the exit code says if any failed
```

In GitHub it is the workflow `e2e-arch` (Actions, Run workflow): pick one architecture or `all`, which runs one job per
architecture (`anycast` runs design 9 with MetalLB and with Cilium, two jobs). The workflow is started by hand only; it is not part of `ci.yml`.

The table says what each case plays and does not run. `dr-controlplane` and the database operator are played by
`hack/mesh-lab/drc.sh` (the Leases, the scope markers and the order of a move) and by a plain PostgreSQL pod per Member
that is promoted by relabeling it, so a case proves the herd's behavior against the documented dr-controlplane
contract, not dr-controlplane. Every case says so in its job summary. TEST.md has the details, the host requirements and
how to add the next architecture (a line in `hack/e2e-arch/cases.txt`, a workflow option and a case file).

## Using the manifests

Each directory under `manifests/` is one deployment; the data-tier FailoverGroup is KubeDB's and dr-controlplane's to create (it is there so `dependsOn` resolves).
`dc-a`, `dc-b` and `arbiter` are ManagedCluster names; replace them, the image, the host and the Gateway.
Secrets here are placeholders.
