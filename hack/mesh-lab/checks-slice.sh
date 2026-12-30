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

# The KubeSlice measurements of design/07-kubeslice.md, one phase per argument. Needs up.sh
# (CNI_CALICO=1), drc.sh start, kubeslice.sh and app.sh. Results go to $OUT
# (default ~/cattleset-mesh-lab/results/slice).
#
#   checks-slice.sh clients gate selector newpods agentdown db inject kill

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
OUT=${OUT:-$LAB/results/slice}
source "$HERE/traffic-lib.sh"
# the slice DNS answers A only and drops AAAA, so a client that asks for both waits 2 s: ask for A
SLICE_HOST=orders-api.orders.svc.slice.local
export CLIENT_NS=orders MESH_ONLY=1 LOOP_IPV4=1 LOOP_RR=$SLICE_HOST
APP_URL=http://$SLICE_HOST:8080/cgi-bin/orders

phase_clients() {
    # two clients per Member: the slice's DNS stub in a pod does not take two request loops at once
    for dc in dc-a dc-b; do for name in client client-rr client-local; do
        k "$dc" -n orders apply -f - >/dev/null <<CFG
apiVersion: apps/v1
kind: Deployment
metadata: {name: $name}
spec:
  replicas: 1
  selector: {matchLabels: {app: $name}}
  template:
    metadata: {labels: {app: $name}}
    spec:
      containers:
        - name: c
          image: $APP_IMAGE
          command: [sleep, infinity]
CFG
    done; done
}

# export_selector both|serving: the ServiceExport of orders-api on each Member. "both" selects
# the pods by the application label alone (what a user writes first); "serving" adds the label the
# gate agent puts on pods, apps.k8s.appscode.com/serving=true.
export_selector() {
    local extra=""
    [[ $1 == serving ]] && extra=', apps.k8s.appscode.com/serving: "true"'
    for dc in dc-a dc-b; do
        k "$dc" -n orders apply -f - >/dev/null <<CFG
apiVersion: networking.kubeslice.io/v1beta1
kind: ServiceExport
metadata: {name: orders-api}
spec:
  slice: demo
  selector: {matchLabels: {app: orders-api$extra}}
  ingressEnabled: false
  ports: [{name: http, containerPort: 8080, protocol: TCP}]
CFG
    done
    sleep 25
    echo "  export selector: $1; endpoints in the ServiceImport on dc-b: $(k dc-b -n orders get svcim orders-api -o jsonpath='{.status.endpoints[*].clusterId}')"
}

# watch_fn FUNC DC FILE: append "MS OUTPUT" whenever FUNC DC (below) prints something different,
# polled twice a second, until the file FILE.stop exists
watch_fn() {
    local fn=$1 dc=$2 file=$3 last="" n
    : >"$file"
    (
        while [[ ! -f $file.stop ]]; do
            n=$("$fn" "$dc" 2>/dev/null | tr '\n' ' ' || echo "?")
            if [[ $n != "$last" ]]; then
                echo "$(ms) $n" >>"$file"
                last=$n
            fi
            sleep 0.5
        done
    ) &
    WATCH_PIDS+=($!)
}
ep_import() { k "$1" -n orders get svcim orders-api -o json | jq -r '.status.endpoints[]?|.ip'; }
ep_service() { k "$1" -n orders get endpointslice -l kubernetes.io/service-name=orders-api -o json | jq -r '.items[].endpoints[]?|.addresses[0]'; }
dns_answers() { k "$1" -n orders exec deploy/client -c c -- nslookup -type=A "$SLICE_HOST" 127.0.0.1 | awk '/^Address: / && $2 !~ /:53$/ {n = split($2, a, "."); print a[n]}'; }
pod_labels() { k "$1" -n orders get pod -l app=orders-api -o json | jq -r '.items[]|.status.podIP+"="+(.metadata.labels["apps.k8s.appscode.com/serving"]//"none")'; }

tally() { # NAME: the share of each site, default and round-robin callers, from both Members, 15 s
    LOOP_FIRST=1 loops "$1-def" 15
    LOOP_FIRST= CLIENT_DEPLOY=client-rr loops "$1-rr" 15
    loops_wait
    for kind in def rr; do for dc in dc-a dc-b; do echo "  $kind caller in $dc: $("$HERE/analyze.sh" "$OUT/$1-$kind-mesh-$dc.txt" | sed -n 2p)"; done; done
}

