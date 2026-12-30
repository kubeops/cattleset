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

# The scenarios every active-passive case runs, in the order of design/01-hot-standby.md: steady
# state, a planned switchover and its failback, the loss of a whole Member, and the failback after it.
# They mirror pkg/controller/cattleset/design_scenarios_test.go step for step, with real OCM, the real
# gate agents on real Services, and real request loops instead of a fake world. Source it after
# platform.sh. A case sets what its architecture changes:
#
#   AP_ACTIVE AP_STANDBY            replicas rendered for the open site and for the closed one
#   AP_HPA=1 AP_FLOOR_ACTIVE AP_FLOOR_STANDBY   the HorizontalPodAutoscaler floors, -1 for none
#   AP_COLD=1                       the standby has no pods: a handoff to it waits for pods
#   CASE_GSLB=1                     the herd renders a k8gb Gslb whose primaryGeoTag follows the holder
#   REACH=local|all                 whether a client can reach the open site from either Member
#                                   (a Service of the Member only, or a mesh, a slice, DNS)
#   clients_start NAME, client_files NAME, client_rule FILE ACTIVE: the clients (defaults below)
#   clients_stop (optional)         ends loops that killing the process which started them does not end (loops_stop calls it)
#
# A case can look at what its own layer shows by defining any of these hooks (none is required):
#   ap_after_move TO FROM                       a planned move is settled, TO is open and FROM is closed
#   ap_planned_extra NAME FROM TO TM CLOSED_AT  the run is judged; TM is when the move began and CLOSED_AT when FROM's Service
#                                               had no endpoint left (epoch ms); NAME names the run's files under $OUT
#   ap_after_kill TO FROM                       FROM was lost and TO serves
#   ap_kill_extra NAME FROM TO TK               the run is judged; TK is when FROM's node had stopped (epoch ms)
#   ap_before_restore TO FROM / ap_after_restore TO FROM   around the start of the Member that was lost

AP_HPA=${AP_HPA:-0}
AP_FLOOR_ACTIVE=${AP_FLOOR_ACTIVE:--1}
AP_FLOOR_STANDBY=${AP_FLOOR_STANDBY:--1}
AP_COLD=${AP_COLD:-0}
CASE_GSLB=${CASE_GSLB:-0}
REACH=${REACH:-local}
LOAD_MAX=${LOAD_MAX:-400} # a ceiling on a run; every scenario stops its loops itself when it has what it needs

other_dc() { if [[ $1 == dc-a ]]; then echo dc-b; else echo dc-a; fi; }
col_of() { if [[ $1 == dc-a ]]; then echo 2; else echo 3; fi; }

