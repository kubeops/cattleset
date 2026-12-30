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

# The k8gb scenarios (design/08-k8gb-gslb.md): who answers in steady state, a planned
# switchover and the failback, losing the serving Member, with a client that resolves the
# GSLB name through a recursive resolver on every request.
#
#   hack/traffic-lab/k8gb/run.sh steady planned kill

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../env.sh"
STACK=k8gb
source "$TL/lib.sh"
HOST=orders-api.cloud.example.com

clients_start() { # NAME SECONDS
    LOOP_PIDS=()
    "$TL/dnsloop.sh" "$HOST" "$2" 0.1 >"$OUT/$1-resolving.txt" 2>/dev/null &
    LOOP_PIDS+=($!)
    PINNED=1 "$TL/dnsloop.sh" "$HOST" "$2" 0.1 >"$OUT/$1-pinned.txt" 2>/dev/null &
    LOOP_PIDS+=($!)
}
clients_report() {
    for f in "$OUT/$1"-resolving.txt "$OUT/$1"-pinned.txt; do analyze "$f" "$(basename "$f" .txt)"; done
}

run_phases "$@"
