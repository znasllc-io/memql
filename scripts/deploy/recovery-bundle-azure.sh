#!/usr/bin/env bash
#
# scripts/deploy/recovery-bundle-azure.sh
# =======================================
#
# Capability: deploy.recoveryBundleAzure -- the Azure half of the nightly
# recovery bundle (deploy/k8s/components/recovery-bundle; design record
# docs/superpowers/specs/2026-11-25-recovery-bundle-design.md, section 5):
#
#   1. the container bundles are written to (default memql-recovery-bundles),
#      in the storage account the database backs up to;
#   2. a user-assigned managed identity of the job's own (default
#      id-memql-recovery-bundle);
#   3. Storage Blob Data Contributor for that identity, scoped to that one
#      container;
#   4. its federation to system:serviceaccount:<namespace>:<serviceAccount> on
#      the cluster's OIDC issuer, so the CronJob's pod signs in as it;
#   5. when a reader principal is named, Storage Blob Data Reader for it on the
#      same container, so a person can download bundles (a subscription Owner
#      reads no blobs);
#
# and reports the identity's client id, which the installation puts on the
# ServiceAccount (azure.workload.identity/client-id).
#
# WHY ITS OWN IDENTITY AND CONTAINER. The job reads every Secret of the
# installation. Giving it the database's identity would let the one job that
# holds every Secret also delete or overwrite the database backups; with its
# own identity, granted on its own container, it can reach nothing but the
# bundles. Nothing here touches the database's identity or its container, and no
# grant is made at the account's scope.
#
# CONTROL PLANE ONLY. The container is read and created through Azure Resource
# Manager (`az storage container-rm`), not the blob endpoint: the person running
# this is typically a subscription Owner, who holds no data-plane role and could
# not list a container's blobs, and needs none to create one.
#
# READS FIRST, THEN WRITES. Every resource is read before anything is written,
# so a refusal (a federated credential of this name binding another subject or
# issuer) changes nothing. Each write follows an existence check, so a second
# run against converged state makes no call that changes anything and reports
# `changed: false`.
#
# ORDERING. The federation names the cluster's OIDC issuer, so the cluster must
# exist first; azure-provision.sh calls this after it has read the issuer.
#
# A new identity's role assignment is made with --assignee-object-id and the
# principal type, so it does not wait for the identity to replicate to Microsoft
# Graph. A grant can still take a few minutes to take effect, which the first
# night after setup may meet as a 403 on the container (exit 4, retried the next
# night).
#
# Capability-script contract: docs/internal/design/capability-script-contract.md
# Exit codes: 0 ok | 2 bad param | 3 refused | 4 prerequisite missing | 5 op failed

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/capability.sh
source "${SCRIPT_DIR}/../lib/capability.sh"

#=============================================================================
# CAPABILITY SPEC
#=============================================================================

cap_init "deploy.recoveryBundleAzure" \
    "Create or converge the recovery bundle's container, identity, grant and federation in Azure."

cap_spec_param_required "subscriptionId"        "Azure subscription the storage account and identity live in"
cap_spec_param_required "storageAccount"        "the storage account the database backs up to; bundles go in a container of their own there"
cap_spec_param_required "storageResourceGroup"  "resource group of that storage account"
cap_spec_param_required "identityResourceGroup" "resource group the job's managed identity is created in"
cap_spec_param_required "oidcIssuer"            "the cluster's OIDC issuer URL (az aks show --query oidcIssuerProfile.issuerUrl)"
cap_spec_param "container"           "the bundles' container (default memql-recovery-bundles)"
cap_spec_param "identityName"        "the job's managed identity (default id-memql-recovery-bundle)"
cap_spec_param "namespace"           "the installation's namespace, where the CronJob runs (default memql)"
cap_spec_param "serviceAccount"      "the CronJob's ServiceAccount (default memql-recovery-bundle)"
cap_spec_param "readerPrincipalId"   "object id of a principal to grant Storage Blob Data Reader on the container (default: none)"
cap_spec_param "readerPrincipalType" "User, Group or ServicePrincipal, the kind of readerPrincipalId (default User)"
cap_spec_param "dryRun"              "read only, and say what would change (flag)"

#=============================================================================
# CONFIGURATION
#=============================================================================

readonly CONTRIBUTOR_ROLE="Storage Blob Data Contributor"
readonly READER_ROLE="Storage Blob Data Reader"
readonly FEDERATION_NAME="fc-memql-recovery-bundle"
readonly AUDIENCE="api://AzureADTokenExchange"

SUBSCRIPTION_ID=""
STORAGE_ACCOUNT=""
STORAGE_RG=""
IDENTITY_RG=""
OIDC_ISSUER=""
CONTAINER=""
IDENTITY_NAME=""
NAMESPACE=""
SERVICE_ACCOUNT=""
READER=""
READER_TYPE=""
DRY_RUN=""

