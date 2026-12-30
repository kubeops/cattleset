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

# Case 02, design/02-warm-standby.md: a small copy runs in the standby DC and its autoscaler's floor
# follows the posture. What is specific here: 6 pods in the active site and 2 in the standby, a
# HorizontalPodAutoscaler per site whose floor is 6 where the herd serves and 2 where it waits, and a
# promoted standby that starts growing when the database's Lease moves, before the database is writable.

CASE_PLAYED="The Gateway and k8gb controllers are not installed (08 runs them); there is no metrics-server, so the autoscaler holds a site at its floor and is never asked to scale on load. A client is a pod in each Member that calls the herd's Service in its own Member."
CASE_NOT_COVERED="CPU driven scaling (needs metrics-server on the Member); what DNS and a Gateway do with the Gslb (case k8gb-gslb)."
AP_ACTIVE=6 AP_STANDBY=2
AP_HPA=1 AP_FLOOR_ACTIVE=6 AP_FLOOR_STANDBY=2
CASE_GSLB=1
REACH=local

case_run() {
    phase "deploy design/manifests/02-warm-standby"
    deploy_design 02-warm-standby
    use_herd orders orders-api
    drc app-status
    eventually "the active site runs its 6 pods in dc-a" "$T_POD" available_ge dc-a 6
    eventually "the warm standby runs 2 pods in dc-b although its gate is closed" "$T_POD" available_ge dc-b 2
    assert_eq "minReadyReplicas the herd needs before a site is admitted" "$H_MINREADY" 2
    ap_lifecycle
}
