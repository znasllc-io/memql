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
# WHERE THE COPY RUNS is up to the scheduler, which may well put it beside the
# live services, where it competes with them for memory and disk. --nodePool
# names a node label and its value (example.com/pool=spare): the copy then runs
# on nodes that have it and on no others, past a taint of the same key and
# value. The result says which node it was, because the measured time depends on
# it. When no node takes the copy in time, the drill says that (exit 4) and
# does not blame the backups.
#
# WHICH DATABASES IT CHECKS is read from the copy: every one that has a critical
# table. Several installations can share a server, and the live Cluster names at
# most the database it was created with, which may have been dropped since. One
# that fails is enough to fail the drill. --database checks one alone, which
# then has to be there.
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
#
#   And of each database it checks:
#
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
# Exit codes: 0 ok | 2 bad param | 4 prerequisite missing, a node for the copy
# included | 5 the drill FAILED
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
cap_spec_param "nodePool"         "node label and value, <label>=<value>, of the nodes the copy runs on, past a taint of the same key and value (default: any node)"
cap_spec_param "database"         "check this database only (default: every database of the copy that has a critical table)"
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
NODE_POOL=""
DATABASE=""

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

# The databases of the copy that passed, as the members of a JSON array.
CHECKED=""

function kc() { kubectl -n "$SRC_NS" "$@"; }

