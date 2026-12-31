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

# PROTOTYPE (design/09-anycast-bgp.md, "Boot fence"). The release agent: asks the host unit
# to lift this node's BGP fence once the site's gate state is confirmed for this boot. It
# only reads the API, and the only thing it can write is the request file.
#
# The fence is released when, for SETTLE seconds in a row, every herd Service of type
# LoadBalancer that the gate agent manages
#   1. has had its heartbeat annotation CHANGE since this process first saw it: a gate agent
#      wrote it after this boot. Nothing persisted in etcd can change by itself, and no clock
#      is compared;
#   2. and, when it is closed, has no ready or serving endpoint left in its EndpointSlices
#      (the returned control plane removes them only after it has won its own leader lease);
#   3. and, with CILIUM_SOCKET, a closed address is not in Cilium's local BGP RIB, which is
#      what Cilium would send the moment the session is allowed.
# Anything that cannot be read restarts the count: the node stays unadvertised.

set -uo pipefail

FENCE=${FENCE:-/fence}
SETTLE=${SETTLE:-3}
CILIUM_SOCKET=${CILIUM_SOCKET:-}
PREFIX=apps.k8s.appscode.com

log() { echo "$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ) $*"; }

declare -A first_beat
last_why=

# say WHY: log why the node is still fenced, only when the reason changes
say() {
    [[ $1 == "$last_why" ]] || log "still fenced: $1"
    last_why=$1
}

# rib: the prefixes of Cilium's local BGP RIB, one per line
rib() {
    local family out
    for family in ipv4 ipv6; do
        out=$(curl -sf -m 3 --unix-socket "$CILIUM_SOCKET" \
            "http://localhost/v1/bgp/routes?table_type=loc-rib&afi=$family&safi=unicast") || return 1
        jq -r '.[]?.prefix' <<<"$out" || return 1
    done
}

# confirmed: 0 when every condition above holds now
confirmed() {
    local services ns name key beat closed vips slices live prefixes vip
    services=$(kubectl get services -A -l "$PREFIX/cattleset-name" -o json) || {
        say "cannot list the herd Services"
        return 1
    }
    services=$(jq -r --arg p "$PREFIX" '.items[]
        | select(.spec.type == "LoadBalancer")
        | select(((.spec.selector // {}) | has($p + "/admitted")) or ((.metadata.annotations // {}) | has($p + "/gate")))
        | [.metadata.namespace, .metadata.name,
           (.metadata.annotations[$p + "/admission-observed-at"] // "-"),
           ((.spec.selector // {}) | has($p + "/admitted")),
           ([.status.loadBalancer.ingress[]?.ip] | join(",") | if . == "" then "-" else . end)]
        | @tsv' <<<"$services") || {
        say "cannot parse the herd Services"
        return 1
    }

    local pending=()
    while IFS=$'\t' read -r ns name beat closed vips; do
        [[ -n $name ]] || continue
        # the first look only records: it may be what was persisted before the outage
        key=$ns/$name
        if [[ -z ${first_beat[$key]:-} ]]; then first_beat[$key]=$beat; fi
        if [[ $beat == - || $beat == "${first_beat[$key]}" ]]; then
            pending+=("$ns/$name: no gate agent has written it since this boot")
            continue
        fi
        [[ $closed == true ]] || continue
        slices=$(kubectl -n "$ns" get endpointslices -l "kubernetes.io/service-name=$name" -o json) ||
            {
                pending+=("$ns/$name: cannot list its EndpointSlices")
                continue
            }
        live=$(jq '[.items[].endpoints[]? | select(.conditions.ready != false or .conditions.serving == true)] | length' <<<"$slices") ||
            {
                pending+=("$ns/$name: cannot parse its EndpointSlices")
                continue
            }
        if [[ $live != 0 ]]; then
            pending+=("$ns/$name: closed, but its EndpointSlices still hold $live endpoint(s)")
            continue
        fi
        if [[ -n $CILIUM_SOCKET && $vips != - ]]; then
            prefixes=$(rib) || {
                pending+=("$ns/$name: cannot read Cilium's BGP RIB")
                continue
            }
            for vip in ${vips//,/ }; do
                if grep -qE "^${vip//./\\.}/(32|128)$" <<<"$prefixes"; then
                    pending+=("$ns/$name: closed, but Cilium still has $vip to advertise")
                fi
            done
        fi
    done <<<"$services"

    if ((${#pending[@]} > 0)); then
        say "$(printf '%s; ' "${pending[@]}")"
        return 1
    fi
    # with no herd Service at all there is nothing CattleSet gates, and Cilium only has to answer
    if [[ -n $CILIUM_SOCKET ]]; then
        rib >/dev/null || {
            say "cannot read Cilium's BGP RIB"
            return 1
        }
    fi
}

main() {
    local token since=
    if [[ -e $FENCE/released ]]; then
        log "this boot's fence is already lifted: $(cat "$FENCE/released")"
        exec sleep infinity
    fi
    token=$(cat "$FENCE/boot-token") || {
        log "no boot token: the host unit is not armed"
        sleep 5
        exit 1
    }
    log "waiting to release the fence of this boot"
    while [[ ! -e $FENCE/released ]]; do
        if confirmed; then
            since=${since:-$SECONDS}
            if ((SECONDS - since >= SETTLE)); then
                printf '%s' "$token" >"$FENCE/request/release"
                log "release requested: the gate state of this boot is confirmed and has held for ${SETTLE}s"
                sleep 2
            fi
        else
            since=
        fi
        sleep 0.5
    done
    log "the fence is lifted"
    exec sleep infinity
}

main
