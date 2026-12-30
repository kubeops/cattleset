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

# Builds the base of the mesh lab: three kind clusters on a private docker network
# (cattleset-hub, cattleset-dc-a, cattleset-dc-b), MetalLB on the Members, real OCM
# (clusteradm, $OCM_VERSION), the real CattleSet hub controller (with its webhook) and
# gate agents built from this tree and deployed from deploy/, and a real PostgreSQL
# pod behind orders-db on each Member. It touches no other cluster.
#
#   DB_NS_LABELS='istio-injection: enabled' hack/mesh-lab/up.sh   # label the db namespace
#
# What is played (dr-controlplane and KubeDB are not available): see drc.sh.

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
mkdir -p "$LAB/state" "$LAB/bin"
DB_NS_LABELS=${DB_NS_LABELS:-}
SKIP_BUILD=${SKIP_BUILD:-}
CNI_CALICO=${CNI_CALICO:-} # set to 1 for the KubeSlice run
# CNI_CILIUM=1 creates the clusters without kindnet and kube-proxy and installs Cilium
# (kube-proxy replacement, BGP control plane) as the CNI; NO_METALLB=1 leaves MetalLB out,
# since Cilium's LB IPAM then gives LoadBalancer addresses.
CNI_CILIUM=${CNI_CILIUM:-}
CILIUM_VERSION=${CILIUM_VERSION:-1.19.12}
NO_METALLB=${NO_METALLB:-}
CALICO_VERSION=${CALICO_VERSION:-v3.33.1}

for t in kind kubectl helm docker jq openssl; do command -v "$t" >/dev/null || {
    echo "missing $t" >&2
    exit 1
}; done
[[ -x $LAB/bin/clusteradm ]] || {
    echo "missing $LAB/bin/clusteradm (see README.md)" >&2
    exit 1
}

log "build the images"
cd "$ROOT"
if [[ -z $SKIP_BUILD ]]; then
    TMP=$(mktemp -d)
    CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=vendor go build -o "$TMP/cattleset" ./cmd/cattleset
    printf 'FROM scratch\nCOPY cattleset /cattleset\nUSER 65532:65532\nENTRYPOINT ["/cattleset"]\n' >"$TMP/Dockerfile"
    docker build -q -t "$CS_IMAGE" "$TMP" >/dev/null
    rm -rf "$TMP"
    docker build -q -t "$APP_IMAGE" "$HERE/app" >/dev/null
fi

log "docker network $NET ($SUBNET) and the three kind clusters"
docker network inspect "$NET" >/dev/null 2>&1 || docker network create --subnet "$SUBNET" "$NET" >/dev/null
i=0
for c in "${CLUSTERS[@]}"; do
    i=$((i + 1))
    name=${PFX}$c
    kind get clusters 2>/dev/null | grep -qx "$name" && continue
    cat >"$LAB/kind-$c.yaml" <<CFG
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: $([[ -n $CNI_CALICO || -n $CNI_CILIUM ]] && echo true || echo false)
$([[ -n $CNI_CILIUM ]] && echo '  kubeProxyMode: "none"')
  podSubnet: 10.1$i.0.0/16
  serviceSubnet: 10.11$i.0.0/16
nodes:
  - role: control-plane
    image: $NODE_IMAGE
CFG
    kind create cluster --name "$name" --config "$LAB/kind-$c.yaml" ${CNI_CALICO:+--wait 0s} ${CNI_CILIUM:+--wait 0s} >/dev/null
    if [[ -n $CNI_CILIUM ]]; then
        [[ -f $LAB/dl/cilium-$CILIUM_VERSION.tgz ]] || helm pull cilium --repo https://helm.cilium.io --version "$CILIUM_VERSION" -d "$LAB/dl" >/dev/null
        # CILIUM_CHART_SHA256 (hack/e2e-arch sets it) refuses a chart that is not the pinned one
        if [[ -n ${CILIUM_CHART_SHA256:-} ]] && ! echo "$CILIUM_CHART_SHA256  $LAB/dl/cilium-$CILIUM_VERSION.tgz" | sha256sum -c --status; then
            echo "the Cilium chart $LAB/dl/cilium-$CILIUM_VERSION.tgz does not match the pinned SHA-256 $CILIUM_CHART_SHA256" >&2
            exit 1
        fi
        helm --kube-context "kind-$name" upgrade --install cilium "$LAB/dl/cilium-$CILIUM_VERSION.tgz" -n kube-system \
            --set ipam.mode=kubernetes --set kubeProxyReplacement=true --set "k8sServiceHost=$name-control-plane" --set k8sServicePort=6443 \
            --set bgpControlPlane.enabled=true --set operator.replicas=1 --set hubble.enabled=false --set envoy.enabled=false \
            --wait --timeout 300s >/dev/null
        kubectl --context "kind-$name" wait --for=condition=Ready node --all --timeout=300s >/dev/null
    fi
    if [[ -n $CNI_CALICO ]]; then
        # KubeSlice's own kind topology disables kindnet and installs Calico
        curl -sL "https://raw.githubusercontent.com/projectcalico/calico/$CALICO_VERSION/manifests/calico.yaml" |
            sed "s#192.168.0.0/16#10.1$i.0.0/16#" | kubectl --context "kind-$name" apply -f - >/dev/null
        kubectl --context "kind-$name" wait --for=condition=Ready node --all --timeout=300s >/dev/null
    fi
