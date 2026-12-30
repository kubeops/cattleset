# 9. Active-passive with an anycast address over BGP

This is [01-hot-standby.md](01-hot-standby.md) with one address that both Member clusters advertise to the
network by BGP. A client sends to that address and the routers deliver it to whichever Member advertises it.
CattleSet makes sure only the admitted site does: the closed site's Service has no endpoints, and both BGP speakers
(MetalLB, Cilium) stop advertising a LoadBalancer address from a node that has nothing behind it. There is no DNS to
wait for and no mesh.

```mermaid
flowchart LR
  user([clients]) --> router{{"router / ToR<br/>ECMP over what it hears"}}
  subgraph A["dc-a (Member), serving"]
    a_bgp["BGP speaker<br/>advertises 10.200.0.10/32"]
    a_app["orders-api x2<br/>admitted"]
    a_bgp --> a_app
  end
  subgraph B["dc-b (Member), standby"]
    b_bgp["BGP speaker<br/>withdraws the address"]
    b_app["orders-api x2<br/>running, not admitted<br/>Service has no endpoints"]
  end
  a_bgp == "eBGP" ==> router
  b_bgp -. "no route" .-> router
  router ==> a_bgp
  hub["arbiter: OCM hub,<br/>dr-controlplane, CattleSet controller"] -. ManifestWork, Leases .-> A
  hub -.-> B
```

## When to use it

- The clients are inside a network you run (a data center, a campus, a private cloud) and a router, or a pair of them,
  speaks BGP with your clusters. This is north-south traffic to a single address, with no name to move.
- You want failover in a second or two when the open site changes, and no TTL to wait for.
- The traffic is TCP or UDP to one address, and the address may be one that the platform team owns.

Do not use it when the clients are on the public internet and you do not control a router that speaks BGP to both
sites (use [08-k8gb-gslb.md](08-k8gb-gslb.md)), for traffic between applications across clusters (use
[06-istio.md](06-istio.md)), or when the two sites are in one layer 2 domain with no router (a plain L2 address
cannot be in two clusters). The options are compared in [networking.md](networking.md).

## How CattleSet achieves it

Everything of [01-hot-standby.md](01-hot-standby.md) applies. The addition is `traffic.network.type: Anycast`:

```yaml
traffic:
  serviceName: orders-api
  ports: [{ name: http, port: 80, targetPort: http }]
  network:
    type: Anycast
    anycast:
      provider: MetalLB     # or Cilium
      vip: 10.200.0.10      # the same in every Member
      # pool: anycast       # MetalLB only: the IPAddressPool, when the address is in more than one
```

CattleSet then renders the herd's Service in every Member as a `LoadBalancer` that asks for that address
(`metallb.io/loadBalancerIPs`, plus `metallb.io/address-pool` when `pool` is set; or `lbipam.cilium.io/ips`) with
`externalTrafficPolicy: Local` unless you set another. The gate keeps working on the selector as before, so the closed
site's Service has no endpoints. The webhook:

- requires the provider and a routable unicast address, and rejects `pool` under Cilium;
- rejects a Service type other than `LoadBalancer`, and the provider's address annotations in `traffic.service`
  (the address comes from `anycast`);
- **rejects `externalTrafficPolicy: Cluster` under Cilium**, for the reason measured below.

Cilium and MetalLB specific fields exist only under `traffic.network.anycast`. A herd without `traffic.network` renders
exactly the Service it did before, and a herd with `type: Istio` or `None` has no BGP field.

What CattleSet does not own and does not render: the BGP speaker's own configuration (peers, advertisements, address
pools), the router, and the Member's network. Working examples of those are below, and they are what the measurements ran with.

### Manifests

The data tier is as in [01-hot-standby.md](01-hot-standby.md) and is listed so that `dependsOn` resolves.

<!-- manifest: 09-anycast-bgp/metallb/00-data-tier.yaml -->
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

The herd, with MetalLB:

