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

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
mkdir -p "$LAB/bin" "$LAB/dl"
cd "$LAB/dl"
if [[ ! -x $LAB/bin/clusteradm ]]; then
    mkdir -p ca
    curl -sL "https://github.com/open-cluster-management-io/clusteradm/releases/download/$OCM_VERSION/clusteradm_linux_amd64.tar.gz" | tar -xz -C ca
    cp ca/clusteradm "$LAB/bin/"
fi
if [[ ! -d $LAB/dl/istio/istio-$ISTIO_VERSION ]]; then
    mkdir -p istio
    curl -sL "https://github.com/istio/istio/releases/download/$ISTIO_VERSION/istio-$ISTIO_VERSION-linux-amd64.tar.gz" | tar -xz -C istio
fi
cp "$LAB/dl/istio/istio-$ISTIO_VERSION/bin/istioctl" "$LAB/bin/"
[[ -f $LAB/metallb-native.yaml ]] ||
    curl -sL "https://raw.githubusercontent.com/metallb/metallb/$METALLB_VERSION/config/manifests/metallb-native.yaml" -o "$LAB/metallb-native.yaml"
echo "tools are in $LAB/bin"
