# 4. Active-active

Both DCs serve. The herd is split between them, GSLB round-robins, and the survivor surges when a DC is lost.
Two variants: a stateless herd, and a herd over a leaderless data tier. An active-active herd over a
single-writer database is rejected by the webhook (the database has one writer, so one DC cannot take writes).

```mermaid
flowchart LR
  user([clients]) --> gslb{"GSLB<br/>roundRobin"}
  gslb --> A
  gslb --> B
  subgraph A["dc-a"]
    a_app["orders-api x3"]
    a_db[("cassandra DC1")]
    a_app --> a_db
  end
  subgraph B["dc-b"]
    b_app["orders-api x3"]
    b_db[("cassandra DC2")]
    b_app --> b_db
  end
  a_db <== replicates ==> b_db
```

How clients are steered to the open site (DNS, BGP, a mesh, a load balancer) is compared in [networking.md](networking.md).

## When to use it

- Stateless services (`stateless/`) and services over a leaderless, geo-native database (`leaderless/`:
  Cassandra, Weaviate, YugabyteDB are leaderless in `gate.CampFor`).
- Each DC can carry its share in normal life and the surge in a failure.

## How CattleSet achieves it

- `topology.mode: ActiveActive`. `replicas: 6` is the total; each Member is rendered its share, 3 and 3.
- **Surge on loss**: when the other Member's health Lease expires, the survivor's count rises by `surgeOnFailover`
  of the lost share. `100%` (the stateless variant) takes the whole share, so 3 becomes 6. `50%` (the leaderless
  variant) takes half of it rounded up, so 3 becomes 5. The default is 100%.
- **Recovery**: the surge is held until the returning DC serves at its base share (available pods, and admitted
  when there is a gate), and only then released. Before this was fixed, the surge was dropped as soon as the returning
  DC's health Lease turned fresh while the survivor still carried everything. See "Gaps found" in the README.
- No Lease and no ordering: in active-active the FailoverGroup `dependsOn` a leaderless data tier gives the gate
  its dependency without a Lease to move, and a DC is admitted when its own data-tier instance is ready.
- GSLB: `roundRobin`, no `primaryGeoTag`.

### Manifests: stateless herd

<!-- manifest: 04-active-active/stateless/10-application.yaml -->
```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: catalog
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: catalog-web-config
  namespace: catalog
data:
  LOG_LEVEL: info
---
# No failoverPolicy: a stateless herd has nothing to order against. replicaIndices is
# not meaningful for an application and stays empty.
apiVersion: apps.k8s.appscode.com/v1
kind: PlacementPolicy
metadata:
  name: catalog-web-geo
spec:
  clusterSpreadConstraint:
    distributionRules:
      - { clusterName: dc-a, replicaIndices: [], role: Member }
      - { clusterName: dc-b, replicaIndices: [], role: Member }
      # The third vote: the stretched OCM hub. It runs no application pods.
      - { clusterName: arbiter, replicaIndices: [], role: Arbiter }
---
apiVersion: apps.k8s.appscode.com/v1
kind: CattleSet
metadata:
  name: catalog-web
  namespace: catalog
spec:
  distributed: true
  replicas: 6
  selector:
    matchLabels: { app: catalog-web }
  strategy:
    type: RollingUpdate
    rollingUpdate: { maxSurge: 1, maxUnavailable: 0 }
  template:
    metadata:
      labels: { app: catalog-web }
    spec:
      containers:
        - name: api
          image: harbor.local/catalog/web:5.1.0
          ports:
            - { name: http, containerPort: 8080 }
          envFrom:
            - configMapRef: { name: catalog-web-config }
          env:
            - { name: SERVING_FILE, value: /etc/podinfo/serving }
          resources:
            requests: { cpu: 250m, memory: 256Mi }
            limits: { memory: 512Mi }
          # Readiness must not depend on the database: a standby site's database Service
          # has no endpoints, and admission, not readiness, keeps traffic out of it.
          readinessProbe:
            httpGet: { path: /healthz, port: http }
          livenessProbe:
            httpGet: { path: /livez, port: http }
          volumeMounts:
            - { name: podinfo, mountPath: /etc/podinfo }
      volumes:
        # The gate agent labels the pods apps.k8s.appscode.com/serving=true|false. The
        # application watches this file and closes long-lived connections when it turns
        # false: closing a Service stops new connections only.
        - name: podinfo
          downwardAPI:
            items:
              - { path: serving, fieldRef: { fieldPath: "metadata.labels['apps.k8s.appscode.com/serving']" } }
  podPlacementPolicy: { name: catalog-web-geo }
  topology:
    mode: ActiveActive
    surgeOnFailover: 100%       # the survivor takes over the whole lost share
  autoscaling:                  # one HorizontalPodAutoscaler per site; its floor follows the posture
    maxReplicas: 12
  syncResources:
    - { kind: ConfigMap, name: catalog-web-config }
  traffic:
    serviceName: catalog-web
    ports:
      - { name: http, port: 80, targetPort: http }
    gslb: { host: catalog-web.example.com, ttlSeconds: 30 }
    httpRoute:
      parentRefs:
        - { name: public-gw, namespace: gateway, sectionName: https }
```

### Manifests: herd over Cassandra

<!-- manifest: 04-active-active/leaderless/00-data-tier.yaml -->
```yaml
# The data tier: the DC-DR Cassandra cluster (a leaderless, geo-native engine).
# Its FailoverGroup is created and owned by KubeDB and dr-controlplane. It is listed here
# only so that the application's dependsOn resolves; do not apply it over a database
# that already has one.
apiVersion: apps.k8s.appscode.com/v1
kind: FailoverGroup
metadata:
  name: orders-cassandra
```

