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

# PROTOTYPE: what the boot fence (deploy/boot-fence) must not break, on the lab a run of
#
#   E2E_BOOT_FENCE=1 KEEP=1 hack/e2e-arch.sh anycast-cilium
#
# left up (dc-a serving). Then:  hack/e2e-arch/boot-fence-recovery.sh [SCENARIO...]
#
#   sole     every Member loses power, only the serving one (dc-a) comes back   (ROUNDS times)
#   nofence  the same without the fence, for the cost of it                       (ROUNDS times)
#   both     every Member loses power, both come back
#   broken   the release agent is gone: the node stays unadvertised, break-glass lifts it
#   restart  restarts of the gate agent, the release agent, the units and kubelet never re-fence
#   graceful BGP graceful restart on: what the router keeps of a Member that stopped

set -euo pipefail
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
export CASE=boot-fence-recovery E2E_BOOT_FENCE=1
source "$HERE/lib.sh"
source "$E2E_DIR/platform.sh"
# read by anycast.sh
# shellcheck disable=SC2034
ANYCAST_PROVIDER=Cilium ANYCAST_ANNOTATION=lbipam.cilium.io/ips ANYCAST_OTHER=metallb.io/loadBalancerIPs
source "$E2E_DIR/anycast.sh"
choose_layout
lab_is_up || die "no lab is up: run the case with KEEP=1 first"
use_herd orders orders-api
for dc in dc-a dc-b; do
    NODE_IP[$dc]=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "$(fence_node "$dc")")
done
ROUNDS=${ROUNDS:-3}
LOAD_MAX=${LOAD_MAX:-900} # a ceiling; every scenario stops its own loops

power_off() { docker kill "$(fence_node dc-a)" "$(fence_node dc-b)" >/dev/null; }
# always dc-a first: docker hands out the lowest free address, and a kind node cannot change its own
power_on() {
    local dc
    for dc in "$@"; do docker start "$(fence_node "$dc")" >/dev/null; done
}
same_addresses() {
    local dc
    for dc in "$@"; do
        [[ $(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "$(fence_node "$dc")") == "${NODE_IP[$dc]}" ]] ||
            die "$dc's node came back with another address: the lab is broken"
    done
}
serving_a() { router_hears_is dc-a && client_answered_by 1 dc-a; }

# recover NAME SITE...: power off both, start SITE..., and report when dc-a serves again
recover() {
    local name=$1 t0 f first route lost_after served a=dc-a b=dc-b
    shift
    eventually "$name: dc-a serves before the power loss" "$T_HUB" serving_a
    power_off
    eventually "$name: the router has no route with both Members off" "$T_BGP" router_hears_is
    sleep 15
    clients_start "$name"
    sleep 2
    t0=$(ms)
    power_on "$@"
    same_addresses "$@"
    eventually "$name: a client is answered by dc-a again" "$T_BGP_SESSION" client_answered_by 1 dc-a
    sleep 30
    loops_stop
    f=$OUT/$name-routes.txt
    route=$(route_first_with "$f" "${NODE_IP[$a]}" "$t0")
    [[ -n $route ]] || die "$name: the sampler never saw dc-a's route"
    note "$name: node start to route at the router: $((route - t0)) ms"
    for f in $(client_files "$name"); do
        first=$(loop_first "$f" "$(SITE_OF dc-a)" "$t0")
        [[ -n $first ]] || die "$name: $(basename "$f") was never answered again"
        lost_after=$(awk -v a="$first" '$1 > a && $2 != 200 {n++} END {print n + 0}' "$f")
        served=$(loop_total "$f" "$first")
        note "$name: $(basename "$f" .txt): first answer $((first - t0)) ms after node start; $lost_after of $served later requests unanswered"
    done
    if [[ " $* " == *" dc-b "* ]]; then
        sleep 30
        eventually "$name: dc-b peers with the router again, fence lifted" "$T_BGP_SESSION" router_session_is dc-b Established
    fi
    [[ -z $(route_first_with "$OUT/$name-routes.txt" "${NODE_IP[$b]}" "$t0") ]] || die "$name: the router held a route to dc-b, which is not admitted"
    ok "$name: the router never held a route to dc-b"
}

sc_sole() {
    local i
    for i in $(seq 1 "$ROUNDS"); do
        phase "sole-site recovery with the fence, round $i"
        recover "sole-$i" dc-a
        assert "dc-a's fence was armed in this boot and lifted by the release agent" fence_released_as dc-a "released by the agent"
        note "dc-a: $(fence_released_line dc-a); packets dropped before the lift are counted by nftables and go with the table"
        k dc-a -n cattleset-system logs ds/cattleset-boot-fence | sed 's/^/  agent: /'
        power_on dc-b
        same_addresses dc-b
        eventually "dc-b is back and peers" "$T_BGP_SESSION" router_session_is dc-b Established
    done
}

units() { docker exec "$(fence_node "$1")" systemctl "$2" -q cattleset-boot-fence cattleset-boot-fence-release; }
sc_nofence() {
    local i
    units dc-a disable
    units dc-b disable
    for i in $(seq 1 "$ROUNDS"); do
        phase "sole-site recovery WITHOUT the fence, round $i"
        recover "nofence-$i" dc-a
        power_on dc-b
        same_addresses dc-b
        eventually "dc-b is back and peers" "$T_BGP_SESSION" router_session_is dc-b Established
    done
    units dc-a enable
    units dc-b enable
    for i in dc-a dc-b; do
        docker exec "$(fence_node "$i")" sh -c 'cattleset-boot-fence adopt; systemctl start cattleset-boot-fence cattleset-boot-fence-release' >/dev/null
    done
}

