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

# Case 04, design/04-active-active.md, in its two variants. What is specific here: both sites are open at
# once (3 pods each of 6), nothing is ordered and no Lease is involved, the loss of a Member makes the
# survivor surge (100% of the lost share: 3 to 6 with an autoscaler floor of 6, stateless; 50% rounded up:
# 3 to 5, leaderless), the dead site is not rescaled by a hub that cannot see it, the surge is held until
# the returning Member serves at its base share, and over a leaderless database a Member whose local
# instance is gone is closed and gets no traffic.
#
# There is no planned switchover in this architecture: the design drains a Member with the GSLB.

CASE_PLAYED="No Lease and no database ordering is played (DRC_PAIRS=none): only the health Leases. The leaderless database is a PostgreSQL pod behind a Service named orders-cassandra in each Member, and the FailoverGroup of the data tier reports Cassandra members that are ready in both Members. A client is a pod in each Member that calls the herd's Service in its own Member."
CASE_NOT_COVERED="a planned switchover (none exists in active-active); consistency of a leaderless database; what DNS and a Gateway do with the Gslb."
CASE_PAIRS=none
REACH=local

# aa_clients_check NAME DC_LIST...: in a run where both Members were open throughout, a client is answered by its own site
# in at least REQ_OK_RATIO percent of its requests, and by no other.
aa_clients_check() {
    local name=$1 dc f total okn other
    shift
    for dc in "$@"; do
        f=$OUT/$name-mesh-$dc.txt
        total=$(loop_total "$f" 0)
        okn=$(loop_count "$f" "$(SITE_OF "$dc")" 0)
        other=$(loop_count "$f" "$(SITE_OF "$(other_dc "$dc")")" 0)
        ((total >= 100)) || die "$name: the client of $dc made only $total requests"
        ((okn * 100 / total >= REQ_OK_RATIO)) || die "$name: the client of $dc was answered by its own site $okn of $total times, want at least $REQ_OK_RATIO%"
        assert_eq "$name: answers to the client of $dc from the other Member's site" "$other" 0
        ok "$name: the client of $dc was answered by $dc $okn of $total times"
    done
}

# aa_expect REPLICAS_A REPLICAS_B FLOOR_A FLOOR_B DEAD: what the hub rendered, and what runs in the Members that are up
aa_expect() {
    local ra=$1 rb=$2 fa=$3 fb=$4 dead=${5:-} dc
    eventually "dc-a is rendered with $ra replicas" "$T_HUB" rendered_is dc-a "$ra"
    eventually "dc-b is rendered with $rb replicas" "$T_HUB" rendered_is dc-b "$rb"
    if ((AP_HPA == 1)); then
        eventually "the HPA floor rendered for dc-a is $fa" "$T_HUB" hpa_floor_is dc-a "$fa"
        eventually "the HPA floor rendered for dc-b is $fb" "$T_HUB" hpa_floor_is dc-b "$fb"
    fi
    for dc in dc-a dc-b; do
        [[ $dc == "$dead" ]] && continue
        if [[ $dc == dc-a ]]; then want=$ra; else want=$rb; fi
        eventually "$dc: $want pods are Available" "$T_POD" available_ge "$dc" "$want"
    done
}

