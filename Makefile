# MemQL Makefile
# Source of truth for all build, test, run, and development commands.
#
# Usage:
#   make                   Build all binaries
#   make help              Show all available targets
#   make up                Start the cloud-parity dev cluster (k3d + ArgoCD)
#   make test              Run all tests

# ---------------------------------------------------------------------------
# Configuration
# ---------------------------------------------------------------------------

GO          := go
# GOFLAGS is REASSIGNED here, not appended to, and that is load-bearing beyond
# verbosity: GNU make re-exports a variable it reassigns, so every recipe runs
# with exactly this value regardless of what the caller exported. That is what
# keeps `make arch-model` -- and therefore the reproducibility gate -- immune to
# a stray `GOFLAGS=-tags=...` in the environment, which changes the extracted
# model (a tagged build resolves a different package set).
# Do not add `export` or change this to `+=` without re-checking that gate.
GOFLAGS     := -v
CGO_ENABLED := 0
BIN_DIR     := bin
VERSION     := $(shell cat VERSION 2>/dev/null || echo "dev")

# The module path, and the all-packages selector spelled in terms of it.
#
# ALL_PKGS is `$(MODULE)/...` rather than `./...` (memql#3165). The two select
# the same 183 packages today -- one module, no go.work -- and diverge the
# moment a second `go.mod` lands anywhere beneath the root: `./...` then means
# "the module rooted at the working directory", so every package that moved
# into the new module silently drops out of `make test`, `make vet` and
# `make fmt` with no diagnostic and exit 0. Naming the module keeps the
# selector honest, and makes a per-module lane an edit here rather than a
# scope loss nobody notices.
MODULE      := github.com/znasllc-io/memql
ALL_PKGS    := $(MODULE)/...

# ---------------------------------------------------------------------------
# Build targets
# ---------------------------------------------------------------------------

##@ Build
##> Deployable images are built on the MemQL native build server, not here (see CLAUDE.md).
.PHONY: all build build-all bff agent planner workbench utcp edge identity identity-templ identity-tailwind identity-assets identity-build healthcheck

## Build all binaries (standalone + healthcheck)
all: build healthcheck

## Build the standalone MemQL server (all components)
build: identity-tailwind arch-model
	$(GO) build $(GOFLAGS) -o $(BIN_DIR)/memql .

## Build all binaries including node-type variants
build-all: build bff agent planner identity healthcheck

## Build BFF node binary
bff: identity-tailwind
	$(GO) build $(GOFLAGS) -tags bff -o $(BIN_DIR)/memql-bff .

## Build agent node binary
agent: identity-tailwind
	$(GO) build $(GOFLAGS) -tags agent -o $(BIN_DIR)/memql-agent .

## Build planner node binary
planner: identity-tailwind
	$(GO) build $(GOFLAGS) -tags planner -o $(BIN_DIR)/memql-planner .

## Build workbench node binary
workbench: identity-tailwind
	$(GO) build $(GOFLAGS) -tags workbench -o $(BIN_DIR)/memql-workbench .

## Build utcp node binary (Universal Tool Calling Protocol server, epic memql#1529)
utcp: identity-tailwind
	$(GO) build $(GOFLAGS) -tags utcp -o $(BIN_DIR)/memql-utcp .

## Build edge node binary (serves hosted sites, the OS shell among them)
edge: identity-tailwind
	$(GO) build $(GOFLAGS) -tags edge -o $(BIN_DIR)/memql-edge .

##@ VS Code / LSP
##> `make vscode-install` builds+installs the extension for THIS host; then reload the editor window.
.PHONY: memql-lsp vscode-grammar vscode-package vscode-install
## Build the memql-lsp binary (offline VS Code language server)
memql-lsp:
	$(GO) build $(GOFLAGS) -o $(BIN_DIR)/memql-lsp ./cmd/memql-lsp

## Regenerate the VS Code TextMate grammar and language configuration from dslspec (run on GrammarVersion bump)
vscode-grammar: memql-lsp
	$(BIN_DIR)/memql-lsp gen-grammar editors/vscode/syntaxes/memql.tmLanguage.json
	$(BIN_DIR)/memql-lsp gen-language-config editors/vscode/language-configuration.json

## Package the VS Code extension into a .vsix (bundles the host-platform binary by default)
vscode-package:
	bash scripts/vscode/package.sh

## Build the extension AND (re)install it into local VS Code, then reload to pick
## up server changes. The refresh-my-editor loop after a local LSP/extension edit.
## Override the target editor with EDITOR_CMD (e.g. make vscode-install EDITOR_CMD=cursor).
vscode-install:
	bash scripts/vscode/install.sh $(if $(EDITOR_CMD),--editor-cmd=$(EDITOR_CMD),)

##@ Identity (auth web app)
## Generate Go from .templ files for the identity web app.
## Uses `go run` so contributors don't need templ on their PATH.
identity-templ:
	$(GO) run github.com/a-h/templ/cmd/templ generate -path component/identity/web/templ

## Compile Tailwind input -> static/app.css for the identity web app.
## The script auto-downloads the standalone Tailwind CLI for the host
## platform on first run (cached under bin/tools/, and downloaded again when
## that copy is not the pinned version) and, on macOS, re-signs it ad hoc
## when its code signature does not verify.
identity-tailwind:
	bash scripts/identity/build-css.sh

## Build identity node binary (in-house auth provider). Always runs
## templ generate AND tailwind compile first so the binary picks up
## the latest .templ + class changes without the contributor having
## to remember.
identity: identity-templ identity-tailwind
	$(GO) build $(GOFLAGS) -tags identity -o $(BIN_DIR)/memql-identity .

## Generate web-app assets for the identity binary (Phase 3)
identity-assets:
	bash scripts/identity/build-assets.sh

## Build the identity binary with web-app assets ready
identity-build: identity-assets identity

## Build the health check binary (for Docker distroless containers)
healthcheck:
	$(GO) build $(GOFLAGS) -o $(BIN_DIR)/healthcheck ./cmd/healthcheck

##@ Tokens & keys

## Mint a class="node" JWT for the given cluster node. Seeds
## MEMQL_NODE_TOKEN for a cluster-node binary (without it the receiving
## NodeService interceptor rejects with `authorization header missing`
## and inter-node peer calls fail silently). memql#338.
##
## Execs the identity binary inside the identity pod of the running k3d
## cluster. Override NODE / TYPE / TTL / OUT / NAMESPACE as needed.
node-token:
	@kubectl exec -n "$${NAMESPACE:-memql}" deploy/identity -- /app/memql node-token mint \
		--node-id="$${NODE:-bff-local}" \
		--node-type="$${TYPE:-bff}" \
		$${TTL:+--ttl=$$TTL} \
		$${OUT:+--out=$$OUT}

.PHONY: identity-signing-key

## Generate a fresh base64 Ed25519 signing seed for IDENTITY_SIGNING_KEY_B64
## (znasllc-io/memql#550). Put the printed value on memql-secrets -- the Key
## Vault entry ESO reads in the cloud (memql#3960), or `make secrets` locally --
## so every identity replica derives the same key + JWKS (enables identity
## HA / multi-replica without an RWO key PVC). Rotate by re-generating,
## writing the new value, and rolling the deployment.
##   make identity-signing-key
identity-signing-key:
	@head -c 32 /dev/urandom | base64

