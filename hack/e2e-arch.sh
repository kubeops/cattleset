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

# Runs a reference architecture of design/ on real clusters and asserts its behavior: kind clusters
# with real OCM, the hub controller with its webhook and the gate agents built from this checkout,
# the design's own manifests, and request loops. A violation fails the run. The GitHub workflow
# (.github/workflows/e2e-arch.yml) calls exactly this, one case per job.
#
#   hack/e2e-arch.sh list [--json]     the cases
#   hack/e2e-arch.sh hot-standby       one case, by name (or by its number: 01)
#   hack/e2e-arch.sh istio k8gb-gslb   several, one after the other
#   hack/e2e-arch.sh anycast           every case whose name begins "anycast-" (MetalLB and Cilium); so does the number: 09
#   hack/e2e-arch.sh all               every case, each in a fresh lab; a failure does not stop the next
#   hack/e2e-arch.sh check             the list, the cases' files and the workflow agree
#   hack/e2e-arch.sh versions          every pinned version
#   hack/e2e-arch.sh clean             delete what a run left (clusters, containers, network of this lab only)
#
# Environment:
#   KEEP=1               leave the clusters up after the run, for inspection (kubeconfig: $E2E_HOME/lab/kubeconfig)
#   E2E_OUT=DIR          where logs, results, summaries and failure dumps go (default $E2E_HOME/out)
#   E2E_HOME=DIR         the lab's directory (default ~/.cache/cattleset-e2e); install-tools.sh puts the pinned
#                        kind, kubectl and helm in $E2E_HOME/bin, which is used first when it exists
#   E2E_LAYOUT=auto|three|two   three clusters (hub, dc-a, dc-b) or two (hub on dc-b); auto picks three when
#                        fs.inotify.max_user_instances is at least 512
#   E2E_TIME_FACTOR=N    multiplies every time bound, for a slower machine
#   E2E_SKIP_BUILD=1     reuse the images of an earlier run
#   REUSE=1              do not delete the lab first, and when the clusters of a KEEP=1 run are up, use them as they are
#                        (only for iterating on a case: objects the earlier run left are still there)
#
# Adding a case: a line in hack/e2e-arch/cases.txt, an option in the workflow's choice list, and
# hack/e2e-arch/case-NAME.sh. "check" fails until all three agree.

set -euo pipefail

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$HERE/.." && pwd)
E2E=$HERE/e2e-arch
CASES=$E2E/cases.txt
WORKFLOW=$ROOT/.github/workflows/e2e-arch.yml

usage() {
    sed -n '/^# Runs a reference/,/^# choice list/p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
    exit "${1:-2}"
}

# registry: "name|doc|platform|minutes|title", whitespace around the separators removed
registry() {
    sed -e '/^#/d' -e '/^[[:space:]]*$/d' -e 's/[[:space:]]*|[[:space:]]*/|/g' -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' "$CASES"
}
case_names() { registry | cut -d'|' -f1; }

# resolve WORD: the cases a word names, one per line. A case name is that case. Otherwise a word is the number of a design
# document (09: every case that runs it) or the beginning of names (anycast: anycast-metallb and anycast-cilium).
resolve() {
    local n
    n=$(registry | awk -F'|' -v x="$1" '$1 == x {print $1}')
    [[ -n $n ]] || n=$(registry | awk -F'|' -v x="$1" '$2 == x || index($1, x "-") == 1 {print $1}')
    [[ -n $n ]] || {
        echo "unknown case '$1'; the cases are: $(case_names | tr '\n' ' ')" >&2
        exit 2
    }
    echo "$n"
}
# case_groups: the words that name several cases by the beginning of their names (the first word of the name, when more than one case has it)
case_groups() { case_names | sed 's/-.*//' | sort | uniq -d; }
# workflow_choices: what the workflow's choice list must offer: all, then each case in order, a group before its first case
workflow_choices() {
    echo all
    local n g seen=" "
    while read -r n; do
        g=${n%%-*}
        if [[ $seen != *" $g "* ]] && case_groups | grep -qx "$g"; then
            echo "$g"
            seen="$seen$g "
        fi
        echo "$n"
    done < <(case_names)
}

cmd_list() {
    if [[ ${1:-} == --json ]]; then
        registry | jq -Rn '[inputs | split("|") | {name: .[0], doc: .[1], platform: .[2], timeout: (.[3] | tonumber), title: .[4]}]'
    else
        registry | awk -F'|' '{printf "%-16s %s  %-12s %3s min  %s\n", $1, $2, $3, $4, $5}'
    fi
}

