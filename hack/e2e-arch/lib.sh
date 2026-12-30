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

# Shared by hack/e2e-arch.sh and the cases: settings, assertions, diagnostics and the
# helpers that read a herd's state. Source it; do not run it. See hack/e2e-arch/README.md.

E2E_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$E2E_DIR/../.." && pwd)
source "$E2E_DIR/versions.sh"

E2E_HOME=${E2E_HOME:-${XDG_CACHE_HOME:-$HOME/.cache}/cattleset-e2e}
E2E_OUT=${E2E_OUT:-$E2E_HOME/out}
E2E_BIN=${E2E_BIN:-$E2E_HOME/bin}
# Multiplies every time bound below, for a machine slower than a 4 vCPU runner.
E2E_TIME_FACTOR=${E2E_TIME_FACTOR:-1}
[[ -d $E2E_BIN ]] && export PATH=$E2E_BIN:$PATH

# The lab layer (hack/mesh-lab, hack/traffic-lab) under names of its own, so that this run
# never shares a cluster, a network, an image or a directory with another lab.
export PFX=cattleset-e2e-
export LAB=$E2E_HOME/lab
export NET=cattleset-e2e
export SUBNET=${E2E_SUBNET:-172.29.0.0/16}
export POOL_PREFIX=${E2E_POOL_PREFIX:-172.29.255}
export BIND_IP=172.29.0.53 RESOLVER_IP=172.29.0.54
# the router of the anycast cases (hack/traffic-lab/anycast): its address on the lab network, and the names of its containers
export ROUTER_IP=172.29.0.250 ROUTER=${PFX}lab-router CLIENT_PFX=${PFX}lab-client-
# four clients behind it, so that the router's hash puts at least one of them down each path (with two, both can take the same one,
# and a Member that answered when it should not would be missed with probability 1 in 4)
export CLIENTS=4
export APP_IMAGE=orders-api:e2e CS_IMAGE=cattleset:e2e
export SITE_PREFIX=e2e- # the application names its site after the node: cattleset-e2e-dc-a-control-plane is site e2e-dc-a
export OUT=$E2E_OUT/${CASE:-none}/traffic

# ---------------------------------------------------------------------------
# Time bounds. Each is a ceiling a healthy run stays far below, not a measurement: the labs
# measured seconds where these allow minutes, because a shared 4 vCPU runner is several times
# slower than a workstation, and a bound that a loaded runner can exceed turns a pass into
# noise. A bound is chosen from the mechanism it covers, and a regression that is slower than
# the bound is still caught.

# a gate agent following a marker, a Lease or an endpoint change on its own Member. Event driven
# (measured about 1 s); the slowest path it has is the marker freshness window, 30 s, so twice that
T_GATE=60

# the hub controller reacting to a Lease or a status change: watch driven, worst case one requeue
T_HUB=120

# a fact that reaches the hub through the OCM work agent's status feedback: one sync period of
# about 60 s, and then one hub requeue, with margin
T_FEEDBACK=180

# a stopped Member being noticed: its health Lease is 45 s long, then the feedback above
T_HEALTH=240

# the OCM work agent of a Member that was stopped and started again: it reacquires its leader election
# Lease, which the library's own comment bounds at 2 m 43 s in the worst case, and only then applies what
# changed while it was gone
T_AGENT=420

# pods Available on a Member from an image that is already on the node (6 pods, probes 1 s apart)
T_POD=240

# first answer from the new site after a move began, for a client that resolves nothing slowly
T_FIRST=90

# an endpoint removal reaching a client: kube-proxy and Envoy sync within a few seconds, the
# sampler polls twice a second. An answer from a closed site later than this is a leak
T_PROPAGATE=8

# a GSLB name following a move: k8gb's requeue (5 s here) plus the TTL (5 s here) and a resolver's cache,
# with margin for a slower runner and for the answer of a Member that was stopped and started again
# (a failback after a stop took 15 s longer in the lab than after a planned move)
T_DNS=120

# a KubeSlice ServiceImport following the pods' serving label (measured 19 to 21 s)
T_SLICE=240

