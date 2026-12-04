#!/usr/bin/env bash
#
# scripts/k3d/up.sh
# =================
#
# Capability: k3d.up -- bootstrap a local k3d cluster running ArgoCD pointed at
# the local overlay.
#
# Steps:
#   1. Verify prerequisites (docker, k3d, kubectl, git).
#   2. Create the k3d cluster (single-server, single-agent, with port-forwards).
#   3. Install ArgoCD (pinned to same version as staging: v2.13.3).
#   4. Apply the memql AppProject + Application (local overlay).
#   5. Wait for ArgoCD to come up.
#   6. Print status + next-step instructions.
#
# The ArgoCD Application points to the GitHub repo at the current branch so
# the pure-Argo inner loop is preserved (no direct-apply bypass).  For the
# first cluster boot while a feature branch is being developed, push the branch
# to GitHub first; then run `make up`.  Subsequent iteration uses
# `make dev` (E0.4): rebuild → k3d image import → argo sync.
#
# Ports exposed by the cluster:
#   443   -> the front door (traefik; TLS terminated here, routed by hostname)
#   80    -> the front door (redirects)
#   5432  -> postgres (debug access only, never a connection path)
#
# The engine repo runs the engine mesh only -- product frontends belong to their
# own repos, which reuse this script with their own
# --app-name/--overlay-path/--repo-url (#2204). Clients (the Cockpit, SDKs)
# connect to the product-neutral `bff` node -- the client edge -- on demand with:
#   kubectl port-forward -n memql svc/bff 50051:50051
# (the `utcp` node is the UTCP-protocol head; it also serves gRPC on :50051.)
#
# MemQL OS is served by the edge node at https://os.memql.localhost/.
# Its bundle is baked into the edge image; `make dev NODE=edge` rebuilds it.
#
# This is a CAPABILITY SCRIPT: non-interactive, structured params in, a single
# JSON result envelope on stdout, human logs on stderr, honest exit codes.
# Contract: docs/internal/design/capability-script-contract.md
#
# Idempotent: an existing cluster / ArgoCD install is detected and skipped
# (changed=false for that step). Re-running on a healthy cluster is a safe
# no-op.
#
# Exit codes: 0 ok | 2 bad param | 4 prerequisite missing (docker/k3d/kubectl/git
#             absent or docker not running) | 5 operation failed (ArgoCD never
#             became ready)
#
# Refs: #2063 #2061 #2221

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/capability.sh
source "${SCRIPT_DIR}/../lib/capability.sh"
# shellcheck source=../lib/localtls.sh
source "${SCRIPT_DIR}/../lib/localtls.sh"
# shellcheck source=../lib/ports.sh
source "${SCRIPT_DIR}/../lib/ports.sh"
# shellcheck source=../lib/requirements.sh
source "${SCRIPT_DIR}/../lib/requirements.sh"
# shellcheck source=../lib/engine_build_args.sh
# ENGINE_NODE_TYPES + engine_is_node_type: what THIS tree builds. The readiness
# wait asks it to tell a node type that was retired from one that is simply not
# started yet -- see retired_engine_deployments.
source "${SCRIPT_DIR}/../lib/engine_build_args.sh"
# shellcheck source=../lib/local_traefik.sh
source "${SCRIPT_DIR}/../lib/local_traefik.sh"

cap_init "k3d.up" "Bootstrap a local k3d cluster running ArgoCD pointed at the local overlay."
cap_spec_param "cluster"        "k3d cluster name"
cap_spec_param "revision"       "git branch/tag/SHA for the ArgoCD Application"
cap_spec_param "namespace"      "k8s namespace for the MemQL stack"
cap_spec_param "repo-url"       "git repo URL for the ArgoCD Application"
cap_spec_param "servers"        "number of k3d server nodes"
cap_spec_param "agents"         "number of k3d agent nodes"
cap_spec_param "no-build-node"     "do not create the dedicated pipeline build node, a k3d agent labelled and tainted memql.io/pipeline-pool=builds (flag)"
cap_spec_param "build-node-cpus"   "CPUs the build node may use (default: two thirds of the Docker host's, at least 2)"
cap_spec_param "build-node-memory" "memory the build node may use, in whole gigabytes such as 40g (default: two thirds of the Docker host's, at least 4g)"
cap_spec_param "argocd-timeout" "ArgoCD readiness timeout (seconds)"
cap_spec_param "workload-timeout" "workload Available timeout (seconds). The default suits make-dev, where images are already imported; a FRESH install pulls everything and should pass a larger budget (the plugin passes 900)"
cap_spec_param "app-name"       "ArgoCD Application name"
cap_spec_param "overlay-path"   "kustomize overlay path within the repo"
cap_spec_param "extra-ports"    "additional host:container loadbalancer port mappings, comma-separated"
cap_spec_param "app-project"    "ArgoCD AppProject the Application belongs to"
cap_spec_param "image-registry" "registry to pull node images from (default: the overlay's own, i.e. locally built)"
cap_spec_param "image-tag"      "tag for those images; required with --image-registry"
cap_spec_param "db-image-tag"   "tag for the DATABASE OPERAND image, which is versioned on the PostgreSQL axis and MUST start with the PostgreSQL major -- CNPG parses it (default: the pinned release operand)"
cap_spec_param "domain"         "front-door apex the cluster is served at (default: memql.localhost)"
cap_spec_param "caroot"         "mkcert CAROOT the front-door certificate is issued from, forwarded to secret seeding (default: whatever mkcert reports)"
cap_spec_param "project-manifest" "path to the AppProject manifest to apply (downstream repos pass their own)"
cap_spec_param "repo-root"      "the MemQL checkout to read deploy/ and the target revision from (default: this script's own repository)"
cap_spec_param "allow-below-minimum" "create the cluster even on a machine below the minimum requirements, with a warning (default: \$MEMQL_ALLOW_BELOW_MINIMUM, else false)"
cap_spec_param "no-secrets"     "skip secret seeding (flag)"                        ""
cap_spec_param "switch"         "stop any OTHER running local k3d cluster first instead of refusing; it is stopped, never deleted (flag)"

#=============================================================================
# CONFIGURATION
#=============================================================================

REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

CLUSTER_NAME="${MEMQL_K3D_CLUSTER:-memql}"
ARGOCD_VERSION="v2.13.3"

# PIN BOTH SIDES OR NEITHER. ARGOCD_VERSION was pinned and k3s was not, so k3d
# served whatever its default channel had that week and the pair drifted apart
# on the calendar rather than on any change of ours. It reached k8s 1.33, whose
# Deployment status carries `.status.terminatingReplicas`, which ArgoCD 2.13.3's
# bundled schema does not know -- and the two Applications that opt into
# ServerSideApply (cert-manager, cnpg-operator) went to
#
#   ComparisonError: ... error building typed value from live resource:
#   .status.terminatingReplicas: field not declared in schema
#
# i.e. permanently un-diffable, so drift in the operator stack stops being
# visible while both apps still report Healthy. The bring-up that worked in
# July and failed in August had no commit between them. Kueue's Application
# (memql#6387) opts into ServerSideApply as well, so it shares this pin.
#
# 1.32 is the newest line before that field. Raising it means raising
# ARGOCD_VERSION in the same commit -- which is the better long-term fix, since
# a cloud AKS at its region default will meet the same wall.
K3S_VERSION="${MEMQL_K3D_K3S_VERSION:-v1.32.13-k3s1}"
NAMESPACE="${MEMQL_K3D_NAMESPACE:-memql}"
ARGOCD_NAMESPACE="argocd"

# The Application's targetRevision is resolved in main(), AFTER --repo-root is
# known -- it is read out of that checkout's git HEAD, so deriving it here would
# read the wrong tree whenever the param is supplied.
#
# It used to be derived here with `|| echo "main"` swallowing the git failure.
# That is what made a packaged run silently reconcile against whatever `main`
# happened to be instead of the intended revision: no path exists, git errors,
# the fallback fires, nothing is reported. require_checkout below now refuses
# that case outright rather than guessing (memql#3491).
REPO_URL="${MEMQL_K3D_REPO_URL:-https://github.com/znasllc-io/memql.git}"
OVERLAY_PATH="${MEMQL_K3D_OVERLAY_PATH:-deploy/k8s/overlays/local}"
APP_NAME="${MEMQL_K3D_APP_NAME:-memql-local}"
EXTRA_PORTS="${MEMQL_K3D_EXTRA_PORTS:-}"
APP_PROJECT="${MEMQL_K3D_APP_PROJECT:-memql}"
PROJECT_MANIFEST="${MEMQL_K3D_PROJECT_MANIFEST:-}"

# The dedicated pipeline build node, resolved in main() (resolve_build_node
# fills the sizes from the Docker host when they are not given). Created
# unless --no-build-node says otherwise.
SKIP_BUILD_NODE=""
# Resolved in main() (--allow-below-minimum); see check_requirements.
ALLOW_BELOW_MINIMUM="false"
BUILD_NODE_CPUS=""
BUILD_NODE_MEMORY=""
# The memory the person asked for, empty when it is the default: only an
# asked-for cap is worth a warning when an existing node has another.
BUILD_NODE_MEMORY_ASKED=""

# --switch: stop another running local cluster instead of refusing to start
# beside it (refuse_another_running_stack). Read in main().
SWITCH=""

# The overlay's COMMITTED Ingress hostname (memql#3593). Patches are emitted
# only when the operator's domain differs, so the common case carries no
# generated YAML and `kubectl apply -k` on a clean checkout still works.
readonly OVERLAY_DEFAULT_DOMAIN="memql.localhost"
DOMAIN="$OVERLAY_DEFAULT_DOMAIN"

# The CAROOT the front-door certificate is issued from -- resolved in main() and
# forwarded verbatim to seed-secrets.sh, which forwards it to install.mkcert
# (memql#4069). This script never reads it: it is a value in transit, exactly
# like --repo-root, and for the same reason -- the step that DECIDED it
# (install.mkcert, run by the graph's localCA step) and the step that has to
# honour it are two scripts apart, so anything not carried is re-derived, and a
# re-derivation of "where is this machine's CA" is wrong on precisely the
# machines that need it. Empty means mkcert's own default, which is what `make
# up` wants and what every run did before this existed.
MKCERT_CAROOT=""

# k3d cluster config
K3D_SERVERS="${MEMQL_K3D_SERVERS:-1}"
K3D_AGENTS="${MEMQL_K3D_AGENTS:-0}"

# Timeout for ArgoCD readiness check (seconds). On a fresh cluster all seven
# ArgoCD components pull their images concurrently, so the first boot routinely
# needs more than a couple of minutes on a cold image cache -- default high.
ARGOCD_TIMEOUT="${MEMQL_K3D_ARGOCD_TIMEOUT:-300}"

# Timeout for ArgoCD to produce a COMPARISON for the registered Application
# (seconds). Not a sync and not a rollout -- only "has ArgoCD managed to look
# at the source at all". A repo it cannot fetch, a path that is not there and
# an AppProject that refuses the source all answer within seconds; this is the
# budget for the fetch itself. See wait_for_app_comparison (memql#5029).
#
# It matches the repo-server's own fetch ceiling (ARGOCD_EXEC_TIMEOUT in
# deploy/argocd/bootstrap/repo-server-exec-timeout.yaml). It was 180s, which
# held only while the operator stack had just warmed the repository cache: a
# repair hours later, after main had moved, needed a fresh fetch, and a full one
# takes about five minutes on a home connection -- so the wait gave up while
# ArgoCD was still downloading.
APP_COMPARE_TIMEOUT="${MEMQL_K3D_APP_COMPARE_TIMEOUT:-1800}"

# One ceiling for every operator, including ArgoCD's cold repository fetch.
# A fetch itself can take up to the repo-server's 1800s ceiling; ending setup at
# the same instant prevents even one recovery attempt. This shared budget covers
# that fetch and the operators starting without granting a fresh long wait to
# each operator or each Deployment; the install graph's clusterUp ceiling
# (timeoutSeconds) is sized to hold it.
OPERATOR_STACK_TIMEOUT="${MEMQL_K3D_OPERATOR_STACK_TIMEOUT:-2400}"

# Outcome tracking (result envelope + idempotency reporting).
ARGOCD_READY=false
OPERATOR_STACK_READY=false
WORKLOADS_READY=false
# WORKLOADS_REASON -- why WORKLOADS_READY is false, in this script's own words.
# It rides the result envelope so the install graph's verify can say WHAT went
# wrong instead of naming the JSON path that did not hold (memql#5029).
WORKLOADS_REASON=""
IMAGE_REGISTRY=""
IMAGE_TAG=""
DB_IMAGE_TAG=""
SECRETS_SEEDED=false

# The database operand image, which is versioned on the PostgreSQL axis rather
# than the engine's -- see kustomize_image_overrides for what conflating them
# cost (memql#4063).
#
# The DEFAULT is a release tag cut by .github/workflows/build-db-image.yml and
# is the same value deploy/k8s/overlays/cloud pins, deliberately: an install and
# a cloud deploy running different database operands would be a difference in
# the SHAPE of the system, which environment-parity.md does not allow.
readonly DB_IMAGE_NAME="memql-db"
readonly DEFAULT_DB_IMAGE_TAG="16.15-timescaledb-2.29.1"

#=============================================================================
# OUTPUT HELPERS -- delegate to the capability runtime (all logs to STDERR)
#=============================================================================

function info()  { cap_info  "$*"; }
function warn()  { cap_warn  "$*"; }
function error() { cap_error "$*"; }

function section() {
    {
        echo ""
        echo "============================================================"
        echo "  $*"
        echo "============================================================"
    } >&2
}

#=============================================================================
# PREREQUISITE CHECKS
#=============================================================================