# ---------------------------------------------------------------------------
# Run targets
# ---------------------------------------------------------------------------

##@ Cluster tests & DB
.PHONY: cluster-e2e db

## Cross-replica delivery gate (memql#1261): boot the 2-replica k3d +
## ArgoCD cluster (deploy/k8s/overlays/local, scaled to 2 via scale.sh)
## and run test/clustere2e. Green once the Phase-1 durable backbone
## lands. Pass a known user JWT via MEMQL_E2E_TOKEN, or let the harness
## seed one via the identity OAuth flow. See scripts/test/cluster-e2e.sh
## (header) -- the k3d gate is correct-by-construction but unvalidated in
## CI (#2088); it needs the owner secret + a real run.
cluster-e2e:
	bash scripts/test/cluster-e2e.sh

## Connect to the development database (after `make up`, via a port-forward
## to the CloudNativePG primary on :5432):
##   kubectl port-forward -n memql svc/memql-db-rw 5432:5432 &
## `-rw` follows the current primary across a failover, which is why the
## forward targets it rather than a pod.
db:
	psql postgres://memql:memql_dev@localhost:5432/memql

# ---------------------------------------------------------------------------
# k3d / ArgoCD local cluster (Argo-parity, E0 -- #2061)
# ---------------------------------------------------------------------------
# Pure-Argo inner loop: images built locally, imported into k3d, ArgoCD
# reconciles the local overlay. No direct-apply bypass ever.
#
# Prerequisites: docker, k3d, kubectl (brew install k3d kubectl)
#
# Quick start:
#   make up          # fresh bring-up: cluster + ArgoCD + secrets + images, wait healthy,
#                    # then the local calls media server (MEDIA=0 skips it)
#   make up-refresh  # clean slate: nuke + repave (fresh DB), then the same bring-up
#   make down        # tear down cluster, stopping the local calls media server first
#   make secrets     # (re-)seed k8s Secrets in a running cluster
#   make media-up    # start the local calls media server beside the cluster
#   make media-down  # stop it and remove its rendered configuration
#
# Optional env overrides:
#   MEMQL_K3D_CLUSTER          cluster name (default: memql)
#   MEMQL_K3D_TARGET_REVISION  ArgoCD git revision (default: current branch)
#   MEMQL_K3D_SERVERS          k3d server count (default: 1)
#   MEMQL_K3D_AGENTS           k3d agent count (default: 0)

##@ Local cluster (k3d + ArgoCD -- the blessed local topology, #2061)
##> This IS the deploy path (same manifests as the cloud) -- there is no imperative alternative.
.PHONY: up up-refresh down secrets dev status federation-keys scale media-up media-down recovery-bundle-drill

## Fresh k3d bring-up: cluster + ArgoCD + secrets + images, wait healthy (SERVERS=2 AGENTS=1 for multi-node)
## install ArgoCD (pinned v2.13.3, same as the cloud), apply the memql-local
## Application, seed k8s Secrets, build + import the engine images, and wait
## for the mesh to become Available. Idempotent -- safe on an existing cluster.
##
## This is the GitOps path: the local engine "deploy" IS the ArgoCD sync of the
## local overlay -- the same path as the cloud, and since memql#4550 the only
## one. `make up` stays a cluster-bootstrap launcher, not a deploy.
## Downstream product stacks reuse this target with their own overrides
## (see docs/public/operate/downstream-stacks.md). In the common case a
## product runs on the product-agnostic engine images and DELIVERS ITS
## DSL AT RUNTIME: a data-only bundle image mounted via the
## deploy/k8s/components/dsl-bundle init-container at MEMQL_DSL_PATH, with
## APP_NAME + OVERLAY_PATH + REPO_URL registering the product's own ArgoCD
## Application. The CARRIER_REPO + CARRIER_NODES [+ CARRIER_CONTEXT] hook
## (build a subset of node images from a product carrier repo's Dockerfile)
## is the LEGACY compile-time path, retiring with the platform consolidation
## (#2472) -- prefer the runtime bundle for new stacks.
##   make up                       # current branch as targetRevision
##   make up REVISION=main         # pin to main
##   make up SERVERS=2 AGENTS=1   # multi-node (see E0.5 / #2067)
##   make up BUILD_NODE_CPUS=16 BUILD_NODE_MEMORY=40g   # size the pipeline build node (default: two thirds of the Docker host)
##   make up ALLOW_BELOW_MINIMUM=1   # create the cluster on a machine below the minimum requirements (warns)
##   make up MEDIA=0                 # skip the last step, starting the local calls media server (make media-up)
up:
	@bash scripts/k3d/bringup.sh \
		$${CLUSTER:+--cluster=$${CLUSTER}} \
		$${NAMESPACE:+--namespace=$${NAMESPACE}} \
		$${REVISION:+--revision=$${REVISION}} \
		$${SERVERS:+--servers=$${SERVERS}} \
		$${AGENTS:+--agents=$${AGENTS}} \
		$${NO_BUILD_NODE:+--no-build-node="$${NO_BUILD_NODE}"} \
		$${BUILD_NODE_CPUS:+--build-node-cpus=$${BUILD_NODE_CPUS}} \
		$${BUILD_NODE_MEMORY:+--build-node-memory=$${BUILD_NODE_MEMORY}} \
		$${ALLOW_BELOW_MINIMUM:+--allow-below-minimum="$${ALLOW_BELOW_MINIMUM}"} \
		$${REPO_URL:+--repo-url="$${REPO_URL}"} \
		$${APP_NAME:+--app-name="$${APP_NAME}"} \
		$${OVERLAY_PATH:+--overlay-path="$${OVERLAY_PATH}"} \
		$${DOMAIN:+--domain="$${DOMAIN}"} \
		$${EXTRA_PORTS:+--extra-ports="$${EXTRA_PORTS}"} \
		$${APP_PROJECT:+--app-project="$${APP_PROJECT}"} \
		$${PROJECT_MANIFEST:+--project-manifest="$${PROJECT_MANIFEST}"} \
		$${CARRIER_REPO:+--carrier-repo="$${CARRIER_REPO}"} \
		$${CARRIER_NODES:+--carrier-nodes="$${CARRIER_NODES}"} \
		$${CARRIER_CONTEXT:+--carrier-context="$${CARRIER_CONTEXT}"} \
		$${NO_SECRETS:+--no-secrets="$${NO_SECRETS}"} \
		$${SWITCH:+--switch="$${SWITCH}"} \
		$${MEDIA:+--media="$${MEDIA}"}

