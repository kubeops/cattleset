# 5. Mutual DR

Both DCs serve, each as the primary for different applications and the standby for the other's. Each
application is an independent active-passive herd with its own database; the roles are crossed.

```mermaid
flowchart LR
  user([clients]) --> gslb{"GSLB<br/>failover, per application"}
  subgraph A["dc-a"]
    a_o["orders-api x6<br/>serving"]
    a_l["ledger-api x2<br/>standby"]
    a_odb[("orders-db primary")]
    a_ldb[("ledger-db replica")]
    a_o --> a_odb
  end
  subgraph B["dc-b"]
    b_o["orders-api x3<br/>standby"]
    b_l["ledger-api x4<br/>serving"]
    b_odb[("orders-db replica")]
    b_ldb[("ledger-db primary")]
    b_l --> b_ldb
  end
  gslb -->|orders| a_o
  gslb -->|ledger| b_l
  a_odb == replication ==> b_odb
  b_ldb == replication ==> a_ldb
```

How clients are steered to the open site (DNS, BGP, a mesh, a load balancer) is compared in [networking.md](networking.md).

## When to use it

- You want both DCs earning their keep, and neither DC fully idle.
- You can size each DC to carry **both** applications on a loss: the DC that survives runs 6 + 4 = 10 pods.

## How CattleSet achieves it

- Two CattleSets, each with its own FailoverGroup and its own database group. They share nothing but a namespace and
  a synced ConfigMap. `orders-api` is primary in dc-a and `ledger-api` in dc-b, which is entirely the databases' choice:
  the application follows its database.
- Standbys are warm: `orders-api` keeps 3 in dc-b and `ledger-api` keeps 2 in dc-a. A failure scales the survivor up for
  the application that moved. The standby sizes are the place to trade cost for failover speed (see
  [02-warm-standby.md](02-warm-standby.md), and use `0` for pilot light per application).
- Capacity is per application: losing dc-a moves only `orders-api`; `ledger-api` is not touched. The test asserts both.
- The shared ConfigMap `platform-config` is listed in both herds' `syncResources`. Two herds writing the same object
  work (verified on real OCM v1.4.0: both ManifestWorks apply, the owner references list both, deleting the last work deletes
  the object). The label showing which herd owns it is whichever wrote last.

### Manifests

<!-- manifest: 05-mutual-dr/00-data-tiers.yaml -->
```yaml
# The data tier: the DC-DR Postgres database that is primary in dc-a.
# Its FailoverGroup is created and owned by KubeDB and dr-controlplane. It is listed here
# only so that the application's dependsOn resolves; do not apply it over a database
# that already has one.
apiVersion: apps.k8s.appscode.com/v1
kind: FailoverGroup
metadata:
  name: orders-db
---
# The data tier: the DC-DR Postgres database that is primary in dc-b.
# Its FailoverGroup is created and owned by KubeDB and dr-controlplane. It is listed here
# only so that the application's dependsOn resolves; do not apply it over a database
# that already has one.
apiVersion: apps.k8s.appscode.com/v1
kind: FailoverGroup
metadata:
  name: ledger-db
```

<!-- manifest: 05-mutual-dr/10-platform.yaml -->
```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: apps
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: platform-config
  namespace: apps
data:
  LOG_LEVEL: info
```

<!-- manifest: 05-mutual-dr/20-orders.yaml -->
```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: orders-api-config
  namespace: apps
data:
  LOG_LEVEL: info
  DB_HOST: orders-db.db.svc.cluster.local
---
apiVersion: v1
kind: Secret
metadata:
  name: orders-api-db-credentials
  namespace: apps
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
  dependsOn: [orders-db]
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
  namespace: apps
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
            - configMapRef: { name: platform-config }
            - configMapRef: { name: orders-api-config }
          env:
            - { name: SERVING_FILE, value: /etc/podinfo/serving }
            - name: DB_PASSWORD
              valueFrom: { secretKeyRef: { name: orders-api-db-credentials, key: password } }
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
    mode: ActivePassive
    standbyReplicas: 3
  admission:
    minReadyReplicas: 2
  syncResources:
    - { kind: ConfigMap, name: platform-config }
    - { kind: ConfigMap, name: orders-api-config }
    - { kind: Secret, name: orders-api-db-credentials }
  traffic:
    serviceName: orders-api
    ports:
      - { name: http, port: 80, targetPort: http }
    gslb: { host: orders-api.example.com, ttlSeconds: 30 }
    httpRoute:
      parentRefs:
        - { name: public-gw, namespace: gateway, sectionName: https }
```

