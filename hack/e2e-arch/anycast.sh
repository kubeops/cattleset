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

# What the two anycast cases (design/09-anycast-bgp.md, case-anycast-metallb.sh and case-anycast-cilium.sh) have in
# common: how to read the router (a real FRRouting, which peers over eBGP with the node of each Member), the clients
# behind it, a probe per Member that sends to that Member's node past the router, and what the shared lifecycle
# (scenarios.sh) must also see in the router at each step. Source it from a case file; the case sets
#
#   ANYCAST_PROVIDER     MetalLB or Cilium, as CattleSet spells it in traffic.network.anycast.provider
#   ANYCAST_ANNOTATION   the Service annotation CattleSet renders for that provider (the address)
#   ANYCAST_OTHER        the other provider's annotation, which must not be there
#
# What each one asserts is what design 09 states: who announces the address (the router's own BGP table, per peer,
# with the AS path), that a closed site does not serve (no route from it, its session up and silent, and nothing
# answering when its node is asked directly), the move of the route on a planned switchover, on the loss of the
# serving Member and on failback, and that a Member that returns stays closed.

VIP=${VIP:-10.200.0.10}
export VIP
# E2E_BOOT_FENCE=1 runs the case with the prototype boot fence of design/09 (hack/e2e-arch/boot-fence.sh)
source "$E2E_DIR/boot-fence.sh"
# the ASN of each Member, as the platform team's objects and the router's configuration have it (20-<provider>.yaml)
asn_of() { if [[ $1 == dc-a ]]; then echo 64513; else echo 64514; fi; }
# the address of each Member's node on the lab network, set by anycast_init. The keys are only ever written as $dc: shfmt rewrites a
# literal [dc-a] in a subscript as the arithmetic [dc - a], which is another key
declare -A NODE_IP

# ---------------------------------------------------------------------------
# The clients: $CLIENTS containers behind the router (they reach the address only through it), each asking ten times a second,
# and the router's view of the address sampled every half second while they run (hack/traffic-lab/anycast/routes.sh).
# The request files are $OUT/NAME-client1.txt and so on, in loop.sh's format; the router's are $OUT/NAME-routes.txt.
REACH=all
clients_start() { # NAME
    local i
    LOOP_PIDS=()
    for i in $(seq 1 "$CLIENTS"); do
        docker exec -i "$CLIENT_PFX$i" bash -s "http://$VIP/cgi-bin/orders" "$LOAD_MAX" 0.1 <"$ROOT/hack/mesh-lab/loop.sh" >"$OUT/$1-client$i.txt" 2>/dev/null &
        LOOP_PIDS+=($!)
    done
    "$ROOT/hack/traffic-lab/anycast/routes.sh" "$LOAD_MAX" >"$OUT/$1-routes.txt" 2>/dev/null &
    LOOP_PIDS+=($!)
}
client_files() { ls "$OUT/$1"-client*.txt 2>/dev/null || true; }
# docker exec does not pass a closed pipe on to the process it started, so a loop whose exec was killed would run on (for
# LOAD_MAX seconds) and send requests through the following steps: they are ended by name inside each client. The pattern's
# first letter is bracketed so that pkill does not match its own command line.
clients_stop() {
    local i
    for i in $(seq 1 "$CLIENTS"); do docker exec "$CLIENT_PFX$i" pkill -f '[c]gi-bin/orders' >/dev/null 2>&1 || true; done
}