function check_prerequisites() {
    section "Checking prerequisites"

    local missing=()

    if ! command -v docker &>/dev/null; then
        missing+=("docker")
    else
        info "docker: $(docker version --format '{{.Client.Version}}' 2>/dev/null || echo 'found')"
    fi

    if ! command -v k3d &>/dev/null; then
        missing+=("k3d")
    else
        info "k3d: $(k3d version --output json 2>/dev/null | grep '"k3d"' | awk '{print $2}' | tr -d ',"' || k3d version | head -1)"
    fi

    if ! command -v kubectl &>/dev/null; then
        missing+=("kubectl")
    else
        info "kubectl: $(kubectl version --client --output=yaml 2>/dev/null | grep gitVersion | awk '{print $2}' || echo 'found')"
    fi

    if ! command -v git &>/dev/null; then
        missing+=("git")
    else
        info "git: $(git --version | awk '{print $3}')"
    fi

    if [ ${#missing[@]} -gt 0 ]; then
        error "Missing required tools: ${missing[*]}"
        error "Install instructions:"
        error "  docker: https://docs.docker.com/get-docker/"
        error "  k3d:    brew install k3d  (or https://k3d.io)"
        error "  kubectl: brew install kubectl"
        cap_fail 4 "missing required tools: ${missing[*]}"
    fi

    # The two ways `docker info` fails have completely different remedies, and
    # reporting the second as the first turns a five-second fix into an
    # afternoon (memql#3337). "permission denied ... docker.sock" means the
    # daemon is running fine and THIS USER is not in the docker group --
    # starting Docker again, forever, will not fix it.
    local docker_probe
    if ! docker_probe="$(docker info 2>&1)"; then
        if grep -qi "permission denied" <<<"$docker_probe"; then
            error "The Docker daemon is running, but $(id -un) cannot reach its socket."
            error "You are not in the 'docker' group (groups: $(id -nG))."
            error "Fix it, then start a NEW login session -- the group is read at login:"
            error "    sudo usermod -aG docker \"\$USER\""
            error "    newgrp docker      # this shell only; log out and back in for the rest"
            cap_fail 4 "docker socket is not accessible to $(id -un)"
        fi
        error "Docker daemon is not running. Start Docker Desktop first."
        cap_fail 4 "docker daemon is not running"
    fi

    info "All prerequisites satisfied."
}

#=============================================================================
# CLUSTER CREATION
#=============================================================================

# warn_occupied_ports <port-arg>... -- name what already holds a port the cluster
# is about to publish. Reads the same `--port H:C@loadbalancer` array the create
# is given, so --extra-ports is covered without a second list.
#
# HERE, NOT IN check_prerequisites. The question only means anything when a
# cluster is about to be CREATED: a cluster that is already running holds these
# ports ITSELF, so the same check higher up would fire on every re-run of
# `make up` against a healthy cluster. It has to sit after the already-exists
# return.
#
# A WARNING, NOT A REFUSAL, AND THE DISTINCTION WAS MEASURED. "Something is
# listening" is not the same question as "docker cannot publish this". On this
# project's macOS reference machine a Homebrew Postgres holds 127.0.0.1:5432 and
# [::1]:5432 while Docker Desktop published *:5432 for the k3d load balancer --
# both listening at once, cluster up and healthy, because the two binds do not
# actually conflict. A refusal here would have blocked a create that works, and
# a preflight that is wrong in the direction of "no" is worse than the failure
# it replaces.
#
# WHAT IT BUYS, THEN. Docker fails a create it genuinely cannot make with "port
# is already allocated" -- a port number and nothing else. This line runs
# immediately before, so an operator who hits that has the process name in front
# of it. And when docker succeeds anyway, the warning is still worth printing:
# `psql ... localhost:5432` then reaches the NATIVE Postgres rather than the
# cluster, which is a quieter way to be wrong than a failed create.
function warn_occupied_ports() {
    local spec port holder taken=""
    for spec in "$@"; do
        if [[ "$spec" == --* ]]; then
            continue
        fi
        port="${spec%%:*}"
        if port_free "$port"; then
            continue
        fi
        holder="$(port_holder "$port")"
        if [[ -n "$taken" ]]; then
            taken+="; "
        fi
        taken+="${port} (held by ${holder:-an unidentified process})"
    done
    if [[ -n "$taken" ]]; then
        cap_warn "these host ports are already in use and the cluster publishes them: ${taken}."
        cap_warn "  If the create fails with \"port is already allocated\", that is why -- stop the listener"
        cap_warn "  (a native Postgres on 5432 is the usual one: \`brew services stop postgresql\` on macOS)."
        cap_warn "  If it succeeds, note that localhost:5432 reaches the OTHER listener, not this cluster."
    fi
    return 0
}

# running_k3d_clusters -- the k3d clusters with a server running, one name per
# line, from k3d's own listing (SERVERS is running/total). A running cluster's
# load balancer publishes the host ports (443, 80, 5432 and any --extra-ports);
# a STOPPED one (0/N) holds none and is not listed. k3d, not docker, because
# k3d is the authority on its clusters -- and the one command every test that
# drives this script already fakes.
function running_k3d_clusters() {
    k3d cluster list 2>/dev/null \
        | awk '$1 != "NAME" && split($2, servers, "/") == 2 && servers[1] > 0 { print $1 }' \
        | sort -u || true
}

# cluster_domain <name> -- the domain a running cluster serves, read from its
# memql-domain ConfigMap. Empty when it cannot be read: not a MemQL cluster, or
# an API server that is not answering.
function cluster_domain() {
    kubectl --context "k3d-$1" --request-timeout=5s get configmap memql-domain \
        -n "${NAMESPACE}" -o 'jsonpath={.data.MEMQL_DOMAIN}' 2>/dev/null || true
}

# refuse_another_running_stack -- one local stack runs at a time (memql#6207).
#
# Every local cluster publishes the same host ports, so a second one cannot run
# beside the first. Docker says so only at `k3d cluster create`, as "port is
# already allocated" with no stack named. warn_occupied_ports cannot be the
# gate: a port something listens on is not always one docker cannot publish
# (see its comment). Another RUNNING k3d cluster always is, so this asks k3d
# for those, before anything is created or started. There is no lock
# file to go stale after a crash or a reboot, and a STOPPED cluster, which holds
# no port, is never in the way.
#
# --switch is the operator saying "stop it for me". The other cluster is
# STOPPED, never deleted: `k3d cluster start <name>`, or `make up` in its repo,
# brings it back as it was.
function refuse_another_running_stack() {
    local others name domain named=""
    others="$(running_k3d_clusters | grep -vxF "${CLUSTER_NAME}" || true)"
    if [[ -z "$others" ]]; then
        return 0
    fi
    if [[ -n "$SWITCH" ]]; then
        while IFS= read -r name; do
            info "Stopping k3d cluster '${name}' (--switch): it keeps its state, and \`k3d cluster start ${name}\` brings it back."
            k3d cluster stop "$name" >&2 || cap_fail 5 "could not stop k3d cluster '${name}'"
        done <<< "$others"
        return 0
    fi
    while IFS= read -r name; do
        domain="$(cluster_domain "$name")"
        named+="${named:+, }'${name}'${domain:+ (serving ${domain})}"
    done <<< "$others"
    name="$(head -n 1 <<< "$others")"
    cap_fail 3 "another local stack is running: ${named}. One local stack runs at a time -- every local cluster publishes the same host ports. Stop it first with \`k3d cluster stop ${name}\` (it keeps its state) or \`make down\` in its repo, or re-run with SWITCH=1 (--switch) to stop it for you."
}

# check_requirements -- refuse to CREATE a cluster on a machine below the
# minimum requirements (scripts/lib/requirements.sh, the figures in
# docs/public/operate/minimum-requirements.md). A cluster that is already here
# is warned about and kept going, so a repair is never stranded; the explicit
# override (--allow-below-minimum, MEMQL_ALLOW_BELOW_MINIMUM) is what the CI
# lanes set, because their runners have no GPU.
function check_requirements() {
    local line shortfalls
    requirements_evaluate "${HOME:-/}"
    if [[ "$REQ_MEETS_MINIMUM" == "true" ]]; then
        if [[ "$REQ_MEETS_RECOMMENDED" != "true" ]]; then
            info "This computer meets the minimum requirements, not the recommended ones."
        fi
        return 0
    fi
    while IFS= read -r line; do
        [[ -n "$line" ]] && warn "${line}"
    done <<< "$REQ_SUMMARY"
    shortfalls="$(requirements_shortfalls_line)"
    if k3d cluster list 2>/dev/null | grep "^${CLUSTER_NAME}[[:space:]]" >/dev/null; then
        warn "This computer is below the minimum requirements: ${shortfalls}"
        warn "Cluster '${CLUSTER_NAME}' is already here, so this run keeps it going."
        return 0
    fi
    if [[ "$ALLOW_BELOW_MINIMUM" == "true" ]]; then
        warn "This computer is below the minimum requirements: ${shortfalls}"
        warn "Creating the cluster anyway, because --allow-below-minimum is set."
        return 0
    fi
    cap_fail 3 "This computer does not meet the minimum requirements for MemQL. ${shortfalls} See ${REQ_DOCS_URL} To create the cluster anyway: make up ALLOW_BELOW_MINIMUM=1"
}

#=============================================================================
# THE CLUSTER'S TOKEN SIGNING KEY
#=============================================================================
#
# A LOCAL CLUSTER KEEPS ITS SIGNING KEY ACROSS RECREATION (design record
# docs/superpowers/specs/2026-11-21-vendor-accounts-and-api-keys-design.md, A7).
#
# A vendor federates with a local cluster by being GIVEN the cluster's public
# keys (`make federation-keys`), because a local issuer cannot be fetched from.
# `make up-refresh` deletes the cluster and creates it again, and a new cluster
# signs with a new key: every pasted key is stale and every sign-in is refused
# until somebody pastes again. So the key lives in a file here and is mounted
# where k3s looks for its own. The recreated cluster is then the same issuer
# with the same keys. Proven on a throwaway cluster on k3s v1.32.13, with one
# server and with two: the published keys were identical across delete and
# create. No apiserver argument is needed.
#
# THE FILE IS A SECRET. Whoever holds it can mint tokens a vendor accepts for
# this cluster's rule. It is outside the repository, readable by its owner
# only, never printed, and `make down PURGE=1` deletes it. A plain `make down`
# keeps it, which is the point. The installer's uninstall deletes it too, when
# the install made it: a run that creates the key records its path as
# `createdSigningKeyFile`, the install receipt keeps it, and the removal of the
# cluster takes it back (scripts/install/remove-artifact.sh, kind=stack).
#
# NO KEY IS NOT A FAILURE. Without openssl the cluster is created as it always
# was, with a key k3s generates and loses on recreation; the bring-up says so.
# An existing cluster is not touched: the mount takes effect when a cluster is
# next created.
#
# Tests: up_signing_key_test.go, down_signing_key_test.go.

# Where k3s reads its service-account signing key from.
SIGNING_KEY_MOUNT="/var/lib/rancher/k3s/server/tls/service.key"

# signing_key_file -- where this cluster's signing key is kept. down.sh spells
# the same path.
function signing_key_file() {
    printf '%s/.memql/k3d/%s/service-account.key' "${HOME}" "${CLUSTER_NAME}"
}

# ensure_signing_key -- print the path of this cluster's signing key, making the
# key on first use. Returns 1, printing nothing, when there is none and none can
# be made. An existing key is never replaced.
function ensure_signing_key() {
    local key dir tmp
    key="$(signing_key_file)"
    dir="$(dirname "${key}")"
    if [[ -s "${key}" ]]; then
        chmod 600 "${key}" 2>/dev/null || true
        printf '%s' "${key}"
        return 0
    fi
    command -v openssl >/dev/null 2>&1 || return 1
    mkdir -p "${dir}" 2>/dev/null || return 1
    chmod 700 "${dir}" 2>/dev/null || return 1

    # PKCS#1, which is what k3s writes for itself and what was proven. OpenSSL 3
    # needs -traditional for it; LibreSSL and OpenSSL 1.1 write it by default
    # and do not know the flag.
    tmp="${key}.new"
    if ! ( umask 077
           openssl genrsa -traditional -out "${tmp}" 2048 >/dev/null 2>&1 \
               || openssl genrsa -out "${tmp}" 2048 >/dev/null 2>&1 ); then
        rm -f "${tmp}"
        return 1
    fi
    local first_line=""
    IFS= read -r first_line < "${tmp}" 2>/dev/null || true
    if [[ "${first_line}" != "-----BEGIN RSA PRIVATE KEY-----" ]]; then
        rm -f "${tmp}"
        return 1
    fi
    chmod 600 "${tmp}" 2>/dev/null && mv "${tmp}" "${key}" 2>/dev/null || { rm -f "${tmp}"; return 1; }
    printf '%s' "${key}"
}

function create_cluster() {
    section "Creating k3d cluster '${CLUSTER_NAME}'"
    cap_progress "Creating the cluster"

    # WHICH CLUSTER, AND WHETHER THIS RUN MADE IT, ARE RECORDED NOW rather than
    # with the rest of the result at the very end. A failure anywhere later --
    # a cold ArgoCD source fetch timing out was the common one -- used to emit
    # an envelope without them, the receipt then read the missing field as
    # "already here", and cleaning up the failed install refused to delete the
    # cluster it had just created.
    cap_result_set cluster "$CLUSTER_NAME"
    if k3d cluster list 2>/dev/null | grep "^${CLUSTER_NAME}[[:space:]]" >/dev/null; then
        cap_result_set_raw clusterCreated false
        if running_k3d_clusters | grep -xF "${CLUSTER_NAME}" >/dev/null; then
            info "Cluster '${CLUSTER_NAME}' already exists -- skipping creation."
        else
            # STOPPED, not missing (memql#6207). It holds no port and answers
            # nothing, so skipping it left every later step talking to an API
            # server that was not there. refuse_another_running_stack has
            # already made sure its ports are free.
            info "Cluster '${CLUSTER_NAME}' exists but is stopped -- starting it."
            k3d cluster start "${CLUSTER_NAME}" --wait >&2 \
                || cap_fail 5 "could not start k3d cluster '${CLUSTER_NAME}'"
            cap_changed
        fi
        info "To recreate: make down && make up"
        # The current context belongs to whichever cluster was used last --
        # another local stack, or a cloud cluster -- and every later step runs
        # kubectl against it. Point it HERE on this path too, not only after a
        # create, or a re-run would seed and apply into that other cluster.
        k3d kubeconfig merge "${CLUSTER_NAME}" --kubeconfig-merge-default &>/dev/null || true
        kubectl config use-context "k3d-${CLUSTER_NAME}" &>/dev/null \
            || cap_fail 5 "kubectl has no context k3d-${CLUSTER_NAME}; recreate the cluster: make down && make up"
        info "kubectl context set to k3d-${CLUSTER_NAME}."
        return 0
    fi
    # Before `k3d cluster create`: whatever cluster of this name exists after
    # this point, this run made it -- including one a failed create left behind.
    cap_result_set_raw clusterCreated true

    info "Creating cluster with ${K3D_SERVERS} server(s) and ${K3D_AGENTS} agent(s)..."

    # Host-port mappings -- NOT port-forwards, which is the distinction the
    # rest of this comment turns on. The FRONT DOOR is the connection path:
    # traefik terminates TLS on 443 and routes by hostname, exactly as the
    # cloud ingress does. 80 is kept for redirects.
    #
    # 5432 is DEBUG ONLY and is not a connection path -- see
    # docs/public/operate/environment-parity.md. The identity (8085) mapping
    # was deleted: it was a second entrance to a service the front door
    # already serves.
    #
    # Downstream stacks add their own LoadBalancer mappings (e.g. a product
    # gRPC head or frontend) via --extra-ports=host:container,... -- k3d LB
    # ports are fixed at cluster-create time, so they must be declared here.
    local port_args=(
        --port "443:443@loadbalancer"
        --port "80:80@loadbalancer"
        --port "5432:5432@loadbalancer"
    )
    if [ -n "${EXTRA_PORTS}" ]; then
        local extra
        IFS=',' read -ra extra <<< "${EXTRA_PORTS}"
        for p in "${extra[@]}"; do
            port_args+=(--port "${p}@loadbalancer")
        done
    fi

    warn_occupied_ports "${port_args[@]}"

    # The signing key, mounted on EVERY server so a recreated cluster is the
    # same issuer (see ensure_signing_key). Never printed: only its path is.
    local signing_key="" signing_key_was_here=""
    local -a signing_key_args=()
    [[ -s "$(signing_key_file)" ]] && signing_key_was_here=1
    if signing_key="$(ensure_signing_key)"; then
        signing_key_args=(--volume "${signing_key}:${SIGNING_KEY_MOUNT}@server:*")
        info "Token signing key: ${signing_key} (a secret; kept across recreation so keys given to a vendor stay good)."
        # WHAT THIS RUN MADE, RECORDED NOW, for the installer's uninstall to take
        # back (scripts/install/remove-artifact.sh, kind=stack, --signing-key).
        # Only a key this run created: one that was already here -- kept by a
        # `make down` -- holds the keys somebody gave a vendor, and uninstalling
        # must not take what the install did not bring. Recorded at creation for
        # the reason the cluster is (above): a later failure still names it.
        if [[ -z "${signing_key_was_here}" ]]; then
            cap_result_set createdSigningKeyFile "${signing_key}"
        fi
    else
        warn "This cluster has no persistent token signing key (openssl is needed to make one)."
        warn "  It works as before. If it federates with a vendor, recreating it changes its keys,"
        warn "  and 'make federation-keys' has to be run and pasted again."
    fi

    # ${arr[@]+...}: an empty array under `set -u` is an unbound variable on
    # the bash macOS ships.
    k3d cluster create "${CLUSTER_NAME}" \
        --image "rancher/k3s:${K3S_VERSION}" \
        --servers "${K3D_SERVERS}" \
        --agents "${K3D_AGENTS}" \
        "${port_args[@]}" \
        ${signing_key_args[@]+"${signing_key_args[@]}"} \
        --wait \
        --timeout "120s" >&2

    info "Cluster '${CLUSTER_NAME}' created."
    cap_changed

    # Merge kubeconfig for this cluster.
    k3d kubeconfig merge "${CLUSTER_NAME}" --kubeconfig-merge-default &>/dev/null
    kubectl config use-context "k3d-${CLUSTER_NAME}" &>/dev/null
    info "kubectl context set to k3d-${CLUSTER_NAME}."
}

#=============================================================================
# BUILD NODE
#=============================================================================

# The dedicated pipeline build node (design record
# docs/superpowers/specs/2026-10-11-pipelines-local-green-and-fast-design.md,
# section 4). The workbench pins every pipeline step to the pool
# MEMQL_PIPELINES_NODE_POOL names, which the local overlay sets to `builds`;
# this is the node that pool means locally. Labelled and tainted, so serving
# pods never land on it; capped, so a burst of steps cannot reach the serving
# node or the rest of the machine.
readonly BUILD_POOL_LABEL="memql.io/pipeline-pool"
readonly BUILD_POOL_VALUE="builds"

# docker_host_cpus -- the Docker host's CPU count, or 0 when Docker cannot say.
function docker_host_cpus() {
    local n
    n="$(docker info --format '{{.NCPU}}' 2>/dev/null || true)"
    if [[ "$n" =~ ^[0-9]+$ ]]; then
        echo "$n"
    else
        echo 0
    fi
}

# docker_host_memory_bytes -- the Docker host's memory in bytes, or 0.
function docker_host_memory_bytes() {
    local b
    b="$(docker info --format '{{.MemTotal}}' 2>/dev/null || true)"
    if [[ "$b" =~ ^[0-9]+$ ]]; then
        echo "$b"
    else
        echo 0
    fi
}

# default_build_node_cpus <host cpus> -- two thirds of the host, at least 2.
function default_build_node_cpus() {
    local cpus=$(( $1 * 2 / 3 ))
    if (( cpus < 2 )); then
        cpus=2
    fi
    echo "$cpus"
}

# default_build_node_memory <host bytes> -- two thirds of the host in whole
# gigabytes, at least 4g.
function default_build_node_memory() {
    local gib=$(( $1 * 2 / 3 / 1073741824 ))
    if (( gib < 4 )); then
        gib=4
    fi
    echo "${gib}g"
}

# resolve_build_node -- fills the defaults and refuses, before anything is
# created, a value the host cannot honour.
function resolve_build_node() {
    if [[ -n "${SKIP_BUILD_NODE}" ]]; then
        return 0
    fi
    local host_cpus host_bytes
    host_cpus="$(docker_host_cpus)"
    host_bytes="$(docker_host_memory_bytes)"
    if [[ -z "${BUILD_NODE_CPUS}" ]]; then
        BUILD_NODE_CPUS="$(default_build_node_cpus "${host_cpus}")"
    fi
    BUILD_NODE_MEMORY_ASKED="${BUILD_NODE_MEMORY}"
    if [[ -z "${BUILD_NODE_MEMORY}" ]]; then
        BUILD_NODE_MEMORY="$(default_build_node_memory "${host_bytes}")"
    fi
    if ! [[ "${BUILD_NODE_CPUS}" =~ ^[1-9][0-9]*$ ]]; then
        cap_fail 2 "--build-node-cpus must be a whole number of CPUs, got '${BUILD_NODE_CPUS}'"
    fi
    if ! [[ "${BUILD_NODE_MEMORY}" =~ ^[1-9][0-9]*g$ ]]; then
        cap_fail 2 "--build-node-memory must be whole gigabytes such as 40g, got '${BUILD_NODE_MEMORY}'"
    fi
    if (( host_cpus > 0 && BUILD_NODE_CPUS > host_cpus )); then
        cap_fail 2 "--build-node-cpus=${BUILD_NODE_CPUS} is more than the Docker host's ${host_cpus} CPUs"
    fi
    if (( host_bytes > 0 && ${BUILD_NODE_MEMORY%g} * 1073741824 > host_bytes )); then
        cap_fail 2 "--build-node-memory=${BUILD_NODE_MEMORY} is more than the Docker host's $(( host_bytes / 1073741824 ))g"
    fi
}

# warn_cache_bound_elsewhere <node> <context> -- a local-path claim stays on
# the node it first bound to, so a cache bound before the build node existed
# cannot be mounted by a step pinned to the pool. It holds only caches; say
# how to let it re-bind rather than leave every step waiting.
function warn_cache_bound_elsewhere() {
    local node="$1" context="$2" volume bound
    volume="$(kubectl -n memql-pipelines get pvc memql-pipelines-cache -o jsonpath='{.spec.volumeName}' --context "${context}" 2>/dev/null || true)"
    if [[ -z "${volume}" ]]; then
        return 0
    fi
    bound="$(kubectl get pv "${volume}" -o jsonpath='{.spec.nodeAffinity.required.nodeSelectorTerms[0].matchExpressions[0].values[0]}' --context "${context}" 2>/dev/null || true)"
    if [[ -n "${bound}" && "${bound}" != "${node}" ]]; then
        warn "The pipelines cache is bound to ${bound}, not the build node ${node}; steps pinned to the build pool cannot mount it."
        warn "Repair: kubectl --context ${context} -n memql-pipelines delete pvc memql-pipelines-cache (Argo CD recreates it, and it binds on ${node} at the next step)."
    fi
}

# build_node_memory <node> -- the memory cap the node's container really has,
# in whole gigabytes ("40g"), "unlimited", or "unknown" when Docker cannot say.
function build_node_memory() {
    local bytes
    bytes="$(docker inspect -f '{{.HostConfig.Memory}}' "$1" 2>/dev/null || true)"
    if [[ "${bytes}" == 0 ]]; then
        echo "unlimited"
    elif [[ "${bytes}" =~ ^[1-9][0-9]*$ ]]; then
        echo "$(( bytes / 1073741824 ))g"
    else
        echo "unknown"
    fi
}

# ensure_build_node -- create the node if it is missing, re-apply its CPU cap,
# label and taint, and prove them. An existing cluster gains the node on its
# next `make up`. Every kubectl call names this cluster's context: on an
# existing cluster nothing above switched to it, and the current context can
# be any cluster at all.
function ensure_build_node() {
    if [[ -n "${SKIP_BUILD_NODE}" ]]; then
        info "Build node: skipped (--no-build-node)."
        cap_result_set_raw buildNode false
        return 0
    fi
    local name="${CLUSTER_NAME}-build"
    local node="k3d-${name}-0"
    local context="k3d-${CLUSTER_NAME}"
    # grep reads the whole listing: an early exit (-q) SIGPIPEs k3d, and
    # pipefail reads that as "missing" (TestNoPipeIntoQuietGrepUnderPipefail).
    if ! k3d node list 2>/dev/null | grep "^${node}[[:space:]]" >/dev/null; then
        info "Creating build node ${node} (${BUILD_NODE_CPUS} CPUs, ${BUILD_NODE_MEMORY})..."
        k3d node create "${name}" \
            --cluster "${CLUSTER_NAME}" \
            --role agent \
            --memory "${BUILD_NODE_MEMORY}" \
            --k3s-node-label "${BUILD_POOL_LABEL}=${BUILD_POOL_VALUE}" \
            --k3s-arg "--node-taint=${BUILD_POOL_LABEL}=${BUILD_POOL_VALUE}:NoSchedule" \
            --wait \
            --timeout "120s" >&2 || cap_fail 5 "could not create the build node ${node}"
        cap_changed
    fi
    docker update --cpus "${BUILD_NODE_CPUS}" "${node}" >/dev/null \
        || cap_fail 5 "could not cap the build node ${node} at ${BUILD_NODE_CPUS} CPUs"
    kubectl label node "${node}" "${BUILD_POOL_LABEL}=${BUILD_POOL_VALUE}" --overwrite --context "${context}" >/dev/null \
        || cap_fail 5 "could not label the build node ${node}"
    kubectl taint node "${node}" "${BUILD_POOL_LABEL}=${BUILD_POOL_VALUE}:NoSchedule" --overwrite --context "${context}" >/dev/null \
        || cap_fail 5 "could not taint the build node ${node}"
    local pool effect
    pool="$(kubectl get node "${node}" -o jsonpath='{.metadata.labels.memql\.io/pipeline-pool}' --context "${context}" 2>/dev/null || true)"
    effect="$(kubectl get node "${node}" -o jsonpath='{.spec.taints[?(@.key=="memql.io/pipeline-pool")].effect}' --context "${context}" 2>/dev/null || true)"
    if [[ "${pool}" != "${BUILD_POOL_VALUE}" || "${effect}" != "NoSchedule" ]]; then
        cap_fail 5 "build node ${node} is not labelled and tainted ${BUILD_POOL_LABEL}=${BUILD_POOL_VALUE}:NoSchedule (label: ${pool:-none}, taint: ${effect:-none})"
    fi
    # k3d sets a node's memory only when it creates the node, so report the cap
    # the container has, and say how to change it when it is not the one asked.
    local memory
    memory="$(build_node_memory "${node}")"
    if [[ -n "${BUILD_NODE_MEMORY_ASKED}" && "${memory}" != "${BUILD_NODE_MEMORY_ASKED}" ]]; then
        warn "The build node ${node} keeps its ${memory} memory cap; k3d sets a node's memory only when it creates the node."
        warn "To give it ${BUILD_NODE_MEMORY_ASKED}: k3d node delete ${node}, then run make up with it again."
    fi
    warn_cache_bound_elsewhere "${node}" "${context}"
    info "Build node ${node}: ${BUILD_NODE_CPUS} CPUs, ${memory}, pool ${BUILD_POOL_VALUE}."
    cap_result_set_raw buildNode true
    cap_result_set     buildNodeName "${node}"
    cap_result_set_raw buildNodeCpus "${BUILD_NODE_CPUS}"
    cap_result_set     buildNodeMemory "${memory}"
}

#=============================================================================
# ARGOCD INSTALL
#=============================================================================

function install_argocd() {
    section "Installing ArgoCD ${ARGOCD_VERSION}"
    cap_progress "Installing ArgoCD"

    if kubectl get namespace "${ARGOCD_NAMESPACE}" &>/dev/null; then
        if kubectl get deployment argocd-server -n "${ARGOCD_NAMESPACE}" &>/dev/null; then
            # PRESENT IS NOT READY (memql#5029). This used to set ARGOCD_READY
            # and return, so a re-run against a cluster whose argocd-server was
            # restarting -- which is every `repair`, and the second clusterUp of
            # every `upgrade` -- reported the reconciler ready and went straight
            # on to register an Application nothing was there to sync. The wait
            # is idempotent and returns immediately when it really is ready, so
            # the only thing skipping it ever bought was the wrong answer.
            #
            # SKIPPING THE APPLY MUST NOT SKIP THE SETTINGS (memql#5492). The
            # apply stays skipped -- it would re-fetch the upstream install.yaml
            # over the network on every bring-up -- but the bootstrap's argocd-cm
            # setting is merged into the live ConfigMap here, so a cluster made
            # before that setting existed gets it on its next `make up` instead
            # of never: see merge_argocd_settings.
            info "ArgoCD already installed in namespace '${ARGOCD_NAMESPACE}' -- skipping the apply."
            merge_argocd_settings
            wait_for_argocd
            return 0
        fi
    fi

    info "Applying ArgoCD bootstrap (namespace + install.yaml pinned to ${ARGOCD_VERSION})..."
    kubectl apply -k "${REPO_ROOT}/deploy/argocd/bootstrap" >&2

    wait_for_argocd
}

# merge_argocd_settings -- the bootstrap's argocd-cm setting, merged into an
# Argo CD that is already installed (memql#5492).
#
# The setting is deploy/argocd/bootstrap/pvc-health.yaml: the
# PersistentVolumeClaim health check that reads the local pipelines cache --
# unbound until the first pipeline step mounts it -- as Healthy rather than
# holding the whole Application at Progressing. A fresh install gets it
# through `kubectl apply -k` above; this is the same file, for a cluster whose
# install predates it.
#
# A JSON MERGE PATCH OF THAT FILE, because it touches only the keys the file
# names: every other argocd-cm key, and the app.kubernetes.io/part-of=argocd
# label Argo CD finds its settings by, stay exactly as they are (verified
# offline with `kubectl patch --local`). Re-running it is a no-op.
#
# NOT FATAL. It changes how Argo CD reports one claim's health, not whether
# the cluster comes up, so a failure is a warning that names the consequence
# and the command that repairs it; the next `make up` tries again.
function merge_argocd_settings() {
    local settings="${REPO_ROOT}/deploy/argocd/bootstrap/pvc-health.yaml"
    info "Merging deploy/argocd/bootstrap/pvc-health.yaml into the live argocd-cm..."
    if ! kubectl -n "${ARGOCD_NAMESPACE}" patch configmap argocd-cm \
        --type merge --patch-file "${settings}" >&2; then
        warn "could not merge ${settings} into argocd-cm; until it is, Argo CD reads the unbound"
        warn "pipelines cache as Progressing and the Application never reports Healthy. Repair with:"
        warn "  kubectl -n ${ARGOCD_NAMESPACE} patch configmap argocd-cm --type merge --patch-file ${settings}"
    fi
    return 0
}

# all_deployments -- every Deployment in the namespace, as `deployment.apps/x`
# names. Empty means ArgoCD has not applied anything yet, which is a different
# problem from a workload that will not start.
function all_deployments() {
    kubectl get deployments -n "$NAMESPACE" -o name 2>/dev/null || true
}

# retired_engine_deployments -- Deployment names running an engine node type
# THIS TREE NO LONGER BUILDS, one per line.
#
# WHY A READINESS WAIT HAS TO KNOW THIS AT ALL (memql#5061). The `upgrade` leg
# of install-cluster-e2e installs the last RELEASE and then moves the cluster to
# the branch under test, so it deliberately runs NEW scripts against an OLD
# checkout's manifests -- and the two halves part company the moment a node type
# is retired. `47e81134a` removed `voice`; the release's overlay still declares
# `voice` and `voice-agent`, current `seed-secrets.sh` no longer creates
# `livekit-secrets`, and nothing scales them to 0 because that gating lived in
# the removed code. Every branch went red at the FIRST step, before the upgrade
# it exists to test was attempted.
#
# THE GENERAL SHAPE, NOT A VOICE-SPECIFIC ACCIDENT: removing a node type removes
# the seeding the previous release still needs. The next retirement does this
# again, and the lane would go red for a reason that has nothing to do with the
# change under review.
#
# THE RULE IS THE IMAGE, NOT THE NAME, and that is what keeps it from becoming
# the false green memql#3570 was about. An engine node's image is
# `<registry>/memql-<nodeType>:<tag>` -- every one of them, checked against
# `deploy/k8s/base` -- so a Deployment is excluded only when its image basename
# is `memql-<name>` for a `<name>` outside ENGINE_NODE_TYPES. `postgres`,
# `redis` and `livekit` match no such pattern and stay in the wait; a node type
# this tree DOES build stays in the wait even if it is broken, which is the
# whole point. Excluding by Deployment NAME would have dropped anything an
# overlay happened to call something unfamiliar.
#
# IT NAMES WHAT IT SKIPPED. A wait that silently narrows itself is
# indistinguishable from one that passed, so wait_for_workloads prints this set
# and why before it starts waiting.
function retired_engine_deployments() {
    local name images image base node
    while read -r name images; do
        [[ -n "$name" ]] || continue
        while IFS= read -r image; do
            [[ -n "$image" ]] || continue
            # Strip a digest, then a tag, then the registry/path prefix.
            base="${image%%@*}"
            base="${base##*/}"
            base="${base%:*}"
            [[ "$base" == memql-* ]] || continue
            node="${base#memql-}"
            if [[ "$node" != meli ]] && ! engine_is_node_type "$node"; then
                printf '%s\n' "$name"
                break
            fi
        done < <(printf '%s\n' "$images" | tr ',' '\n')
    done < <(kubectl get deployments -n "$NAMESPACE" \
        -o custom-columns='NAME:.metadata.name,IMAGES:.spec.template.spec.containers[*].image' \
        --no-headers 2>/dev/null || true)
}

# scaled_up_deployments -- the Deployments that are MEANT to be running, as
# `deployment.apps/x` names.
#
# A Deployment at zero replicas has been deliberately switched off by the
# overlay, and waiting for one is waiting for something nobody asked to
# start.
#
# READ WITH custom-columns AND FILTERED HERE rather than with a jsonpath
# comparison. `?(@.spec.replicas>0)` would put the whole question in one line of
# a filter language whose numeric comparisons are easy to get subtly wrong and
# which fails silently when it does -- and failing silently in the excluding
# direction drops a node from the wait, which is the failure this function must
# not have.
#
# UNREADABLE MEANS INCLUDED, for the same reason. A replica count that is not a
# plain number is a Deployment we know nothing about, and the safe answer is to
# wait for it: waiting for something that is switched off costs a timeout an
# operator can see, while skipping something that should be running is the false
# green memql#3570 was about.
function scaled_up_deployments() {
    local name replicas retired
    retired="$(retired_engine_deployments)"
    while read -r name replicas; do
        [[ -n "$name" ]] || continue
        [[ "$replicas" == "0" ]] && continue
        # A node type this tree retired belongs to the release being upgraded
        # FROM, not to what is under test. See retired_engine_deployments.
        grep -qxF "$name" <<<"$retired" && continue
        printf 'deployment.apps/%s\n' "$name"
    done < <(kubectl get deployments -n "$NAMESPACE" \
        -o custom-columns=NAME:.metadata.name,REPLICAS:.spec.replicas \
        --no-headers 2>/dev/null || true)
}

# wait_for_workloads -- the MemQL Deployments, not just the thing that applies
# them (memql#3570).
#
# WHY THIS EXISTS. ArgoCD being ready means the RECONCILER is up. It says
# nothing about whether the workloads it reconciled ever started, and the
# install trusted it: with the internal CA secrets missing, every node sat in
# ContainerCreating on a FailedMount while k3d.up reported the cluster up,
# `verify-frontdoor` passed (traefik terminates TLS at the ingress with or
# without a backend), and the first step that actually needed a running pod --
# `magicLink`, two steps later -- was left holding a failure it did not cause.
#
# A bring-up that reports success while nothing can start is worse than one
# that fails: it sends the operator looking in the wrong place. So the result
# now carries workloadsReady, and the install graph verifies it.
#
# NOT FATAL HERE. It records the verdict and lets the graph's verify decide, so
# `make up` on a developer machine still prints its summary and leaves them
# with a cluster to inspect rather than an abort in the middle of one.
#
# WHAT IT WAITS FOR IS WHAT IS MEANT TO BE RUNNING (memql#3585). It waited for
# every Deployment in the namespace, including ones an overlay had deliberately
# scaled to 0 -- so the wait could not succeed on most machines, and clusterUp
# failed on a cluster where every other node was Available.
#
# The set therefore comes from scaled_up_deployments, which asks the cluster
# rather than trusting anything about what was scaled and when. Ordering alone
# would have fixed the symptom and left it flaky.
# what_is_not_ready -- one line per pod that is not Ready, with the container
# state's own reason. This is the difference between a slow install and a
# wedged one, and it was sitting unread in the API the whole time the old wait
# stared silently at a single blocking `kubectl wait`: a pod on
# `ContainerCreating` / `ImagePullBackOff` is downloading its world (fresh
# clusters pull EVERYTHING -- a new k3d cluster is a new containerd, nothing is
# cached), while one failing its startup probe with the database absent is
# waiting on CNPG, and one stuck on a missing Secret is misconfigured. Same
# spinner, three different next actions (memql#4073).
function what_is_not_ready() {
    kubectl get pods -n "$NAMESPACE" -o json 2>/dev/null | python3 -c '
import json, sys
try:
    pods = json.load(sys.stdin).get("items", [])
except Exception:
    sys.exit(0)
for p in pods:
    name = p.get("metadata", {}).get("name", "?")
    st = p.get("status", {})
    conds = {c.get("type"): c.get("status") for c in st.get("conditions", [])}
    if conds.get("Ready") == "True":
        continue
    why = st.get("phase", "?")
    for cs in st.get("containerStatuses", []) or st.get("initContainerStatuses", []):
        w = cs.get("state", {}).get("waiting")
        if w:
            why = w.get("reason", why)
            msg = (w.get("message") or "")[:60]
            if msg:
                why = f"{why}: {msg}"
            break
    print(f"  not ready: {name}  ({why})")
' 2>/dev/null || kubectl get pods -n "$NAMESPACE" --no-headers 2>/dev/null | awk '$2 !~ /^([0-9]+)\/\1$/ {print "  not ready: "$1"  ("$3")"}'
}

# available_count <names> -- how many of the named Deployments (`deployment.apps/x`,
# one per line) report Available right now.
#
# THE WAIT BELOW DID NOT KNOW THIS. Its `kubectl wait` over every name is all or
# nothing, so all it could say while it waited was how many seconds had passed.
# That is enough for a log line and too little for a progress bar: "Starting
# services 5 of 9" tells the operator the wait is moving, where "300 of 900"
# tells them only that time is. One read of the Deployments per poll buys the
# real count. A failed read counts nothing rather than failing the wait -- this
# number is narration, and the verdict is still `kubectl wait`'s.
function available_count() {
    local names="$1" name status count=0
    while read -r name status; do
        [[ -n "$name" && "$status" == "True" ]] || continue
        if grep -qxF "deployment.apps/${name}" <<<"$names"; then
            count=$((count + 1))
        fi
    done < <(kubectl get deployments -n "$NAMESPACE" \
        -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.conditions[?(@.type=="Available")].status}{"\n"}{end}' \
        2>/dev/null || true)
    printf '%s' "$count"
}

function wait_for_workloads() {
    # Param > env > default, resolved HERE as well as in main: tests (and any
    # future caller) source this file and call the function directly, where
    # main's cap_param resolution never ran. The env var historically carries
    # a trailing "s" (CI exports 720s); accept both spellings.
    local deadline="${WORKLOAD_TIMEOUT:-${MEMQL_K3D_WORKLOAD_TIMEOUT:-300}}" names retired waited=0 tick=5
    local started last_report=-30 remaining poll pause
    deadline="${deadline%s}"
    started=$SECONDS
    info "Waiting up to ${deadline}s for the MemQL workloads to become Available..."

    # SAY WHAT IS BEING LEFT OUT, before waiting rather than after. A narrowed
    # wait that never explains itself is how a false green starts.
    retired="$(retired_engine_deployments)"
    if [[ -n "$retired" ]]; then
        info "not waiting for $(printf '%s' "$retired" | tr '\n' ' '): a node type this tree no longer builds, so these belong to the release being upgraded from rather than to the revision under test (memql#5061)."
    fi

    # A successful comparison only rendered the manifests. The controller can
    # still be starting its first sync, so an empty namespace is not yet a
    # failed install. Creation and readiness share the same workload budget.
    while [[ -z "$(all_deployments)" ]]; do
        waited=$((SECONDS - started))
        remaining=$((deadline - waited))
        if (( remaining <= 0 )); then
            warn "no Deployments in ${NAMESPACE} after ${deadline}s -- ArgoCD has not applied them."
            WORKLOADS_READY=false
            WORKLOADS_REASON="ArgoCD applied no Deployments to ${NAMESPACE} within ${deadline}s: $(argocd_app_state)"
            return 0
        fi
        if (( waited - last_report >= 30 )); then
            info "waiting for ArgoCD to create the MemQL workloads (${waited}s/${deadline}s)."
            last_report=$waited
        fi
        pause=$tick
        if (( remaining < pause )); then pause=$remaining; fi
        sleep "$pause"
    done

    names="$(scaled_up_deployments)"
    if [[ -z "$names" ]]; then
        # Nothing at all is running. No install path produces this, and reading
        # it as success would make an entirely stopped namespace indistinguishable
        # from a healthy one -- which is the class of false green workloadsReady
        # exists to end.
        # WHY the set is empty matters, because the two causes send a reader to
        # different files. Everything held at zero replicas is an overlay
        # question; everything running a retired node type means the namespace
        # holds only the release being upgraded FROM, which is a version
        # question (memql#5061). Neither is success.
        if [[ -n "$retired" ]]; then
            warn "every Deployment in ${NAMESPACE} runs a node type this tree no longer builds -- nothing under test is running."
            WORKLOADS_READY=false
            WORKLOADS_REASON="every Deployment in ${NAMESPACE} runs an engine node type this tree no longer builds ($(printf '%s' "$retired" | tr '\n' ' ')), so nothing belonging to the revision under test is running"
            return 0
        fi
        warn "every Deployment in ${NAMESPACE} is scaled to 0 -- nothing is running."
        WORKLOADS_READY=false
        WORKLOADS_REASON="every Deployment in ${NAMESPACE} is scaled to 0, so nothing is running"
        return 0
    fi

    # A POLL THAT NARRATES, not one blocking wait (memql#4073). The old shape
    # was a single `kubectl wait --timeout=$deadline`: correct, and silent for
    # its whole life. On a fresh install the operator watched a bare spinner
    # for ten minutes and then read `workloadsReady=false` on a cluster that
    # went healthy seconds later -- measured: 40 image pulls, ~27 cumulative
    # minutes, the operand pull unable to even start until ArgoCD and the CNPG
    # operator were themselves pulled and admitted. Every 30s of not-ready
    # this prints WHO is not ready and WHY, so a slow pull reads as a slow
    # pull while it happens, and a timeout's last report is its diagnosis.
    # The phase the progress bar follows through the longest wait of an
    # install: how many of the Deployments meant to be running are Available.
    # Reported again only when the count moves.
    local total ready reported=-1
    total="$(grep -c . <<<"$names" || true)"
    ready="$(available_count "$names")"
    cap_progress "Starting services" "$ready" "$total"
    reported=$ready

    last_report=-30
    while :; do
        waited=$((SECONDS - started))
        remaining=$((deadline - waited))
        if (( remaining <= 0 )); then break; fi
        poll=$tick
        if (( remaining < poll )); then poll=$remaining; fi
        # kubectl shares this budget across all named resources. One second
        # expires while fetching an already-healthy ten-deployment cluster.
        # shellcheck disable=SC2086
        if kubectl wait --for=condition=Available --timeout="${poll}s" \
            -n "$NAMESPACE" $names >/dev/null 2>&1; then
            waited=$((SECONDS - started))
            cap_progress "Starting services" "$total" "$total"
            info "every MemQL workload is Available (after ${waited}s)."
            WORKLOADS_READY=true
            return 0
        fi
        ready="$(available_count "$names")"
        if [[ "$ready" != "$reported" ]]; then
            cap_progress "Starting services" "$ready" "$total"
            reported=$ready
        fi
        # The deadline includes time spent inside kubectl, not only sleeps.
        waited=$((SECONDS - started))
        # REPORT, THEN CHECK THE DEADLINE. The first failed poll always says who
        # is not ready (last_report starts 30s in the past). Checked the other
        # way round, a short budget spent inside one slow poll -- each poll
        # also counts the Available workloads for the progress bar -- timed out
        # without a word about what it was waiting on.
        if (( waited - last_report >= 30 )); then
            info "still waiting (${waited}s/${deadline}s):"
            what_is_not_ready >&2
            last_report=$waited
        fi
        if (( waited >= deadline )); then
            break
        fi
        remaining=$((deadline - (SECONDS - started)))
        if (( remaining <= 0 )); then break; fi
        pause=$tick
        if (( remaining < pause )); then pause=$remaining; fi
        sleep "$pause"
    done

    WORKLOADS_READY=false
    WORKLOADS_REASON="not every workload became Available within ${deadline}s: $(what_is_not_ready | tr '\n' '; ')"
    warn "not every workload that is scaled up became Available within ${deadline}s."
    # The REASON, on stderr, where the operator is already looking. A pod stuck
    # on a missing Secret and a pod that cannot pull its image are different
    # problems with the same symptom, and the difference is in here.
    what_is_not_ready >&2
    kubectl get pods -n "$NAMESPACE" >&2 || true
    kubectl get events -n "$NAMESPACE" --sort-by=.lastTimestamp 2>/dev/null | tail -15 >&2 || true
}

# All reconciliation dependencies must be ready before operator Applications
# receive their own budget. A serving UI alone cannot fetch or apply manifests.
function wait_for_argocd() {
    local resource remaining deadline=$((SECONDS + ARGOCD_TIMEOUT))
    for resource in deployment/argocd-redis deployment/argocd-repo-server statefulset/argocd-application-controller deployment/argocd-server; do
        remaining=$((deadline - SECONDS))
        info "Waiting for ${resource} (remaining: ${remaining}s)..."
        if ((remaining <= 0)) || ! kubectl rollout status "$resource" -n "$ARGOCD_NAMESPACE" --timeout="${remaining}s" >&2; then
            kubectl get pods -n "$ARGOCD_NAMESPACE" >&2 || true
            kubectl get events -n "$ARGOCD_NAMESPACE" --sort-by=.lastTimestamp 2>/dev/null | tail -15 >&2 || true
            cap_fail 5 "ArgoCD ${resource} did not become ready within ${ARGOCD_TIMEOUT}s. Retry repair after resolving the pod or image-pull error above."
        fi
    done
    ARGOCD_READY=true
    info "ArgoCD ${ARGOCD_VERSION} is ready."
}

#=============================================================================
# ARGOCD REPOSITORY CREDENTIAL (private downstream repos)
#=============================================================================

# The engine repo is public, so its Application syncs anonymously. A
# downstream stack whose Application tracks a PRIVATE repo must give ArgoCD
# a repository credential. To keep tokens out of argv (visible in ps), the
# credential is env-only:
#   MEMQL_K3D_REPO_TOKEN     -- token/password for REPO_URL (e.g. a GitHub
#                               fine-grained PAT, or `gh auth token`)
#   MEMQL_K3D_REPO_USERNAME  -- username (default x-access-token, correct
#                               for GitHub token auth)
# When the token env is present, an argocd repository Secret named
# <app-name>-repo is applied idempotently for REPO_URL.
function seed_repo_credential() {
    if [ -z "${MEMQL_K3D_REPO_TOKEN:-}" ]; then
        return 0
    fi

    section "Seeding ArgoCD repository credential for ${REPO_URL}"

    # The manifest travels via stdin (heredoc), never argv, so the token is
    # not visible in `ps`.
    kubectl apply -f - >&2 <<YAML
apiVersion: v1
kind: Secret
metadata:
  name: ${APP_NAME}-repo
  namespace: ${ARGOCD_NAMESPACE}
  labels:
    argocd.argoproj.io/secret-type: repository
stringData:
  type: git
  url: ${REPO_URL}
  username: ${MEMQL_K3D_REPO_USERNAME:-x-access-token}
  password: ${MEMQL_K3D_REPO_TOKEN}
YAML

    info "Repository credential '${APP_NAME}-repo' applied."
}

#=============================================================================
# ARGOCD APPLICATION
#=============================================================================

# kustomize_image_overrides -- the `kustomize.images` block for the Application,
# or nothing.
#
# WHY THE APPLICATION AND NOT A SECOND OVERLAY (memql#3572). The local overlay
# renames every node image to `memql-<node>:local` -- images that exist only
# after a developer runs `make dev` to build and import them. That is right for
# the inner loop and impossible for an install: nobody installing a cluster has
# built anything, which is why every pod sat in ImagePullBackOff.
#
# The two need different image VALUES, not a different topology, so this is
# expressed where a value belongs -- `spec.source.kustomize.images` on the
# Application -- rather than as a second overlay, a component, or an
# `if installing` branch in the manifests. Same manifests, same overlay, same
# sync path; only the registry differs. That is the line
# docs/public/operate/environment-parity.md draws.
#
# THE KEYS ARE READ OUT OF THE OVERLAY, never listed here. kustomize matches an
# override on the name as it appears in the BASE manifests, and the overlay
# already names every node. A hand-kept list in this script would be a second
# copy that silently stops covering a node the day one is added.
#
# THE DATABASE OPERAND IS NOT A NODE, AND CONFLATING THE TWO BROKE THE INSTALL
# (memql#4063). Discovering names by matching `memql-*` is right for nodes and
# wrong for `memql-db`, which CloudNativePG added to the overlay when the
# database became a CNPG Cluster -- so the sweep silently widened to cover an
# image on a DIFFERENT VERSION AXIS. It still has to be overridden (the
# overlay's `16-dev` is a `make db-image` artifact an installer never built,
# exactly like `memql-bff:local`), but with the operand's own tag:
#
#   CNPG parses a PostgreSQL version off `spec.imageName` and REFUSES what it
#   cannot read. Stamping the engine release on it produced
#     Cluster "memql-db" is invalid: spec.imageName: Invalid value:
#     "ghcr.io/znasllc-io/memql-db:0.19.0": Unsupported PostgreSQL version.
#   which is an admission-webhook rejection, so the Cluster is never created,
#   `memql-db-rw` never resolves, and every node fails readiness against a DNS
#   error naming nothing. The whole install reports "workloadsReady did not
#   hold" and points at nothing.
#
# So the sweep still finds the names, and the TAG is chosen per image.
function kustomize_image_overrides() {
    [[ -n "$IMAGE_REGISTRY" ]] || return 0

    local kustomization="${REPO_ROOT}/${OVERLAY_PATH}/kustomization.yaml"
    if [[ ! -f "$kustomization" ]]; then
        cap_fail 4 "cannot read ${kustomization} to discover the node images; --image-registry needs the overlay to resolve them against"
    fi

    local names name out=""
    names="$(sed -n 's/^[[:space:]]*-[[:space:]]*name:[[:space:]]*\(.*memql-[a-z]*\)[[:space:]]*$/\1/p' "$kustomization")"
    if [[ -z "$names" ]]; then
        cap_fail 5 "no node images found in ${kustomization}; --image-registry has nothing to override"
    fi
    for name in $names; do
        local base tag
        base="$(basename "$name")"
        if [[ "$base" == "$DB_IMAGE_NAME" ]]; then
            # Defaulted at the point of use as well as in main(), so no caller
            # can emit an UNTAGGED operand -- which kustomize would render as a
            # bare `memql-db`, and CNPG would reject for the same unreadable
            # -version reason, one indirection further from the cause.
            tag="${DB_IMAGE_TAG:-$DEFAULT_DB_IMAGE_TAG}"
        else
            tag="$IMAGE_TAG"
        fi
        out+="
      - ${name}=${IMAGE_REGISTRY}/${base}:${tag}"
    done
    printf '      images:%s\n' "$out"
}

# kustomize_host_overrides -- the `kustomize.patches` entries that repoint every
# local front door (each Ingress, plus the TURN route) at the domain, or nothing.
#
# WHY THE APPLICATION AND NOT A SECOND OVERLAY. The same reasoning as the image
# overrides above (memql#3572): the two need different hostname VALUES, not a
# different topology, so it is expressed where a value belongs. One overlay, one
# sync path, no `if installing` branch in the manifests.
#
# WHY ONLY THE FRONT DOORS. Everything else the domain touches is process config
# and reaches the pods through the memql-domain ConfigMap, derived by
# component/envregistry/domain.go. An Ingress host is a Kubernetes API object, so it
# has to be in the render.
#
# THE LIST IS HAND-KEPT, AND IT DRIFTED (memql#6205). It named api, identity and
# voice; os, utcp, vscode and the edge sites front door joined the overlay and
# never joined this list, so a custom-domain cluster derived every issuer and
# CORS origin from its domain while MemQL OS, UTCP, the VS Code page and every
# hosted site stayed routed at memql.localhost only. A new front door needs its
# entry here; TestKustomizeHostOverridesCoverEveryLocalFrontDoor reads every host
# the overlay commits at the default domain and fails on one this leaves behind,
# or on a replace of a host the overlay does not have (kustomize refuses the
# whole render on a missing path).
#
# ONLY WHEN OVERRIDDEN. The overlay commits OVERLAY_DEFAULT_DOMAIN as its
# Ingress hostname, so the common case emits no generated YAML at all and a
# plain `kubectl apply -k` still produces a working front door.
function kustomize_host_overrides() {
    [[ "$DOMAIN" != "$OVERLAY_DEFAULT_DOMAIN" ]] || return 0
    cat <<EOF
      patches:
        - target:
            kind: Ingress
            name: api-front-door
          patch: |-
            - op: replace
              path: /spec/rules/0/host
              value: api.${DOMAIN}
            - op: replace
              path: /spec/tls/0/hosts/0
              value: api.${DOMAIN}
        - target:
            kind: Ingress
            name: identity-front-door
          patch: |-
            - op: replace
              path: /spec/rules/0/host
              value: identity.${DOMAIN}
            - op: replace
              path: /spec/tls/0/hosts/0
              value: identity.${DOMAIN}
        - target:
            kind: Ingress
            name: voice-front-door
          patch: |-
            - op: replace
              path: /spec/rules/0/host
              value: voice.${DOMAIN}
            - op: replace
              path: /spec/tls/0/hosts/0
              value: voice.${DOMAIN}
        - target:
            kind: IngressRouteTCP
            name: voice-turn
          patch: |-
            - op: replace
              path: /spec/routes/0/match
              value: HostSNI(\`turn.${DOMAIN}\`)
        - target:
            kind: Ingress
            name: utcp-front-door
          patch: |-
            - op: replace
              path: /spec/rules/0/host
              value: utcp.${DOMAIN}
            - op: replace
              path: /spec/tls/0/hosts/0
              value: utcp.${DOMAIN}
        - target:
            kind: Ingress
            name: meli-front-door
          patch: |-
            - op: replace
              path: /spec/rules/0/host
              value: meli.${DOMAIN}
            - op: replace
              path: /spec/tls/0/hosts/0
              value: meli.${DOMAIN}
        - target:
            kind: Ingress
            name: meli-stream-front-door
          patch: |-
            - op: replace
              path: /spec/rules/0/host
              value: meli.${DOMAIN}
            - op: replace
              path: /spec/tls/0/hosts/0
              value: meli.${DOMAIN}
        - target:
            kind: Ingress
            name: os-front-door
          patch: |-
            - op: replace
              path: /spec/rules/0/host
              value: os.${DOMAIN}
            - op: replace
              path: /spec/tls/0/hosts/0
              value: os.${DOMAIN}
        - target:
            kind: Ingress
            name: vscode-front-door
          patch: |-
            - op: replace
              path: /spec/rules/0/host
              value: vscode.${DOMAIN}
            - op: replace
              path: /spec/tls/0/hosts/0
              value: vscode.${DOMAIN}
        - target:
            kind: Ingress
            name: edge-front-door
          patch: |-
            - op: replace
              path: /spec/tls/0/hosts/0
              value: "*.${DOMAIN}"
            - op: replace
              path: /spec/tls/0/hosts/1
              value: ${DOMAIN}
            - op: replace
              path: /spec/rules/0/host
              value: "*.${DOMAIN}"
            - op: replace
              path: /spec/rules/1/host
              value: ${DOMAIN}
EOF
}

# kustomize_source_block -- the whole `kustomize:` mapping, or nothing.
#
# ONE `kustomize:` KEY. Both emitters produce sub-blocks of the same mapping, so
# the key itself is written here exactly once; a second `kustomize:` line would
# be a duplicate mapping key and ArgoCD would silently keep only one of them.
function kustomize_source_block() {
    local images hosts
    images="$(kustomize_image_overrides)"
    hosts="$(kustomize_host_overrides)"
    [[ -n "$images" || -n "$hosts" ]] || return 0
    # `$(...)` strips trailing newlines, so each part gets one put back. Without
    # it the last image override and the `patches:` key end up on one line and
    # the Application's YAML silently loses the host patches entirely.
    printf '\n    kustomize:\n'
    [[ -n "$images" ]] && printf '%s\n' "$images"
    [[ -n "$hosts" ]] && printf '%s\n' "$hosts"
    return 0
}


#=============================================================================
# OPERATOR STACK (cert-manager + CloudNativePG + Kueue)
#=============================================================================

# _register_operator_app <manifest> -- apply one committed operator Application
# manifest, named by its path in the checkout.
#
# The manifest is the single source of truth; this only overrides its
# targetRevision so a branch that bumps an operator pin is testable locally,
# which is exactly the treatment the mesh Application already gets. A
# downstream stack points --repo-url at its OWN repo, where these manifests do
# not exist, so in that case the committed `main` is left alone -- that is a
# statement about which REPO owns the operator stack, not an environment branch.
#
# A PATH, NOT AN APP NAME (memql#6387). cert-manager and CloudNativePG live in
# deploy/argocd/apps/, which root.yaml renders on the cloud; Kueue's
# Application is deploy/kueue/application.yaml and must stay out of that
# directory, because only an installation that composes the pipelines queue
# wants the operator, and the local cluster registers it here.
function _register_operator_app() {
    local path="${REPO_ROOT}/$1" manifest patch
    if [[ "${REPO_URL}" == "https://github.com/znasllc-io/memql.git" ]]; then
        # ArgoCD can start syncing immediately on apply. Render the selected
        # revision BEFORE that first write, rather than briefly admitting main.
        # Capture first so a failed render cannot pipe partial output to apply.
        patch="{\"spec\":{\"source\":{\"targetRevision\":\"$(cap_json_escape "${TARGET_REVISION}")\"}}}"
        manifest="$(kubectl patch --local -f "${path}" \
            --type=merge -p "$patch" -o yaml)" || return $?
        printf '%s\n' "$manifest" | kubectl apply -f - >&2
    else
        kubectl apply -f "${path}" >&2
    fi
}

# _wait_for_operator <namespace> <application> <deployment...> -- wait for ArgoCD to have
# created the Deployments AND for them to be available.
#
# Two waits, not one, because they fail for different reasons and `kubectl
# rollout status` cannot express the first: until ArgoCD syncs, the Deployment
# does not exist, and `rollout status` on a missing object errors immediately
# rather than waiting. Polling for existence first turns "Argo has not synced
# yet" into a wait instead of a spurious failure.
function _wait_for_operator() {
    local ns="$1" APP_NAME="$2"
    shift 2
    local timeout="${MEMQL_K3D_OPERATOR_TIMEOUT:-300}"
    local d deadline started=$SECONDS comparison_checked=false
    local stack_deadline="${operator_stack_deadline:-$((SECONDS + OPERATOR_STACK_TIMEOUT))}"
    # Repository comparison and pod readiness are different waits. A cold
    # fetch must not consume the five minutes intended for the pods to start.
    # Existing Deployments still go straight to their readiness checks.
    cap_progress "Starting cluster services"
    deadline=$((SECONDS + timeout))
    if ((deadline > stack_deadline)); then deadline=$stack_deadline; fi

    for d in "$@"; do
        while ! kubectl get deployment "$d" -n "$ns" --request-timeout=10s &>/dev/null; do
            if [[ "$comparison_checked" == false ]] && ((timeout > 0 && SECONDS < stack_deadline)); then
                cap_progress "Downloading cluster configuration"
                wait_for_app_comparison "$stack_deadline"
                comparison_checked=true
                deadline=$((SECONDS + timeout))
                if ((deadline > stack_deadline)); then deadline=$stack_deadline; fi
                cap_progress "Starting cluster services"
                continue
            fi
            if ((SECONDS >= deadline)); then
                local reason
                reason="$(argocd_app_state)"
                operator_diagnostics "$ns"
                cap_fail 5 "timed out after $((SECONDS - started))s waiting for deployment/${d} in ${ns}. ${reason}"
            fi
            sleep 3
        done
    done
    # ONE BUDGET FOR THE WHOLE CALL, not one per Deployment (memql#5029).
    # `deadline` above is computed once, but this loop used to hand each
    # Deployment a fresh full `--timeout`, so cert-manager's three plus CNPG's
    # two could consume 5 x 480s = 2400s against a step the install graph caps
    # at its outer ceiling. The kill arrived as an executor timeout with no envelope
    # at all -- "the script produced no result envelope" -- which names neither
    # the namespace nor the Deployment. Each wait now gets what is LEFT.
    for d in "$@"; do
        local remaining=$((deadline - SECONDS))
        if ((remaining <= 0)); then
            operator_diagnostics "$ns"
            cap_fail 5 "operator readiness deadline reached before deployment/${d} in ${ns} became available. $(argocd_app_state)"
        fi
        kubectl rollout status "deployment/${d}" -n "$ns" --timeout="${remaining}s" >&2 \
            || { operator_diagnostics "$ns"; cap_fail 5 "deployment/${d} in ${ns} did not become available. $(argocd_app_state)"; }
    done
    info "  ${ns}: $* ready"
}

function operator_diagnostics() {
    local ns="$1"
    argocd_app_state >&2
    printf '\n' >&2
    kubectl get application "$APP_NAME" -n "$ARGOCD_NAMESPACE" --request-timeout=10s \
        -o jsonpath='{.status.operationState.phase}{": "}{.status.operationState.message}{"\n"}{range .status.operationState.syncResult.resources[*]}{.kind}{"/"}{.name}{": "}{.message}{"\n"}{end}' >&2 || true
    kubectl get pods -n "$ARGOCD_NAMESPACE" --request-timeout=10s >&2 || true
    kubectl get pods -n "$ns" --request-timeout=10s >&2 || true
    kubectl get events -n "$ns" --request-timeout=10s --sort-by=.lastTimestamp 2>/dev/null | tail -15 >&2 || true
    # Running pods do not prove that the controller can reach the API, Redis or
    # the repository server. With no Application status, these logs may be the
    # only account of why reconciliation never started. Bound each read so a
    # broken API cannot turn failure reporting into another indefinite wait.
    local resource
    for resource in statefulset/argocd-application-controller deployment/argocd-repo-server; do
        info "Recent ${resource} logs:"
        kubectl logs "$resource" -n "$ARGOCD_NAMESPACE" --request-timeout=10s \
            --pod-running-timeout=5s --tail=50 >&2 || true
    done
}

# checkout_has_local_queue -- whether the checkout this run installs composes the
# pipeline queue (memql#6387), told by the file that arrived with it.
#
# THE SCRIPT AND THE CHECKOUT CAN BE FROM DIFFERENT RELEASES. `make up` runs a
# checkout's own up.sh, but the editor's installer runs ITS bundled copy against
# the release it cloned (--repo-root), and every release before the queue lacks
# both deploy/argocd/local/project.yaml and an overlay that needs Kueue.
# Applying a project file that is not there stops the install. Registering Kueue
# there would add an operator whose Job webhooks, before memql#6396, fail every
# Job in memql-pipelines while its controller is down, on a cluster with no
# queue to gain from it. So the checkout decides by a file it carries, as
# merge_argocd_settings does: a fact about the checkout's version, not an
# environment branch. up_local_queue_test.go runs both paths.
function checkout_has_local_queue() {
    [[ -f "${REPO_ROOT}/deploy/argocd/local/project.yaml" ]]
}

# install_operator_stack -- register cert-manager, CloudNativePG and Kueue, in
# that order, and wait for each.
#
# WHY THE ORDER IS ENFORCED HERE AND NOT LEFT TO SYNC-WAVES. The waves on
# cert-manager's and CloudNativePG's Application manifests (-2 and -1) express
# the dependency declaratively for the cloud app-of-apps; Kueue's (-1) is for an
# installation that registers it beside them, since root.yaml does not. Locally the Applications are applied directly, so the
# waves do not order them; and the failure they prevent is not cosmetic -- the
# Barman Cloud plugin's manifest declares Certificate and Issuer objects, so
# without cert-manager's CRDs already served the CNPG Application does not
# degrade, it fails to apply. Waiting turns a retry loop that eventually
# converges into a bring-up that either works or says why.
#
# KUEUE IS THE PIPELINE QUEUE'S CONTROLLER (memql#6387). The local overlay
# composes deploy/k8s/components/pipelines-capacity, whose ClusterQueue,
# ResourceFlavor, LocalQueue and WorkloadPriorityClasses are Kueue's kinds, and
# whose ceiling policy's kind is installed beside the controller. An overlay
# synced without them is refused as unknown kinds, so the operator is waited
# for here, before apply_argocd_app, as CNPG is for the database. The wait
# matters for its own kinds: only its two Job webhooks fail open
# (deploy/kueue/README.md), and the ones that validate a ClusterQueue, a flavor
# or a Workload refuse while no controller answers. It is last because nothing
# in it depends on the other two and nothing in them on it, and it shares the
# one stack deadline. A checkout from before the queue does not register it
# (checkout_has_local_queue).
#
# The stack is reconciled by ArgoCD in every environment, from the same
# directories; this function is bootstrap, not a second install path.
function install_operator_stack() {
    local operator_stack_deadline=$((SECONDS + OPERATOR_STACK_TIMEOUT))
    section "Registering the cluster operator stack (cert-manager + CloudNativePG + Kueue)"
    # One phase for this and apply_argocd_app, which follows it: both register
    # what the cluster is to run, and a status line that changed between them
    # would be naming the installer's steps rather than the operator's wait.
    cap_progress "Registering services"

    info "cert-manager -> deploy/cert-manager/install"
    _register_operator_app deploy/argocd/apps/cert-manager.yaml
    _wait_for_operator cert-manager cert-manager cert-manager cert-manager-cainjector cert-manager-webhook

    info "CloudNativePG + Barman Cloud plugin -> deploy/cnpg/install"
    _register_operator_app deploy/argocd/apps/cnpg-operator.yaml
    _wait_for_operator cnpg-system cnpg-operator cnpg-controller-manager barman-cloud

    if checkout_has_local_queue; then
        info "Kueue (the pipeline queue's controller) -> deploy/kueue/install"
        _register_operator_app deploy/kueue/application.yaml
        _wait_for_operator kueue-system kueue kueue-controller-manager
    else
        info "Kueue: not registered; this checkout predates the local pipeline queue."
    fi

    OPERATOR_STACK_READY=true
}

function apply_argocd_app() {
    section "Registering Application '${APP_NAME}' in ArgoCD"

    info "Target revision: ${TARGET_REVISION}"
    info "Repo URL:        ${REPO_URL}"
    info "Overlay path:    ${OVERLAY_PATH}"

    # Apply the AppProject first (required before the Application). The
    # engine's memql AppProject restricts sourceRepos to the engine repo, so
    # a downstream stack tracking its own repo supplies its own AppProject
    # manifest via --project-manifest and names it via --app-project.
    #
    # THE ENGINE'S DEFAULT IS LOCAL'S OWN COPY (memql#6387):
    # deploy/argocd/apps/project.yaml plus the pipeline queue's eight
    # cluster-scoped kinds, which the local overlay renders and the shared
    # project refuses. Not a widened shared project: the cloud overlays render
    # none of those kinds, and widening it would allow ClusterRoleBinding to
    # every Application on the cloud too. Not in deploy/argocd/apps/, which
    # root.yaml renders on the cloud. up_local_queue_test.go holds the copy to
    # the shared file plus exactly those kinds. A checkout from before the queue
    # has neither the file nor the kinds, and gets the shared project it always
    # had (checkout_has_local_queue).
    local default_project="${REPO_ROOT}/deploy/argocd/apps/project.yaml"
    if checkout_has_local_queue; then
        default_project="${REPO_ROOT}/deploy/argocd/local/project.yaml"
    fi
    kubectl apply -f "${PROJECT_MANIFEST:-$default_project}" >&2

    # Generate and apply the local Application manifest.
    # We template the targetRevision so it follows the current branch.
    local source_overrides
    source_overrides="$(kustomize_source_block)"
    kubectl apply -f - >&2 <<YAML
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: ${APP_NAME}
  namespace: ${ARGOCD_NAMESPACE}
  finalizers:
    - resources-finalizer.argocd.argoproj.io
  annotations:
    # Record which branch/revision this Application was bootstrapped against.
    memql.io/bootstrap-revision: "${TARGET_REVISION}"
spec:
  project: ${APP_PROJECT}
  source:
    repoURL: ${REPO_URL}
    targetRevision: ${TARGET_REVISION}
    path: ${OVERLAY_PATH}${source_overrides}
  destination:
    server: https://kubernetes.default.svc
    namespace: ${NAMESPACE}
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      # The namespace is created by base/namespace.yaml.
      - CreateNamespace=false
      - RespectIgnoreDifferences=true
      - ApplyOutOfSyncOnly=true
  ignoreDifferences:
    - group: apps
      kind: Deployment
      jsonPointers:
        - /spec/replicas
    # The pipeline queue's owner controls (memql#6387), exactly the fields the
    # first installation delegates: the Cluster app saves the four budgets, the
    # admission switch and its change marker by patching the ClusterQueue, and
    # selfHeal would revert each save. Pool selection, namespace selection,
    # preemption and the operator ceiling stay reconciled.
    - group: kueue.x-k8s.io
      kind: ClusterQueue
      name: memql-background
      jsonPointers:
        - /spec/stopPolicy
        - /spec/resourceGroups/0/flavors/0/resources/0/nominalQuota
        - /spec/resourceGroups/0/flavors/0/resources/1/nominalQuota
        - /spec/resourceGroups/0/flavors/0/resources/2/nominalQuota
        - /spec/resourceGroups/0/flavors/0/resources/3/nominalQuota
        - /metadata/annotations/memql.io~1capacity-change
YAML

    info "Application '${APP_NAME}' registered."
    info "ArgoCD will begin syncing from ${REPO_URL}@${TARGET_REVISION}."
    info "Note: if this is a new branch, ensure it is pushed to GitHub before"
    info "      ArgoCD fetches it (ArgoCD cannot access local filesystem branches)."

    wait_for_app_comparison
}

# argocd_app_state -- the Application's own account of itself, on one line.
#
# Used in a failure message and in WORKLOADS_REASON, so it must never fail:
# every read falls back to a literal rather than an empty string, because an
# empty diagnosis reads as "nothing was wrong" to whoever gets the message.
function argocd_app_state() {
    local sync health conds
    sync="$(kubectl get application "${APP_NAME}" -n "${ARGOCD_NAMESPACE}" \
        --request-timeout=10s -o jsonpath='{.status.sync.status}' 2>/dev/null || true)"
    health="$(kubectl get application "${APP_NAME}" -n "${ARGOCD_NAMESPACE}" \
        --request-timeout=10s -o jsonpath='{.status.health.status}' 2>/dev/null || true)"
    conds="$(kubectl get application "${APP_NAME}" -n "${ARGOCD_NAMESPACE}" \
        --request-timeout=10s -o jsonpath='{range .status.conditions[*]}{.type}: {.message}{"; "}{end}' 2>/dev/null || true)"
    printf 'Application %s sync=%s health=%s%s' \
        "${APP_NAME}" "${sync:-<none>}" "${health:-<none>}" \
        "${conds:+ conditions: ${conds}}"
}

# Read one snapshot: a refresh annotation and its old ComparisonError must not
# come from different reconciliations. Argo removes the annotation together with
# the new status, after the requested comparison completes.
function argocd_comparison_state() {
    kubectl get application "${APP_NAME}" -n "${ARGOCD_NAMESPACE}" --request-timeout=10s -o jsonpath='{.status.sync.status}{"\n"}{.metadata.annotations.argocd\.argoproj\.io/refresh}{"\n"}{range .status.conditions[?(@.type=="ComparisonError")]}{.type}{": "}{.message}{"\n"}{end}{range .status.conditions[?(@.type=="InvalidSpecError")]}{.type}{": "}{.message}{"\n"}{end}{range .status.conditions[?(@.type=="UnknownError")]}{.type}{": "}{.message}{"\n"}{end}{"."}'
}

# Only transient source transport failures get an automatic retry. A missing
# revision, invalid manifest, denied repository or invalid project needs a fix.
# ARGOCD_GIT_ATTEMPTS_COUNT in our pinned Argo only retries ls-remote, NOT the
# native `git fetch` that failed on Pop!_OS. syncPolicy.retry runs later still.
function argocd_retryable_source_error() {
    local message
    message="$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')"
    case "$message" in
        *invalidspecerror:*|*unknownerror:*) return 1 ;;
    esac
    case "$message" in
        *comparisonerror:*) ;;
        *) return 1 ;;
    esac
    case "$message" in
        *'connection reset by peer'*|*'early eof'*|*'unexpected disconnect'*|\
        *'transfer closed with'*|*'bytes of body are still expected'*|\
        *'tls connection was non-properly terminated'*|*'http/2 stream'*|\
        *'connection timed out'*|*'i/o timeout'*|*'deadline exceeded'*|\
        *'failed timeout after'*|*'temporary failure in name resolution'*|\
        *'could not resolve host'*|*'the requested url returned error: 429'*|\
        *'the requested url returned error: 500'*|*'the requested url returned error: 502'*|\
        *'the requested url returned error: 503'*|*'the requested url returned error: 504'*) return 0 ;;
    esac
    return 1
}

