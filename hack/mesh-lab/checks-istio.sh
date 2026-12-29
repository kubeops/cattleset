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

# The Istio measurements of design/06-istio.md, one phase per argument, in the order the
# document reports them. Needs up.sh, drc.sh start, istio.sh, istio-ingress.sh, app.sh 06-istio
# and clients.sh. Results go to $OUT (default ~/cattleset-mesh-lab/results/istio).
#
#   checks-istio.sh steady planned locality dbleak ... kill

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
OUT=${OUT:-$LAB/results/istio}
source "$HERE/traffic-lib.sh"
ingress_ips
I=istioctl

# ewstats DC: what the east-west gateway's Envoy says about the orders-api cluster, per
# upstream host (requests and connections made to it)
ewstats() {
    k "$1" -n istio-system exec deploy/istio-eastwestgateway -c istio-proxy -- pilot-agent request GET clusters 2>/dev/null |
        grep -E 'orders-api.*::(cx_total|rq_total)::' | sort || true
}
# applogs DC: how many application requests each pod of DC has logged (httpd -vv)
applogs() {
    for p in $(k "$1" -n orders get pod -l app=orders-api -o name); do
        echo "$p $(k "$1" -n orders logs "$p" -c api | grep -c 'cgi-bin/orders' || true)"
    done
}

rel() { echo $(($1 - $2)); }

phase_steady() {
    log "steady: dc-a open, dc-b closed. Who answers, from four sources, for 20 s at 10 rps each"
    ewstats dc-a >"$OUT/ew-steady-a-before.txt"
    ewstats dc-b >"$OUT/ew-steady-b-before.txt"
    applogs dc-b >"$OUT/applogs-steady-before.txt"
    loops steady 20
    loops_wait
    loops_report steady
    ewstats dc-a >"$OUT/ew-steady-a-after.txt"
    ewstats dc-b >"$OUT/ew-steady-b-after.txt"
    applogs dc-b >"$OUT/applogs-steady-after.txt"
    # The gateways pass TLS through, so they count connections: a keep-alive connection
    # carries many requests, and the one opened by an earlier run is already counted.
    echo "east-west gateway of dc-a (the open site): upstream hosts of the orders-api SNI cluster, connections so far:"
    grep '^outbound_' "$OUT/ew-steady-a-after.txt" | grep cx_total | sed 's/^/  /' || echo "  (none)"
    echo "east-west gateway of dc-b (the closed site): upstream hosts of the orders-api cluster:"
    { grep '^outbound_' "$OUT/ew-steady-b-after.txt" | sed 's/^/  /'; } || echo "  (none: the gateway has no host to pass a connection to)"
    echo "application requests logged by the closed site's pods, before and after:"
    paste "$OUT/applogs-steady-before.txt" "$OUT/applogs-steady-after.txt" | awk '{print "  " $1 ": " $2 " -> " $4}'
}

# move_under_load NAME FROM TO: loops for 60 s, the move at +15 s, endpoint watchers on both sites
move_under_load() {
    local name=$1 from=$2 to=$3 t0 tm
    watch_endpoints dc-a "$OUT/$name-ep-dc-a.txt"
    watch_endpoints dc-b "$OUT/$name-ep-dc-b.txt"
    t0=$(ms)
    loops "$name" 60
    sleep 15
    tm=$(ms)
    "$HERE/drc.sh" move "$to" >"$OUT/$name-move.txt"
    loops_wait
    stop_watchers "$OUT/$name-ep-dc-a.txt" "$OUT/$name-ep-dc-b.txt"
    loops_report "$name"
    echo "the move began at +$(rel "$tm" "$t0") ms; endpoints of orders-api per site (ms after the move began, count):"
    for dc in dc-a dc-b; do
        echo "  $dc: $(awk -v m="$tm" '$1>=m-1000 {printf "(%+d, %s) ", $1-m, $2}' "$OUT/$name-ep-$dc.txt")"
    done
    local closed_at
    closed_at=$(awk -v m="$tm" '$1>=m && $2==0 {print $1; exit}' "$OUT/$name-ep-$from.txt")
    if [[ -n $closed_at ]]; then
        echo "answers from the closing site ($from) after its endpoints reached 0 (+$((closed_at - tm)) ms):"
        for f in "$OUT/$name"-mesh-*.txt "$OUT/$name"-ing-*.txt; do
            echo "  $(basename "$f" .txt): $(late_answers "$f" "$from" "$closed_at")"
        done
    fi
    echo "state: $("$HERE/drc.sh" state)"
}

