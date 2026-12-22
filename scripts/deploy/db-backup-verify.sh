#!/usr/bin/env bash
#
# scripts/deploy/db-backup-verify.sh
# ==================================
#
# Capability: deploy.dbBackupVerify -- answer "is there a recent backup?" by
# LOOKING IN THE CONTAINER, not by reading configuration.
#
# Backend for the backup-verification half of memql#4468, epic memql#4496.
#
# WHY THIS IS A SCRIPT AND NOT A PROMETHEUS ALERT. It is the obvious thing to
# want as an alert, and the metric that would carry it is dead here:
#
#   cnpg_collector_last_available_backup_timestamp
#   cnpg_collector_first_recoverability_point
#   cnpg_collector_last_failed_backup_timestamp
#
# CloudNativePG deprecated all three in v1.26 and its release note is explicit
# that they "will no longer update when using plugin-based backups (e.g. Barman
# Cloud via CNPG-I)". MemQL uses exactly that plugin, deliberately and
# everywhere (deploy/cnpg/install/kustomization.yaml). So those gauges sit at
# zero forever on this deployment, and an alert built on one of them either
# fires permanently or never -- which is how the ONE alert that should have
# caught memql#4460 came to be unsatisfiable for its whole life. Do not add a
# backup-age rule to prometheusrule-database.yaml on those metrics.
#
# WHAT THE CONTAINER PROVES THAT CONFIG CANNOT. An ObjectStore is a config
# object: it reports whether it parsed, never whether a byte was written. A
# real instance ran its entire life with a valid-looking ObjectStore, a Ready
# Cluster, healthy pods, and an EMPTY backup container (memql#4460 -> #4468).
# The only check that would have caught that is the one below: list the blobs
# and look at the newest one's age.
#
# NO DECISIONS INSIDE. This script does not know what a healthy backup age is
# for a given instance; it takes a threshold and reports against it
# (capability-script contract, #2221).
#
# TWO PREFIXES, ONE CONTAINER. barman writes base backups under
# <server>/base/ and WAL under <server>/wals/. They fail INDEPENDENTLY and the
# distinction matters: WAL archiving working while base backups do not means
# the replay window grows without bound, and a base backup without the WAL
# written while it was taken cannot be restored at all. Both are reported.
#
# WHAT COUNTS AS A BASE BACKUP. Its data (data.tar), which barman completes
# last. Not its backup.info: barman writes that when a backup starts and again
# when it ends, however it ends, so a server whose backups fail every night has
# a fresh one every morning. Past 100 GB barman splits the data, and there the
# first part of an attempt that failed later still counts: only backup.info says
# how a backup ended, and this check opens no blob. db-restore-drill.sh does.
#
# WHICH SERIES. <server> is a series of backups, not a machine. A database
# rebuilt under the same Cluster name must write into a new series (parameter
# serverName of its WAL archiver plugin), and the old one stays in the
# container. So the series is read from the live Cluster's archiver, as
# db-restore-drill.sh does, and only from a Cluster whose ObjectStore writes
# into the container that was asked about: kubectl may point at another
# installation, and its server has the same name. Where the Cluster is gone,
# --server names the series. This script once took "memql-db" for the series,
# and after such a rebuild it reported on the database before the live one.
#
# Capability-script contract: docs/internal/design/capability-script-contract.md
# Exit codes: 0 ok | 2 bad param | 3 refused | 4 prerequisite missing | 5 op failed
#
# Refs: memql#4468 memql#4460 memql#4496 memql#2221

set -euo pipefail

source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lib/capability.sh"

cap_init "deploy.dbBackupVerify" "Verify a database backup actually landed in the object store, and report its age."
cap_spec_param "account"      "Azure storage account holding the backup container"
cap_spec_param "container"    "blob container name (default: memql-db-backups)"
cap_spec_param "server"       "backup series, the folder inside the container (default: the one the live server archives into)"
cap_spec_param "namespace"    "namespace of the live server (default: memql)"
cap_spec_param "cluster"      "CNPG Cluster name of the live server (default: memql-db)"
cap_spec_param "max-age-hours" "fail if the newest base backup is older than this (default: 26)"
cap_spec_param "auth"         "azure auth mode: login | connection-string (default: login)"

# CRDs by their full names: other operators have a `cluster` too.
CLUSTERS="clusters.postgresql.cnpg.io"
OBJECT_STORES="objectstores.barmancloud.cnpg.io"

# The series the live server archives into, as read_live_series finds it.
SERIES=""

