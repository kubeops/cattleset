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

# PROTOTYPE: the boot fence of design/09-anycast-bgp.md (deploy/boot-fence) on the anycast lab.
# Sourced by hack/e2e-arch/anycast.sh; used only with E2E_BOOT_FENCE=1. Needs lib.sh.

FENCE_IMAGE=cattleset-boot-fence:prototype
FENCE_SRC=$ROOT/deploy/boot-fence

fence_node() { echo "${PFX}$1-control-plane"; }
fence_status() { docker exec "$(fence_node "$1")" cattleset-boot-fence status 2>/dev/null; }
fence_is() { [[ $(fence_status "$1" | head -1) == "$2" ]]; }
fence_released_as() { fence_status "$1" | sed -n 2p | grep -qF "$2"; }
fence_released_line() { fence_status "$1" | sed -n 2p; }
fence_released_ms() { date -d "$(fence_released_line "$1" | cut -d' ' -f1)" +%s%3N; }
# packets the fence of DC has dropped since it was armed, 0 when there is no fence
fence_dropped() { docker exec "$(fence_node "$1")" nft list table inet cattleset_boot_fence 2>/dev/null | awk '/counter/ {for (i = 1; i < NF; i++) if ($i == "packets") n += $(i + 1)} END {print n + 0}'; }

# fence_install: the image, the host units and the release agent on both Members. The nodes are
# running and serving, so their current boot is adopted and the first fence is the next boot's.
fence_install() {
    local dc node
    docker build -q -t "$FENCE_IMAGE" "$FENCE_SRC" >/dev/null || die "building the release agent image failed"
    for dc in dc-a dc-b; do
        node=$(fence_node "$dc")
        kind load docker-image "$FENCE_IMAGE" --name "${PFX}$dc" >/dev/null 2>&1 || die "loading $FENCE_IMAGE into $dc failed"
        docker cp "$FENCE_SRC/cattleset-boot-fence.sh" "$node:/usr/local/sbin/cattleset-boot-fence"
        docker cp "$FENCE_SRC/cattleset-boot-fence.service" "$node:/etc/systemd/system/"
        docker cp "$FENCE_SRC/cattleset-boot-fence-release.service" "$node:/etc/systemd/system/"
        docker exec "$node" sh -c 'chmod 755 /usr/local/sbin/cattleset-boot-fence && cattleset-boot-fence adopt &&
            systemctl daemon-reload && systemctl enable -q cattleset-boot-fence cattleset-boot-fence-release &&
            systemctl start cattleset-boot-fence cattleset-boot-fence-release' >/dev/null || die "installing the fence unit on $dc failed"
        k "$dc" label node "$node" apps.k8s.appscode.com/boot-fence=true --overwrite >/dev/null
        k "$dc" apply -f "$FENCE_SRC/release-agent.yaml" >/dev/null
        # Once the fence is lifted the speaker has to dial the router again, and Cilium waits 120 s
        # between attempts by default. This is part of running the fence, not of the lab.
        if [[ ${ANYCAST_PROVIDER:-} == Cilium ]]; then
            k "$dc" patch ciliumbgppeerconfig router --type=merge -p '{"spec":{"timers":{"connectRetryTimeSeconds":5}}}' >/dev/null
        else
            # MetalLB has no Cilium socket to ask: the agent goes by the API alone
            k "$dc" -n cattleset-system set env ds/cattleset-boot-fence CILIUM_SOCKET- >/dev/null
        fi
        eventually "$dc: the release agent is ready" "$T_POD" k "$dc" -n cattleset-system rollout status ds/cattleset-boot-fence --timeout=5s
        assert "$dc: the node is not fenced by the installation" fence_is "$dc" open
    done
}

# fence_timeline DC T0: what the fence did in this boot, in ms after T0
fence_timeline() {
    local dc=$1 t0=$2 node line
    node=$(fence_node "$dc")
    note "boot fence of $dc: $(fence_released_line "$dc") (+$(($(fence_released_ms "$dc") - t0))ms)"
    docker exec "$node" journalctl --since "@$((t0 / 1000))" -o short-unix -u cattleset-boot-fence -u cattleset-boot-fence-release --no-pager 2>/dev/null |
        grep 'boot fence:' | while read -r line; do note "  journal +$(($(awk '{printf "%d", $1 * 1000}' <<<"$line") - t0))ms ${line#*: }"; done
    k "$dc" -n cattleset-system logs ds/cattleset-boot-fence 2>/dev/null | while read -r line; do
        note "  agent $(($(date -d "${line%% *}" +%s%3N) - t0))ms ${line#* }"
    done
}