phase_planned() {
    log "planned switchover dc-a to dc-b under load (60 s loops, move at +15 s)"
    move_under_load planned dc-a dc-b
    log "failback: planned switchover dc-b to dc-a under load"
    move_under_load planned-back dc-b dc-a
}

# app_call DC QUERY: the application pod of DC calls its own endpoint, which writes to or
# reads from the database behind DB_HOST. Whatever the pod's sidecar decides, the answer
# says where the connection went.
app_call() {
    local pod
    pod=$(k "$1" -n orders get pod -l app=orders-api -o name | head -1)
    k "$1" -n orders exec "$pod" -c api -- curl -s -m 8 "http://127.0.0.1:8080/cgi-bin/orders?$2" | head -2 | tr '\n' ' '
    echo
}
db_rows() { # DC: rows by writer site, read straight from that DC's database pod
    echo "  database in $1 holds: $(k "$1" -n db exec deploy/orders-db -- psql -U postgres -At -c "select coalesce(string_agg(site || '=' || n, ' '), '(empty)') from (select site, count(*) n from writes group by site order by site) s")"
}
set_db_injection() { # on|off
    for dc in dc-a dc-b; do
        if [[ $1 == on ]]; then k "$dc" label ns db istio-injection=enabled --overwrite >/dev/null; else k "$dc" label ns db istio-injection- >/dev/null 2>&1 || true; fi
        k "$dc" -n db rollout restart deploy/orders-db >/dev/null
    done
    for dc in dc-a dc-b; do k "$dc" -n db rollout status deploy/orders-db --timeout=180s >/dev/null; done
    # the restart reset the pods' role labels to the template's: put the primary back where it is
    local active
    active=$(cat "$LAB/state/db-dc")
    for dc in dc-a dc-b; do
        k "$dc" -n db label pod -l app=orders-db role=standby --overwrite >/dev/null
    done
    k "$active" -n db label pod -l app=orders-db role=primary --overwrite >/dev/null
    sleep 8
    echo "  db namespace injection: $1; the dc-a db pod runs: $(k dc-a -n db get pod -l app=orders-db -o jsonpath='{.items[0].spec.initContainers[*].name} {.items[0].spec.containers[*].name}')"
}
cluster_local() { # on|off: meshConfig serviceSettings clusterLocal for the database host
    for dc in dc-a dc-b; do
        local cm
        cm=$(k "$dc" -n istio-system get cm istio -o jsonpath='{.data.mesh}')
        cm=$(sed '/^serviceSettings:/,$d' <<<"$cm")
        if [[ $1 == on ]]; then
            cm=$(printf '%s\nserviceSettings:\n- hosts:\n  - orders-db.db.svc.cluster.local\n  settings:\n    clusterLocal: true\n' "$cm")
        fi
        k "$dc" -n istio-system create cm istio --dry-run=client -o json --from-literal=mesh="$cm" |
            jq --argjson old "$(k "$dc" -n istio-system get cm istio -o json)" '.data as $d | $old | .data.mesh = $d.mesh' |
            k "$dc" apply -f - >/dev/null
    done
    sleep 10
    echo "  clusterLocal for orders-db: $1"
}

phase_dbleak() {
    log "the database path from a standby application: 1. database namespace NOT injected (the lab default)"
    echo "dc-a is the primary. Application pod in dc-b (standby) writes to orders-db.db.svc.cluster.local:"
    echo "  dc-b pod: $(app_call dc-b write)"
    echo "  dc-a pod: $(app_call dc-a write)"
    db_rows dc-a
    db_rows dc-b

    log "2. database namespace injected, no mesh setting"
    set_db_injection on
    echo "  dc-b pod: $(app_call dc-b write)"
    echo "  dc-a pod: $(app_call dc-a write)"
    db_rows dc-a
    db_rows dc-b

    log "3. injected, meshConfig serviceSettings clusterLocal for orders-db.db.svc.cluster.local"
    cluster_local on
    echo "  dc-b pod: $(app_call dc-b write)"
    echo "  dc-a pod: $(app_call dc-a write)"
    db_rows dc-a
    db_rows dc-b

    log "restore: clusterLocal off, injection off"
    cluster_local off
    set_db_injection off
}

