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

# Case 08, design/08-k8gb-gslb.md: one herd behind a k8gb Gslb and the Gateway API, on Envoy Gateway, with k8gb v1.1
# in both Members, a real edge DNS server (bind) that delegates cloud.example.com to the CoreDNS of both clusters,
# and a recursive resolver that follows the delegation and caches by TTL. What is specific here: what DNS answers.
# In steady state, after a planned move, after the loss of the serving Member and after the failback, the name
# resolves to the Gateway of the open site and to nothing else; the closed site's Gateway has no backend and answers
# 503; the Gslb is the canonical k8gb.io object that points at the HTTPRoute, and k8gb creates no Ingress.

CASE_PLAYED="Real: Envoy Gateway, k8gb with its CoreDNS in each Member, bind as the edge DNS and as the clients' resolver (containers on the lab network), MetalLB for the addresses. Clients are two request loops on the host: one asks the resolver on every request, one resolves once and keeps the address (a pooled connection that ignores the TTL)."
CASE_NOT_COVERED="the upgrade of a legacy-group Gslb (hack/traffic-lab/k8gb/migrate.sh needs the previous controller build); ExternalDNS (off, the NS and glue records are written by hand)."
AP_ACTIVE=2 AP_STANDBY=2
CASE_GSLB=1
REACH=local
GSLB_HOST=orders-api.cloud.example.com
T_RESOLVE=$T_DNS
# the name follows a move after k8gb's requeue and the TTL, and a resolver's cache: the first answer from the new site
# can come that much after the move began
CHECK_FIRST_EXTRA=$T_DNS

gateway_ip() { k "$1" -n gateway-infra get gateway public-gw -o jsonpath='{.status.addresses[0].value}'; }
# dns_answer: what the clients' resolver says the name is, sorted, as one line
dns_answer() { dig +short +time=3 +tries=1 "@$RESOLVER_IP" "$GSLB_HOST" A 2>/dev/null | grep -E '^[0-9.]+$' | sort | tr '\n' ' ' | sed 's/ $//'; }
dns_answer_is() { [[ $(dns_answer) == "$(gateway_ip "$1")" ]]; }
# core_dns_answer DC: what the CoreDNS of DC says directly
core_dns_answer() {
    local ip
    read -r -a ips <"$LAB/state/coredns-ips"
    if [[ $1 == dc-a ]]; then ip=${ips[0]}; else ip=${ips[1]}; fi
    dig +short +time=3 +tries=1 "@$ip" "$GSLB_HOST" A 2>/dev/null | grep -E '^[0-9.]+$' | sort | tr '\n' ' ' | sed 's/ $//'
}
core_dns_answers_is() { [[ $(core_dns_answer "$1") == "$(gateway_ip "$2")" ]]; }
# gateway_http DC: the status code the Gateway of DC gives the herd's host, asked directly
gateway_http() { curl -s -m 5 -o /dev/null -w '%{http_code}' -H "Host: $GSLB_HOST" "http://$(gateway_ip "$1")/cgi-bin/orders"; }
gateway_503() { [[ $(gateway_http "$1") == 503 ]]; }
gateway_200() { [[ $(gateway_http "$1") == 200 ]]; }
no_ingress() { [[ $(k "$1" -n orders get ingress -o name 2>/dev/null | wc -l) == 0 ]]; }

clients_start() { # NAME
    LOOP_PIDS=()
    "$ROOT/hack/traffic-lab/dnsloop.sh" "$GSLB_HOST" "$LOAD_MAX" 0.1 >"$OUT/$1-resolving.txt" 2>/dev/null &
    LOOP_PIDS+=($!)
    PINNED=1 "$ROOT/hack/traffic-lab/dnsloop.sh" "$GSLB_HOST" "$LOAD_MAX" 0.1 >"$OUT/$1-pinned.txt" 2>/dev/null &
    LOOP_PIDS+=($!)
}
client_files() { ls "$OUT/$1-resolving.txt" "$OUT/$1-pinned.txt" 2>/dev/null || true; }
# a client that resolves follows the move; one that keeps its address cannot, and must not be answered by the closed site
client_rule() { if [[ $1 == *-resolving.txt ]]; then echo serve; else echo deny; fi; }

ap_after_move() { eventually "the name resolves to $1's Gateway" "$T_RESOLVE" dns_answer_is "$1"; }
ap_after_kill() { eventually "the name resolves to $1's Gateway, the Member that serves" "$T_RESOLVE" dns_answer_is "$1"; }

case_run() {
    phase "deploy design/manifests/08-k8gb-gslb (the Gateway of 20-platform.yaml is on each Member already)"
    deploy_design 08-k8gb-gslb 00-data-tier.yaml 10-application.yaml
    use_herd orders orders-api
    drc app-status
    eventually "the herd is up in dc-a" "$T_POD" available_ge dc-a 2
    eventually "the standby is up in dc-b" "$T_POD" available_ge dc-b 2

    phase "what is specific to k8gb: what DNS answers, and what k8gb creates"
    eventually "the Gateway of dc-a answers 200 for the host (it is open)" "$T_RESOLVE" gateway_200 dc-a
    eventually "the Gateway of dc-b answers 503 for the host: its route has no backend (the site is closed)" "$T_RESOLVE" gateway_503 dc-b
    eventually "the resolver answers the name with dc-a's Gateway address ($(gateway_ip dc-a)) and no other" "$T_RESOLVE" dns_answer_is dc-a
    # dc-b's CoreDNS learns dc-a's address from dc-a's CoreDNS on k8gb's requeue, a few seconds after dc-a's does
    eventually "the CoreDNS of dc-a answers with the open site's address" "$T_DNS" core_dns_answers_is dc-a dc-a
    eventually "the CoreDNS of dc-b answers with the open site's address as well" "$T_DNS" core_dns_answers_is dc-b dc-a
    for dc in dc-a dc-b; do assert "$dc: k8gb created no Ingress (the Gslb points at the HTTPRoute)" no_ingress "$dc"; done

    ap_lifecycle

    phase "after the lifecycle the name is dc-a's again, and the closed Gateway still has no backend"
    eventually "the resolver answers with dc-a's Gateway" "$T_RESOLVE" dns_answer_is dc-a
    eventually "dc-b's Gateway answers 503" "$T_RESOLVE" gateway_503 dc-b
}