# the choice list of the workflow, in order
workflow_options() {
    awk '/^ +options:$/ {f = 1; next} f && /^ +- / {sub(/^ +- /, ""); print; next} f {exit}' "$WORKFLOW"
}

cmd_check() {
    local bad=0 name doc platform minutes title n
    n=$(registry | wc -l)
    ((n >= 8)) || {
        echo "check: only $n cases in $CASES, expected at least the 8 architectures of 01 to 08" >&2
        exit 1
    }
    [[ $(case_names | sort | uniq -d | wc -l) == 0 ]] || {
        echo "check: a case name appears twice in $CASES" >&2
        bad=1
    }
    while IFS='|' read -r name doc platform minutes title; do
        [[ -n $title && $minutes =~ ^[0-9]+$ ]] || {
            echo "check: malformed line for '$name' in $CASES" >&2
            bad=1
        }
        case $platform in base | istio | slice | k8gb | bgp-metallb | bgp-cilium) ;; *)
            echo "check: $name: unknown platform '$platform'" >&2
            bad=1
            ;;
        esac
        [[ -f $E2E/case-$name.sh ]] || {
            echo "check: $name has no hack/e2e-arch/case-$name.sh" >&2
            bad=1
        }
        ls "$ROOT/design/$doc"-*.md >/dev/null 2>&1 || {
            echo "check: $name names design document $doc, and design/$doc-*.md does not exist" >&2
            bad=1
        }
    done < <(registry)
    for f in "$E2E"/case-*.sh; do
        name=${f##*/case-}
        name=${name%.sh}
        case_names | grep -qx "$name" || {
            echo "check: $f is not in $CASES" >&2
            bad=1
        }
    done
    [[ -f $WORKFLOW ]] || {
        echo "check: $WORKFLOW does not exist" >&2
        exit 1
    }
    if [[ $(workflow_options | tr '\n' ' ') != "$(workflow_choices | tr '\n' ' ')" ]]; then
        echo "check: the workflow's choice list is [$(workflow_options | tr '\n' ' ')], want [$(workflow_choices | tr '\n' ' ')]" >&2
        bad=1
    fi
    ((bad == 0)) || exit 1
    echo "e2e-arch check: $n cases, their files and the workflow's choice list agree"
}

cmd_versions() {
    (
        # shellcheck source=hack/e2e-arch/versions.sh
        source "$E2E/versions.sh"
        # shellcheck source=hack/mesh-lab/lib.sh
        source "$ROOT/hack/mesh-lab/lib.sh"
        cat <<EOF
kind                  $E2E_KIND_VERSION
kubectl               $E2E_KUBECTL_VERSION
helm                  $E2E_HELM_VERSION
node image            $NODE_IMAGE
OCM (clusteradm)      $OCM_VERSION
Istio                 $ISTIO_VERSION
MetalLB               $METALLB_VERSION
Calico                $CALICO_VERSION
KubeSlice charts      $KUBESLICE_VERSION (cert-manager chart $CERT_MANAGER_CHART_VERSION)
k8gb chart            $K8GB_VERSION
Envoy Gateway chart   $EG_VERSION
Gateway API CRDs      $E2E_GATEWAY_API_VERSION
Cilium chart          $CILIUM_VERSION
FRRouting (router)    $FRR_IMAGE
EOF
    )
}

cmd_clean() {
    CASE=clean
    export CASE
    # shellcheck source=hack/e2e-arch/lib.sh
    source "$E2E/lib.sh"
    # shellcheck source=hack/e2e-arch/platform.sh
    source "$E2E/platform.sh"
    lab_down
    echo "deleted the clusters, containers and network of the e2e lab ($PFX*, $NET)"
}