## Clean-slate local environment: nuke + repave. Tears down the cluster
## (wiping the in-cluster DB by construction), then runs the same bring-up
## as 'make up' (cluster + ArgoCD + secrets + images, wait healthy).
## Idempotent. Honors the same overrides as 'make up'.
##   make up-refresh                      # full nuke + rebuild
##   make up-refresh SERVERS=2 AGENTS=1   # multi-node clean slate
up-refresh:
	@bash scripts/k3d/bringup.sh --clean \
		$${CLUSTER:+--cluster=$${CLUSTER}} \
		$${NAMESPACE:+--namespace=$${NAMESPACE}} \
		$${REVISION:+--revision=$${REVISION}} \
		$${SERVERS:+--servers=$${SERVERS}} \
		$${AGENTS:+--agents=$${AGENTS}} \
		$${NO_BUILD_NODE:+--no-build-node="$${NO_BUILD_NODE}"} \
		$${BUILD_NODE_CPUS:+--build-node-cpus=$${BUILD_NODE_CPUS}} \
		$${BUILD_NODE_MEMORY:+--build-node-memory=$${BUILD_NODE_MEMORY}} \
		$${ALLOW_BELOW_MINIMUM:+--allow-below-minimum="$${ALLOW_BELOW_MINIMUM}"} \
		$${REPO_URL:+--repo-url="$${REPO_URL}"} \
		$${APP_NAME:+--app-name="$${APP_NAME}"} \
		$${OVERLAY_PATH:+--overlay-path="$${OVERLAY_PATH}"} \
		$${DOMAIN:+--domain="$${DOMAIN}"} \
		$${EXTRA_PORTS:+--extra-ports="$${EXTRA_PORTS}"} \
		$${APP_PROJECT:+--app-project="$${APP_PROJECT}"} \
		$${PROJECT_MANIFEST:+--project-manifest="$${PROJECT_MANIFEST}"} \
		$${CARRIER_REPO:+--carrier-repo="$${CARRIER_REPO}"} \
		$${CARRIER_NODES:+--carrier-nodes="$${CARRIER_NODES}"} \
		$${CARRIER_CONTEXT:+--carrier-context="$${CARRIER_CONTEXT}"} \
		$${SWITCH:+--switch="$${SWITCH}"} \
		$${MEDIA:+--media="$${MEDIA}"}

# Every recipe forwards a boolean variable's VALUE (--purge="$${PURGE}"), never
# a bare --purge: only the value can say false, so PURGE=0 keeps the context
# and `make release ALLOW_OVERWRITE=0` keeps a release tag write-once. The
# script interprets it, with cap_bool or scripts/lib/bool_flag.sh.
# scripts/make/boolean_forwarding_test.go.

## Tear down the local k3d cluster, after the local calls media server (PURGE=1 also removes the kubeconfig context)
## Pass PURGE=1 to also remove the kubeconfig context.
down:
	@bash scripts/k3d/down.sh \
		$${CLUSTER:+--cluster=$${CLUSTER}} \
		$${PURGE:+--purge="$${PURGE}"}

## (Re-)seed the k8s Secrets in a running k3d cluster. Safe to re-run.
## Required after 'make up NO_SECRETS=1' or if secrets drift.
secrets:
	@bash scripts/k3d/seed-secrets.sh \
		$${CLUSTER:+--namespace=$${NAMESPACE:-memql}} \
		$${DOMAIN:+--domain="$${DOMAIN}"}

## Inner-loop dev: rebuild image(s) + import into k3d + restart Deployment(s) (NODE=<type> for one node)
## No direct-apply bypass -- ArgoCD owns the manifests; only pods restart.
## Downstream product stacks run the product-agnostic engine images and
## deliver their DSL at runtime via the dsl-bundle component (MEMQL_DSL_PATH);
## the CARRIER_REPO + CARRIER_NODES hook (build a subset of node images from a
## carrier repo's Dockerfile) is the LEGACY compile-time path, retiring with
## #2472.
##   make dev                          # rebuild + restart all app node types
##   make dev NODE=agent               # one node type
##   make dev NODE=utcp,agent           # comma-separated list
##   make dev PULL_INFRA=1            # pull + re-import infra images
dev:
	@bash scripts/k3d/dev.sh \
		$${NODE:+--node=$${NODE}} \
		$${PULL_INFRA:+--pull-infra="$${PULL_INFRA}"} \
		$${CLUSTER:+--cluster=$${CLUSTER}} \
		$${NAMESPACE:+--namespace=$${NAMESPACE}} \
		$${CARRIER_REPO:+--carrier-repo="$${CARRIER_REPO}"} \
		$${CARRIER_NODES:+--carrier-nodes="$${CARRIER_NODES}"} \
		$${CARRIER_CONTEXT:+--carrier-context="$${CARRIER_CONTEXT}"} \
		$${NO_WAIT:+--no-wait="$${NO_WAIT}"}

## Print k3d cluster status + mesh litmus (unique MEMQL_NODE_ID per pod).
## Use after scaling to verify cross-node mesh formation.
status:
	@bash scripts/k3d/status.sh \
		$${CLUSTER:+--cluster=$${CLUSTER}} \
		$${NAMESPACE:+--namespace=$${NAMESPACE}} \
		$${APP_NAME:+--app-name="$${APP_NAME}"}

## Print what a vendor needs to trust this cluster's identity tokens: the
## issuer, the public keys, each engine pod's token subject and the audiences.
## For setting up Anthropic or OpenAI federation, above all on a local cluster,
## whose keys are pasted into the vendor's console. Public material only.
federation-keys:
	@bash scripts/k3d/federation-keys.sh \
		$${CONTEXT:+--context=$${CONTEXT}} \
		$${NAMESPACE:+--namespace=$${NAMESPACE}}

## The restore test for a recovery bundle: apply a directory that
## `memql recovery-bundle open` wrote (DIR=) to a throwaway k3d cluster that has
## only the operators' CRDs, run `recovery-bundle check --strict` there, and
## delete the cluster. Needs network (the CRDs are rendered from their pinned
## upstream installs) and an engine image with the check verb in local Docker
## (IMAGE=, default memql-bff:local). Never touches the development cluster or
## the current kubectl context.
##   make recovery-bundle-drill DIR=/Volumes/Vault/restore
##   make recovery-bundle-drill DIR=... KEEP=1     # keep the cluster to look at it
recovery-bundle-drill:
	@bash scripts/k3d/recovery-bundle-drill.sh \
		$${DIR:+--dir="$${DIR}"} \
		$${IMAGE:+--image="$${IMAGE}"} \
		$${DRILL_CLUSTER:+--cluster="$${DRILL_CLUSTER}"} \
		$${KEEP:+--keep="$${KEEP}"}

## Scale the app Deployments to N replicas, in namespace `memql` (NAMESPACE
## overrides). ArgoCD ignoreDifferences excludes /spec/replicas so selfHeal
## won't revert it.
##   make scale N=2                # cross-node mesh testing (#2067)
##   make scale N=0                # park the cluster (costs storage, not compute)
scale:
	@bash scripts/k3d/scale.sh \
		--replicas=$${N:?usage: make scale N=<replicas>} \
		$${CLUSTER:+--cluster=$${CLUSTER}} \
		$${NAMESPACE:+--namespace=$${NAMESPACE}}

## Start the local calls media server (LiveKit, Redis, Caddy) beside the k3d cluster
## Configured from the memql-calls-media Secret `make secrets` seeds; the
## rendered configuration goes to ~/.memql/media. `make up` runs this last
## unless MEDIA=0. Browsers reach it at wss://media.<domain>:7443.
media-up:
	@bash scripts/media/local-up.sh \
		$${CLUSTER:+--cluster=$${CLUSTER}} \
		$${NAMESPACE:+--namespace=$${NAMESPACE}} \
		$${DOMAIN:+--domain="$${DOMAIN}"}

## Stop the local calls media server and remove its rendered configuration
media-down:
	@bash scripts/media/local-down.sh

.PHONY: db-image

