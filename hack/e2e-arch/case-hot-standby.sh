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

# Case 01, design/01-hot-standby.md: a full copy of the herd runs in the standby DC, closed by
# the gate. What is specific here: the standby really runs 6 pods (the failover is the database's
# time, nothing scales), and the Gslb follows the Lease holder.

CASE_PLAYED="The Gateway and k8gb controllers are not installed (08 runs them): the rendered Gslb and HTTPRoute are validated by the real CRDs only, and a client is a pod in each Member that calls the herd's Service in its own Member."
CASE_NOT_COVERED="what DNS and a Gateway do with the Gslb (case k8gb-gslb); the rollout canary on the standby."
AP_ACTIVE=6 AP_STANDBY=6
CASE_GSLB=1
REACH=local

case_run() {
    phase "deploy design/manifests/01-hot-standby"
    deploy_design 01-hot-standby
    use_herd orders orders-api
    drc app-status
    eventually "the hot standby runs its full copy: 6 pods Available in dc-b although its gate is closed" "$T_POD" available_is dc-b 6
    eventually "the active site runs its 6 pods in dc-a" "$T_POD" available_is dc-a 6
    ap_lifecycle
}
