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

# The router of the anycast labs: FRRouting 10.3.0 in a container on the lab network. It
# peers over eBGP with the nodes of both Members (dc-a AS 64513, dc-b AS 64514, itself 64512),
# keeps ECMP routes to what they advertise, and forwards. Two client containers behind it
# reach the shared address through it. Keepalive 3 s and hold time 9 s on every session,
# the shortest the providers' defaults allow without BFD.
#
#   hack/traffic-lab/anycast/router.sh up|down|routes
#
# Needs hack/traffic-lab/base.sh. The container needs CAP_NET_ADMIN and CAP_SYS_ADMIN
# for zebra, which is not --privileged and changes no sysctl of the host.

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../env.sh"
# ROUTER, ROUTER_IP, CLIENT_PFX, CLIENTS and VIP come from ../env.sh; hack/e2e-arch sets them (and FRR_IMAGE, to a digest) for its run.
FRR_IMAGE=${FRR_IMAGE:-quay.io/frrouting/frr:10.3.0}
CLIENT_IMAGE=$APP_IMAGE

node_ip() { docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "${PFX}$1-control-plane"; }

case ${1:-} in
    up)
        mkdir -p "$LAB/frr"
        cat >"$LAB/frr/daemons" <<CFG
bgpd=yes
ospfd=no
ospf6d=no
ripd=no
ripngd=no
isisd=no
pimd=no
ldpd=no
nhrpd=no
eigrpd=no
babeld=no
sharpd=no
pbrd=no
bfdd=no
fabricd=no
vrrpd=no
vtysh_enable=yes
zebra_options="  -A 127.0.0.1 -s 90000000"
bgpd_options="   -A 127.0.0.1"
CFG
        cat >"$LAB/frr/frr.conf" <<CFG
frr defaults traditional
hostname router
log stdout informational
!
router bgp 64512
 bgp router-id $ROUTER_IP
 no bgp ebgp-requires-policy
 no bgp network import-check
 bgp bestpath as-path multipath-relax
 neighbor $(node_ip dc-a) remote-as 64513
 neighbor $(node_ip dc-a) timers 3 9
 neighbor $(node_ip dc-b) remote-as 64514
 neighbor $(node_ip dc-b) timers 3 9
 !
 address-family ipv4 unicast
  neighbor $(node_ip dc-a) activate
  neighbor $(node_ip dc-b) activate
  maximum-paths 8
 exit-address-family
exit
!
CFG
        chmod 644 "$LAB/frr/daemons" "$LAB/frr/frr.conf"
        docker rm -f "$ROUTER" >/dev/null 2>&1 || true
        docker run -d --name "$ROUTER" --network "$NET" --ip "$ROUTER_IP" --cap-add NET_ADMIN --cap-add SYS_ADMIN \
            -v "$LAB/frr/daemons:/etc/frr/daemons:ro" -v "$LAB/frr/frr.conf:/etc/frr/frr.conf:ro" "$FRR_IMAGE" >/dev/null
        for i in $(seq 1 "$CLIENTS"); do
            docker rm -f "$CLIENT_PFX$i" >/dev/null 2>&1 || true
            docker run -d --name "$CLIENT_PFX$i" --network "$NET" --cap-add NET_ADMIN "$CLIENT_IMAGE" sleep infinity >/dev/null
            docker exec "$CLIENT_PFX$i" ip route add "$VIP/32" via "$ROUTER_IP"
        done
        echo "router $ROUTER_IP: ip_forward=$(docker exec "$ROUTER" cat /proc/sys/net/ipv4/ip_forward)"
        ;;
    down)
        for c in "$ROUTER" $(seq -f "$CLIENT_PFX%g" 1 "$CLIENTS"); do docker rm -f "$c" >/dev/null 2>&1 || true; done
        ;;
    routes)
        docker exec "$ROUTER" vtysh -c 'show bgp summary' -c "show ip route $VIP/32" 2>&1
        ;;
    *)
        echo "usage: router.sh up|down|routes" >&2
        exit 2
        ;;
esac