## Build the DATABASE OPERAND image locally: PostgreSQL 16 + TimescaleDB
## Community + pgvector, the container CloudNativePG runs as a Postgres
## instance (epic memql#3842 / #3844).
##
## LOCAL DEVELOPMENT ONLY. Deployable images are cut on the GitHub build
## server (the native tests.database-image step), never on an operator
## machine -- but both paths drive the SAME Dockerfile and the SAME smoke
## test, which is what makes this a faithful stand-in rather than a lookalike.
##
## The smoke test runs by default and is worth the ~40s: it asserts the
## Community/TSL license mode, the three TSL features the schema requires
## (continuous aggregates, compression, retention), and the N-1 -> N upgrade
## choreography that the two bundled .so files exist for.
## The tag defaults to `16-dev` and MUST start with the PostgreSQL major:
## CloudNativePG parses it off Cluster.spec.imageName and rejects what it
## cannot read, so a bare `dev` builds an image no Cluster can reference.
##   make db-image                 # build + smoke test (tag 16-dev)
##   make db-image IMPORT=1        # also import into the local k3d cluster
##   make db-image SMOKE=0         # skip the smoke test (fast rebuild)
##   make db-image TAG=16-probe    # a different tag (keep the major prefix)
db-image:
	@bash scripts/db-image/build.sh \
		$${TAG:+--tag=$${TAG}} \
		$${IMPORT:+--import=true} \
		$${SMOKE:+--smokeTest=$${SMOKE}} \
		$${CLUSTER:+--cluster=$${CLUSTER}}

.PHONY: db-backup-verify

## Verify a database backup ACTUALLY LANDED, by looking in the container
## (memql#4468, epic memql#4496).
##
## An ObjectStore reports whether it parsed, never whether a byte was written.
## One live instance ran its entire life with a valid-looking ObjectStore, a
## Ready Cluster, healthy pods and an EMPTY backup container (memql#4460). The
## only check that catches that is this one.
##
## THERE IS NO PROMETHEUS ALERT FOR THIS, and that is not an oversight:
## CloudNativePG deprecated cnpg_collector_last_available_backup_timestamp in
## v1.26 and it does not update at all under plugin-based backups, which is
## what MemQL uses. A rule built on it fires forever or never. See
## scripts/deploy/db-backup-verify.sh.
##
## The container keeps one series of backups per server name. The live Cluster
## says which one it archives into, so kubectl has to point at it.
##
##   make db-backup-verify ACCOUNT=stexamplebackup
##   make db-backup-verify ACCOUNT=stexamplebackup MAX_AGE_HOURS=48
##   make db-backup-verify ACCOUNT=stexamplebackup CLUSTER_NAME=memql-db-recovered   # another server
##   make db-backup-verify ACCOUNT=stexamplebackup SERVER=memql-db-gen2   # this series, no cluster needed
db-backup-verify:
	@bash scripts/deploy/db-backup-verify.sh \
		--account="$${ACCOUNT:?set ACCOUNT=<storage account holding the backup container>}" \
		$${CONTAINER:+--container=$${CONTAINER}} \
		$${SERVER:+--server=$${SERVER}} \
		$${NAMESPACE:+--namespace=$${NAMESPACE}} \
		$${CLUSTER_NAME:+--cluster=$${CLUSTER_NAME}} \
		$${MAX_AGE_HOURS:+--max-age-hours=$${MAX_AGE_HOURS}} \
		$${AUTH:+--auth=$${AUTH}}

.PHONY: db-restore-drill

## Restore the live server's backups into a temporary copy, prove the copy holds
## what the last backup holds and is usable, report the measured RTO, and tear
## it down (epic memql#3842 / #3849).
##
## A backup's EXISTENCE proves nothing; its RESTORE proves everything. Run it
## quarterly at minimum, and after any change to the backup path -- a new
## storage account, an operator upgrade, a credential rotation.
##
## The copy runs beside the live server, in its namespace and under its
## ServiceAccount, because the store trusts no other; a NetworkPolicy lets only
## the database operator connect to it, where the cluster enforces such rules.
## Store, series, image and disk size are read from the live Cluster.
##
## NODE_POOL=<label>=<value> puts the copy on the nodes with that label, past a
## taint of the same key and value, so that it takes nothing from the live
## services; without it the scheduler picks any node. DATABASE= checks one
## database; without it the drill checks every one in the copy that has MemQL's
## critical tables.
##
## SAFE BY CONSTRUCTION: it never changes the live server, never repoints a DSN,
## and the copy archives NOWHERE -- given a WAL archiver it would write its own
## timeline into the very store it was restored from, and that corruption stays
## invisible until the next real recovery.
##   make db-restore-drill                 # namespace memql
##   make db-restore-drill KEEP=1          # leave the copy for a post-mortem
##   make db-restore-drill AT=2026-08-16T04:30:00Z   # point-in-time
##   make db-restore-drill CLUSTER_NAME=memql-db-recovered   # another server
##   make db-restore-drill MAX_AGE_HOURS=48   # allow an older last backup (default 26)
##   make db-restore-drill NODE_POOL=example.com/pool=spare   # where the copy runs
##   make db-restore-drill DATABASE=example   # check only this database
db-restore-drill:
	@bash scripts/deploy/db-restore-drill.sh \
		--sourceNamespace="$${NAMESPACE:-memql}" \
		$${CLUSTER_NAME:+--cluster=$${CLUSTER_NAME}} \
		$${AT:+--recoveryTarget=$${AT}} \
		$${NODE_POOL:+--nodePool="$${NODE_POOL}"} \
		$${DATABASE:+--database="$${DATABASE}"} \
		$${KEEP:+--keep=$${KEEP}} \
		$${MAX_AGE_HOURS:+--maxAgeHours=$${MAX_AGE_HOURS}} \
		$${TIMEOUT:+--timeout=$${TIMEOUT}}

.PHONY: db-failover-litmus

## DESTRUCTIVE: kill the database primary and assert the cluster promotes a
## replica, keeps every committed write, and rebuilds its redundancy
## (epic memql#3842 / #3850).
##
## HA is a property you either MEASURE or merely believe. A CNPG cluster
## reports `instances: 3` and "Cluster in healthy state" whether or not a
## promotion would actually work -- a replica in recovery with a dead WAL
## receiver counts toward that number. The only way to know is to take the
## primary away and watch.
##
## Run it on production bring-up acceptance, and after every operator upgrade:
## an operator upgrade rolls every database pod, which is exactly when you want
## promotion proven rather than assumed.
##
## CONFIRM is not a formality: the phrase is typed here AND passed through to
## the capability script, so neither layer can be the one that made a
## destructive act easy. Same reasoning as `--confirm` in the contract -- a
## confirmation is an explicit parameter, never a prompt.
##   make db-failover-litmus CONFIRM=kill-the-primary            # namespace memql
db-failover-litmus:
	@bash scripts/deploy/db-failover-litmus.sh \
		--confirm="$${CONFIRM:?usage: make db-failover-litmus CONFIRM=kill-the-primary}" \
		--namespace="$${NAMESPACE:-memql}" \
		$${CLUSTER_NAME:+--cluster=$${CLUSTER_NAME}} \
		$${TIMEOUT:+--timeout=$${TIMEOUT}} \
		$${RECOVERY_TIMEOUT:+--recoveryTimeout=$${RECOVERY_TIMEOUT}}

