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

# The k8gb stack on the two Members of the traffic lab: Envoy Gateway (a real Gateway API
# implementation, MetalLB gives its Gateway an address), k8gb v1.1.0 with its CoreDNS, and
# a real DNS server (bind 9.20 in a container on the lab network) that is authoritative
# for example.com and delegates cloud.example.com to the CoreDNS of both clusters. The NS
# and glue records are written by hand, from the CoreDNS LoadBalancer addresses, so
# ExternalDNS is not used.
#
#   hack/traffic-lab/k8gb/up.sh
#
# Needs hack/traffic-lab/base.sh to have run.

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../env.sh"
EG_VERSION=${EG_VERSION:-v1.10.1}
K8GB_VERSION=${K8GB_VERSION:-v1.1.0}
BIND=${PFX}lab-bind
BIND_IMAGE=internetsystemsconsortium/bind9:9.20
ZONE_DIR=$LAB/bind
mkdir -p "$ZONE_DIR" "$LAB/dl"
export HELM_CACHE_HOME=$LAB/helm-cache HELM_CONFIG_HOME=$LAB/helm-config HELM_DATA_HOME=$LAB/helm-data

[[ -f $LAB/dl/k8gb-$K8GB_VERSION.tgz ]] || helm pull k8gb --repo https://www.k8gb.io --version "$K8GB_VERSION" -d "$LAB/dl" >/dev/null
CHART=$(ls "$LAB/dl"/k8gb-*.tgz | head -1)
# K8GB_CHART_SHA256 (hack/e2e-arch sets it) refuses a chart that is not the pinned one
if [[ -n ${K8GB_CHART_SHA256:-} ]] && ! echo "$K8GB_CHART_SHA256  $CHART" | sha256sum -c --status; then
    echo "k8gb chart $CHART does not match the pinned SHA-256 $K8GB_CHART_SHA256" >&2
    exit 1
fi

for dc in "${DCS[@]}"; do
    log "$dc: Envoy Gateway $EG_VERSION, the Gateway public-gw, the work agent's grant"
    helm --kube-context "kind-${PFX}$dc" upgrade --install eg oci://docker.io/envoyproxy/gateway-helm --version "$EG_VERSION" \
        -n envoy-gateway-system --create-namespace --wait --timeout 300s >/dev/null
    # PLATFORM_FILE (hack/e2e-arch sets it to design/manifests/08-k8gb-gslb/20-platform.yaml) replaces this copy
    if [[ -n ${PLATFORM_FILE:-} ]]; then
        k "$dc" apply -f "$PLATFORM_FILE" >/dev/null
    else
        k "$dc" apply -f - >/dev/null <<CFG
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata: {name: eg}
spec: {controllerName: gateway.envoyproxy.io/gatewayclass-controller}
---
apiVersion: v1
kind: Namespace
metadata: {name: gateway-infra}
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: public-gw, namespace: gateway-infra}
spec:
  gatewayClassName: eg
  listeners:
    - {name: http, protocol: HTTP, port: 80, allowedRoutes: {namespaces: {from: All}}}
CFG
    fi
    k "$dc" apply -f "$ROOT/deploy/spoke-work-agent-traffic.yaml" >/dev/null
    wait_for "$dc: the Gateway has an address" 120 bash -c "[[ -n \$(kubectl --context kind-${PFX}$dc -n gateway-infra get gateway public-gw -o jsonpath='{.status.addresses[0].value}') ]]"
done