<!-- manifest: 09-anycast-bgp/metallb/10-application.yaml -->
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
    # Every Member's Service is a LoadBalancer holding the same address, and MetalLB
    # advertises it over BGP from a node only while the Service has an endpoint there. The
    # gate gives a closed site's Service none, so only the admitted site attracts traffic.
    # externalTrafficPolicy is Local unless set: see design/09-anycast-bgp.md.
    network:
      type: Anycast
      anycast:
        provider: MetalLB
        vip: 10.200.0.10
```

What the platform team applies in each Member for MetalLB (MetalLB v0.16.2, its default native BGP
implementation; `holdTime` is the only timer it accepts there):

<!-- manifest: 09-anycast-bgp/metallb/20-metallb.yaml -->
```yaml
# The platform team's objects on EACH Member, applied there directly (not through CattleSet).
# MetalLB runs in BGP mode and peers with the router. The pool holds only the shared
# address and is never assigned automatically: a Service gets it by naming it, which is
# what CattleSet renders for traffic.network.type Anycast. Every Member has the same pool;
# only myASN differs (64513 in dc-a, 64514 in dc-b, as the router expects).
apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  name: anycast
  namespace: metallb-system
spec:
  addresses:
    - 10.200.0.10/32
  autoAssign: false
---
apiVersion: metallb.io/v1beta2
kind: BGPPeer
metadata:
  name: router
  namespace: metallb-system
spec:
  myASN: 64513
  peerASN: 64512
  peerAddress: 172.31.0.250
  holdTime: 9s
---
apiVersion: metallb.io/v1beta1
kind: BGPAdvertisement
metadata:
  name: anycast
  namespace: metallb-system
spec:
  ipAddressPools:
    - anycast
  aggregationLength: 32
```

The herd with Cilium differs by two lines (`provider: Cilium`, and no `pool`); the data tier is the same file. What the
platform team applies in each Member for Cilium (v1.19.12 with `bgpControlPlane.enabled=true` and
`kubeProxyReplacement=true`):

<!-- manifest: 09-anycast-bgp/cilium/10-application.yaml -->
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
    # Every Member's Service is a LoadBalancer holding the same address, and Cilium
    # advertises it over BGP from a node only while the Service has an endpoint there. The
    # gate gives a closed site's Service none, so only the admitted site attracts traffic.
    # externalTrafficPolicy is Local unless set: see design/09-anycast-bgp.md.
    network:
      type: Anycast
      anycast:
        provider: Cilium
        vip: 10.200.0.10
```

<!-- manifest: 09-anycast-bgp/cilium/20-cilium.yaml -->
```yaml
# The platform team's objects on EACH Member, applied there directly (not through CattleSet).
# Cilium (kube-proxy replacement and the BGP control plane enabled at install: helm values
# bgpControlPlane.enabled=true) peers with the router and advertises the shared address.
# The address pool holds only the shared address and is handed to a Service that names it,
# which is what CattleSet renders for traffic.network.type Anycast. Every Member has the
# same objects; only localASN differs (64513 in dc-a, 64514 in dc-b, as the router expects).
apiVersion: cilium.io/v2
kind: CiliumLoadBalancerIPPool
metadata:
  name: anycast
spec:
  blocks:
    - cidr: 10.200.0.10/32
  # Only a Service that asks for the address by annotation may take it.
  serviceSelector:
    matchLabels:
      apps.k8s.appscode.com/cattleset-name: orders-api
---
apiVersion: cilium.io/v2
kind: CiliumBGPPeerConfig
metadata:
  name: router
spec:
  timers:
    holdTimeSeconds: 9
    keepAliveTimeSeconds: 3
  families:
    - afi: ipv4
      safi: unicast
      advertisements:
        matchLabels:
          advertise: anycast
---
apiVersion: cilium.io/v2
kind: CiliumBGPAdvertisement
metadata:
  name: anycast
  labels:
    advertise: anycast
spec:
  advertisements:
    - advertisementType: Service
      service:
        addresses: [LoadBalancerIP]
      # A selector is required; this one matches every Service.
      selector:
        matchExpressions:
          - { key: apps.k8s.appscode.com/cattleset-name, operator: Exists }
---
apiVersion: cilium.io/v2
kind: CiliumBGPClusterConfig
metadata:
  name: router
spec:
  bgpInstances:
    - name: anycast
      localASN: 64513
      peers:
        - name: router
          peerASN: 64512
          peerAddress: 172.31.0.250
          peerConfigRef:
            name: router
```

