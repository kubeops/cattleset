# 6. Active-passive over an Istio multicluster mesh

This is [01-hot-standby.md](01-hot-standby.md) with the two Member clusters joined in one Istio mesh
(multi-primary, multi-network, an east-west gateway in each). Callers in either Member, and the ingress
gateway of either Member, reach the application through its Service name, and the mesh finds the open site
by itself. CattleSet changes nothing for this: the closed site's Service has no endpoints, so the mesh has
none to offer.

```mermaid
flowchart LR
  user([clients]) --> ingA["ingress gateway dc-a"]
  user --> ingB["ingress gateway dc-b"]
  subgraph A["dc-a (Member), serving"]
    ingA --> a_app["orders-api x2<br/>admitted, sidecar"]
    a_cl["in-mesh callers"] --> a_app
    a_db[("orders-db<br/>primary, not in the mesh")]
    a_app --> a_db
    a_ew{{"east-west gateway"}}
  end
  subgraph B["dc-b (Member), standby"]
    ingB -. "no local endpoint" .-> b_ew{{"east-west gateway"}}
    b_cl["in-mesh callers"] -.-> b_ew
    b_app["orders-api x2<br/>running, not admitted, sidecar"]
    b_db[("orders-db<br/>standby, not in the mesh")]
  end
  b_ew == "mTLS passthrough to the open site" ==> a_ew
  a_ew --> a_app
  hub["arbiter: OCM hub,<br/>dr-controlplane, CattleSet controller"] -. ManifestWork, Leases .-> A
  hub -.-> B
```

## When to use it

- Callers in the standby Member (a second tier, a batch job, an ingress gateway there) must keep working
  while their own Member's copy of the application is closed: the mesh sends them to the open site.
- You already run Istio multicluster, or accept running it, and you want application-to-application
  failover without a client-side retry or a GSLB for in-cluster traffic.
- The database stays out of the mesh: see "The database path" below. That is a hard requirement of this
  architecture, not a tuning option.

Do not use it for a data tier that must be reached across Members: the gate keeps the application off a
standby database on purpose, and a mesh that carries the connection undoes that.

## How CattleSet achieves it

Everything of [01-hot-standby.md](01-hot-standby.md) applies: `topology.mode: ActivePassive`, the
application's FailoverGroup `dependsOn` the database's, one gated Service per site. The additions:

- The pod template carries `sidecar.istio.io/inject: "true"`. CattleSet renders each Member's Namespace
  with its own two labels only, so the sidecar is requested on the pod and does not depend on a namespace
  label (which a namespace label added by the platform team would also satisfy: see "Sidecar injection").
- The Service keeps the port name `http` (Istio reads the protocol from it) and is a plain ClusterIP.
- `traffic.network` stays `None` (the only value accepted). Nothing in the measurements below needed
  CattleSet to render a mesh object: see "Is `traffic.network: Istio` worth it".
- No Gslb or HTTPRoute is rendered; the north-south path is an Istio ingress gateway in each Member, which
  is the platform team's object (`20-mesh.yaml`).
- The platform team adds one `DestinationRule` with outlier detection (see "Losing a whole Member").
- The database namespace is not injected, or the database host is made cluster-local.

### Manifests

The data tier's FailoverGroup is KubeDB's and dr-controlplane's; it is listed so that `dependsOn` resolves.
Replicas are 2 here only because that is what the lab ran; scale them as in 01.

<!-- manifest: 06-istio/00-data-tier.yaml -->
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

<!-- manifest: 06-istio/10-application.yaml -->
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
        # The sidecar is requested on the pod, not on the namespace. CattleSet renders the
        # Namespace on each Member with its own labels only, so a label that must be on the
        # namespace is the platform team's to put there; this one travels with the pod.
        sidecar.istio.io/inject: "true"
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