# read_live_series <account> <container> <namespace> <cluster>
# Sets SERIES to the series the Cluster's WAL archiver writes (the rule of
# component/recoverybundle), after the folder its ObjectStore puts it in, if
# any. Fails unless that ObjectStore writes into this account and container.
function read_live_series() {
  local account="$1" container="$2" namespace="$3" cluster="$4"
  local live="CNPG Cluster ${cluster} in namespace ${namespace}"
  local hint="No backup was looked for. --server=<series> (SERVER=<series> with make) names the series without asking the live server."
  local cluster_json facts store series destination place
  # Without a limit kubectl tries for minutes to reach a cluster that is gone.
  local -a get=(kubectl -n "$namespace" --request-timeout=10s get)

  cap_step "Asking ${live} which series it archives into"
  cluster_json="$("${get[@]}" "$CLUSTERS" "$cluster" -o json)" \
    || cap_fail 4 "could not read ${live} with kubectl, so the series it archives into is not known. ${hint}"
  facts="$(printf '%s' "$cluster_json" | python3 -c '
import json, sys
c = json.load(sys.stdin)
archiver = next((p for p in c["spec"].get("plugins") or [] if p.get("isWALArchiver")), {})
params = archiver.get("parameters") or {}
print("|".join((params.get("barmanObjectName") or "", params.get("serverName") or c["metadata"]["name"])))
')" || cap_fail 4 "could not make sense of ${live}. ${hint}"
  IFS='|' read -r store series <<<"$facts"
  [[ -n "$store" ]] \
    || cap_fail 4 "${live} has no Barman Cloud plugin as its WAL archiver, so it archives into no series. ${hint}"
  destination="$("${get[@]}" "$OBJECT_STORES" "$store" -o 'jsonpath={.spec.configuration.destinationPath}')" \
    || cap_fail 4 "could not read ObjectStore ${store}, which ${live} archives into. ${hint}"
  # <account>/<container>/, and a folder if there is one. Azure has the account
  # in the host, the storage emulator in the path, and the host alone decides
  # (component/recoverybundle/destination.go). azure://<container>/ has neither
  # and takes no backup. Only these parts are ever shown.
  place="$(python3 -c '
import sys, urllib.parse
at = urllib.parse.urlsplit(sys.argv[1])
place = at.path.strip("/")
if at.netloc.endswith(".blob.core.windows.net"):
    place = (at.hostname.split(".")[0] + "/" + place).strip("/")
elif not at.scheme.startswith("http"):
    place = ""
if "/" not in place:
    sys.exit(1)
print(place)
' "$destination")/" || cap_fail 4 "${live} archives into no storage account: the destinationPath of ObjectStore ${store} does not read https://<account>.blob.core.windows.net/<container>/ (memql#4460). ${hint}"
  [[ "$place" == "${account}/${container}/"* ]] \
    || cap_fail 4 "${live} archives into ${place%/}, not into ${account}/${container}. Either kubectl points at another installation, or this is not its account and container. ${hint}"
  SERIES="${place#"${account}/${container}/"}${series}"
  cap_info "${live} archives into series ${SERIES}"
}

# newest_blob <account> <container> <prefix> <auth> [<JMESPath filter>]
# Echoes the newest blob's age in whole hours and when it was written, or
# nothing when the prefix holds no such blob at all. Exits non-zero only when it
# could not find out -- an empty prefix is a RESULT, and conflating it with a
# failed query is what would make this script report a broken credential as a
# missing backup.
function newest_blob() {
  local account="$1" container="$2" prefix="$3" auth="$4"
  local -a authflags=()
  [[ "$auth" == "login" ]] && authflags=(--auth-mode login)

  local newest
  # ${a[@]+"${a[@]}"} rather than "${a[@]}": under `set -u` bash 3.2 -- which is
  # what macOS still ships -- treats an EMPTY array expansion as an unbound
  # variable and aborts. And not "${a[@]:-}" either, which is the form
  # capability.sh uses: that is right in a for-loop and wrong here, because it
  # expands to one EMPTY ARGUMENT, which az rejects.
  #
  # --num-results '*': az stops at 5,000 blobs otherwise. It lists them by name,
  # so what is missing from a long WAL archive is the newest of it, and thirty
  # days of WAL can be twice as long.
  newest="$(az storage blob list \
      --account-name "$account" \
      --container-name "$container" \
      --prefix "$prefix" \
      ${authflags[@]+"${authflags[@]}"} \
      --num-results '*' \
      --query "max_by([${5:-}], &properties.lastModified).properties.lastModified" \
      --output tsv)" || return 1

  [[ -z "$newest" || "$newest" == "None" ]] && return 0
  # Not `date`: macOS and GNU have different options for reading a time.
  python3 -c '
import datetime, sys
utc = datetime.timezone.utc
at = datetime.datetime.fromisoformat(sys.argv[1]).astimezone(utc)
age = datetime.datetime.now(utc) - at
print(int(age.total_seconds() / 3600), at.strftime("%Y-%m-%dT%H:%M:%SZ"))
' "$newest"
}

