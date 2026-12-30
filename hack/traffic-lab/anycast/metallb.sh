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

# MetalLB in BGP mode on both Members of the traffic lab, peering with the FRR router:
# the platform's objects of design/manifests/09-anycast-bgp/metallb/20-metallb.yaml, with
# the one difference between the Members (myASN) applied, and the router's address (the
# manifest names the traffic lab's, 172.31.0.250; ROUTER_IP is the lab's own, the same by
# default). The L2 pool the base created for the lab's other LoadBalancers stays.
#
#   hack/traffic-lab/anycast/metallb.sh      (after base.sh and router.sh up)

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../env.sh"
F=$ROOT/design/manifests/09-anycast-bgp/metallb/20-metallb.yaml
for dc in "${DCS[@]}"; do
    asn=64513
    [[ $dc == dc-b ]] && asn=64514
    sed -e "s/myASN: 64513/myASN: $asn/" -e "s/peerAddress: 172.31.0.250/peerAddress: $ROUTER_IP/" "$F" | k "$dc" apply -f - >/dev/null
done
for dc in "${DCS[@]}"; do
    wait_for "$dc: the BGP session with the router is established" 90 bash -c "kubectl --context kind-${PFX}$dc -n metallb-system logs ds/speaker -c speaker --tail=200 2>/dev/null | grep -q 'BGP session established'"
done
docker exec "$ROUTER" vtysh -c 'show bgp summary'