# The same herd behind a Service with no gate (both sites' pods are Ready), to see how
# the mesh splits traffic when both sites are open. It is the lab's stand-in for the moment
# an ActiveActive herd is surged, or for any ungated Service in the mesh.
open_service() { # on|off
    for dc in dc-a dc-b; do
        if [[ $1 == on ]]; then
            k "$dc" -n orders apply -f - >/dev/null <<CFG
apiVersion: v1
kind: Service
metadata: {name: orders-open}
spec: {selector: {app: orders-api}, ports: [{name: http, port: 80, targetPort: 8080}]}
CFG
        else k "$dc" -n orders delete svc orders-open --ignore-not-found >/dev/null; fi
    done
}
locality_labels() { # on|off
    for dc in dc-a dc-b; do
        if [[ $1 == on ]]; then
            k "$dc" label node --all "topology.kubernetes.io/region=region-$dc" "topology.kubernetes.io/zone=zone-$dc" --overwrite >/dev/null
        else k "$dc" label node --all topology.kubernetes.io/region- topology.kubernetes.io/zone- >/dev/null; fi
        # locality is read when a proxy starts and when an endpoint is created
        k "$dc" -n orders delete pod -l app=orders-api >/dev/null
        k "$dc" -n client rollout restart deploy/client >/dev/null
    done
    for dc in dc-a dc-b; do k "$dc" -n client rollout status deploy/client --timeout=120s >/dev/null; done
    sleep 25
}
locality_dr() { # on|off: DestinationRule with locality failover and outlier detection, in the namespaces of the callers
    for dc in dc-a dc-b; do
        for ns in orders client; do
            if [[ $1 == on ]]; then
                k "$dc" -n "$ns" apply -f - >/dev/null <<CFG
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata: {name: orders-locality}
spec:
  host: orders-open.orders.svc.cluster.local
  trafficPolicy:
    loadBalancer:
      localityLbSetting: {enabled: true, failover: [{from: region-dc-a, to: region-dc-b}, {from: region-dc-b, to: region-dc-a}]}
    outlierDetection: {consecutive5xxErrors: 1, interval: 1s, baseEjectionTime: 30s}
CFG
            else k "$dc" -n "$ns" delete destinationrule orders-locality --ignore-not-found >/dev/null; fi
        done
    done
    sleep 8
}
dist() { # NAME: the share of each site in a 15 s mesh loop from each Member
    MESH_ONLY=1 APP_URL=http://orders-open.orders.svc.cluster.local/cgi-bin/orders loops "$1" 15
    loops_wait
    for dc in dc-a dc-b; do echo "  caller in $dc: $("$HERE/analyze.sh" "$OUT/$1-mesh-$dc.txt" | sed -n 2p)"; done
}

phase_locality() {
    log "locality: an ungated Service (orders-open) over both sites' ready pods, callers in both Members"
    open_service on
    sleep 10
    echo "L0 no locality labels, no DestinationRule:"
    dist loc0
    locality_labels on
    echo "L1 nodes labeled with a region per Member, no DestinationRule:"
    dist loc1
    locality_dr on
    echo "L2 region labels plus DestinationRule (localityLbSetting enabled, failover, outlierDetection):"
    dist loc2
    echo "L2, and dc-a's pods are all removed at +5 s (failover test):"
    MESH_ONLY=1 APP_URL=http://orders-open.orders.svc.cluster.local/cgi-bin/orders loops loc2f 20
    sleep 5
    k dc-a -n orders scale deploy/orders-api --replicas=0 >/dev/null 2>&1 || true
    loops_wait
    k dc-a -n orders scale deploy/orders-api --replicas=2 >/dev/null
    echo "  (the lab scaled the herd's Deployment in dc-a to 0 at +5 s and back to 2 afterwards; the work agent leaves a changed replica count alone)"
    for dc in dc-a dc-b; do "$HERE/analyze.sh" "$OUT/loc2f-mesh-$dc.txt" "loc2f-$dc"; done
    locality_dr off
    open_service off
}

phase_inject() {
    log "sidecar injection and the namespace CattleSet renders"
    echo "namespace orders on dc-b, as the work agent created it: $(k dc-b get ns orders -o jsonpath='{.metadata.labels}')"
    echo "pod label sidecar.istio.io/inject on the template: pods run $(k dc-b -n orders get pod -l app=orders-api -o jsonpath='{.items[0].spec.initContainers[*].name} {.items[0].spec.containers[*].name}')"
    echo "a namespace label added by the platform team, then the deps ManifestWork changes (ConfigMap edited on the hub):"
    k dc-b label ns orders istio-injection=enabled >/dev/null
    kh -n orders patch cm orders-api-config --type=merge -p "{\"data\":{\"LOG_LEVEL\":\"debug-$(date +%s)\"}}" >/dev/null
    sleep 20
    echo "  the deps ManifestWork generation: $(kh -n dc-b get manifestwork cattleset-orders-orders-api-deps -o jsonpath='{.metadata.generation}')"
    echo "  namespace orders on dc-b after the work agent re-applied it: $(k dc-b get ns orders -o jsonpath='{.metadata.labels}')"
    k dc-b label ns orders istio-injection- >/dev/null
}

