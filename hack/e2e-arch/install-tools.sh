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

# Installs the pinned kind, kubectl and helm into $E2E_BIN (default $E2E_HOME/bin), each
# checked against the SHA-256 in versions.sh, and prints that directory. The workflow adds
# it to PATH; hack/e2e-arch.sh puts it first on PATH when it exists, so a developer who has
# run this gets the tools CI runs. Linux amd64 only, like the labs it serves.
#
#   hack/e2e-arch/install-tools.sh

set -euo pipefail
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$HERE/versions.sh"
E2E_HOME=${E2E_HOME:-${XDG_CACHE_HOME:-$HOME/.cache}/cattleset-e2e}
E2E_BIN=${E2E_BIN:-$E2E_HOME/bin}

if [[ $(uname -sm) != "Linux x86_64" ]]; then
    echo "install-tools.sh supports Linux x86_64 only (this is $(uname -sm)); install kind $E2E_KIND_VERSION, kubectl $E2E_KUBECTL_VERSION and helm $E2E_HELM_VERSION yourself" >&2
    exit 1
fi
mkdir -p "$E2E_BIN"
W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT

# fetch URL SHA256 FILE: download, verify, fail without leaving anything in place on a mismatch
fetch() {
    curl -fsSL --retry 3 "$1" -o "$3"
    if ! echo "$2  $3" | sha256sum -c --status; then
        echo "checksum mismatch for $1: got $(sha256sum "$3" | cut -d' ' -f1), want $2" >&2
        return 1
    fi
}

have() { # BIN VERSION-ARGS WANT
    [[ -x $E2E_BIN/$1 ]] && "$E2E_BIN/$1" "${@:2:$#-2}" 2>/dev/null | grep -q -- "${*: -1}"
}

if ! have kind version "$E2E_KIND_VERSION"; then
    fetch "https://kind.sigs.k8s.io/dl/$E2E_KIND_VERSION/kind-linux-amd64" "$E2E_KIND_SHA256" "$W/kind"
    install -m 0755 "$W/kind" "$E2E_BIN/kind"
fi
if ! have kubectl version --client "$E2E_KUBECTL_VERSION"; then
    fetch "https://dl.k8s.io/release/$E2E_KUBECTL_VERSION/bin/linux/amd64/kubectl" "$E2E_KUBECTL_SHA256" "$W/kubectl"
    install -m 0755 "$W/kubectl" "$E2E_BIN/kubectl"
fi
if ! have helm version --short "$E2E_HELM_VERSION"; then
    fetch "https://get.helm.sh/helm-$E2E_HELM_VERSION-linux-amd64.tar.gz" "$E2E_HELM_SHA256" "$W/helm.tgz"
    tar -xzf "$W/helm.tgz" -C "$W" linux-amd64/helm
    install -m 0755 "$W/linux-amd64/helm" "$E2E_BIN/helm"
fi
echo "$E2E_BIN"
