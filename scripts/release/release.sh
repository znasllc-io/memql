#!/usr/bin/env bash
#
# scripts/release/release.sh
# ==========================
#
# Cut an IMMUTABLE MemQL release image for the Azure deployment
# foundation (znasllc-io/memql#493, epic #491).
#
# The engine is the whole platform: this repo builds EVERY node type
# (identity/bff/agent/planner/workbench/utcp/edge) as a
# product-agnostic image from its root Dockerfile. Product DSL is
# NOT compiled in -- it is delivered at RUNTIME: a product ships its
# DSL as a tiny data-only bundle image, an init-container copies the
# tree into a shared volume, and dsl.MountRuntimeDomainsFromEnv mounts
# each domain via RegisterTree(os.DirFS(...)) at MEMQL_DSL_PATH on boot
# (see component/memql/dslfs + docs/internal/design/platform-consolidation.md).
# So a plain engine image runs any product with zero product code, and
# there is no <product>-carrier repo compile-linking the DSL.
#
# This script cuts the immutable engine image. Its tag is the
# engine-version leg of a release's {engine version, bundle digest,
# client digest} triple, pinned in one deploy overlay:
#
#     memql:X.Y.Z   <-- the engine-version leg of the release triple
#
# This script produces that image. Given VERSION (semver, e.g.
# 2.4.0) and the current short git SHA it builds the bff node from the
# repo's root Dockerfile, an image tagged:
#
#     <REGISTRY/>memql:X.Y.Z         (the pinnable, immutable tag)
#
# and stamps the build with the exact source revision as an OCI
# label (org.opencontainers.image.revision=<sha>) so the image is
# traceable back to a commit. The X.Y.Z tag is treated as
# write-once: pushing over an existing tag is refused unless
# --allow-overwrite is given, which is what makes the tag a
# trustworthy engine-version pin for a release.
#
# ONE ENGINE DOCKERFILE. The build arguments and target come from
# scripts/lib/engine_build_args.sh, the node-type mapping `make dev` uses,
# so this cuts the image memql-package.yaml's bff step builds: the root
# Dockerfile's runtime target with BUILD_TAGS=bff. This script used to
# build docker/memql.Dockerfile, a second engine Dockerfile nothing else
# built. It passed no BUILD_TAGS, so its binary was the untagged default,
# and the file drifted until it could not build: from 2026-08-07 its
# `go mod download` ran before the nested modules' go.mod files were
# copied. It was retired rather than kept in step. Only the bff is cut
# here; the native release build cuts every node type. Pinned by
# release_stamp_test.go's TestBreakGlassReleaseIsThePipelinesBffImage.
#
# PUSHING IS BREAK-GLASS (memql#4116). CLAUDE.md's "Image builds" section
# is a HARD RULE: local Docker for dev, the MemQL build server for
# anything deployed to a cloud cluster. This script used to implement the
# forbidden path with nothing marking it as such -- `--push --acr=acrmemql`
# ran a real `docker push` to the shared registry, and neither the help
# text nor VERSIONING.md said that was the path the rule forbids. So the
# rule lived only in prose while the tool contradicted it silently.
#
# --push now requires --confirm=push-from-an-operator-machine, per the
# capability-script contract's convention that a destructive or
# policy-breaking action is an explicit phrase rather than a blocking
# prompt (docs/internal/design/capability-script-contract.md). Building
# locally is untouched: the default, and the normal use of this script,
# is still a local-only image.
#
# Per the repo + global Skills+Scripts convention (CLAUDE.md): pure
# function-based structure -- one function per responsibility, with
# main() at the bottom calling them in order. Supports --help and a
# --dry-run that prints the full plan and builds/pushes nothing.

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/engine_build_args.sh
source "${SCRIPT_DIR}/../lib/engine_build_args.sh"
# shellcheck source=../lib/bool_flag.sh
source "${SCRIPT_DIR}/../lib/bool_flag.sh"

#=============================================================================
# CONFIGURATION
#=============================================================================

