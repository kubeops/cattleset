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

# A request loop. Prints one line per request: START_MS HTTP_CODE SITE POD DURATION_MS
# (SITE and POD are what /cgi-bin/orders answers; both are "-" on an error). It is run
# on the host or, fed to bash in a client pod, inside the mesh:
#
#   LOOP_HOST=orders-api.example.com hack/mesh-lab/loop.sh URL SECONDS [INTERVAL_SECONDS]
#   kubectl exec -i deploy/client -c c -- bash -s URL SECONDS 0.1 < hack/mesh-lab/loop.sh

url=$1
dur=$2
gap=${3:-0.1}
end=$((SECONDS + dur))
# LOOP_RR=HOSTNAME: a client that resolves HOSTNAME (once a second) and picks one of the
# addresses at random, as a client with round-robin DNS does. With LOOP_FIRST=1 it always
# takes the first address, as curl does (the loop resolves by itself because curl's own
# lookups against the slice DNS stub were unreliable in the lab).
while ((SECONDS < end)); do
    target=$url
    if [[ -n ${LOOP_RR:-} ]]; then
        # resolved once a second: the slice DNS stub in a pod struggles with a query per request
        if [[ ${EPOCHSECONDS:-0} != "${resolved:-}" ]]; then
            # a lookup that hangs or fails keeps the last answer: a dead Member must not stall the loop
            mapfile -t fresh < <(timeout 2 getent ahostsv4 "$LOOP_RR" | awk '!seen[$1]++ {print $1}')
            [[ ${#fresh[@]} -gt 0 ]] && ips=("${fresh[@]}")
            resolved=$EPOCHSECONDS
        fi
        if [[ ${#ips[@]} -gt 0 ]]; then
            idx=0
            [[ -n ${LOOP_FIRST:-} ]] || idx=$((RANDOM % ${#ips[@]}))
            target=${url/$LOOP_RR/${ips[$idx]}}
        fi
    fi
    t0=${EPOCHREALTIME/./}
    t0=${t0:0:${#t0}-3}
    body=$(curl -s -m 2 ${LOOP_IPV4:+-4} ${LOOP_HOST:+-H "Host: $LOOP_HOST"} -w ' %{http_code}' "$target" 2>/dev/null)
    t1=${EPOCHREALTIME/./}
    t1=${t1:0:${#t1}-3}
    code=${body##* }
    site=-
    pod=-
    if [[ $code == 200 ]]; then
        site=$(sed -n 's/.*site=\([^ ]*\).*/\1/p' <<<"$body")
        pod=$(sed -n 's/.*pod=\([^ ]*\).*/\1/p' <<<"$body")
    fi
    echo "$t0 $code $site $pod $((t1 - t0))"
    sleep "$gap"
done