# a BGP speaker withdrawing or announcing the address after the Service's endpoints changed, and the router taking the update:
# watch driven in both speakers (measured about 1 s). A neighbor that is stopped or frozen is dropped by the hold time of the
# design's own manifests, 9 s (design/09 measured the route gone 8 to 9 s after a freeze, and about 80 s with the defaults,
# which is what this bound is there to tell apart): three hold times
T_BGP=30

# a speaker's session with the router coming back after its node was stopped and started again: the node boots, the speaker
# pod starts, and both ends retry connecting (the connect retry timer of FRR and of Cilium is 120 s by default)
T_BGP_SESSION=300

# how long the new site must keep answering, after it started to, before the run is judged
TAIL=15

# percent of requests of a client that can reach the open site that must be answered in a settled window
REQ_OK_RATIO=95
# ---------------------------------------------------------------------------

PASS=0
FAILED=
CASE_START=$SECONDS
PHASE_NAMES=()
PHASE_TIMES=()
PHASE_START=$SECONDS
CUR_PHASE=

mkdir -p "$E2E_OUT/${CASE:-none}"
CASE_OUT=$E2E_OUT/${CASE:-none}

# Functions of the mesh lab: kh, k, log, now_micro, now_sec, ms.
source "$ROOT/hack/mesh-lab/lib.sh"
mkdir -p "$OUT"

phase() {
    phase_end
    CUR_PHASE=$*
    PHASE_START=$SECONDS
    log "$*"
}
phase_end() {
    if [[ -n $CUR_PHASE ]]; then
        PHASE_NAMES+=("$CUR_PHASE")
        PHASE_TIMES+=($((SECONDS - PHASE_START)))
        CUR_PHASE=
    fi
}
ok() {
    PASS=$((PASS + 1))
    printf '  ok: %s\n' "$*"
    printf '%s\n' "$*" >>"$CASE_OUT/assertions.txt"
}
note() { printf '  note: %s\n' "$*"; }
die() {
    printf '\n  FAIL: %s\n' "$*" >&2
    FAILED=$*
    printf '%s\n' "$*" >"$CASE_OUT/failure.txt"
    exit 1
}
scaled() { echo $(($1 * E2E_TIME_FACTOR)); }