# --- the clients: one request loop per Member against the herd's Service in that Member.
clients_start() { MESH_ONLY=${MESH_ONLY-1} loops "$1" "$LOAD_MAX" 0.1; }
client_files() { ls "$OUT/$1"-mesh-*.txt "$OUT/$1"-ing-*.txt 2>/dev/null || true; }
CHECK_PHASE=steady
# The fewest requests a client must have made in the settled window for its percentage to mean anything (a window of
# about 12 s of a loop that asks ten times a second). A case whose clients are slow by design lowers it, and says why.
CHECK_MIN_REQUESTS=${CHECK_MIN_REQUESTS:-20}
# Seconds added to the bound on the first answer from the new site, for a case whose clients find the open site through
# something slower than a Service (a GSLB name, which follows after the TTL, a resolver's cache and k8gb's requeue).
CHECK_FIRST_EXTRA=${CHECK_FIRST_EXTRA:-0}
# client_rule FILE ACTIVE: "serve" when this client can reach the open site, "deny" when the most it can
# be shown is that the closed site did not answer it, "skip" when it is not judged at all (a client whose
# name resolution is a third party's, in the window where that third party is converging: CHECK_PHASE=move).
client_rule() {
    local src=${1##*-dc-}
    src=dc-${src%.txt}
    if [[ $REACH == all || $src == "$2" ]]; then echo serve; else echo deny; fi
}

# check_files NAME CLOSED ACTIVE CLOSED_AT FROM TO: judge every client of a run.
#   - nothing was answered by CLOSED more than T_PROPAGATE after it closed (CLOSED_AT, epoch ms; 0 for always);
#   - every client that can reach ACTIVE had at least REQ_OK_RATIO percent of its requests in (FROM, TO]
#     answered by ACTIVE.
# A window with too few requests fails: a check whose input is absent must not look like a pass.
check_files() {
    local name=$1 closed=$2 active=$3 closed_at=${4:-0} from=$5 to=$6 f files rule late total okn pct
    mapfile -t files < <(client_files "$name")
    ((${#files[@]} > 0)) || die "no client output for the run $name: the request loops did not run"
    for f in "${files[@]}"; do
        rule=$(client_rule "$f" "$active")
        if [[ $rule == skip ]]; then
            note "$(basename "$f" .txt): not judged while its name resolution converges"
            continue
        fi
        late=$(loop_count "$f" "$(SITE_OF "$closed")" $((closed_at + T_PROPAGATE * 1000)))
        assert_eq "$(basename "$f" .txt): answers from the closed site $closed more than ${T_PROPAGATE}s after it closed" "$late" 0
        if [[ $rule == serve ]]; then
            total=$(loop_total "$f" "$from" "$to")
            ((total >= CHECK_MIN_REQUESTS)) || die "$(basename "$f" .txt): only $total requests in the window being judged (want $CHECK_MIN_REQUESTS): the loop stopped early"
            okn=$(loop_count "$f" "$(SITE_OF "$active")" "$from" "$to")
            pct=$((okn * 100 / total))
            ((pct >= REQ_OK_RATIO)) || die "$(basename "$f" .txt): $okn of $total requests ($pct%) were answered by $active in the settled window, want at least $REQ_OK_RATIO%"
            ok "$(basename "$f" .txt): $okn of $total requests ($pct%) answered by $active in the settled window"
        fi
    done
}

# check_first NAME ACTIVE SINCE_MS [EXTRA_SECONDS]: every client that can reach ACTIVE was answered by it within
# T_FIRST (and EXTRA_SECONDS: the time a stopped Member is noticed and the played detector waits) of SINCE_MS.
# A cold standby (AP_COLD, design 03) adds T_POD: the handoff is withheld until the target has its minReady pods
# Available, so the first answer cannot come sooner than a full start (94 s on the first pilot-light failback that
# measured it, against the 90 s that a site with its pods already running needs).
check_first() {
    local name=$1 active=$2 since=$3 extra=${4:-0} f first bound
    if ((AP_COLD == 1)); then extra=$((extra + $(scaled "$T_POD"))); fi
    for f in $(client_files "$name"); do
        [[ $(CHECK_PHASE=move client_rule "$f" "$active") == serve ]] || continue
        first=$(loop_first "$f" "$(SITE_OF "$active")" "$since")
        [[ -n $first ]] || die "$(basename "$f" .txt): never answered by $active after the move began"
        bound=$(($(scaled "$T_FIRST") + extra + CHECK_FIRST_EXTRA))
        ((first - since <= bound * 1000)) || die "$(basename "$f" .txt): first answered by $active $(((first - since) / 1000))s after the move began, bound ${bound}s"
        ok "$(basename "$f" .txt): first answered by $active $(((first - since) / 1000))s after the move began (bound ${bound}s)"
    done
}

# live_hpa_floor_is DC N: the HorizontalPodAutoscaler the work agent applied in the Member, -1 for none
live_hpa_floor_is() {
    local got
    got=$(k "$1" --request-timeout=10s -n "$H_NS" get hpa -o json | jq '[.items[] | select(.spec.scaleTargetRef.name == "'"$H_CS"'") | .spec.minReplicas][0] // -1')
    [[ $got == "$2" ]]
}
gate_open_ready() { svc_admitted "$1" && (($(ready_eps "$1") >= H_MINREADY)); }
gate_closed_empty() { svc_closed "$1" && [[ $(ready_eps "$1") == 0 ]]; }
# the gate agent labels the herd's pods apps.k8s.appscode.com/serving=true|false, which an application reads through
# the downward API to close long-lived connections: true on an open site, false (or absent) on a closed one
serving_pods() { k "$1" --request-timeout=10s -n "$H_NS" get pod -l "app=$H_CS,apps.k8s.appscode.com/serving=true" -o name 2>/dev/null | wc -l; }
labels_open() { (($(serving_pods "$1") >= H_MINREADY)); }
labels_closed() { [[ $(serving_pods "$1") == 0 ]]; }
member_ready_on() { member | jq -e --arg dc "$1" '.dc == $dc and .ready == true' >/dev/null; }

# --- what the hub and the Members must show for a herd that is active in ACTIVE.
want_replicas() { if [[ $1 == "$2" ]]; then echo "$AP_ACTIVE"; else echo "$AP_STANDBY"; fi; } # DC ACTIVE
want_floor() { if [[ $1 == "$2" ]]; then echo "$AP_FLOOR_ACTIVE"; else echo "$AP_FLOOR_STANDBY"; fi; }

# gslb_is DC ACTIVE: the Gslb in the Member is a failover Gslb that names ACTIVE as the primary and points at the
# HTTPRoute, with no Ingress of its own (an embedded ingress makes k8gb create one).
# A real k8gb adds an empty spec.ingress to the object it reconciles (and the work agent's next update removes it again), so
# "embeds no ingress" is an empty ingress, not an absent one; that k8gb really created no Ingress is no_ingress in case 08.
gslb_is() {
    local json
    json=$(k "$1" --request-timeout=10s -n "$H_NS" get gslbs.k8gb.io "$H_SVC" -o json 2>&1) || {
        echo "$json"
        return 1
    }
    jq -e --arg dc "$2" --arg svc "$H_SVC" '.spec.strategy.type == "failover" and .spec.strategy.primaryGeoTag == $dc
            and .spec.resourceRef.kind == "HTTPRoute" and .spec.resourceRef.name == $svc and ((.spec.ingress // {}) == {})' <<<"$json" >/dev/null || {
        jq -c '.spec' <<<"$json"
        return 1
    }
}
httproute_is() {
    k "$1" --request-timeout=10s -n "$H_NS" get httproute.gateway.networking.k8s.io "$H_SVC" -o json |
        jq -e --arg svc "$H_SVC" '.spec.rules[0].backendRefs[0].name == $svc' >/dev/null
}

# expect_state ACTIVE [DEAD_DC]: the herd settled with ACTIVE serving. A dead Member is judged from the hub only.
expect_state() {
    local active=$1 dead=${2:-} dc w f
    for dc in dc-a dc-b; do
        w=$(want_replicas "$dc" "$active")
        eventually "$H_CS is rendered with $w replicas for $dc" "$T_HUB" rendered_is "$dc" "$w"
        if ((AP_HPA == 1)); then
            f=$(want_floor "$dc" "$active")
            eventually "the HPA floor rendered for $dc is $f (-1 is none)" "$T_HUB" hpa_floor_is "$dc" "$f"
        fi
    done
    eventually "status.servingDCs is [$active]" "$T_FEEDBACK" serving_is "$active"
    eventually "the herd reports itself ready on $active in its FailoverGroup $H_APP" "$T_FEEDBACK" member_ready_on "$active"
    assert_eq "the application's FailoverGroup phase" "$(phase_of_app_group)" Steady
    for dc in dc-a dc-b; do
        [[ $dc == "$dead" ]] && continue
        if [[ $dc == "$active" ]]; then
            eventually "$dc: the gate is open and the Service has at least $H_MINREADY ready endpoints" "$T_POD" gate_open_ready "$dc"
        else
            eventually "$dc: the gate is closed and the Service has no endpoint" "$T_GATE" gate_closed_empty "$dc"
        fi
        if [[ $dc == "$active" ]]; then
            eventually "$dc: the pods are labeled serving=true" "$T_GATE" labels_open "$dc"
        else
            eventually "$dc: no pod is labeled serving=true" "$T_GATE" labels_closed "$dc"
        fi
        if ((AP_HPA == 0)); then
            w=$(want_replicas "$dc" "$active")
            eventually "$dc: the Deployment runs $w replicas" "$T_POD" live_is "$dc" "$w"
        else
            # what a site runs is its autoscaler's once it has one, and the autoscaler of a cluster with no
            # metrics only ever raises a count to its floor: a floor is asserted, a scale-down is not
            f=$(want_floor "$dc" "$active")
            eventually "$dc: the HorizontalPodAutoscaler of the site has the floor $f (-1 is none)" "$T_HUB" live_hpa_floor_is "$dc" "$f"
            ((f < 0)) || eventually "$dc: at least the floor, $f pods, are Available" "$T_POD" available_ge "$dc" "$f"
        fi
    done
    if [[ $CASE_GSLB == 1 ]]; then
        for dc in dc-a dc-b; do
            [[ $dc == "$dead" ]] && continue
            eventually "$dc: the Gslb is failover with primaryGeoTag $active and points at the HTTPRoute" "$T_HUB" gslb_is "$dc" "$active"
            assert "$dc: the HTTPRoute backend is the Service" httproute_is "$dc"
        done
    fi
}

# ---------------------------------------------------------------------------
# ap_steady [ACTIVE]: the herd serves from ACTIVE (default dc-a) and the other Member is closed.
ap_steady() {
    local active=${1:-dc-a} closed t0 b0 name
    closed=$(other_dc "$active")
    name=steady-$H_CS
    phase "steady state: $H_CS serves from $active, $closed is closed"
    eventually "the CattleSet derived the mode ActivePassive" "$T_HUB" derived_mode_is ActivePassive
    expect_state "$active"
    b0=$(app_requests "$closed")
    clients_start "$name"
    t0=$(ms)
    sleep 25
    loops_stop
    check_files "$name" "$closed" "$active" 0 $((t0 + 5000)) "$(ms)"
    assert_eq "application requests answered by $closed's pods during the run (the closed site)" "$(($(app_requests "$closed") - b0))" 0
}

# revoked_events DC: how many times the gate agent of DC has recorded that it closed the herd's Service (events aggregate, so the counts are summed)
revoked_events() {
    k "$1" --request-timeout=15s -n "$H_NS" get events --field-selector "reason=SiteRevoked,involvedObject.name=$H_SVC" -o json 2>/dev/null |
        jq '[.items[] | .count // 1] | add // 0'
}

gate_lease_holder() { k "$1" --request-timeout=10s -n cattleset-system get lease cattleset-gate-agent.k8s.appscode.com -o jsonpath='{.spec.holderIdentity}'; }
gate_lease_moved() { [[ -n $(gate_lease_holder "$1") && $(gate_lease_holder "$1") != "$2" ]]; }
# a rolled-out agent that stopped gracefully released its lease, so right after a rollout nobody may hold it for a moment
gate_lease_held() { [[ -n $(gate_lease_holder "$1") ]]; }

# ap_agent_restart ACTIVE: a routine restart of the gate agent of the serving Member does not take the site down. The agent is
# rolled (an upgrade), and then the replica that holds the lease is killed without releasing it (a crash, the standby takes the lease
# after its duration): at no moment may the serving site's Service lose its endpoints, close, or record a revoke, and no request
# of a client that reaches the site may fail. The restarted agent's startup sweep closes a Service whose facts say it is not
# admitted; this is the other half of that contract, that it leaves an admitted one alone.
ap_agent_restart() {
    local active=${1:-dc-a} closed name sample t0 n0 n1 holder pod f total okn bad end zero
    closed=$(other_dc "$active")
    name=agent-restart-$H_CS-$active
    phase "the gate agent of $active restarts (an upgrade) and then its leader is killed (a crash), under load: the serving site never closes"
    sample=$OUT/$name-eps.txt
    n0=$(revoked_events "$active")
    sampler_start "$sample"
    clients_start "$name"
    sleep 5
    t0=$(ms)
    k "$active" -n cattleset-system rollout restart deploy/cattleset-gate-agent >/dev/null
    eventually "the gate agent of $active has rolled out" "$T_POD" k "$active" -n cattleset-system rollout status deploy/cattleset-gate-agent --timeout=5s
    eventually "a replica of the gate agent of $active holds the lease" "$T_GATE" gate_lease_held "$active"
    holder=$(gate_lease_holder "$active")
    pod=${holder%%_*}
    note "the replica that holds the lease is $pod; it is killed without releasing the lease"
    k "$active" -n cattleset-system delete pod "$pod" --grace-period=0 --force >/dev/null 2>&1
    eventually "the other replica holds the lease" "$T_GATE" gate_lease_moved "$active" "$holder"
    sleep 8
    end=$(ms)
    loops_stop
    sampler_stop "$sample"
    ((($(wc -l <"$sample")) > 30)) || die "the endpoint sampler wrote $(wc -l <"$sample") samples: it did not run"
    zero=$(awk -v c="$(col_of "$active")" -v a="$t0" '$1 >= a && $c == 0 {n++} END {print n + 0}' "$sample")
    assert_eq "samples (every 0.3 s) in which the serving Member $active had no ready endpoint while its gate agent was restarted" "$zero" 0
    assert "$active's Service is still open" svc_admitted "$active"
    assert "$active's Service still says Admitted" svc_reason_is "$active" Admitted
    n1=$(revoked_events "$active")
    assert_eq "revokes the gate agent recorded for $active's Service during the restart" "$((n1 - n0))" 0
    for f in $(client_files "$name"); do
        [[ $(client_rule "$f" "$active") == serve ]] || continue
        total=$(loop_total "$f" "$t0" "$end")
        ((total >= CHECK_MIN_REQUESTS)) || die "$(basename "$f" .txt): only $total requests in the restart (want $CHECK_MIN_REQUESTS): the loop stopped early"
        okn=$(loop_count "$f" "$(SITE_OF "$active")" "$t0" "$end")
        bad=$((total - okn))
        assert_eq "$(basename "$f" .txt): requests of $total not answered by $active while its gate agent was restarted and its leader killed" "$bad" 0
    done
    expect_state "$active"
}

# ap_planned FROM TO: dr-controlplane's planned switchover, played in its order, under load.
ap_planned() {
    local from=$1 to=$2 name=planned-$H_CS-$1-$2 sample tm closed_at done_at
    phase "planned switchover $from to $to under load: write freeze, database Lease, the herd asked, Lease handoff"
    sample=$OUT/$name-eps.txt
    sampler_start "$sample"
    clients_start "$name"
    sleep 10
    tm=$(ms)
    # 1. writes are frozen on the old holder: its gate must close and say why
    drc quiesce "$from" >/dev/null
    eventually "$from's gate closes and says why: Quiescing" "$T_GATE" svc_reason_is "$from" Quiescing
    eventually "$from's Service has no ready endpoint" "$T_GATE" eps_is "$from" 0
    assert "$to is still closed" svc_closed "$to"
    # 2. the database's Lease moves; it is not writable on the target yet
    drc lease-db "$to" >/dev/null
    eventually "$to stays closed while its database is not writable (NoPrimaryHere)" "$T_GATE" svc_reason_is "$to" NoPrimaryHere
    # 3. dr-controlplane's FailoverGroup controller asks the herd to switch over, and the herd asks for the Lease
    kh -n "$H_NS" annotate cattleset "$H_CS" "dr.kubedb.com/switchover-to=$to" --overwrite >/dev/null
    eventually "the herd requests the Lease handoff to $to (handoffTo on its member entry)" $((T_HUB + T_POD)) member_handoff_is "$to"
    # What the request is worth: it is withheld until the target holds the capacity (design/03). The pods are read after
    # the request is seen, and only grow, so a request made early would still be caught when the target is slow to start.
    assert "$to is rendered with the full $H_REPLICAS replicas by the time the handoff is requested" rendered_is "$to" "$H_REPLICAS"
    assert "the handoff was requested only once $to had $H_MINREADY pods available" available_ge "$to" "$H_MINREADY"
    # 4. the database is writable on the target, and dr-controlplane's agents hand the application's Lease over
    drc promote "$to" >/dev/null
    drc move-app "$to" >/dev/null
    eventually "the herd's switchover-to annotation is removed" "$T_HUB" annotation_is dr.kubedb.com/switchover-to ""
    eventually "the member entry names $to and holds no request" "$T_HUB" member_dc_is "$to"
    expect_state "$to"
    # a case whose clients find the open site through something slower (DNS, a slice) says when it has
    if declare -F ap_after_move >/dev/null; then ap_after_move "$to" "$from"; fi
    done_at=$(ms)
    sleep "$TAIL"
    loops_stop
    sampler_stop "$sample"
    ((($(wc -l <"$sample")) > 30)) || die "the endpoint sampler wrote $(wc -l <"$sample") samples: it did not run"
    assert_eq "samples in which both Members had ready endpoints (two open sites)" "$(sampler_overlap "$sample")" 0
    closed_at=$(sampler_first_zero "$sample" "$(col_of "$from")" "$tm")
    [[ -n $closed_at ]] || die "$from's Service never reached 0 endpoints in the run"
    check_first "$name" "$to" "$tm"
    CHECK_PHASE=move check_files "$name" "$from" "$to" "$closed_at" $((done_at + 3000)) $((done_at + TAIL * 1000))
    note "$from's Service had no endpoint $((closed_at - tm)) ms after the move began"
    if declare -F ap_planned_extra >/dev/null; then ap_planned_extra "$name" "$from" "$to" "$tm" "$closed_at"; fi
}

# ap_kill FROM TO: the whole Member FROM stopped under load; the played failure detector fires DETECT seconds later.
ap_kill() {
    local from=$1 to=$2 name=kill-$H_CS-$1 tk done_at
    phase "loss of $from, the Member that serves: its node stopped under load, then promoted on $to"
    export SRCS=$to
    clients_start "$name"
    sleep 10
    docker stop "${PFX}$from-control-plane" >/dev/null
    tk=$(ms)
    note "$from's node container stopped"
    eventually "SitesHealthy is False: $from's health Lease expired" "$T_HEALTH" cond_is SitesHealthy False
    assert_eq "capacity is fail-static: $to is still rendered with its standby count while nothing has moved" "$(rendered_replicas "$to")" "$AP_STANDBY"
    eventually "status.servingDCs is empty: no site is admitted" "$T_FEEDBACK" serving_is
    sleep "$DETECT"
    note "the played failure detector fired after ${DETECT}s"
    drc lease-db "$to" >/dev/null
    eventually "$to is rendered with the full $AP_ACTIVE replicas as soon as the Lease moves" "$T_HUB" rendered_is "$to" "$AP_ACTIVE"
    eventually "$to stays closed while its database is not writable (NoPrimaryHere)" "$T_GATE" svc_reason_is "$to" NoPrimaryHere
    assert "nobody is serving yet" serving_is
    drc promote "$to" >/dev/null
    drc move-app "$to" >/dev/null
    expect_state "$to" "$from"
    if declare -F ap_after_kill >/dev/null; then ap_after_kill "$to" "$from"; fi
    done_at=$(ms)
    sleep "$TAIL"
    loops_stop
    unset SRCS
    check_first "$name" "$to" "$tk" $(($(scaled "$T_HEALTH") + DETECT))
    CHECK_PHASE=move check_files "$name" "$from" "$to" "$tk" $((done_at + 3000)) $((done_at + TAIL * 1000))
    if declare -F ap_kill_extra >/dev/null; then ap_kill_extra "$name" "$from" "$to" "$tk"; fi
}

# ap_restore FROM TO: the stopped Member is started again; the herd must come back as the standby.
ap_restore() {
    local from=$1 to=$2 t=$SECONDS
    phase "$from started again: it returns as the closed standby, nothing moves by itself"
    if declare -F ap_before_restore >/dev/null; then ap_before_restore "$to" "$from"; fi
    docker start "${PFX}$from-control-plane" >/dev/null
    eventually "$from's API server answers" 180 k "$from" --request-timeout=3s get --raw /readyz
    eventually "every pod of $from is Running or Completed" "$T_POD" \
        bash -c "[[ \$(kubectl --context kind-${PFX}$from get pods -A --no-headers | grep -vc -E 'Running|Completed') == 0 ]]"
    # a returning old primary must not resume as one (the database operator fences it); the pods kept their labels
    k "$from" -n db label pod --all role=standby --overwrite >/dev/null 2>&1 || true
    eventually "SitesHealthy is True again" "$T_HEALTH" cond_is SitesHealthy True
    eventually "$from's work agent has applied the latest generation of every ManifestWork kept for it" "$T_AGENT" work_synced "$from"
    note "$from was back after $((SECONDS - t))s"
    expect_state "$to"
    if declare -F ap_after_restore >/dev/null; then ap_after_restore "$to" "$from"; fi
}

# the whole lifecycle of an active-passive case
ap_lifecycle() {
    ap_steady
    if [[ ${AP_AGENT_RESTART:-1} == 1 ]]; then ap_agent_restart dc-a; fi
    ap_planned dc-a dc-b
    ap_planned dc-b dc-a
    ap_kill dc-a dc-b
    ap_restore dc-a dc-b
    ap_planned dc-b dc-a
}