(The Cilium unit's data tier, `09-anycast-bgp/cilium/00-data-tier.yaml`, is the MetalLB unit's with the same content.)

<!-- manifest: 09-anycast-bgp/cilium/00-data-tier.yaml -->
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

The router. Any router that speaks eBGP and does equal cost multipath works; the lab used FRRouting 10.3.0 in a container
(`hack/traffic-lab/anycast/router.sh`), peering with the nodes of both Members, keepalive 3 s and hold time 9 s:

```text
router bgp 64512
 bgp router-id 172.31.0.250
 no bgp ebgp-requires-policy
 no bgp network import-check
 bgp bestpath as-path multipath-relax
 neighbor 172.31.0.2 remote-as 64513
 neighbor 172.31.0.2 timers 3 9
 neighbor 172.31.0.3 remote-as 64514
 neighbor 172.31.0.3 timers 3 9
 address-family ipv4 unicast
  maximum-paths 8
 exit-address-family
```

`multipath-relax` is needed because the two Members are different autonomous systems (it lets the router use both
paths when both advertise, which is the transition of a switchover). With one AS per Member as here, a closed Member is not
a path at all.

## What was run

| | |
|---|---|
| Clusters | two kind clusters (kind v0.33.0, Kubernetes v1.35.0, one node each): `cattleset-traffic-dc-a`, `cattleset-traffic-dc-b`, one docker network; no cloud, no sysctl change, no privileged container |
| OCM | v1.4.0, real work agents; the hub and the CattleSet controller on dc-b (the host's inotify limit allows no third cluster, so the OCM add-on and placement controllers were scaled to 0) |
| MetalLB | v0.16.2, BGP mode (native), the lab's other addresses stayed on its L2 pool |
| Cilium | 1.19.12 as the CNI, kube-proxy replacement, BGP control plane v2 (`CiliumBGPClusterConfig`); the clusters were rebuilt for it (one stack at a time) |
| Router | FRRouting 10.3.0 in a container on the same network, eBGP to both nodes, ECMP; two client containers behind it, each sending 10 requests per second to the shared address |
| CattleSet | the hub controller, webhook and gate agents built from this branch |
| Played | dr-controlplane (Leases, markers, the order of a move, a fixed 10 s failure detection) and the databases (two independent PostgreSQL pods), as in [06-istio.md](06-istio.md). Losing "a whole Member" is stopping `dc-a`, which is not the hub; losing `dc-b` was not tested |

Reproduce: `hack/traffic-lab/base.sh` (for Cilium: `CNI_CILIUM=1 NO_METALLB=1 hack/traffic-lab/base.sh`), `anycast/router.sh up`,
`anycast/metallb.sh` or `anycast/cilium.sh`, `hack/mesh-lab/app.sh 09-anycast-bgp/metallb` (or `/cilium`), then
`anycast/run.sh steady policy planned kill`. Raw per-request files are under `~/cattleset-traffic-lab/results`.

## Steady state, and what a closed site does

With the herd open in dc-a, the router held one path for the address, to dc-a's node, for both providers. Over 30 s from
two clients (10 requests per second each) every request was answered by dc-a, with MetalLB 238 of 238 and with Cilium
240 of 240, and dc-b's pods served no application request.

The question the design depends on, measured: does the provider advertise the address from a Member whose Service has no
endpoints? Both Members' Services had the address, dc-b's had no endpoint, and the router's paths were read.

| externalTrafficPolicy | MetalLB v0.16.2 | Cilium 1.19.12 |
|---|---|---|
| `Local` | one path (dc-a); dc-b withdrawn | one path (dc-a); dc-b withdrawn |
| `Cluster` | one path (dc-a); dc-b withdrawn | **two paths: dc-b advertises the address with no endpoint, and a request through the router failed** |

MetalLB's speaker withdraws an address with no ready endpoint in both policies (its source says `noEndpoints` and
`noLocalEndpoints`); Cilium's documentation says it advertises a `Cluster` address unconditionally, which is what
the second path shows. So CattleSet's default is `Local`, and the webhook rejects `Cluster` under Cilium. For MetalLB
`Cluster` is allowed, but nothing needs it: `Local` keeps the client address and avoids a second hop.

