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

# Installs open source KubeSlice (controller and worker charts $KUBESLICE_VERSION from
# https://kubeslice.github.io/kubeslice/, as kubeslice-cli does) with the controller on the
# hub cluster and a worker on dc-a and dc-b, then a slice named demo that onboards the
# namespace orders on both. Needs a base lab started with CNI_CALICO=1.

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
KUBESLICE_VERSION=${KUBESLICE_VERSION:-1.5.0}
CERT_MANAGER_CHART_VERSION=${CERT_MANAGER_CHART_VERSION:-v1.7.0}
PROJECT=demo
PNS=kubeslice-$PROJECT

helm repo add kubeslice https://kubeslice.github.io/kubeslice/ >/dev/null 2>&1 || true
helm repo update kubeslice >/dev/null
HUBIP=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "$HUB-control-plane")
H="helm --kube-context kind-$HUB"

# gcr.io/kubebuilder/kube-rbac-proxy (the chart default) no longer exists; the same proxy is on quay.io/brancz
log "cert-manager and the controller on the hub"
$H upgrade -i cert-manager kubeslice/cert-manager --version "$CERT_MANAGER_CHART_VERSION" -n cert-manager --create-namespace --set installCRDs=true --wait >/dev/null
$H upgrade -i kubeslice-controller kubeslice/kubeslice-controller -n kubeslice-controller --create-namespace \
    --version "$KUBESLICE_VERSION" --set kubeslice.controller.endpoint="https://$HUBIP:6443" \
    --set kubeslice.rbacproxy.image=quay.io/brancz/kube-rbac-proxy --set kubeslice.rbacproxy.tag=v0.16.0 --wait --timeout 5m >/dev/null
# The controller's webhooks refuse connections for a few seconds after its Deployment is Available ("connection refused"
# on the first apply), so an apply is retried.
apply_retry() { # the manifest on stdin
    local f=$LAB/kubeslice-apply.yaml i
    cat >"$f"
    for i in $(seq 1 30); do
        if kh apply -f "$f" >/dev/null 2>"$f.err"; then return 0; fi
        sleep 4
    done
    cat "$f.err" >&2
    return 1
}
apply_retry <<CFG
apiVersion: controller.kubeslice.io/v1alpha1
kind: Project
metadata: {name: $PROJECT, namespace: kubeslice-controller}
spec: {serviceAccount: {readWrite: [admin]}}
CFG
wait_for "project namespace" 120 kh get ns "$PNS"
for dc in "${DCS[@]}"; do
    apply_retry <<CFG
apiVersion: controller.kubeslice.io/v1alpha1
kind: Cluster
metadata: {name: $dc, namespace: $PNS}
spec: {clusterProperty: {}}
CFG
done

log "workers"
for dc in "${DCS[@]}"; do
    k "$dc" label node --all kubeslice.io/node-type=gateway --overwrite >/dev/null
    # the controller creates the secret first and fills in controllerEndpoint a moment later: a worker installed from the
    # early secret gets "endpoint: null" and never registers
    wait_for "$dc: worker secret in the controller, with its endpoint" 120 bash -c "kubectl --context kind-$HUB -n $PNS get secret kubeslice-rbac-worker-$dc -o json | jq -e '.data.controllerEndpoint and .data.token and .data[\"ca.crt\"] and .data.namespace' >/dev/null"
    sec=$(kh -n "$PNS" get secret "kubeslice-rbac-worker-$dc" -o json)
    ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "${PFX}$dc-control-plane")
    cat >"$LAB/kubeslice-worker-$dc.yaml" <<CFG
controllerSecret:
  namespace: $(jq -r '.data.namespace' <<<"$sec")
  endpoint: $(jq -r '.data.controllerEndpoint' <<<"$sec")
  ca.crt: $(jq -r '.data["ca.crt"]' <<<"$sec")
  token: $(jq -r '.data.token' <<<"$sec")
metrics: {insecure: true}
rbacproxy: {image: quay.io/brancz/kube-rbac-proxy, tag: v0.16.0}
cluster: {name: $dc, endpoint: "https://$ip:6443"}
CFG
    helm --kube-context "kind-${PFX}$dc" upgrade -i kubeslice-worker kubeslice/kubeslice-worker -n kubeslice-system --create-namespace \
        --version "$KUBESLICE_VERSION" -f "$LAB/kubeslice-worker-$dc.yaml" --wait --timeout 8m >/dev/null
done
for dc in "${DCS[@]}"; do
    wait_for "$dc registered" 420 bash -c "[[ \$(kubectl --context kind-$HUB -n $PNS get cluster $dc -o jsonpath='{.status.registrationStatus}') == Registered ]]"
done

log "the slice"
apply_retry <<CFG
apiVersion: controller.kubeslice.io/v1alpha1
kind: SliceConfig
metadata: {name: demo, namespace: $PNS}
spec:
  sliceSubnet: 10.50.0.0/16
  sliceType: Application
  sliceGatewayProvider: {sliceGatewayType: OpenVPN, sliceCaType: Local}
  sliceIpamType: Local
  clusters: [dc-a, dc-b]
  qosProfileDetails: {queueType: HTB, priority: 1, tcType: BANDWIDTH_CONTROL, bandwidthCeilingKbps: 5120, bandwidthGuaranteedKbps: 2560, dscpClass: AF11}
  namespaceIsolationProfile:
    applicationNamespaces:
      - {namespace: orders, clusters: ['*']}
CFG
for dc in "${DCS[@]}"; do
    # the gateway pods are named demo-dc-a-dc-b-0-0-..., so they are found by their label
    wait_for "$dc: slice gateway pods" 300 bash -c "[[ -n \$(kubectl --context kind-${PFX}$dc -n kubeslice-system get pods -l kubeslice.io/pod-type=slicegateway -o name) ]]"
done
echo "slice requested"
