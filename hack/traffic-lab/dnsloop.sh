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

# A client of a GSLB name: one line per request, START_MS HTTP_CODE SITE POD DURATION_MS ADDRESS
# (the first five columns are hack/mesh-lab/loop.sh's, so analyze.sh reads it). Every
# request asks the recursive resolver of the lab (, which caches by TTL), then
# connects to the address it was given with the host name in the Host header.
#
#   RESOLVER=172.31.0.54 hack/traffic-lab/dnsloop.sh HOST SECONDS [INTERVAL_SECONDS]
#
# With PINNED=1 the client resolves once and keeps the address (a client that ignores
# the TTL, such as a long-lived connection pool).

host=$1
dur=$2
gap=${3:-0.1}
resolver=${RESOLVER:-${RESOLVER_IP:-172.31.0.54}}
end=$((SECONDS + dur))
pinned_ip=
while ((SECONDS < end)); do
    t0=${EPOCHREALTIME/./}
    t0=${t0:0:${#t0}-3}
    ip=$pinned_ip
    if [[ -z $ip ]]; then
        ip=$(dig +short +time=2 +tries=1 "@$resolver" "$host" A 2>/dev/null | grep -m1 -E '^[0-9.]+$' || true)
        [[ -n ${PINNED:-} && -n $ip ]] && pinned_ip=$ip
    fi
    code=000
    body=
    if [[ -n $ip ]]; then
        body=$(curl -s -m 2 -H "Host: $host" -w ' %{http_code}' "http://$ip/cgi-bin/orders" 2>/dev/null || true)
        code=${body##* }
    else
        ip=-
        code=NXD
    fi
    t1=${EPOCHREALTIME/./}
    t1=${t1:0:${#t1}-3}
    site=-
    pod=-
    if [[ $code == 200 ]]; then
        site=$(sed -n 's/.*site=\([^ ]*\).*/\1/p' <<<"$body")
        pod=$(sed -n 's/.*pod=\([^ ]*\).*/\1/p' <<<"$body")
    fi
    echo "$t0 $code $site $pod $((t1 - t0)) $ip"
    sleep "$gap"
done