## Planned switchover

Under load (60 s, switchover at +15 s, two clients, each its own flow through the router):

| | requests per client | errors | longest gap | answers from the closing site after its Service reached 0 endpoints |
|---|---|---|---|---|
| MetalLB, dc-a to dc-b | 470 | 2 (timeouts) | 4.3 s | 0 |
| MetalLB, failback | 477 | 0 | 1.1 to 1.2 s | 0 |
| Cilium, dc-a to dc-b | 488 | 0 | 0.1 s | 0 |
| Cilium, failback | 484 | 0 | 0.1 to 0.2 s | 0 |

The two speakers behaved differently here and the cause was not investigated: with MetalLB there was a gap of 4.3 s in the
direction dc-a to dc-b and 1.1 s on the way back, with Cilium none. The closed site's Service had no endpoint in every case,
so what it could receive it dropped, and 0 answers came from it after its endpoints reached 0. With Cilium the router
may have held both paths for a moment (two sites attracting traffic is harmless here for the same reason), which was not
captured at this resolution.

## Losing a whole Member

dc-a's node container was stopped at +15 s of a 150 s run; 10 s later the lab moved the Leases and promoted dc-b. The stop took
about 10 s to return, and the client saw no answer from +15 s.

| | requests per client | errors | longest gap | first answer from dc-b | after dc-b opened |
|---|---|---|---|---|---|
| MetalLB | 1061 | 10 | 21.3 s | +36.4 s | no error |
| Cilium | 1065 | 10 | 21.2 s | +36.4 s | no error |

The gap is the stop (about 10 s), the played 10 s detection and about 1 s for the gate and the speaker. (The router's routes were not sampled in these two runs; a stopped node
closes its BGP sessions, a frozen one does not, see below.) After the failed Member returned and a switchover back
under load: MetalLB 445 requests and 2 errors per client, Cilium 485 and 0.

### A Member that freezes instead of stopping

A stopped node closes its BGP sessions. A machine that hangs, or whose uplink fails, closes nothing: the router has to
notice by the hold timer. `docker pause` on the node reproduces that (the network stays up and nothing answers).

| MetalLB, node paused at +15 s | hold time 9 s (keepalive 3 s) | the defaults (hold time 90 s, as negotiated here) |
|---|---|---|
| Route to dc-a withdrawn by the router | at about +23 s, 8 to 9 s after the pause | at about +81 s |
| Client 1: errors, longest gap | 11, 23.3 s | 12, 25.5 s |
| Client 2: errors, longest gap | 11, 23.3 s | **31, 65.7 s** |

With the defaults the router kept sending to the frozen node for most of a minute. The router balances by flow, so the
client whose flow was hashed to dc-a stayed down until the route was withdrawn, even after dc-b was open and the other client was served.
**Set the hold time short** (3 s keepalive, 9 s hold is what was measured), and use BFD on the router where the platform
supports it: BFD was not run here. A hold time of 9 s costs a flap if the speaker's node is busy for 9 s.

In the 9 s run dc-b's first answer came at +38 s, although the Leases moved at +25 s. That delay did not appear
when the node was stopped instead (1 s), and was not investigated; the played dr-controlplane talks to the frozen
Member's API server, which is the likely cause and is the lab's, not the BGP path's.

Cilium (hold time 9 s, keepalive 3 s, as in `20-cilium.yaml`) behaved the same way: 11 errors per client, a longest gap of 23.4 s, the router's
route to dc-a withdrawn at about +23 s and dc-b's route appearing at about +39 s (the first answer from dc-b at +38.3 s). Cilium with
the default timers was not run.

## Limits

- **A closed site only stops attracting traffic if its speaker withdraws the address.** MetalLB does for both policies;
  Cilium only for `Local`. A provider that is not one of these two was not measured, and `type: Anycast` does not admit it.
- **One address, not a name.** Clients that already hold connections to the closed site lose them when the route
  moves (the established flows are not moved); the application must reconnect. Nothing here moves DNS.
