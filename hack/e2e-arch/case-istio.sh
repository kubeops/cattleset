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

# Case 06, design/06-istio.md: one herd over an Istio 1.32 multi-primary, multi-network mesh across dc-a and dc-b,
# callers in both Members and through each Member's ingress gateway. What is specific here: callers in the standby's
# Member reach the open site across the east-west gateway and nobody reaches the closed one, CattleSet renders the
# DestinationRule with outlier detection (the object whose absence left one request in three failing after a
# Member was lost), that rule reaches the callers' sidecars, the sidecar of the herd's pods is the user's, and the
# database path stays closed to a standby pod while the database namespace is out of the mesh.

CASE_PLAYED="Istio is real: istiod in each Member, east-west gateways, remote secrets, an ingress gateway per Member routing orders-api.example.com, and an in-mesh client per Member. The ingress loops run from the host through each Member's gateway address."
CASE_NOT_COVERED="locality load balancing and the injected-database leak of design/06 (hack/mesh-lab/checks-istio.sh dbleak, locality); losing dc-b with the hub on it (two-cluster layout)."
AP_ACTIVE=2 AP_STANDBY=2
CASE_GSLB=0
REACH=all
MESH_ONLY= # the ingress loops run too
# After the loss of a Member Istio keeps trying the dead east-west gateway address of dc-a: about half of the requests of
# the callers in dc-b take about 1 s (the connect timeout of the DestinationRule) and are retried to a live endpoint, for
# minutes, although the outlier detection of the rule is there (measured here, not stated in design/06, which counts
# errors). A loop that waits for each answer then makes 8 to 20 requests in the 12 s window instead of 100: the
# percentage is judged on at least 8.
CHECK_MIN_REQUESTS=8

# istio_rule_is DC: the DestinationRule CattleSet rendered into the Member
istio_rule_is() {
    k "$1" --request-timeout=10s -n orders get destinationrule.networking.istio.io orders-api -o json |
        jq -e '.spec.host == "orders-api.orders.svc.cluster.local" and (.spec.exportTo == ["*"])
            and .spec.trafficPolicy.outlierDetection.consecutive5xxErrors == 1
            and .spec.trafficPolicy.outlierDetection.consecutiveGatewayErrors == 1
            and .spec.trafficPolicy.outlierDetection.interval == "1s"
            and .spec.trafficPolicy.outlierDetection.baseEjectionTime == "30s"
            and .spec.trafficPolicy.connectionPool.tcp.connectTimeout == "1s"' >/dev/null
}
# proxy_has_rule DC NS DEPLOY: the sidecar of that workload has outlier detection on the herd's outbound cluster
proxy_has_rule() {
    local pod
    pod=$(k "$1" -n "$2" get pod -l "$3" -o name | head -1)
    istioctl --context "kind-${PFX}$1" proxy-config cluster "${pod#pod/}.$2" --fqdn orders-api.orders.svc.cluster.local --port 80 -o json |
        jq -e '.[0].outlierDetection.consecutive5xx == 1' >/dev/null
}
# app_call DC QUERY: the herd's pod in DC calls its own endpoint, which writes to the database behind DB_HOST
app_call() {
    local pod
    pod=$(k "$1" -n orders get pod -l app=orders-api -o name | head -1)
    k "$1" -n orders exec "$pod" -c api -- curl -s -m 8 "http://127.0.0.1:8080/cgi-bin/orders?$2" 2>&1 | head -2 | tr '\n' ' '
}
db_write_fails() { [[ $(app_call "$1" write) != *"wrote id="* ]]; }
db_write_works() { [[ $(app_call "$1" write) == *"wrote id="*"site=$(SITE_OF "$1")"* ]]; }

case_run() {
    ingress_ips
    phase "deploy design/manifests/06-istio (the mesh objects of 20-mesh.yaml are on each Member already)"
    deploy_design 06-istio 00-data-tier.yaml 10-application.yaml
    use_herd orders orders-api
    drc app-status

    phase "what is specific to Istio: the rule, the callers' proxies, the sidecar, the database path"
    for dc in dc-a dc-b; do
        eventually "$dc: CattleSet rendered the DestinationRule with outlier detection and a 1 s connect timeout" "$T_HUB" istio_rule_is "$dc"
    done
    eventually "the herd's pods have a sidecar (the template's own label asks for it) in dc-a" "$T_POD" \
        bash -c "kubectl --context kind-${PFX}dc-a -n orders get pod -l app=orders-api -o json | jq -e '[.items[].spec | (.containers + (.initContainers // []))[].name] | index(\"istio-proxy\") != null'"
    eventually "the in-mesh client of dc-b has outlier detection on the herd's cluster in its sidecar" "$T_HUB" proxy_has_rule dc-b client app=client
    eventually "the ingress gateway of dc-b has it too" "$T_HUB" proxy_has_rule dc-b istio-ingress istio=ingress
    eventually "the herd is up in dc-a" "$T_POD" available_ge dc-a 2
    eventually "the standby is up in dc-b" "$T_POD" available_ge dc-b 2
    assert "the database namespace is not in the mesh: the database pod in dc-a has no sidecar" \
        bash -c "kubectl --context kind-${PFX}dc-a -n db get pod -l app=orders-db -o json | jq -e '[.items[].spec | (.containers + (.initContainers // []))[].name] | index(\"istio-proxy\") == null'"
    eventually "the standby's pod cannot write to the database (the closed site's database Service has no endpoint)" "$T_GATE" db_write_fails dc-b
    eventually "the primary's pod can write to its database" "$T_GATE" db_write_works dc-a

    ap_lifecycle

    phase "after the lifecycle the database path is the same: the active site writes, the standby does not"
    eventually "dc-a (active again) writes" "$T_GATE" db_write_works dc-a
    eventually "dc-b (standby again) cannot" "$T_GATE" db_write_fails dc-b
}
