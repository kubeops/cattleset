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

# Plays dr-controlplane's per-DC agents and the KubeDB operator for the mesh lab, as
# hack/e2e-kind.sh does for one cluster. Neither is available here.
#
#   drc.sh start            renew the Leases on the hub and the scope markers on each
#                           reachable Member, every 3 s (a Member that does not answer
#                           stops getting its health Lease and its marker renewed)
#   drc.sh stop
#   drc.sh seed             FailoverGroups orders-db and orders-app, Leases, markers
#   drc.sh move DC          what a failover or planned switchover does, in the order
#                           dr-controlplane does it: database Lease and group, promotion
#                           (the pod label the database Service selects, and the markers),
#                           then the application Lease and group
#   drc.sh state            prints the database's and the application's active DC
#
# hack/e2e-arch splits that move into the steps a case needs to look between, and plays
# the write freeze of a planned switchover:
#
#   drc.sh quiesce DC       the marker names DC as quiescing (its gate closes: writes are frozen
#                           on the old holder before the database moves)
#   drc.sh lease-db DC      the database's Lease and group move and the markers follow; the
#                           database is not writable on DC yet (its Service has no endpoint)
#   drc.sh promote DC       the database pod of DC becomes the primary, the others standbys
#   drc.sh move-db DC       lease-db and promote, in the order move has always used
#   drc.sh move-app DC      the application's Lease and group follow
#   drc.sh app-status       gives each application group the status dr-controlplane would
#
# DRC_PAIRS="DB:APP[:DC] ..." names the database groups and the application groups played, and the DC
# each database starts as primary in (default: orders-db:orders-app:dc-a). DRC_PAIRS=none plays no
# pair: a stateless herd, or a leaderless database that has no Lease. DRC_DB and DRC_APP choose the
# pair a per-pair command acts on (default orders-db and orders-app).
#
# Not played faithfully: there is no replication (the two databases are independent
# instances), and no fencing of the old primary beyond relabeling its pod.

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
mkdir -p "$LAB/state"
PIDFILE=$LAB/state/drc.pid
PAIRS=${DRC_PAIRS:-orders-db:orders-app:dc-a}
[[ $PAIRS == none ]] && PAIRS=
DB=${DRC_DB:-orders-db}
APP=${DRC_APP:-orders-app}

# st NAME: where the pair's state is kept. The default pair keeps the file names the other labs read.
st() {
    if [[ $DB == orders-db ]]; then echo "$LAB/state/$1"; else echo "$LAB/state/$1.$DB"; fi
}

lease() { # NAME HOLDER
    kh apply -f - >/dev/null <<CFG
apiVersion: coordination.k8s.io/v1
kind: Lease
metadata:
  name: $1
  namespace: dc-failover
  annotations: {dr.open-cluster-management.io/member-dcs: "dc-a,dc-b"}
spec: {holderIdentity: "$2", leaseDurationSeconds: 45, acquireTime: "$(now_micro)", renewTime: "$(now_micro)"}
CFG
}

group_status() { # GROUP DC [members-json]
    local members=${3:-[]}
    kh patch failovergroup "$1" --subresource=status --type=merge \
        -p "{\"status\":{\"activeDC\":\"$2\",\"phase\":\"Steady\",\"members\":$members}}" >/dev/null
}

db_members() { # DC
    echo "[{\"apiGroup\":\"kubedb.com\",\"kind\":\"Postgres\",\"namespace\":\"db\",\"name\":\"$DB\",\"dc\":\"$1\",\"ready\":true,\"observedAt\":\"$(now_sec)\"}]"
}

alive() { kubectl --context "kind-${PFX}$1" --request-timeout=3s get --raw /readyz >/dev/null 2>&1; }

marker() { # DC ACTIVE
    local q=""
    [[ -s $(st quiesce) ]] && q=$(cat "$(st quiesce)")
    k "$1" --request-timeout=5s apply -f - >/dev/null 2>&1 <<CFG || true
apiVersion: v1
kind: ConfigMap
metadata: {name: primary-dc-$DB, namespace: dc-failover}
data: {activeDC: "$2", renewTime: "$(now_sec)"${q:+, quiesce: "$q"}}
CFG
}

# each_pair CMD...: run CMD with DB and APP set to every played pair, and DC0 to its starting DC
each_pair() {
    local pair
    for pair in $PAIRS; do
        IFS=: read -r DB APP DC0 <<<"$pair"
        DC0=${DC0:-dc-a}
        "$@"
    done
}

renew_pair() {
    local dc dbdc
    dbdc=$(cat "$(st db-dc)")
    kh -n dc-failover patch lease "primary-dc-$DB" --type=merge -p "{\"spec\":{\"renewTime\":\"$(now_micro)\"}}" >/dev/null 2>&1 || true
    kh -n dc-failover patch lease "primary-dc-$APP" --type=merge -p "{\"spec\":{\"renewTime\":\"$(now_micro)\"}}" >/dev/null 2>&1 || true
    for dc in $ALIVE; do marker "$dc" "$dbdc"; done
}