- **ECMP is by flow.** With two Members both open (ActiveActive), the router splits flows by hash, not by load or distance.
  ActiveActive with anycast was not measured.
- **The router, the BGP peering and the address pool are the platform's.** Peering with a ToR pair, BGP authentication,
  route filters, BFD, graceful restart, IPv6 and a real top-of-rack switch were not measured. Cilium's
  `CiliumBGPPeerConfig` and MetalLB's `BGPPeer` carry them.
- The `Local` policy needs the pods and the speaker on the same node to attract traffic: with several nodes, only the nodes that
  hold an endpoint advertise, which is what is wanted. Kind has one node per Member, so the spread over several nodes
  of one Member was not measured.
- The control plane needs a third location for automatic failover: see the README.
- **A Member that returns from a power loss can announce the address before its gate agent can run.** Measured with Cilium on
  the lab (a whole Member stopped under load and started again, as in the loss of a Member above; 2 runs before the change and 5
  after): Cilium announced the address 13 to 16 s after the node started, from the EndpointSlices the API server had persisted
  as Ready (the returned control plane's endpoint controller does not correct them until it starts), and the router sent it
  traffic. A gate agent is a pod and runs only once the CNI is ready, 17 to 24 s after the start. It used to close the Service
  only after it had won the leader lease its dead predecessor still held (6 to 8 s more), and the returning Member answered 25
  to 27 requests for each client the router sent it. The agent now closes what it finds open and not admitted at its first look,
  without the lease (DESIGN.md, the startup sweep), and the returning Member answered none in the 5 runs. The route was held
  for 9.5 to 11.7 s instead of 14, because the endpoint controller removes the endpoints of the closed Service only when it
  starts, 2 to 8 s after the close. What is left, about 10 s of a route to a Member that cannot serve (the requests that
  hash to it time out, none is answered wrongly), is the time before any agent can run plus the control plane's own recovery,
  which an agent that is a pod cannot shorten. MetalLB did not show it in the recorded runs (the cause was not investigated).
  Closing it needs a change of design, which was not made; these are the options, none measured: (a) a gate that runs
  before the CNI (a host-network DaemonSet or a static pod with the API server's address from the host, tolerating every
  taint), which also has to remove or ignore the endpoints that the control plane has not yet corrected, so the agent
  would need the right to delete the Service's EndpointSlices; (b) a provider-side switch that the agent owns and that is
  not derived from stale endpoints, such as the label an advertisement selects, which has the same persisted-state problem
  unless (a) closes it first; (c) a router that damps a Member whose session is new, which needs a per-platform policy and
  delays a legitimate failover as well. `hack/e2e-arch.sh anycast-cilium` keeps asserting that the router holds no route to a Member
  that is not admitted, and stays red on it without the prototype below.

## Boot fence (prototype)

**Status: a prototype, opt-in, not part of CattleSet's API or default install.** It closes the last window of the
power-loss limit above on the lab. Files: [deploy/boot-fence](../deploy/boot-fence/README.md), and
`hack/e2e-arch/boot-fence*.sh`.

**The cause.** Cilium advertises from the EndpointSlices the API server persisted. Measured by restarting the
serving Member with `kube-controller-manager` removed, so that nothing could rewrite them, and killing the node:
with the slices persisted as ready, Cilium announced the address 13 s after the start and the router held it for the
whole 60 s watched, although the gate agent had closed the Service; with the slices persisted as not ready it
announced nothing, its session up and the pods running.

**The fence.** A host unit drops TCP 179, both directions, IPv4 and IPv6, before kubelet starts, and writes a random
token under `/run`. A small DaemonSet, apart from the gate agent, asks for the lift by writing that token back. It
does so only when, for 3 s, every herd LoadBalancer Service that the gate manages

1. has had its heartbeat annotation change since the agent first saw it, so that a gate agent wrote it in this boot
   (persisted state cannot change by itself, and no clock is compared);
2. if closed, has no ready or serving endpoint left in its EndpointSlices; and
3. if closed, has its address gone from Cilium's local BGP RIB (read from the agent's socket; skipped for other
   speakers).

