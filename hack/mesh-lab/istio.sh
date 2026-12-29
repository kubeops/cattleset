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

# Installs real Istio $ISTIO_VERSION as a multi-primary, multi-network mesh over dc-a
# (cluster1, network1) and dc-b (cluster2, network2), following
# https://istio.io/latest/docs/setup/install/multicluster/multi-primary_multi-network/ :
# a shared root CA, istiod in each cluster, an east-west gateway in each, the services
# exposed through it, and a remote secret each way. The hub is not in the mesh.
#
#   ISTIO_EXTRA_MESH_CONFIG=...  not used; mesh settings are patched later by the checks.

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
cd "$ISTIO_DIR"

# Functions, not associative arrays: shfmt rewrites the key dc-a in an array literal into the
# arithmetic dc - a, and the lookup then finds nothing.
cluster_of() { case $1 in dc-a) echo cluster1 ;; dc-b) echo cluster2 ;; esac }
network_of() { case $1 in dc-a) echo network1 ;; dc-b) echo network2 ;; esac }

log "shared root CA and a cacerts secret per cluster"
mkdir -p "$LAB/certs" && cd "$LAB/certs"
if [[ ! -f root-cert.pem ]]; then
    make -f "$ISTIO_DIR/tools/certs/Makefile.selfsigned.mk" root-ca >/dev/null
    for dc in "${DCS[@]}"; do make -f "$ISTIO_DIR/tools/certs/Makefile.selfsigned.mk" "$(cluster_of "$dc")-cacerts" >/dev/null; done
fi
for dc in "${DCS[@]}"; do
    k "$dc" get ns istio-system >/dev/null 2>&1 || k "$dc" create ns istio-system >/dev/null
    k "$dc" label ns istio-system "topology.istio.io/network=$(network_of "$dc")" --overwrite >/dev/null
    k "$dc" -n istio-system get secret cacerts >/dev/null 2>&1 ||
        k "$dc" -n istio-system create secret generic cacerts \
            --from-file="$(cluster_of "$dc")/ca-cert.pem" --from-file="$(cluster_of "$dc")/ca-key.pem" \
            --from-file="$(cluster_of "$dc")/root-cert.pem" --from-file="$(cluster_of "$dc")/cert-chain.pem" >/dev/null
done
cd "$ISTIO_DIR"

log "istiod in each cluster (small requests: the lab shares a laptop)"
for dc in "${DCS[@]}"; do
    istioctl install -y --context "kind-${PFX}$dc" -f - >/dev/null <<CFG
apiVersion: install.istio.io/v1alpha1
kind: IstioOperator
spec:
  values:
    global:
      meshID: mesh1
      multiCluster: {clusterName: $(cluster_of "$dc")}
      network: $(network_of "$dc")
  components:
    pilot:
      k8s:
        resources: {requests: {cpu: 100m, memory: 256Mi}}
CFG
done

log "east-west gateway in each cluster, and the services exposed through it"
for dc in "${DCS[@]}"; do
    samples/multicluster/gen-eastwest-gateway.sh --network "$(network_of "$dc")" |
        istioctl install -y --context "kind-${PFX}$dc" -f - >/dev/null
    k "$dc" apply -n istio-system -f samples/multicluster/expose-services.yaml >/dev/null
done
for dc in "${DCS[@]}"; do
    wait_for "$dc: east-west gateway has an address" 120 bash -c "[[ -n \$(kubectl --context kind-${PFX}$dc -n istio-system get svc istio-eastwestgateway -o jsonpath='{.status.loadBalancer.ingress[0].ip}') ]]"
done

log "remote secrets, both ways (the API servers are reached on the docker network)"
for dc in "${DCS[@]}"; do
    other=dc-b
    [[ $dc == dc-b ]] && other=dc-a
    ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "${PFX}$dc-control-plane")
    istioctl create-remote-secret --context "kind-${PFX}$dc" --name "$(cluster_of "$dc")" --server "https://$ip:6443" |
        k "$other" apply -f - >/dev/null
done
for dc in "${DCS[@]}"; do
    k "$dc" -n istio-system rollout status deploy/istiod --timeout=180s >/dev/null
done
istioctl version --context kind-${PFX}dc-a 2>&1 | head -4
echo "istio is up"
