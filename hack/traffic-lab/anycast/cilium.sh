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

# Cilium's BGP control plane on both Members of the traffic lab, peering with the FRR
# router: the platform's objects of design/manifests/09-anycast-bgp/cilium/20-cilium.yaml,
# with the one difference between the Members (localASN) applied, and the router's address
# (the manifest names the traffic lab's, 172.31.0.250; ROUTER_IP is the lab's own, the same by
# default). Needs a lab built with
# CNI_CILIUM=1 NO_METALLB=1 hack/traffic-lab/base.sh (Cilium is the CNI and replaces
# kube-proxy) and router.sh up.
#
#   hack/traffic-lab/anycast/cilium.sh

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../env.sh"
F=$ROOT/design/manifests/09-anycast-bgp/cilium/20-cilium.yaml
for dc in "${DCS[@]}"; do
    asn=64513
    [[ $dc == dc-b ]] && asn=64514
    sed -e "s/localASN: 64513/localASN: $asn/" -e "s/peerAddress: 172.31.0.250/peerAddress: $ROUTER_IP/" "$F" | k "$dc" apply -f - >/dev/null
done
for i in $(seq 1 30); do
    n=$(docker exec "$ROUTER" vtysh -c 'show bgp summary json' 2>/dev/null | jq '[.ipv4Unicast.peers[]? | select(.state == "Established")] | length' 2>/dev/null || echo 0)
    [[ ${n:-0} -ge 2 ]] && break
    sleep 3
done
docker exec "$ROUTER" vtysh -c 'show bgp summary' 2>/dev/null