# Shared Basic ACR from the locked epic architecture (#491). ACR
# names are global + alphanumeric-only (no dashes); the login server
# is <name>.azurecr.io. Empty REGISTRY builds a local-only image
# (memql:X.Y.Z with no registry prefix), which is the default so the
# target works before a subscription exists.
readonly DEFAULT_ACR_NAME="acrmemql"
# The exact phrase --push requires. Deliberately says what the operator is
# actually asserting, so it cannot be typed absent-mindedly (memql#4116).
readonly PUSH_CONFIRM_PHRASE="push-from-an-operator-machine"
readonly IMAGE_NAME="memql"
readonly DOCKERFILE="Dockerfile"
# The node type this script cuts; engine_build_args_for_node turns it into
# the build arguments and target.
readonly NODE_TYPE="bff"

#=============================================================================
# FUNCTIONS
#=============================================================================

function show_help() {
    cat <<EOF
Usage: scripts/release/release.sh [options]

Cut an immutable memql:X.Y.Z engine image (VERSION + short git SHA) --
the engine-version leg of a release's {engine, bundle, client} triple.

Options:
    --version=X.Y.Z     Semver to tag the image with. Default: the
                        semver prefix of the VERSION file (the part
                        before the first '-').
    --registry=HOST     Container registry login server to prefix +
                        push to (e.g. acrmemql.azurecr.io). Empty =
                        build a local-only image, no push.
    --acr=NAME          Shorthand: derive --registry from an ACR name
                        (NAME.azurecr.io). Default ACR: $DEFAULT_ACR_NAME
                        (only used if --registry/--acr is given).
    --push              BREAK-GLASS. Push the built tag to the registry.
                        Requires a registry AND
                        --confirm=push-from-an-operator-machine.
                        Deployable images are built by MemQL native pipelines
                        on the cloud build pool -- see below.
    --confirm=PHRASE    The confirmation --push requires. The only
                        accepted phrase is
                        push-from-an-operator-machine.
    --allow-overwrite   Permit pushing over an existing X.Y.Z tag.
                        Off by default: release tags are immutable.
    --dry-run           Print the full plan; build/push nothing.
    --help              Show this help.

    --push, --allow-overwrite and --dry-run also take a value,
    --flag=true|false (or 1|0, yes|no, on|off), which is how make release
    forwards PUSH=, ALLOW_OVERWRITE= and DRY_RUN=. Any other value is refused.

Push is break-glass, not the release path:
    Deployable images are built by the MemQL native build server
    (memql-package.yaml, a release run pinned to its source commit,
    with verified publication to ACR). That is what makes an image reproducible, natively
    linux/amd64, and provenanced. A push from an operator machine bypasses
    all three and is indistinguishable from one that did not -- which is
    why it needs the phrase rather than a flag.

Examples:
    # Local immutable image from the VERSION file's semver prefix
    # (the normal use: inspect what a release WOULD contain):
    scripts/release/release.sh

    # Plan a push without doing it:
    scripts/release/release.sh --version=2.4.0 --acr=$DEFAULT_ACR_NAME --push --dry-run

    # Break-glass push, when the build server cannot be used:
    scripts/release/release.sh --version=2.4.0 --acr=$DEFAULT_ACR_NAME \
        --push --confirm=push-from-an-operator-machine
EOF
}

function parse_arguments() {
    VERSION=""
    REGISTRY=""
    ACR_NAME=""
    PUSH=false
    CONFIRM=""
    ALLOW_OVERWRITE=false
    DRY_RUN=false

    # Each boolean takes a value as well as the bare form, read by bool_flag
    # (scripts/lib/bool_flag.sh, cap_bool's vocabulary): `make release`
    # forwards ALLOW_OVERWRITE=0 as --allow-overwrite="0", and a bare
    # --allow-overwrite there would have permitted the overwrite. A value
    # that is not a boolean exits 1, this script's bad-input code.
    while [[ $# -gt 0 ]]; do
        case "$1" in
            --version=*)         VERSION="${1#*=}" ;;
            --registry=*)        REGISTRY="${1#*=}" ;;
            --acr=*)             ACR_NAME="${1#*=}" ;;
            --push)              PUSH=true ;;
            --push=*)            PUSH="$(bool_flag --push "${1#*=}")" || exit 1 ;;
            --confirm=*)         CONFIRM="${1#*=}" ;;
            --allow-overwrite)   ALLOW_OVERWRITE=true ;;
            --allow-overwrite=*) ALLOW_OVERWRITE="$(bool_flag --allow-overwrite "${1#*=}")" || exit 1 ;;
            --dry-run)           DRY_RUN=true ;;
            --dry-run=*)         DRY_RUN="$(bool_flag --dry-run "${1#*=}")" || exit 1 ;;
            --help)              show_help; exit 0 ;;
            *)
                echo "ERROR: unknown option: $1" >&2
                show_help >&2
                exit 1
                ;;
        esac
        shift
    done
}