<!-- manifest: 06-istio/20-mesh.yaml -->
```yaml
# The platform team's objects on EACH Member, applied there directly (not through CattleSet, and
# not through a ManifestWork: a stock klusterlet may not apply Istio kinds). They are what the
# measurements in design/06-istio.md ran with. The east-west gateway, the shared root CA and the
# remote secrets are the Istio multicluster install itself and are not repeated here.
apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: orders
  namespace: istio-ingress
spec:
  selector: { istio: ingress }
  servers:
    - port: { number: 80, name: http, protocol: HTTP }
      hosts: [orders-api.example.com]
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: orders
  namespace: istio-ingress
spec:
  hosts: [orders-api.example.com]
  gateways: [orders]
  http:
    - route:
        - destination: { host: orders-api.orders.svc.cluster.local, port: { number: 80 } }
---
# Without this, a caller keeps sending to the endpoints of a Member that is gone: istiod
# cannot learn that a remote cluster stopped, so it keeps its last endpoints. Create it in
# the namespace of every caller of orders-api (the measurements ran it in the ingress
# gateway's namespace and in the in-mesh client's).
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: orders-outlier
  namespace: istio-ingress
spec:
  host: orders-api.orders.svc.cluster.local
  trafficPolicy:
    outlierDetection:
      consecutive5xxErrors: 1
      consecutiveGatewayErrors: 1
      interval: 1s
      baseEjectionTime: 30s
```

The mesh itself (shared root CA, `istiod` and an east-west gateway in each Member, the remote secrets,
`samples/multicluster/expose-services.yaml`) is Istio's multicluster install, followed as in the Istio
documentation; `hack/mesh-lab/istio.sh` is the exact sequence that was run.

Where the numbers below come from: replica counts, `servingDCs` and the ordering steps are asserted by
`pkg/controller/cattleset/design_scenarios_test.go` against the manifests above (the hot-standby scenario
run on this unit, which also asserts that no Gslb or HTTPRoute is rendered), and the mesh objects are
checked by `TestDesignIstioMeshObjects`. Everything about traffic was **measured on real clusters** with
the scripts in `hack/mesh-lab`, and is described next; the test cannot run Istio.

## What was run

| | |
|---|---|
| Clusters | three kind clusters (kind v0.33.0, node image Kubernetes v1.35.0, one node each): `cattleset-hub`, `dc-a`, `dc-b`, on one private docker network; MetalLB v0.16.2 (L2) gives the gateways LoadBalancer addresses |
| OCM | v1.4.0 (`clusteradm`), real work agents; the hub is not in the mesh |
| Istio | 1.32.2, `istioctl install`, multi-primary on different networks (`network1` = dc-a, `network2` = dc-b), east-west gateway and remote secrets as documented; ingress gateway from the release's `gateway` chart |
| CattleSet | the hub controller with its webhook and a gate agent per Member, built from this branch at commit 07b3c45 and deployed from `deploy/`. The standby canary and replicas ownership changes that came later are not in the measured build |
| Database | a real PostgreSQL 17 pod behind `orders-db.db.svc.cluster.local` in each Member: two independent instances, no replication. The Service selects `role=primary`; promotion is relabeling the pod |
| Played | dr-controlplane (Leases, markers, FailoverGroup status, the order of a move) and the failure detector (a fixed 10 s wait). KubeDB is not used. `drc.sh` is the player |
| Application | a CGI script that answers with the site (from the node name), the pod and the `serving` label, and can insert a row into `orders-db` naming the site that wrote it |
| Callers | a request loop at 10 per second in each of four places: an in-mesh client pod in dc-a, one in dc-b, and curl from the host through each Member's ingress gateway. Each line records time, status, site and pod |

Reproduce with `hack/mesh-lab` (`README.md` there): `tools.sh`, `up.sh`, `drc.sh seed` and `start`, `istio.sh`,
`istio-ingress.sh`, `clients.sh`, `app.sh 06-istio`, then `checks-istio.sh steady planned locality dbleak
inject kill killdr`. Raw per-request files are kept by the lab under `~/cattleset-mesh-lab/results/istio`.

## Steady state

| | dc-a | dc-b |
|---|---|---|
| Deployment replicas | 2 | 2 |
| Admitted (Service has endpoints) | yes | no |
| `status.servingDCs` | `[dc-a]` | |

Measured, 20 s at 10 requests per second from each of the four sources (about 180 requests each):

- Every request was answered by dc-a, from the in-mesh callers of both Members and from both ingress
  gateways: 0 errors, 0 answers from dc-b. Callers in dc-b, and the ingress gateway of dc-b, reach dc-a
  across the east-west gateway.
