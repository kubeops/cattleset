# 2. Active-passive, warm standby

A reduced copy of the application runs in the standby DC. On failover it is scaled up before it is
admitted. A per-site HorizontalPodAutoscaler follows the posture.

```mermaid
flowchart LR
  user([clients]) --> gslb{"GSLB<br/>failover, primary dc-a"}
  gslb -->|serving| A
  gslb -. closed .-> B
  subgraph A["dc-a, serving"]
    a_app["orders-api<br/>floor 6, HPA up to 20"]
    a_db[("orders-db primary")]
    a_app --> a_db
  end
  subgraph B["dc-b, standby"]
    b_app["orders-api x2<br/>floor 2, HPA up to 20"]
    b_db[("orders-db replica")]
  end
  a_db == replication ==> b_db
```

How clients are steered to the open site (DNS, BGP, a mesh, a load balancer) is compared in [networking.md](networking.md).

## When to use it

- You can accept a failover that waits for a scale-up, but want the application proven and
  running in the standby DC (image pulled, config loaded, connections to the local Service tested).
- Load is variable, so each site autoscales anyway.

## How CattleSet achieves it

- `standbyReplicas: 2` is less than `replicas: 6`. The standby renders 2.
- `autoscaling.maxReplicas: 20` renders one HPA per site. Its `minReplicas` is the site's current
  posture: the serving DC's floor is 6, the standby's is 2. The controller rewrites the floor when the
  posture changes; the HPA scales above it from CPU.
- On a failover, or when the application's Lease or a dependency's Lease points at dc-b (scale up
  early), dc-b's Deployment is rendered with 6 and its floor becomes 6. The site is admitted when it
  has `minReadyReplicas` (2) available, so with this setting it can be admitted before it reaches 6;
  raise `minReadyReplicas` to hold admission until the herd is full. dc-a's capacity is scaled down only
  after the group is Steady elsewhere (scale down late).
- The hub writes the replica count as an apply-time default and then leaves it to the HPA: the
  ManifestWork carries `ignoreFields $.spec.replicas`. See "Gaps found" in the README for why that
  needed a fix.

### Manifests

<!-- manifest: 02-warm-standby/00-data-tier.yaml -->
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

<!-- manifest: 02-warm-standby/10-application.yaml -->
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
    standbyReplicas: 2          # a small copy runs in the standby DC; the autoscaler grows it on failover
  autoscaling:                  # one HorizontalPodAutoscaler per site; its floor follows the posture
    maxReplicas: 20
  admission:
    minReadyReplicas: 2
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
| Deployment replicas (rendered) | 6 | 2 |
| HPA floor | 6 | 2 |
| Admitted | yes | no |

## Unplanned loss of dc-a

1. dc-a is unseen: capacity holds, nothing is admitted.
2. The database's Lease moves to dc-b. In the same reconcile, dc-b's Deployment is rendered with 6 and its HPA
   floor becomes 6: it starts scaling before the database is writable, so the scale-up and the promotion
   overlap rather than add.
3. The database is writable in dc-b and the site has `minReadyReplicas`: admitted, `servingDCs` is `[dc-b]`.
4. The application's group is Steady on dc-b. dc-a's rendered count then drops to 2 and its floor to 2 when it
   is next reconciled (it is the standby again).

## Planned switchover

As in the hot standby, with one addition: the request for the application's Lease handoff is made
once dc-b has `minReadyReplicas` pods (here 2, which it already has), and dc-b is scaled to 6 in the
same pass. The switchover does not wait for 6.

## Failback

dc-a returns and runs at its standby size, 2. The planned switchover back scales it up first
(it is the target now), and scales dc-b down only after the group is Steady on dc-a. The test drives this
and asserts both floors.

## Limits

- While dc-b scales from 2 to 6, it can be admitted with 2 pods. Size `minReadyReplicas` for the traffic you
  must carry on the first second, not for the final size.
- The rendered `replicas` is a starting value once an HPA exists. What the site actually runs is the HPA's.
  Metric-driven scaling (CPU, with metrics-server on the spoke) was not exercised: see "Measured and not measured".
- Rollouts update the standby first, with 2 pods; the canary is small but real.
