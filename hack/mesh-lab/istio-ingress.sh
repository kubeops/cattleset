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

# An Istio ingress gateway on each Member (the gateway Helm chart of the Istio $ISTIO_VERSION release)
# and the Gateway and VirtualService that route orders-api.example.com to the orders-api
# Service. These are the platform team's objects on each Member, not CattleSet's.
# ROUTES_FILE replaces the lab's copy (hack/e2e-arch applies design/manifests/06-istio/20-mesh.yaml itself).

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
# the gateway chart ships in the Istio release archive (the chart repository is not reachable from every network)
for dc in "${DCS[@]}"; do
    k "$dc" get ns istio-ingress >/dev/null 2>&1 || k "$dc" create ns istio-ingress >/dev/null
    k "$dc" label ns istio-ingress istio-injection=enabled --overwrite >/dev/null
    helm --kube-context "kind-${PFX}$dc" upgrade --install istio-ingress "$ISTIO_DIR/manifests/charts/gateway" -n istio-ingress \
        --set resources.requests.cpu=50m --set resources.requests.memory=64Mi \
        --set autoscaling.enabled=false --set replicaCount=1 >/dev/null
    k "$dc" apply -f "${ROUTES_FILE:-$HERE/istio-ingress-routes.yaml}" >/dev/null
    k "$dc" -n istio-ingress rollout status deploy/istio-ingress --timeout=180s >/dev/null
    wait_for "$dc: ingress gateway has an address" 60 bash -c "[[ -n \$(kubectl --context kind-${PFX}$dc -n istio-ingress get svc istio-ingress -o jsonpath='{.status.loadBalancer.ingress[0].ip}') ]]"
    echo "  $dc ingress: $(k "$dc" -n istio-ingress get svc istio-ingress -o jsonpath='{.status.loadBalancer.ingress[0].ip}')"
done