# move_slice NAME TO: 60 s of default and round-robin callers, the move at +15 s
move_slice() {
    local name=$1 to=$2 from tm t0 closed_at
    from=$(cat "$LAB/state/db-dc")
    watch_fn ep_service dc-a "$OUT/$name-svc-dc-a.txt"
    watch_fn ep_service dc-b "$OUT/$name-svc-dc-b.txt"
    watch_fn ep_import dc-b "$OUT/$name-imp-dc-b.txt"
    watch_fn pod_labels "$from" "$OUT/$name-lbl.txt"
    t0=$(ms)
    LOOP_FIRST=1 loops "$name-def" 60
    LOOP_FIRST= CLIENT_DEPLOY=client-rr loops "$name-rr" 60
    # the local Service name, resolved by the loop itself (curl's own lookups were unreliable through the slice DNS stub)
    APP_URL=http://orders-api.orders.svc.cluster.local/cgi-bin/orders LOOP_RR=orders-api.orders.svc.cluster.local LOOP_FIRST=1 CLIENT_DEPLOY=client-local loops "$name-loc" 60
    sleep 15
    tm=$(ms)
    "$HERE/drc.sh" move "$to" >"$OUT/$name-move.txt"
    loops_wait
    stop_watchers "$OUT/$name-svc-dc-a.txt" "$OUT/$name-svc-dc-b.txt" "$OUT/$name-imp-dc-b.txt" "$OUT/$name-lbl.txt"
    loops_report "$name-def"
    loops_report "$name-rr"
    echo "the move began at +$((tm - t0)) ms. Closing site $from, ms after the move began:"
    echo "  Service endpoints on $from: $(awk -v m=$tm '$1>=m-1000 {printf "(%+d: %d) ", $1-m, NF-1}' "$OUT/$name-svc-$from.txt")"
    echo "  its pods' serving label:    $(awk -v m=$tm '$1>=m-1000 {printf "(%+d:", $1-m; for (i = 2; i <= NF; i++) printf " %s", substr($i, length($i) - 3); printf ") "}' "$OUT/$name-lbl.txt")"
    echo "  ServiceImport endpoints seen from dc-b: $(awk -v m=$tm '$1>=m-1000 {printf "(%+d: %d) ", $1-m, NF-1}' "$OUT/$name-imp-dc-b.txt")"
    closed_at=$(awk -v m=$tm '$1>=m && NF==1 {print $1; exit}' "$OUT/$name-svc-$from.txt")
    if [[ -n $closed_at ]]; then
        for f in "$OUT/$name"-def-mesh-*.txt "$OUT/$name"-rr-mesh-*.txt; do
            echo "  answers from $from after its Service endpoints reached 0 (+$((closed_at - tm)) ms), $(basename "$f" .txt): $(late_answers "$f" "$from" "$closed_at")"
        done
    fi
}

phase_gate() {
    log "ServiceExport selecting pods by the application label only (the gate is not consulted)"
    export_selector both
    echo "steady state, dc-a open and dc-b closed (Service endpoints: dc-a $(ep_service dc-a | wc -l), dc-b $(ep_service dc-b | wc -l)):"
    tally gate-steady
    echo "a closed-site pod's slice address is reachable from the open site's client: $(k dc-a -n orders exec deploy/client -c c -- curl -s -m 3 "http://$(k dc-b -n orders get svcim orders-api -o json | jq -r '.status.endpoints[]|select(.clusterId=="dc-b").ip' | head -1):8080/cgi-bin/orders")"
    log "planned switchover to dc-b under load, selector unchanged"
    move_slice gate-move dc-b
    "$HERE/drc.sh" move dc-a >/dev/null
    sleep 5
}

phase_selector() {
    log "ServiceExport selecting apps.k8s.appscode.com/serving=true as well"
    export_selector serving
    echo "steady state:"
    tally sel-steady
    log "planned switchover to dc-b under load, selector with the serving label"
    move_slice sel-move dc-b
    echo "and back:"
    move_slice sel-back dc-a
}

