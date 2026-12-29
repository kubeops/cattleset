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

# Case 07, design/07-kubeslice.md: one herd on a KubeSlice 1.5 slice (Calico, one slice over the namespace orders)
# across dc-a and dc-b. What is specific here: the ServiceExport the design ships selects the pods by
# apps.k8s.appscode.com/serving=true as well as the application label, so the slice's ServiceImport lists only the
# open site's pods (a ServiceExport that selects the label alone bypasses the gate: the control below shows it),
# the database namespace stays off the slice, and a standby pod cannot write to the database.
#
# Three kinds of caller per Member: the herd's own Service name (a Service of the Member), and the slice name
# orders-api.orders.svc.slice.local, once taking the first address and once picking at random. The slice's DNS
# follows the ServiceImport slowly and unevenly (the callers were still answered by the closed site up to 78 s after
# a move in the lab): during a move the slice-name callers are not judged, and the ServiceImport itself must follow.

CASE_PLAYED="KubeSlice is real (controller on the hub, a worker and slice gateway per Member, Calico as the CNI). The clients are pods in the namespace orders of each Member, which is on the slice."
CASE_NOT_COVERED="the gate agent being down (fail-static: design/07 'The gate agent of a Member is down'); a ServiceExport of the database; slice-name callers during a move, and after the loss of a Member (the slice keeps a dead Member's endpoints, a documented limit)."
AP_ACTIVE=2 AP_STANDBY=2
CASE_GSLB=0
REACH=local
SLICE_HOST=orders-api.orders.svc.slice.local
LOOP_IPV4=1 # the slice DNS answers A only and drops AAAA, so a client that asks for both waits 2 s

