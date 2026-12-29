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

# Downloads the pinned tools of the mesh lab into $LAB (default ~/cattleset-mesh-lab):
# clusteradm (OCM), istioctl and the Istio release (certs and multicluster samples), and
# the MetalLB manifest. kind, kubectl, helm, docker, jq, openssl are expected on the PATH.
# Every download is checked against the SHA-256 pinned in lib.sh before it is used.
#
#   TOOLS="clusteradm metallb" hack/mesh-lab/tools.sh   # only what a case needs (default: all three)

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
TOOLS=${TOOLS:-clusteradm istio metallb}
mkdir -p "$LAB/bin" "$LAB/dl"
cd "$LAB/dl"

# fetch URL SHA256 DEST: download, verify, move into place. A mismatch leaves nothing behind.
fetch() {
    local url=$1 want=$2 dest=$3 tmp
    tmp=$(mktemp "$LAB/dl/fetch.XXXXXX")
    curl -fsSL --retry 3 "$url" -o "$tmp"
    if ! echo "$want  $tmp" | sha256sum -c --status; then
        echo "checksum mismatch for $url: got $(sha256sum "$tmp" | cut -d' ' -f1), want $want" >&2
        rm -f "$tmp"
        return 1
    fi
    mv "$tmp" "$dest"
}

for t in $TOOLS; do
    case $t in
        clusteradm)
            if [[ ! -x $LAB/bin/clusteradm ]]; then
                mkdir -p ca
                fetch "https://github.com/open-cluster-management-io/clusteradm/releases/download/$OCM_VERSION/clusteradm_linux_amd64.tar.gz" \
                    "$CLUSTERADM_SHA256" ca/clusteradm.tar.gz
                tar -xzf ca/clusteradm.tar.gz -C ca
                cp ca/clusteradm "$LAB/bin/"
            fi
            ;;
        istio)
            if [[ ! -d $LAB/dl/istio/istio-$ISTIO_VERSION ]]; then
                mkdir -p istio
                fetch "https://github.com/istio/istio/releases/download/$ISTIO_VERSION/istio-$ISTIO_VERSION-linux-amd64.tar.gz" \
                    "$ISTIO_SHA256" istio/istio.tar.gz
                tar -xzf istio/istio.tar.gz -C istio
                rm -f istio/istio.tar.gz
            fi
            cp "$LAB/dl/istio/istio-$ISTIO_VERSION/bin/istioctl" "$LAB/bin/"
            ;;
        metallb)
            [[ -f $LAB/metallb-native.yaml ]] ||
                fetch "https://raw.githubusercontent.com/metallb/metallb/$METALLB_VERSION/config/manifests/metallb-native.yaml" \
                    "$METALLB_SHA256" "$LAB/metallb-native.yaml"
            ;;
        *)
            echo "unknown tool $t" >&2
            exit 2
            ;;
    esac
done
echo "tools are in $LAB/bin"