# q <database> <query> -- asks the copy. A query that fails answers nothing and
# leaves its reason in the log; what nothing means is for the check that asked.
# What concerns the whole server is asked in "postgres", which every server has.
function q() { kc exec "${DRILL}-1" -c postgres -- psql -U postgres -d "$1" -tAc "$2" || true; }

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
    local target_block="" identity_block="" pool_block=""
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
    if [[ -n "$NODE_POOL" ]]; then
        # One taint only: a node that is still starting has others, and a pod
        # that got past those could run before the NetworkPolicy holds there.
        pool_block="
  affinity:
    nodeSelector: { \"${NODE_POOL%%=*}\": \"${NODE_POOL#*=}\" }
    tolerations: [{ key: \"${NODE_POOL%%=*}\", operator: Equal, value: \"${NODE_POOL#*=}\" }]"
    fi

    cap_info "Restoring series ${SERVER_NAME} of ObjectStore ${OBJECT_STORE} into ${DRILL}, beside ${CLUSTER} in ${SRC_NS}${NODE_POOL:+, on a node with ${NODE_POOL}}..."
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
  serviceAccountName: ${SERVICE_ACCOUNT}${identity_block}${pool_block}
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
    system_id="$(q postgres "SELECT system_identifier FROM pg_control_system()")"
    history="$(q postgres "SELECT pg_read_file('pg_wal/' || left(pg_walfile_name(pg_current_wal_lsn()), 8) || '.history')")"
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

# assert_restored_data -- assertions 3 to 5, for the database that was asked for
# or for every one that has a critical table. "postgres" has none, and neither
# has "app", which the operator adds to every server it recovers.
function assert_restored_data() {
    local names name tables
    names="$(q postgres "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname")"
    [[ -n "$names" ]] || cap_fail 5 "could not read from the copy which databases it has"
    if [[ -n "$DATABASE" ]]; then
        grep -qxF -- "$DATABASE" <<<"$names" \
            || cap_fail 5 "the copy has no database ${DATABASE}, only ${names//$'\n'/, }"
        names="$DATABASE"
    fi
    while IFS= read -r name; do
        # (3) the critical schema -- the same tables /readyz asserts (#657).
        tables="$(q "$name" "SELECT count(*) FROM information_schema.tables WHERE table_name IN ('MemoryNodes','automation_execution_claims')")"
        [[ "$tables" =~ ^[0-9]+$ ]] \
            || cap_fail 5 "could not read whether the restored database ${name} has the critical tables"
        if ((tables == 0)); then
            cap_info "Database ${name} has none of the critical tables; passing over it."
            continue
        fi
        assert_restored_database "$name" "$tables"
    done <<<"$names"
    [[ -n "$CHECKED" ]] \
        || cap_fail 5 "none of the critical tables is in the restored ${names//$'\n'/, } -- it would fail /readyz. A database that accepts connections is not a restored database."
    cap_result_set_raw databases "[${CHECKED}]"
}

# assert_restored_database <name> <number of its critical tables>
function assert_restored_database() {
    local name="$1" tables="$2"
    cap_info "Database ${name}: critical schema present (${tables} of the 2 critical tables)."

    # (4) the continuous aggregates. TSL-only objects, so they are exactly what
    # a restore onto the wrong image loses while everything else looks fine.
    local caggs
    caggs="$(q "$name" "SELECT count(*) FROM timescaledb_information.continuous_aggregates")"
    [[ "$caggs" =~ ^[0-9]+$ ]] \
        || cap_fail 5 "could not read timescaledb_information.continuous_aggregates -- the TimescaleDB extension is missing from the restored database ${name}"
    cap_info "Database ${name}: continuous aggregates present: ${caggs}"

    # (5) row counts. An empty-but-valid restore is what a schema check alone
    # waves through. The newest row's time is for the reader; assertion 2 is
    # what decides whether the copy is recent enough.
    local rows newest
    rows="$(q "$name" 'SELECT count(*) FROM "MemoryNodes"')"
    [[ "$rows" =~ ^[0-9]+$ ]] \
        || cap_fail 5 "could not count the MemoryNodes rows of the restored database ${name} -- the table is missing or its data cannot be read"
    newest="$(q "$name" "SELECT to_char(max(\"createdAt\") AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"') FROM \"MemoryNodes\"")"
    cap_info "Database ${name}: MemoryNodes rows: ${rows}, the newest from ${newest:-<no time>}"
    if ((rows == 0)); then
        cap_warn "the restored database ${name} has ZERO MemoryNodes rows. That is correct only if the source is genuinely empty -- otherwise the restore found a backup with no data in it."
    fi
    CHECKED+="${CHECKED:+,}{\"name\":\"$(cap_json_escape "$name")\",\"criticalTables\":${tables},\"continuousAggregates\":${caggs},\"memoryNodeRows\":${rows},\"newestRowAt\":\"${newest}\"}"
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
    NODE_POOL="$(cap_param nodePool "")"
    DATABASE="$(cap_param database "")"
    KEEP="$(cap_bool_str keep false)"
    DRILL="${CLUSTER}-drill"

    [[ "$timeout" =~ ^[0-9]+$ ]] || cap_fail 2 "--timeout takes whole seconds, such as 1800; got '${timeout}'"
    [[ "$max_age" =~ ^[0-9]+$ ]] || cap_fail 2 "--maxAgeHours takes whole hours, such as 26; got '${max_age}'"
    # What Kubernetes takes as a label. A wrong one would be found out only by
    # the pod that never comes, when the time is up.
    local part='[a-z0-9]([-a-z0-9]*[a-z0-9])?' word='[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?'
    [[ -z "$NODE_POOL" || "$NODE_POOL" =~ ^(${part}(\.${part})*/)?${word}=(${word})?$ ]] \
        || cap_fail 2 "--nodePool takes a node label and its value, such as example.com/pool=spare; got '${NODE_POOL}'"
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
        local unplaced
        unplaced="$(kc get pods -l "cnpg.io/cluster=${DRILL}" -o json | python3 -c '
import json, sys
print(next((c["message"] for p in json.load(sys.stdin)["items"] for c in (p.get("status") or {}).get("conditions") or []
            if c["type"] == "PodScheduled" and c["status"] == "False"), ""))' || true)"
        [[ -z "$unplaced" ]] \
            || cap_fail 4 "no node took ${DRILL} within ${timeout}s (--timeout allows more), which says nothing about the backups: ${unplaced}"
        cap_fail 5 "${DRILL} did not become Ready: the backups produced no working database within ${timeout}s (--timeout allows more)"
    fi
    local rto=$((SECONDS - started)) node
    node="$(kc get pod "${DRILL}-1" -o jsonpath='{.spec.nodeName}' || true)"
    cap_info "Restored and Ready in ${rto}s on ${node:-<unknown node>} (measured RTO)."
    cap_result_set_raw restoredInSeconds "$rto"
    cap_result_set     node              "$node"

    assert_reaches_last_backup
    assert_restored_data

    cap_info "SUCCESS: the backups restore to a working database in ${rto}s."
    cap_result_set_raw restoreVerified true
    teardown || cap_fail 5 "the backups restore to a working database, but ${DRILL}, a copy of all the data, is still in ${SRC_NS}; the log says how to remove it"
    cap_ok
}

main "$@"