# eventually DESC TIMEOUT CMD...: CMD must succeed within TIMEOUT seconds (times E2E_TIME_FACTOR).
# A timeout says what the last attempt printed, which is what a reader needs to tell a slow system from a wrong one.
eventually() {
    local desc=$1 timeout start=$SECONDS last
    timeout=$(scaled "$2")
    shift 2
    until last=$("$@" 2>&1); do
        if ((SECONDS - start > timeout)); then die "timed out after ${timeout}s waiting for: $desc${last:+ (last output: ${last:0:300})}"; fi
        sleep 1
    done
    ok "$desc ($((SECONDS - start))s)"
}
# holds DESC SECONDS CMD...: CMD must keep succeeding for the whole period.
holds() {
    local desc=$1 secs=$2 start=$SECONDS
    shift 2
    while ((SECONDS - start < secs)); do
        "$@" >/dev/null 2>&1 || die "$desc: stopped holding after $((SECONDS - start))s"
        sleep 1
    done
    ok "$desc (held ${secs}s)"
}
# Deferred failures. An assertion about one step of a lifecycle whose later steps do not depend on it can be soft: the failure is
# printed and recorded, the case goes on so that the steps after it still run and report, and the case fails at its end with every
# recorded failure (settle_deferred). Nothing is weakened by it: a case with a deferred failure is red.
DEFERRED=()
soft_fail() {
    printf '\n  FAIL (deferred, the case goes on): %s\n' "$*" >&2
    DEFERRED+=("$*")
    printf 'FAILED (deferred): %s\n' "$*" >>"$CASE_OUT/assertions.txt"
}
# soft_assert_eq DESC GOT WANT / soft_assert_ge DESC GOT WANT
soft_assert_eq() { if [[ $2 == "$3" ]]; then ok "$1: $2"; else soft_fail "$1: got '$2', want '$3'"; fi; }
soft_assert_ge() { if (($2 >= $3)); then ok "$1: $2 (at least $3)"; else soft_fail "$1: got $2, want at least $3"; fi; }
settle_deferred() {
    if ((${#DEFERRED[@]} > 0)); then die "${#DEFERRED[@]} deferred failure(s): $(printf '(%s) ' "${DEFERRED[@]}")"; fi
}

# assert DESC CMD...: CMD succeeds now.
assert() {
    local desc=$1
    shift
    "$@" >/dev/null 2>&1 || die "$desc"
    ok "$desc"
}
# assert_eq DESC GOT WANT
assert_eq() {
    [[ $2 == "$3" ]] || die "$1: got '$2', want '$3'"
    ok "$1: $2"
}
# assert_ge DESC GOT WANT
assert_ge() {
    (($2 >= $3)) || die "$1: got $2, want at least $3"
    ok "$1: $2 (at least $3)"
}

# ---------------------------------------------------------------------------
# What the host offers. Printed at the start of every run (it goes to the job summary too) and
# enforced where a shortfall would only show up later as a baffling timeout.
preflight() {
    local cpus mem_kb mem_gb disk_gb inst watches
    cpus=$(nproc)
    mem_kb=$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo)
    mem_gb=$((mem_kb / 1024 / 1024))
    disk_gb=$(df -BG --output=avail "$(docker info -f '{{.DockerRootDir}}' 2>/dev/null || echo /)" 2>/dev/null | tail -1 | tr -dc 0-9)
    inst=$(cat /proc/sys/fs/inotify/max_user_instances 2>/dev/null || echo 0)
    watches=$(cat /proc/sys/fs/inotify/max_user_watches 2>/dev/null || echo 0)
    {
        echo "cpus=$cpus mem_available_gb=$mem_gb disk_free_gb=${disk_gb:-?} inotify_instances=$inst inotify_watches=$watches"
        echo "kernel=$(uname -r) docker=$(docker version -f '{{.Server.Version}}' 2>/dev/null || echo ?)"
    } | tee "$CASE_OUT/host.txt"
    for t in docker kind kubectl helm jq openssl curl go ${E2E_NEED_TOOLS:-}; do
        command -v "$t" >/dev/null || die "preflight: $t is not on PATH"
    done
    docker info >/dev/null 2>&1 || die "preflight: the docker daemon does not answer"
    # What a run needs. The numbers are what the heaviest case used with a margin, and the
    # reason for each is the failure it prevents.
    ((cpus >= 2)) || die "preflight: $cpus CPUs; the clusters need at least 2 (4 recommended)"
    ((mem_gb >= 5)) || die "preflight: ${mem_gb} GB of memory available; three clusters need about 5 GB, the mesh cases about 8"
    if [[ -n ${disk_gb:-} ]] && ((disk_gb < 8)); then die "preflight: ${disk_gb} GB of disk free for docker; the images and clusters of one case need about 8 GB"; fi
    if ((watches < 65536)); then die "preflight: fs.inotify.max_user_watches is $watches; kind needs at least 65536 (sudo sysctl -w fs.inotify.max_user_watches=524288)"; fi
    if ((inst < 128)); then die "preflight: fs.inotify.max_user_instances is $inst; even two clusters need 128 (sudo sysctl -w fs.inotify.max_user_instances=512)"; fi
    ((mem_gb >= 8)) || note "only ${mem_gb} GB of memory available: the Istio and KubeSlice cases may be OOM-killed"
}

# The layout: three clusters (hub, dc-a, dc-b, the recommended one: the hub is the third location)
# or two (the hub and the controller on dc-b, as hack/traffic-lab runs on a host with few inotify
# instances: every pod of a cluster holds some, and kube-proxy and MetalLB failed with "too many open
# files" when three clusters with OCM did not fit). The cases kill dc-a only, which both layouts survive.
E2E_LAYOUT=${E2E_LAYOUT:-auto}
choose_layout() {
    local inst
    inst=$(cat /proc/sys/fs/inotify/max_user_instances 2>/dev/null || echo 0)
    case $E2E_LAYOUT in
        three) HUBDC=hub ;;
        two) HUBDC=dc-b ;;
        auto)
            if ((inst >= 512)); then HUBDC=hub; else HUBDC=dc-b; fi
            ;;
        *) die "E2E_LAYOUT is '$E2E_LAYOUT', want auto, three or two" ;;
    esac
    export HUBDC
    CLUSTERS=(hub dc-a dc-b)
    [[ $HUBDC != hub ]] && CLUSTERS=(dc-a dc-b)
    HUB=${PFX}${HUBDC}
    LAYOUT_DESC="three clusters (hub, dc-a, dc-b; the hub is the Arbiter's third location)"
    [[ $HUBDC != hub ]] && LAYOUT_DESC="two clusters (dc-a, dc-b; the hub and the controller run on dc-b, there is no third location)"
    echo "layout: $LAYOUT_DESC"
}

