#!/usr/bin/env bash
#
# scripts/k3d/recovery-bundle-drill.sh
# ====================================
#
# Capability: k3d.recoveryBundleDrill -- the restore test for a recovery bundle
# (design record docs/superpowers/specs/2026-11-25-recovery-bundle-design.md,
# decision 10): take a directory `memql recovery-bundle open` wrote, apply every
# Secret and object in it to a THROWAWAY k3d cluster that has only the
# operators' CustomResourceDefinitions, run `memql recovery-bundle check
# --strict` there as a Job, and delete the cluster.
#
# WHY CRDS ONLY. The point is to prove the files apply and the Secrets come
# back byte for byte, not to run anything: with no operator installed nothing
# acts on what is applied. CloudNativePG does not start a recovery from the
# recovery Cluster, Argo CD syncs nothing, External Secrets fetches nothing and
# cert-manager issues nothing. Restoring the data stays the database restore
# drill's job (docs/internal/ops/dr-runbook.md).
#
# WHY ITS OWN CLUSTER AND ITS OWN KUBECONFIG. The tree holds every Secret of an
# installation in the clear. It goes into a cluster made for this run, which is
# deleted afterwards (unless --keep), and that cluster's kubeconfig lives in a
# temporary file this run deletes: the person's own kubeconfig and current
# context are never changed, so a kubectl in another terminal keeps pointing
# where it pointed. A cluster of the requested name that already exists is
# refused (exit 3), never reused or deleted, and the local development
# cluster's name is refused outright.
#
# IT NEVER PRINTS A FILE OF THE TREE. The files reach the cluster through
# `kubectl apply` and the manifest through `kubectl create configmap`; the
# manifest's namespace names are read with jq. What is printed is the check's
# own answer, which names Secrets and keys and says how they compare, never a
# value. A kubectl apply that fails prints the API server's refusal, which for a
# Secret names the Secret and the key, not the value.
#
# NETWORK. The CRDs are rendered from the same pinned upstream installs the
# cluster bootstrap applies (kubectl kustomize fetches them), before the cluster
# is created, so a fetch that fails costs nothing.
#
# Capability-script contract: docs/internal/design/capability-script-contract.md
# Exit codes: 0 the check passed | 2 bad param | 3 refused | 4 prerequisite
# missing | 5 operation failed | 6 the tree applied and check --strict did not
# pass (the result names what failed)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=../lib/capability.sh
source "${SCRIPT_DIR}/../lib/capability.sh"

#=============================================================================
# CAPABILITY SPEC
#=============================================================================

cap_init "k3d.recoveryBundleDrill" \
    "Apply an opened recovery bundle to a throwaway CRD-only k3d cluster and run check --strict there."

cap_spec_param_required "dir" "the directory recovery-bundle open wrote (RESTORE.md, manifest.json, secrets/, objects/)"
cap_spec_param "image"   "an engine image in local Docker that has recovery-bundle check (default memql-bff:local)"
cap_spec_param "cluster" "the throwaway k3d cluster's name (default memql-recovery-drill); refused when it exists"
cap_spec_param "keep"    "keep the cluster afterwards, to look at it (flag)"
cap_spec_param "timeout" "seconds to wait for the check Job (default 300)"

#=============================================================================
# CONFIGURATION
#=============================================================================

# The upstream installs whose CRDs the drill applies: the same pins the
# cluster bootstrap and the operator installer use, so the schemas the files
# are validated against are the ones the installation runs.
readonly CRD_SOURCES=(
    deploy/cnpg/install
    deploy/external-secrets/crds
    deploy/cert-manager/install
    deploy/argocd/bootstrap
)
readonly DRILL_NAMESPACE="recovery-drill"
readonly CHECK_NAME="recovery-drill-check"
# The local development cluster (scripts/k3d/up.sh's default), never a drill's.
readonly DEV_CLUSTER="memql"
# A ConfigMap holds at most 1 MiB; the manifest goes in one.
readonly CONFIGMAP_LIMIT=1000000

DIR=""
IMAGE=""
CLUSTER=""
KEEP=""
TIMEOUT=""
WORK=""
CREATED=""
NAMESPACES=()
KUBECTL=()

#=============================================================================
# FUNCTIONS
#=============================================================================

