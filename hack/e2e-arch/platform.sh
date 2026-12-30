#!/usr/bin/env bash

# Copyright AppsCode Inc. and Contributors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# The platform layers a case stands on, built with the scripts of hack/mesh-lab and
# hack/traffic-lab (not rewritten): the base (kind clusters, real OCM, the hub controller and
# its webhook, the gate agents, a database pod per Member, the played dr-controlplane), and on
# top of it Istio, KubeSlice or k8gb. Source it after lib.sh.

# ---------------------------------------------------------------------------
# The base. WITH_METALLB and CALICO are 1 for the layers that need LoadBalancer Services or a CNI of
# their own; the plain cases leave both out. CILIUM is 1 for the Cilium BGP case: Cilium is the CNI of every
# cluster (kube-proxy replacement and the BGP control plane), and it gives the LoadBalancer addresses, so
# it goes with WITH_METALLB 0.
base_up() { # WITH_METALLB CALICO TOOLS [CILIUM]
    local metallb=$1 calico=$2 tools=$3 cilium=${4:-0}
    mkdir -p "$LAB/state"
    phase "tools: clusteradm $OCM_VERSION${tools:+, $tools}"
    TOOLS="clusteradm metallb${tools:+ $tools}" "$ROOT/hack/mesh-lab/tools.sh"
    phase "the base: clusters, OCM $OCM_VERSION, the hub controller, the gate agents, the databases"
    # Docker's own image store builds the application image; the controller is built from this checkout.
    WITH_METALLB=$metallb CNI_CALICO=$([[ $calico == 1 ]] && echo 1 || true) CNI_CILIUM=$([[ $cilium == 1 ]] && echo 1 || true) \
    SKIP_BUILD=${E2E_SKIP_BUILD:-} "$ROOT/hack/mesh-lab/up.sh"
    phase "the played dr-controlplane: Leases, markers, FailoverGroups"
    "$ROOT/hack/mesh-lab/drc.sh" seed
    "$ROOT/hack/mesh-lab/drc.sh" start
}

# extra_db NAME PRIMARY_DC: another database (a PostgreSQL pod and the Service NAME) in each Member's db
# namespace, the primary on PRIMARY_DC; for mutual DR, which has two databases.
extra_db() {
    local name=$1 primary=$2 dc
    for dc in "${DCS[@]}"; do
        sed -e "s/orders-db/$name/g" -e 's#@NS_LABELS@##' -e 's#@POD_LABELS@##' "$ROOT/hack/mesh-lab/lab-db.yaml" | k "$dc" apply -f - >/dev/null
    done
    for dc in "${DCS[@]}"; do
        eventually "$dc: the database pod of $name is Ready" "$T_POD" k "$dc" -n db wait --for=condition=Ready pod -l "app=$name" --timeout=5s
    done
    k "$primary" -n db label pod -l "app=$name" role=primary --overwrite >/dev/null
}

# standin_instances NAME: a Service NAME in each Member's db namespace over the PostgreSQL pod,
# whatever its role: the local instance of a leaderless database (Cassandra), which is never
# promoted. The pod is the stand-in; what the gate reads is that the Service has a ready endpoint.
standin_instances() {
    local name=$1 dc
    for dc in "${DCS[@]}"; do
        k "$dc" -n db apply -f - >/dev/null <<CFG
apiVersion: v1
kind: Service
metadata: {name: $name, namespace: db}
spec:
  selector: {app: orders-db}
  ports: [{name: db, port: 9042, targetPort: 5432}]
CFG
    done
}

