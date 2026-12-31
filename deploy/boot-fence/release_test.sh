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

# Runs release.sh against a fake kubectl and a fake Cilium: when it asks for a release, and
# above all when it must not. Needs bash and jq.   deploy/boot-fence/release_test.sh

set -euo pipefail
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin"

# the fakes answer from $CASE_DIR: services.N is the answer to the Nth list (the last one repeats)
cat >"$T/bin/kubectl" <<'FAKE'
#!/usr/bin/env bash
if [[ " $* " == *" services "* ]]; then
    n=$(($(cat "$CASE_DIR/n" 2>/dev/null || echo 0) + 1))
    echo "$n" >"$CASE_DIR/n"
    while [[ $n -gt 1 && ! -f $CASE_DIR/services.$n ]]; do n=$((n - 1)); done
    cat "$CASE_DIR/services.$n"
else
    cat "$CASE_DIR/slices"
fi
FAKE
cat >"$T/bin/curl" <<'FAKE'
#!/usr/bin/env bash
cat "$CASE_DIR/rib"
FAKE
chmod +x "$T/bin/kubectl" "$T/bin/curl"

svc() { # HEARTBEAT CLOSED
    local term=""
    [[ $2 == closed ]] && term=',"apps.k8s.appscode.com/admitted":"true"'
    printf '{"items":[{"metadata":{"namespace":"orders","name":"api","annotations":{"apps.k8s.appscode.com/gate":"{}","apps.k8s.appscode.com/admission-observed-at":"%s"}},"spec":{"type":"LoadBalancer","selector":{"app":"api"%s}},"status":{"loadBalancer":{"ingress":[{"ip":"10.200.0.10"}]}}}]}\n' "$1" "$term"
}
NO_ENDPOINT='{"items":[{"endpoints":null}]}'
ENDPOINT='{"items":[{"endpoints":[{"conditions":{"ready":true}}]}]}'
RIB_VIP='[{"prefix":"10.200.0.10/32"}]'

pass=0 fail=0
new_case() {
    CASE_DIR=$T/case$((pass + fail))
    mkdir -p "$CASE_DIR/fence/request"
    echo token-of-this-boot >"$CASE_DIR/fence/boot-token"
    echo '[]' >"$CASE_DIR/rib"
    echo "$NO_ENDPOINT" >"$CASE_DIR/slices"
}
expect() { # released|fenced DESC
    local got=fenced d=$CASE_DIR
    env CASE_DIR="$d" FENCE="$d/fence" SETTLE=1 CILIUM_SOCKET=/fake PATH="$T/bin:$PATH" \
        timeout 4 "$HERE/release.sh" >"$d/log" 2>&1 || true
    [[ $(cat "$CASE_DIR/fence/request/release" 2>/dev/null) == token-of-this-boot ]] && got=released
    if [[ $got == "$1" ]]; then
        pass=$((pass + 1)) && echo "ok: $2: $got"
    else
        fail=$((fail + 1)) && echo "FAIL: $2: $got, want $1" && cat "$CASE_DIR/log"
    fi
}

new_case && svc t1 open >"$CASE_DIR/services.1"
expect fenced "persisted open state, never written since this boot"
new_case && svc t1 closed >"$CASE_DIR/services.1"
expect fenced "persisted closed state, never written since this boot"
new_case && svc t1 open >"$CASE_DIR/services.1" && svc t2 open >"$CASE_DIR/services.2"
expect released "open, written by a gate agent since this boot"
new_case && svc t1 closed >"$CASE_DIR/services.1" && svc t2 closed >"$CASE_DIR/services.2" && echo "$ENDPOINT" >"$CASE_DIR/slices"
expect fenced "closed, the EndpointSlices still hold an endpoint"
new_case && svc t1 closed >"$CASE_DIR/services.1" && svc t2 closed >"$CASE_DIR/services.2" && echo "$RIB_VIP" >"$CASE_DIR/rib"
expect fenced "closed, Cilium still has the address"
new_case && svc t1 closed >"$CASE_DIR/services.1" && svc t2 closed >"$CASE_DIR/services.2"
expect released "closed, no endpoint, nothing in the RIB"
new_case && svc t1 closed >"$CASE_DIR/services.1" && svc t2 closed >"$CASE_DIR/services.2" && rm "$CASE_DIR/rib"
expect fenced "closed, the RIB cannot be read"
new_case && svc t1 closed >"$CASE_DIR/services.1" && svc t2 closed >"$CASE_DIR/services.2" && rm "$CASE_DIR/slices"
expect fenced "closed, the EndpointSlices cannot be read"
new_case
expect fenced "the Services cannot be listed"
new_case && echo '{"items":[]}' >"$CASE_DIR/services.1"
expect released "no herd Service at all"
new_case && svc t1 open >"$CASE_DIR/services.1" && svc - open >"$CASE_DIR/services.2"
expect fenced "the heartbeat was removed, not written"

echo "$pass passed, $fail failed"
((fail == 0 && pass == 11))
