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

# Prints, every 0.5 s, the time (ms) and the next hops the router holds for the shared
# address, so a run can say when a Member's route was withdrawn and when another's
# appeared:   hack/traffic-lab/anycast/routes.sh SECONDS > routes.txt

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../env.sh"
VIP=${VIP:-10.200.0.10}
end=$((SECONDS + ${1:-150}))
while ((SECONDS < end)); do
    t=${EPOCHREALTIME/./}
    hops=$(docker exec cattleset-traffic-lab-router vtysh -c "show ip route $VIP/32" 2>/dev/null | grep -oE '^ +\* 172\.31\.0\.[0-9]+' | tr -d '* ' | sort -u | tr '\n' ' ' || true)
    echo "${t:0:${#t}-3} ${hops:-none}"
    sleep 0.5
done
