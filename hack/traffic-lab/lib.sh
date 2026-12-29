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

# The scenarios every traffic stack is put through, with the stack's own client. Source it
# after env.sh; the stack's run script defines:
#
#   clients_start NAME SECONDS      start the client loops in the background (set LOOP_PIDS,
#                                   write $OUT/NAME-*.txt in loop.sh's format)
#   clients_report NAME             summarize them
#   closed_site_check NAME          (optional) what the closed site was asked
#
# Scenarios: steady, planned (switchover dc-a to dc-b, then back), kill (the whole serving
# Member stopped, detection played, then restored and failed back). dr-controlplane is
# played by hack/mesh-lab/drc.sh, as in the mesh lab.

OUT=${OUT:-$LAB/results/$STACK}
mkdir -p "$OUT"
source "$ML/traffic-lib.sh" 2>/dev/null || true
LOOP_PIDS=()
loops_wait() { wait "${LOOP_PIDS[@]}" 2>/dev/null || true; }

# analyze FILE LABEL [BUCKET]: hack/mesh-lab/analyze.sh
analyze() { "$ML/analyze.sh" "$@"; }

# first_answer FILE SITE AFTER_MS / last_answer FILE SITE: the first time SITE answered 200
# after AFTER_MS, and the last time it did (epoch ms, "-" when never).
first_answer() { awk -v s="$3" -v site="$2" '$2==200 && $3==site && $1>s {print $1; found=1; exit} END {if (!found) print "-"}' "$1"; }
last_answer() { awk -v site="$2" '$2==200 && $3==site {l=$1} END {print l ? l : "-"}' "$1"; }
# gaps FILE: every stretch over 1 s without a 200, as "from +s for s"
gaps() { awk 'NR==1{t0=$1} $2==200{ if (last && $1-last>1000) printf "  no answer from +%.1fs for %.1fs\n", (last-t0)/1000, ($1-last)/1000; last=$1 }' "$1"; }

# app_requests DC: the application requests the pods of DC have logged (busybox httpd -vv)
app_requests() {
    local n=0 p c
    for p in $(k "$1" -n orders get pod -l app=orders-api -o name); do
        c=$(k "$1" -n orders logs "$p" -c api 2>/dev/null | grep -c 'cgi-bin/orders' || true)
        n=$((n + c))
    done
    echo "$n"
}

phase_steady() {
    log "steady: dc-a open, dc-b closed; 30 s at 10 requests per second"
    B0=$(app_requests dc-b)
    clients_start steady 30
    loops_wait
    clients_report steady
    # The closed site's own pods must not have been asked anything.
    echo "  application requests served by dc-b's pods during the run: $(($(app_requests dc-b) - ${B0:-0}))"
}

# move_under_load NAME FROM TO: 60 s of load, the move at +15 s
move_under_load() {
    local name=$1 from=$2 to=$3 t0 tm
    log "$name: switchover $from to $to at +15 s of a 60 s run"
    watch_endpoints "$from" "$OUT/$name-extra-ep-$from.txt"
    watch_endpoints "$to" "$OUT/$name-extra-ep-$to.txt"
    clients_start "$name" 60
    t0=$(ms)
    sleep 15
    tm=$(ms)
    "$ML/drc.sh" move "$to" >"$OUT/$name-move.txt" 2>&1
    echo "the database and the application's Lease moved to $to at +$((tm - t0)) ms"
    loops_wait
    clients_report "$name"
    for f in "$OUT/$name"-*.txt; do
        [[ $f == *-move.txt || $f == *-extra* ]] && continue
        echo "  $(basename "$f" .txt): last answer of $from at +$((($(last_answer "$f" "$HSITE$from") - t0))) ms, first answer of $to at +$((($(first_answer "$f" "$HSITE$to" "$t0") - t0))) ms"
        gaps "$f"
    done
    stop_watchers "$OUT/$name-extra-ep-$from.txt" "$OUT/$name-extra-ep-$to.txt"
    # The closed site's Service lost its endpoints at tz; a request answered by its pods
    # after that came through a path that did not follow the Service.
    local tz
    tz=$(awk -v s="$t0" '$1>s && $2==0 {print $1; exit}' "$OUT/$name-extra-ep-$from.txt")
    if [[ -n $tz ]]; then
        echo "  $from's Service reached 0 endpoints at +$((tz - t0)) ms (polled every 0.5 s)"
        for f in "$OUT/$name"-*.txt; do
            [[ $f == *-move.txt || $f == *-extra* ]] && continue
            echo "  $(basename "$f" .txt): answers from $from after that: $(late_answers "$f" "$HSITE$from" "$tz")"
        done
    else
        echo "  $from's Service never reached 0 endpoints in the run"
    fi
}
HSITE=traffic-

