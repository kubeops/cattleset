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

# Applies one design unit's manifests (design/manifests/UNIT) to the hub, with the
# placeholder image replaced by the lab image, and gives the application's group the
# status dr-controlplane would.
#
#   app.sh UNIT [extra-sed-expression...]     e.g.  app.sh 06-istio

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
unit=$1
shift
args=()
for e in "$@"; do args+=(-e "$e"); done
for f in "$ROOT"/design/manifests/$unit/1*.yaml; do
    sed -e "s#harbor.local/orders/api:2.4.1#$APP_IMAGE#" "${args[@]}" "$f" | kh apply -f - >/dev/null
done
wait_for "the application's FailoverGroup exists" 30 kh get failovergroup orders-app
kh patch failovergroup orders-app --subresource=status --type=merge -p "{\"status\":{\"activeDC\":\"$(cat "$LAB/state/app-dc")\",\"phase\":\"Steady\"}}" >/dev/null
