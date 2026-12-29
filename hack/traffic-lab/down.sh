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

# Deletes the traffic lab's clusters, containers and network. Only cattleset-traffic-* names.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
"$ML/drc.sh" stop 2>/dev/null || true
for c in dc-a dc-b hub; do kind delete cluster --name "${PFX}$c" >/dev/null 2>&1 || true; done
for n in $(docker ps -a --format '{{.Names}}' | grep '^cattleset-traffic-lab-' || true); do docker rm -f "$n" >/dev/null; done
rm -rf "$LAB/state"
if [[ -n ${ALL:-} ]]; then
    docker network rm "$NET" >/dev/null 2>&1 || true
    rm -rf "$LAB"
fi