# ---------------------------------------------------------------------------
# Test targets
# ---------------------------------------------------------------------------

##@ Test & SDK
.PHONY: test test-v test-cover sdk-gen sdk-gen-check sdk-ts-install sdk-ts-typecheck dsl-lint viewkit-install viewkit-typecheck viewkit-test vscode-deps vscode-test vscode-site-build browser-editor-build vscode-test-host os-install os-typecheck os-test os-build os-clean

## Regenerate the typed SDK surface from the DSL tree. Reads every
## query / mutation / logic under dsl/**/*.memql and emits typed
## methods on BOTH SDKs: the Go client (sdk/go/client.QueryClient) and
## the TS runtime core (sdk/ts/src/client, augmenting QueryClient via
## declare-module + prototype assignment). The TS half was deliberately
## OFF for a while (#171 / #172 / #43 kept sdk-core client-agnostic and
## left typed TS emission to product BFFs); memql#4232 turned it back on
## for the CORE constructs so first-party clients -- the OS shell, the
## extension -- consume the same generated, typecheck-enforced surface
## the Go side always had. A product BFF still composes its OWN surface
## from `core DSL ∪ its DSL` by importing sdk/gen. Re-run after any DSL
## change that touches a construct's args / signature / shape. The
## drift gate (sdk-gen-check) covers Go and TS alike.
##
## Multi-root: the generator (and the importable sdk/gen package it
## wraps) accepts repeatable / comma-separated --dsl roots and merges
## constructs from all of them deterministically. MemQL itself passes
## a single root (the core DSL). A product BFF -- a separate Go module
## that depends on github.com/znasllc-io/memql -- imports sdk/gen and
## calls gen.Generate over `core DSL ∪ its own DSL`, and wires its own
## drift gate by calling gen.Generate with Check=true over the same
## merged roots (a non-nil error means "regenerate and commit").
sdk-gen:
	$(GO) run ./scripts/sdk-gen --dsl=dsl --out=sdk/go/client --ts-out=sdk/ts/src/client

## CI gate: regenerate, then diff against the checked-in tree. Fails
## if the DSL evolved without the generator running. Pair with
## `make sdk-gen` locally to fix.
sdk-gen-check:
	$(GO) run ./scripts/sdk-gen --check --dsl=dsl --out=sdk/go/client --ts-out=sdk/ts/src/client

# A generated build output, not a compiler input. Tests override only its path.
ARCH_MODEL_OUT ?= build/architecture/topology.model.json
ARCH_MODEL_CALLS :=
ARCH_MODEL_TOOLCHAIN := $(shell awk '$$1 == "toolchain" { print $$2 }' go.work)

## Generate the source topology with complete package/type loading.
## Output is ignored. Call graph generation is optional (ARCH_MODEL_CALLS=1).
arch-model: identity-tailwind
	env -u GOOS -u GOARCH -u GOROOT GOENV=off GOEXPERIMENT= GOAMD64=v1 GOFIPS140=off GODEBUG= MEMQL_DSL_PATH= GOTOOLCHAIN=$(ARCH_MODEL_TOOLCHAIN) GOWORK=$(CURDIR)/go.work GOFLAGS='-mod=readonly -p=1' GOPACKAGESDRIVER=off \
		$(GO) run ./cmd/memql-arch --canonical --root . --types --automations --cluster memql \
		--reproducible $(if $(ARCH_MODEL_CALLS),--calls) --out $(ARCH_MODEL_OUT)

## Generate and validate the current source topology once per test profile.
## No committed topology or prior generated output is accepted as evidence.
arch-model-check:
	$(GO) test -count=1 -run 'Test(ArchitectureModelBuildsFromSource|GeneratedModel|NoSourceRefEscapesTheWorkspace)' ./component/architecture/

# PLATFORM_GRAPH_OUT lets TestPlatformGraphIsNotStale regenerate to a temp file
# through THIS target, as ARCH_MODEL_OUT does for the model.
PLATFORM_GRAPH_OUT ?= component/architecture/embedded/platform.graph.json

## Regenerate the checked-in platform graph
## (component/architecture/embedded/platform.graph.json): the node roles and
## their packages, the deploy base's Deployments and Services, the gRPC
## services, the front door, the mesh routing table, the concepts, the
## automations and the OS navigation (memql#5727). The docs diagrams and the
## OS's Cluster map read it. Regenerate after changing any of those.
platform-graph:
	$(GO) run ./cmd/platformgraph --root . --out $(PLATFORM_GRAPH_OUT)

## CI gate: fail when the committed platform graph asserts something the tree
## no longer has, or has fallen too far behind it. Pair with
## `make platform-graph` locally to fix.
platform-graph-check:
	$(GO) test -count=1 -run 'TestPlatformGraph' ./

## Regenerate the whole front door: the HOSTS first, then the PATHS inside
## them. Order matters -- the hosts generator writes the api Ingress that the
## paths generator then fills, carrying any existing block across so a
## regeneration never blanks it.
frontdoor: frontdoor-hosts frontdoor-paths

## Regenerate every instance overlay's front door from the closed role set
## (memql#3767, memql#4204).
##
## The host set is DERIVED, not listed: three roles plus the sites wildcard plus
## the apex, written into ~390 lines of Ingress and Certificate. Hand-maintaining
## that means a host missing a rule, which is a service nothing can reach at the
## name every client was told to dial.
frontdoor-hosts:
	$(GO) run ./cmd/frontdoorhosts

## CI gate: fail when the generated front door is stale.
frontdoor-hosts-check:
	$(GO) run ./cmd/frontdoorhosts --check

## Regenerate the bff HTTP path entries in every api front door from
## component/server's own path declarations.
##
## An ingress controller's backend protocol is a per-SERVICE setting, so the
## bff's gRPC edge (:50051, h2c) and its HTTP edge (:8085) are two Services --
## and every HTTP path needs its own Ingress rule. Hand-maintaining that list
## left /inbound/{source} and /unsubscribe routed by no overlay at all.
##
## Local plus every instance overlay, not just one: a path routed in local
## and not in cloud / cloud-entry is the same missing rule, discovered later
## and only by whoever happens to dial it there.
frontdoor-paths:
	$(GO) run ./cmd/frontdoorpaths --write deploy/k8s/overlays/local/api-front-door.yaml
	$(GO) run ./cmd/frontdoorpaths --write deploy/k8s/overlays/cloud/front-door.generated.yaml
	$(GO) run ./cmd/frontdoorpaths --write deploy/k8s/overlays/cloud-entry/front-door.generated.yaml
	$(GO) run ./cmd/frontdoorpaths --emit-go component/frontdoor/paths.generated.go

## CI gate: fail when a front door's generated path block is stale. The
## drift this catches is a new public HTTP path that nothing routes -- which
## does not 404, it hands HTTP/1.1 to an h2c backend. Pair with
## `make frontdoor-paths` locally to fix.
##
## Also enforced by TestFrontDoorPathsAreNotStale so it runs in the ordinary
## `go test ./...` lane, which needs no workflow change.
frontdoor-paths-check:
	$(GO) test -count=1 -run 'FrontDoor|GeneratedPathSlice' ./deploy/k8s/overlays/

