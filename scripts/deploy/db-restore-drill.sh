#!/usr/bin/env bash
#
# scripts/deploy/db-restore-drill.sh
# ==================================
#
# Capability: db.restoreDrill -- restore the live database server's backups
# into a temporary copy beside it, prove that the copy holds what the last
# backup holds and is usable, tear it down, and report the timings.
#
# Epic memql#3842, task memql#3849. A backup's EXISTENCE proves nothing; its
# RESTORE proves everything. This turns "we have backups" into a routine with a
# number attached -- the measured RTO -- instead of a hope with a green
# checkbox.
#
# IT RESTORES WHAT THE LIVE SERVER WRITES. A store keeps its backups in series,
# one per server name. A database rebuilt under the same Cluster name must
# start a new series (parameter serverName of its WAL archiver plugin), and the
# old one stays in the store, complete and restorable. So the store and the
# series are read from the live Cluster's archiver, never assumed; an archiver
# that names no series writes under the Cluster's name, which is the plugin's
# default. This script once took the Cluster's name for the series, and after
# such a rebuild it restored the database before the live one, found rows, and
# passed.
#
# THE COPY ARCHIVES NOWHERE, and that is the single most important line in this
# script. A recovered Cluster given the Barman plugin as its WAL archiver would
# start writing ITS OWN timeline into the SAME object store it was restored
# from -- so a routine drill would pollute the backups of the system it exists
# to protect, and the damage would be invisible until the next real recovery
# picked the wrong timeline. The Cluster below therefore declares `plugins: []`:
# it can read the store through externalClusters to recover, and has no
# archiver at all. The account it runs under may write to the store (see below),
# so nothing else would stop it.
#
# IT RUNS BESIDE THE LIVE SERVER AND READS THE STORE AS THE LIVE SERVER. Where
# the store trusts a workload identity (Azure Blob), its federated credential
# names one subject: the live server's ServiceAccount in its namespace. A copy
# in another namespace, or with an account of its own, is refused. So the copy
# lives in the live server's namespace, under its ServiceAccount and with its
# workload-identity label.
#
#   The alternative is a second credential for the drill. That is one more
#   standing way into every backup, for something that runs a few times a year.
#
#   A namespace of its own does not work against the local emulator either: the
#   store is reached there by Service names that resolve in one namespace only.
#   There was an option for it, --scratchNamespace. It is gone, because its
#   teardown also deleted a namespace the drill had not made.
#
# WHAT KEEPS THE COPY APART is its name, which gives it its own pods, disk and
# Services, and a NetworkPolicy of the same name that lets only the
# CloudNativePG operator connect to it: it is a second copy of all the data,
# with the same passwords. The rule is made before the copy and removed after
# the copy's last pod. What the copy itself may reach stays open, because it
# needs the store and the API server. The checks go through kubectl exec, which
# the rule does not concern. A cluster that runs no network policy engine (AKS
# as azure-provision.sh creates it) ignores the rule: there the copy is as
# reachable as the live server, and only the passwords protect either.
#
# WHAT IT ASSERTS, beyond "the pods started":
#
#   1. the cluster reaches Ready from a recovery bootstrap
#        RTO, measured rather than estimated.
#   2. the copy is the live server's database, up to its last backup or later
#        whatever series was read. It must have the live server's system
#        identifier, and its recovery must have gone past the end of the last
#        completed Backup (with --recoveryTarget, the last one completed before
#        that moment). Measured in positions in the log, not by the age of the
#        newest row: a database nobody writes to has old rows and good backups.
#        Anything it cannot read fails the drill.
#        That Backup must be recent itself (--maxAgeHours): when archiving
#        stops, backups stop completing, and a copy that reaches the last of
#        them is as old as that one.
#   3. the critical schema is present ("MemoryNodes", the #657 /readyz
#      assertion) -- a restored database that answers connections but lacks the
#      schema would pass a naive check and fail the application.
#   4. the TimescaleDB continuous aggregates survived
#        the part of the schema most likely to be missed: they are TSL-only
#        objects, so a restore onto an Apache build or an image without the
#        extension loses exactly these and nothing else visible.
#   5. the rows can be counted
#        and their number is reported, because an empty-but-valid restore is
#        the failure a schema check alone waves through. Zero is only pointed
#        out: by (2) the copy is the live server's database, and that one may
#        hold nothing yet.
#
# SAFE BY CONSTRUCTION: it only reads the live server's objects, never repoints
# a DSN, and creates and deletes two objects, both called <cluster>-drill.
#
# Capability-script contract: docs/internal/design/capability-script-contract.md
# Exit codes: 0 ok | 2 bad param | 4 prerequisite missing | 5 the drill FAILED
#
# Refs: #3849 #3842 #2221

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/capability.sh
source "${SCRIPT_DIR}/../lib/capability.sh"