- The east-west gateway of dc-a holds two upstream hosts for `orders-api` (dc-a's pods) and had accepted
  connections for them; the east-west gateway of dc-b holds none for `orders-api`, so it has nothing to
  pass a connection to. (The gateways pass TLS through, so their counters are connections, not requests.)
- The standby pods' own request log (`httpd -vv`) counted the same number of application requests before
  and after the run (2078 and 1876): the closed site received nothing.

## Unplanned loss of dc-a

The data-tier ordering is [01](01-hot-standby.md)'s and was played, not run. What was measured is the
traffic when the whole Member goes away: the dc-a node container was stopped, 10 s later the lab moved the
Leases and promoted dc-b (so dc-b opened about 1 second after that), under load from dc-b only (the dc-a
callers died with it).

| | no DestinationRule | with the outlier-detection DestinationRule |
|---|---|---|
| In-mesh caller in dc-b | 271 requests, 223 ok, 48 errors | 1141 requests, 1128 ok, 13 errors |
| Ingress gateway of dc-b | 271 requests, 224 ok, 47 errors | 1180 requests, 1168 ok, 12 errors |
| Longest gap without an answer | 21.3 s (mesh), 19.2 s (ingress) | 21.3 s (mesh), 21.6 s (ingress) |
| First answer from dc-b | about 1 to 2 s after the move | about 1 to 2 s after the move |
| After dc-b opened | **an error (a 2 s timeout) in about one request in three, until the end of the 150 s run** | no error |

The gap is the same in both: it is the stop itself (the container took about 10 s to stop), the lab's 10 s
detection and about 1 s of gate and mesh convergence. Of the errors with the rule, 10 of the mesh's 13 and
all 12 of the ingress's fall in the gap; the other 3 were in the first 10 s of the run, just after the rule
was applied, and were not investigated.

The cause of the errors without the rule: Istio keeps the endpoints it last learned from a remote
cluster when it can no longer reach that cluster's API server. After dc-b opened, callers had dc-b's pods and
dc-a's old east-west gateway address, and every third request went to the dead address. Outlier detection
ejects it after the first failure. **Without it a loss of a Member is not survived**, even though CattleSet and the
gate did everything right.

`dr-controlplane`'s own detection time is not in these figures; `docs/production-guide.md` has its measured
database outages (75 to 88 s for a stopped VM).

## Planned switchover

1. The database moves first (the old holder's gate closes, the new one's opens), then the application's Lease,
   as in [01](01-hot-standby.md). In the lab the gate agents closed dc-a and opened dc-b about 0.8 s
   after `drc.sh move` began.
2. Under load (60 s, move at +15 s):

| | errors | longest gap | answers from the closing site after its Service endpoints reached 0 |
|---|---|---|---|
| Mesh callers, ingress (dc-a to dc-b) | 1 or 2 of about 540 each, all 503 | 0.2 to 0.3 s | 0 |
| Mesh callers, ingress (dc-b to dc-a, failback) | 0 of about 540 each | 0.1 s | 0 |

The endpoint counts were polled twice a second, so "0" is exact to about half a second. The established
connections of the callers moved with the endpoints: no request reached the closed site, and the few 503s are
the requests in flight at the flip.

Both sites are never open at the same time, so in this architecture no caller can be sent to both.

## Failback

Planned, as in 01: a switchover back to dc-a, measured above with 0 errors in all four sources when the
DestinationRule is present. After the Member was stopped and started again (the API server answered 4 to 5 s
after `docker start`, all pods Running about 43 s after it in the first run), the failback under load had, without the rule,
3 and 4 timeouts in the two mesh loops (a gap of 4.9 and 6.4 s starting 15 s after the move began; not
investigated) and none through the ingress; with the rule it had none anywhere.

The returning dc-a database pod must not resume as primary: the lab starts every database pod as `standby` and
promotes by label, as the operator's fencing would.

## The database path

Measured with the standby's application pod (dc-b) writing to `orders-db.db.svc.cluster.local` while dc-a
holds the primary, and the row counted in each Member's database:

| Database namespace | dc-b (standby) pod writes | dc-a (primary) pod writes |
|---|---|---|
| not injected (the lab default) | fails, the sidecar closes the connection: no endpoint | succeeds, row in dc-a |
| injected, no mesh setting | **succeeds, and the row is in dc-a's database, with writer dc-b** | succeeds |
| injected, `meshConfig.serviceSettings` `clusterLocal: true` for the database host | fails | succeeds |

So a standby pod can reach and write to the primary across the mesh, and it does as soon as the
database pods have a sidecar. Two mitigations worked, each measured: **do not inject the database namespace**
(Istio does not offer a pod without a sidecar to a caller on another network), or make the host cluster-local:

```yaml
# meshConfig of istiod (the "istio" ConfigMap in istio-system, or meshConfig in the IstioOperator), in each Member
serviceSettings:
  - settings:
      clusterLocal: true
    hosts:
      - orders-db.db.svc.cluster.local
```

With the namespace not injected, the dc-b application also wrote locally to dc-b's database after the lab
promoted dc-b (the failover run above). Not measured: `clusterLocal` after a promotion, a database operator that
requires a sidecar, replication.

## Locality load balancing

Measured on a stand-in, because the gated Service has only one open site at a time and locality has nothing
to choose between: an ungated Service `orders-open` over both sites' ready pods, callers in both Members, 15 s each.

| Configuration | caller in dc-a | caller in dc-b |
|---|---|---|
| no locality labels, no rule | dc-a 66, dc-b 67 | dc-a 66, dc-b 67 |
| region and zone labels on the nodes, no rule | dc-a 66, dc-b 65 | dc-a 66, dc-b 65 |
| labels and a DestinationRule with `localityLbSetting` and outlier detection | dc-a 134 | dc-b 134 |
| the same, all of dc-a's pods removed at +5 s | dc-b from +5.1 s, 0 errors | dc-b only |

So without a DestinationRule the mesh splits evenly across the Members; with one it keeps calls local and
fails over. For the gated `orders-api` the setting changes nothing in this architecture (one open site).
It matters only where both sites serve: not measured with a CattleSet `ActiveActive` herd.

## Sidecar injection

- With the label on the pod template, the pods ran `istio-init`, `istio-proxy` (a native sidecar, listed
  among the init containers) and `api`, and passed readiness and the downward-API `serving` file as before.
- CattleSet renders the Namespace with only `apps.k8s.appscode.com/cattleset-name` and `-namespace`. A label
  added to the Member's namespace afterwards (`istio-injection: enabled`) was still there after the herd's
  ConfigMap was edited and the new value had reached the Member through the dependency ManifestWork. Whether
  the Namespace object itself was re-applied was not checked. Because the Namespace and the Deployment arrive
  in different ManifestWorks, relying on the namespace label for the first pods is a race; the pod label is not.
- No rejection by the webhook of `sidecar.istio.io/inject` (the manifests pass `TestDesignManifestsPassTheWebhook`).

## Is `traffic.network: Istio` worth it

On what was measured, **no**. Everything that has to be true is already true: the closed site has no endpoints
and so the mesh offers none (0 answers from a closed site in every run), the pod label injects, and the database
is protected by two mesh settings that belong to the platform. What mattered most (outlier detection, the
cluster-local database host) is mesh policy about the callers and the database namespace, which CattleSet does not
own and cannot render for namespaces it does not manage. It stays `None`.

## Limits

- **Outlier detection is mandatory** for surviving the loss of a Member (above). It must exist in the
  namespace of every caller.
- **The database must be outside the mesh or cluster-local**, otherwise a standby application writes to the
  primary of the other Member, which is the one thing the gate exists to prevent.
- A request in flight at a switchover can get a 503 (1 or 2 of about 540 here). Retries in the callers, or an Istio
  `retries` policy, were not measured.
- Established connections survive the gate closing only as far as the mesh moves them (here nothing reached the
  closed site); a long-lived connection that bypasses the mesh still needs the application to watch the
  `serving` label, as in 01.
- Istio needs a LoadBalancer for the east-west gateway and the API servers of the Members reachable from each
  other's `istiod`, and a shared root CA. None of that is CattleSet's; the lab used MetalLB and a docker network.
- The control plane needs a third location for automatic failover: see the README.

## Verified, and not verified

**Verified on real software** (this document's tables): Istio 1.32.2 multi-primary multi-network on two kind
clusters with real OCM v1.4.0 and the CattleSet hub controller and gate agents; who answers in steady state from
in-mesh callers and ingress gateways of both Members, the east-west gateways' upstream hosts, planned switchover and
failback under load, stopping and restarting a whole Member under load with and without outlier detection, the
database path in three mesh configurations, locality settings on an ungated Service, sidecar injection through a
pod label.

**Not verified:** dr-controlplane and KubeDB (played; the databases are two independent instances); the real
detection time; two CattleSets calling each other (the callers were plain clients standing for a tier); Gateway API
(`traffic.httpRoute`) with Istio; Istio ambient mode; strict mTLS policies; more than one node or cloud load
balancers; the three later changes to the CattleSet controller; behavior with a gate agent down (measured for
KubeSlice, not for Istio); the 3 early errors with the rule and the failback gap without it.
