# Reference manifests

These are the plain-manifest form of the two CattleSet roles. The Helm chart (`charts/cattleset` in `kubeops.dev/installer`) is the supported install and is generated from the same flags and RBAC; use these to read what each role needs, or to run CattleSet without the chart.

- `hub.yaml`: the hub controller and its admission webhook. Two replicas, leader election on, no gate agent. Install once, on the OCM hub.
- `gate-agent.yaml`: the spoke gate agent. Install on **every Member spoke**, with `--dc-name` set to that spoke's managed cluster name. In production the OCM add-on that ships dr-controlplane's agent can deliver it by ManifestWork instead.
- `alerts.yaml`: a prometheus-operator `PrometheusRule` for the metrics the hub controller (`--metrics-bind-address`) and the gate agents export: no DC serving, a stalled data tier, an unhealthy site, a silent gate agent, an old site heartbeat (also what a spoke clock that is behind looks like), a failed, held or lagging rollout. Scrape the hub controller and every spoke's gate agent.
- `spoke-work-agent-traffic.yaml`: on every Member spoke whose herds use `traffic.httpRoute` or `traffic.gslb`, lets the OCM work agent apply those objects (a stock klusterlet is forbidden to).

Prerequisites on the hub: OCM (the `ManifestWork` CRD), petset's CRDs (`PlacementPolicy`, `FailoverGroup`), and dr-controlplane. A webhook needs a serving certificate in `cattleset-webhook-tls` and the `MutatingWebhookConfiguration` and `ValidatingWebhookConfiguration` with its CA bundle (cert-manager or the installer chart does this; it is not repeated here).

The hub controller needs **no** write access to Leases. The coordination plane is read through `--coord-kubeconfig` (a Secret mounted at `/coord/kubeconfig`), or the hub's own API server when that is empty.
