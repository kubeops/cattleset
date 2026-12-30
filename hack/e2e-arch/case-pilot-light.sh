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

# Case 03, design/03-pilot-light.md: no pods in the standby DC until it is promoted, in the two
# variants of the manifests (plain, and with autoscaling). What is specific here: 0 pods in the
# standby, a promotion that starts 6 pods from nothing, a planned handoff that is withheld until the
# target has minReadyReplicas pods available, and a gate that has nothing to admit until they are up.

CASE_PLAYED="The Gateway and k8gb controllers are not installed (08 runs them); there is no metrics-server, so the autoscaler of the autoscaled variant holds a site at its floor. A client is a pod in each Member that calls the herd's Service in its own Member."
CASE_NOT_COVERED="the standby canary of a rollout (covered by the OCM test under -tags ocm); CPU driven scaling; what DNS and a Gateway do with the Gslb."
AP_ACTIVE=6 AP_STANDBY=0
AP_COLD=1
CASE_GSLB=1
REACH=local

case_run() {
    phase "variant plain: deploy design/manifests/03-pilot-light/plain"
    AP_HPA=0 AP_FLOOR_ACTIVE=-1 AP_FLOOR_STANDBY=-1
    deploy_design 03-pilot-light/plain
    use_herd orders orders-api
    drc app-status
    eventually "the active site runs its 6 pods in dc-a" "$T_POD" available_ge dc-a 6
    assert_eq "the pilot light has no pod in dc-b" "$(live_replicas dc-b)" 0
    assert_eq "minReadyReplicas the target needs before the handoff" "$H_MINREADY" 3
    ap_lifecycle

    phase "variant autoscaled: the herd is deleted, then design/manifests/03-pilot-light/autoscaled is deployed"
    remove_herd orders orders-api
    AP_HPA=1 AP_FLOOR_ACTIVE=6 AP_FLOOR_STANDBY=-1
    deploy_design 03-pilot-light/autoscaled
    use_herd orders orders-api
    drc app-status
    eventually "the active site runs its 6 pods in dc-a" "$T_POD" available_ge dc-a 6
    assert_eq "the pilot light has no pod in dc-b" "$(live_replicas dc-b)" 0
    # The first variant exercised every move; this one runs the steady state, the loss of dc-a (a promotion with an
    # autoscaler, the case the first release of the controller got wrong: the autoscaler read a site at 0 as
    # "scaling disabled" and never grew it) and the failback.
    ap_steady
    ap_kill dc-a dc-b
    ap_restore dc-a dc-b
    ap_planned dc-b dc-a
}
