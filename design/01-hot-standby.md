# 1. Active-passive, hot standby

A full copy of the application runs in the standby DC at all times. Only one DC serves. A
single-writer database (PostgreSQL) decides which.

```mermaid
flowchart LR
  user([clients]) --> gslb{"GSLB (k8gb)<br/>failover, primary dc-a"}
  gslb -->|serving| A
  gslb -. closed by the gate .-> B
  subgraph A["dc-a (Member), serving"]
    a_app["orders-api x6<br/>admitted"]
    a_db[("orders-db<br/>primary")]
    a_app --> a_db
  end
  subgraph B["dc-b (Member), standby"]
    b_app["orders-api x6<br/>running, not admitted"]
    b_db[("orders-db<br/>replica")]
  end
  a_db == streaming replication ==> b_db
  hub["arbiter: OCM hub,<br/>dr-controlplane, CattleSet controller"] -. ManifestWork, Leases .-> A
  hub -.-> B
```

How clients are steered to the open site (DNS, BGP, a mesh, a load balancer) is compared in [networking.md](networking.md).

## When to use it

- Recovery time matters more than cost, and you can pay for double the capacity.
- The application takes a long time to become Ready (large caches, JVM warm-up), so you cannot start
  it after the disaster.
- The database is a single-writer engine. The standby site's pods run and pass readiness without a
  writable database; the gate, not readiness, keeps traffic out.

Do not use it when the standby capacity is too expensive to leave idle: see
[02-warm-standby.md](02-warm-standby.md) and [03-pilot-light.md](03-pilot-light.md).

## How CattleSet achieves it

- `topology.mode: ActivePassive`, `standbyReplicas: 6` (equal to `replicas`, which is also the default).
  Both sites render a Deployment of 6.
- The application's own FailoverGroup `dependsOn` the database's. dr-controlplane therefore moves
  the application only after the database has moved, and CattleSet renders a gate on each site's
  Service that admits only the DC where the database is writable. The gate is the only thing keeping
  the standby's traffic closed; the pods are running.
- `admission.minReadyReplicas: 3` is the capacity a site must have before it is admitted. In this
  architecture the standby already has it, so the application follows the database without waiting for
  a scale-up.
- GSLB: the rendered Gslb uses `failover` with `primaryGeoTag` set to the Lease holder, and points at
  the HTTPRoute. The HTTPRoute is applied on both sites.

### Manifests

The data tier's FailoverGroup is owned by KubeDB and dr-controlplane; it is listed so that
`dependsOn` resolves.

<!-- manifest: 01-hot-standby/00-data-tier.yaml -->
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

<!-- manifest: 01-hot-standby/10-application.yaml -->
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
    standbyReplicas: 6          # a full copy of the herd already runs in the standby DC
  admission:
    minReadyReplicas: 3
  syncResources:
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


Where the numbers below come from: every replica count, HPA floor, `servingDCs` value and
ordering step in this document is asserted by `pkg/controller/cattleset/design_test.go`,
`design_world_test.go` and `design_scenarios_test.go`, which load the manifests above, run
them through the real webhook and drive the real reconciler. The test plays what this repository
does not contain (dr-controlplane, KubeDB, the OCM work agent) and runs the real `gate.Evaluate`
for the gate agent. Time figures are not produced by that test: see "Measured and not measured".

## Steady state

| | dc-a | dc-b |
|---|---|---|
| Deployment replicas | 6 | 6 |
| Admitted (Service open) | yes | no |
| `status.servingDCs` | `[dc-a]` | |
| Gslb | `failover`, `primaryGeoTag: dc-a` | same object, same tag |

## Unplanned loss of dc-a

1. dc-a stops reporting. Its health Lease expires and `SitesHealthy` goes False. **Capacity does not
   change**: the controller holds what it has when it cannot see a site (fail-static), and
   `servingDCs` becomes empty because no site is admitted.
2. dr-controlplane (with the Arbiter's vote) moves the database's Lease `primary-dc-orders-db` to dc-b and asks
   KubeDB to promote. Until the database is writable, dc-b's gate stays closed: the Lease moved but
   nothing is served. This is the interval the test checks step by step.
3. KubeDB reports the database writable in dc-b. The gate there admits. `servingDCs` is `[dc-b]`.
4. dr-controlplane moves the application's Lease, the application's group becomes Steady on dc-b, and the
   Gslb's `primaryGeoTag` follows to `dc-b`.

Nothing scales: dc-b already had 6. The failover time is the database's, not the application's.

## Planned switchover

Annotate the database's switchover as KubeDB documents. dr-controlplane then:

1. quiesces writes on dc-a (the old holder's gate reports `Quiescing` and closes);
2. moves the database Lease and promotes dc-b;
3. asks the application to follow: `dr.kubedb.com/switchover-to: dc-b` on the CattleSet, then
   `handoffTo` on its member entry; because dc-b has its capacity the request is made at once;
4. hands the application's Lease over and removes the annotation.

Both DCs are never admitted at the same time, in any step.

## Failback

dc-a returns, its pods restart from its ManifestWork, and `SitesHealthy` is True again. It does not
take traffic back by itself: nothing moves until you ask. Run the same planned switchover in the other
direction when you choose. Between the two, dc-b keeps serving and dc-a is a hot standby again.

## Limits

- The standby's capacity is paid for and idle. That is the point; there is no cheaper variant of
  this architecture.
- Standby pods must be Ready without the database. If your application fails readiness when the
  database Service has no endpoints, the standby never reaches `minReadyReplicas` and a switchover
  waits on it.
- A rollout updates the standby first (canary), so a bad image is stopped before it reaches the
  serving DC. That protection exists here because the standby has pods.
- Established connections survive the gate closing; the pod label
  `apps.k8s.appscode.com/serving` goes false and the application must close them (the manifest mounts
  it through the downward API).
- The control plane needs a third location for automatic failover: see the README.