# A hard refresh bypasses the cached comparison failure and actually asks the
# repo-server to fetch again. Keep the selected revision and ArgoCD deployment
# path; never turn a transport failure into a direct-apply or a different ref.
# The optional absolute deadline bounds comparison by the shared operator stack.
function wait_for_app_comparison() {
    local deadline="${1:-$((SECONDS + APP_COMPARE_TIMEOUT))}"
    local started=$SECONDS
    local snapshot sync="" refresh="" err="" confirmations=0 tick=3
    local retries=0 next_retry=0 backoff=5 remaining
    local next_report=$((SECONDS + 30))
    local -r APP_ERROR_CONFIRMATIONS=3 MAX_SOURCE_RETRIES=3

    info "Waiting for ArgoCD to compare '${APP_NAME}' against its source..."
    while ((SECONDS < deadline)); do
        if snapshot="$(argocd_comparison_state 2>/dev/null)"; then
            snapshot="${snapshot%.}"
            sync="${snapshot%%$'\n'*}"
            snapshot="${snapshot#*$'\n'}"
            refresh="${snapshot%%$'\n'*}"
            err="${snapshot#*$'\n'}"
            # A requested retry still carries the previous failure until the
            # controller publishes its result. Do not spend retries on it.
            if [[ -n "$refresh" ]]; then
                confirmations=0
            elif [[ -n "$err" ]]; then
                if argocd_retryable_source_error "$err"; then
                    confirmations=0
                    if ((next_retry == 0)); then next_retry=$((SECONDS + backoff)); fi
                    if ((SECONDS >= next_retry)); then
                        if ((retries >= MAX_SOURCE_RETRIES)); then
                            cap_fail 5 "ArgoCD could not download the source for '${APP_NAME}' after ${retries} automatic retries: ${err}"
                        fi
                        info "Source download interrupted. Retrying '${APP_NAME}' ($((retries + 1))/${MAX_SOURCE_RETRIES})..."
                        if ! kubectl annotate application "$APP_NAME" -n "$ARGOCD_NAMESPACE" \
                            argocd.argoproj.io/refresh=hard --overwrite --request-timeout=10s >&2; then
                            cap_fail 5 "Could not request another source download for '${APP_NAME}'. ${err}"
                        fi
                        retries=$((retries + 1))
                        backoff=$((backoff * 2))
                        next_retry=0
                    fi
                else
                    confirmations=$((confirmations + 1))
                    if ((confirmations >= APP_ERROR_CONFIRMATIONS)); then
                        cap_fail 5 "ArgoCD refused the source for application '${APP_NAME}': ${err}"
                    fi
                fi
            else
                confirmations=0
                next_retry=0
                case "$sync" in
                    Synced|OutOfSync)
                        info "ArgoCD compared '${APP_NAME}' (sync=${sync}); reconciliation is under way."
                        return 0 ;;
                esac
            fi
        fi
        if ((SECONDS >= next_report)); then
            info "Still waiting for ArgoCD to compare '${APP_NAME}' ($((SECONDS - started))s elapsed)."
            next_report=$((SECONDS + 30))
        fi
        remaining=$((deadline - SECONDS))
        if ((remaining <= 0)); then break; fi
        if ((remaining < tick)); then sleep "$remaining"; else sleep "$tick"; fi
    done
    if [[ -n "$err" ]]; then
        cap_fail 5 "ArgoCD could not compare the source for '${APP_NAME}' before the deadline (${retries} automatic retries). ${err}"
    fi

    # NOT FATAL. A comparison that has not finished is a slow fetch, which is
    # the same class as a slow image pull -- and this script does not abort a
    # developer's cluster over slow. It is recorded instead, so the reason
    # travels even if the namespace turns out empty.
    warn "ArgoCD produced no comparison for '${APP_NAME}' after $((SECONDS - started))s."
    warn "  $(argocd_app_state)"
}