## Regenerate the committed per-concept field snapshot
## (component/conceptfields/concept-fields.snapshot.json), which records every
## concept's top-level fields, its required set and its enum values.
##
## IT REFUSES TO WRITE when the tree has taken something away that the
## retirement ledger does not record -- the one regeneration gate here that
## does. Removing a field from a concept bricks its stored rows, and a
## generator that absorbed the removal silently would be the same as not
## running. The refusal prints the ledger line to add.
concept-snapshot:
	$(GO) run ./cmd/conceptsnapshot

## CI gate: verify the committed concept-field snapshot is current and that
## every retirement in it names a migration or a waiver. Fails when a field,
## an enum value or an optional-ness disappeared without a record. Pair with
## `make concept-snapshot` locally to fix.
##
## Also enforced by TestConceptFieldSnapshotIsNotStale so it runs in the
## ordinary `make test` lane, which needs no workflow change.
concept-snapshot-check:
	$(GO) test -count=1 -run TestConceptFieldSnapshotIsNotStale .

## Regenerate the attribute matrix (docs/public/language/attribute-matrix.md)
## from the annotation registry in component/language/annotations.
##
## The page is GENERATED (memql#5360): every annotation, where each construct
## and kind of field accepts it, its forms, keys, examples and docs, and every
## retirement come from the registry the parsers check annotations against. It
## replaced a hand page that went on listing three policy annotations after the
## parser refused them. Change the registry, then run this; never hand-edit the
## page.
docs-matrix:
	$(GO) run ./cmd/attributematrix

## CI gate: fail when the committed attribute matrix differs from what the
## registry renders, or lists an annotation the registry refuses. Pair with
## `make docs-matrix` locally to fix.
##
## Also enforced by TestAttributeMatrixIsGenerated and
## TestAttributeMatrixListsWhatTheParserAccepts so it runs in the ordinary
## `make test` lane, which needs no workflow change.
docs-matrix-check:
	$(GO) test -count=1 -run 'TestAttributeMatrix' .

## Regenerate the grammar and vocabulary pages (docs/public/language/grammar.md
## and vocabulary.md) from the parser, the annotation registry and the function
## catalog.
##
## Both pages are GENERATED (memql#5388) and exist to be given to a MODEL: the
## grammar as grammar-in-prompt or as the grammar a constrained decoder is held
## to, the vocabulary as what each name means. A hand-maintained grammar does
## not fail when it drifts -- it teaches a form the parser refuses, and the
## failure reads as "the model is bad at MemQL". Change the tables, then run
## this; never hand-edit either page.
docs-grammar:
	$(GO) run ./cmd/dslgrammar

## CI gate: fail when either generated page differs from what the language
## tables render. Pair with `make docs-grammar` locally to fix.
##
## Also enforced by TestGrammarPageIsGenerated and TestVocabularyPageIsGenerated
## so it runs in the ordinary `make test` lane, which needs no workflow change.
docs-grammar-check:
	$(GO) test -count=1 -run 'TestGrammarPageIsGenerated|TestVocabularyPageIsGenerated' .

## Build the release docs bundle, docs-<VERSION>.tgz at the repo root, from
## docs/public (bundle contract v2, memql#5717): the published pages with
## their links rewritten to site routes, the concept catalog, manifest.json,
## llms.txt, llms-full.txt and the sitemap fragment. Needs full git history --
## every page is dated by its last commit -- so a shallow clone is refused. The
## native release-files.packages step runs the same script at the tag.
docs-bundle:
	bash scripts/docs/build-docs-bundle.sh --version=$(VERSION)

## Check docs/public against the public boundary, writing nothing: every link
## on a published page must name another published page or leave the site.
## The same check docs_public_boundary_test.go runs on every pull request.
docs-bundle-check:
	bash scripts/docs/build-docs-bundle.sh --version=$(VERSION) --check

## Classify authoring-surface breaks against the committed baseline
## (component/language/surface/2026.json).
##
## memqlbreaking diffs THIS tree's authoring surface -- every construct, every
## annotation with its receivers and argument contract, every function with its
## signature and tier, and every shape's projected keys -- against the last
## captured one, and classifies each difference as a `parse`, `meaning` or
## `wire` break (memql#5389, D21). An ADDITION is never reported: a command
## that reports every change is a command whose output nobody reads.
##
## A DELETION is refused unless component/language/reserved.json reserves the
## name. That refusal is the gate. Without it a removed name is free to be
## given to something else later, and a bundle still carrying the old spelling
## would load under the new meaning and do the new thing silently.
##
## THIS TARGET READS THE BASELINE OUT OF THE TREE IT IS JUDGING, so editing the
## source and component/language/surface/2026.json together hides the removal
## from it -- and that is why CI does NOT run this target. CI runs
## scripts/ci/memqlbreaking-base.sh, which holds the tree to the BASE COMMIT's
## copies of the baseline and the ledger, so a change that edits the committed
## baseline in lockstep with the source changes nothing the comparison reads.
## Reproduce the CI comparison locally with
## `BASE_SHA=$$(git rev-parse origin/main) bash scripts/ci/memqlbreaking-base.sh`.
memqlbreaking:
	$(GO) run ./cmd/memqlbreaking -baseline component/language/surface/2026.json

## Refresh the committed surface baseline. Run this in the SAME change that
## breaks it, next to the reservation in component/language/reserved.json, so
## the two move together and a reviewer reads one diff rather than two.
memqlbreaking-capture:
	$(GO) run ./cmd/memqlbreaking -capture -out component/language/surface/2026.json

## DSL lint: load the embedded DSL tree through the same
## dslimports.Load pipeline the engine runs at boot and fail on any
## parse / import / build diagnostics. Mirrors the CI gate so authors
## can catch the issue locally before pushing. Pass a single .memql
## file path to scope the report to that file + its imported
## neighbors.
dsl-lint:
	$(GO) run ./cmd/memqllint dsl/

## Install runtime-core (@znasllc-io/memql-sdk-core) dev dependencies
## (typescript). Idempotent.
##
## `npm ci`, not `npm install`: sdk/ts commits its package-lock.json as of
## memql#3344, so the install is reproducible and integrity-pinned. It used
## `npm install` only because that lockfile had never been committed.
sdk-ts-install:
	cd sdk/ts && npm ci --no-audit --no-fund

## Typecheck the runtime core. Runs `tsc --noEmit` against sdk/ts. CI
## gates the core SDK through this target. Requires node + npm.
sdk-ts-typecheck:
	cd sdk/ts && npm run typecheck

## Run the runtime-core test suite. Compiles src + test via the
## tsconfig.test.json overlay and drives node:test against the
## emitted JS. Zero new runtime deps -- uses Node's built-in
## test runner. Requires node + npm.
sdk-ts-test:
	cd sdk/ts && npm test

## Install view-kit (@znasllc-io/memql-view-kit) dev dependencies. Idempotent.
viewkit-install:
	cd sdk/ts-viewkit && npm install --no-audit --no-fund

## Typecheck view-kit. Runs `tsc --noEmit` against sdk/ts-viewkit.
viewkit-typecheck:
	cd sdk/ts-viewkit && npm run typecheck

## Run the view-kit test suite via node:test. Zero runtime deps.
viewkit-test:
	cd sdk/ts-viewkit && npm test