phase_planned() {
    move_under_load planned dc-a dc-b
    move_under_load failback dc-b dc-a
}

# kill_run NAME: the whole dc-a Member stopped under load, dr-controlplane's detection
# played DETECT seconds later, then dc-a started again and the herd failed back.
kill_run() {
    local name=$1 detect=${DETECT:-10} t0 tk tm
    log "$name: dc-a stopped at +15 s of a 150 s run; the played dr-controlplane moves the Leases to dc-b ${detect} s later"
    clients_start "$name" 150
    t0=$(ms)
    sleep 15
    # KILL_CMD=pause freezes the node instead: its network stays up and nothing answers, as
    # with a hung machine, so a BGP session is not closed and only its hold timer notices.
    docker "${KILL_CMD:-stop}" "${PFX}dc-a-control-plane" >/dev/null
    tk=$(ms)
    echo "dc-a node container ${KILL_CMD:-stop} returned at +$((tk - t0)) ms"
    sleep "$detect"
    tm=$(ms)
    "$ML/drc.sh" move dc-b >"$OUT/$name-move.txt" 2>&1 || true
    echo "Leases and database moved to dc-b at +$((tm - t0)) ms"
    loops_wait
    clients_report "$name"
    for f in "$OUT/$name"-*.txt; do
        [[ $f == *-move.txt || $f == *-extra* ]] && continue
        echo "  $(basename "$f" .txt): last answer of dc-a at +$((($(last_answer "$f" "${HSITE}dc-a") - t0))) ms, first answer of dc-b after the stop at +$((($(first_answer "$f" "${HSITE}dc-b" "$tk") - t0))) ms"
        gaps "$f"
        analyze "$f" "$(basename "$f" .txt) by 5 s" 5 | sed -n '/^  +/p'
    done
}

kill_restore() {
    log "bring dc-a back and fail back under load"
    if [[ ${KILL_CMD:-stop} == pause ]]; then docker unpause "${PFX}dc-a-control-plane" >/dev/null; else docker start "${PFX}dc-a-control-plane" >/dev/null; fi
    local t=$SECONDS
    until k dc-a --request-timeout=3s get --raw /readyz >/dev/null 2>&1; do sleep 2; done
    echo "dc-a API server ready after $((SECONDS - t)) s"
    wait_for "dc-a: pods Running" 300 bash -c "[[ \$(kubectl --context kind-${PFX}dc-a get pods -A --no-headers | grep -vc -E 'Running|Completed') == 0 ]]" || true
    k dc-a -n db label pod -l app=orders-db role=standby --overwrite >/dev/null 2>&1 || true
    sleep 20
    echo "CattleSet: SitesHealthy=$(kh -n orders get cattleset orders-api -o json | jq -r '.status.conditions[]|select(.type=="SitesHealthy").status') servingDCs=$(kh -n orders get cattleset orders-api -o jsonpath='{.status.servingDCs}')"
    move_under_load "$1-failback" dc-b dc-a
}
phase_kill() {
    kill_run kill
    kill_restore kill
}

run_phases() { for p in "$@"; do "phase_$p" 2>&1 | tee -a "$OUT/$p.log"; done; }