#=============================================================================
# SEED SECRETS
#=============================================================================

function seed_secrets() {
    section "Seeding local k8s Secrets"
    cap_progress "Seeding secrets"

    # Ensure the memql namespace exists before seeding.
    if ! kubectl get namespace "${NAMESPACE}" &>/dev/null; then
        info "Namespace '${NAMESPACE}' not yet created by ArgoCD -- creating for secrets..."
        kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f - >&2
    fi

    info "Running scripts/k3d/seed-secrets.sh..."
    # --repo-root TRAVELS (memql#3570). seed-secrets.sh reads
    # deploy/k8s/base/tls/gen-internal-ca.sh out of the repository, and defaults
    # its own root to two levels above ITSELF. Run from a packaged extension
    # that is the STAGED tree, which carries scripts/ and nothing else -- so the
    # generator was not found, the internal CA was never seeded, and every node
    # that mounts memql-ca stalled in ContainerCreating forever while the
    # install reported success. memql#3491 threaded this value into k3d.up and
    # stopped there; it has to reach the script that actually reads deploy/.
    # --caroot TRAVELS for the same reason, one layer further down (memql#4069).
    # seed-secrets.sh does not issue the front-door pair either -- it delegates
    # to install.mkcert, which resolves `mkcert -CAROOT` when told nothing. The
    # installer does not use that root (its localCA step creates the CA under
    # ~/.memql/mkcert), so with the value dropped here the install either failed
    # outright on a machine with no CA in the default root -- which is what
    # killed every leg of the CI cluster lane -- or, on a machine that had run
    # `make up`, silently issued the cluster's certificate from a CA it neither
    # created nor removes. Empty stays empty: `make up` passes none and gets the
    # machine default, exactly as before.
    bash "${SCRIPT_DIR}/seed-secrets.sh" --namespace="${NAMESPACE}" --repo-root="${REPO_ROOT}" --domain="${DOMAIN}" \
        ${MKCERT_CAROOT:+--caroot="${MKCERT_CAROOT}"} >&2
    SECRETS_SEEDED=true
}

