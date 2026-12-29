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

LAB=${LAB:-$HOME/cattleset-mesh-lab}
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
HERE=$ROOT/hack/mesh-lab
export PATH=$LAB/bin:$PATH
# A private kubeconfig: the lab never reads or writes the user's default one.
export KUBECONFIG=$LAB/kubeconfig
export KIND_EXPERIMENTAL_DOCKER_NETWORK=cattleset-mesh
NET=cattleset-mesh
SUBNET=172.30.0.0/16
HUB=cattleset-hub
DCS=(dc-a dc-b)
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.35.0}
APP_IMAGE=orders-api:lab
CS_IMAGE=cattleset:mesh

# Pinned versions (see the report for what was run).
OCM_VERSION=v1.4.0
ISTIO_VERSION=1.32.2
METALLB_VERSION=v0.16.2

kh() { kubectl --context "kind-$HUB" "$@"; }
# k DC ARGS...: kubectl against the Member cluster DC (dc-a or dc-b).
k() {
    local c=$1
    shift
    kubectl --context "kind-cattleset-$c" "$@"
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
