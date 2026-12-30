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

# Helpers shared by the Istio and KubeSlice checks: four request loops (an in-mesh
# client in each Member, and the ingress of each Member from the host), endpoint
# watchers, and a summary. Source after lib.sh.

OUT=${OUT:-$LAB/results}
mkdir -p "$OUT"
ING_A=${ING_A:-}
ING_B=${ING_B:-}
APP_URL=${APP_URL:-http://orders-api.orders.svc.cluster.local/cgi-bin/orders}

ingress_ips() {
    ING_A=$(k dc-a -n istio-ingress get svc istio-ingress -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
    ING_B=$(k dc-b -n istio-ingress get svc istio-ingress -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
}

# loops NAME SECONDS [INTERVAL]: start the four loops, in the background. Waits with loops_wait.
# SRCS="dc-b" starts only the two loops of that Member; MESH_ONLY=1 only the in-mesh ones.
LOOP_PIDS=()
loops() {
    local name=$1 dur=$2 gap=${3:-0.1}
    LOOP_PIDS=()
    for dc in ${SRCS:-dc-a dc-b}; do
        k "$dc" -n "${CLIENT_NS:-client}" exec -i "deploy/${CLIENT_DEPLOY:-client}" -c c -- env LOOP_RR="${LOOP_RR:-}" LOOP_IPV4="${LOOP_IPV4:-}" LOOP_FIRST="${LOOP_FIRST:-}" bash -s "$APP_URL" "$dur" "$gap" <"$HERE/loop.sh" >"$OUT/$name-mesh-$dc.txt" 2>/dev/null &
        LOOP_PIDS+=($!)
    done
    [[ -n ${MESH_ONLY:-} ]] && return 0
    local ing
    for dc in ${SRCS:-dc-a dc-b}; do
        ing=$ING_A
        [[ $dc == dc-b ]] && ing=$ING_B
        LOOP_HOST=orders-api.example.com "$HERE/loop.sh" "http://$ing/cgi-bin/orders" "$dur" "$gap" >"$OUT/$name-ing-$dc.txt" 2>/dev/null &
        LOOP_PIDS+=($!)
    done
}
loops_wait() { wait "${LOOP_PIDS[@]}" 2>/dev/null || true; }
loops_report() { # NAME
    for f in "$OUT/$1"-mesh-*.txt "$OUT/$1"-ing-*.txt; do
        if [[ -f $f ]]; then "$HERE/analyze.sh" "$f" "$(basename "$f" .txt)"; fi
    done
}

# watch_endpoints DC FILE: append "MS COUNT" whenever the number of endpoints of
# orders-api in DC changes (polled twice a second) until the file STOP exists.
watch_endpoints() {
    local dc=$1 file=$2 last=-1 n
    : >"$file"
    (
        while [[ ! -f $file.stop ]]; do
            n=$(k "$dc" -n orders get endpointslice -l kubernetes.io/service-name=orders-api -o json 2>/dev/null |
                jq '[.items[].endpoints[]? | select(.conditions.ready != false)] | length' 2>/dev/null || echo "?")
            if [[ $n != "$last" ]]; then
                echo "$(ms) $n" >>"$file"
                last=$n
            fi
            sleep 0.5
        done
    ) &
    WATCH_PIDS+=($!)
}
WATCH_PIDS=()
stop_watchers() {
    for f in "$@"; do touch "$f.stop"; done
    wait "${WATCH_PIDS[@]}" 2>/dev/null || true
    WATCH_PIDS=()
    for f in "$@"; do rm -f "$f.stop"; done
}

# late_answers FILE SITE SINCE_MS: requests that SITE answered after SINCE_MS
late_answers() { awk -v s="$3" -v site="$2" '$2==200 && $3==site && $1>s {n++; last=$1} END {if (n == 0) printf "0"; else printf "%d (last at +%.1fs)", n, (last-s)/1000}' "$1"; }