## Build the workspace packages the extension depends on via `file:`. Their
## dist/ must exist before `npm ci` in editors/vscode can resolve them, so a
## clean checkout needs this first.
##
## The recipe itself lives in scripts/vscode/deps.sh rather than here, because
## EVERY lane that compiles the extension needs it. While it existed as three
## hand-maintained copies the fourth consumer -- package.sh, behind
## `make vscode-install` -- was written without one and shipped broken from a
## clean checkout (memql#3340).
vscode-deps:
	bash scripts/vscode/deps.sh

## Run the VS Code extension's unit tests. Covers only modules that do not
## import `vscode`; the API layer is exercised by the host lane below.
vscode-test: vscode-deps
	cd editors/vscode && npm ci --no-audit --no-fund && npm test

## Build the hosted browser editor with both MemQL extensions included.
browser-editor-build:
	node editors/browser/build.mjs

## Build the VS Code landing page into editors/vscode/site/dist and check it.
## Same commands the image's spa-build stage runs (memql#5518): the page is a
## built-in platform site the edge serves at vscode.<domain>, so a local build
## and the image bundle must be produced the same way. Node stdlib only.
vscode-site-build:
	cd editors/vscode/site && npm run build && npm run check

## Install the MemQL OS shell dependencies (clients/os).
os-install:
	bash scripts/os/build.sh install

## Typecheck the OS shell.
os-typecheck:
	bash scripts/os/build.sh typecheck

## Run the OS shell test suite (vitest + @testing-library/react on jsdom).
os-test:
	bash scripts/os/build.sh test

## Build the OS bundle into clients/os/dist. Same script the image stage runs.
os-build:
	bash scripts/os/build.sh build

## Remove the OS shell build output (dist + vite/tsc caches).
os-clean:
	bash scripts/os/build.sh clean

## Run the VS Code extension's Extension Development Host smoke lane
## (memql#3302): downloads a real VS Code and asserts the host-only surface --
## activation, command registration, the activity-bar views, the host runtime's
## WebSocket story, a watcher on a path OUTSIDE the workspace, and webview
## creation. Needs a display (falls back to xvfb-run when DISPLAY is unset).
## Deliberately not folded into `vscode-test`, which stays fast and
## Electron-free.
vscode-test-host:
	bash scripts/vscode/host-test.sh

## Run all tests
test: identity-tailwind
	$(GO) test $(ALL_PKGS)

.PHONY: cockpit cockpit-computeruse cockpit-test
## Build the machine-side worker and operator command
cockpit:
	$(MAKE) -C cockpit cockpit

## Build Cockpit with the native computer-use tools
cockpit-computeruse:
	$(MAKE) -C cockpit cockpit-computeruse

## Test the Cockpit module against this exact engine checkout
cockpit-test:
	$(GO) test ./cockpit/...

## Run all tests with verbose output
test-v: identity-tailwind
	$(GO) test -v $(ALL_PKGS)

## Run tests with coverage report
test-cover: identity-tailwind
	$(GO) test -coverprofile=coverage.out $(ALL_PKGS)
	$(GO) tool cover -func=coverage.out
	@rm -f coverage.out

# ---------------------------------------------------------------------------
# Code quality
# ---------------------------------------------------------------------------

##@ Quality & codegen
.PHONY: vet fmt lint tidy generate proto-gen proto-gen-check prs-stalled claims-stale arch-model arch-model-check platform-graph platform-graph-check frontdoor frontdoor-hosts frontdoor-hosts-check frontdoor-paths frontdoor-paths-check concept-snapshot concept-snapshot-check docs-matrix docs-matrix-check docs-grammar docs-grammar-check docs-bundle docs-bundle-check memqlbreaking memqlbreaking-capture

## Run go vet on all packages
vet: identity-tailwind
	$(GO) vet $(ALL_PKGS)

## Format all Go files
fmt:
	$(GO) fmt $(ALL_PKGS)

## Run vet + fmt (quick lint)
lint: fmt vet

## Report PRs nobody is advancing: green + mergeable + un-enqueued (memql#2833),
## and closed-without-merging whose branch and issue are both still live
## (memql#2887). READ-ONLY: it never enqueues, because green is not reviewed.
## IDLE_MINUTES=15 tightens the idle threshold -- head-commit age, not last
## activity. CLOSED_MAX_AGE_MINUTES=43200 widens the closed-PR lookback from its
## 14-day default. REPO=owner/name retargets.
prs-stalled:
	bash scripts/dev/stalled-prs.sh

## Report claimed:* labels no live session is holding (memql#2834). READ-ONLY by
## default. Pass APPLY=1 to remove the label from CLOSED issues whose claim has
## also gone cold; claims on OPEN issues are always reported, never swept.
##
## $(filter ...), not a bare $(if $(APPLY),...): make's $(if) tests emptiness,
## not truth, so APPLY=0 / APPLY=no / APPLY=false would all have passed --apply
## and written to GitHub. On a target whose whole safety story is "mutation is
## opt-in", APPLY=0 meaning yes inverts the operator's obvious intent. Anything
## outside {1,true,yes,on} -- including APPLY=Y and APPLY=2 -- is read as false,
## which is the fail-safe direction.
claims-stale:
	bash scripts/dev/stale-claims.sh $(if $(filter 1 true yes on,$(APPLY)),--apply,)

## Tidy go.mod dependencies
tidy:
	$(GO) mod tidy

## Run code generation (protobuf, etc.)
generate:
	$(GO) generate $(ALL_PKGS)

## Regenerate the pinned-toolchain proto bindings (component/grpc,
## component/node, component/bus). The fix command for `proto-gen-check`, and
## since memql#3251 the ONLY generation path: the //go:generate directives in
## those three packages delegate here rather than invoking a bare `protoc`,
## which is what let `make generate` disagree with this target about the protoc
## version and rewrite the stamp in all nine generated files.
##
## PROTO_GEN_ONLY=<proto dir> narrows the run to one directory. It exists for
## those directives, which are necessarily per-package: each one delegates here
## scoped to itself, so `go generate` over the tree regenerates each dir once
## instead of regenerating all three, three times. Unset means every target,
## which is what a human running `make proto-gen` and the drift gate both want.
##
## Emptiness is the right test for $(if) here (unlike claims-stale, where it
## would read APPLY=0 as yes): an empty PROTO_GEN_ONLY genuinely means "no
## narrowing", and an unrecognised value is rejected by the script.
proto-gen:
	@bash scripts/dev/proto-gen.sh $(if $(PROTO_GEN_ONLY),--only=$(PROTO_GEN_ONLY),)

## CI gate: regenerate the pinned proto bindings, then diff against the
## checked-in tree (ignoring the cosmetic protoc version stamp). Fails if a
## .proto evolved without the generator running. Mirrors `sdk-gen-check`.
proto-gen-check:
	@bash scripts/dev/proto-gen.sh --check

# ---------------------------------------------------------------------------
# Docker image targets
# ---------------------------------------------------------------------------

##@ Release (engine image)
##> The cloud deploy is GitOps: bump the digest in deploy/k8s/overlays/cloud + merge -> ArgoCD reconciles.
.PHONY: release tag-submodules