function main() {
  cap_handle_meta "$@"
  cap_parse_flags "$@"

  local account container server max_age auth
  account="$(cap_param account "")"
  container="$(cap_param container "memql-db-backups")"
  server="$(cap_param server "")"
  server="${server%/}"
  max_age="$(cap_param max-age-hours "26")"
  auth="$(cap_param auth "login")"

  [[ -n "$account" ]] || cap_fail 2 "--account is required: the storage account holding the backup container"
  [[ "$max_age" =~ ^[0-9]+$ ]] || cap_fail 2 "--max-age-hours must be a whole number of hours, got '${max_age}'"
  max_age=$((10#$max_age)) # 08 is eight, not a bad octal number
  case "$auth" in
    login|connection-string) ;;
    *) cap_fail 2 "--auth must be 'login' or 'connection-string', got '${auth}'" ;;
  esac

  # cap_require checks a PARAMETER, not a binary -- the idiom for a missing
  # prerequisite is `command -v`, and exit 4 rather than 2.
  command -v az &>/dev/null || cap_fail 4 "az CLI is not installed or not on PATH"
  command -v python3 &>/dev/null || cap_fail 4 "python3 is not installed or not on PATH (used to read times and the live server)"
  if [[ "$auth" == "login" ]]; then
    local active
    active="$(az account show --query id --output tsv 2>/dev/null || true)"
    [[ -n "$active" ]] || cap_fail 4 "not logged in to Azure -- run 'az login --tenant <tenant>' first, or pass --auth=connection-string"
  else
    # FAIL FAST RATHER THAN HANG. Without this the missing env var is not an
    # error at all: az silently falls back to resolving the account key through
    # the control plane, which against a wrong or unreachable account retries
    # for MINUTES and then reports something about the account rather than
    # about the credential. A capability script that hangs on a typo is worse
    # than one that refuses.
    [[ -n "${AZURE_STORAGE_CONNECTION_STRING:-}" ]] \
      || cap_fail 4 "--auth=connection-string needs AZURE_STORAGE_CONNECTION_STRING in the environment; it is unset"
    # az reads the account the string names, whatever --account-name says. A
    # string with a signature (SAS) names it in its address alone.
    case ";${AZURE_STORAGE_CONNECTION_STRING};" in
      *";AccountName=${account};"* | *";BlobEndpoint=https://${account}.blob."*) ;;
      *) cap_fail 2 "AZURE_STORAGE_CONNECTION_STRING does not name the storage account ${account}, and az reads the one it names" ;;
    esac
  fi

  cap_result_set     account     "$account"
  cap_result_set     container   "$container"
  cap_result_set_raw maxAgeHours "$max_age"
  if [[ -z "$server" ]]; then
    read_live_series "$account" "$container" "$(cap_param namespace "memql")" "$(cap_param cluster "memql-db")"
    server="$SERIES"
  fi
  cap_result_set     server      "$server"

  cap_step "Listing backups in ${account}/${container} (server ${server})"

  # CAN WE READ AT ALL? This must be settled BEFORE any statement about
  # backups, because "the listing came back empty" and "the listing was
  # refused" look identical downstream and only one of them means backups are
  # not running. Reporting a denied read as a missing backup would send an
  # operator to fix the database when the database is fine.
  local -a authflags=()
  [[ "$auth" == "login" ]] && authflags=(--auth-mode login)

  if ! az storage blob list --account-name "$account" --container-name "$container" \
        ${authflags[@]+"${authflags[@]}"} \
        --num-results 1 --output tsv >/dev/null 2>&1; then

    # Separate the two causes using the CONTROL plane, which a subscription
    # Owner can always read. THE DISTINCTION IS NOT PEDANTRY: Azure splits
    # storage RBAC across two planes, and being Owner of the subscription
    # grants NOTHING on the data plane. Listing blobs needs an explicit
    # "Storage Blob Data Reader" (or Contributor/Owner) assignment, so the
    # overwhelmingly likely cause of a refused read is a missing role rather
    # than a missing container -- and the error Azure returns names five roles
    # without saying which plane it means.
    #
    # When that list cannot be read either, neither cause is known, and az says
    # why. Not with a connection string: it quotes one it cannot read, key and all.
    local found
    if [[ "$auth" == "login" ]]; then exec 3>&2; else exec 3>/dev/null; fi
    found="$(az storage container list --account-name "$account" \
         ${authflags[@]+"${authflags[@]}"} \
         --query "[?name=='${container}'] | [0].name" --output tsv 2>&3)" \
      || cap_fail 5 "could not look into ${account}/${container}: neither its blobs nor the containers of the account can be listed. An expired sign-in (az login), a mistake in the connection string or in the name of the account, a missing role and a missing network all end here. NOTHING HERE IS EVIDENCE ABOUT BACKUPS."
    if [[ "$found" == "$container" ]]; then
      cap_result_set_raw containerExists true
      cap_fail 3 "the container ${account}/${container} EXISTS but this identity cannot read its blobs. Azure storage RBAC is data-plane: subscription Owner does not grant it. Assign 'Storage Blob Data Reader' on the account, then re-run. NOTHING HERE IS EVIDENCE ABOUT BACKUPS."
    fi

    cap_result_set_raw containerExists false
    cap_fail 5 "the container ${account}/${container} does not exist. Backups have nowhere to land."
  fi
  cap_result_set_raw containerExists true

  local base wals base_age_h base_at wal_age_h wal_at
  local unread="could not be listed to its end; the log says why. NOTHING HERE IS EVIDENCE ABOUT BACKUPS."
  base="$(newest_blob "$account" "$container" "${server}/base/" "$auth" "?contains(name, '/data.tar')")" || cap_fail 5 "${container}/${server}/base/ ${unread}"
  wals="$(newest_blob "$account" "$container" "${server}/wals/" "$auth")" || cap_fail 5 "${container}/${server}/wals/ ${unread}"
  read -r base_age_h base_at <<<"$base"
  read -r wal_age_h wal_at <<<"$wals"

  # NEVER BACKED UP is its own outcome, deliberately distinct from STALE. An
  # empty container is the memql#4468 finding verbatim, and it means the backup
  # path has never worked -- a different investigation from one that worked and
  # stopped.
  if [[ -z "$base" ]]; then
    cap_result_set_raw baseBackupFound false
    cap_result_set_raw walArchiveFound "$([[ -n "$wals" ]] && echo true || echo false)"
    # A series without a single file may be a wrong name.
    local names there=""
    if [[ -z "$wals" ]] && names="$(az storage blob list --account-name "$account" --container-name "$container" \
          ${authflags[@]+"${authflags[@]}"} --delimiter / --query "join(', ', [].name)" --output tsv)"; then
      there=" There is no WAL either, so the name may be wrong: the container holds ${names:-nothing}."
    fi
    cap_fail 5 "NO BASE BACKUP HAS EVER BEEN COMPLETED in ${container}/${server}/base/.${there} The ObjectStore can be valid and the Cluster Ready with this true (memql#4468); check the barman sidecar's log and the ObjectStore destinationPath host (memql#4460)."
  fi

  cap_result_set_raw baseBackupFound true
  cap_result_set_raw baseBackupAgeHours "$base_age_h"
  cap_result_set     baseBackupAt "$base_at"
  cap_info "newest base backup is ${base_age_h}h old (threshold ${max_age}h)"

  if [[ -n "$wals" ]]; then
    cap_result_set_raw walArchiveFound true
    cap_result_set_raw walArchiveAgeHours "$wal_age_h"
    cap_result_set     walArchiveAt "$wal_at"
    cap_info "newest archived WAL is ${wal_age_h}h old: nothing written after ${wal_at} can be recovered"
    # A primary ends a backup only once its WAL is archived, minutes before the
    # data is complete (hence the spare hour). A standby does not wait, and a
    # server that writes nothing archives nothing, so this alone proves no fault.
    if (( wal_age_h > base_age_h + 1 )); then
      cap_warn "the newest archived WAL is older than the newest base backup. Unless nothing was written in between, archiving has stopped, and that backup cannot be restored without the WAL written while it was taken"
    fi
  else
    # A base backup is a copy of a server that kept writing, and barman leaves
    # the WAL of that time to the archive.
    cap_result_set_raw walArchiveFound false
    cap_fail 5 "the newest base backup in ${container}/${server}/base/ CANNOT BE RESTORED: ${container}/${server}/wals/ is empty, and a base backup needs the WAL written while it was taken. Check that the Barman Cloud plugin is the Cluster's WAL archiver (isWALArchiver: true)."
  fi

  if (( base_age_h > max_age )); then
    cap_fail 5 "the newest base backup in ${container}/${server}/base/ is ${base_age_h}h old, past the ${max_age}h threshold. Backups into this series have STOPPED -- they ran once and no longer do, or no longer get to their end."
  fi

  cap_ok
}

main "$@"