phase_newpods() {
    log "a new pod in the closed site (dc-b), selector: both, then serving"
    for mode in both serving; do
        export_selector "$mode"
        watch_fn ep_import dc-a "$OUT/newpod-$mode.txt"
        LOOP_FIRST= CLIENT_DEPLOY=client-rr loops "newpod-$mode" 40
        sleep 8
        local t=$(ms)
        k dc-b -n orders delete pod -l app=orders-api --wait=false >/dev/null
        loops_wait
        stop_watchers "$OUT/newpod-$mode.txt"
        echo "selector $mode: all pods of closed dc-b were deleted at +0 ms (the Deployment recreates them); the ServiceImport on dc-a, endpoints over time:"
        awk -v m=$t '$1>=m-1000 {printf "  (%+d ms: %d endpoints: %s)\n", $1-m, NF-1, $0}' "$OUT/newpod-$mode.txt" | cut -c1-160
        for dc in dc-a dc-b; do "$HERE/analyze.sh" "$OUT/newpod-$mode-mesh-$dc.txt" "round-robin caller in $dc" | sed -n 1,2p; done
        echo "  answers from closed site dc-b: $(awk '$2==200 && $3=="dc-b"' "$OUT/newpod-$mode-mesh-dc-a.txt" "$OUT/newpod-$mode-mesh-dc-b.txt" | wc -l)"
    done
}

phase_agentdown() {
    log "the gate agent of dc-a is down during a planned switchover to dc-b (selector: serving)"
    export_selector serving
    k dc-a -n cattleset-system scale deploy/cattleset-gate-agent --replicas=0 >/dev/null
    sleep 5
    LOOP_FIRST= CLIENT_DEPLOY=client-rr loops agentdown 70
    sleep 10
    local tm
    tm=$(ms)
    "$HERE/drc.sh" move dc-b >/dev/null
    sleep 30
    echo "30 s after the move, with the dc-a agent down:"
    echo "  dc-a Service endpoints: $(ep_service dc-a | wc -l); dc-a pod labels: $(pod_labels dc-a | tr "\n" " "); dc-b Service endpoints: $(ep_service dc-b | wc -l)"
    echo "  CattleSet says: servingDCs=$(kh -n orders get cattleset orders-api -o jsonpath='{.status.servingDCs}') GateAgentStale=$(kh -n orders get cattleset orders-api -o json | jq -r '.status.conditions[]|select(.type=="GateAgentStale")|.status+" "+.reason')"
    k dc-a -n cattleset-system scale deploy/cattleset-gate-agent --replicas=2 >/dev/null
    local ts
    ts=$(ms)
    loops_wait
    for dc in dc-a dc-b; do "$HERE/analyze.sh" "$OUT/agentdown-mesh-$dc.txt" "round-robin caller in $dc" 5 | grep -E "requests|sites|\+ *(1[0-9]|[2-9][0-9])s" | head -20; done
    echo "agent scaled back up at +$((ts - tm)) ms after the move; answers from dc-a after +$((ts - tm + 30000)) ms: $(late_answers "$OUT/agentdown-mesh-dc-b.txt" dc-a $((ts + 20000)))"
    "$HERE/drc.sh" move dc-a >/dev/null
}

# propagation: how long the slice takes to follow a gate flip, per importer, with the serving selector
phase_propagation() {
    log "how long the slice takes to follow a gate flip (selector with the serving label), 150 s, move at +15 s"
    export_selector serving
    local from to tm t0
    from=$(cat "$LAB/state/db-dc")
    to=dc-b
    [[ $from == dc-b ]] && to=dc-a
    for dc in dc-a dc-b; do
        watch_fn ep_import "$dc" "$OUT/prop-imp-$dc.txt"
        watch_fn dns_answers "$dc" "$OUT/prop-dns-$dc.txt"
    done
    watch_fn ep_service "$from" "$OUT/prop-svc-$from.txt"
    watch_fn pod_labels "$from" "$OUT/prop-lbl-$from.txt"
    t0=$(ms)
    LOOP_FIRST=1 loops prop-def 150
    LOOP_FIRST= CLIENT_DEPLOY=client-rr loops prop-rr 150
    sleep 15
    tm=$(ms)
    "$HERE/drc.sh" move "$to" >/dev/null
    loops_wait
    stop_watchers "$OUT"/prop-imp-dc-a.txt "$OUT"/prop-imp-dc-b.txt "$OUT"/prop-dns-dc-a.txt "$OUT"/prop-dns-dc-b.txt "$OUT/prop-svc-$from.txt" "$OUT/prop-lbl-$from.txt"
    echo "move from $from to $to began at +$((tm - t0)) ms. Changes after it, in ms since the move began (last octet of each slice address; dc-a pods are 10.50.0.x, dc-b pods 10.50.16.x):"
    for f in "$OUT/prop-svc-$from.txt" "$OUT/prop-lbl-$from.txt" "$OUT/prop-imp-dc-a.txt" "$OUT/prop-imp-dc-b.txt" "$OUT/prop-dns-dc-a.txt" "$OUT/prop-dns-dc-b.txt"; do
        echo "  $(basename "$f" .txt): $(awk -v m=$tm '$1>=m-1000 {printf "(%+d: %s) ", $1-m, substr($0, index($0, " ")+1)}' "$f" | cut -c1-240)"
    done
    for f in "$OUT"/prop-def-mesh-dc-a.txt "$OUT"/prop-def-mesh-dc-b.txt "$OUT"/prop-rr-mesh-dc-a.txt "$OUT"/prop-rr-mesh-dc-b.txt; do
        "$HERE/analyze.sh" "$f" "$(basename "$f" .txt)" 10 | grep -v "^  longest"
    done
}

