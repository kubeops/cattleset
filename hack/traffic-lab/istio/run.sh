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

# The Istio scenarios (design/06-istio.md, traffic.network.type Istio): the DestinationRule
# CattleSet renders is the only one, in the herd namespace; callers are in-mesh clients in
# their own namespace and the ingress gateway of each Member.
#
#   hack/traffic-lab/istio/run.sh rule steady planned kill killnodr
#
# Needs base.sh, hack/mesh-lab/istio.sh, istio-ingress.sh, clients.sh (with env.sh sourced) and
# hack/mesh-lab/app.sh 06-istio.

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../env.sh"
STACK=istio
source "$TL/lib.sh"
ingress_ips

clients_start() { # NAME SECONDS
    # a stopped Member's own callers die with it: the kill runs load from dc-b only
    case $1 in kill*) export SRCS=dc-b ;; *) unset SRCS ;; esac
    loops "$1" "$2"
}
clients_report() { loops_report "$1"; }

# rule: what CattleSet rendered, and what the callers' proxies made of it
phase_rule() {
    log "the DestinationRule CattleSet renders, and the callers that use it"
    for dc in "${DCS[@]}"; do
        echo "$dc: $(k "$dc" -n orders get destinationrule.networking.istio.io -o custom-columns=NAME:.metadata.name,HOST:.spec.host --no-headers)"
        k "$dc" get destinationrule.networking.istio.io -A -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name --no-headers | sed 's/^/  every DestinationRule on the Member: /'
    done
    k dc-a -n orders get destinationrule.networking.istio.io orders-api -o yaml | sed -n '/^spec:/,$p'
    local pod
    pod=$(k dc-b -n client get pod -l app=client -o name | head -1)
    echo "the in-mesh client in dc-b (namespace client, no rule of its own):"
    istioctl --context "kind-${PFX}dc-b" proxy-config cluster "${pod#pod/}.client" --fqdn orders-api.orders.svc.cluster.local --port 80 -o json |
        jq -c '.[0].outlierDetection // "NO outlier detection"' | sed 's/^/  outbound cluster: /'
    pod=$(k dc-b -n istio-ingress get pod -l istio=ingress -o name | head -1)
    echo "the ingress gateway in dc-b (namespace istio-ingress, no rule of its own):"
    istioctl --context "kind-${PFX}dc-b" proxy-config cluster "${pod#pod/}.istio-ingress" --fqdn orders-api.orders.svc.cluster.local --port 80 -o json |
        jq -c '.[0].outlierDetection // "NO outlier detection"' | sed 's/^/  outbound cluster: /'
    echo "pod containers on dc-a: $(k dc-a -n orders get pod -l app=orders-api -o jsonpath='{.items[0].spec.initContainers[*].name} {.items[0].spec.containers[*].name}')"
}

phase_killnodr() {
    log "the same loss with the rule switched off in the CattleSet (outlierDetection.disabled)"
    kh -n orders patch cattleset orders-api --type=merge -p '{"spec":{"traffic":{"network":{"istio":{"outlierDetection":{"disabled":true}}}}}}' >/dev/null
    wait_for "the rule is gone from dc-b" 60 bash -c "! kubectl --context kind-${PFX}dc-b -n orders get destinationrule.networking.istio.io orders-api"
    sleep 10
    kill_run killnodr
    kill_restore killnodr
    kh -n orders patch cattleset orders-api --type=merge -p '{"spec":{"traffic":{"network":{"istio":null}}}}' >/dev/null
    wait_for "the rule is back in dc-b" 60 k dc-b -n orders get destinationrule.networking.istio.io orders-api
}

run_phases "$@"
