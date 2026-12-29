# 7. Active-passive over a KubeSlice slice

This is [01-hot-standby.md](01-hot-standby.md) with the application's namespace on a KubeSlice slice that
joins the two Member clusters (a flat overlay network and a DNS name, `orders-api.orders.svc.slice.local`,
that resolves to the exported pods of both Members). Callers on the slice in either Member can reach the
application in the other.

**This architecture is not safe as soon as it is deployed.** KubeSlice's `ServiceExport` selects pods by
label, not a Service, so the gate that closes a site's Service does not reach it. A closed site's pods were in
the slice's DNS answer, and about half of the requests from callers that spread over the answer went to the
closed site (measured below). The fix is one label in the export's selector, and it has a cost that is also
measured: after a switchover the slice keeps sending callers to the closed site for 21 s to more than 78 s.

```mermaid
flowchart LR
  subgraph A["dc-a (Member), serving"]
    a_app["orders-api x2<br/>admitted, serving=true, slice interface"]
    a_cl["slice callers"] --> a_app
    a_db[("orders-db<br/>primary, NOT on the slice")]
    a_app --> a_db
  end
  subgraph B["dc-b (Member), standby"]
    b_cl["slice callers"]
    b_app["orders-api x2<br/>running, not admitted, serving=false, slice interface"]
    b_db[("orders-db<br/>standby, NOT on the slice")]
  end
  b_cl == "orders-api.orders.svc.slice.local<br/>(only serving=true pods are exported)" ==> a_app
  b_app -. "exported only if the ServiceExport selects it" .-> a_cl
  hub["arbiter: OCM hub,<br/>dr-controlplane, CattleSet controller,<br/>KubeSlice controller"] -. ManifestWork, Leases, SliceConfig .-> A
  hub -.-> B
```

How this compares with the other ways of steering traffic: [networking.md](networking.md).

## When to use it

- Callers in the standby Member (a second tier, a batch job) must keep working while their own Member's copy of
  the application is closed, and they accept a failover that takes seconds to more than a minute to reach them
  (see "Failure and failback").
- You already run KubeSlice, or accept running it (Calico, a controller, a worker per Member, a slice gateway
  pair, cert-manager).
- Every caller resolves the slice name again when it connects, and does not pin one address.

Do not use it for the data tier (the database namespace stays off the slice: see "The database path") or when
a closed site answering for up to a minute and a half after a switchover is not acceptable: use
[06-istio.md](06-istio.md), where the mesh followed the gate in under a second, or a GSLB.

## How CattleSet achieves it

Everything of [01-hot-standby.md](01-hot-standby.md) applies. The additions:

- The `orders` namespace is on the slice (the `SliceConfig` lists it). The KubeSlice controller labels the
  namespace on each Member (`kubeslice.io/slice`, `kubeslice.io/inject`) and its webhook adds the slice
  interface to every pod. CattleSet renders the namespace with its own two labels only and does not touch the
  slice's; both sets of labels were present together for the whole run.
- **The `ServiceExport` selects `apps.k8s.appscode.com/serving: "true"` as well as the application label**
  (`20-slice.yaml`). The gate agent keeps that label on the pods of its Member, `true` while the site is
  admitted and `false` when it is closed. This is the only link between the gate and the slice.