# the three callers. loops resets LOOP_PIDS, so the three runs are gathered.
clients_start() {
    local pids=() name=$1
    export CLIENT_NS=orders MESH_ONLY=1 LOOP_IPV4=1
    LOOP_FIRST=1 LOOP_RR=$SLICE_HOST CLIENT_DEPLOY=client APP_URL=http://$SLICE_HOST:8080/cgi-bin/orders loops "$name-def" "$LOAD_MAX" 0.1
    pids+=("${LOOP_PIDS[@]}")
    LOOP_FIRST= LOOP_RR=$SLICE_HOST CLIENT_DEPLOY=client-rr APP_URL=http://$SLICE_HOST:8080/cgi-bin/orders loops "$name-rr" "$LOAD_MAX" 0.1
    pids+=("${LOOP_PIDS[@]}")
    LOOP_FIRST=1 LOOP_RR=orders-api.orders.svc.cluster.local CLIENT_DEPLOY=client-local APP_URL=http://orders-api.orders.svc.cluster.local/cgi-bin/orders loops "$name-loc" "$LOAD_MAX" 0.1
    pids+=("${LOOP_PIDS[@]}")
    LOOP_PIDS=("${pids[@]}")
}
client_files() { ls "$OUT/$1"-def-mesh-*.txt "$OUT/$1"-rr-mesh-*.txt "$OUT/$1"-loc-mesh-*.txt 2>/dev/null || true; }
client_rule() {
    local src=${1##*-dc-}
    src=dc-${src%.txt}
    if [[ $1 == *-loc-mesh-* ]]; then
        if [[ $src == "$2" ]]; then echo serve; else echo deny; fi
    elif [[ $CHECK_PHASE == steady ]]; then
        echo serve
    else
        echo skip
    fi
}

slice_clients() {
    local dc name
    for dc in dc-a dc-b; do
        for name in client client-rr client-local; do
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
        done
    done
    for dc in dc-a dc-b; do
        eventually "$dc: the three clients on the slice are Available" "$T_POD" \
            bash -c "kubectl --context kind-${PFX}$dc -n orders get deploy client client-rr client-local -o json | jq -e '[.items[].status.availableReplicas] | all(. == 1)'"
    done
}

# slice_import_is DC...: the ServiceImport on dc-b lists exactly the pods of the Members named, one endpoint per pod
slice_import_is() {
    local want
    want=$(printf '%s\n' "$@" | sort | uniq -c | awk '{printf "%s:%s ", $2, $1 * 2}') # two pods per Member
    [[ $(k dc-b -n orders get svcim orders-api -o json | jq -r '[.status.endpoints[]?.clusterId] | group_by(.) | map("\(.[0]):\(length)") | sort | join(" ")') == "${want% }" ]]
}
export_selector() { # both|serving
    local dc extra=""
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
}
app_call() {
    local pod
    pod=$(k "$1" -n orders get pod -l app=orders-api -o name | head -1)
    k "$1" -n orders exec "$pod" -c api -- curl -s -m 8 "http://127.0.0.1:8080/cgi-bin/orders?$2" 2>&1 | head -2 | tr '\n' ' '
}
db_write_fails() { [[ $(app_call "$1" write) != *"wrote id="* ]]; }
db_write_works() { [[ $(app_call "$1" write) == *"wrote id="*"site=$(SITE_OF "$1")"* ]]; }

# slice_name_answers DC SITE_DC: a request by the slice name, from a client in DC, is answered by the site of SITE_DC
slice_name_answers() {
    [[ $(k "$1" -n orders exec deploy/client -c c -- curl -s -4 -m 3 "http://$SLICE_HOST:8080/cgi-bin/orders" 2>/dev/null) == *"site=$(SITE_OF "$2")"* ]]
}
# After a move the ServiceImport must list the new open site's pods and no others (the slice follows the serving label
# in 19 to 43 s here), and then the slice name, from a client of either Member, must lead to the new site: until it
# does, those clients are not judged (CHECK_PHASE=move), because the slice's DNS follows the ServiceImport slowly and
# unevenly (design/07 measured answers from the closed site up to 78 s after a move).
ap_after_move() {
    eventually "the ServiceImport lists only $1's pods" "$T_SLICE" slice_import_is "$1"
    local dc
    for dc in dc-a dc-b; do
        eventually "a request by the slice name from $dc is answered by $1" "$T_SLICE" slice_name_answers "$dc" "$1"
    done
}

case_run() {
    phase "deploy design/manifests/07-kubeslice (the application first, then the platform team's ServiceExport on each Member)"
    deploy_design 07-kubeslice 00-data-tier.yaml 10-application.yaml
    use_herd orders orders-api
    drc app-status
    for dc in dc-a dc-b; do
        eventually "$dc: the namespace orders exists and is on the slice" "$T_POD" \
            bash -c "kubectl --context kind-${PFX}$dc get ns orders -o json | jq -e '.metadata.labels[\"kubeslice.io/slice\"] == \"demo\"'"
    done
    for dc in dc-a dc-b; do k "$dc" apply -f "$ROOT/design/manifests/07-kubeslice/20-slice.yaml" >/dev/null; done
    ok "design/manifests/07-kubeslice/20-slice.yaml applied on both Members"
    eventually "the herd is up in dc-a" "$T_POD" available_ge dc-a 2
    eventually "the standby is up in dc-b" "$T_POD" available_ge dc-b 2
    slice_clients

    phase "what is specific to KubeSlice: the export selector"
    for dc in dc-a dc-b; do
        assert "$dc: the design's ServiceExport selects the application label and apps.k8s.appscode.com/serving=true" \
            bash -c "kubectl --context kind-${PFX}$dc -n orders get serviceexport orders-api -o json | jq -e '.spec.selector.matchLabels == {\"app\": \"orders-api\", \"apps.k8s.appscode.com/serving\": \"true\"}'"
    done
    eventually "the ServiceImport in dc-b lists only dc-a's two pods (the open site)" "$T_SLICE" slice_import_is dc-a
    ap_steady dc-a
    assert "the database namespace is off the slice: the slice injected nothing into the database pod" \
        bash -c "kubectl --context kind-${PFX}dc-a -n db get pod -l app=orders-db -o json | jq -e '[.items[].spec | (.containers + (.initContainers // []))[].name] | map(select(startswith(\"cmd-nsc\"))) | length == 0'"
    eventually "the standby's pod cannot write to the database (the closed site's database Service has no endpoint)" "$T_GATE" db_write_fails dc-b
    eventually "the primary's pod can write to its database" "$T_GATE" db_write_works dc-a

    phase "control: a ServiceExport that selects the application label alone bypasses the gate"
    export_selector both
    eventually "the ServiceImport now lists the closed site's pods too (dc-a and dc-b)" "$T_SLICE" slice_import_is dc-a dc-b
    export_selector serving
    eventually "with the serving label in the selector the ServiceImport lists only dc-a's pods again" "$T_SLICE" slice_import_is dc-a

    ap_lifecycle
}