done
# kind merged the three contexts into $KUBECONFIG (a file private to the lab)
for c in "${CLUSTERS[@]}"; do
    # postgres:17-alpine is pulled by the nodes: the multi-platform image does not import from this docker's store
    for img in "$CS_IMAGE" "$APP_IMAGE"; do kind load docker-image "$img" --name "${PFX}$c" >/dev/null; done
done

mlb_config() {
    cat <<CFG
apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata: {name: lab, namespace: metallb-system}
spec: {addresses: ["${POOL_PREFIX:-172.30.255}.$1-${POOL_PREFIX:-172.30.255}.$(($1 + 39))"]}
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata: {name: lab, namespace: metallb-system}
CFG
}
# WITH_METALLB=0 skips it for a case that has no LoadBalancer Service (hack/e2e-arch).
if [[ ${WITH_METALLB:-1} == 1 ]]; then
    log "MetalLB on the Members (the east-west gateways and ingress gateways need LoadBalancer addresses)"
    pool=10
    for dc in "${DCS[@]}"; do
        [[ -n $NO_METALLB ]] && break
        k "$dc" apply -f "$LAB/metallb-native.yaml" >/dev/null
        k "$dc" -n metallb-system rollout status deploy/controller --timeout=180s >/dev/null
        k "$dc" -n metallb-system rollout status ds/speaker --timeout=180s >/dev/null
        until mlb_config "$pool" | k "$dc" apply -f - >/dev/null 2>&1; do sleep 2; done
        pool=$((pool + 50))
    done
fi

log "OCM $OCM_VERSION: hub on cattleset-hub, managed clusters dc-a and dc-b"
HUBIP=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "$HUB-control-plane")
if ! kh get ns open-cluster-management-hub >/dev/null 2>&1; then
    clusteradm init --wait --context "kind-$HUB" >"$LAB/ocm-init.log" 2>&1
fi
JOIN=$(clusteradm get token --context "kind-$HUB" | grep -o 'clusteradm join.*' | head -1)
TOKEN=$(sed -E 's/.*--hub-token ([^ ]+).*/\1/' <<<"$JOIN")
for dc in "${DCS[@]}"; do
    k "$dc" get ns open-cluster-management-agent >/dev/null 2>&1 && continue
    clusteradm join --hub-token "$TOKEN" --hub-apiserver "https://$HUBIP:6443" --cluster-name "$dc" \
        --wait --context "kind-${PFX}$dc" >"$LAB/ocm-join-$dc.log" 2>&1
done
wait_for "both managed clusters registered" 120 bash -c "[[ \$(kubectl --context kind-$HUB get managedcluster -o name | wc -l) == 2 ]]"
clusteradm accept --clusters dc-a,dc-b --wait --context "kind-$HUB" >/dev/null 2>&1 || clusteradm accept --clusters dc-a,dc-b --context "kind-$HUB" >/dev/null
wait_for "dc-a and dc-b are Available" 180 bash -c "[[ \$(kubectl --context kind-$HUB get managedcluster dc-a dc-b -o json | jq '[.items[].status.conditions[]? | select(.type==\"ManagedClusterConditionAvailable\" and .status==\"True\")] | length') == 2 ]]"

log "CRDs, the hub controller and its webhook, from deploy/hub.yaml"
for f in crds/apps.k8s.appscode.com_cattlesets.yaml vendor/kubeops.dev/petset/crds/apps.k8s.appscode.com_placementpolicies.yaml vendor/kubeops.dev/petset/crds/apps.k8s.appscode.com_failovergroups.yaml; do
    kh apply --server-side -f "$ROOT/$f" >/dev/null
