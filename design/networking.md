# Networking options for a CattleSet across two clusters

A CattleSet always does one thing about traffic: it keeps the Service of a closed site without endpoints (endpoint
admission, [DESIGN.md](../DESIGN.md) section 6), so that whatever steers traffic finds nothing behind a closed site.
Everything on this page is about what steers traffic **to** the open site, which is the platform team's and not the
herd's. `traffic.network.type` asks CattleSet for the few objects that need the herd's own names.

Two different problems hide behind "failover traffic", and most mistakes come from mixing them:

- **North-south**: a client outside the clusters (a person, a partner, a service in another network) reaches the application.
  Something must send it to the open Member: DNS, a BGP route, or a load balancer.
- **Service to service**: a pod in one Member calls the application, whose open copy is in the other Member. The call must
  cross clusters. Only a mesh or an equivalent overlay does that.

| Option | Solves | `traffic.network.type` | Tested for this document |
|---|---|---|---|
| [Endpoint admission only](#1-none-endpoint-admission-only-the-default) | nothing by itself: it makes the other options safe | `None` (default) | exercised by every run below |
| [k8gb GSLB with the Gateway API](#2-k8gb-gslb-with-the-gateway-api) | north-south, by DNS name | `None` plus `traffic.gslb` | yes, real k8gb and DNS |
| [Istio multicluster](#3-istio-multicluster) | service to service (and the mesh's ingress gateways) | `Istio` | yes, real Istio |
| [Anycast over BGP, MetalLB](#4-anycast-over-bgp-with-metallb) | north-south, by one address, in a network you run | `Anycast`, provider `MetalLB` | yes, real FRR router |
| [Anycast over BGP, Cilium](#5-anycast-over-bgp-with-cilium) | the same | `Anycast`, provider `Cilium` | yes, real FRR router |
| [KubeSlice](#6-kubeslice) | service to service, by an overlay | none | yes, real KubeSlice, on an earlier build |
| [A load balancer you already run](#7-an-external-load-balancer-you-already-run) | north-south | `None` | **no**: only the rendered Service is tested |

"Tested" means run on two kind clusters with real OCM and this branch's controller, with a request loop and the numbers
in the linked document. Nothing was run on a cloud, on hardware routers or with more than one node per Member.

## Choosing

```mermaid
flowchart TD
  start([a client must reach the open site]) --> who{"where is the client?"}
  who -- "a pod in another cluster of the same platform" --> mesh{"do you run, or accept, a mesh?"}
  mesh -- "yes, Istio" --> istio["Istio multicluster<br/>type: Istio"]
  mesh -- "a KubeSlice overlay" --> slice["KubeSlice<br/>design 07"]
  mesh -- "no" --> nomesh["no cross-cluster path from CattleSet:<br/>call the north-south address instead"]
  who -- "outside the clusters" --> bgp{"do you control a router that<br/>speaks BGP to both sites?"}
  bgp -- "yes" --> cni{"which speaker?"}
  cni -- "MetalLB" --> metallb["Anycast, MetalLB"]
  cni -- "Cilium" --> cilium["Anycast, Cilium"]
  bgp -- "no" --> dns{"can you delegate a DNS zone<br/>and use the Gateway API?"}
  dns -- "yes" --> k8gb["k8gb GSLB"]
  dns -- "no, a load balancer exists" --> lb["external load balancer"]
  dns -- "no, nothing" --> none["endpoint admission only:<br/>you point clients at the open site"]
```

Options combine where they use different fields: k8gb with Istio, yes (below). Istio with Anycast, **not through
`traffic.network`**: `type` takes one value, so a herd cannot ask CattleSet for both. A platform team that wants both writes the
`DestinationRule` itself and sets `type: Anycast`.

| Combination | Possible | Tested together |
|---|---|---|
| k8gb + Istio | yes: the Gslb and the HTTPRoute are `traffic.gslb` and `traffic.httpRoute`, the DestinationRule is `type: Istio` | no |
| Anycast + Istio | only with your own DestinationRule (one `type`) | no |
| k8gb + Anycast | pointless: two ways to attract the same clients, and the herd's Service is the Gateway's backend in one and a LoadBalancer in the other | no |
| Any + KubeSlice | see option 6 | no |

## 1. None: endpoint admission only (the default)

**Problem solved.** None by itself. It is the property all the other options rely on: the gate agent in each Member opens or
closes the herd's Service selector from local facts, so a closed site's Service has no endpoints (and a tier that
the database is not writable in stays closed).

**When.** When clients are already steered by something that health-checks the Service or its endpoints, or when failover is
operated by hand: a human or a script points clients at the open site after reading `status.servingDCs`.

**When not.** When you expect traffic to move on its own and nothing in front of the herd decides where it goes.

**Platform team installs.** Nothing.

```yaml
traffic:
  serviceName: orders-api
  ports: [{ name: http, port: 80, targetPort: http }]
  # no network
```

**On failover.** The gate closes the old site's Service and opens the new one's. Anything that follows endpoints follows it.
**Tested.** Every lab run asserted it: the closed site's Service had 0 endpoints and its pods served 0 application requests,
and after a switchover the closing site answered 0 requests after its endpoints reached 0.
Reference: [01-hot-standby.md](01-hot-standby.md).

## 2. k8gb GSLB with the Gateway API

**Problem solved.** North-south, by a DNS name that follows the open site: `orders-api.cloud.example.com` resolves
to the open Member's gateway address.

**When.** Clients reach the application by name, on the internet or inside, and you can delegate a DNS zone to k8gb. Your clusters publish through the
Gateway API. No global load balancer to buy.

**When not.** Service-to-service calls (DNS answers a client, not a sidecar); clients that resolve once and keep the
address (they never move: measured below); failover that must be faster than the TTL plus k8gb's own interval.

**Platform team installs.** A Gateway API implementation and a `Gateway` in each Member; k8gb in each Member
(`k8gb.io/v1beta1`, v1.1.0 tested); a delegation of the zone to the k8gb name servers (or ExternalDNS, not used here).

```yaml
traffic:
  serviceName: orders-api
  ports: [{ name: http, port: 80, targetPort: http }]
  httpRoute:
    parentRefs: [{ name: eg, namespace: envoy-gateway-system }]
  gslb:
    host: orders-api.cloud.example.com
    ttlSeconds: 5
```

`traffic.gslb` requires `traffic.httpRoute`: CattleSet renders the Gslb with `spec.resourceRef` to the route and no embedded
ingress (k8gb would create an Ingress of its own otherwise). An existing legacy `k8gb.absa.oss` Gslb is migrated by k8gb's own mechanism.

**On failover.** The closed site's Gateway has no endpoint behind it, k8gb stops publishing its address, the TTL expires.
**Measured** (two Members, TTL 5 s, real k8gb v1.1.0 and a real DNS delegation; [08-k8gb-gslb.md](08-k8gb-gslb.md)):

| | resolving client | client that resolved once |
|---|---|---|
| steady, 30 s | 197 of 197 answered | 234 of 234 |
| planned switchover | 28 errors in 401 requests, gap 4.0 s, first answer from the new site 4.3 s after the move | errors until the end, never recovers |
| loss of a whole Member | 117 errors in 956 requests, gap 22.7 s | not run |

The loss of the Member that holds the OCM hub, and the hand-written DNS delegation versus ExternalDNS, were not tested.

## 3. Istio multicluster

**Problem solved.** Service to service: a pod in either Member calls `orders-api` and reaches the open copy, even when its own
Member's copy is closed. The mesh's ingress gateways in either Member reach the open site too.

**When.** You run Istio multicluster (multi-primary, multi-network was tested) or accept running it.

**When not.** Clients outside the mesh with no ingress gateway; a data tier that must be reached across Members (a mesh
that carries the database connection undoes the gate: keep the database outside the mesh or cluster-local).

**Platform team installs.** Istio 1.32 multicluster with an east-west gateway in each Member and a shared root CA; the
sidecar injection (the label goes in `spec.template`, CattleSet does not inject); an ingress gateway if wanted; the
database namespace outside the mesh or `clusterLocal`.

```yaml
traffic:
  serviceName: orders-api
  ports: [{ name: http, port: 80, targetPort: http }]
  network:
    type: Istio          # renders the DestinationRule below, in the herd's namespace, in every Member
```

CattleSet renders one `DestinationRule` with outlier detection and a 1 s connect timeout. **Measured**, the connect timeout
is what makes losing a Member survivable.

**On failover** ([06-istio.md](06-istio.md)): planned switchover 1 error in about 440 requests per caller and a gap of 0.3 s,
failback 0 errors; a whole Member lost: 11 errors per caller (the 21.4 s gap, the played detection included) with the rule,
49 without it, and the rest of the run failing one request in three without the connect timeout.

## 4. Anycast over BGP with MetalLB

**Problem solved.** North-south, by one IP address that both Members advertise to the network; only an admitted site's address
is advertised, so routers send each flow to the open Member. No DNS wait.

**When.** The clients are in a network where a router speaks BGP with both clusters (a data center, a campus, a private cloud),
and you can reserve a routable address for the application.

**When not.** The internet without your own routers; two sites in one layer 2 domain without BGP; applications that need
the connections to survive a switchover (established flows are not moved).

**Platform team installs.** MetalLB in BGP mode in each Member, an `IPAddressPool` with the address, a `BGPPeer` to the router
(hold time short: see below) and a `BGPAdvertisement`, and the router's side. Complete objects and the FRRouting configuration
are in [09-anycast-bgp.md](09-anycast-bgp.md).

```yaml
traffic:
  serviceName: orders-api
  ports: [{ name: http, port: 80, targetPort: http }]
  network:
    type: Anycast
    anycast: { provider: MetalLB, vip: 10.200.0.10 }
```

**On failover (measured, MetalLB v0.16.2, FRRouting 10.3.0)**: planned switchover 2 errors in 470 requests per client with a gap of
4.3 s, failback 0 errors and 1.1 s; a stopped Member: 10 errors per client, gap 21.3 s (played detection included);
**a frozen Member** (the node answers nothing, its BGP session stays open): the route was withdrawn 8 to 9 s after the freeze with
a 9 s hold time, and about 66 s after it with the defaults, during which a client hashed to the frozen node had a 65.7 s gap.
Set a short hold time, and BFD where you have it (not run here).

## 5. Anycast over BGP with Cilium

**Problem solved, when, when not.** As in 4, with Cilium as the CNI and BGP speaker (BGP control plane v2).

**Platform team installs.** Cilium with `bgpControlPlane.enabled=true` and kube-proxy replacement as the CNI of each Member; a
`CiliumLoadBalancerIPPool`, `CiliumBGPClusterConfig`, `CiliumBGPPeerConfig` and `CiliumBGPAdvertisement`. Complete objects in
[09-anycast-bgp.md](09-anycast-bgp.md).

```yaml
traffic:
  serviceName: orders-api
  ports: [{ name: http, port: 80, targetPort: http }]
  network:
    type: Anycast
    anycast: { provider: Cilium, vip: 10.200.0.10 }
```

**Cilium advertises a `Cluster`-policy address from a site that has no endpoint** (measured: the router had two paths and a request
through it failed). CattleSet renders `externalTrafficPolicy: Local` and the webhook rejects `Cluster` under Cilium.

**On failover (measured, Cilium 1.19.12)**: planned switchover 0 errors in 488 requests per client, gap 0.1 s, failback 0 errors; a stopped
Member 10 errors per client, gap 21.2 s; a frozen Member with a 9 s hold time: 11 errors, gap 23.4 s, the route withdrawn at about +23 s
(freeze at +15 s). The default timers were not run for Cilium.

## 6. KubeSlice

**Problem solved.** Service to service across clusters by an overlay network, an alternative to a mesh.

**When.** You already run a slice for application traffic and can accept that callers follow a switchover late.

**When not.** Callers that must leave the closed site quickly. The database path: it never goes over the slice.

**Platform team installs.** The KubeSlice controller, a worker in each Member, a slice over the application's namespace
(not the database's), and the `ServiceExport`. CattleSet renders no KubeSlice object, and `traffic.network` has no
KubeSlice value.

**The export must select the `serving` label.** A `ServiceExport` selects pods, not the Service, so the gate does not
reach it by itself:

```yaml
selector:
  matchLabels:
    app: orders-api
    apps.k8s.appscode.com/serving: "true"
```

**On failover (measured, KubeSlice 1.5.0, [07-kubeslice.md](07-kubeslice.md), on a build without the standby canary
and replica ownership changes).** With only the application label, 43% to 54% of round-robin requests went to the closed
site. With the `serving` label the closed site is not exported, but the slice lags the gate: callers got their last answer
from the closed site 21 s to over 78 s after a planned move. When a whole Member was lost, a caller that uses the first
address never recovered in 170 s, and a round-robin caller had a longest gap of 54.9 s. With the database namespace on the
slice, a standby pod wrote into the other Member's database.

## 7. An external load balancer you already run

**Problem solved.** North-south, with a hardware or cloud load balancer, or an HAProxy, that already fronts the clusters.

**When.** The load balancer exists, can health-check, and can have a pool member in each Member cluster.

**Platform team installs.** The pools (one per Member, each pointing at that Member's node ports or LoadBalancer address) and a
health check that fails when the site is closed. CattleSet renders the per-site Service; `traffic.service` shapes it.

```yaml
traffic:
  serviceName: orders-api
  ports: [{ name: http, port: 80, targetPort: http }]
  service:
    type: LoadBalancer           # or NodePort
    externalTrafficPolicy: Local # so a node without an endpoint fails the health check
    annotations: { service.beta.kubernetes.io/example: "..." }   # the load balancer's own
```

**On failover.** What the load balancer's health check and pool do. **Not tested here**: the rendered Service is covered by unit tests
(`TestAnycast*`, the Service rendering tests); no external load balancer was run, so no failover time is claimed. The general Kubernetes
behavior (a node with no local endpoint fails the `healthCheckNodePort` of a `Local` Service) is documented upstream and was not
measured here.