# refuse_domain_change -- a cluster's domain is chosen once (memql#3593).
#
# Changing it invalidates every passkey (the WebAuthn RP id is derived from the
# domain), every live session and node token (the issuer is
# https://identity.<domain>), the certificate SANs and the hosts block. A
# half-migrated cluster fails at sign-in with an error naming none of those
# things, so the honest move is to refuse and name the one command that does it
# properly. Local data is disposable, which is what makes that cheap.
function refuse_domain_change() {
    local existing
    existing="$(kubectl get configmap memql-domain -n "${NAMESPACE}" \
        -o jsonpath='{.data.MEMQL_DOMAIN}' 2>/dev/null || true)"
    [[ -n "$existing" ]] || return 0
    [[ "$existing" == "$DOMAIN" ]] && return 0
    cap_fail 3 "this cluster is serving ${existing} and --domain says ${DOMAIN}; a domain is chosen once -- it is baked into every passkey, session, certificate and hosts entry. Re-run with --domain=${existing}, or rebuild with: make up-refresh DOMAIN=${DOMAIN}"
}

#=============================================================================
# STATUS SUMMARY
#=============================================================================

function print_summary() {
    # THE BANNER MUST NOT OUTRANK THE VERDICT (memql#5029). This printed
    # "Bootstrap complete" unconditionally, so a run whose namespace ArgoCD
    # never populated ended on those two words and a list of entry points that
    # answer nothing -- and the transcript's last line about the install said
    # it worked. A summary is allowed to be optimistic about what happens next;
    # it is not allowed to contradict what this script already measured.
    if [[ "$WORKLOADS_READY" == "true" ]]; then
        section "Bootstrap complete"
    else
        section "Bootstrap finished -- THE WORKLOADS ARE NOT READY"
    fi

    {
        echo ""
        echo "  Cluster:        k3d-${CLUSTER_NAME}"
        echo "  ArgoCD version: ${ARGOCD_VERSION}"
        echo "  Application:    ${APP_NAME} (${TARGET_REVISION} -> ${OVERLAY_PATH})"
        echo "  Namespace:      ${NAMESPACE}"
        echo ""
        if [[ "$WORKLOADS_READY" != "true" ]]; then
            echo "  NOT READY: ${WORKLOADS_REASON:-the workload wait did not succeed}"
            echo ""
            echo "  The cluster is left standing so it can be inspected:"
            echo "    kubectl get pods -n ${NAMESPACE}"
            echo "    kubectl -n ${ARGOCD_NAMESPACE} get application ${APP_NAME} -o yaml"
            echo ""
            echo "  The entry points below will not answer until the workloads are Available."
            echo ""
        fi
        echo "  Entry points (front door on 443; *.memql.localhost resolves to 127.0.0.1):"
        echo "    https://identity.memql.localhost         identity (web UI + JWKS)"
        echo "    https://os.memql.localhost               MemQL OS (the desktop shell + ops console)"
        echo "    localhost:5432                           postgres (debug)"
        echo ""
        echo "  Client edge (Cockpit / SDKs), on demand:"
        echo "    kubectl port-forward -n ${NAMESPACE} svc/bff 50051:50051"
        echo "    (utcp is the UTCP-protocol head; also serves gRPC on :50051)"
        echo ""
        echo "  Next steps:"
        echo "    1. Watch ArgoCD sync:  kubectl get apps -n argocd -w"
        echo "    2. Check pod status:   kubectl get pods -n ${NAMESPACE}"
        echo "    3. Inner-loop dev:     make dev (E0.4 -- build -> import -> sync)"
        echo ""
        echo "  Tear down:  make down"
        echo ""
    } >&2
}

