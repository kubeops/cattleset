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

# The anycast scenarios (design/09-anycast-bgp.md): the shared address, advertised by the
# Members' BGP speaker to the FRR router, requested by two clients behind the router.
#
#   hack/traffic-lab/anycast/run.sh steady policy planned kill freeze

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../env.sh"
STACK=${STACK:-anycast}
source "$TL/lib.sh"
VIP=${VIP:-10.200.0.10}
URL=http://$VIP/cgi-bin/orders

clients_start() { # NAME SECONDS
    LOOP_PIDS=()
    for i in 1 2; do
        docker exec -i "cattleset-traffic-lab-client-$i" bash -s "$URL" "$2" 0.1 <"$ML/loop.sh" >"$OUT/$1-client$i.txt" 2>/dev/null &
        LOOP_PIDS+=($!)
    done
}
clients_report() {
    for f in "$OUT/$1"-client*.txt; do analyze "$f" "$(basename "$f" .txt)"; done
}

# paths: what the router has for the shared address, as next hop and AS path
paths() {
    docker exec cattleset-traffic-lab-router vtysh -c "show ip bgp $VIP/32" 2>&1 | grep -E "^\s+[0-9]|from|Last update|multipath|best" | sed 's/^/    /'
}

phase_paths() {
    log "what the router has for $VIP now"
    paths
}

# policy: the closed site's Service has no endpoint. With each externalTrafficPolicy, does
# the provider still advertise the address from it?
phase_policy() {
    for pol in Local Cluster; do
        log "externalTrafficPolicy $pol: dc-a open, dc-b closed (its Service has no endpoint)"
        kh -n orders patch cattleset orders-api --type=merge -p "{\"spec\":{\"traffic\":{\"service\":{\"externalTrafficPolicy\":\"$pol\"}}}}" >/dev/null
        sleep 25
        echo "  dc-a Service: eTP=$(k dc-a -n orders get svc orders-api -o jsonpath='{.spec.externalTrafficPolicy} lb={.status.loadBalancer.ingress[0].ip}') endpoints=$(k dc-a -n orders get endpointslice -l kubernetes.io/service-name=orders-api -o json | jq '[.items[].endpoints[]?]|length')"
        echo "  dc-b Service: eTP=$(k dc-b -n orders get svc orders-api -o jsonpath='{.spec.externalTrafficPolicy} lb={.status.loadBalancer.ingress[0].ip}') endpoints=$(k dc-b -n orders get endpointslice -l kubernetes.io/service-name=orders-api -o json | jq '[.items[].endpoints[]?]|length')"
        echo "  router paths for $VIP:"
        paths
        echo "  a request from a client: $(docker exec cattleset-traffic-lab-client-1 curl -s -m 3 -w ' [%{http_code}]' "$URL")"
    done
    kh -n orders patch cattleset orders-api --type=merge -p '{"spec":{"traffic":{"service":null}}}' >/dev/null
    sleep 15
}

phase_steady_paths() { phase_paths; }

run_phases "$@"