# traffic_crds: what the hub controller renders for traffic.gslb and traffic.httpRoute is a k8gb Gslb
# and a Gateway API HTTPRoute. Without a controller for either, the real CRDs still let the API server
# of each Member validate the objects the work agent applies, and the work agent's grant is needed.
traffic_crds() {
    local dc w gw=$LAB/dl/gateway-api-$E2E_GATEWAY_API_VERSION.yaml chart=$LAB/dl/k8gb-$K8GB_VERSION.tgz
    mkdir -p "$LAB/dl"
    export HELM_CACHE_HOME=$LAB/helm-cache HELM_CONFIG_HOME=$LAB/helm-config HELM_DATA_HOME=$LAB/helm-data
    if [[ ! -f $gw ]]; then
        w=$(mktemp "$LAB/dl/gw.XXXXXX")
        curl -fsSL --retry 3 "https://github.com/kubernetes-sigs/gateway-api/releases/download/$E2E_GATEWAY_API_VERSION/standard-install.yaml" -o "$w"
        echo "$E2E_GATEWAY_API_SHA256  $w" | sha256sum -c --status || die "the Gateway API $E2E_GATEWAY_API_VERSION CRDs do not match the pinned SHA-256"
        mv "$w" "$gw"
    fi
    if [[ ! -f $chart ]]; then
        helm pull k8gb --repo https://www.k8gb.io --version "$K8GB_VERSION" -d "$LAB/dl" >/dev/null
    fi
    echo "$K8GB_CHART_SHA256  $chart" | sha256sum -c --status || die "the k8gb chart does not match the pinned SHA-256"
    for dc in "${DCS[@]}"; do
        k "$dc" apply --server-side -f "$gw" >/dev/null
        tar -xzOf "$chart" k8gb/crd/k8gb.io_gslbs.yaml | k "$dc" apply --server-side -f - >/dev/null
        k "$dc" apply -f "$ROOT/deploy/spoke-work-agent-traffic.yaml" >/dev/null
    done
    ok "the Gateway API $E2E_GATEWAY_API_VERSION and k8gb $K8GB_VERSION CRDs, and the work agent's grant, are on both Members"
}

# clients: a request client in each Member (namespace client). The label is not an Istio one: a plain
# client, so a request goes where kube-proxy sends it.
clients_up() {
    CLIENT_NS_LABEL=${CLIENT_NS_LABEL:-cattleset-e2e/role=client} "$ROOT/hack/mesh-lab/clients.sh"
}