sc_both() {
    phase "both Members lose power and both come back"
    recover both dc-a dc-b
    for dc in dc-a dc-b; do
        eventually "$dc: fence lifted by the release agent" "$T_POD" fence_released_as "$dc" "released by the agent"
    done
    eventually "the router hears dc-a only" "$T_BGP" router_hears_is dc-a
}

sc_broken() {
    phase "the release agent is broken: fail closed, then break-glass"
    eventually "dc-a serves" "$T_HUB" serving_a
    # an image that does not exist is what a botched upgrade looks like
    k dc-a -n cattleset-system set image ds/cattleset-boot-fence release=cattleset-boot-fence:missing >/dev/null
    sleep 10
    assert "a broken release agent does not fence a running node" fence_is dc-a open
    docker kill "$(fence_node dc-a)" >/dev/null
    eventually "the router drops dc-a's route" "$T_BGP" router_hears_is
    docker start "$(fence_node dc-a)" >/dev/null
    same_addresses dc-a
    eventually "dc-a's pods are back" "$T_POD" available_ge dc-a 2
    holds "dc-a stays unadvertised with no release agent, although its gate would open it" 120 router_hears_is
    assert "dc-a is fenced" fence_is dc-a fenced
    note "packets the fence dropped so far: $(fence_dropped dc-a)"
    (($(fence_dropped dc-a) > 0)) || die "the fence dropped nothing: it is not what holds the route back"
    local t0
    t0=$(ms)
    docker exec "$(fence_node dc-a)" cattleset-boot-fence lift
    eventually "after break-glass dc-a serves again" "$T_BGP_SESSION" serving_a
    note "break-glass to serving: $(($(ms) - t0)) ms"
    k dc-a -n cattleset-system set image ds/cattleset-boot-fence release="$FENCE_IMAGE" >/dev/null
    eventually "the release agent is restored" "$T_POD" k dc-a -n cattleset-system rollout status ds/cattleset-boot-fence --timeout=5s
}

sc_restart() {
    phase "restarts that must not fence a serving node"
    local released t0 f bad a=dc-a
    eventually "dc-a serves" "$T_HUB" serving_a
    released=$(fence_released_line dc-a)
    clients_start restarts
    sleep 5
    t0=$(ms)
    k dc-a -n cattleset-system rollout restart deploy/cattleset-gate-agent ds/cattleset-boot-fence >/dev/null
    eventually "the gate agent has rolled out" "$T_POD" k dc-a -n cattleset-system rollout status deploy/cattleset-gate-agent --timeout=5s
    eventually "the release agent has rolled out" "$T_POD" k dc-a -n cattleset-system rollout status ds/cattleset-boot-fence --timeout=5s
    docker exec "$(fence_node dc-a)" sh -c 'systemctl daemon-reload && systemctl restart cattleset-boot-fence cattleset-boot-fence-release kubelet'
    sleep 30
    loops_stop
    assert "dc-a is not fenced" fence_is dc-a open
    assert_eq "dc-a's fence record is the one of this boot" "$(fence_released_line dc-a)" "$released"
    for f in $(client_files restarts); do
        bad=$(awk -v a="$t0" '$1 > a && $2 != 200 {n++} END {print n + 0}' "$f")
        assert_eq "$(basename "$f" .txt): unanswered of $(loop_total "$f" "$t0") requests across the restarts" "$bad" 0
    done
    [[ -z $(route_first_without "$OUT/restarts-routes.txt" "${NODE_IP[$a]}" "$t0") ]] || die "the router lost dc-a's route during the restarts"
    ok "the router held dc-a's route in every sample"
}

sc_graceful() {
    phase "BGP graceful restart on the Cilium peer: does the router keep the route of a Member that stopped"
    local dc t0 n
    for dc in dc-a dc-b; do
        k "$dc" patch ciliumbgppeerconfig router --type=merge -p '{"spec":{"gracefulRestart":{"enabled":true,"restartTimeSeconds":120}}}' >/dev/null
    done
    sleep 15
    eventually "dc-a serves" "$T_HUB" serving_a
    for n in stop kill; do
        docker "$n" "$(fence_node dc-a)" >/dev/null
        t0=$(ms)
        sleep 45
        note "docker $n, 45 s later: the router hears the address from '$(router_hears)' and forwards to '$(router_routes)'"
        docker start "$(fence_node dc-a)" >/dev/null
        same_addresses dc-a
        eventually "dc-a serves again" "$T_BGP_SESSION" serving_a
        sleep 20
    done
    for dc in dc-a dc-b; do
        k "$dc" patch ciliumbgppeerconfig router --type=json -p '[{"op":"remove","path":"/spec/gracefulRestart"}]' >/dev/null
    done
}

scenarios=("$@")
((${#scenarios[@]} > 0)) || scenarios=(sole nofence both broken restart graceful)
for s in "${scenarios[@]}"; do "sc_$s"; done
phase_end
printf '\nPASSED boot-fence-recovery (%s): %s assertions\n' "${scenarios[*]}" "$PASS"
