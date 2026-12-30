# 8. Active-passive with k8gb GSLB and the Gateway API

This is [01-hot-standby.md](01-hot-standby.md) with the north-south path made explicit: users reach the
application by a DNS name that k8gb answers from whichever Member is admitted. Each Member runs a Gateway
(any Gateway API implementation), the herd renders an HTTPRoute behind it, and k8gb publishes the Gateway's
address of the open site only. CattleSet renders the route and the `Gslb`; the Gateway, k8gb and the DNS
delegation are the platform team's.

```mermaid
flowchart LR
  user([clients]) --> res["recursive resolver"]
  res -->|"orders-api.cloud.example.com"| edge["edge DNS<br/>delegates cloud.example.com"]
  edge --> cdnsA["k8gb CoreDNS dc-a"]
  edge --> cdnsB["k8gb CoreDNS dc-b"]
  subgraph A["dc-a (Member), serving"]
    a_gw["Gateway<br/>address published"]
    a_app["orders-api x2<br/>admitted"]
    a_gw --> a_app
    a_k["k8gb + Gslb<br/>primaryGeoTag dc-a"]
  end
  subgraph B["dc-b (Member), standby"]
    b_gw["Gateway<br/>address not published"]
    b_app["orders-api x2<br/>running, not admitted"]
    b_gw -. "no endpoints" .-> b_app
    b_k["k8gb + Gslb<br/>reads dc-a through the edge DNS"]
  end
  user ==>|"the address DNS gave"| a_gw
  a_k --- b_k
```

## When to use it

- Users, partners or other organizations reach the application by a public name, and you want the name
  itself to move between Members. This is north-south traffic.
- You do not want a global load balancer you pay for, and you can delegate a DNS zone.
- Your clusters publish through the Gateway API (the HTTPRoute is the only path CattleSet renders for k8gb).

Do not use it for traffic between applications in different clusters (a caller in dc-b that must reach the
open copy in dc-a): DNS answers a client, not a sidecar, and nothing carries the connection across. That is
[06-istio.md](06-istio.md). The two combine: see [networking.md](networking.md).

## How CattleSet achieves it

Everything of [01-hot-standby.md](01-hot-standby.md) applies. The additions are in `spec.traffic`:

- `httpRoute` is required with `gslb` (the webhook rejects a `gslb` without one). CattleSet renders one
  HTTPRoute per site, attached to the Gateway you name in `parentRefs` (the same name in every Member), with
  the local Service as its backend.
- The `Gslb` is `k8gb.io/v1beta1`, the canonical API group, with `spec.resourceRef` to that HTTPRoute and no
  embedded `ingress` (which would make k8gb create an Ingress of its own). It is rendered into the site's
  traffic ManifestWork, so a spoke without the Gateway API or k8gb CRDs cannot make the site read unhealthy.
- `strategy.type` is `failover` with `primaryGeoTag` set to the Lease holder for `ActivePassive`, and
  `roundRobin` for `ActiveActive`. The tag is a DC name, so k8gb's `clusterGeoTag` on each Member must equal
  its OCM managed cluster name.
- `gslb.ttlSeconds` becomes `strategy.dnsTtlSeconds`. It bounds how long a caching resolver keeps the old
  address, so it is part of the failover time (see below).
- k8gb takes the hostnames from the HTTPRoute and the addresses from its Gateway, and judges a site healthy
  from the endpoints of the route's backend Service, which the gate controls. A closed site's Service has no
  endpoints, so its Gateway address is not published.
- The work agent on each Member needs a grant for `httproutes` and `gslbs`:
  `deploy/spoke-work-agent-traffic.yaml` (group `k8gb.io`).

The platform team installs, on each Member: a Gateway API implementation and a Gateway, k8gb with its
CoreDNS exposed through a LoadBalancer, and the DNS delegation of the load balanced zone to the CoreDNS of
every Member. With ExternalDNS (the k8gb default) the NS and glue records are published to the edge DNS for
you; the lab wrote them by hand.

### Manifests

<!-- manifest: 08-k8gb-gslb/00-data-tier.yaml -->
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

<!-- manifest: 08-k8gb-gslb/10-application.yaml -->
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
    # The Gslb points at the HTTPRoute (spec.resourceRef), so the route is required with it.
    # The host is under the zone k8gb is authoritative for (here cloud.example.com).
    gslb: { host: orders-api.cloud.example.com, ttlSeconds: 5 }
    httpRoute:
      parentRefs:
        - { name: public-gw, namespace: gateway-infra, sectionName: http }
```

<!-- manifest: 08-k8gb-gslb/20-platform.yaml -->
```yaml
# The platform team's objects on EACH Member, applied there directly (not through
# CattleSet). The Gateway is the one the herd's HTTPRoute attaches to by name; k8gb reads
# its address (status.addresses) and publishes that address, so the Gateway needs a
# LoadBalancer address of its own in every Member. Any Gateway API implementation does;
# the lab ran Envoy Gateway. k8gb itself is installed from its Helm chart (see the
# document), and the work agent's grant is deploy/spoke-work-agent-traffic.yaml.
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: eg
spec:
  controllerName: gateway.envoyproxy.io/gatewayclass-controller