- `traffic.network` stays `None`, and `traffic.export` stays removed: the export is the platform team's object,
  applied on every Member (it needs the KubeSlice CRD, which CattleSet's rendering must not depend on), and the
  label it needs already exists.
- No Gslb or HTTPRoute is rendered, as in 06.
- The database namespace is not on the slice.

### Manifests

The data tier's FailoverGroup is KubeDB's and dr-controlplane's; it is listed so that `dependsOn` resolves.

<!-- manifest: 07-kubeslice/00-data-tier.yaml -->
```yaml
# The data tier: the DC-DR Postgres database.
# Its FailoverGroup is created and owned by KubeDB and dr-controlplane. It is listed here
# only so that the application's dependsOn resolves; do not apply it over a database
# that already has one.
apiVersion: apps.k8s.appscode.com/v1
kind: FailoverGroup
metadata:
  name: orders-db
```

<!-- manifest: 07-kubeslice/10-application.yaml -->
```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: orders
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: orders-api-config
  namespace: orders
data:
  LOG_LEVEL: info
  DB_HOST: orders-db.db.svc.cluster.local
---
apiVersion: v1
kind: Secret
metadata:
  name: orders-api-db-credentials
  namespace: orders
type: Opaque
stringData:
  # Placeholder. A synced Secret is copied into a ManifestWork on the hub, so whoever
  # can read ManifestWorks there can read it; real values come from a secret manager.
  password: change-me
---
apiVersion: apps.k8s.appscode.com/v1
kind: FailoverGroup
metadata:
  name: orders-app
spec:
  dependsOn: [orders-db]
---
apiVersion: apps.k8s.appscode.com/v1
kind: PlacementPolicy
metadata:
  name: orders-app-geo
spec:
  clusterSpreadConstraint:
    distributionRules:
      - { clusterName: dc-a, replicaIndices: [], role: Member }
      - { clusterName: dc-b, replicaIndices: [], role: Member }
      - { clusterName: arbiter, replicaIndices: [], role: Arbiter }
    failoverPolicy:
      mode: TwoDC
      failoverGroupRef: { name: orders-app }
---
apiVersion: apps.k8s.appscode.com/v1
kind: CattleSet
metadata:
  name: orders-api
  namespace: orders
spec:
  distributed: true
  replicas: 2
  selector:
    matchLabels: { app: orders-api }
  strategy:
    type: RollingUpdate
    rollingUpdate: { maxSurge: 1, maxUnavailable: 0 }
  template:
    metadata:
      labels:
        app: orders-api
    spec:
      containers:
        - name: api
          image: harbor.local/orders/api:2.4.1
          ports:
            - { name: http, containerPort: 8080 }
          envFrom:
            - configMapRef: { name: orders-api-config }
          env:
            # Lets the application say which site answered. One spec serves both
            # Members, so the site cannot be an env value.
            - name: NODE_NAME
              valueFrom: { fieldRef: { fieldPath: spec.nodeName } }
            - name: DB_PASSWORD
              valueFrom: { secretKeyRef: { name: orders-api-db-credentials, key: password } }
          resources:
            requests: { cpu: 50m, memory: 64Mi }
            limits: { memory: 256Mi }
          # Readiness must not depend on the database: a standby site's database Service
          # has no endpoints, and admission, not readiness, keeps traffic out of it.
          readinessProbe:
            httpGet: { path: /healthz, port: http }
          livenessProbe:
            httpGet: { path: /healthz, port: http }
          volumeMounts:
            - { name: podinfo, mountPath: /etc/podinfo }
      volumes:
        - name: podinfo
          downwardAPI:
            items:
              - { path: serving, fieldRef: { fieldPath: "metadata.labels['apps.k8s.appscode.com/serving']" } }
  podPlacementPolicy: { name: orders-app-geo }
  topology:
    mode: ActivePassive
    standbyReplicas: 2          # a full copy of the herd already runs in the standby DC
  admission:
    minReadyReplicas: 1
  syncResources:
    - { kind: ConfigMap, name: orders-api-config }
    - { kind: Secret, name: orders-api-db-credentials }
  traffic:
    serviceName: orders-api
    ports:
      - { name: http, port: 80, targetPort: http }
```

<!-- manifest: 07-kubeslice/20-slice.yaml -->
```yaml
# The platform team's objects, applied on every Member that serves or may serve. KubeSlice's
# controller labels the orders namespace itself (kubeslice.io/slice, kubeslice.io/inject) once the
# SliceConfig lists it; CattleSet does not render those labels and does not touch them.
# The database namespace (db) is NOT in the SliceConfig.
apiVersion: networking.kubeslice.io/v1beta1
kind: ServiceExport
metadata:
  name: orders-api
  namespace: orders
spec:
  slice: demo
  # A ServiceExport selects pods by label in its own namespace. It does not select the
  # Service, so the gate on the Service does not apply to it. The second label is the one
  # the gate agent puts on a pod (true while the site is admitted, false when closed), and it
  # is what keeps a closed site's pods out of the slice's DNS answer.
  selector:
    matchLabels:
      app: orders-api
      apps.k8s.appscode.com/serving: "true"
  ingressEnabled: false
  ports:
    - { name: http, containerPort: 8080, protocol: TCP }
```

## What was run

| | |
|---|---|
| Clusters | three kind clusters (kind v0.33.0, node image Kubernetes v1.35.0, one node each): `cattleset-hub`, `dc-a`, `dc-b`, one private docker network; MetalLB v0.16.2 (L2). Calico v3.33.1 as the CNI (KubeSlice needs one; kind's default CNI was disabled) |
| OCM | v1.4.0 (`clusteradm`), real work agents; the hub is not on the slice |
| KubeSlice | open source 1.5.0 from `https://kubeslice.github.io/kubeslice/`: `kubeslice-controller` on the hub, `kubeslice-worker` on each Member (worker-operator 1.5.0, `cmd-nsc` 1.5.15, `dns` 0.1.5, slice gateway pair per Member pair), cert-manager from the same repository, one `SliceConfig` named `demo` over the namespace `orders`, the Members' node labeled `kubeslice.io/node-type=gateway`. The chart's default `gcr.io/kubebuilder/kube-rbac-proxy` image no longer exists, so `quay.io/brancz/kube-rbac-proxy:v0.16.0` was set for the controller and the worker; nothing else was changed. The controller and worker images come from the vendor's registry (`harbor.saas1.smart-scaler.io`) |
| CattleSet | the hub controller with its webhook and a gate agent per Member, built from this branch at commit 07b3c45 and deployed from `deploy/`. The standby canary and replicas ownership changes that came later are not in the measured build |
| Database | a real PostgreSQL 17 pod behind `orders-db.db.svc.cluster.local` in each Member: two independent instances, no replication. The Service selects `role=primary`; promotion is relabeling the pod |
| Played | dr-controlplane (Leases, markers, FailoverGroup status, the order of a move) and the failure detector (a fixed 10 s wait). KubeDB is not used. `drc.sh` is the player |
| Application | the CGI application of 06: it answers with the site, the pod and the `serving` label and can insert a row naming the site that wrote it |
| Callers | request loops at 10 per second inside the slice, in a separate client pod per kind of caller and per Member: one that always takes the first address of the slice name ("first address", what curl does), one that picks one of the addresses at random each request ("round-robin"), and one that calls the Member's own Service name. Each resolves the name once a second. Each line records time, status, site and pod. There is no ingress traffic in this run |

Reproduce with `hack/mesh-lab` (`README.md` there): `tools.sh`, `CNI_CALICO=1 up.sh`, `drc.sh seed` and
`start`, `kubeslice.sh`, `app.sh 07-kubeslice` (then apply `20-slice.yaml` on each Member; `checks-slice.sh` does it with
`export_selector`), then `checks-slice.sh clients gate selector newpods agentdown propagation db inject kill
failback`. Raw per-request files are kept by the lab under
`~/cattleset-mesh-lab/results/slice`.

## Does the export bypass the gate

Yes, with the selector a user writes first (`app: orders-api` only). Steady state, dc-a open and dc-b closed (the
dc-a Service has 2 endpoints, the dc-b Service 0), 15 s at 10 requests per second per caller:

| Selector | ServiceImport on the Members | First-address caller | Round-robin caller |
|---|---|---|---|
| `app` only | 4 endpoints: both sites' pods | every answer from dc-a (133 and 132) | 43% to 54% of answers from the closed dc-b (four measurements: 71 of 132, 62 of 137, 67 of 136, 57 of 132) |
| `app` and `serving=true` | 2 endpoints: dc-a's pods | every answer from dc-a | every answer from dc-a (138 and 137) |

The closed site's pods answer (`serving=false` in the body) at their slice addresses from the open site's
client. A first-address caller was answered by dc-a only because the open site's pods were listed first.

## New pods in a closed site

All pods of the closed dc-b were deleted and the Deployment recreated them:

| Selector | What happened |
|---|---|
| `app` only | the new pods were in the ServiceImport 11.5 s later (4 endpoints); 273 answers came from the closed site in 40 s; 3 and 4 errors (callers holding the deleted pods' addresses) |
| `app` and `serving=true` | the ServiceImport did not change at all; 0 errors; 69 answers from the closed site in the first 7.5 s and none after (they are most likely stale answers of the previous phase and the pods in their grace period; not separated) |

A pod is `serving=false` from the moment the agent labels it, so a new pod in a closed site is never
exported. Pod start to Ready in dc-b was 5 s.

## Failure and failback

### Planned switchover and failback (selector with `serving`)

The Leases and the database moved, under load, from dc-a to dc-b, and back. 4 callers (first-address and
round-robin, in both Members), about 550 requests each, **0 errors in every run**. The gate side was fast:

| | After the move began |
|---|---|
| dc-a Service endpoints reach 0 | 0.8 s |
| dc-a pods labeled `serving=false` | 0.6 s to 1.1 s |
| the ServiceImport in dc-b gains dc-b's pods (4 endpoints) | 5.2 s to 8.1 s |
| the ServiceImport lists only dc-b's pods | 18.8 s to 21.1 s |
| **the last answer from the closed dc-a, by caller** | 21.3 s, 55 s, 73 s, 78 s (the 150 s run, four callers); more than 44 s in every 60 s run: the callers were still being answered by the closed site when the run ended |

The slice's DNS follows the ServiceImport, and the callers follow the DNS, slowly and unevenly: the gap
between the ServiceImport changing and a caller's last answer from the closed site was 0 s to 57 s. Why was not
investigated (the DNS plugin's own refresh, the stub in the pod, or the client's resolution once a second).
The failback measured the same: the dc-b Service had 0 endpoints 0.9 s after the move, the ServiceImport on dc-b was
empty from 15.4 s and listed dc-a's pods from 23.5 s, and the callers were still answered by the closed dc-b at
the end of the 60 s run: every answer, 546 to 549 per caller, came from dc-b.

With the `app`-only selector the planned switchover also gave 0 errors, and the closed site kept answering:
408 answers came from dc-a after its Service had reached 0.

### The gate agent of a Member is down

dc-a's gate agent was scaled to 0, then the planned switchover to dc-b was made. 30 s later dc-a's Service still
had 2 endpoints and its pods still had `serving=true`, so the export still listed them; all 644 requests of 70 s
were answered by dc-a (0 errors), while `status.servingDCs` was `["dc-b"]`. After the agent was back, dc-a
still answered until the end of the loop (28 s later). The export follows the gate agent exactly as the Service does, so it
widens nothing: with the agent down both are open. It is the fail-static behavior of 01.

### Losing a whole Member

The dc-a node container was stopped under load from dc-b (three callers there), the lab moved the Leases and
promoted dc-b 10 s after the stop finished. dc-a's pods were the only exported ones before the move.

| Caller in dc-b | Result in a 170 s run |
|---|---|
| the local Service name `orders-api.orders.svc.cluster.local` | the dc-b Service has no endpoints until the move: 41 errors, all before the move. First answer 0.3 s after the move; 1234 of 1275 answered |
| slice name, first address | **0 answers after the stop.** The first address is a dead dc-a pod's; every request timed out for the rest of the run (73 errors, 212 requests) |
| slice name, round-robin | first answer from dc-b 34.6 s after the move, 36 answered and 71 errors (half the picks are dead dc-a addresses); longest gap 54.9 s |

At the end of the run, 145 s after the stop, the ServiceImport on dc-b still listed dc-a's two dead pods next to
dc-b's. KubeSlice had not removed the endpoints of a Member that stopped: only after dc-a was restarted (API server
ready after 5 s, all pods running after 68 s) and its pods came back closed did the list shrink to dc-b's pods
(within 73 s). So after the loss of a Member, slice callers need to skip dead addresses themselves; the closed Service of the
local Member is the only path that worked without that. 06 had the same problem without outlier detection and the rule fixed it; no equivalent setting
of the slice was tried.

## The database path

The database namespace stays off the slice. Measured with dc-a holding the primary:

- Application namespace on the slice, database namespace not: the standby (dc-b) application pod's write to
  `orders-db.db.svc.cluster.local` was refused (the Service in dc-b has no endpoints); dc-a's succeeded; dc-a's
  database held the row, dc-b's none.
- Database namespace on the slice too (listed in the `SliceConfig`, the database pods restarted so that they
  got a slice interface, `cmd-nsc-init` and `cmd-nsc` beside postgres): the write by the Service name was
  still refused, but the standby pod connecting to the **primary's slice address** (10.50.0.8) wrote a row into
  dc-a's database. Any pod on the slice can do that: the slice makes the database pod's address reachable
  from the other Member, and nothing in the gate covers an address. A `ServiceExport` of the database was not
  tried.

Keep the database namespace off the slice. This is the rule of `DESIGN.md` and it is now backed by a measurement.

## Slice injection

- The webhook injects `cmd-nsc-init` (an init container) and `cmd-nsc` (a second container) into the pods, and
  the pod gets an `nsm0` interface with a slice address (10.50.x.x). It also mutates the Deployment's pod template (annotations
  `kubeslice.io/status: injected`, `networkservicemesh.io`, `ns.networkservicemesh.io`) when CattleSet creates it.
- The Deployment's generation stayed 1 and observed 1 with one ReplicaSet per Member: no churn, no rollout loop
  against CattleSet's renderer. `status.conditions` showed no `Available`, `PostureConverged` or
  `SitesHealthy` that was false.
- The namespace labels of the slice and CattleSet's coexisted. A rewrite of the Namespace by CattleSet (a
  change that re-renders it) was not forced.

