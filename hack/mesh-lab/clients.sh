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

# The in-mesh request client in each Member (namespace client, sidecar injected).

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
for dc in "${DCS[@]}"; do
    k "$dc" get ns client >/dev/null 2>&1 || k "$dc" create ns client >/dev/null
    k "$dc" label ns client "${CLIENT_NS_LABEL:-istio-injection=enabled}" --overwrite >/dev/null
    k "$dc" -n client apply -f - >/dev/null <<CFG
apiVersion: apps/v1
kind: Deployment
metadata: {name: client}
spec:
  replicas: 1
  selector: {matchLabels: {app: client}}
  template:
    metadata: {labels: {app: client}}
    spec:
      containers:
        - name: c
          image: $APP_IMAGE
          command: [sleep, infinity]
CFG
    k "$dc" -n client rollout status deploy/client --timeout=120s >/dev/null
done