# ---------------------------------------------------------------------------
# The application. deploy_design DIR applies every manifest of design/manifests/DIR to the hub, in file
# order, with the substitutions below and nothing else, and then waits for the CattleSet to be accepted.
#
# What is substituted, all of it because the manifests are one spec for every site and for a cluster that
# has no registry of its own, and none of it something the architectures decide:
#   - the placeholder images are the lab's application image;
#   - the application names its site after its node, so the pod gets NODE_NAME through the downward API
#     (the manifests of 06 to 08 already carry it);
#   - resource requests are scaled down: a runner has 4 vCPUs and the manifests ask for 250m per pod,
#     which would leave a survivor carrying two applications Pending.
deploy_design() { # DIR [FILES...]
    local dir=$ROOT/design/manifests/$1 f
    shift
    local files=("$@")
    if ((${#files[@]} == 0)); then
        mapfile -t files < <(cd "$dir" && ls ./*.yaml | sed 's#^\./##')
    fi
    for f in "${files[@]}"; do
        sed -E \
            -e "s#harbor.local/(orders|ledger)/api:[0-9.]+#$APP_IMAGE#" \
            -e "s#harbor.local/catalog/web:[0-9.]+#$APP_IMAGE#" \
            -e 's#^( *)- \{ name: SERVING_FILE, value: /etc/podinfo/serving \}$#&\n\1- { name: NODE_NAME, valueFrom: { fieldRef: { fieldPath: spec.nodeName } } }#' \
            -e 's#requests: \{ cpu: 250m, memory: 256Mi \}#requests: { cpu: 20m, memory: 32Mi }#' \
            "$dir/$f" | kh apply -f - >/dev/null || die "applying design/manifests/$1/$f failed"
    done
    ok "design/manifests/${dir#"$ROOT"/design/manifests/}: ${files[*]} applied to the hub (image, NODE_NAME and requests substituted)"
}

# remove_herd NS NAME: delete a CattleSet and wait until the hub controller has withdrawn it from
# every Member, so that the next manifests can reuse its names.
# lab_is_up: the containers of every cluster of the layout are running, and the kubeconfig is there
lab_is_up() {
    local c
    [[ -s $LAB/kubeconfig ]] || return 1
    for c in "${CLUSTERS[@]}"; do
        [[ $(docker inspect -f '{{.State.Running}}' "${PFX}${c}-control-plane" 2>/dev/null) == true ]] || return 1
    done
}

remove_herd() {
    kh -n "$1" delete cattleset "$2" --wait=false >/dev/null
    eventually "the CattleSet $2 is gone and its finalizer removed its ManifestWorks" "$T_FEEDBACK" \
        bash -c "! kubectl --context kind-$HUB -n $1 get cattleset $2 && [[ -z \$(kubectl --context kind-$HUB get manifestwork -A -o name | grep cattleset-$1-$2) ]]"
}

# ---------------------------------------------------------------------------
# Layers.
istio_up() {
    phase "Istio $ISTIO_VERSION: multi-primary, multi-network, east-west gateways, remote secrets"
    TOOLS="istio" "$ROOT/hack/mesh-lab/tools.sh"
    "$ROOT/hack/mesh-lab/istio.sh"
    phase "an ingress gateway per Member, with design/manifests/06-istio/20-mesh.yaml"
    ROUTES_FILE=$ROOT/design/manifests/06-istio/20-mesh.yaml "$ROOT/hack/mesh-lab/istio-ingress.sh"
    phase "an in-mesh request client per Member (sidecar injected)"
    CLIENT_NS_LABEL=istio-injection=enabled "$ROOT/hack/mesh-lab/clients.sh"
}

slice_up() {
    phase "KubeSlice $KUBESLICE_VERSION: cert-manager, the controller on the hub, a worker per Member, the slice demo over namespace orders"
    "$ROOT/hack/mesh-lab/kubeslice.sh"
}

k8gb_up() {
    phase "Envoy Gateway $EG_VERSION, k8gb $K8GB_VERSION, an edge DNS server and a resolver"
    PLATFORM_FILE=$ROOT/design/manifests/08-k8gb-gslb/20-platform.yaml "$ROOT/hack/traffic-lab/k8gb/up.sh"
}

# bgp_up PROVIDER (metallb or cilium): the router of design/09 and the platform team's BGP objects of the provider. The
# lab scripts of hack/traffic-lab/anycast do the work: an FRRouting container on the lab network that peers over eBGP with
# the node of each Member (keepalive 3 s, hold time 9 s, ECMP across the two Members' ASNs), two client containers behind it
# that reach the shared address through it, and the design's own 20-<provider>.yaml applied to each Member (only the ASN of
# the Member and the router's address, which is this lab's, differ from the file).
bgp_up() {
    local provider=$1
    phase "the router (FRRouting, $FRR_IMAGE) with two clients behind it, and the $provider BGP objects of design/manifests/09-anycast-bgp"
    docker pull -q "$FRR_IMAGE" >/dev/null || die "pulling $FRR_IMAGE failed"
    "$ROOT/hack/traffic-lab/anycast/router.sh" up
    "$ROOT/hack/traffic-lab/anycast/$provider.sh"
}

# ---------------------------------------------------------------------------
# Tearing the lab down: the played dr-controlplane, every cluster of the lab (whichever layout made it),
# the lab's containers, and its network. Only names that begin with $PFX or are $NET.
lab_down() {
    "$ROOT/hack/mesh-lab/drc.sh" stop >/dev/null 2>&1 || true
    local c n
    for c in hub dc-a dc-b; do kind delete cluster --name "${PFX}$c" >/dev/null 2>&1 || true; done
    for n in $(docker ps -a --format '{{.Names}}' | grep "^${PFX}lab-" || true); do docker rm -f "$n" >/dev/null 2>&1 || true; done
    docker network rm "$NET" >/dev/null 2>&1 || true
    rm -rf "$LAB/state" "$LAB/kubeconfig" "$LAB/frr"
}
