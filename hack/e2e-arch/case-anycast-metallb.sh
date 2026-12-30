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

# Case 09 with MetalLB, design/09-anycast-bgp.md: one herd whose Service is a LoadBalancer holding one address in both Members,
# which MetalLB v0.16.2 (BGP mode) advertises to a real FRRouting router, and two clients behind the router. What is specific
# here, besides the router's view at every step (anycast.sh): the Service CattleSet renders carries MetalLB's address
# annotation and no other provider's, and with externalTrafficPolicy Cluster, which MetalLB allows, a closed site still
# withdraws the address.

CASE_PLAYED="Real: MetalLB v0.16.2 in BGP mode in each Member (the design's own IPAddressPool, BGPPeer with hold time 9 s and BGPAdvertisement, with the Member's ASN and this lab's router address), FRRouting 10.3.0 as the router in a container on the lab network (eBGP to both nodes, ECMP, keepalive 3 s, hold time 9 s), two client containers behind the router, and a probe container per Member whose route for the address goes straight to that Member's node. The router is a container on the host's docker network, not a top-of-rack switch."
CASE_NOT_COVERED="a hardware router, BFD, IPv6, BGP authentication and graceful restart; several nodes per Member (kind has one); ActiveActive with anycast; losing dc-b with the hub on it (two-cluster layout); Cilium (case anycast-cilium)."
ANYCAST_PROVIDER=MetalLB
ANYCAST_ANNOTATION=metallb.io/loadBalancerIPs
ANYCAST_OTHER=lbipam.cilium.io/ips
AP_ACTIVE=2 AP_STANDBY=2
CASE_GSLB=0
source "$E2E_DIR/anycast.sh"

# MetalLB withdraws an address with no ready endpoint in both policies (design 09, "Steady state"): the webhook allows Cluster
# here, and a closed site's Service under it still must not attract the address
metallb_policy_cluster() {
    local dc
    phase "externalTrafficPolicy Cluster under MetalLB: the webhook allows it, and the closed site still withdraws the address"
    kh -n orders patch cattleset orders-api --type=merge --dry-run=server -p '{"spec":{"traffic":{"service":{"externalTrafficPolicy":"Cluster"}}}}' >/dev/null ||
        die "the webhook rejected externalTrafficPolicy Cluster under MetalLB: design 09 allows it"
    ok "the webhook accepts externalTrafficPolicy Cluster under MetalLB"
    kh -n orders patch cattleset orders-api --type=merge -p '{"spec":{"traffic":{"service":{"externalTrafficPolicy":"Cluster"}}}}' >/dev/null
    for dc in dc-a dc-b; do eventually "$dc: the Service has externalTrafficPolicy Cluster" "$T_FEEDBACK" svc_policy_is "$dc" Cluster; done
    eventually "the router hears the address from dc-a only" "$T_BGP" router_hears_is dc-a
    holds "dc-b holds the address with no endpoint and the policy Cluster: the router still hears dc-a only" 20 router_hears_is dc-a
    assert_eq "dc-b's Service has no ready endpoint" "$(ready_eps dc-b)" 0
    eventually "a client behind the router is answered by dc-a" "$T_GATE" client_answered_by 1 dc-a
    kh -n orders patch cattleset orders-api --type=merge -p '{"spec":{"traffic":{"service":null}}}' >/dev/null
    for dc in dc-a dc-b; do eventually "$dc: the Service is back to externalTrafficPolicy Local" "$T_FEEDBACK" svc_policy_is "$dc" Local; done
    router_shows dc-a dc-b up
}

case_run() {
    phase "deploy design/manifests/09-anycast-bgp/metallb (the BGP objects of 20-metallb.yaml are on each Member already)"
    deploy_design 09-anycast-bgp/metallb 00-data-tier.yaml 10-application.yaml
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
    metallb_policy_cluster

    ap_lifecycle
    anycast_freeze dc-a dc-b

    phase "after the lifecycle the address is dc-a's again and dc-b still announces nothing"
    router_shows dc-a dc-b up
    eventually "dc-a's node answers for the address" "$T_GATE" direct_serves dc-a
    eventually "dc-b's node does not" "$T_GATE" direct_refuses dc-b
}