app_call() { # DC QUERY
    local pod
    pod=$(k "$1" -n orders get pod -l app=orders-api -o name | head -1)
    k "$1" -n orders exec "$pod" -c api -- curl -s -m 8 "http://127.0.0.1:8080/cgi-bin/orders?$2" | head -2 | tr '\n' ' '
    echo
}
db_rows() { echo "  database in $1 holds: $(k "$1" -n db exec deploy/orders-db -c postgres -- psql -U postgres -At -c "select coalesce(string_agg(site || '=' || n, ' '), '(empty)') from (select site, count(*) n from writes group by site order by site) s")"; }

phase_db() {
    log "the database path with the application namespace on the slice and the database namespace not on it"
    echo "dc-a holds the primary. The dc-b (standby) application pod writes to orders-db.db.svc.cluster.local:"
    echo "  dc-b pod: $(app_call dc-b write)"
    echo "  dc-a pod: $(app_call dc-a write)"
    db_rows dc-a
    db_rows dc-b
    log "now the database namespace is on the slice too (SliceConfig lists db), its pods restarted so they get the slice interface"
    kh -n kubeslice-demo patch sliceconfig demo --type=json -p '[{"op":"add","path":"/spec/namespaceIsolationProfile/applicationNamespaces/-","value":{"namespace":"db","clusters":["*"]}}]' >/dev/null
    sleep 30
    for dc in dc-a dc-b; do k "$dc" -n db rollout restart deploy/orders-db >/dev/null; done
    for dc in dc-a dc-b; do k "$dc" -n db rollout status deploy/orders-db --timeout=240s >/dev/null; done
    local active
    active=$(cat "$LAB/state/db-dc")
    for dc in dc-a dc-b; do k "$dc" -n db label pod -l app=orders-db role=standby --overwrite >/dev/null; done
    k "$active" -n db label pod -l app=orders-db role=primary --overwrite >/dev/null
    sleep 10
    echo "the db pod in dc-a runs: $(k dc-a -n db get pod -l app=orders-db -o jsonpath='{.items[0].spec.initContainers[*].name} {.items[0].spec.containers[*].name}')"
    local dbip
    dbip=$(k dc-a -n db exec deploy/orders-db -c postgres -- ip -4 -o addr show nsm0 | awk '{print $4}' | cut -d/ -f1)
    echo "dc-a's database pod has the slice address $dbip"
    echo "  dc-b pod writes by the Service name: $(app_call dc-b write)"
    echo "  dc-b pod connects to the primary's slice address directly: $(k dc-b -n orders exec "$(k dc-b -n orders get pod -l app=orders-api -o name | head -1)" -c api -- sh -c "PGPASSWORD=change-me PGCONNECT_TIMEOUT=5 psql -h $dbip -U postgres -At -c \"insert into writes(site,pod) values ('dc-b','direct') returning 'wrote id=' || id\"" 2>&1 | head -1)"
    db_rows dc-a
    db_rows dc-b
    echo "  dc-a pod writes: $(app_call dc-a write)"
    kh -n kubeslice-demo patch sliceconfig demo --type=json -p '[{"op":"remove","path":"/spec/namespaceIsolationProfile/applicationNamespaces/1"}]' >/dev/null
}