# ---------------------------------------------------------------------------
# Diagnostics: everything a person needs to see why a run failed without running it again.
dump_diagnostics() {
    local d=$CASE_OUT/dump c ctx
    mkdir -p "$d"
    {
        echo "failure: ${FAILED:-unknown}"
        date -u
        docker ps -a --format '{{.Names}}\t{{.Status}}' | grep "$PFX" || true
        free -m || true
        df -h / || true
    } >"$d/host.txt" 2>&1
    kind get clusters 2>/dev/null | grep "^$PFX" >"$d/clusters.txt" || true
    for c in hub dc-a dc-b; do
        ctx=kind-${PFX}$c
        kind get clusters 2>/dev/null | grep -qx "${PFX}$c" || continue
        mkdir -p "$d/$c"
        # a stopped Member does not answer: every call is bounded
        local kc="kubectl --context $ctx --request-timeout=15s"
        $kc get nodes,pods,svc,endpointslices,deploy,hpa -A -o wide >"$d/$c/objects.txt" 2>&1 || true
        $kc get events -A --sort-by=.lastTimestamp >"$d/$c/events.txt" 2>&1 || true
        $kc get cattleset,failovergroup,placementpolicy -A -o yaml >"$d/$c/cattleset.yaml" 2>&1 || true
        $kc get manifestwork -A -o yaml >"$d/$c/manifestwork.yaml" 2>&1 || true
        $kc get managedcluster -o yaml >"$d/$c/managedcluster.yaml" 2>&1 || true
        $kc get lease,cm -n dc-failover -o yaml >"$d/$c/coordination.yaml" 2>&1 || true
        $kc get gslbs.k8gb.io,httproute -A -o yaml >"$d/$c/traffic.yaml" 2>&1 || true
        $kc get pods -A --no-headers 2>/dev/null | awk '$4 != "Running" && $4 != "Completed" {print $1, $2}' |
            while read -r ns pod; do
                $kc -n "$ns" describe pod "$pod" >>"$d/$c/pods-not-running.txt" 2>&1 || true
            done
        for ns in cattleset-system open-cluster-management open-cluster-management-agent open-cluster-management-hub \
            istio-system kubeslice-system kubeslice-controller k8gb envoy-gateway-system; do
            $kc get pods -n "$ns" -o name 2>/dev/null | while read -r p; do
                $kc -n "$ns" logs "$p" --all-containers --tail=300 >"$d/$c/log-$ns-${p#pod/}.txt" 2>&1 || true
            done
        done
    done
    cp -r "$LAB/state" "$d/lab-state" 2>/dev/null || true
    # the node logs (kubelet, containerd, journal) of every cluster, as kind collects them
    for c in hub dc-a dc-b; do
        kind get clusters 2>/dev/null | grep -qx "${PFX}$c" || continue
        timeout 120 kind export logs --name "${PFX}$c" "$d/kind-$c" >/dev/null 2>&1 || true
    done
}