The gate agent is unchanged and gets no host access. The release agent lists Services and EndpointSlices, holds no
capability, and cannot touch the firewall: the host unit compares the token and removes the rules.

```mermaid
sequenceDiagram
  participant H as host unit
  participant G as gate agent
  participant A as release agent
  participant C as Cilium
  H->>H: boot: drop TCP 179, new token in /run
  C-->>C: reads persisted slices, cannot send them
  G->>G: closes or confirms the Service, writes the heartbeat
  A->>A: heartbeat changed, closed slices empty, RIB clean
  A->>H: request file holds this boot's token
  H->>C: lift: the BGP session comes up
```

**What it costs.**

- **It fails closed, also for the only site.** No gate agent, no release agent, no API server: the Member stays
  unadvertised until someone runs `cattleset-boot-fence lift` on the node.
- **It drops all of the node's BGP**, other services and pod routes included. Where the pod network or the path to
  the API server is routed by BGP the fence would never lift: do not use it there.
- **A legitimate return is later** (below): the release waits for a gate agent's next write, up to the 20 s heartbeat.
- The speaker must redial soon: Cilium's `connectRetryTimeSeconds` is 120 s by default and was set to 5.
- Leave BGP graceful restart off; the fence cannot withdraw what a router retains.

**Restarts do not re-fence.** It is armed once per boot (the token in `/run` says it was), so a gate agent or release
agent restart, upgrade or leader change, a unit restart or a kubelet restart leave a serving node alone.

**Measured** (the lab of this document, Cilium 1.19.12, one node per Member):

| scenario | without the fence | with the fence |
|---|---|---|
| dc-a lost and returned while dc-b serves (`anycast-cilium`) | route to dc-a from +13 s to +25 s, 12 requests unanswered, case red (1 run) | no route to dc-a, no request unanswered, case passes (4 runs); lifted at +43, +40, +41, +29 s |
| the same, `anycast-metallb` | not run here | no route, none unanswered (1 run); lifted at +52 s |
| every Member lost, only the serving one returns: first answer | +28, +23, +25 s; the router had the route from +13 to +15 s, before anything could answer | +30, +38, +34 s (3 rounds); none unanswered after the first answer |
| every Member lost, both return | not run | dc-a answers at +38 s, no route to dc-b (1 run) |
| release agent broken, node restarted | | unadvertised for the 120 s watched; break-glass to serving 5.5 s |
| gate agent and release agent rollout, unit and kubelet restart | | not fenced, none unanswered, the route in every sample |

Times are from `docker start` of the node. With BGP graceful restart enabled on the Cilium peer the router still
forwarded to dc-a 45 s after its node was stopped or killed: the fence does nothing about that.

**Not measured:** a real (non kind) machine and its boot order; several nodes per Member; IPv6 sessions; a
hardware router, BFD, BGP authentication; the fence with a host BGP daemon; pod networking routed by BGP; a clock
that returns behind the persisted heartbeat (a gate agent then delays its heartbeat and the node stays fenced until
a write for another reason); MetalLB's own persisted state (the fence cannot ask it, and only the API checks apply).

## Verified, and not verified

**Verified on real software**: MetalLB v0.16.2 and Cilium 1.19.12, each with real BGP sessions to a real FRRouting router
and the CattleSet controller, webhook and gate agents of this branch on two kind clusters with OCM v1.4.0: the shared
address held by both Members' Services and advertised by only the admitted one, `externalTrafficPolicy` Local and
Cluster with a closed site, planned switchover and failback under load, stopping a whole Member, and freezing one
(MetalLB with short and with default BGP timers, Cilium with short ones). The test in `pkg/controller/cattleset/design_scenarios_test.go` runs the
two herds through the hot-standby scenario and asserts the Service the controller renders.

**Not verified:** a returning Member's route before its gate agent can run without the boot fence (Limits, above); dr-controlplane and KubeDB (played); the real detection time; a hardware router, BFD, IPv6, authentication;
several nodes per Member; Cilium with a frozen node under the default timers; ActiveActive; clients outside the router's network;
losing dc-b (the Member that holds the hub in this lab).