phase_inject() {
    log "slice injection and the namespace and Deployment CattleSet renders"
    for dc in dc-a dc-b; do
        echo "$dc namespace labels: $(k "$dc" get ns orders -o jsonpath='{.metadata.labels}')"
        echo "$dc pods run: $(k "$dc" -n orders get pod -l app=orders-api -o jsonpath='{.items[0].spec.initContainers[*].name} {.items[0].spec.containers[*].name}'); Deployment generation $(k "$dc" -n orders get deploy orders-api -o jsonpath='{.metadata.generation} observed {.status.observedGeneration}'); ReplicaSets: $(k "$dc" -n orders get rs -l app=orders-api --no-headers | wc -l)"
        echo "$dc template annotations: $(k "$dc" -n orders get deploy orders-api -o jsonpath='{.spec.template.metadata.annotations}')"
    done
    echo "CattleSet: $(kh -n orders get cattleset orders-api -o json | jq -c '[.status.conditions[]|select(.status=="False" and (.type=="Available" or .type=="PostureConverged" or .type=="SitesHealthy"))|.type]')"
    echo "pod start to Ready in dc-b (a new pod): $(
        k dc-b -n orders delete pod -l app=orders-api --wait=false >/dev/null
        s=$SECONDS
        k dc-b -n orders wait --for=condition=Ready pod -l app=orders-api --timeout=120s >/dev/null 2>&1
        echo $((SECONDS - s)) s
    )"
}

phase_kill() {
    log "stop the whole dc-a Member under load from dc-b (selector: serving); three callers in dc-b: first address, round-robin, and the local Service name"
    export_selector serving
    local t0 tk tm
    SRCS=dc-b
    LOOP_FIRST=1 loops kill-def 170
    LOOP_FIRST= CLIENT_DEPLOY=client-rr loops kill-rr 170
    APP_URL=http://orders-api.orders.svc.cluster.local/cgi-bin/orders LOOP_RR=orders-api.orders.svc.cluster.local LOOP_FIRST=1 CLIENT_DEPLOY=client-local loops kill-local 170
    t0=$(ms)
    sleep 15
    docker stop "cattleset-dc-a-control-plane" >/dev/null
    tk=$(ms)
    echo "dc-a node container stopped at +$((tk - t0)) ms"
    sleep 10
    tm=$(ms)
    "$HERE/drc.sh" move dc-b >"$OUT/kill-move.txt" 2>&1 || true
    echo "Leases and database moved to dc-b at +$((tm - t0)) ms (the detector is a fixed 10 s wait)"
    loops_wait
    for f in kill-def kill-rr kill-local; do "$HERE/analyze.sh" "$OUT/$f-mesh-dc-b.txt" "$f" 10; done
    echo "ServiceImport on dc-b at the end: $(ep_import dc-b | tr '\n' ' ')"
    echo "state: $("$HERE/drc.sh" state)"
    log "bring dc-a back"
    docker start "cattleset-dc-a-control-plane" >/dev/null
    local t=$SECONDS
    until k dc-a --request-timeout=3s get --raw /readyz >/dev/null 2>&1; do sleep 2; done
    echo "dc-a API server ready after $((SECONDS - t)) s"
    wait_for "dc-a pods Running" 400 bash -c "[[ \$(kubectl --context kind-cattleset-dc-a get pods -A --no-headers | grep -vc -E 'Running|Completed') == 0 ]]" || true
    k dc-a -n db label pod -l app=orders-db role=standby --overwrite >/dev/null 2>&1 || true
    echo "after $((SECONDS - t)) s: ServiceImport on dc-b: $(ep_import dc-b | tr '\n' ' '); slice gateway: $(k dc-a -n kubeslice-system get slicegateway -o jsonpath='{.items[0].status.gatewayPodStatus[*].peerPodStatus}' 2>/dev/null | head -c 100)"
    sleep 60
    echo "60 s later: ServiceImport on dc-b: $(ep_import dc-b | tr '\n' ' ')"
    unset SRCS
}

phase_failback() {
    log "fail back to dc-a under load (planned switchover dc-b to dc-a)"
    move_slice failback dc-a
}

for p in "$@"; do "phase_$p" 2>&1 | grep -v Warning | tee -a "$OUT/$p.log"; done