renew_once() {
    local dc
    # which Members answer is asked once a cycle: a stopped one costs its timeout once, not once per pair
    ALIVE=""
    for dc in "${DCS[@]}"; do
        if alive "$dc"; then ALIVE="$ALIVE $dc"; fi
    done
    each_pair renew_pair
    kh -n dc-failover patch lease dc-health-arbiter --type=merge -p "{\"spec\":{\"renewTime\":\"$(now_micro)\"}}" >/dev/null 2>&1 || true
    for dc in $ALIVE; do
        kh -n dc-failover patch lease "dc-health-$dc" --type=merge -p "{\"spec\":{\"renewTime\":\"$(now_micro)\"}}" >/dev/null 2>&1 || true
    done
}

seed_pair() {
    local dc
    kh get failovergroup "$DB" >/dev/null 2>&1 || kh apply -f - >/dev/null <<CFG
apiVersion: apps.k8s.appscode.com/v1
kind: FailoverGroup
metadata: {name: $DB}
CFG
    # the application's group is created by the application's manifests; it needs its status once it exists
    lease "primary-dc-$DB" "$DC0"
    lease "primary-dc-$APP" "$DC0"
    group_status "$DB" "$DC0" "$(db_members "$DC0")"
    for dc in "${DCS[@]}"; do marker "$dc" "$DC0"; done
    echo "$DC0" >"$(st db-dc)"
    echo "$DC0" >"$(st app-dc)"
    : >"$(st quiesce)"
}

do_lease_db() { # DC
    : >"$(st quiesce)"
    lease "primary-dc-$DB" "$1"
    group_status "$DB" "$1" "$(db_members "$1")"
    echo "$1" >"$(st db-dc)"
    local dc
    for dc in "${DCS[@]}"; do if alive "$dc"; then marker "$dc" "$1"; fi; done
    echo "$(ms) db lease moved to $1"
}

do_promote() { # DC: the database pod of DC is the primary, every other DC's is a standby
    local dc
    for dc in "${DCS[@]}"; do
        if [[ $dc == "$1" ]]; then
            k "$dc" -n db label pod -l "app=$DB" role=primary --overwrite >/dev/null
        else
            k "$dc" -n db label pod -l "app=$DB" role=standby --overwrite >/dev/null 2>&1 || true
        fi
    done
    echo "$(ms) $1 promoted"
}

do_move_db() { # DC: the order move has always used: Lease and group, promotion, then the markers
    local to=$1 dc
    : >"$(st quiesce)"
    lease "primary-dc-$DB" "$to"
    group_status "$DB" "$to" "$(db_members "$to")"
    do_promote "$to"
    echo "$to" >"$(st db-dc)"
    for dc in "${DCS[@]}"; do if alive "$dc"; then marker "$dc" "$to"; fi; done
    echo "$(ms) db moved to $to"
}

do_move_app() { # DC
    lease "primary-dc-$APP" "$1"
    kh patch failovergroup "$APP" --subresource=status --type=merge -p "{\"status\":{\"activeDC\":\"$1\",\"phase\":\"Steady\"}}" >/dev/null 2>&1 || true
    echo "$1" >"$(st app-dc)"
    echo "$(ms) app moved to $1"
}

app_status() {
    kh patch failovergroup "$APP" --subresource=status --type=merge -p "{\"status\":{\"activeDC\":\"$(cat "$(st app-dc)")\",\"phase\":\"Steady\"}}" >/dev/null
}

case "${1:-}" in
    seed)
        lease dc-health-dc-a dc-a
        lease dc-health-dc-b dc-b
        lease dc-health-arbiter arbiter
        each_pair seed_pair
        ;;
    start)
        [[ -f $PIDFILE ]] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null && {
            echo "already running"
            exit 0
        }
        (
            set +e
            while true; do
                renew_once
                sleep 3
            done
        ) >"$LAB/state/drc.log" 2>&1 &
        echo $! >"$PIDFILE"
        ;;
    stop)
        [[ -f $PIDFILE ]] && kill "$(cat "$PIDFILE")" 2>/dev/null || true
        rm -f "$PIDFILE"
        ;;
    quiesce)
        echo "$2" >"$(st quiesce)"
        for dc in "${DCS[@]}"; do if alive "$dc"; then marker "$dc" "$(cat "$(st db-dc)")"; fi; done
        echo "$(ms) $2 quiescing"
        ;;
    lease-db)
        do_lease_db "$2"
        ;;
    promote)
        do_promote "$2"
        ;;
    move-db)
        do_move_db "$2"
        ;;
    move-app)
        do_move_app "$2"
        ;;
    move)
        do_move_db "$2"
        # the application follows once its database does
        do_move_app "$2"
        ;;
    app-status)
        each_pair app_status
        ;;
    state)
        echo "db=$(cat "$(st db-dc)") app=$(cat "$(st app-dc)")"
        ;;
    *)
        sed -n '/^# Plays/,/^# Not played/p' "$0" | head -40
        exit 2
        ;;
esac
