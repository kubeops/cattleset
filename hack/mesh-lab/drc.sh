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
# Not played faithfully: there is no replication (the two databases are independent
# instances), and no fencing of the old primary beyond relabeling its pod.

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
mkdir -p "$LAB/state"
PIDFILE=$LAB/state/drc.pid
DB=orders-db
APP=orders-app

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

alive() { kubectl --context "kind-cattleset-$1" --request-timeout=3s get --raw /readyz >/dev/null 2>&1; }

marker() { # DC ACTIVE
    k "$1" --request-timeout=5s apply -f - >/dev/null 2>&1 <<CFG || true
apiVersion: v1
kind: ConfigMap
metadata: {name: primary-dc-$DB, namespace: dc-failover}
data: {activeDC: "$2", renewTime: "$(now_sec)"}
CFG
}

renew_once() {
    local dbdc appdc dc
    dbdc=$(cat "$LAB/state/db-dc")
    appdc=$(cat "$LAB/state/app-dc")
    kh -n dc-failover patch lease "primary-dc-$DB" --type=merge -p "{\"spec\":{\"renewTime\":\"$(now_micro)\"}}" >/dev/null 2>&1 || true
    kh -n dc-failover patch lease "primary-dc-$APP" --type=merge -p "{\"spec\":{\"renewTime\":\"$(now_micro)\"}}" >/dev/null 2>&1 || true
    kh -n dc-failover patch lease dc-health-arbiter --type=merge -p "{\"spec\":{\"renewTime\":\"$(now_micro)\"}}" >/dev/null 2>&1 || true
    for dc in "${DCS[@]}"; do
        if alive "$dc"; then
            kh -n dc-failover patch lease "dc-health-$dc" --type=merge -p "{\"spec\":{\"renewTime\":\"$(now_micro)\"}}" >/dev/null 2>&1 || true
            marker "$dc" "$dbdc"
        fi
    done
    : "$appdc"
}

case "${1:-}" in
    seed)
        kh get failovergroup "$DB" >/dev/null 2>&1 || kh apply -f - >/dev/null <<CFG
apiVersion: apps.k8s.appscode.com/v1
kind: FailoverGroup
metadata: {name: $DB}
CFG
        # orders-app is created by the application's manifests; it needs its status once it exists.
        lease "primary-dc-$DB" dc-a
        lease "primary-dc-$APP" dc-a
        lease dc-health-dc-a dc-a
        lease dc-health-dc-b dc-b
        lease dc-health-arbiter arbiter
        group_status "$DB" dc-a "$(db_members dc-a)"
        for dc in "${DCS[@]}"; do marker "$dc" dc-a; done
        echo dc-a >"$LAB/state/db-dc"
        echo dc-a >"$LAB/state/app-dc"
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
    move)
        to=$2
        from=$(cat "$LAB/state/db-dc")
        lease "primary-dc-$DB" "$to"
        group_status "$DB" "$to" "$(db_members "$to")"
        # promotion: the database Service selects role=primary
        k "$from" -n db label pod -l app=orders-db role=standby --overwrite >/dev/null 2>&1 || true
        k "$to" -n db label pod -l app=orders-db role=primary --overwrite >/dev/null
        echo "$to" >"$LAB/state/db-dc"
        for dc in "${DCS[@]}"; do alive "$dc" && marker "$dc" "$to"; done
        echo "$(ms) db moved to $to"
        # the application follows once its database does
        lease "primary-dc-$APP" "$to"
        kh patch failovergroup "$APP" --subresource=status --type=merge -p "{\"status\":{\"activeDC\":\"$to\",\"phase\":\"Steady\"}}" >/dev/null 2>&1 || true
        echo "$to" >"$LAB/state/app-dc"
        echo "$(ms) app moved to $to"
        ;;
    state)
        echo "db=$(cat "$LAB/state/db-dc") app=$(cat "$LAB/state/app-dc")"
        ;;
    *)
        sed -n '/^# Plays/,/^# Not played/p' "$0" | head -20
        exit 2
        ;;
esac