# The edge DNS must exist before k8gb starts, since k8gb resolves its peers through it.
log "bind on the lab network ($BIND_IP), empty for now"
write_zone() { # A_IP B_IP
    cat >"$ZONE_DIR/example.com.zone" <<ZONE
\$TTL 5
@   IN SOA ns.example.com. admin.example.com. ($(date +%s) 5 5 60 5)
@   IN NS  ns.example.com.
ns  IN A   $BIND_IP
; the delegation of the load balanced zone to the CoreDNS of both clusters
cloud                       IN NS gslb-ns-dc-a-cloud.example.com.
cloud                       IN NS gslb-ns-dc-b-cloud.example.com.
gslb-ns-dc-a-cloud          IN A  $1
gslb-ns-dc-b-cloud          IN A  $2
ZONE
}
cat >"$ZONE_DIR/named.conf" <<CFG
options { directory "/var/cache/bind"; recursion no; listen-on { any; }; allow-query { any; }; dnssec-validation no; };
zone "example.com" { type master; file "/etc/bind/example.com.zone"; };
CFG
write_zone 127.0.0.1 127.0.0.1
docker rm -f "$BIND" >/dev/null 2>&1 || true
docker run -d --name "$BIND" --network "$NET" --ip "$BIND_IP" -v "$ZONE_DIR:/etc/bind:ro" "$BIND_IMAGE" -g -c /etc/bind/named.conf >/dev/null

for dc in "${DCS[@]}"; do
    log "$dc: k8gb $K8GB_VERSION"
    other=dc-b
    [[ $dc == dc-b ]] && other=dc-a
    helm --kube-context "kind-${PFX}$dc" upgrade --install k8gb "$CHART" -n k8gb --create-namespace \
        --set "k8gb.dnsZones[0].parentZone=example.com" --set "k8gb.dnsZones[0].loadBalancedZone=cloud.example.com" \
        --set "k8gb.edgeDNSServers[0]=$BIND_IP" --set "k8gb.clusterGeoTag=$dc" --set "k8gb.extGslbClustersGeoTags=$other" \
        --set k8gb.reconcileRequeueSeconds=5 --set coredns.serviceType=LoadBalancer \
        --set extdns.enabled=false --set gatewayapi.enabled=true --wait --timeout 300s >/dev/null
done
for dc in "${DCS[@]}"; do
    wait_for "$dc: CoreDNS has an address" 120 bash -c "[[ -n \$(kubectl --context kind-${PFX}$dc -n k8gb get svc k8gb-coredns -o jsonpath='{.status.loadBalancer.ingress[0].ip}') ]]"
done
A=$(k dc-a -n k8gb get svc k8gb-coredns -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
B=$(k dc-b -n k8gb get svc k8gb-coredns -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
echo "CoreDNS: dc-a $A, dc-b $B"
write_zone "$A" "$B"
docker exec "$BIND" rndc reload >/dev/null 2>&1 || docker restart "$BIND" >/dev/null
echo "$A $B" >"$LAB/state/coredns-ips"
# k8gb resolved its peer's name server while the glue was still a placeholder and kept
# the answer (its logs said it queried 127.0.0.1:53): restart it now that the zone is right.
for dc in "${DCS[@]}"; do k "$dc" -n k8gb rollout restart deploy/k8gb >/dev/null; done
for dc in "${DCS[@]}"; do k "$dc" -n k8gb rollout status deploy/k8gb --timeout=120s >/dev/null; done

# The clients' recursive resolver: a second bind that follows the delegation to whichever
# CoreDNS answers and caches by TTL, as the resolver of a real client does. A client that
# asked the authoritative server directly would be given the delegation, not an address.
RESOLVER=${PFX}lab-resolver
mkdir -p "$ZONE_DIR/resolver"
cat >"$ZONE_DIR/resolver/named.conf" <<CFG
options { directory "/var/cache/bind"; recursion yes; listen-on { any; }; allow-query { any; }; allow-recursion { any; }; dnssec-validation no; };
zone "example.com" { type static-stub; server-addresses { $BIND_IP; }; };
CFG
docker rm -f "$RESOLVER" >/dev/null 2>&1 || true
docker run -d --name "$RESOLVER" --network "$NET" --ip "$RESOLVER_IP" -v "$ZONE_DIR/resolver:/etc/bind:ro" "$BIND_IMAGE" -g -c /etc/bind/named.conf >/dev/null
echo "k8gb is up. Next: hack/traffic-lab/k8gb/run.sh"
