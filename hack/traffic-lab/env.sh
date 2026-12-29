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

# Settings of the traffic lab (README.md). Source it; do not run it. The lab reuses the
# scripts of hack/mesh-lab with other names, so that the two never share a cluster, a
# docker network or a kubeconfig. It creates only clusters named cattleset-traffic-*.
export PFX=${PFX:-cattleset-traffic-}
# Two kind clusters only (the inotify limit of this host: three do not fit once OCM and
# a gateway run), so the OCM hub and the CattleSet controller run on dc-b.
export HUBDC=${HUBDC:-dc-b}
export LAB=${LAB:-$HOME/cattleset-traffic-lab}
export NET=${NET:-cattleset-traffic}
export SUBNET=${SUBNET:-172.31.0.0/16}
export POOL_PREFIX=${POOL_PREFIX:-172.31.255}
# the edge DNS server and the clients' resolver of hack/traffic-lab/k8gb, on the lab network
export BIND_IP=${BIND_IP:-172.31.0.53}
export RESOLVER_IP=${RESOLVER_IP:-172.31.0.54}
TL=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ML=$TL/../mesh-lab
source "$ML/lib.sh"