#=============================================================================
# ENTRY POINT
#=============================================================================


# require_checkout <dir> -- refuse a root that is not a real MemQL checkout.
#
# A BEHAVIOUR CHANGE, stated plainly: this script used to proceed with whatever
# it derived. It now fails.
#
# The reason is that the two obvious failures are not the dangerous one. A
# missing deploy/argocd/bootstrap makes `kubectl apply -k` fail loudly and
# anyone testing once would see it. The silent one is the target revision: it is
# read from `git -C "$REPO_ROOT" rev-parse --abbrev-ref HEAD`, and a directory
# that is not a git tree used to make that fall through to "main" with nothing
# reported -- so a run would reconcile the cluster against whatever main
# happened to be, having been asked for something else.
#
# That cannot be fixed by shipping more files, because the problem is not which
# files are present: the root has to BE a checkout. So the honest move is to
# refuse, with exit 4 (prerequisite missing) naming what is wrong, rather than
# guess a revision.
# resolve_target_revision <repo-root> -- the revision ArgoCD should reconcile the
# MANIFESTS from, which must be the same release the IMAGES come from.
#
# `git rev-parse --abbrev-ref HEAD` answers the literal string "HEAD" for a
# DETACHED checkout, and an install is always detached: clone-stack.sh checks out
# a release TAG. ArgoCD then resolves "HEAD" to the repository's DEFAULT BRANCH,
# so an install that pinned its images to v0.16.1 reconciled its manifests from
# main -- and the tag, the one thing the operator pinned, was silently dropped
# (memql#3602).
#
# The skew is invisible until the two disagree, and then it is total: main's
# overlay stopped setting the identity env because the engine derives it now,
# and a v0.16.1 binary does not derive anything. The install completed green and
# could not be signed into.
#
# So: a detached HEAD sitting exactly on a tag resolves to that TAG; anything
# else keeps the branch name it already used.
function resolve_target_revision() {
    local root="$1" branch tag
    branch="$(git -C "${root}" rev-parse --abbrev-ref HEAD 2>/dev/null || true)"
    if [[ "$branch" != "HEAD" ]]; then
        printf '%s' "$branch"
        return 0
    fi
    tag="$(git -C "${root}" describe --tags --exact-match 2>/dev/null || true)"
    if [[ -n "$tag" ]]; then
        printf '%s' "$tag"
        return 0
    fi
    # Detached but not on a tag: the commit itself is still an honest, immutable
    # answer, and unlike "HEAD" it cannot silently mean a different tree later.
    git -C "${root}" rev-parse HEAD 2>/dev/null || printf 'HEAD'
}