cap_init "db.restoreDrill" "Restore the live server's backups into a temporary copy and prove it."
cap_spec_param "sourceNamespace"  "namespace of the live server; the copy runs there too"
cap_spec_param "cluster"          "CNPG Cluster name of the live server"
cap_spec_param "timeout"          "seconds to allow for the copy to become Ready (default: 1800)"
cap_spec_param "maxAgeHours"      "fail if the last completed backup is older than this (default: 26)"
cap_spec_param "recoveryTarget"   "RFC3339 timestamp for point-in-time recovery (default: latest)"
cap_spec_param "keep"             "leave the copy behind for a post-mortem"

# CRDs by their full names: other operators have a `cluster` and a `backup` too.
CLUSTERS="clusters.postgresql.cnpg.io"
BACKUPS="backups.postgresql.cnpg.io"
OBJECT_STORES="objectstores.barmancloud.cnpg.io"

SRC_NS=""
CLUSTER=""
DRILL=""
KEEP="false"
LAUNCHED="false"
RECOVERY_TARGET=""

# The live server, as read_live_server finds it.
OBJECT_STORE=""
SERVER_NAME=""
IMAGE=""
DISK_SIZE=""
SERVICE_ACCOUNT=""
WORKLOAD_IDENTITY=""
RECOVERY_LIMITS=""
CLUSTER_UID=""
SYSTEM_ID=""

# What the copy has to reach, as read_last_backup finds it.
BACKUP=""
BACKUP_COMPLETED_AT=""
BACKUP_TIMELINE=""
BACKUP_LSN=""

function kc() { kubectl -n "$SRC_NS" "$@"; }

# Asks the copy. A query that fails answers nothing and leaves its reason in the
# log; what nothing means is for the check that asked.
function q() { kc exec "${DRILL}-1" -c postgres -- psql -U postgres -d memql -tAc "$1" || true; }

# The number behind a position in the log, "E2/67822958".
function lsn_value() { printf '%d' "$(((16#${1%/*} << 32) + 16#${1#*/}))"; }

