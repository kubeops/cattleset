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

# The upgrade of a herd whose sites hold a Gslb of the legacy k8gb group (k8gb.absa.oss),
# rendered by the previous CattleSet release, while the OCM work agent keeps applying the
# traffic ManifestWork. Needs hack/traffic-lab/k8gb/up.sh; builds both controllers.
#
#   OLD_BIN=/path/to/previous/cattleset NEW_BIN=/path/to/this/cattleset hack/traffic-lab/k8gb/migrate.sh
#
# 1. the previous controller renders the herd (legacy Gslb in both sites, DNS answers)
# 2. a client resolves the name continuously
# 3. the controller is replaced by this tree's build
# 4. what happens to the two Gslb objects, the DNSEndpoint and the answers is recorded

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../env.sh"
STACK=k8gb-migrate
source "$TL/lib.sh"
: "${OLD_BIN:?path of the previous controller binary}" "${NEW_BIN:?path of the controller binary of this tree}"
HOST=orders-api.cloud.example.com

image() { # TAG BIN
    local d
    d=$(mktemp -d)
    cp "$2" "$d/cattleset"
    printf 'FROM scratch\nCOPY cattleset /cattleset\nUSER 65532:65532\nENTRYPOINT ["/cattleset"]\n' >"$d/Dockerfile"
    docker build -q -t "$1" "$d" >/dev/null
    kind load docker-image "$1" --name "${PFX}$HUBDC" >/dev/null
    rm -rf "$d"
}
use() { # TAG
    kh -n cattleset-system set image deploy/cattleset "*=$1" >/dev/null
    kh -n cattleset-system rollout status deploy/cattleset --timeout=120s >/dev/null
}
gslbs() { # DC: both groups, with the migration labels
    k "$1" -n orders get gslb.k8gb.absa.oss,gslb.k8gb.io -o json 2>/dev/null |
        jq -r '.items[] | "    " + .apiVersion + " " + .metadata.name + " finalizers=" + ((.metadata.finalizers // []) | join(",")) + " labels=" + ((.metadata.labels // {}) | with_entries(select(.key|startswith("k8gb"))) | tostring)'
}

log "remove the herd and install the previous controller"
kh -n orders delete cattleset orders-api --ignore-not-found --wait=true >/dev/null
sleep 10
image cattleset:old "$OLD_BIN"
image cattleset:new "$NEW_BIN"
use cattleset:old
"$ML/app.sh" 08-k8gb-gslb >/dev/null
wait_for "dc-a: a legacy Gslb" 120 bash -c "kubectl --context kind-${PFX}dc-a -n orders get gslb.k8gb.absa.oss orders-api"
wait_for "the name resolves to dc-a's Gateway" 120 bash -c "dig +short @172.31.0.54 $HOST | grep -q 172.31.255.10"
echo "before the upgrade:"
for dc in dc-a dc-b; do
    echo "  $dc"
    gslbs "$dc"
done
k dc-a -n orders get ingress 2>&1 | sed 's/^/  ingresses in dc-a: /'

log "the upgrade, under a client that resolves $HOST on every request"
clients() { "$TL/dnsloop.sh" "$HOST" "$1" 0.1 >"$OUT/migrate-resolving.txt" 2>/dev/null; }
clients 120 &
CL=$!
sleep 10
t0=$(ms)
use cattleset:new
echo "controller replaced at +$(($(ms) - t0)) ms of the upgrade"
for i in 1 2 3 4 5 6 7 8 9 10 11 12; do
    sleep 5
    echo "+$((i * 5)) s after the controller moved:"
    for dc in dc-a dc-b; do
        echo "  $dc"
        gslbs "$dc"
    done
done
wait "$CL" || true
analyze "$OUT/migrate-resolving.txt" migrate-resolving 5
kinds='[.spec.workload.manifests[] | .apiVersion + " " + .kind] | join(" ; ")'
echo "the traffic ManifestWork of dc-a now carries: $(kh -n dc-a get manifestwork cattleset-orders-orders-api-traffic -o json | jq -r "$kinds")"
echo "DNSEndpoint owners in dc-a: $(k dc-a -n orders get dnsendpoint orders-api -o json | jq -c '[.metadata.ownerReferences[] | .apiVersion + " " + .kind]')"
echo "k8gb errors in dc-a since the upgrade:"
k dc-a -n k8gb logs deploy/k8gb --since=150s | grep -i -E 'error|ERR' | grep -v 'zone_delegation' | cut -c1-220 | sort | uniq -c | sort -rn | head -8