done
kh wait --for=condition=Established crd --all --timeout=60s >/dev/null
kh get ns cattleset-system >/dev/null 2>&1 || kh create ns cattleset-system >/dev/null
kh get ns dc-failover >/dev/null 2>&1 || kh create ns dc-failover >/dev/null
W=$(mktemp -d)
cat >"$W/ext.cnf" <<CFG
subjectAltName=DNS:cattleset-webhook.cattleset-system.svc
CFG
openssl req -x509 -newkey rsa:2048 -nodes -days 7 -subj '/CN=cattleset-lab-ca' -keyout "$W/ca.key" -out "$W/ca.crt" >/dev/null 2>&1
openssl req -newkey rsa:2048 -nodes -subj '/CN=cattleset-webhook.cattleset-system.svc' -keyout "$W/tls.key" -out "$W/tls.csr" >/dev/null 2>&1
openssl x509 -req -in "$W/tls.csr" -CA "$W/ca.crt" -CAkey "$W/ca.key" -CAcreateserial -days 7 -extfile "$W/ext.cnf" -out "$W/tls.crt" >/dev/null 2>&1
kh -n cattleset-system delete secret cattleset-webhook-tls --ignore-not-found >/dev/null
kh -n cattleset-system create secret tls cattleset-webhook-tls --cert="$W/tls.crt" --key="$W/tls.key" >/dev/null
sed -e "s#ghcr.io/kubeops/cattleset:latest#$CS_IMAGE#" -e '/--coord-kubeconfig=/d' \
    -e "s#--cluster-name=hub#--cluster-name=$HUBDC#" -e "s#--arbiter-hub=true#--arbiter-hub=$([[ $HUBDC == hub ]] && echo true || echo false)#" \
    -e "/image: $CS_IMAGE/a\          imagePullPolicy: Never" deploy/hub.yaml | kh apply -f - >/dev/null
CA=$(base64 -w0 <"$W/ca.crt")
for kind in Mutating Validating; do
    lower=$(tr 'A-Z' 'a-z' <<<"$kind")
    path=$([[ $kind == Mutating ]] && echo mutate || echo validate)
    kh apply -f - >/dev/null <<CFG
apiVersion: admissionregistration.k8s.io/v1
kind: ${kind}WebhookConfiguration
metadata: {name: cattleset-$lower}
webhooks:
  - name: ${lower:0:1}cattleset.kb.io
    admissionReviewVersions: [v1]
    sideEffects: None
    failurePolicy: Fail
    clientConfig:
      service: {name: cattleset-webhook, namespace: cattleset-system, path: /$path-apps-k8s-appscode-com-v1-cattleset}
      caBundle: $CA
    rules:
      - {apiGroups: [apps.k8s.appscode.com], apiVersions: [v1], resources: [cattlesets], operations: [CREATE, UPDATE]}
CFG
done
wait_for "the hub controller is available" 180 kh -n cattleset-system wait --for=condition=Available deploy/cattleset --timeout=5s
rm -rf "$W"

log "the gate agent on each Member, from deploy/gate-agent.yaml, and the database"
for dc in "${DCS[@]}"; do
    k "$dc" get ns cattleset-system >/dev/null 2>&1 || k "$dc" create ns cattleset-system >/dev/null
    k "$dc" get ns dc-failover >/dev/null 2>&1 || k "$dc" create ns dc-failover >/dev/null
    sed -e "s#ghcr.io/kubeops/cattleset:latest#$CS_IMAGE#" -e "s#REPLACE-WITH-THIS-SPOKES-MANAGED-CLUSTER-NAME#$dc#" \
        -e "/image: $CS_IMAGE/a\          imagePullPolicy: Never" deploy/gate-agent.yaml | k "$dc" apply -f - >/dev/null
    sed -e "s#@NS_LABELS@#$DB_NS_LABELS#" -e "s#@POD_LABELS@#${DB_POD_LABELS:-}#" "$HERE/lab-db.yaml" | k "$dc" apply -f - >/dev/null
done
for dc in "${DCS[@]}"; do
    wait_for "$dc: gate agent available" 180 k "$dc" -n cattleset-system wait --for=condition=Available deploy/cattleset-gate-agent --timeout=5s
    wait_for "$dc: database pod ready" 180 k "$dc" -n db wait --for=condition=Ready pod -l app=orders-db --timeout=5s
done
k dc-a -n db label pod -l app=orders-db role=primary --overwrite >/dev/null
echo dc-a >"$LAB/state/db-dc"
echo dc-a >"$LAB/state/app-dc"
echo "lab base is up. Next: hack/mesh-lab/drc.sh start"