# ---------------------------------------------------------------------------
# Reading the router. Everything is asked of FRR itself, in JSON.
vty() { docker exec "$ROUTER" vtysh "$@" 2>/dev/null; }
dc_of_ip() { # the Member whose node has this address, else the address
    local dc
    for dc in dc-a dc-b; do
        if [[ ${NODE_IP[$dc]:-} == "$1" ]]; then
            echo "$dc"
            return
        fi
    done
    echo "$1"
}
# router_hears: the Members the router holds a valid BGP path for the address from, sorted, on one line
router_hears() {
    local ip
    for ip in $(vty -c "show bgp ipv4 unicast $VIP/32 json" | jq -r '[.paths[]? | select(.valid == true) | .peer.peerId] | .[]'); do dc_of_ip "$ip"; done | sort | paste -sd' ' -
}
# router_routes: the Members whose node the router's forwarding table sends the address to (what a packet would follow)
router_routes() {
    local ip
    for ip in $(vty -c "show ip route $VIP/32 json" | jq -r '[.[]?[]? | select(.protocol == "bgp") | .nexthops[]? | select(.active == true) | .ip] | unique | .[]'); do dc_of_ip "$ip"; done | sort | paste -sd' ' -
}
router_aspath_of() { vty -c "show bgp ipv4 unicast $VIP/32 json" | jq -r --arg ip "${NODE_IP[$1]}" '[.paths[]? | select(.peer.peerId == $ip) | .aspath.string][0] // ""'; }
router_session() { vty -c 'show bgp summary json' | jq -r --arg ip "${NODE_IP[$1]}" '.ipv4Unicast.peers[$ip].state // "absent"'; }
router_received() { vty -c 'show bgp summary json' | jq -r --arg ip "${NODE_IP[$1]}" '.ipv4Unicast.peers[$ip].pfxRcd // -1'; }
router_hears_is() { [[ $(router_hears) == "$*" ]]; }
router_routes_is() { [[ $(router_routes) == "$*" ]]; }
router_session_is() { [[ $(router_session "$1") == "$2" ]]; }
router_session_down() { [[ $(router_session "$1") != Established ]]; }
router_received_is() { [[ $(router_received "$1") == "$2" ]]; }