# What the read phase found.
ACCOUNT_ID=""
SCOPE=""
CONTAINER_EXISTS=""
CLIENT_ID=""
PRINCIPAL_ID=""
FEDERATION_EXISTS=""
CONTRIBUTOR_EXISTS=""
READER_EXISTS=""

#=============================================================================
# FUNCTIONS
#=============================================================================

# read_params resolves and checks every param before anything else runs, so a
# typo is exit 2 with no Azure call made.
function read_params() {
    SUBSCRIPTION_ID="$(cap_param subscriptionId "")"
    STORAGE_ACCOUNT="$(cap_param storageAccount "")"
    STORAGE_RG="$(cap_param storageResourceGroup "")"
    IDENTITY_RG="$(cap_param identityResourceGroup "")"
    OIDC_ISSUER="$(cap_param oidcIssuer "")"
    CONTAINER="$(cap_param container "memql-recovery-bundles")"
    IDENTITY_NAME="$(cap_param identityName "id-memql-recovery-bundle")"
    NAMESPACE="$(cap_param namespace "memql")"
    SERVICE_ACCOUNT="$(cap_param serviceAccount "memql-recovery-bundle")"
    READER="$(cap_param readerPrincipalId "")"
    READER_TYPE="$(cap_param readerPrincipalType "User")"
    DRY_RUN="$(cap_bool_str dryRun false)"

    cap_require subscriptionId "$SUBSCRIPTION_ID"
    cap_require storageAccount "$STORAGE_ACCOUNT"
    cap_require storageResourceGroup "$STORAGE_RG"
    cap_require identityResourceGroup "$IDENTITY_RG"
    cap_require oidcIssuer "$OIDC_ISSUER"

    local guid='^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
    [[ "$SUBSCRIPTION_ID" =~ $guid ]] || cap_fail 2 "subscriptionId must be a subscription id (a GUID)"
    [[ "$STORAGE_ACCOUNT" =~ ^[a-z0-9]{3,24}$ ]] || cap_fail 2 "storageAccount must be 3-24 lower-case letters and digits"
    [[ "$STORAGE_RG" =~ ^[-_.()a-zA-Z0-9]{1,90}$ ]] || cap_fail 2 "storageResourceGroup is not a resource group name"
    [[ "$IDENTITY_RG" =~ ^[-_.()a-zA-Z0-9]{1,90}$ ]] || cap_fail 2 "identityResourceGroup is not a resource group name"
    # The issuer is what Entra ID trusts the cluster's tokens from; only https.
    [[ "$OIDC_ISSUER" =~ ^https://[^[:space:]]+$ ]] || cap_fail 2 "oidcIssuer must be the cluster's https issuer URL"
    # Azure's container rule: 3-63 lower-case letters, digits and single hyphens,
    # starting and ending with a letter or digit.
    [[ "$CONTAINER" =~ ^[a-z0-9]([a-z0-9]|-[a-z0-9]){2,62}$ && ${#CONTAINER} -le 63 ]] \
        || cap_fail 2 "container must be 3-63 lower-case letters, digits and single hyphens"
    # The one container this job must never be granted: the database's own.
    [[ "$CONTAINER" != "memql-db-backups" ]] \
        || cap_fail 2 "container memql-db-backups is the database's backups; the bundles go in a container of their own"
    [[ "$IDENTITY_NAME" =~ ^[a-zA-Z0-9][-_a-zA-Z0-9]{2,127}$ ]] || cap_fail 2 "identityName is not a managed identity name"
    [[ "$NAMESPACE" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ && ${#NAMESPACE} -le 63 ]] || cap_fail 2 "namespace is not a Kubernetes namespace name"
    [[ "$SERVICE_ACCOUNT" =~ ^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$ && ${#SERVICE_ACCOUNT} -le 253 ]] || cap_fail 2 "serviceAccount is not a ServiceAccount name"
    if [[ -n "$READER" ]]; then
        [[ "$READER" =~ $guid ]] || cap_fail 2 "readerPrincipalId must be an object id (a GUID), not a name or an email address"
    fi
    case "$READER_TYPE" in
        User|Group|ServicePrincipal) ;;
        *) cap_fail 2 "readerPrincipalType must be User, Group or ServicePrincipal" ;;
    esac
    return 0
}

# az_json runs az with the subscription named and JSON out; its status is az's.
function az_json() {
    az "$@" --subscription "$SUBSCRIPTION_ID" -o json
}

function check_prerequisites() {
    command -v az >/dev/null 2>&1 || cap_fail 4 "the Azure CLI (az) is not installed"
    command -v jq >/dev/null 2>&1 || cap_fail 4 "jq is not installed"
    az_json account show >/dev/null 2>&1 \
        || cap_fail 4 "az is not signed in to subscription ${SUBSCRIPTION_ID} (az login, then az account show --subscription ${SUBSCRIPTION_ID})"
}

# read_state reads everything this run could change, and refuses before any
# write when something exists in a shape this script would have to overwrite.
function read_state() {
    local acct
    acct="$(az_json storage account show --name "$STORAGE_ACCOUNT" --resource-group "$STORAGE_RG" 2>/dev/null)" \
        || cap_fail 4 "storage account ${STORAGE_ACCOUNT} in ${STORAGE_RG} cannot be read: it must exist (it is the database's backup account), and the person running this needs read on it"
    ACCOUNT_ID="$(jq -r '.id // empty' <<<"$acct")"
    [[ -n "$ACCOUNT_ID" ]] || cap_fail 5 "storage account ${STORAGE_ACCOUNT} answered without its resource id"
    SCOPE="${ACCOUNT_ID}/blobServices/default/containers/${CONTAINER}"

    if az_json storage container-rm show --storage-account "$STORAGE_ACCOUNT" --resource-group "$STORAGE_RG" \
        --name "$CONTAINER" >/dev/null 2>&1; then
        CONTAINER_EXISTS=1
        cap_info "container ${CONTAINER} already exists in ${STORAGE_ACCOUNT}"
    fi

    local identity
    if identity="$(az_json identity show --name "$IDENTITY_NAME" --resource-group "$IDENTITY_RG" 2>/dev/null)"; then
        CLIENT_ID="$(jq -r '.clientId // empty' <<<"$identity")"
        PRINCIPAL_ID="$(jq -r '.principalId // empty' <<<"$identity")"
        [[ -n "$CLIENT_ID" && -n "$PRINCIPAL_ID" ]] || cap_fail 5 "managed identity ${IDENTITY_NAME} answered without its client or principal id"
        cap_info "managed identity ${IDENTITY_NAME} already exists"
        read_federation
        if has_assignment "$PRINCIPAL_ID" "$CONTRIBUTOR_ROLE"; then
            CONTRIBUTOR_EXISTS=1
            cap_info "${CONTRIBUTOR_ROLE} already assigned to ${IDENTITY_NAME} on ${CONTAINER}"
        fi
    fi
    # The reader's grant is looked up whether or not the identity exists: a
    # person may have been given it before this script first ran.
    if [[ -n "$READER" ]] && has_assignment "$READER" "$READER_ROLE"; then
        READER_EXISTS=1
        cap_info "${READER_ROLE} already assigned to the reader on ${CONTAINER}"
    fi
    return 0
}

# read_federation finds this job's federated credential on the identity. One
# that binds another subject or issuer was made by someone else, or for another
# cluster: refused rather than repointed, because the identity may be in use.
function read_federation() {
    local creds subject issuer
    creds="$(az_json identity federated-credential list --identity-name "$IDENTITY_NAME" --resource-group "$IDENTITY_RG" 2>/dev/null)" \
        || cap_fail 5 "the federated credentials of ${IDENTITY_NAME} cannot be listed"
    subject="system:serviceaccount:${NAMESPACE}:${SERVICE_ACCOUNT}"
    local found
    found="$(jq -c --arg n "$FEDERATION_NAME" '[.[] | select(.name == $n)] | first // empty' <<<"$creds")"
    [[ -n "$found" ]] || return 0
    if [[ "$(jq -r '.subject' <<<"$found")" != "$subject" || "$(jq -r '.issuer' <<<"$found")" != "$OIDC_ISSUER" ]]; then
        issuer="$(jq -r '.issuer' <<<"$found")"
        cap_fail 3 "federated credential ${FEDERATION_NAME} on ${IDENTITY_NAME} binds $(jq -r '.subject' <<<"$found") on ${issuer}, not ${subject} on ${OIDC_ISSUER}: refusing to repoint an identity; delete that credential first if the change is intended"
    fi
    FEDERATION_EXISTS=1
    cap_info "federated credential ${FEDERATION_NAME} already binds ${subject}"
}

# has_assignment <principal object id> <role> -- whether that role is assigned
# to that principal at the container's scope, the only scope this script ever
# names.
function has_assignment() {
    local list
    list="$(az_json role assignment list --assignee "$1" --scope "$SCOPE" 2>/dev/null)" \
        || cap_fail 5 "the role assignments at ${CONTAINER} cannot be listed"
    [[ "$(jq --arg r "$2" '[.[] | select(.roleDefinitionName == $r)] | length' <<<"$list")" != "0" ]]
}

# would_change <description> -- true when the write should be skipped because
# this is a dry run. It logs the intent either way.
function would_change() {
    if [[ "$DRY_RUN" == "true" ]]; then
        cap_info "DRY RUN: would $1"
        return 0
    fi
    cap_step "$1"
    return 1
}

function ensure_container() {
    [[ -z "$CONTAINER_EXISTS" ]] || return 0
    would_change "create container ${CONTAINER} in ${STORAGE_ACCOUNT}" && return 0
    az_json storage container-rm create --storage-account "$STORAGE_ACCOUNT" --resource-group "$STORAGE_RG" \
        --name "$CONTAINER" --public-access off >/dev/null \
        || cap_fail 5 "failed to create container ${CONTAINER} in ${STORAGE_ACCOUNT}"
    cap_changed
}

function ensure_identity() {
    [[ -z "$PRINCIPAL_ID" ]] || return 0
    would_change "create managed identity ${IDENTITY_NAME} in ${IDENTITY_RG}" && return 0
    local identity
    identity="$(az_json identity create --name "$IDENTITY_NAME" --resource-group "$IDENTITY_RG")" \
        || cap_fail 5 "failed to create managed identity ${IDENTITY_NAME} in ${IDENTITY_RG}"
    CLIENT_ID="$(jq -r '.clientId // empty' <<<"$identity")"
    PRINCIPAL_ID="$(jq -r '.principalId // empty' <<<"$identity")"
    [[ -n "$CLIENT_ID" && -n "$PRINCIPAL_ID" ]] || cap_fail 5 "managed identity ${IDENTITY_NAME} was created without a client or principal id in the answer"
    cap_changed
}

function ensure_federation() {
    [[ -z "$FEDERATION_EXISTS" ]] || return 0
    local subject="system:serviceaccount:${NAMESPACE}:${SERVICE_ACCOUNT}"
    would_change "federate ${IDENTITY_NAME} to ${subject} on ${OIDC_ISSUER}" && return 0
    az_json identity federated-credential create --name "$FEDERATION_NAME" \
        --identity-name "$IDENTITY_NAME" --resource-group "$IDENTITY_RG" \
        --issuer "$OIDC_ISSUER" --subject "$subject" --audiences "$AUDIENCE" >/dev/null \
        || cap_fail 5 "failed to create federated credential ${FEDERATION_NAME} on ${IDENTITY_NAME}"
    cap_changed
}

# ensure_assignment <exists flag> <principal> <principal type> <role> <who>
function ensure_assignment() {
    local exists="$1" principal="$2" type="$3" role="$4" who="$5"
    [[ -z "$exists" ]] || return 0
    would_change "assign ${role} to ${who} on container ${CONTAINER}" && return 0
    az_json role assignment create --assignee-object-id "$principal" --assignee-principal-type "$type" \
        --role "$role" --scope "$SCOPE" >/dev/null \
        || cap_fail 5 "failed to assign ${role} to ${who} on container ${CONTAINER}"
    cap_changed
}

function collect_result() {
    cap_result_set "clientId" "$CLIENT_ID"
    cap_result_set "principalId" "$PRINCIPAL_ID"
    cap_result_set "identityName" "$IDENTITY_NAME"
    cap_result_set "container" "$CONTAINER"
    cap_result_set "scope" "$SCOPE"
    cap_result_set "subject" "system:serviceaccount:${NAMESPACE}:${SERVICE_ACCOUNT}"
    cap_result_set "reader" "$READER"
    cap_result_set "dryRun" "$DRY_RUN"
    return 0
}

function main() {
    cap_handle_meta "$@"
    cap_parse_flags "$@"
    read_params
    check_prerequisites
    [[ "$DRY_RUN" == "true" ]] && cap_info "DRY RUN -- nothing in Azure will be created or changed"

    read_state

    ensure_container
    ensure_identity
    # A dry run that would create the identity has no principal to grant; the
    # plan above already said what it would do.
    if [[ -n "$PRINCIPAL_ID" ]]; then
        ensure_federation
        ensure_assignment "$CONTRIBUTOR_EXISTS" "$PRINCIPAL_ID" "ServicePrincipal" "$CONTRIBUTOR_ROLE" "$IDENTITY_NAME"
    elif [[ "$DRY_RUN" == "true" ]]; then
        cap_info "DRY RUN: would federate the new identity to system:serviceaccount:${NAMESPACE}:${SERVICE_ACCOUNT} and assign it ${CONTRIBUTOR_ROLE} on container ${CONTAINER}"
    fi
    if [[ -n "$READER" ]]; then
        ensure_assignment "$READER_EXISTS" "$READER" "$READER_TYPE" "$READER_ROLE" "the reader ${READER}"
    fi

    collect_result
    [[ -n "$CLIENT_ID" ]] && cap_info "the job's client id is ${CLIENT_ID}: annotate ServiceAccount ${SERVICE_ACCOUNT} with azure.workload.identity/client-id=${CLIENT_ID}"
    cap_ok
}

#=============================================================================
# ENTRY POINT
#=============================================================================

main "$@"