# ---------------------------------------------------------------------------
# One case, in this process. It is run by a process of its own (see cmd_run) so that nothing of one
# case is left in the shell of the next.
one() {
    local name=$1 line
    line=$(registry | awk -F'|' -v n="$name" '$1 == n')
    [[ -n $line ]] || usage
    export CASE=$name
    rm -rf "${E2E_OUT:-${E2E_HOME:-${XDG_CACHE_HOME:-$HOME/.cache}/cattleset-e2e}/out}/$name"
    # shellcheck source=hack/e2e-arch/lib.sh
    source "$E2E/lib.sh"
    # shellcheck source=hack/e2e-arch/platform.sh
    source "$E2E/platform.sh"
    # shellcheck source=hack/e2e-arch/scenarios.sh
    source "$E2E/scenarios.sh"
    IFS='|' read -r _ CASE_DOC CASE_PLATFORM CASE_MINUTES CASE_TITLE <<<"$line"
    exec > >(tee -a "$CASE_OUT/run.log") 2>&1

    trap 'LAST_CMD=$BASH_COMMAND LAST_LINE=${BASH_SOURCE[0]##*/}:$LINENO' ERR
    set -E
    trap 'rc=$?; trap - EXIT; finish "$rc"' EXIT
    trap 'exit 130' INT TERM

    echo "case $name (design $CASE_DOC, platform $CASE_PLATFORM): $CASE_TITLE"
    E2E_NEED_TOOLS=
    [[ $CASE_PLATFORM == k8gb ]] && E2E_NEED_TOOLS=dig
    preflight
    choose_layout
    [[ ${REUSE:-} == 1 ]] || lab_down
    # shellcheck disable=SC1090
    source "$E2E/case-$name.sh"
    export DRC_PAIRS=${CASE_PAIRS:-orders-db:orders-app:dc-a}
    if [[ ${REUSE:-} == 1 ]] && lab_is_up; then
        note "REUSE=1: the clusters of a kept run are up, the platform is not built again"
    elif declare -F case_up >/dev/null; then
        case_up
    else
        default_up
    fi
    case_run
    phase_end
    settle_deferred
}

# default_up: the layer the registry names, with what its cases share
default_up() {
    case $CASE_PLATFORM in
        base)
            base_up 0 0 ""
            traffic_crds
            clients_up
            ;;
        istio)
            base_up 1 0 istio
            for dc in "${DCS[@]}"; do k "$dc" apply -f "$ROOT/deploy/spoke-work-agent-traffic.yaml" >/dev/null; done
            istio_up
            ;;
        slice)
            base_up 1 1 ""
            slice_up
            ;;
        k8gb)
            base_up 1 0 ""
            k8gb_up
            clients_up
            ;;
        bgp-metallb)
            base_up 1 0 ""
            bgp_up metallb
            ;;
        bgp-cilium)
            base_up 0 0 "" 1
            bgp_up cilium
            ;;
    esac
}

finish() { # EXIT status
    local rc=$1
    if ((rc != 0)); then
        [[ -n $FAILED ]] || FAILED="the script stopped with status $rc in '${LAST_CMD:-?}' (${LAST_LINE:-?}) during: ${CUR_PHASE:-startup}"
        printf '\n  FAIL: %s\n' "$FAILED" >&2
        dump_diagnostics || true
        write_summary FAIL || true
    else
        write_summary PASS || true
        printf '\nPASSED %s: %s assertions\n' "$CASE" "$PASS"
    fi
    if [[ -n ${KEEP:-} ]]; then
        echo "kept the clusters (KEEP=1); kubeconfig: $KUBECONFIG; delete them with hack/e2e-arch.sh clean"
    else
        lab_down || true
    fi
    sleep 0.3
    exit "$rc"
}

# cmd_run NAME...: each case in a process of its own; a failed case does not stop the next one
cmd_run() {
    local names=() n rc=0 res out found
    if [[ $* == all ]]; then
        mapfile -t names < <(case_names)
    else
        for n in "$@"; do
            found=$(resolve "$n") || exit 2
            mapfile -t -O "${#names[@]}" names <<<"$found"
        done
    fi
    if ((${#names[@]} == 1)); then
        one "${names[0]}"
        return
    fi
    local results=()
    for n in "${names[@]}"; do
        echo "##### $n"
        if "${BASH_SOURCE[0]}" --one "$n"; then res=PASS; else
            res=FAIL
            rc=1
        fi
        out=${E2E_OUT:-${E2E_HOME:-${XDG_CACHE_HOME:-$HOME/.cache}/cattleset-e2e}/out}
        results+=("$res $n $(cut -f3 "$out/$n/result.tsv" 2>/dev/null || echo ?)s")
    done
    echo
    echo "e2e-arch results:"
    printf '  %s\n' "${results[@]}"
    return $rc
}

case ${1:-} in
    "" | -h | --help | help) usage 0 ;;
    list) shift && cmd_list "$@" ;;
    check) cmd_check ;;
    versions) cmd_versions ;;
    clean) cmd_clean ;;
    --one) one "$2" ;;
    *) cmd_run "$@" ;;
esac
