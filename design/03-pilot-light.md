# 3. Active-passive, pilot light

The standby DC has no application pods at all. Config, Services, routes and the (zero-replica)
Deployment are in place; the herd is started on failover. Cheapest of the active-passive designs,
slowest to recover.

```mermaid
flowchart LR
  user([clients]) --> gslb{"GSLB<br/>failover, primary dc-a"}
  gslb -->|serving| A
  gslb -. nothing to serve .-> B
  subgraph A["dc-a, serving"]
    a_app["orders-api x6"]
    a_db[("orders-db primary")]
    a_app --> a_db
  end
  subgraph B["dc-b, pilot light"]
    b_app["orders-api x0<br/>Deployment, Service, route exist"]
    b_db[("orders-db replica")]
  end
  a_db == replication ==> b_db
```

How clients are steered to the open site (DNS, BGP, a mesh, a load balancer) is compared in [networking.md](networking.md).

## When to use it

- The recovery time objective is long enough to start a whole herd (minutes, not seconds).
- The application is cheap to start and the standby capacity must be close to free.

## How CattleSet achieves it

- `standbyReplicas: 0`. The standby's Deployment is rendered with 0 replicas.
- **Promotion is a scale-up and the gate waits for it.** The target is scaled to the full count when the
  Lease or a dependency moves towards it, and is admitted only when it has `minReadyReplicas` (3) available.
  Without `minReadyReplicas` a promoted site with zero pods would be admitted and serve nothing.
- Two variants, because the autoscaler changes how the count is applied:
  - `plain/`: the count is applied as a normal field.
  - `autoscaled/`: `spec.autoscaling` adds a per-site HPA, but **only on a site that has pods**. An
    HPA cannot hold a Deployment at 0, and `renderHPA` returns nothing at 0 replicas, so the standby has no
    HPA until it is promoted, and the promoted site gets one with floor 6. After failback, dc-a drops back
    to 0 and its HPA is removed in the same pass.
- The pilot-light failure that existed before this work: with an HPA present, the ManifestWork ignored
  `spec.replicas` from the first apply, so a promoted site's Deployment (live at 0) was never written to
  6 and the HPA stayed disabled. Verified on real OCM v1.4.0 and fixed: see "Gaps found" in the README.

### Manifests: plain

<!-- manifest: 03-pilot-light/plain/00-data-tier.yaml -->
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

<!-- manifest: 03-pilot-light/plain/10-application.yaml -->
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
    standbyReplicas: 0          # no pods in the standby DC until it is promoted
    standbyCanary: true         # a new template runs as one closed pod in the standby before the serving DC takes it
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

### Manifests: with autoscaling

Only the CattleSet differs (it adds `spec.autoscaling`); the data tier is identical.

<!-- manifest: 03-pilot-light/autoscaled/00-data-tier.yaml -->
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

<!-- manifest: 03-pilot-light/autoscaled/10-application.yaml -->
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
    standbyReplicas: 0          # no pods in the standby DC until it is promoted
    standbyCanary: true         # a new template runs as one closed pod in the standby before the serving DC takes it
  autoscaling:                  # one HorizontalPodAutoscaler per site; its floor follows the posture
    maxReplicas: 20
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
| Deployment replicas (rendered) | 6 | 0 |
| HPA (autoscaled variant) | floor 6 | none |
| Admitted | yes | no |

## Unplanned loss of dc-a

1. dc-a unseen: capacity holds, nothing admitted.
2. The database's Lease moves to dc-b: dc-b is rendered with 6 straight away (scale up early). In the
   autoscaled variant the first write is a plain write of 6 and the HPA arrives with the site's pods; see Gaps.
3. The database is writable in dc-b, but the site has no pods yet: **the gate stays closed** until 3 are available.
   The test asserts that nobody answers in this window.
4. Pods are up, dc-b is admitted, the group is Steady on dc-b, dc-a is scaled to 0 (plain) or has its HPA removed (autoscaled).

The recovery time is database promotion plus the time to schedule, pull and start `minReadyReplicas` pods
(not measured here).

## Planned switchover to the cold site

The same sequence, with the target scaled first: dr-controlplane freezes writes on the old holder, moves the database,
and asks the application to follow. The request for the application's Lease is withheld until the target has
`minReadyReplicas` available, so a cold site is not handed the Lease while it has no pods. A planned
switchover to a pilot-light site therefore includes the start-up time of the herd as a write outage. The
test asserts the order, with a three-step pod start-up.

## Failback

dc-a is the cold site again after the failover (0 pods). Failback is the planned switchover above in the
other direction, and takes the same start-up time. There is no cheaper way back.

## Limits

- **The standby canary is opt-in.** Without `topology.standbyCanary` a 0-replica site converges trivially, so a bad
  image meets the serving DC first. With it (set in both manifests above) a new template runs as one replica in
  the standby, behind a `Closed` gate and with no HPA or PDB, and the serving site takes it only after that pod is
  available. The proof is written to `status.sites[].provenRevision` before the pod is taken down, so a restart or a
  leader change decides the same. It is opt-in because an application that cannot become ready without its database
  (which the standby does not have) would stall every rollout at the standby with `ProgressDeadlineExceeded`. The
  proof is cluster-wide per revision: a rollback to a revision some site already proved is not canaried again. A
  failover or switchover during the canary makes the site the serving one, so the count and gate of the posture apply
  at once and the site then runs whatever template it carries. A DC that has been down for more than five minutes and
  a site with no ManifestWork yet get no canary.
- Image pulls: the standby has never run the image unless a rollout put it there. Pre-pull or mirror the image
  to the standby DC's registry; the controller cannot do it.
- A `minReadyReplicas` of 0 (the default) means a promoted pilot-light site is admitted with no pods. Set it.
- Only one cold DC: if you run the pilot light for both directions, both sites must be able to hold the full herd.
