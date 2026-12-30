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

# Shared settings and helpers of the mesh lab (see README.md in this directory).
# Source it; do not run it.

# PFX, NET, SUBNET and LAB can be overridden by another lab that reuses these scripts
# (hack/traffic-lab does), so that two labs never share a cluster or a network name.
PFX=${PFX:-cattleset-}
LAB=${LAB:-$HOME/cattleset-mesh-lab}
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
HERE=$ROOT/hack/mesh-lab
export PATH=$LAB/bin:$PATH
# A private kubeconfig: the lab never reads or writes the user's default one.
export KUBECONFIG=$LAB/kubeconfig
NET=${NET:-cattleset-mesh}
export KIND_EXPERIMENTAL_DOCKER_NETWORK=$NET
SUBNET=${SUBNET:-172.30.0.0/16}
# HUBDC=dc-b puts the OCM hub and the CattleSet controller on that Member instead of a
# cluster of their own: the layout for a host that has the inotify limits for two kind
# clusters only (hack/traffic-lab does).
HUBDC=${HUBDC:-hub}
HUB=${PFX}${HUBDC}
CLUSTERS=(hub dc-a dc-b)
[[ $HUBDC != hub ]] && CLUSTERS=(dc-a dc-b)
DCS=(dc-a dc-b)
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.35.0}
# The image names can be overridden so that another lab (hack/e2e-arch) never shares them.
APP_IMAGE=${APP_IMAGE:-orders-api:lab}
CS_IMAGE=${CS_IMAGE:-cattleset:mesh}

# Pinned versions (see the report for what was run), and the SHA-256 of what tools.sh
# downloads for them: a download that does not match is refused, not trusted.
OCM_VERSION=v1.4.0
ISTIO_VERSION=1.32.2
METALLB_VERSION=v0.16.2
CLUSTERADM_SHA256=aa94241caf353a515a0778e0ce608b4c68ced9b3e7f6fb5fe23f48393926153b
ISTIO_SHA256=a9aedb1cc3ba5fb70bad60cc18799711ef3d7f51ddd1ab4c89b7c15cc375ff11
METALLB_SHA256=e5f7c268f114c446dc60aaad71b7cabf861f637743e033e354d7d48592807c6d

kh() { kubectl --context "kind-$HUB" "$@"; }
# k DC ARGS...: kubectl against the Member cluster DC (dc-a or dc-b).
k() {
    local c=$1
    shift
    kubectl --context "kind-${PFX}$c" "$@"
}
log() { printf '\n=== %s\n' "$*"; }
now_micro() { date -u +%Y-%m-%dT%H:%M:%S.%6NZ; }
now_sec() { date -u +%Y-%m-%dT%H:%M:%SZ; }
# ms: epoch milliseconds.
ms() { date +%s%3N; }

wait_for() { # DESC TIMEOUT CMD...
    local desc=$1 timeout=$2 start=$SECONDS
    shift 2
    until "$@" >/dev/null 2>&1; do
        if ((SECONDS - start > timeout)); then
            echo "TIMEOUT after ${timeout}s: $desc" >&2
            return 1
        fi
        sleep 1
    done
    echo "  ok: $desc ($((SECONDS - start))s)"
}
ISTIO_DIR=$LAB/dl/istio/istio-$ISTIO_VERSION
