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

# Deletes the lab: the played dr-controlplane, the three kind clusters, and (with
# ALL=1) the docker network and the lab's kubeconfig. Only objects named cattleset-*.

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
"$HERE/drc.sh" stop 2>/dev/null || true
for c in hub dc-a dc-b; do kind delete cluster --name "cattleset-$c" >/dev/null 2>&1 || true; done
rm -rf "$LAB/state"
if [[ -n ${ALL:-} ]]; then
    docker network rm "$NET" >/dev/null 2>&1 || true
    rm -f "$LAB/kubeconfig"
fi
echo "lab deleted"