## Cut an immutable engine release image memql:<VERSION> from VERSION + the
## short git SHA (znasllc-io/memql#493, epic #491). The engine ships every node
## type product-agnostic; this image tag is the engine-version leg of a
## release's {engine version, bundle digest, client digest} triple, pinned in
## one deploy overlay (not a standalone backend-version file). The X.Y.Z tag is
## write-once: pushing over an existing tag is refused without --allow-overwrite.
## Implementation lives in scripts/release/release.sh per the function-based
## shell-script convention (CLAUDE.md).
## PUSH=1 is BREAK-GLASS, not the release path (memql#4116). Deployable
## images are built by the MemQL native build server (verified candidate publication), so a push from
## an operator machine needs CONFIRM=push-from-an-operator-machine and is
## refused (exit 3) without it. Building locally is unaffected.
##   make release                                   # local image, VERSION semver prefix
##   make release VERSION=2.4.0                      # explicit version, local only
##   make release VERSION=2.4.0 ACR=acrmemql PUSH=1 DRY_RUN=1   # plan only
##   make release VERSION=2.4.0 ACR=acrmemql PUSH=1 CONFIRM=push-from-an-operator-machine
release:
	@bash scripts/release/release.sh \
		$${VERSION:+--version=$$VERSION} \
		$${REGISTRY:+--registry=$$REGISTRY} \
		$${ACR:+--acr=$$ACR} \
		$${PUSH:+--push="$${PUSH}"} \
		$${CONFIRM:+--confirm=$$CONFIRM} \
		$${ALLOW_OVERWRITE:+--allow-overwrite="$${ALLOW_OVERWRITE}"} \
		$${DRY_RUN:+--dry-run="$${DRY_RUN}"} \
		$(ARGS)

## Cut the Go module tags for the nested modules (memql#3245).
## A nested module is only fetchable at <module-dir>/vX.Y.Z -- the root tag
## does NOT publish it. `wire` and `engine` carry independent version lines;
## every other module is lockstep with the root release. Tags are write-once
## and name the commit the root vX.Y.Z tag names. See VERSIONING.md.
##   make tag-submodules VERSION=0.16.0                # all three lines
##   make tag-submodules VERSION=0.16.0 LINE=wire      # one line
##   make tag-submodules VERSION=0.16.0 DRY_RUN=1      # plan only
tag-submodules:
	@bash scripts/release/tag-submodules.sh \
		$${VERSION:+--version=$$VERSION} \
		$${LINE:+--line=$$LINE} \
		$${COMMIT:+--commit=$$COMMIT} \
		$${NO_PUSH:+--no-push="$${NO_PUSH}"} \
		$${DRY_RUN:+--dry-run="$${DRY_RUN}"} \
		$(ARGS)

# The per-node `docker-*` targets (docker / docker-bff / docker-agent /
# docker-planner) were removed in #2205:
# immutable release images come from `make release` (and the GitHub build
# server for the cloud), while the local inner loop is `make dev` (build +
# k3d import). A hand-built `docker build` image fed neither path.

# ---------------------------------------------------------------------------
# Dev tooling
# ---------------------------------------------------------------------------
# Config has ONE delivery path (epic memql#3958): the memql-secrets Secret.
# `make secrets` seeds it locally via scripts/k3d/seed-secrets.sh; ESO
# reconciles it from Key Vault in the cloud. The sealed genesis envelope, its
# `genesis-seal` target and its .znas format are gone.

##@ Dev tooling
.PHONY: install-deps env-registry-sync env-registry-check
.PHONY: setup-agents verify-agents

## Regenerate the embedded env-registry manifest snapshot
## (component/envregistry/manifest.yaml) from the authored registry
## (scripts/secrets/manifest.yaml). Run after editing the authored file;
## TestEmbeddedManifestInSync fails CI otherwise. (Epic 7 / memql#2104)
env-registry-sync:
	@bash scripts/secrets/sync-embedded-manifest.sh

## Drift-check the env-var registry both ways: a var read in code but not
## registered, or a registry entry that appears nowhere in the repo, fails.
## The shared classifier behind the CI gate (memql#2105).
env-registry-check:
	$(GO) run ./cmd/envscan -check

## Install + verify every build-time tool the dev workflow needs:
## protoc + protoc-gen-go + protoc-gen-go-grpc, and PyYAML for the python3
## on PATH that 'make test' runs scripts/ci's Python with (auto-installed
## when missing; for Homebrew's externally managed Python, only with
## PIP_BREAK_SYSTEM_PACKAGES=1) plus go / docker / k3d / kubectl (verified
## only -- printed install hint if missing). Idempotent. Run before 'make
## generate' or 'make test', or after a fresh clone so 'make up' isn't
## surprised by a missing tool.
install-deps:
	@bash scripts/dev/install-deps.sh

## Install the agent stack: the Superpowers plugin,
## and the CCPM skill. Idempotent -- every step probes current state first, so
## a repeat run changes nothing. See docs/internal/ops/agent-stack.md.
##   make setup-agents            install what is missing
##   make setup-agents ARGS=--update   also refresh what is already installed
setup-agents:
	@bash scripts/setup-agents.sh $(ARGS)

## Read-only status check for the agent stack; exits non-zero if anything is
## missing. Installs nothing, so it is safe to run as a gate. Fix with
## 'make setup-agents'.
verify-agents:
	@bash scripts/verify-agents.sh

# ---------------------------------------------------------------------------
# Deploy gates (engine ops)
# ---------------------------------------------------------------------------

##@ Deploy gates (engine ops)
.PHONY: conn-headroom-check

## Connection-headroom deploy gate (memql#1820, from the #1817 53300 spike):
## check whether the fleet's projected DB connections fit the instance budget.
## Override the budget via env: MAX_CONNECTIONS, RESERVED_CONNECTIONS,
## MAX_OPEN_CONNS. Exits non-zero when the peak would exceed budget.
##   make conn-headroom-check
##   MAX_CONNECTIONS=300 make conn-headroom-check
conn-headroom-check:
	@bash scripts/deploy/conn-headroom-check.sh

##@ Deploy
#
# THERE IS NO `make deploy`. It shelled into `memql-cockpit deploy`, which
# embedded the engine automation runtime on an operator machine -- and that
# whole family (deploy / run / cut / rollback) was removed with the Cockpit's
# TUI (memql#4550). The Cockpit is the machine-side worker runtime now; it does
# not deploy clusters.
#
# The normal path was always GitOps and is now the only path: build the engine
# images on the build server, pin {engine version, bundle digest, client
# digest} in ONE overlay (deploy/k8s/overlays/<env>), merge -> ArgoCD
# reconciles. Rollback is `git revert` on the overlay. See
# docs/public/operate/deploy-bundle-runbook.md and
# docs/public/operate/deployment-strategy.md.
#
# The break-glass path it replaced could never complete a real deploy anyway:
# the cockpit's in-process engine carried no database, so every DB-backed step
# reported BLOCKED (owner-gated). Removing it deletes a path, not a capability.

# ---------------------------------------------------------------------------
# Utility targets
# ---------------------------------------------------------------------------

##@ Utility
.PHONY: clean version help help-check

## Remove build artifacts
clean:
	rm -rf $(BIN_DIR)/ coverage.out

## Print the current version
version:
	@echo $(VERSION)

## Show all available targets (auto-generated from the '##' doc comments -- never drifts)
help:
	@bash scripts/make/help.sh

## Drift guard: fail if any target lacks a '## ' doc comment (also run by `make test`)
help-check:
	@bash scripts/make/help.sh --check && echo "OK: every Makefile target is documented"