## Should CattleSet render the ServiceExport

**No.** What was missing was not a rendered object but one label, `apps.k8s.appscode.com/serving`, which exists. The
export is the platform's (a CRD CattleSet cannot assume, another API group, one object per Member that the owner of
the slice manages), and rendering it would give CattleSet a second selector to keep right against a controller it
does not own. `traffic.export` stays removed and rejected. What changes is the rule: "a stateless CattleSet does not
use KubeSlice" is now "its database path never uses KubeSlice" (AGENTS.md, DESIGN.md, README.md), and the
export's selector is documented with a test that the manifest keeps it.

## Limits

- **The selector is the only gate.** An export that selects only the application label undoes the gate silently
  (about half the answers from the closed site). The test in this repository checks the manifest, not what a
  platform team applies.
- **The slice follows a switchover for 21 s to more than 78 s**, with callers uneven. The closed site's pods
  answer in the meantime. 0 errors, but traffic goes to a site the gate has closed.
- **A Member that is lost stays in the slice's answer**, and a first-address caller never recovers (145 s
  measured). Callers need their own retry across addresses.
- The slice DNS answers A records only; a client that asks for AAAA first waited 2 s per lookup in the lab's
  client image, and the slice's DNS stub in a pod did not tolerate two request loops in the same pod. The lab used
  `curl -4` and one client pod per kind of caller.