# utc <RFC 3339 timestamp> -- the same moment as Kubernetes writes its own, so
# that the two compare as text. Fails on anything else, a timestamp without a
# zone included.
function utc() {
    python3 -c '
import datetime, re, sys
m = re.fullmatch(r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(\.\d+)?(Z|[+-]\d\d:\d\d)", sys.argv[1])
at = datetime.datetime.fromisoformat(m.group(1) + m.group(3).replace("Z", "+00:00"))
print(at.astimezone(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"))
' "$1" 2>/dev/null
}

# teardown -- removes the copy, once. Fails while any of it is left.
function teardown() {
    [[ "$LAUNCHED" == "true" ]] || return 0
    LAUNCHED="false"
    local remove_copy="kubectl -n ${SRC_NS} delete ${CLUSTERS} ${DRILL}"
    local remove_rule="kubectl -n ${SRC_NS} delete networkpolicy ${DRILL}"
    if [[ "$KEEP" == "true" ]]; then
        cap_warn "--keep set: leaving ${DRILL} in ${SRC_NS}, a copy of all the data. Remove it with: ${remove_copy} -- and, once its pods are gone: ${remove_rule}"
        return 0
    fi
    # CNPG owns the copy's pods and disk through ownerReferences, so they go
    # with it. The ServiceAccount is the live server's and stays.
    cap_info "Removing the copy ${DRILL} from ${SRC_NS}..."
    kc delete "$CLUSTERS" "$DRILL" --ignore-not-found --wait=false >&2 || true
    kc wait --for=delete pod -l "cnpg.io/cluster=${DRILL}" --timeout=120s >/dev/null 2>&1 || true
    local pods
    if pods="$(kc get pods -l "cnpg.io/cluster=${DRILL}" -o name)" && [[ -z "$pods" ]]; then
        kc delete networkpolicy "$DRILL" --ignore-not-found >&2 || true
    else
        cap_warn "${DRILL} still has pods, so its NetworkPolicy stays. Remove what is left with: ${remove_copy} -- and, once its pods are gone: ${remove_rule}"
        return 1
    fi
}

# _drill_on_exit -- the EXIT trap: tears down, then runs capability.sh's result
# guarantee with the status the script exited with, not teardown's.
function _drill_on_exit() {
    local rc=$?
    # errexit off: `(exit "$rc")` is a failing command whenever rc is non-zero,
    # and errexit would abandon the handler there, before the envelope.
    set +e
    # A signal can arrive inside a call whose output is redirected, and the
    # handler starts with that redirection. Back to the streams main saved.
    exec 1>&3 2>&4
    teardown
    (exit "$rc")
    _cap_on_exit
}

# read_live_server -- what the copy takes from the live Cluster: the store and
# the series its WAL archiver writes (the rule of component/recoverybundle), its
# image, disk size, identity and the limits a recovery checks, and its system
# identifier to recognise it by.
function read_live_server() {
    local cluster_json facts
    cluster_json="$(kc get "$CLUSTERS" "$CLUSTER" -o json)" \
        || cap_fail 4 "no CNPG Cluster '${CLUSTER}' in namespace '${SRC_NS}'"
    facts="$(printf '%s' "$cluster_json" | python3 -c '
import json, sys
c = json.load(sys.stdin)
name, uid, spec = c["metadata"]["name"], c["metadata"]["uid"], c["spec"]
archiver = next((p for p in spec.get("plugins") or [] if p.get("isWALArchiver")), {})
params = archiver.get("parameters") or {}
store = params.get("barmanObjectName") if archiver.get("name") == "barman-cloud.cloudnative-pg.io" else ""
labels = (spec.get("inheritedMetadata") or {}).get("labels") or {}
limits = {k: v for k, v in ((spec.get("postgresql") or {}).get("parameters") or {}).items() if k in (
    "max_connections", "max_worker_processes", "max_wal_senders", "max_prepared_transactions", "max_locks_per_transaction")}
print("|".join(v or "" for v in (
    store, params.get("serverName") or name, spec.get("imageName"), (spec.get("storage") or {}).get("size"),
    spec.get("serviceAccountName") or name, labels.get("azure.workload.identity/use"), json.dumps(limits), uid,
    (c.get("status") or {}).get("systemID"))))
')" || cap_fail 4 "could not read Cluster ${CLUSTER}"
    IFS='|' read -r OBJECT_STORE SERVER_NAME IMAGE DISK_SIZE SERVICE_ACCOUNT WORKLOAD_IDENTITY RECOVERY_LIMITS CLUSTER_UID SYSTEM_ID <<<"$facts"

    cap_result_set objectStore "$OBJECT_STORE"
    cap_result_set serverName  "$SERVER_NAME"
    [[ -n "$OBJECT_STORE" ]] \
        || cap_fail 4 "Cluster ${CLUSTER} has no Barman Cloud plugin as its WAL archiver -- there is nothing to restore from"
    kc get "$OBJECT_STORES" "$OBJECT_STORE" >/dev/null \
        || cap_fail 4 "no ObjectStore '${OBJECT_STORE}' in namespace '${SRC_NS}' -- there is nothing to restore from"
    [[ -n "$IMAGE" && -n "$DISK_SIZE" && -n "$SYSTEM_ID" ]] \
        || cap_fail 4 "Cluster ${CLUSTER} does not state its spec.imageName, spec.storage.size and status.systemID; the copy needs all three"
}

# read_last_backup -- the newest completed Backup the live server put into the
# store, which the copy has to reach. The plugin writes the server's UID into
# each: an earlier Cluster of the same name leaves its own records behind.
function read_last_backup() {
    local before="$1" max_age="$2" backups_json facts wal age
    backups_json="$(kc get "$BACKUPS" -o json)" || cap_fail 4 "could not list the backups in namespace '${SRC_NS}'"
    facts="$(printf '%s' "$backups_json" | python3 -c '
import datetime, json, sys
uid, before = sys.argv[1:]
done = []
for b in json.load(sys.stdin)["items"]:
    s = b.get("status") or {}
    server = (s.get("pluginMetadata") or {}).get("clusterUID")
    if server == uid and s.get("phase") == "completed" and s.get("stoppedAt") and (not before or s["stoppedAt"] <= before):
        done.append((s["stoppedAt"], b["metadata"]["name"], s.get("endWal") or "", s.get("endLSN") or ""))
if done:
    last = max(done)
    age = datetime.datetime.now(datetime.timezone.utc) - datetime.datetime.strptime(last[0] + "+0000", "%Y-%m-%dT%H:%M:%SZ%z")
    print("|".join(last + (str(int(age.total_seconds() // 3600)),)))
' "$CLUSTER_UID" "$before")" || cap_fail 4 "could not read the backups in namespace '${SRC_NS}'"
    [[ -n "$facts" ]] \
        || cap_fail 4 "Cluster ${CLUSTER} has no completed backup${before:+ from before ${before}}, so there is nothing to measure a copy against"
    IFS='|' read -r BACKUP_COMPLETED_AT BACKUP wal BACKUP_LSN age <<<"$facts"
    cap_result_set     lastBackup            "$BACKUP"
    cap_result_set     lastBackupCompletedAt "$BACKUP_COMPLETED_AT"
    cap_result_set_raw lastBackupAgeHours    "$age"
    if [[ -z "$before" ]] && ((age > 10#${max_age})); then
        cap_fail 5 "the last completed backup of ${CLUSTER}, ${BACKUP}, is ${age} h old, past the limit of ${max_age} h (--maxAgeHours). Its backups have stopped, or this is no longer the live server; a copy would only show how the database was then"
    fi
    # A log file is called after its timeline, in hex, and its place in it.
    [[ "$wal" =~ ^[0-9A-F]{24}$ && "$BACKUP_LSN" =~ ^[0-9A-F]+/[0-9A-F]+$ ]] \
        || cap_fail 4 "Backup ${BACKUP} does not state where it ends (status.endWal and status.endLSN), so no copy can be measured against it"
    BACKUP_TIMELINE="$((16#${wal:0:8}))"
}

# What another drill left, or somebody kept, is not this one's to replace.
function ensure_name_is_free() {
    local kind found
    for kind in "$CLUSTERS" networkpolicy; do
        found="$(kc get "$kind" "$DRILL" --ignore-not-found -o name)" \
            || cap_fail 4 "could not look for an earlier copy in namespace '${SRC_NS}'"
        [[ -z "$found" ]] \
            || cap_fail 4 "${found} is already in ${SRC_NS}, from another drill. If nobody needs it: kubectl -n ${SRC_NS} delete ${kind} ${DRILL}"
    done
}

function close_off_copy() {
    cap_info "Closing ${DRILL} off: only the CloudNativePG operator may connect to it."
    kc create -f - >&2 <<YAML || cap_fail 5 "could not create the NetworkPolicy ${DRILL}"
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: ${DRILL}
  labels:
    app.kubernetes.io/part-of: memql
    memql.io/role: restore-drill
spec:
  podSelector:
    matchLabels:
      cnpg.io/cluster: ${DRILL}
  policyTypes: [Ingress]
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: cnpg-system
YAML
}

function launch_restore() {
    local target_block="" identity_block=""
    if [[ -n "$RECOVERY_TARGET" ]]; then
        cap_info "Point-in-time recovery to ${RECOVERY_TARGET}"
        target_block="
      recoveryTarget:
        targetTime: \"${RECOVERY_TARGET}\""
    fi
    if [[ -n "$WORKLOAD_IDENTITY" ]]; then
        identity_block="
  inheritedMetadata:
    labels:
      azure.workload.identity/use: \"${WORKLOAD_IDENTITY}\""
    fi

    cap_info "Restoring series ${SERVER_NAME} of ObjectStore ${OBJECT_STORE} into ${DRILL}, beside ${CLUSTER} in ${SRC_NS}..."
    kc create -f - >&2 <<YAML || cap_fail 5 "could not create the restore Cluster"
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: ${DRILL}
  labels:
    app.kubernetes.io/part-of: memql
    memql.io/role: restore-drill
spec:
  instances: 1
  imageName: ${IMAGE}
  imagePullPolicy: IfNotPresent
  # One instance, no PDB: a drill is not an HA test, and a PDB here would block
  # node operations for no benefit.
  enablePDB: false
  # The live server's account, because it may be the only one the store trusts.
  serviceAccountName: ${SERVICE_ACCOUNT}${identity_block}
  postgresql:
    shared_preload_libraries: [timescaledb]
    # A recovery halts for good where the log says that one of these was raised
    # above what the copy has. The operator goes by the base backup and by this.
    parameters: ${RECOVERY_LIMITS}
  storage:
    # The live server's size, because the copy holds everything it holds. Not
    # its storage class, which may attach only to the live server's machines.
    size: ${DISK_SIZE}
  resources:
    requests: { cpu: 100m, memory: 512Mi }
  # THE ARCHIVER IS ABSENT DELIBERATELY. Given the Barman plugin as a WAL
  # archiver, this cluster would write its own timeline into the SAME object
  # store it was restored from -- a routine drill silently polluting the backups
  # it exists to validate, discovered at the next real recovery. externalClusters
  # below only reads it.
  plugins: []
  bootstrap:
    recovery:
      source: origin${target_block}
  externalClusters:
    - name: origin
      plugin:
        name: barman-cloud.cloudnative-pg.io
        parameters:
          barmanObjectName: ${OBJECT_STORE}
          serverName: "${SERVER_NAME}"
YAML
}

# assert_reaches_last_backup -- assertion 2. PostgreSQL ends a recovery by
# starting a new timeline, whose history file lists each timeline the data came
# through and the position it left it at. The copy holds the backup if it left
# the backup's timeline at the backup's end or later. Where it ended does not
# say so: on a timeline that branched off earlier, it can be further on.
function assert_reaches_last_backup() {
    local series="series ${SERVER_NAME} of ObjectStore ${OBJECT_STORE}"
    local system_id history timeline="" lsn="" left="" at end _
    system_id="$(q "SELECT system_identifier FROM pg_control_system()")"
    history="$(q "SELECT pg_read_file('pg_wal/' || left(pg_walfile_name(pg_current_wal_lsn()), 8) || '.history')")"
    while read -r at end _; do
        if [[ "$at" =~ ^[0-9]+$ && "$end" =~ ^[0-9A-F]+/[0-9A-F]+$ ]]; then
            timeline="$at" lsn="$end"
            if ((at == BACKUP_TIMELINE)); then left="$end"; fi
        fi
    done <<<"$history"

    [[ -n "$system_id" && -n "$lsn" ]] \
        || cap_fail 5 "could not read from the copy which database it is and where its recovery ended, so nothing shows that ${series} holds the last backup"
    [[ "$system_id" == "$SYSTEM_ID" ]] \
        || cap_fail 5 "${series} holds another database than ${CLUSTER}: system identifier ${system_id}, not ${SYSTEM_ID}"
    local missing="the copy does not hold the last completed backup: ${BACKUP}, completed ${BACKUP_COMPLETED_AT}, ends at ${BACKUP_LSN} on timeline ${BACKUP_TIMELINE}, and ${series}"
    [[ -n "$left" ]] \
        || cap_fail 5 "${missing} ends on timeline ${timeline} and was never on that one"
    (($(lsn_value "$left") >= $(lsn_value "$BACKUP_LSN"))) \
        || cap_fail 5 "${missing} follows that timeline only to ${left}"
    cap_info "The copy ends at ${lsn} on timeline ${timeline} and holds ${BACKUP} (completed ${BACKUP_COMPLETED_AT}, ends at ${BACKUP_LSN})."
}

function assert_restored_data() {
    # (3) the critical schema -- the same tables /readyz asserts (#657).
    local tables
    tables="$(q "SELECT count(*) FROM information_schema.tables WHERE table_name IN ('MemoryNodes','automation_execution_claims')")"
    if [[ "${tables:-0}" -lt 1 ]]; then
        cap_fail 5 "the restored database has none of the critical tables -- it would fail /readyz. A database that accepts connections is not a restored database."
    fi
    cap_info "Critical schema present (${tables} of the 2 critical tables)."
    cap_result_set_raw criticalTables "${tables:-0}"

    # (4) the continuous aggregates. TSL-only objects, so they are exactly what
    # a restore onto the wrong image loses while everything else looks fine.
    local caggs
    caggs="$(q "SELECT count(*) FROM timescaledb_information.continuous_aggregates")"
    if [[ -z "$caggs" ]]; then
        cap_fail 5 "could not read timescaledb_information.continuous_aggregates -- the TimescaleDB extension is missing from the restored database"
    fi
    cap_info "Continuous aggregates present: ${caggs}"
    cap_result_set_raw continuousAggregates "${caggs:-0}"

    # (5) row counts. An empty-but-valid restore is what a schema check alone
    # waves through. The newest row's time is for the reader; assertion 2 is
    # what decides whether the copy is recent enough.
    local rows newest
    rows="$(q 'SELECT count(*) FROM "MemoryNodes"')"
    [[ "$rows" =~ ^[0-9]+$ ]] \
        || cap_fail 5 "could not count the MemoryNodes rows of the restored database -- the table is missing or its data cannot be read"
    newest="$(q "SELECT to_char(max(\"createdAt\") AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"') FROM \"MemoryNodes\"")"
    cap_info "MemoryNodes rows: ${rows}, the newest from ${newest:-<no time>}"
    cap_result_set_raw memoryNodeRows "$rows"
    cap_result_set     newestRowAt    "$newest"
    if ((rows == 0)); then
        cap_warn "the restored database has ZERO MemoryNodes rows. That is correct only if the source is genuinely empty -- otherwise the restore found a backup with no data in it."
    fi
}

function main() {
    cap_handle_meta "$@"
    cap_parse_flags "$@"

    SRC_NS="$(cap_param sourceNamespace "memql")"
    CLUSTER="$(cap_param cluster "memql-db")"
    # A server of 18 GB took nine minutes, on a machine and a disk faster than
    # the copy asks for.
    local timeout max_age before=""
    timeout="$(cap_param timeout "1800")"
    # A nightly backup and two hours for it to complete, as db-backup-verify.
    max_age="$(cap_param maxAgeHours "26")"
    RECOVERY_TARGET="$(cap_param recoveryTarget "")"
    KEEP="$(cap_bool_str keep false)"
    DRILL="${CLUSTER}-drill"

    [[ "$timeout" =~ ^[0-9]+$ ]] || cap_fail 2 "--timeout takes whole seconds, such as 1800; got '${timeout}'"
    [[ "$max_age" =~ ^[0-9]+$ ]] || cap_fail 2 "--maxAgeHours takes whole hours, such as 26; got '${max_age}'"
    command -v kubectl &>/dev/null || cap_fail 4 "kubectl is not installed"
    command -v python3 &>/dev/null || cap_fail 4 "python3 is not installed (used to read the live server and its backups)"
    if [[ -n "$RECOVERY_TARGET" ]]; then
        before="$(utc "$RECOVERY_TARGET")" \
            || cap_fail 2 "--recoveryTarget takes an RFC 3339 timestamp with its zone, such as 2026-08-16T04:30:00Z; got '${RECOVERY_TARGET}'"
    fi
    cap_result_set sourceNamespace "$SRC_NS"
    cap_result_set cluster         "$CLUSTER"
    cap_result_set drillCluster    "$DRILL"
    cap_result_set recoveryTarget  "${RECOVERY_TARGET:-latest}"
    read_live_server
    read_last_backup "$before" "$max_age"
    ensure_name_is_free

    # CHAINED, not replaced. cap_init installs `trap '_cap_on_exit' EXIT`, and
    # that trap is what guarantees exactly one JSON envelope reaches stdout even
    # when the script aborts unexpectedly under `set -e`. A bare
    # `trap teardown EXIT` here would silently remove it, so an abort would clean
    # up correctly and then say nothing at all to its caller -- which for a
    # scheduled drill means a failure that reports as no output rather than as a
    # failure. The chain is _drill_on_exit: the inline `teardown; _cap_on_exit`
    # it replaced handed _cap_on_exit teardown's 0 instead of the abort's code,
    # so an abort said nothing anyway.
    exec 3>&1 4>&2
    trap _drill_on_exit EXIT

    local started="$SECONDS"
    close_off_copy
    # From here on there is something to remove, and not before: of two drills
    # that start together, the one that made the rule owns the copy.
    LAUNCHED="true"
    launch_restore

    cap_info "Waiting up to ${timeout}s for ${DRILL} to become Ready..."
    if ! kc wait --for=condition=Ready "${CLUSTERS}/${DRILL}" --timeout="${timeout}s" >&2; then
        kc get "$CLUSTERS" "$DRILL" -o jsonpath='{.status.phase}{" | "}{.status.phaseReason}{"\n"}' >&2 || true
        kc get pods -l "cnpg.io/cluster=${DRILL}" >&2 || true
        cap_fail 5 "${DRILL} did not become Ready: the backups produced no working database within ${timeout}s (--timeout allows more)"
    fi
    local rto=$((SECONDS - started))
    cap_info "Restored and Ready in ${rto}s (measured RTO)."
    cap_result_set_raw restoredInSeconds "$rto"

    assert_reaches_last_backup
    assert_restored_data

    cap_info "SUCCESS: the backups restore to a working database in ${rto}s."
    cap_result_set_raw restoreVerified true
    teardown || cap_fail 5 "the backups restore to a working database, but ${DRILL}, a copy of all the data, is still in ${SRC_NS}; the log says how to remove it"
    cap_ok
}

main "$@"