<!-- manifest: 05-mutual-dr/30-ledger.yaml -->
```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: ledger-api-config
  namespace: apps
data:
  LOG_LEVEL: info
  DB_HOST: ledger-db.db.svc.cluster.local
---
apiVersion: v1
kind: Secret
metadata:
  name: ledger-api-db-credentials
  namespace: apps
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
  name: ledger-app
spec:
  dependsOn: [ledger-db]
---
# The same Member and Arbiter clusters as the data tier. replicaIndices is not
# meaningful for an application and stays empty.
apiVersion: apps.k8s.appscode.com/v1
kind: PlacementPolicy
metadata:
  name: ledger-app-geo
spec:
  clusterSpreadConstraint:
    distributionRules:
      - { clusterName: dc-a, replicaIndices: [], role: Member }
      - { clusterName: dc-b, replicaIndices: [], role: Member }
      # The third vote: the stretched OCM hub. It runs no application pods.
      - { clusterName: arbiter, replicaIndices: [], role: Arbiter }
    failoverPolicy:
      mode: TwoDC
      failoverGroupRef: { name: ledger-app }
---
apiVersion: apps.k8s.appscode.com/v1
kind: CattleSet
metadata:
  name: ledger-api
  namespace: apps
spec:
  distributed: true
  replicas: 4
  selector:
    matchLabels: { app: ledger-api }
  strategy:
    type: RollingUpdate
    rollingUpdate: { maxSurge: 1, maxUnavailable: 0 }
  template:
    metadata:
      labels: { app: ledger-api }
    spec:
      containers:
        - name: api
          image: harbor.local/ledger/api:1.9.0
          ports:
            - { name: http, containerPort: 8080 }
          envFrom:
            - configMapRef: { name: platform-config }
            - configMapRef: { name: ledger-api-config }
          env:
            - { name: SERVING_FILE, value: /etc/podinfo/serving }
            - name: DB_PASSWORD
              valueFrom: { secretKeyRef: { name: ledger-api-db-credentials, key: password } }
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
  podPlacementPolicy: { name: ledger-app-geo }
  topology:
    mode: ActivePassive
    standbyReplicas: 2
  admission:
    minReadyReplicas: 2
  syncResources:
    - { kind: ConfigMap, name: platform-config }
    - { kind: ConfigMap, name: ledger-api-config }
    - { kind: Secret, name: ledger-api-db-credentials }
  traffic:
    serviceName: ledger-api
    ports:
      - { name: http, port: 80, targetPort: http }
    gslb: { host: ledger-api.example.com, ttlSeconds: 30 }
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
| orders-api (primary dc-a) | 6, admitted | 3, closed |
| ledger-api (primary dc-b) | 2, closed | 4, admitted |

## Unplanned loss of dc-a

1. orders loses its primary: the same four steps as [01-hot-standby.md](01-hot-standby.md), and dc-b scales orders from 3 to 6.
2. ledger is untouched: it serves from dc-b throughout. Its standby in dc-a is gone, so ledger has no standby until dc-a returns;
   its `SitesHealthy` condition reports the lost site (not asserted by the test).
3. dc-b now carries 6 + 4 = 10 pods. **Size the DC for that.**

## Planned switchover

Per application. Switching orders to dc-b is the planned switchover of [01-hot-standby.md](01-hot-standby.md); it does not affect ledger. To drain a whole DC,
switch every application's database off it, one at a time, waiting for each group to be Steady before the next.

## Failback

Per application, and not automatic: the test fails orders back to dc-a with a planned switchover while ledger stays on dc-b.

## Limits

- One cluster loss costs capacity twice over: the survivor needs both applications' full size. A mutual DR deployment
  that sizes each DC for its own primary only has no disaster recovery.
- The FailoverGroup controller treats each application independently. A failure that takes the database of one application
  and not of the other (a storage fault) fails over one and not the other: that is correct, and it means the two applications
  can end up in the same DC.
- The label on a shared synced object shows the last writer; nothing reads it for ownership.
- The harness's status shim keeps one herd per FailoverGroup; give each application its own group, as the manifests do.