# site_from CONTAINER: the site that answers a request for the address sent from CONTAINER, "none" when nothing does
site_from() {
    local body
    body=$(docker exec "$1" curl -s -m 3 -w ' %{http_code}' "http://$VIP/cgi-bin/orders" 2>/dev/null) || true
    if [[ ${body##* } == 200 ]]; then sed -n 's/.*site=\([^ ]*\).*/\1/p' <<<"$body"; else echo none; fi
}
# the probe of a Member has a route for the address straight to that Member's node, so the router is not asked
direct_site() { site_from "${PFX}lab-probe-$1"; }
direct_serves() { [[ $(direct_site "$1") == "$(SITE_OF "$1")" ]]; }
direct_refuses() { [[ $(direct_site "$1") == none ]]; }
client_answered_by() { [[ $(site_from "$CLIENT_PFX$1") == "$(SITE_OF "$2")" ]]; }

# anycast_init: the nodes' addresses, the probes, and the router's own state before anything is judged
anycast_init() {
    local dc notes=()
    for dc in dc-a dc-b; do
        NODE_IP[$dc]=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "${PFX}$dc-control-plane")
        [[ -n ${NODE_IP[$dc]} ]] || die "the node of $dc has no address on the lab network $NET"
        docker rm -f "${PFX}lab-probe-$dc" >/dev/null 2>&1 || true
        # the image's entrypoint is the lab application's httpd and ignores its arguments, so the probe sleeps by entrypoint
        docker run -d --name "${PFX}lab-probe-$dc" --network "$NET" --cap-add NET_ADMIN --entrypoint sleep "$APP_IMAGE" infinity >/dev/null
        docker exec "${PFX}lab-probe-$dc" ip route add "$VIP/32" via "${NODE_IP[$dc]}"
    done
    assert "the router forwards packets (ip_forward is 1 in its network namespace)" \
        bash -c "[[ \$(docker exec $ROUTER cat /proc/sys/net/ipv4/ip_forward) == 1 ]]"
    for dc in dc-a dc-b; do notes+=("$dc's node ${NODE_IP[$dc]} (AS $(asn_of "$dc"))"); done
    note "${notes[0]}, ${notes[1]}, the router $ROUTER_IP (AS 64512), the address $VIP"
}

# router_shows OPEN CLOSED up|down: the router's view when OPEN serves and CLOSED does not. "up": CLOSED is a live Member
# whose speaker peers and has withdrawn the address. "down": CLOSED was lost, its session is gone.
router_shows() {
    local open=$1 closed=$2 closed_session=$3
    eventually "the router hears the address from $open only" "$T_BGP" router_hears_is "$open"
    eventually "the router forwards the address to $open's node ${NODE_IP[$open]} only" "$T_BGP" router_routes_is "$open"
    assert_eq "the AS path of the route (the AS of $open)" "$(router_aspath_of "$open")" "$(asn_of "$open")"
    eventually "$open's session with the router is Established" "$T_BGP" router_session_is "$open" Established
    assert_eq "routes the router has received from $open (the address, nothing else)" "$(router_received "$open")" 1
    if [[ $closed_session == up ]]; then
        eventually "$closed's session with the router is Established: the closed site still peers" "$T_BGP" router_session_is "$closed" Established
        eventually "the router has received no route from $closed: it has withdrawn the address, and announces nothing else" "$T_BGP" router_received_is "$closed" 0
    else
        eventually "$closed's session with the router is down: its node is gone" "$T_BGP" router_session_down "$closed"
    fi
}

# ---------------------------------------------------------------------------
# What the router must see around each step of the shared lifecycle (scenarios.sh calls these).
routes_sampled() { # FILE: a check whose input is absent must not look like a pass
    local n
    n=$(wc -l <"$1" 2>/dev/null || echo 0)
    ((n > 20)) || die "the router sampler wrote $n lines to $1: it did not run"
}
# the first sample at or after AFTER_MS whose next hops do (with) or do not (without) list IP
route_first_with() { awk -v ip="$2" -v a="$3" '$1 >= a { for (i = 2; i <= NF; i++) if ($i == ip) { print $1; exit } }' "$1"; }
route_first_without() { awk -v ip="$2" -v a="$3" '$1 >= a { has = 0; for (i = 2; i <= NF; i++) if ($i == ip) has = 1; if (!has) { print $1; exit } }' "$1"; }
route_seen_gone() { [[ -n $(route_first_without "$1" "$2" "$3") ]]; }
route_last_with() { awk -v ip="$2" -v a="$3" '$1 >= a { for (i = 2; i <= NF; i++) if ($i == ip) { last = $1; break } } END { print last }' "$1"; }
# route_both FILE IP1 IP2: samples in which the router had both nodes as next hops (the transition of a move)
route_both() { awk -v x="$2" -v y="$3" '{ hx = 0; hy = 0; for (i = 2; i <= NF; i++) { if ($i == x) hx = 1; if ($i == y) hy = 1 } if (hx && hy) n++ } END { print n + 0 }' "$1"; }

ap_after_move() { # TO FROM
    router_shows "$1" "$2" up
    eventually "$1's node answers a request for the address sent straight to it, as $(SITE_OF "$1")" "$T_GATE" direct_serves "$1"
    eventually "$2's node answers nothing when the address is asked of it directly: the closed site does not serve" "$T_GATE" direct_refuses "$2"
}

# ap_planned_extra NAME FROM TO TM CLOSED_AT: how fast the route followed the Service, read from the router's samples of the run
ap_planned_extra() {
    local f=$OUT/$1-routes.txt from=$2 to=$3 tm=$4 closed_at=$5 gone appeared both
    routes_sampled "$f"
    gone=$(route_first_without "$f" "${NODE_IP[$from]}" "$closed_at")
    [[ -n $gone ]] || die "the router was still sending the address to $from's node at the end of the run, which began $((closed_at - tm)) ms before $from's Service had no endpoint: $from's route was never withdrawn"
    ((gone - closed_at <= $(scaled "$T_BGP") * 1000)) || die "the router dropped $from's route $((gone - closed_at)) ms after $from's Service lost its last endpoint, bound ${T_BGP}s"
    ok "the router dropped $from's route $((gone - closed_at)) ms after $from's Service lost its last endpoint (bound ${T_BGP}s)"
    appeared=$(route_first_with "$f" "${NODE_IP[$to]}" "$tm")
    [[ -n $appeared ]] || die "the router never had a route to $to's node after the move began"
    ((appeared - tm <= $(scaled "$T_FIRST") * 1000)) || die "the router first had a route to $to's node $((appeared - tm)) ms after the move began, bound ${T_FIRST}s"
    ok "the router had $to's route $(((appeared - tm) / 1000))s after the move began (bound ${T_FIRST}s)"
    both=$(route_both "$f" "${NODE_IP[$from]}" "${NODE_IP[$to]}")
    note "samples (every half second) in which the router held both routes: $both"
}

ap_after_kill() { # TO FROM
    router_shows "$1" "$2" down
    eventually "$1's node answers a request for the address sent straight to it, as $(SITE_OF "$1")" "$T_GATE" direct_serves "$1"
}
# ap_kill_extra NAME FROM TO TK: the lost Member's route is gone from the router, whatever closed its session
ap_kill_extra() {
    local f=$OUT/$1-routes.txt from=$2 to=$3 tk=$4 gone
    routes_sampled "$f"
    gone=$(route_first_without "$f" "${NODE_IP[$from]}" "$tk")
    [[ -n $gone ]] || die "the router still sent the address to the lost Member $from to the end of the run"
    ((gone - tk <= $(scaled "$T_BGP") * 1000)) || die "the router dropped the lost Member $from's route $((gone - tk)) ms after its node had stopped, bound ${T_BGP}s"
    ok "the router had dropped the lost Member $from's route $((gone - tk)) ms after its node had stopped (bound ${T_BGP}s)"
}

# The Member that was lost was open when it went down, and its Service still selected the pods: when it starts again nothing
# may be sent to it while another site is open ("it does not take traffic back by itself", design/01, which 09 builds on).
# Requests run from before its node starts until it is settled as the standby. The checks are soft (a failure is recorded, the
# failback and the freeze after it still run, and the case fails at its end).
#
# What the first runs found, and what is left. Cilium announced the address from the returning Member for 12 to 14 s, and
# the Member answered 25 to 27 requests per affected client in that time, because its gate agent had to win the leader lease
# its dead predecessor still held (6 to 8 s) before it closed the Service. The agent now closes it at its first look, without
# the lease (gate.Sweeper), and the requests the returning Member answers are 0. The router's route is still held, for 9.5
# to 11.7 s: Cilium announces from the endpoints the API server persisted, which still say Ready, 13 to 16 s after the node
# starts; no pod of the Member, the gate agent included, runs before the CNI is ready (17 to 24 s); and the returned control
# plane's endpoint controller removes the endpoints of a closed Service only when it starts, 2 to 8 s after the close. So the
# route check below stays strict and this case stays red until the design closes that window (design/09, Limits); what the fix
# changed is what the clients are answered with.
ap_before_restore() { # TO FROM
    RESTORE_NAME=restore-$H_CS-$2
    RESTORE_T0=$(ms)
    LOAD_MAX=900 clients_start "$RESTORE_NAME"
}

# restore_timeline FROM: where the time went between the start of FROM's node and its Service being closed again, read after the
# fact from what the Member kept (start times and Ready conditions of the pods, the gate agents' own logs, the leader lease, the
# Service's managed fields, the router's samples), as milliseconds after RESTORE_T0, which is just before "docker start". What the
# API server stamps has a resolution of one second, what a log line carries has a millisecond. It is a note and not an assertion:
# it is the breakdown that "a returning Member announces the address before its gate has closed it" has to be read against.
iso_ms() { date -d "$1" +%s%3N 2>/dev/null || echo 0; }
since_t0() { if (($1 > 0)); then echo "+$(($1 - RESTORE_T0))ms"; else echo "n/a"; fi; }
restore_timeline() (
    set +e +o pipefail # every line is a best effort: a missing fact is reported as n/a, it never ends the case
    local from=$1 pods pod ns name started ready line ts t routes first lease acq
    note "restore timeline of $from, in ms after RESTORE_T0 (just before docker start; the API server's stamps are whole seconds)"
    note "  node container started                 $(since_t0 "$(iso_ms "$(docker inspect -f '{{.State.StartedAt}}' "${PFX}$from-control-plane")")")"
    # every pod of the three that matter, each container's start and the Ready condition
    pods=$(k "$from" get pods -A -o json | jq -r '.items[]
        | select((.metadata.namespace == "kube-system" and (.metadata.name | startswith("cilium")) and (.metadata.name | startswith("cilium-operator") | not))
                 or .metadata.namespace == "cattleset-system" or .metadata.namespace == "'"$H_NS"'")
        | [.metadata.namespace, .metadata.name, ([.status.containerStatuses[]?.state.running.startedAt] | max // ""),
           ([.status.conditions[]? | select(.type == "Ready") | .lastTransitionTime][0] // "")] | @tsv')
    while IFS=$'\t' read -r ns name started ready; do
        [[ -n $name ]] || continue
        note "  $(printf '%-52s' "$ns/$name") container started $(since_t0 "$(iso_ms "$started")"), Ready $(since_t0 "$(iso_ms "$ready")")"
    done <<<"$pods"
    # the gate agents: first line of the log of the current container, the lease, the first pass, the flip
    for pod in $(k "$from" -n cattleset-system get pods -l app.kubernetes.io/component=gate-agent -o name 2>/dev/null); do
        name=${pod#pod/}
        line=$(k "$from" -n cattleset-system logs "$pod" --timestamps 2>/dev/null || true)
        for ts in 'attempting to acquire leader lease' 'gate sweep closed' 'gate sweep done' 'successfully acquired lease' 'Starting workers' 'gate flip'; do
            t=$(grep -m1 -F "$ts" <<<"$line" | cut -d' ' -f1)
            [[ -n $t ]] && note "  gate agent $name: '$ts' at $(since_t0 "$(iso_ms "$t")")"
        done
        t=$(head -1 <<<"$line" | cut -d' ' -f1)
        [[ -n $t ]] && note "  gate agent $name: first log line at $(since_t0 "$(iso_ms "$t")")"
    done
    lease=$(k "$from" -n cattleset-system get lease -o json 2>/dev/null | jq -r '.items[] | select(.metadata.name | startswith("cattleset-gate-agent")) | [.spec.acquireTime // "", .spec.holderIdentity // ""] | @tsv' | head -1)
    acq=${lease%%$'\t'*}
    note "  gate agent leader lease acquired       $(since_t0 "$(iso_ms "$acq")") (holder ${lease#*$'\t'})"
    t=$(svc_json "$from" | jq -r '[.metadata.managedFields[]? | select(.manager == "cattleset-gate-agent") | .time] | max // ""')
    note "  Service last written by the gate agent $(since_t0 "$(iso_ms "$t")") (its heartbeat moves this, so it is a bound, not the close)"
    routes=$OUT/$RESTORE_NAME-routes.txt
    first=$(route_first_with "$routes" "${NODE_IP[$from]}" "$RESTORE_T0")
    t=$(route_last_with "$routes" "${NODE_IP[$from]}" "$RESTORE_T0")
    note "  router held a route to $from's node    from $(since_t0 "${first:-0}") to $(since_t0 "${t:-0}")"
)
ap_after_restore() { # TO FROM
    local to=$1 from=$2 files=()
    local f now late total okn routes first last lost
    loops_stop
    now=$(ms)
    routes=$OUT/$RESTORE_NAME-routes.txt
    routes_sampled "$routes"
    restore_timeline "$from"
    if [[ ${E2E_BOOT_FENCE:-} == 1 ]]; then
        eventually "$from's boot fence was lifted by its release agent in this boot" "$T_POD" fence_released_as "$from" "released by the agent"
        assert "$from is no longer fenced" fence_is "$from" open
        fence_timeline "$from" "$RESTORE_T0"
        assert "$to, which did not restart, was never fenced" fence_released_as "$to" adopted
    fi
    first=$(route_first_with "$routes" "${NODE_IP[$from]}" "$RESTORE_T0")
    if [[ -z $first ]]; then
        ok "the router held no route to $from's node while it came back and $to was the open site"
    else
        last=$(route_last_with "$routes" "${NODE_IP[$from]}" "$RESTORE_T0")
        lost=$(cat "$OUT/$RESTORE_NAME"-client*.txt | awk -v a="$RESTORE_T0" '$1 > a && $2 != 200 {n++} END {print n + 0}')
        soft_fail "the router held a route to $from's node from +$(((first - RESTORE_T0) / 1000))s to +$(((last - RESTORE_T0) / 1000))s after its node started, while $to was the open site and $from was not admitted: $from announced the address before its gate agent had closed its Service ($lost requests of the clients got no answer in the run)"
    fi
    mapfile -t files < <(client_files "$RESTORE_NAME")
    ((${#files[@]} == CLIENTS)) || die "$RESTORE_NAME: ${#files[@]} client files, want $CLIENTS: the request loops did not run"
    for f in "${files[@]}"; do
        total=$(loop_total "$f" "$RESTORE_T0" "$now")
        ((total >= CHECK_MIN_REQUESTS)) || die "$(basename "$f" .txt): only $total requests while $from came back (want $CHECK_MIN_REQUESTS): the loop stopped early"
        late=$(loop_count "$f" "$(SITE_OF "$from")" "$RESTORE_T0" "$now")
        soft_assert_eq "$(basename "$f" .txt): requests answered by $from while it came back and $to was the open site" "$late" 0
        okn=$(loop_count "$f" "$(SITE_OF "$to")" "$RESTORE_T0" "$now")
        soft_assert_ge "$(basename "$f" .txt): percent of $total requests answered by $to, the open site, while $from came back" $((okn * 100 / total)) "$REQ_OK_RATIO"
    done
    eventually "$from's session with the router is Established again" "$T_BGP_SESSION" router_session_is "$from" Established
    note "$from's session with the router was seen Established $(($(ms) - RESTORE_T0))ms after RESTORE_T0 (an upper bound: the checks above ran first)"
    holds "$from is back and closed: the router hears the address from $to only" 15 router_hears_is "$to"
    router_shows "$to" "$from" up
    eventually "$from's node answers nothing when the address is asked of it directly" "$T_GATE" direct_refuses "$from"
    eventually "$to's node answers as $(SITE_OF "$to")" "$T_GATE" direct_serves "$to"
}

# ---------------------------------------------------------------------------
# The Service CattleSet renders, in each Member, and what the provider did with it.
svc_policy_is() { [[ $(svc_json "$1" | jq -r '.spec.externalTrafficPolicy') == "$2" ]]; }
anycast_service_is() { # DC
    svc_json "$1" | jq -e --arg vip "$VIP" --arg k "$ANYCAST_ANNOTATION" --arg other "$ANYCAST_OTHER" \
        '.spec.type == "LoadBalancer" and .spec.externalTrafficPolicy == "Local" and .metadata.annotations[$k] == $vip
         and (.metadata.annotations | has($other) | not)' >/dev/null
}
lb_address_is() { [[ $(svc_json "$1" | jq -r '.status.loadBalancer.ingress[0].ip // ""') == "$VIP" ]]; }

# webhook_rejects DESC PATCH WANT: the validating webhook refuses a merge patch of the herd, for the reason design 09 gives
webhook_rejects() {
    local out
    if out=$(kh -n "$H_NS" patch cattleset "$H_CS" --type=merge --dry-run=server -p "$2" 2>&1); then die "the webhook accepted $1: it must reject it"; fi
    [[ $out == *"$3"* ]] || die "the webhook rejected $1 but not for the reason design 09 gives ('$3'): ${out:0:300}"
    ok "the webhook rejects $1"
}

# anycast_specific: what design 09 says about the address, before the lifecycle moves it
anycast_specific() {
    local dc
    for dc in dc-a dc-b; do
        eventually "$dc: the Service is a LoadBalancer for $VIP with externalTrafficPolicy Local (annotation $ANYCAST_ANNOTATION), and carries no $ANYCAST_OTHER" "$T_HUB" anycast_service_is "$dc"
        eventually "$dc: the Service holds $VIP, the shared address, closed site included" "$T_POD" lb_address_is "$dc"
    done
    eventually "dc-a's session with the router is Established" "$T_BGP_SESSION" router_session_is dc-a Established
    eventually "dc-b's session with the router is Established" "$T_BGP_SESSION" router_session_is dc-b Established
    router_shows dc-a dc-b up
    eventually "dc-a's node answers a request for the address sent straight to it, as $(SITE_OF dc-a)" "$T_GATE" direct_serves dc-a
    eventually "dc-b's node answers nothing when the address is asked of it directly: the closed site does not serve" "$T_GATE" direct_refuses dc-b
    eventually "a client behind the router (client 1) is answered by $(SITE_OF dc-a)" "$T_GATE" client_answered_by 1 dc-a
    eventually "a client behind the router (client 2) is answered by $(SITE_OF dc-a)" "$T_GATE" client_answered_by 2 dc-a
    webhook_rejects "a Service of type ClusterIP under Anycast" '{"spec":{"traffic":{"service":{"type":"ClusterIP"}}}}' "needs a LoadBalancer Service"
    webhook_rejects "the provider's own address annotation in traffic.service" '{"spec":{"traffic":{"service":{"annotations":{"metallb.io/loadBalancerIPs":"10.9.9.9"}}}}}' "the address comes from traffic.network.anycast"
}

# anycast_freeze OPEN CLOSED: the serving Member freezes. Its node is paused, so the network stays up, nothing answers and no BGP
# session is closed: only the router's hold timer can notice. design/09 measured the route gone 8 to 9 s after the freeze with the
# 9 s hold time of its manifests and about 80 s with the speakers' defaults, which is the difference this bound (T_BGP) tells
# apart. The Member is resumed as soon as the route is gone, so nothing moves and the lifecycle's state is unchanged.
anycast_freeze() {
    local open=$1 closed=$2 f=$OUT/freeze-routes.txt pid t0 gone
    phase "the serving Member $open freezes (docker pause, no BGP session is closed): the router drops its route on the hold timer"
    "$ROOT/hack/traffic-lab/anycast/routes.sh" 120 >"$f" 2>/dev/null &
    pid=$!
    sleep 4
    docker pause "${PFX}$open-control-plane" >/dev/null
    t0=$(ms)
    eventually "the router drops $open's route, which the hold time of the speaker's BGP objects (9 s) must do, not the default of 90 s" "$T_BGP" router_hears_is
    # the sampler reads the forwarding table twice a second and is stopped only once it has written the sample that shows the route gone
    eventually "the sampler of the router's forwarding table saw $open's route go" "$T_BGP" route_seen_gone "$f" "${NODE_IP[$open]}" "$t0"
    docker unpause "${PFX}$open-control-plane" >/dev/null
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
    routes_sampled "$f"
    gone=$(route_first_without "$f" "${NODE_IP[$open]}" "$t0")
    [[ -n $gone ]] || die "the sampler never saw $open's route go"
    ((gone - t0 <= $(scaled "$T_BGP") * 1000)) || die "$open's route was gone $((gone - t0)) ms after its node froze, bound ${T_BGP}s: the hold time of 9 s was not what dropped it"
    ok "$open's route was gone $((gone - t0)) ms after its node froze (bound ${T_BGP}s, the hold time is 9 s)"
    eventually "$open's session with the router is Established again" "$T_BGP_SESSION" router_session_is "$open" Established
    eventually "the router hears the address from $open again, and from $closed not" "$T_BGP" router_hears_is "$open"
    router_shows "$open" "$closed" up
    eventually "$open's node answers for the address again" "$T_GATE" direct_serves "$open"
    eventually "a client behind the router is answered by $open again" "$T_GATE" client_answered_by 1 "$open"
}