<!-- manifest: 04-active-active/leaderless/10-application.yaml -->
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
  DB_HOST: orders-cassandra.db.svc.cluster.local
---
apiVersion: v1
kind: Secret
metadata:
  name: orders-db-credentials
  namespace: orders
type: Opaque
stringData:
  # Placeholder. A synced Secret is copied into a ManifestWork on the hub, so whoever
  # can read ManifestWorks there can read it; real values come from a secret manager.
  password: change-me
---
# The application's own FailoverGroup. It dependsOn the data tier's group, which is what
# makes the application follow the database: ordering comes from dr-controlplane.
apiVersion: apps.k8s.appscode.com/v1
kind: FailoverGroup
metadata:
  name: orders-app
spec:
  dependsOn: [orders-cassandra]
---
# The same Member and Arbiter clusters as the data tier. replicaIndices is not
# meaningful for an application and stays empty.
apiVersion: apps.k8s.appscode.com/v1
kind: PlacementPolicy
metadata:
  name: orders-app-geo
spec:
  clusterSpreadConstraint:
    distributionRules:
      - { clusterName: dc-a, replicaIndices: [], role: Member }
      - { clusterName: dc-b, replicaIndices: [], role: Member }
      # The third vote: the stretched OCM hub. It runs no application pods.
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
  replicas: 6
  selector:
    matchLabels: { app: orders-api }
  strategy:
    type: RollingUpdate
    rollingUpdate: { maxSurge: 1, maxUnavailable: 0 }
  template:
    metadata:
      labels: { app: orders-api }
    spec:
      containers:
        - name: api
          image: harbor.local/orders/api:2.4.1
          ports:
            - { name: http, containerPort: 8080 }
          envFrom:
            - configMapRef: { name: orders-api-config }
          env:
            - { name: SERVING_FILE, value: /etc/podinfo/serving }
            - name: DB_PASSWORD
              valueFrom: { secretKeyRef: { name: orders-db-credentials, key: password } }
          resources:
            requests: { cpu: 250m, memory: 256Mi }
            limits: { memory: 512Mi }
          # Readiness must not depend on the database: a standby site's database Service
          # has no endpoints, and admission, not readiness, keeps traffic out of it.
          readinessProbe:
            httpGet: { path: /healthz, port: http }
          livenessProbe:
            httpGet: { path: /livez, port: http }
          volumeMounts:
            - { name: podinfo, mountPath: /etc/podinfo }
      volumes:
        # The gate agent labels the pods apps.k8s.appscode.com/serving=true|false. The
        # application watches this file and closes long-lived connections when it turns
        # false: closing a Service stops new connections only.
        - name: podinfo
          downwardAPI:
            items:
              - { path: serving, fieldRef: { fieldPath: "metadata.labels['apps.k8s.appscode.com/serving']" } }
  podPlacementPolicy: { name: orders-app-geo }
  topology:
    mode: ActiveActive
    surgeOnFailover: 50%        # on DC loss the survivor adds half of the lost share, rounded up
  syncResources:
    - { kind: ConfigMap, name: orders-api-config }
    - { kind: Secret, name: orders-db-credentials }
  traffic:
    serviceName: orders-api
    ports:
      - { name: http, port: 80, targetPort: http }
    gslb: { host: orders-api.example.com, ttlSeconds: 30 }
    httpRoute:
      parentRefs:
        - { name: public-gw, namespace: gateway, sectionName: https }
```


Where the numbers below come from: every replica count, HPA floor, `servingDCs` value and
ordering step in this document is asserted by `pkg/controller/cattleset/design_test.go`,
`design_world_test.go` and `design_scenarios_test.go`, which load the manifests above, run
them through the real webhook and drive the real reconciler. The test plays what this repository
does not contain (dr-controlplane, KubeDB, the OCM work agent) and runs the real `gate.Evaluate`
for the gate agent. Time figures are not produced by that test: see "Measured and not measured".

## Steady state

| | dc-a | dc-b |
|---|---|---|
| replicas, stateless | 3 | 3 |
| HPA floor, stateless | 3 | 3 |
| replicas, leaderless | 3 | 3 |
| `servingDCs` | both | |

## Unplanned loss of dc-a

1. dc-a's health Lease expires; `SitesHealthy` False. dc-b is rendered with 6 (stateless, 100%) or 5 (leaderless, 50%);
   the HPA floor follows in the stateless variant.
2. GSLB health checks stop answering dc-a's name and send everything to dc-b. There is no database failover step.
3. dc-a's own Deployment keeps its base count: the hub does not scale a site it cannot see.

Nobody has to approve anything: the controller needs no vote for this, only the health Leases. A deployment without a third
location therefore does get this behavior as long as the controller itself survives (see the README).

## Planned maintenance of a DC

There is no switchover; drain with GSLB (remove the DC from rotation) and the herd stays as is. Taking a DC out
by letting its health Lease expire also surges the survivor.

## Failback

dc-a returns and its pods start. dc-b keeps the surge until dc-a is serving at its share (3 available and, in the
leaderless variant, admitted), then drops to 3. The test starts dc-a with a three-step pod start-up and asserts that
dc-b stays surged for that time and releases after it.

## Limits

- The surge is rounding up on the lost share, not a promise of capacity: if `surgeOnFailover` is 50%, the survivor
  runs 5 pods for a 6-pod load.
- For an ungated herd (the stateless variant), stale ManifestWork feedback can release the surge up to one status
  sync period (about 60 s) early, because the hub only sees the returned DC's old pod count until the work agent reports.
- Active-active over a leaderless database does not make the data consistent: consistency level (for example
  `LOCAL_QUORUM`) is the application's choice and a DC loss can lose writes that were acknowledged locally only.
- A quorum database (MongoDB) is not the same camp; do not put an active-active herd on it without reading `gate.CampFor`.