function resolve_repo_root() {
    # This script lives at scripts/release/; the repo root is two
    # directories up. Resolve it so the target works from anywhere.
    local here
    here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
    REPO_ROOT="$(cd "${here}/../.." && pwd)"
}

function resolve_version() {
    if [[ -z "$VERSION" ]]; then
        if [[ ! -f "${REPO_ROOT}/VERSION" ]]; then
            echo "ERROR: no --version given and no VERSION file found" >&2
            exit 1
        fi
        # The VERSION file is "X.Y.Z-<epoch>"; the release tag is the
        # clean semver prefix (everything before the first '-').
        VERSION="$(head -n1 "${REPO_ROOT}/VERSION" | cut -d- -f1)"
    fi

    # Validate strict semver X.Y.Z (the immutable image tag must be a
    # clean three-part version -- no pre-release/epoch suffix).
    if [[ ! "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        echo "ERROR: --version must be clean semver X.Y.Z (got: '$VERSION')" >&2
        echo "       The VERSION file carries an epoch suffix for dev builds;" >&2
        echo "       a release tag drops it. Pass --version=X.Y.Z explicitly." >&2
        exit 1
    fi
}

function resolve_sha() {
    # Short SHA stamps the image's revision label so an immutable
    # X.Y.Z tag is traceable back to an exact commit. A dirty tree is
    # flagged so we never cut a "clean" release from uncommitted work.
    # The full revision LINKED into the binary (memql#4486) comes from
    # engine_build_args_for_node, with the same dirty-tree flag, so a
    # "clean" release can never be cut from uncommitted work through
    # either surface.
    SHORT_SHA="$(git -C "${REPO_ROOT}" rev-parse --short HEAD 2>/dev/null || echo "unknown")"
    if [[ -n "$(git -C "${REPO_ROOT}" status --porcelain 2>/dev/null)" ]]; then
        SHORT_SHA="${SHORT_SHA}-dirty"
    fi
}

function resolve_build_args() {
    # Sets ENGINE_BUILD_ARGS (BUILD_TAGS and MEMQL_COMMIT) and
    # ENGINE_BUILD_TARGET from the one node-type mapping
    # (scripts/lib/engine_build_args.sh).
    engine_build_args_for_node "${NODE_TYPE}" "${REPO_ROOT}" || exit 1
}

function resolve_registry() {
    # --registry wins; else derive from --acr; else (neither given)
    # leave REGISTRY empty for a local-only build.
    if [[ -z "$REGISTRY" && -n "$ACR_NAME" ]]; then
        REGISTRY="${ACR_NAME}.azurecr.io"
    fi

    if [[ -n "$REGISTRY" ]]; then
        IMAGE_REF="${REGISTRY}/${IMAGE_NAME}:${VERSION}"
    else
        IMAGE_REF="${IMAGE_NAME}:${VERSION}"
    fi
}

function validate_push() {
    if [[ "$PUSH" != true ]]; then
        return 0
    fi

    if [[ -z "$REGISTRY" ]]; then
        echo "ERROR: --push requires a registry (--registry=HOST or --acr=NAME)" >&2
        exit 1
    fi

    # The gate is checked even under --dry-run: a plan that prints a push
    # this script would refuse is a plan for something that cannot happen,
    # and the point of --dry-run is to show what WOULD run.
    if [[ "$CONFIRM" != "$PUSH_CONFIRM_PHRASE" ]]; then
        cat >&2 <<ERR
ERROR: --push is a break-glass path and needs an explicit confirmation.

  Deployable images are built by the MemQL native build server, not on an
  operator machine (CLAUDE.md, "Image builds: LOCAL Docker for dev,
  BUILD SERVER for deploys"):

      memql-package.yaml
      Native release run, verified publication -> ACR ${DEFAULT_ACR_NAME}

  A locally-pushed image is not reproducible, carries no provenance, and
  is indistinguishable in the registry from one that does. If the build
  server genuinely cannot be used, say so deliberately:

      --confirm=${PUSH_CONFIRM_PHRASE}

  To build without pushing (the normal use), drop --push.
ERR
        exit 3
    fi
}

function check_prerequisites() {
    if ! command -v docker >/dev/null 2>&1; then
        echo "ERROR: docker is not installed" >&2
        exit 1
    fi
}

function print_plan() {
    echo "========================================="
    echo "MemQL release image"
    echo "========================================="
    echo "Version:    $VERSION"
    echo "Source SHA: $SHORT_SHA"
    echo "Image:      $IMAGE_REF"
    echo "Dockerfile: $DOCKERFILE"
    echo "Node:       $NODE_TYPE (target $ENGINE_BUILD_TARGET)"
    echo "Push:       $PUSH"
    echo "Overwrite:  $ALLOW_OVERWRITE"
    echo "Dry run:    $DRY_RUN"
    echo "========================================="
}

function ensure_tag_immutable() {
    # Only meaningful when pushing to a real registry. Refuse to clobber
    # an existing X.Y.Z tag unless explicitly allowed -- that is what
    # makes the tag a trustworthy engine-version pin for a release.
    if [[ "$PUSH" != true || -z "$REGISTRY" || "$ALLOW_OVERWRITE" == true ]]; then
        return 0
    fi
    if docker manifest inspect "$IMAGE_REF" >/dev/null 2>&1; then
        echo "ERROR: tag already exists in registry: $IMAGE_REF" >&2
        echo "       Release tags are immutable. Bump --version, or pass" >&2
        echo "       --allow-overwrite to deliberately re-cut this tag." >&2
        exit 1
    fi
}

function build_image() {
    local -a build_args=(
        docker build
        --platform "${BUILD_PLATFORM:-linux/amd64}"
        -f "${REPO_ROOT}/${DOCKERFILE}"
        --target "${ENGINE_BUILD_TARGET}"
        -t "$IMAGE_REF"
        # BUILD_TAGS, and the REVISION (memql#4486): the tag says which
        # release this is, the commit says which source is executing, and a
        # tag's image pins are written before that tag's own images exist --
        # so the two legitimately differ and only the commit can point an
        # incident at the right diff. The helper passes the FULL revision:
        # ShortCommit() abbreviates for display, and a stamp that arrives
        # pre-abbreviated cannot be un-abbreviated.
        "${ENGINE_BUILD_ARGS[@]}"
        # The release goes into the BINARY as well as onto the image
        # (memql#3998), so the node can state it on ServerHello.engine_version
        # rather than reporting a build stamp derived from a stale file. Same
        # value as the tag and the version label -- one release, stated once.
        # The shared helper leaves it out because no other caller cuts one.
        --build-arg "MEMQL_RELEASE=${VERSION}"
        --label "org.opencontainers.image.version=${VERSION}"
        --label "org.opencontainers.image.revision=${SHORT_SHA}"
        "${REPO_ROOT}"
    )

    if [[ "$DRY_RUN" == true ]]; then
        echo "[plan] ${build_args[*]}"
        return 0
    fi
    "${build_args[@]}"
}

function push_image() {
    if [[ "$PUSH" != true ]]; then
        return 0
    fi
    if [[ "$DRY_RUN" == true ]]; then
        echo "[plan] docker push ${IMAGE_REF}"
        return 0
    fi
    docker push "$IMAGE_REF"
}

function print_result() {
    echo ""
    if [[ "$DRY_RUN" == true ]]; then
        echo "DRY RUN complete -- built/pushed nothing. Planned image: $IMAGE_REF"
    else
        echo "Release image ready: $IMAGE_REF (revision ${SHORT_SHA})"
        if [[ "$PUSH" == true ]]; then
            echo "Pushed. This is the engine-version leg of the {engine, bundle, client} triple, pinned as memql:${VERSION} in the deploy overlay."
        else
            echo "Local only. Re-run with --push (and a registry) to publish."
        fi
    fi
}

function main() {
    parse_arguments "$@"
    resolve_repo_root
    resolve_version
    resolve_sha
    resolve_registry
    resolve_build_args
    validate_push
    check_prerequisites
    print_plan
    ensure_tag_immutable
    build_image
    push_image
    print_result
}

#=============================================================================
# ENTRY POINT
#=============================================================================

main "$@"
