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

# Case 05, design/05-mutual-dr.md: two applications over two databases, orders-api primary in dc-a and
# ledger-api primary in dc-b. What is specific here: each Member is the standby of the other's application
# with a different count (orders 6 and 3, ledger 4 and 2), the loss of dc-a moves orders and leaves ledger
# alone (it keeps answering from dc-b throughout), the survivor then carries both (6 + 4 = 10 pods), and
# orders fails back without ledger moving.

CASE_PLAYED="The Gateway and k8gb controllers are not installed (08 runs them). There are two played databases (orders-db primary in dc-a, ledger-db primary in dc-b) and two played FailoverGroup pairs. A client is a pod in each Member that calls a herd's Service in its own Member."
CASE_NOT_COVERED="two herds sharing a synced object across a ManifestWork (the label shows the last writer: a documented limit); what DNS and a Gateway do with the Gslbs."
CASE_PAIRS="orders-db:orders-app:dc-a ledger-db:ledger-app:dc-b"
CASE_GSLB=1
REACH=local

herd_orders() {
    use_herd apps orders-api orders-db orders-app
    AP_ACTIVE=6 AP_STANDBY=3
}
herd_ledger() {
    use_herd apps ledger-api ledger-db ledger-app
    AP_ACTIVE=4 AP_STANDBY=2
}

case_run() {
    phase "the second database: ledger-db, primary in dc-b"
    extra_db ledger-db dc-b
    phase "deploy design/manifests/05-mutual-dr"
    deploy_design 05-mutual-dr
    herd_orders
    drc app-status
    herd_ledger
    drc app-status

    herd_orders
    ap_steady dc-a
    herd_ledger
    ap_steady dc-b
    assert_eq "orders keeps its standby of 3 in dc-b (warm), ledger its standby of 2 in dc-a" "$(herd_orders && live_replicas dc-b) $(herd_ledger && live_replicas dc-a)" "3 2"

    herd_orders
    ap_planned dc-a dc-b
    herd_ledger
    assert "ledger is untouched by the planned switchover of orders: still served by dc-b only" serving_is dc-b
    herd_orders
    ap_planned dc-b dc-a

    # The loss of dc-a while ledger is under load in dc-b: it must not notice.
    herd_ledger
    export SRCS=dc-b
    clients_start ledger-during-kill
    local ledger_pids=("${LOOP_PIDS[@]}")
    unset SRCS
    local k0
    k0=$(ms)
    herd_orders
    ap_kill dc-a dc-b
    herd_ledger
    LOOP_PIDS=("${ledger_pids[@]}")
    loops_stop
    local f total okn
    f=$(client_files ledger-during-kill | head -1)
    total=$(loop_total "$f" "$k0")
    okn=$(loop_count "$f" "$(SITE_OF dc-b)" "$k0")
    ((total >= 100)) || die "the ledger client made only $total requests while orders failed over"
    ((okn * 100 / total >= REQ_OK_RATIO)) || die "ledger-api was answered $okn of $total times while dc-a was lost and orders failed over: it must not notice"
    ok "ledger-api, untouched, was answered by dc-b $okn of $total times while dc-a was lost and orders failed over"
    assert "ledger is still served by dc-b only" serving_is dc-b
    assert_eq "ledger-api in dc-b is still rendered with its 4 replicas" "$(rendered_replicas dc-b)" 4
    herd_orders
    assert_eq "the survivor carries both applications: pods rendered in dc-b (orders 6 + ledger 4)" "$(($(rendered_replicas dc-b) + $(herd_ledger && rendered_replicas dc-b)))" 10
    eventually "orders-api has its 6 pods Available in dc-b" "$T_POD" available_ge dc-b 6
    herd_ledger
    eventually "ledger-api has its 4 pods Available in dc-b" "$T_POD" available_ge dc-b 4

    herd_orders
    ap_restore dc-a dc-b
    herd_ledger
    expect_state dc-b
    herd_orders
    ap_planned dc-b dc-a
    herd_ledger
    expect_state dc-b
}