# _drill_on_exit deletes what this run made: its cluster (unless --keep), and
# its temporary directory, which holds the cluster's kubeconfig. It composes
# with the capability library's result guarantee as the contract says: the
# status first, errexit off, the status restored, then _cap_on_exit.
function _drill_on_exit() {
    local rc=$?
    set +e
    if [[ -n "$CREATED" && -z "$KEEP" ]]; then
        cap_info "deleting the drill cluster ${CLUSTER}"
        k3d cluster delete "$CLUSTER" >&2 || cap_warn "could not delete cluster ${CLUSTER}: run k3d cluster delete ${CLUSTER}"
    fi
    if [[ -n "$WORK" ]]; then
        rm -rf "$WORK"
    fi
    (exit "$rc")
    _cap_on_exit
}
trap _drill_on_exit EXIT

function read_params() {
    DIR="$(cap_param dir "")"
    IMAGE="$(cap_param image "memql-bff:local")"
    CLUSTER="$(cap_param cluster "memql-recovery-drill")"
    TIMEOUT="$(cap_param timeout "300")"
    if cap_bool keep; then KEEP=1; else KEEP=""; fi

    cap_require dir "$DIR"
    [[ -d "$DIR" ]] || cap_fail 2 "dir is not a directory"
    [[ -f "$DIR/manifest.json" && -d "$DIR/secrets" ]] \
        || cap_fail 2 "dir is not a directory recovery-bundle open wrote: it has no manifest.json or secrets/"
    DIR="$(cd "$DIR" && pwd)"
    # k3d cluster names are DNS labels, and the node containers take the name.
    [[ "$CLUSTER" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ && ${#CLUSTER} -le 32 ]] \
        || cap_fail 2 "cluster must be a lower-case name of at most 32 letters, digits and hyphens"
    [[ "$CLUSTER" != "$DEV_CLUSTER" ]] \
        || cap_fail 2 "cluster ${DEV_CLUSTER} is the local development cluster's name; the drill makes a throwaway cluster of its own"
    [[ "$TIMEOUT" =~ ^[1-9][0-9]*$ ]] || cap_fail 2 "timeout must be a whole number of seconds"
    [[ -n "$IMAGE" && "$IMAGE" != -* ]] || cap_fail 2 "image must name an image"
    return 0
}

function check_prerequisites() {
    local tool
    for tool in k3d kubectl docker jq; do
        command -v "$tool" >/dev/null 2>&1 || cap_fail 4 "${tool} is not installed"
    done
    docker image inspect "$IMAGE" >/dev/null 2>&1 \
        || cap_fail 4 "image ${IMAGE} is not in local Docker: build it (make dev), or name an engine image that has recovery-bundle check with --image"
}

# read_namespaces is every namespace the manifest's Secrets and objects name.
function read_namespaces() {
    local ns list
    list="$(jq -r '[(.secrets // [])[].namespace, (.objects // [])[].namespace] | map(select(. != null and . != "")) | unique | .[]' "$DIR/manifest.json" 2>/dev/null)" \
        || cap_fail 2 "manifest.json in dir is not the manifest recovery-bundle open writes"
    while IFS= read -r ns; do
        [[ -n "$ns" ]] || continue
        [[ "$ns" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ && ${#ns} -le 63 ]] \
            || cap_fail 2 "manifest.json names a namespace that is not a namespace name"
        NAMESPACES+=("$ns")
    done <<<"$list"
    (( ${#NAMESPACES[@]} > 0 )) || cap_fail 2 "manifest.json names no namespace: there is nothing to restore"
    cap_info "the bundle's namespaces: ${NAMESPACES[*]}"
}

function refuse_an_existing_cluster() {
    local clusters
    clusters="$(k3d cluster list -o json 2>/dev/null)" || cap_fail 4 "k3d cannot list clusters: is Docker running?"
    if jq -e --arg n "$CLUSTER" 'any(.[]; .name == $n)' <<<"$clusters" >/dev/null; then
        cap_fail 3 "a k3d cluster named ${CLUSTER} already exists: the drill makes its own and deletes it, so it will not use or delete one it did not make; delete it (k3d cluster delete ${CLUSTER}) or name another with --cluster"
    fi
}

# render_crds keeps the CustomResourceDefinitions of each install and nothing
# else. kustomize's output puts every document's own kind at column 0 after a
# `---` line, and no nested field starts at column 0, so a document is a CRD
# exactly when it holds the line `kind: CustomResourceDefinition`.
function render_crds() {
    local src rendered count total=0
    : >"$WORK/crds.yaml"
    for src in "${CRD_SOURCES[@]}"; do
        rendered="$WORK/rendered.yaml"
        cap_info "rendering the CRDs of ${src}"
        kubectl kustomize "${REPO_ROOT}/${src}" >"$rendered" 2>"$WORK/render.err" \
            || cap_fail 4 "${src} does not render (kubectl kustomize fetches its pinned upstream install, so this needs network): $(head -c 300 "$WORK/render.err")"
        awk '
            /^---$/ { if (keep) printf "---\n%s", doc; doc = ""; keep = 0; next }
            { doc = doc $0 "\n"; if ($0 == "kind: CustomResourceDefinition") keep = 1 }
            END { if (keep) printf "---\n%s", doc }
        ' "$rendered" >>"$WORK/crds.yaml"
        count="$(grep -c '^kind: CustomResourceDefinition$' "$rendered" || true)"
        (( count > 0 )) || cap_fail 5 "${src} rendered no CustomResourceDefinition"
        total=$(( total + count ))
    done
    cap_result_set_raw crds "$total"
    cap_info "${total} CRDs to install, and no operator"
}

function create_cluster() {
    cap_step "creating the throwaway cluster ${CLUSTER}"
    k3d cluster create "$CLUSTER" --servers 1 --agents 0 --no-lb \
        --k3s-arg "--disable=traefik@server:0" \
        --kubeconfig-update-default=false --kubeconfig-switch-context=false \
        --wait --timeout 300s >&2 \
        || cap_fail 5 "k3d could not create cluster ${CLUSTER}"
    CREATED=1
    cap_changed
    k3d kubeconfig get "$CLUSTER" >"$WORK/kubeconfig" 2>/dev/null \
        || cap_fail 5 "k3d gave no kubeconfig for cluster ${CLUSTER}"
    chmod 600 "$WORK/kubeconfig"
    KUBECTL=(kubectl --kubeconfig "$WORK/kubeconfig")
}

function install_crds() {
    cap_step "installing the CRDs"
    "${KUBECTL[@]}" apply --server-side -f "$WORK/crds.yaml" >/dev/null \
        || cap_fail 5 "the CRDs did not apply"
    "${KUBECTL[@]}" wait --for=condition=Established crd --all --timeout=120s >/dev/null \
        || cap_fail 5 "the CRDs were not established within 120 s"
}

# apply_tree applies the restore tree: the namespaces first, then every
# Secret of every class, every object open marked apply-ready, and the
# database directory, each recursively (one directory level per part of a
# file name). Server-side, so nothing keeps a last-applied copy of a Secret's
# data in an annotation, and forcing conflicts: the only other field manager
# in this cluster is this run's own `create namespace`.
function apply_tree() {
    local ns sub
    for ns in "${NAMESPACES[@]}"; do
        "${KUBECTL[@]}" get namespace "$ns" >/dev/null 2>&1 \
            || "${KUBECTL[@]}" create namespace "$ns" >/dev/null \
            || cap_fail 5 "namespace ${ns} could not be created"
    done
    for sub in secrets objects database; do
        [[ -d "$DIR/$sub" ]] || { cap_info "the tree has no ${sub}/"; continue; }
        cap_step "applying ${sub}/"
        "${KUBECTL[@]}" apply --server-side --force-conflicts -R -f "$DIR/$sub" >/dev/null \
            || cap_fail 5 "${sub}/ did not apply: the API server's refusal is above"
    done
}

# run_check runs check --strict as a Job in the drill cluster, under a
# ServiceAccount that may get and list Secrets in the bundle's namespaces and
# nothing else, with the manifest open wrote mounted from a ConfigMap.
function run_check() {
    local size
    size="$(wc -c <"$DIR/manifest.json" | tr -d ' ')"
    (( size <= CONFIGMAP_LIMIT )) \
        || cap_fail 5 "manifest.json is ${size} bytes, over the ${CONFIGMAP_LIMIT} a ConfigMap holds"
    cap_step "importing ${IMAGE} into ${CLUSTER}"
    k3d image import "$IMAGE" -c "$CLUSTER" >&2 || cap_fail 5 "k3d could not import ${IMAGE}"

    "${KUBECTL[@]}" create namespace "$DRILL_NAMESPACE" >/dev/null || cap_fail 5 "namespace ${DRILL_NAMESPACE} could not be created"
    "${KUBECTL[@]}" -n "$DRILL_NAMESPACE" create configmap recovery-drill-manifest \
        --from-file=manifest.json="$DIR/manifest.json" >/dev/null \
        || cap_fail 5 "the manifest ConfigMap could not be created"
    check_manifests | "${KUBECTL[@]}" apply -f - >/dev/null || cap_fail 5 "the check Job could not be created"

    cap_step "waiting for check --strict (at most ${TIMEOUT} s)"
    local waited=0 state=""
    while (( waited < TIMEOUT )); do
        state="$("${KUBECTL[@]}" -n "$DRILL_NAMESPACE" get job "$CHECK_NAME" -o jsonpath='{.status.succeeded}/{.status.failed}' 2>/dev/null || true)"
        [[ "$state" == 1/* || "$state" == */1 ]] && break
        sleep 2
        waited=$(( waited + 2 ))
    done
    [[ "$state" == 1/* || "$state" == */1 ]] || cap_fail 5 "the check Job did not finish within ${TIMEOUT} s"

    # Only check's own JSON line is read. kubectl logs interleaves a
    # container's stdout and stderr in no fixed order (a stderr line written
    # before the JSON line can come after it), so the line is found by its
    # shape, not its place: the last line that is a JSON object with pass and
    # failures. check's stderr lines name Secrets and states, never a value,
    # and are not printed here either.
    local last
    last="$("${KUBECTL[@]}" -n "$DRILL_NAMESPACE" logs "job/${CHECK_NAME}" 2>/dev/null \
        | { grep '^{' || true; } | jq -c 'select(type == "object" and has("pass") and has("failures"))' 2>/dev/null | tail -n 1)"
    [[ -n "$last" ]] \
        || cap_fail 5 "the check Job printed no check result: is ${IMAGE} an engine image with recovery-bundle check?"
    local pass failures failing
    pass="$(jq -r '.pass' <<<"$last")"
    failures="$(jq -r '.failures' <<<"$last")"
    failing="$(jq -c '[(.results // [])[] | select(.fails == true) | {namespace, secret, key, class, state}]' <<<"$last")"
    cap_result_set_raw pass "$pass"
    cap_result_set_raw failures "$failures"
    cap_result_set_raw failing "$failing"
    if jq -e '.error' <<<"$last" >/dev/null 2>&1; then
        cap_fail 5 "check could not compare: $(jq -r '.error' <<<"$last")"
    fi
    if [[ "$pass" != "true" ]]; then
        cap_fail 6 "check --strict did not pass: ${failures} result(s) fail (the result names them)"
    fi
    cap_info "check --strict passed: every captured Secret and key came back with the value it was sealed with"
}

# check_manifests writes the check Job and its grants: a Role and RoleBinding
# in each of the bundle's namespaces (get and list on secrets), and the Job.
function check_manifests() {
    cat <<EOF
apiVersion: v1
kind: ServiceAccount
metadata:
  name: ${CHECK_NAME}
  namespace: ${DRILL_NAMESPACE}
EOF
    local ns
    for ns in "${NAMESPACES[@]}"; do
        cat <<EOF
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: ${CHECK_NAME}
  namespace: ${ns}
rules:
  - apiGroups: [""]
    resources: [secrets]
    verbs: [get, list]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: ${CHECK_NAME}
  namespace: ${ns}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: ${CHECK_NAME}
subjects:
  - kind: ServiceAccount
    name: ${CHECK_NAME}
    namespace: ${DRILL_NAMESPACE}
EOF
    done
    cat <<EOF
---
apiVersion: batch/v1
kind: Job
metadata:
  name: ${CHECK_NAME}
  namespace: ${DRILL_NAMESPACE}
spec:
  backoffLimit: 0
  activeDeadlineSeconds: ${TIMEOUT}
  template:
    spec:
      serviceAccountName: ${CHECK_NAME}
      restartPolicy: Never
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
      containers:
        - name: check
          image: ${IMAGE}
          imagePullPolicy: Never
          command: ["/app/memql", "recovery-bundle", "check", "--manifest=/manifest/manifest.json", "--strict"]
          volumeMounts:
            - { name: manifest, mountPath: /manifest, readOnly: true }
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: { drop: [ALL] }
      volumes:
        - name: manifest
          configMap: { name: recovery-drill-manifest }
EOF
}

function main() {
    cap_handle_meta "$@"
    cap_parse_flags "$@"
    read_params
    cap_result_set cluster "$CLUSTER"
    if [[ -n "$KEEP" ]]; then cap_result_set_raw kept true; else cap_result_set_raw kept false; fi
    check_prerequisites
    read_namespaces
    refuse_an_existing_cluster
    WORK="$(mktemp -d "${TMPDIR:-/tmp}/recovery-drill.XXXXXX")"
    chmod 700 "$WORK"
    render_crds
    create_cluster
    install_crds
    apply_tree
    if [[ -n "$KEEP" ]]; then
        cap_info "the cluster stays (--keep): k3d kubeconfig get ${CLUSTER} prints its kubeconfig, and k3d cluster delete ${CLUSTER} removes it and the Secrets in it"
    fi
    run_check
    cap_ok
}

#=============================================================================
# ENTRY POINT
#=============================================================================

main "$@"
