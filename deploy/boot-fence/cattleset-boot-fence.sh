#!/bin/sh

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

# PROTOTYPE (design/09-anycast-bgp.md, "Boot fence"). The host half of the boot fence: it
# drops BGP on this node from early boot until the release agent (release.sh, a DaemonSet)
# asks for it to be lifted with the token of THIS boot.
#
#   cattleset-boot-fence arm      once per boot, before kubelet: drop TCP 179, write a token
#   cattleset-boot-fence watch    lift the fence when request/release holds that token
#   cattleset-boot-fence lift     break-glass: lift now, whatever the agent says
#   cattleset-boot-fence adopt    installing on a running node: count this boot as released
#   cattleset-boot-fence status
#
# Everything it keeps is under /run, which a boot empties: no token, request or release of an
# earlier boot can be seen by a later one. The token is a random value made at arm time and not
# the kernel's boot_id, which kind nodes (containers) share with their host.

set -eu

DIR=${FENCE_DIR:-/run/cattleset-boot-fence}
TABLE=cattleset_boot_fence

fenced() { nft list table inet "$TABLE" >/dev/null 2>&1; }

arm() {
    mkdir -p "$DIR/request"
    # Armed once per boot. A restart of the unit, of kubelet or a daemon-reload must never
    # fence a node that was already released and is serving.
    if [ -e "$DIR/boot-token" ]; then
        echo "boot fence: already armed in this boot, leaving it as it is"
        return 0
    fi
    # "add, delete, define" in one transaction replaces the table atomically. A drop is final in
    # nftables whatever other tables say, so the priority only has to exist. IPv4 and IPv6
    # (family inet), both directions, either end of the session.
    nft -f - <<NFT
add table inet $TABLE
delete table inet $TABLE
table inet $TABLE {
    chain input {
        type filter hook input priority -300; policy accept;
        tcp dport 179 counter drop
        tcp sport 179 counter drop
    }
    chain output {
        type filter hook output priority -300; policy accept;
        tcp dport 179 counter drop
        tcp sport 179 counter drop
    }
}
NFT
    # The token is written only once the rules are in: an arm that failed is tried again, and a
    # release can never be matched against a node that was not fenced.
    cat /proc/sys/kernel/random/uuid >"$DIR/boot-token.tmp"
    mv "$DIR/boot-token.tmp" "$DIR/boot-token"
    echo "boot fence: armed, BGP (TCP 179) is dropped until this boot's release"
}

lift() { # WHY
    # not "delete, ignore errors": a lift that failed must not be recorded as a release
    if fenced; then nft delete table inet "$TABLE"; fi
    mkdir -p "$DIR"
    echo "$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ) $1" >"$DIR/released"
    echo "boot fence: lifted ($1)"
}

# adopt: a node that is already running (and may be serving) when the unit is installed is not
# fenced until its next boot.
adopt() {
    mkdir -p "$DIR/request"
    if [ -e "$DIR/boot-token" ]; then
        echo "boot fence: already armed in this boot, nothing to adopt"
        return 0
    fi
    cat /proc/sys/kernel/random/uuid >"$DIR/boot-token"
    lift "adopted: installed on a running node"
}

watch() {
    while :; do
        if [ -e "$DIR/released" ]; then
            sleep 3600
            continue
        fi
        if [ -s "$DIR/boot-token" ] && [ -f "$DIR/request/release" ] &&
            [ "$(head -c 64 "$DIR/request/release")" = "$(cat "$DIR/boot-token")" ]; then
            lift "released by the agent for this boot"
        fi
        sleep 0.2
    done
}

case ${1:-} in
    arm) arm ;;
    watch) watch ;;
    adopt) adopt ;;
    lift) lift "break-glass: lifted by hand" ;;
    status)
        if fenced; then echo fenced; else echo open; fi
        if [ -e "$DIR/released" ]; then cat "$DIR/released"; fi
        ;;
    *)
        echo "usage: cattleset-boot-fence arm|watch|lift|adopt|status" >&2
        exit 2
        ;;
esac