# aa_lifecycle SURGE_A_LOST: steady, the loss of dc-a, and its return
aa_lifecycle() {
    local lost=$1 name tk first
    phase "steady state: both Members serve"
    eventually "the CattleSet derived the mode ActiveActive" "$T_HUB" derived_mode_is ActiveActive
    aa_expect 3 3 3 3
    eventually "status.servingDCs is [dc-a, dc-b]" "$T_FEEDBACK" serving_is dc-a dc-b
    name=steady-$H_CS
    clients_start "$name"
    sleep 25
    loops_stop
    aa_clients_check "$name" dc-a dc-b

    phase "loss of dc-a: its node is stopped under load from dc-b; nobody has to approve anything"
    export SRCS=dc-b
    name=kill-$H_CS
    clients_start "$name"
    sleep 10
    docker stop "${PFX}dc-a-control-plane" >/dev/null
    tk=$(ms)
    eventually "SitesHealthy is False: dc-a's health Lease expired" "$T_HEALTH" cond_is SitesHealthy False
    eventually "status.servingDCs is [dc-b]" "$T_FEEDBACK" serving_is dc-b
    eventually "dc-b is rendered with $lost replicas: the survivor surged" "$T_HUB" rendered_is dc-b "$lost"
    if ((AP_HPA == 1)); then eventually "the HPA floor rendered for dc-b is $lost" "$T_HUB" hpa_floor_is dc-b "$lost"; fi
    assert_eq "the dead site is not rescaled by a hub that cannot see it: dc-a is still rendered with its base 3" "$(rendered_replicas dc-a)" 3
    eventually "dc-b has $lost pods Available" "$T_POD" available_ge dc-b "$lost"
    sleep "$TAIL"
    loops_stop
    unset SRCS
    # There is no failover step: dc-b never stopped answering, whatever dc-a did.
    first=$OUT/$name-mesh-dc-b.txt
    local total okn
    total=$(loop_total "$first" 0)
    okn=$(loop_count "$first" "$(SITE_OF dc-b)" 0)
    ((total >= 100)) || die "the client of dc-b made only $total requests"
    ((okn * 100 / total >= REQ_OK_RATIO)) || die "the client of dc-b was answered $okn of $total times through the loss of dc-a: with no failover step it must keep being answered"
    ok "the client of dc-b was answered $okn of $total times through the loss of dc-a (no failover step)"
    assert_eq "answers from the lost site after it stopped" "$(loop_count "$first" "$(SITE_OF dc-a)" "$tk")" 0

    phase "dc-a returns: the surge is held until it serves at its base share, then released"
    docker start "${PFX}dc-a-control-plane" >/dev/null
    eventually "dc-a's API server answers" 180 k dc-a --request-timeout=3s get --raw /readyz
    surge_held_until_dc_a_serves "$lost"
    aa_expect 3 3 3 3
    eventually "status.servingDCs is [dc-a, dc-b] again" "$T_FEEDBACK" serving_is dc-a dc-b
    eventually "SitesHealthy is True again" "$T_HEALTH" cond_is SitesHealthy True
    # A Member that was stopped has its work agent wait for its leader election Lease before it applies or deletes
    # anything (T_AGENT): what follows (removing the herd, the next variant) needs it.
    eventually "dc-a's work agent has applied the latest generation of every ManifestWork kept for it" "$T_AGENT" work_synced dc-a
}

# The surge is dropped only once the returning Member serves: while dc-b is still rendered at $1, nothing to check; the
# moment it is rendered lower, dc-a must really have its 3 pods Available (the first release of the controller dropped it
# as soon as dc-a's health Lease was fresh, while dc-a was still starting).
surge_held_until_dc_a_serves() {
    local lost=$1 start=$SECONDS timeout r a
    timeout=$(scaled "$((T_FEEDBACK + T_POD))")
    while true; do
        r=$(rendered_replicas dc-b)
        a=$(live_available dc-a)
        a=${a:-0}
        if ((r < lost)); then
            ((a >= 3)) || die "the surge was released ($r) while dc-a had only $a pods Available: the survivor must carry the load until the returning Member serves"
            ok "dc-b's surge was released ($r) only once dc-a had $a pods Available, $((SECONDS - start))s after it started"
            return
        fi
        ((SECONDS - start <= timeout)) || die "the surge was never released after ${timeout}s"
        sleep 1
    done
}

# AA_VARIANTS selects the variants to run (a debugging aid: the two take about 15 minutes each)
AA_VARIANTS=${AA_VARIANTS:-"stateless leaderless"}

case_run() {
    if [[ " $AA_VARIANTS " == *" stateless "* ]]; then variant_stateless; fi
    if [[ " $AA_VARIANTS " == *" leaderless "* ]]; then variant_leaderless; fi
}