# What this case played rather than ran: the first line of the job summary.
PLAYED_BASE="dr-controlplane (the Leases, the scope markers, the FailoverGroup statuses and the order of a move, by hack/mesh-lab/drc.sh) and the database operator (a plain PostgreSQL pod per Member, promoted by relabeling it; no replication); the failure detector is a fixed wait of DETECT seconds. Real: OCM $OCM_VERSION with its work agents, the hub controller with its webhook, and the gate agents, built from this checkout and deployed from deploy/."

write_summary() { # RESULT
    local result=$1 f=$CASE_OUT/summary.md i dur=$((SECONDS - CASE_START))
    phase_end
    {
        echo "### e2e-arch: $CASE ($result)"
        echo
        echo "- result: **$result** in $((dur / 60)) min $((dur % 60)) s, $PASS assertions passed"
        [[ -n $FAILED ]] && echo "- failed: $FAILED"
        echo "- title: ${CASE_TITLE:-}"
        echo "- layout: ${LAYOUT_DESC:-unknown}"
        echo "- host: $(tr '\n' ' ' <"$CASE_OUT/host.txt" 2>/dev/null)"
        echo "- played, not run: $PLAYED_BASE ${CASE_PLAYED:-}"
        [[ -n ${CASE_NOT_COVERED:-} ]] && echo "- not covered by this case: $CASE_NOT_COVERED"
        echo
        echo "| phase | seconds |"
        echo "|---|---|"
        for i in "${!PHASE_NAMES[@]}"; do echo "| ${PHASE_NAMES[$i]} | ${PHASE_TIMES[$i]} |"; done
        echo
        echo "<details><summary>assertions</summary>"
        echo
        sed 's/^/- /' "$CASE_OUT/assertions.txt" 2>/dev/null || true
        echo
        echo "</details>"
    } >"$f"
    if [[ -n ${GITHUB_STEP_SUMMARY:-} ]]; then cat "$f" >>"$GITHUB_STEP_SUMMARY"; fi
    printf '%s\t%s\t%s\n' "$CASE" "$result" "$dur" >"$CASE_OUT/result.tsv"
}