- The database namespace must be off the slice (see above).
- A slice needs Calico (or another supported CNI), a worker and gateway pair per Member, node labels, cert-manager
  and a vendor registry for the images. None of that is CattleSet's.
- The control plane needs a third location for automatic failover: see the README.

## Verified, and not verified

**Verified on real software** (this document's tables): KubeSlice 1.5.0 (controller, two workers, one slice) on
two kind clusters with Calico v3.33.1, real OCM v1.4.0 and the CattleSet hub controller and gate agents; whether
an export bypasses the gate and what the label does; new pods in a closed site; planned switchover and failback
under load; the gate agent down; the loss and return of a whole Member; the database path in two slice
configurations; slice injection into the Deployment CattleSet renders.

**Not verified:** dr-controlplane and KubeDB (played; two independent databases); the real detection time; ingress
and north-south traffic (none was sent); KubeSlice's ingress and `ServiceExport` `ingressEnabled`; a `ServiceExport`
of the database; slice network policies (`isolationEnabled` was false); a slice over more than two clusters or
more than one node; two CattleSets calling each other; why the callers lag the ServiceImport; whether a different
client resolver, or a smaller DNS cache, shortens the 78 s; the standby canary and replicas ownership changes
that came after the measured build; upgrades of KubeSlice or CattleSet while the slice is up.