variant_stateless() {
    phase "variant stateless: deploy design/manifests/04-active-active/stateless"
    AP_HPA=1
    deploy_design 04-active-active/stateless
    use_herd catalog catalog-web
    eventually "the Service of the herd is in dc-a" "$T_HUB" svc_json dc-a
    assert_eq "no Service of the stateless herd is gated: it needs nothing to be open" "$(svc_json dc-a | jq -r '.metadata.annotations["apps.k8s.appscode.com/gate"] // "none"')" none
    aa_lifecycle 6
    remove_herd catalog catalog-web
}

variant_leaderless() {
    phase "variant leaderless: the data tier, then design/manifests/04-active-active/leaderless"
    AP_HPA=0
    standin_instances orders-cassandra
    deploy_design 04-active-active/leaderless 00-data-tier.yaml
    kh patch failovergroup orders-cassandra --subresource=status --type=merge -p "{\"status\":{\"phase\":\"Steady\",\"activeDC\":\"dc-a\",\"members\":[{\"apiGroup\":\"kubedb.com\",\"kind\":\"Cassandra\",\"namespace\":\"db\",\"name\":\"orders-cassandra\",\"dc\":\"dc-a\",\"ready\":true,\"observedAt\":\"$(now_sec)\"}]}}" >/dev/null
    deploy_design 04-active-active/leaderless 10-application.yaml
    use_herd orders orders-api orders-cassandra orders-app
    kh patch failovergroup orders-app --subresource=status --type=merge -p '{"status":{"phase":"Steady"}}' >/dev/null
    eventually "the herd is gated on the data tier: the Service of dc-a carries a gate" "$T_HUB" \
        bash -c "kubectl --context kind-${PFX}dc-a -n orders get svc orders-api -o json | jq -e '.metadata.annotations[\"apps.k8s.appscode.com/gate\"] | fromjson | .tiers[0].camp == \"LeaderlessGeoNative\"'"
    eventually "both gates are open: status.servingDCs is [dc-a, dc-b]" "$T_FEEDBACK" serving_is dc-a dc-b
    eventually "dc-a: 3 pods Available" "$T_POD" available_ge dc-a 3
    eventually "dc-b: 3 pods Available" "$T_POD" available_ge dc-b 3

    phase "leaderless: a Member whose local instance is gone is closed and gets no traffic"
    local b0
    b0=$(app_requests dc-b)
    k dc-b -n db scale deploy/orders-db --replicas=0 >/dev/null
    eventually "dc-b's gate closes and says why: NoInstanceHere" "$T_GATE" svc_reason_is dc-b NoInstanceHere
    eventually "dc-b's Service has no ready endpoint, its pods keep running closed" "$T_GATE" eps_is dc-b 0
    eventually "status.servingDCs is [dc-a]" "$T_FEEDBACK" serving_is dc-a
    clients_start closed-instance
    sleep 20
    loops_stop
    assert_eq "answers from dc-b's pods while its instance was gone" "$(loop_count "$OUT/closed-instance-mesh-dc-b.txt" any 0)" 0
    assert_eq "application requests dc-b's pods answered meanwhile" "$(($(app_requests dc-b) - b0))" 0
    k dc-b -n db scale deploy/orders-db --replicas=1 >/dev/null
    eventually "the instance is back: dc-b's gate opens again" "$T_POD" gate_open_ready dc-b
    eventually "status.servingDCs is [dc-a, dc-b]" "$T_FEEDBACK" serving_is dc-a dc-b
    # scaling the stand-in to 0 restarted nothing but its own pod: the herd's pods in dc-b were never touched
    assert_eq "the herd's pods in dc-b were not restarted" "$(k dc-b -n orders get pod -l app=orders-api -o json | jq '[.items[].status.containerStatuses[0].restartCount] | add')" 0

    AP_HPA=0
    aa_lifecycle 5
}