# ---------------------------------------------------------------------------
# Reading a herd. The herd under test is named by use_herd; a case with two (mutual DR) switches.
H_NS=orders H_CS=orders-api H_SVC=orders-api H_DB=orders-db H_APP=orders-app H_REPLICAS=6 H_MINREADY=1
use_herd() { # NAMESPACE NAME [DB GROUP] [APP GROUP]
    H_NS=$1 H_CS=$2 H_SVC=$2
    H_DB=${3:-orders-db} H_APP=${4:-orders-app}
    H_REPLICAS=$(kh -n "$H_NS" get cattleset "$H_CS" -o jsonpath='{.spec.replicas}' 2>/dev/null || echo 0)
    H_MINREADY=$(kh -n "$H_NS" get cattleset "$H_CS" -o jsonpath='{.spec.admission.minReadyReplicas}' 2>/dev/null || true)
    H_MINREADY=${H_MINREADY:-1}
    APP_URL=http://$H_SVC.$H_NS.svc.cluster.local/cgi-bin/orders
}
mw_name() { echo "cattleset-$H_NS-$H_CS"; }
cs_json() { kh -n "$H_NS" get cattleset "$H_CS" -o json; }
json_list() {
    if (($# == 0)); then echo '[]'; else printf '%s\n' "$@" | jq -Rsc 'split("\n") | map(select(length > 0)) | sort'; fi
}
serving_is() { [[ $(cs_json | jq -c '(.status.servingDCs // []) | sort') == "$(json_list "$@")" ]]; }
serving_now() { cs_json | jq -c '(.status.servingDCs // []) | sort'; }
cond_is() { [[ $(cs_json | jq -r --arg t "$1" '.status.conditions[]? | select(.type == $t) | .status') == "$2" ]]; }
site_field() { cs_json | jq -r --arg dc "$1" --arg f "$2" '.status.sites[]? | select(.clusterName == $dc) | .[$f] // empty'; }
derived_mode_is() { [[ $(cs_json | jq -r '.status.derivedMode') == "$1" ]]; }

# rendered_replicas DC: what the hub rendered for the site (its ManifestWork), -1 when there is none
rendered_replicas() {
    kh -n "$1" get manifestwork "$(mw_name)" -o json 2>/dev/null |
        jq '[.spec.workload.manifests[] | select(.kind == "Deployment")][0].spec.replicas // -1'
}
rendered_is() { [[ $(rendered_replicas "$1") == "$2" ]]; }
rendered_hpa_floor() {
    kh -n "$1" get manifestwork "$(mw_name)" -o json 2>/dev/null |
        jq '[.spec.workload.manifests[] | select(.kind == "HorizontalPodAutoscaler")][0].spec.minReplicas // -1'
}
hpa_floor_is() { [[ $(rendered_hpa_floor "$1") == "$2" ]]; }
# live_replicas DC / live_available DC: the Deployment in the Member, as the work agent applied it
live_replicas() { k "$1" --request-timeout=10s -n "$H_NS" get deploy "$H_CS" -o jsonpath='{.spec.replicas}' 2>/dev/null || echo -1; }
live_available() { k "$1" --request-timeout=10s -n "$H_NS" get deploy "$H_CS" -o jsonpath='{.status.availableReplicas}' 2>/dev/null || true; }
live_is() { [[ $(live_replicas "$1") == "$2" ]]; }
available_is() { [[ $(live_available "$1" | sed 's/^$/0/') == "$2" ]]; }
available_ge() { (($(live_available "$1" | sed 's/^$/0/') >= $2)); }

# The gate, read where it acts: the Service in the Member.
svc_json() { k "$1" --request-timeout=10s -n "$H_NS" get svc "$H_SVC" -o json; }
ADM_TERM=apps.k8s.appscode.com/admitted
svc_admitted() { svc_json "$1" | jq -e --arg t "$ADM_TERM" '.spec.selector | has($t) | not' >/dev/null; }
svc_closed() { svc_json "$1" | jq -e --arg t "$ADM_TERM" '.spec.selector | has($t)' >/dev/null; }
svc_reason() { svc_json "$1" | jq -r '.metadata.annotations["apps.k8s.appscode.com/admission"] // ""'; }
svc_reason_is() { [[ $(svc_reason "$1") == "$2" ]]; }
# ready_eps DC [NS] [SVC]: ready endpoints behind the Service, 0 when the Member does not answer
ready_eps() {
    k "$1" --request-timeout=3s -n "${2:-$H_NS}" get endpointslice -l "kubernetes.io/service-name=${3:-$H_SVC}" -o json 2>/dev/null |
        jq '[.items[].endpoints[]? | select(.conditions.ready != false)] | length' 2>/dev/null || echo 0
}
eps_is() { [[ $(ready_eps "$1") == "$2" ]]; }
eps_some() { (($(ready_eps "$1") > 0)); }

# work_synced DC: the work agent of DC has applied the latest generation of every ManifestWork the hub keeps for it
work_synced() {
    kh -n "$1" get manifestwork -o json |
        jq -e '(.items | length) > 0 and all(.items[]; .metadata.generation == ([.status.conditions[]? | select(.type == "Applied") | .observedGeneration] | first))' >/dev/null
}
member() { kh get failovergroup "$H_APP" -o json | jq -c '[.status.members[]? | select(.kind == "CattleSet" and .name == "'"$H_CS"'")][0]'; }
member_dc_is() { member | jq -e --arg dc "$1" '.dc == $dc and ((.handoffTo // "") == "")' >/dev/null; }
member_handoff_is() { member | jq -e --arg dc "$1" '.handoffTo == $dc' >/dev/null; }
annotation_of() { cs_json | jq -r --arg k "$1" '.metadata.annotations[$k] // ""'; }
annotation_is() { [[ $(annotation_of "$1") == "$2" ]]; }
phase_of_app_group() { kh get failovergroup "$H_APP" -o jsonpath='{.status.phase}'; }

# The player of dr-controlplane, for the herd under test.
drc() { DRC_DB=$H_DB DRC_APP=$H_APP DRC_PAIRS=${DRC_PAIRS:-orders-db:orders-app:dc-a} "$ROOT/hack/mesh-lab/drc.sh" "$@"; }
DETECT=${DETECT:-10} # the played failure detector: a fixed wait. dr-controlplane's own detection (75 to 88 s for a stopped VM) is not measured here

# ---------------------------------------------------------------------------
# Request loops. hack/mesh-lab/traffic-lib.sh starts them (loops, one file per client) and every
# line is "START_MS HTTP_CODE SITE POD DURATION_MS". The application names its site after the node.
source "$ROOT/hack/mesh-lab/traffic-lib.sh"
SITE_OF() { echo "${SITE_PREFIX}$1"; } # SITE_OF dc-a -> e2e-dc-a

# loops_stop: end the running loops. A loop writes every 0.1 s, so killing the exec that carries it
# (or the process on the host) ends it at its next write.
loops_stop() {
    local p
    # a case whose loops run in containers that docker exec carries (it does not pass a closed pipe on to the process) ends them itself
    if declare -F clients_stop >/dev/null; then clients_stop; fi
    for p in "${LOOP_PIDS[@]:-}"; do kill "$p" 2>/dev/null || true; done
    wait "${LOOP_PIDS[@]:-}" 2>/dev/null || true
    LOOP_PIDS=()
    sleep 3
}

# loop_count FILE SITE FROM_MS TO_MS: 200s answered by SITE ("any" counts every site) in (FROM, TO]
loop_count() { awk -v s="$2" -v a="$3" -v b="${4:-9999999999999}" '$1 > a && $1 <= b && $2 == 200 && (s == "any" || $3 == s) {n++} END {print n + 0}' "$1"; }
# loop_total FILE FROM_MS TO_MS: requests started in (FROM, TO]
loop_total() { awk -v a="$2" -v b="${3:-9999999999999}" '$1 > a && $1 <= b {n++} END {print n + 0}' "$1"; }
# loop_first FILE SITE AFTER_MS: when SITE first answered after AFTER_MS, empty when it never did
loop_first() { awk -v s="$2" -v a="$3" '$1 > a && $2 == 200 && $3 == s {print $1; exit}' "$1"; }

# Where the closed site's own pods are asked: the application logs every request (busybox httpd -vv),
# so the count of its log lines is the number of requests its pods answered. 0 means nothing reached them.
app_requests() { # DC [NS] [SELECTOR]
    local n=0 p c
    for p in $(k "$1" --request-timeout=15s -n "${2:-$H_NS}" get pod -l "${3:-app=$H_CS}" -o name 2>/dev/null); do
        c=$(k "$1" --request-timeout=15s -n "${2:-$H_NS}" logs "$p" -c api 2>/dev/null | grep -c 'cgi-bin/orders' || true)
        n=$((n + c))
    done
    echo "$n"
}

# ---------------------------------------------------------------------------
# Sampling both Members' endpoints, to see whether two sites are ever open at the same moment.
SAMPLE_PIDS=()
sampler_start() { # FILE: "MS COUNT_A COUNT_B" every 0.3 s until FILE.stop exists
    local f=$1
    : >"$f"
    rm -f "$f.stop"
    (
        while [[ ! -f $f.stop ]]; do
            echo "$(ms) $(ready_eps dc-a) $(ready_eps dc-b)" >>"$f"
            sleep 0.3
        done
    ) &
    SAMPLE_PIDS+=($!)
}
sampler_stop() {
    local f
    for f in "$@"; do touch "$f.stop"; done
    wait "${SAMPLE_PIDS[@]:-}" 2>/dev/null || true
    SAMPLE_PIDS=()
    for f in "$@"; do rm -f "$f.stop"; done
}
# sampler_overlap FILE: samples in which both Members had endpoints
sampler_overlap() { awk '$2 > 0 && $3 > 0 {n++} END {print n + 0}' "$1"; }
# sampler_first_zero FILE COL AFTER_MS: the first sample after AFTER_MS in which column COL (2 = dc-a, 3 = dc-b) is 0
sampler_first_zero() { awk -v c="$2" -v a="$3" '$1 >= a && $c == 0 {print $1; exit}' "$1"; }
