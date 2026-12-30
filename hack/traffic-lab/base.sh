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

# The base of every traffic lab run: hub, dc-a and dc-b as kind clusters, real OCM, the
# CattleSet hub controller and gate agents built from this tree, a PostgreSQL pod per
# Member, and the player of dr-controlplane (hack/mesh-lab/drc.sh). Idempotent.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
mkdir -p "$LAB/state"
"$ML/tools.sh"
flock /tmp/heavy-job.lock "$ML/up.sh"
"$ML/drc.sh" seed
"$ML/drc.sh" start

# This host allows 128 inotify instances to the user that runs the kind nodes, and the two
# clusters with OCM and a hub controller use about 125 of them: nothing new could start.
# These are not needed by the lab (no Placement, no add-on, one DNS pod), so they go.
# The operators are scaled first, or they put the Deployments back.
kh -n open-cluster-management scale deploy cluster-manager --replicas=0 >/dev/null
kh -n open-cluster-management-hub scale deploy cluster-manager-addon-manager-controller cluster-manager-addon-webhook cluster-manager-placement-controller --replicas=0 >/dev/null
for dc in "${DCS[@]}"; do k "$dc" -n kube-system scale deploy coredns --replicas=1 >/dev/null; done
