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

# Case 09 with Cilium, design/09-anycast-bgp.md: the same herd and the same router as case anycast-metallb, with Cilium 1.19.12
# as the CNI of every cluster (kube-proxy replacement, BGP control plane v2) and as the BGP speaker; Cilium also hands out the
# address (LB IPAM). What is specific here, besides the router's view at every step (anycast.sh): the Service carries Cilium's
# address annotation and no other provider's; the webhook rejects what design 09 says it rejects under Cilium; and the premise of
# its rule against externalTrafficPolicy Cluster is measured: Cilium advertises a Cluster-policy address from a site that has no
# endpoint, so a closed site would attract traffic it drops.

CASE_PLAYED="Real: Cilium 1.19.12 as the CNI of every cluster, with kube-proxy replacement and the BGP control plane, advertising the address over BGP (the design's own CiliumLoadBalancerIPPool, CiliumBGPPeerConfig with hold time 9 s, CiliumBGPAdvertisement and CiliumBGPClusterConfig, with the Member's ASN and this lab's router address), FRRouting 10.3.0 as the router in a container on the lab network (eBGP to both nodes, ECMP, keepalive 3 s, hold time 9 s), two client containers behind the router, and a probe container per Member whose route for the address goes straight to that Member's node. The router is a container on the host's docker network, not a top-of-rack switch."
CASE_NOT_COVERED="a hardware router, BFD, IPv6, BGP authentication and graceful restart; several nodes per Member (kind has one); ActiveActive with anycast; losing dc-b with the hub on it (two-cluster layout); Cilium with BGP timers left at their defaults; MetalLB (case anycast-metallb)."
ANYCAST_PROVIDER=Cilium
ANYCAST_ANNOTATION=lbipam.cilium.io/ips
ANYCAST_OTHER=metallb.io/loadBalancerIPs
AP_ACTIVE=2 AP_STANDBY=2
CASE_GSLB=0
source "$E2E_DIR/anycast.sh"

# Design 09's limit, measured there and checked again here: under externalTrafficPolicy Cluster Cilium advertises the address from
# a node whatever its Service has behind it. CattleSet cannot be asked for Cluster (the webhook rejects it), so the closed site's
# Service is changed in the Member itself, for the length of the check, and put back.
cilium_policy_cluster() {
    phase "externalTrafficPolicy under Cilium: the webhook rejects Cluster, and the reason it gives holds"
    webhook_rejects "externalTrafficPolicy Cluster under Cilium" '{"spec":{"traffic":{"service":{"externalTrafficPolicy":"Cluster"}}}}' "Cilium advertises a Cluster-policy address from a site that has no endpoint"
    webhook_rejects "a MetalLB pool under Cilium" '{"spec":{"traffic":{"network":{"anycast":{"pool":"anycast"}}}}}' "pool names a MetalLB IPAddressPool"
    k dc-b -n orders patch svc orders-api --type=merge -p '{"spec":{"externalTrafficPolicy":"Cluster"}}' >/dev/null
    eventually "dc-b's Service has externalTrafficPolicy Cluster (changed in the Member, outside CattleSet)" "$T_GATE" svc_policy_is dc-b Cluster
    assert_eq "dc-b's Service has no ready endpoint" "$(ready_eps dc-b)" 0
    eventually "Cilium advertises the address from dc-b although its Service has no endpoint: the router hears it from both Members" "$T_BGP" router_hears_is dc-a dc-b
    k dc-b -n orders patch svc orders-api --type=merge -p '{"spec":{"externalTrafficPolicy":"Local"}}' >/dev/null
    eventually "dc-b's Service is back to externalTrafficPolicy Local" "$T_GATE" svc_policy_is dc-b Local
    eventually "with Local Cilium withdraws the address from dc-b again: the router hears dc-a only" "$T_BGP" router_hears_is dc-a
    router_shows dc-a dc-b up
}

case_run() {
    phase "deploy design/manifests/09-anycast-bgp/cilium (the BGP objects of 20-cilium.yaml are on each Member already)"
    deploy_design 09-anycast-bgp/cilium 00-data-tier.yaml 10-application.yaml
    use_herd orders orders-api
    drc app-status
    anycast_init
    if [[ ${E2E_BOOT_FENCE:-} == 1 ]]; then
        phase "the prototype boot fence: host unit and release agent on both Members"
        fence_install
    fi
    eventually "the herd is up in dc-a" "$T_POD" available_ge dc-a 2
    eventually "the standby is up in dc-b" "$T_POD" available_ge dc-b 2

    phase "what is specific to anycast: the address, who announces it, what the closed site does"
    anycast_specific
    cilium_policy_cluster

    ap_lifecycle
    anycast_freeze dc-a dc-b

    phase "after the lifecycle the address is dc-a's again and dc-b still announces nothing"
    router_shows dc-a dc-b up
    eventually "dc-a's node answers for the address" "$T_GATE" direct_serves dc-a
    eventually "dc-b's node does not" "$T_GATE" direct_refuses dc-b
}