# outlier_dr on|off: a DestinationRule for orders-api with outlier detection, in the callers' namespaces
outlier_dr() {
    for dc in dc-a dc-b; do
        for ns in client istio-ingress; do
            if [[ $1 == on ]]; then
                k "$dc" -n "$ns" apply -f - >/dev/null <<CFG
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata: {name: orders-outlier}
spec:
  host: orders-api.orders.svc.cluster.local
  trafficPolicy:
    outlierDetection: {consecutive5xxErrors: 1, consecutiveGatewayErrors: 1, interval: 1s, baseEjectionTime: 30s}
CFG
            else k "$dc" -n "$ns" delete destinationrule orders-outlier --ignore-not-found >/dev/null; fi
        done
    done
    sleep 8
}

# kill_run NAME: stop the whole dc-a Member (its node container) under load from dc-b,
# play dr-controlplane's detection after DETECT seconds, then bring dc-a back and fail back.
kill_run() {
    local name=$1 detect=${DETECT:-10} t0 tk tm
    log "$name: load from dc-b (in-mesh client and the dc-b ingress), 10 rps each; dc-a stopped at +15 s; dr-controlplane (played) moves the Leases to dc-b at +$((15 + detect)) s"
    SRCS=dc-b loops "$name" 150
    t0=$(ms)
    sleep 15
    docker stop "cattleset-dc-a-control-plane" >/dev/null
    tk=$(ms)
    echo "dc-a node container stopped at +$((tk - t0)) ms"
    sleep "$detect"
    tm=$(ms)
    "$HERE/drc.sh" move dc-b >"$OUT/$name-move.txt" 2>&1 || true
    echo "Leases and database moved to dc-b at +$((tm - t0)) ms (DETECT=${detect}s is the lab's stand-in for the failure detector)"
    loops_wait
    for f in "$OUT/$name"-mesh-dc-b.txt "$OUT/$name"-ing-dc-b.txt; do "$HERE/analyze.sh" "$f" "$(basename "$f" .txt)" 5; done
    echo "state: $("$HERE/drc.sh" state); dc-b writes now go to: $(app_call dc-b write)"
    db_rows dc-b
}

kill_restore() {
    log "bring dc-a back and fail back under load"
    docker start "cattleset-dc-a-control-plane" >/dev/null
    local t=$SECONDS
    until k dc-a --request-timeout=3s get --raw /readyz >/dev/null 2>&1; do sleep 2; done
    echo "dc-a API server ready after $((SECONDS - t)) s"
    wait_for "dc-a: pods Running" 300 bash -c "[[ \$(kubectl --context kind-cattleset-dc-a get pods -A --no-headers | grep -vc -E 'Running|Completed') == 0 ]]" || true
    wait_for "dc-a: ManagedCluster Available" 180 bash -c "kubectl --context kind-$HUB get managedcluster dc-a -o json | jq -e '[.status.conditions[]|select(.type==\"ManagedClusterConditionAvailable\" and .status==\"True\")]|length==1'" || true
    # a returning old primary must not resume as one (the database operator fences it)
    k dc-a -n db label pod -l app=orders-db role=standby --overwrite >/dev/null 2>&1 || true
    sleep 20
    echo "dc-a pods: $(k dc-a -n orders get pod -o custom-columns=N:.metadata.name,R:.status.containerStatuses[0].ready --no-headers | tr '\n' ' ')"
    echo "CattleSet conditions: SitesHealthy=$(kh -n orders get cattleset orders-api -o json | jq -r '.status.conditions[]|select(.type=="SitesHealthy").status') servingDCs=$(kh -n orders get cattleset orders-api -o jsonpath='{.status.servingDCs}')"
    move_under_load "$1-failback" dc-b dc-a
}

phase_kill() {
    kill_run kill
    kill_restore kill
}
phase_killdr() {
    outlier_dr on
    kill_run killdr
    kill_restore killdr
    outlier_dr off
}

for p in "$@"; do "phase_$p" 2>&1 | tee -a "$OUT/$p.log"; done