---
apiVersion: v1
kind: Namespace
metadata:
  name: gateway-infra
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: public-gw
  namespace: gateway-infra
spec:
  gatewayClassName: eg
  listeners:
    - name: http
      protocol: HTTP
      port: 80
      allowedRoutes:
        namespaces:
          from: All
```

The Helm values of k8gb, once per Member (the edge DNS server address is a placeholder). The lab ran with
`extdns.enabled: false` and a delegation written into bind by hand, so that setting is the one thing here
that was not what was measured.

<!-- manifest: 08-k8gb-gslb/30-k8gb-values.yaml -->
```yaml
# Helm values for the k8gb chart (v1.1.0), once per Member: only clusterGeoTag and
# extGslbClustersGeoTags change. clusterGeoTag must equal the Member's OCM managed
# cluster name, because the Gslb's primaryGeoTag is that name. This is not a Kubernetes
# object; the design harness skips it.
k8gb:
  dnsZones:
    - parentZone: example.com
      loadBalancedZone: cloud.example.com
  edgeDNSServers:
    - 10.0.0.53
  clusterGeoTag: dc-a
  extGslbClustersGeoTags: dc-b
coredns:
  serviceType: LoadBalancer
gatewayapi:
  enabled: true
extdns:
  enabled: true
```

Where the numbers below come from: replica counts, `servingDCs`, the ordering steps, and the rendered Gslb
(the canonical group, `resourceRef`, no embedded ingress, `primaryGeoTag` following the holder) are asserted
by `pkg/controller/cattleset/design_scenarios_test.go` against the manifests above. Everything about DNS and
traffic was **measured on real clusters** with `hack/traffic-lab` and is described next.

## What was run

| | |
|---|---|
| Clusters | two kind clusters (kind v0.33.0, Kubernetes v1.35.0, one node each): `cattleset-traffic-dc-a` and `cattleset-traffic-dc-b`, on one private docker network. The OCM hub and the CattleSet controller run on dc-b: this host allows 128 inotify instances and three clusters did not fit, so there is no third location (see README for what that costs) |
| OCM | v1.4.0 (`clusteradm`), real work agents. The hub controller and the gate agents are built from this branch |
| Gateway | Envoy Gateway v1.10.1 in each Member, MetalLB v0.16.2 (L2) giving the Gateway its address |
| k8gb | v1.1.0 (chart), `reconcileRequeueSeconds: 5`, ExternalDNS off |
| DNS | bind 9.20 in a container as the edge server for `example.com`, delegating `cloud.example.com` to the CoreDNS of both clusters (NS and glue written by hand); a second bind as the clients' recursive resolver (`static-stub` for `example.com`, so it follows the delegation and caches by TTL) |
| Database | a real PostgreSQL pod per Member, two independent instances (no replication) |
| Played | dr-controlplane (Leases, markers, FailoverGroup status, the order of a move) and the failure detector (a fixed 10 s wait). `hack/mesh-lab/drc.sh` is the player |
| Clients | two loops at 10 per second each: one asks the resolver on every request (so it follows the TTL), one resolves once and keeps the address (a pooled connection that ignores the TTL). Each connects to the address it was given with the host name in the Host header |

Reproduce with `hack/traffic-lab` (README there): `base.sh`, `k8gb/up.sh`, `hack/mesh-lab/app.sh 08-k8gb-gslb`, then
`k8gb/run.sh steady planned kill` and `k8gb/migrate.sh`. `gslb.ttlSeconds` was 5 for these runs.

## Steady state

| | dc-a | dc-b |
|---|---|---|
| Deployment replicas | 2 | 2 |
| Admitted (Service has endpoints) | yes | no |
| `status.servingDCs` | `[dc-a]` | |
| Gslb | `failover`, `primaryGeoTag: dc-a` | same object, same tag |
| Address DNS gives | dc-a's Gateway | dc-a's Gateway (dc-b's CoreDNS answers with the open site) |

Measured, 30 s: 197 of 197 requests answered, all by dc-a, from the resolving client; 234 of 234 from the pinned
one. The pods of dc-b logged **0** application requests. Asked directly, dc-b's Gateway answers 503, because
the route's backend has no endpoints. No Ingress exists in either Member.

## Planned switchover

The database moves first, then the application's Lease, as in [01](01-hot-standby.md). Under load, 60 s, the move
at +15 s:

| | resolving client | pinned client |
|---|---|---|
| Requests, errors | 401, 28 errors (all 503) | 508, 385 errors (all 503) |
| First answer from dc-b | +4.3 s after the move began | never (it keeps dc-a's address) |
| Longest gap without an answer | 4.0 s | not recovered |
| Answers from dc-a after its Service reached 0 endpoints | 0 | 0 |

The gate closed dc-a and opened dc-b within about a second of the move (dc-a's Service reached 0 endpoints 0.9 s
after it). The rest of the 4.3 s is k8gb noticing dc-b healthy (its requeue is 5 s here) and the resolver's
cache (TTL 5 s). **The closed site never served an application request**: the 503s were answered by dc-a's Gateway,
which had no endpoint, during the interval in which DNS still named it. A client that ignores the TTL stays on the
old address and gets 503 until it reconnects: a GSLB moves clients that resolve, not connections.

## Unplanned loss of dc-a

dc-a's node container was stopped at +15 s (the stop took about 10 s to return), the played dr-controlplane moved
the Leases to dc-b 10 s after that, at +35.3 s:

| | resolving client |
|---|---|
| Requests, errors | 956, 117 errors (113 no address, 4 timeouts) |
| Last answer from dc-a | +15.0 s |
| First answer from dc-b | +37.7 s, 2.4 s after the Leases moved |
| Longest gap without an answer | 22.7 s |

The gap is the stop itself, the lab's 10 s detection, and 2.4 s of gate, k8gb and resolver. For the whole gap
there was no healthy site to name, so the resolver had nothing to return. The pinned client got timeouts to the
dead address for the rest of the run. dr-controlplane's own detection time is not in these figures.

## Failback

Planned, as above: the resolving client had a gap of 4.3 s and 30 errors, 0 answers from dc-b after its Service
reached 0 endpoints. **After the Member had been stopped and started again**, the same failback had a gap of
15.9 s (7 timeouts and 29 503s): the first answer from dc-a came at +31.3 s of the run. The extra 11.6 s was not
investigated; the returning Member's k8gb and CoreDNS, and the resolver's memory of a name server that had been
dead, are the candidates.

## Upgrading a herd that has a legacy Gslb

CattleSet used to render the Gslb in the legacy group `k8gb.absa.oss`. k8gb (v0.19 and later) serves both groups
and migrates a legacy object on request: when the label `k8gb.io/migration-requested=true` is on it, k8gb pauses
the legacy reconcile and creates the `k8gb.io` object (or, if one exists, ignores the legacy one), then labels the
legacy object `k8gb.io/migrated-to-k8gb-io=true`. Two reconcilers never own the same host.

So the controller does not delete the legacy object when it upgrades. For a site whose traffic ManifestWork still
carries a legacy Gslb it renders both: the canonical one, and the legacy one with the request label, applied
server side so the work agent's resync leaves what k8gb wrote to it alone. The ManifestWork reports the migrated
label back (a feedback rule). When it reads `true` the controller stops rendering the legacy object and the work
agent deletes it; k8gb's finalizer lets go without touching the DNSEndpoint, which the canonical object owns. A
k8gb that does not have the new group never reports the label, so the legacy object stays and DNS keeps working:
that is the safe side. The work agent's grant for `k8gb.absa.oss` is needed during this, and can be dropped after.

Measured with the previous CattleSet release rendering the legacy object in both Members, then the controller
replaced by this build under the resolving client: 789 of 789 requests answered, 0 errors, longest gap 0.2 s. The
legacy objects were gone from both Members within 5 s, k8gb's events on the legacy object were `LegacyIgnored` (the
canonical object had been applied first), the DNSEndpoint was owned by the `k8gb.io` Gslb only, and k8gb logged
no error. A k8gb without the `k8gb.io` group was **not** tested.

## Limits

- DNS moves clients that resolve. A client that pins an address, or a proxy that caches it past the TTL, keeps
  reaching the old site, and gets whatever that site's Gateway answers (503 here).
- The failover time includes k8gb's reconcile interval and the TTL, on top of the database's. A longer
  `ttlSeconds` (k8gb's default is 30) lengthens it; it was not measured here.
- With no healthy site there is no answer at all (not a stale one). That is the intended failure.
- k8gb needs the `clusterGeoTag` of each Member to equal its managed cluster name, and its `edgeDNSServers` and
  zone delegation to be reachable from each Member. In the lab k8gb cached a wrong answer for its peer's name
  server from before the glue records were right, and needed a restart: write the delegation first.
- The Gateway must be programmed in every Member with an address of its own: k8gb publishes that address.
- `traffic.gslb` without `traffic.httpRoute` is no longer accepted. A herd that had one before the upgrade keeps
  working (its Service and route are untouched) but gets no Gslb and an event, `GSLBNeedsHTTPRoute`.

## Verified, and not verified

**Verified on real software** (this document's tables): k8gb v1.1.0 with Envoy Gateway v1.10.1 on two kind clusters
with real OCM v1.4.0 and the CattleSet hub controller and gate agents; who answers in steady state, planned
switchover and failback, stopping and restarting a whole Member, all under a resolving and a pinned client with a
real bind edge DNS and resolver, and the upgrade from a legacy Gslb.

**Not verified:** dr-controlplane and KubeDB (played); ExternalDNS publishing the delegation (written by hand);
the default TTL of 30 s; other Gateway implementations; GRPCRoute, TCPRoute and the other route kinds (CattleSet
renders HTTPRoute only); an upgrade against a k8gb without the `k8gb.io` group; the cause of the slow failback
after a Member restart; the real detection time; more than one node per Member or cloud load balancers.