function require_checkout() {
    local root="$1"
    if [[ ! -d "$root" ]]; then
        cap_fail 4 "repo-root ${root} does not exist"
    fi
    if ! git -C "$root" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
        cap_fail 4 "repo-root ${root} is not a git checkout, so the ArgoCD target revision cannot be read from it -- pass --repo-root=<a MemQL checkout> (the install graph passes the directory install.cloneStack created)"
    fi
    if [[ ! -d "${root}/deploy/argocd/bootstrap" ]]; then
        cap_fail 4 "repo-root ${root} has no deploy/argocd/bootstrap -- it is a git checkout, but not of MemQL"
    fi
}

function main() {
    cap_handle_meta "$@"
    cap_parse_flags "$@"

    CLUSTER_NAME="$(cap_param cluster "${MEMQL_K3D_CLUSTER:-memql}")"
    NAMESPACE="$(cap_param namespace "${MEMQL_K3D_NAMESPACE:-memql}")"
    REPO_URL="$(cap_param repo-url "${MEMQL_K3D_REPO_URL:-https://github.com/znasllc-io/memql.git}")"
    K3D_SERVERS="$(cap_param servers "${MEMQL_K3D_SERVERS:-1}")"
    K3D_AGENTS="$(cap_param agents "${MEMQL_K3D_AGENTS:-0}")"
    # Booleans are "" or "1", read with cap_bool, because the functions test
    # them with -n: read with cap_flag, --switch=false stopped another stack.
    if cap_bool no-build-node; then SKIP_BUILD_NODE=1; else SKIP_BUILD_NODE=""; fi
    if cap_bool switch; then SWITCH=1; else SWITCH=""; fi
    ALLOW_BELOW_MINIMUM="$(cap_bool_str allow-below-minimum "${MEMQL_ALLOW_BELOW_MINIMUM:-false}")"
    BUILD_NODE_CPUS="$(cap_param build-node-cpus "")"
    BUILD_NODE_MEMORY="$(cap_param build-node-memory "")"
    ARGOCD_TIMEOUT="$(cap_param argocd-timeout "${MEMQL_K3D_ARGOCD_TIMEOUT:-300}")"
    WORKLOAD_TIMEOUT="$(cap_param workload-timeout "${MEMQL_K3D_WORKLOAD_TIMEOUT:-300}")"
    WORKLOAD_TIMEOUT="${WORKLOAD_TIMEOUT%s}"
    APP_NAME="$(cap_param app-name "${APP_NAME}")"
    OVERLAY_PATH="$(cap_param overlay-path "${OVERLAY_PATH}")"
    EXTRA_PORTS="$(cap_param extra-ports "${EXTRA_PORTS}")"
    APP_PROJECT="$(cap_param app-project "${APP_PROJECT}")"
    # Read beside --app-project, which refuses without it (memql#6209: this
    # line went missing in #3491 and the flag was silently inert since).
    PROJECT_MANIFEST="$(cap_param project-manifest "${PROJECT_MANIFEST}")"
    # The checkout this run reads deploy/ and its target revision FROM.
    #
    # Defaults to the derived root, so `make up` and every CI lane that calls
    # this script from a checkout with no params behave exactly as before.
    #
    # A packaged extension has no checkout of its own -- the staged tree it runs
    # from carries scripts/ and nothing else -- so the install graph passes the
    # directory `install.cloneStack` put on disk (memql#3491).
    REPO_ROOT="$(cap_param repo-root "${REPO_ROOT}")"
    # The domain is a VALUE, not the shape of the system, so it arrives as a
    # parameter and lands in a ConfigMap -- exactly where environment-parity.md
    # puts a value. The env tier is the FLAG'S DEFAULT, per the capability
    # contract: cap_param has no env tier of its own.
    DOMAIN="$(cap_param domain "$MEMQL_LOCAL_DOMAIN")"
    # No env tier and no default: an unset CAROOT means "let install.mkcert
    # resolve the machine's own", which is the answer for every run that is not
    # an install. The install graph passes the root its localCA step created
    # (memql#4069); see seed_secrets for what dropping it cost.
    MKCERT_CAROOT="$(cap_param caroot "")"
    IMAGE_REGISTRY="$(cap_param image-registry "")"
    IMAGE_TAG="$(cap_param image-tag "")"
    DB_IMAGE_TAG="$(cap_param db-image-tag "$DEFAULT_DB_IMAGE_TAG")"
    if [[ -n "$IMAGE_REGISTRY" && -z "$IMAGE_TAG" ]]; then
        cap_fail 2 "--image-registry needs --image-tag: an untagged override would follow a moving tag, which is the opposite of what pinning an install means"
    fi
    # REFUSED HERE rather than at apply time, because CNPG's rejection arrives
    # as an ArgoCD SyncError on a Cluster that is simply never created -- the
    # install then fails several steps later reporting only that the workloads
    # never became ready (memql#4063).
    #
    # The test is CNPG's OWN rule -- "Versions 13 or newer are supported" -- and
    # not a second copy of this repo's PG_MAJOR, which
    # TestLocalDatabaseImageTagStartsWithThePostgresMajor already owns. Checking
    # only for a LEADING DIGIT would be the seductive wrong answer: `0.19.0`
    # starts with one, parses as major 0, and is exactly the engine-release tag
    # that caused this. A leading `v` fails for the same reason `dev` does --
    # CNPG reads the major off the front and tolerates no prefix.
    if [[ ! "$DB_IMAGE_TAG" =~ ^([0-9]+) ]] || (( ${BASH_REMATCH[1]} < 13 )); then
        cap_fail 2 "invalid --db-image-tag '${DB_IMAGE_TAG}': the database operand tag MUST begin with a supported PostgreSQL major, 13 or newer (e.g. 16.15-timescaledb-2.29.1). CNPG parses the version off Cluster.spec.imageName and refuses what it cannot read -- an engine release like '0.19.0' parses as major 0, and a 'v' prefix does not parse at all. The database is then never created and every node fails readiness on a DNS lookup of memql-db-rw"
    fi
    require_checkout "$REPO_ROOT"
    # Derived from REPO_ROOT, so it is resolved AFTER the param, not before.
    TARGET_REVISION="${MEMQL_K3D_TARGET_REVISION:-$(resolve_target_revision "${REPO_ROOT}")}"
    TARGET_REVISION="$(cap_param revision "${TARGET_REVISION}")"
    local skip_secrets
    if cap_bool no-secrets; then skip_secrets=1; else skip_secrets=""; fi

    cap_require cluster "$CLUSTER_NAME"
    cap_require namespace "$NAMESPACE"

    # Downstream-stack guards: a non-default repo URL means a product
    # Application, whose revision cannot default to THIS checkout's branch
    # (the engine repo's branch is meaningless in the product repo), and a
    # non-default AppProject needs its manifest supplied.
    local default_repo_url="https://github.com/znasllc-io/memql.git"
    if [ "${REPO_URL}" != "${default_repo_url}" ] && [ -z "$(cap_flag revision)" ] && [ -z "${MEMQL_K3D_TARGET_REVISION:-}" ]; then
        cap_fail 2 "--repo-url targets a non-engine repo; pass --revision (the branch of THAT repo) explicitly"
    fi
    if [ "${APP_PROJECT}" != "memql" ] && [ -z "${PROJECT_MANIFEST}" ]; then
        cap_fail 2 "--app-project=${APP_PROJECT} requires --project-manifest (the engine's AppProject only allowlists the engine repo)"
    fi
    if [ -n "${PROJECT_MANIFEST}" ] && [ ! -f "${PROJECT_MANIFEST}" ]; then
        cap_fail 4 "project manifest not found at ${PROJECT_MANIFEST}"
    fi

    info "MemQL k3d bootstrap"
    info "Cluster:   ${CLUSTER_NAME}"
    info "Revision:  ${TARGET_REVISION}"
    info "Namespace: ${NAMESPACE}"

    check_prerequisites
    # Before anything exists, like the build-node size below: a machine below
    # the minimum is refused before `k3d cluster create`, not after.
    check_requirements
    # Before anything exists: a build-node size the host cannot honour is
    # refused here, not after the cluster is half made.
    resolve_build_node
    # Before the cluster is created or started: another running stack holds the
    # ports it would publish (memql#6207).
    refuse_another_running_stack
    create_cluster
    # Outside create_cluster: an existing installation needs the same repair.
    info "Reconciling local ingress for long-lived streams."
    ensure_local_traefik "$CLUSTER_NAME" || cap_fail 5 "could not configure local ingress for streaming requests"
    # Outside create_cluster for the same reason: an existing cluster needs
    # the pipeline build node too.
    ensure_build_node
    install_argocd

    if [[ -z "$skip_secrets" ]]; then
        refuse_domain_change
        seed_secrets
    else
        info "Skipping secret seeding (--no-secrets)."
    fi

    seed_repo_credential
    # BEFORE the mesh Application, because the overlay it registers declares
    # Cluster CRs that the CNPG operator has to exist to reconcile (memql#3846).
    # An overlay applied first does not fail -- the Cluster object is simply
    # rejected as an unknown kind, and the mesh then waits on a database that is
    # never created.
    install_operator_stack
    apply_argocd_app
    wait_for_workloads
    print_summary

    # `cluster` and `clusterCreated` were recorded by create_cluster.
    cap_result_set     revision       "$TARGET_REVISION"
    cap_result_set     namespace      "$NAMESPACE"
    cap_result_set_raw servers        "$K3D_SERVERS"
    cap_result_set_raw agents         "$K3D_AGENTS"
    cap_result_set     domain         "$DOMAIN"
    cap_result_set_raw argocdReady    "$ARGOCD_READY"
    cap_result_set_raw operatorStack  "$OPERATOR_STACK_READY"
    cap_result_set_raw workloadsReady "$WORKLOADS_READY"
    cap_result_set_raw secretsSeeded  "$SECRETS_SEEDED"
    # `reason` is the envelope's general "why a verify on this step will not
    # hold" field (memql#5029). Absent when there is nothing to say, so a
    # reader can tell "no reason recorded" from "the reason is empty".
    [[ -n "$WORKLOADS_REASON" ]] && cap_result_set reason "$WORKLOADS_REASON"
    cap_ok
}

# Run main only when EXECUTED, so the readiness logic can be sourced and
# exercised on its own -- the steps around it (cluster create, ArgoCD install,
# secret seeding) are far too heavy to drive from a test, which is how the wait
# came to be waiting for a Deployment the next line switches off (memql#3585).
# Executed directly this is identical to the bare `main "$@"` it replaces, and
# the same guard bringup.sh carries for the same reason.
if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
