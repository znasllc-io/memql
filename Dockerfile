# syntax=docker/dockerfile:1

# SPA_DIST_STAGE selects which stage the runtime copies the built-in platform
# sites from (memql#3314): the MemQL OS shell and, since memql#5518, the VS
# Code landing page. It is a GLOBAL ARG -- declared before the first FROM --
# because that is the only scope a `FROM ${VAR}` line can read.
#
# It was PORTAL_DIST_STAGE and its stages were portal-build / portal-skip /
# portal-dist until epic memql#4984 retired the portal. The mechanism did not
# change: the stage always built BOTH bundles, so the names outlived the thing
# they named, and renaming beats leaving a `portal-build` stage that builds no
# portal. The stage builds two bundles again now -- every site the platform
# ships built-in -- and there is still exactly one selector, because the edge
# is the only node that serves any of them.
#
# WHY A STAGE SELECTOR RATHER THAN AN UNCONDITIONAL COPY
#
# Only the edge serves hosted sites (component/edge; the OS is a site row whose
# bundleRef is file:///app/os, memql#4705, and the VS Code page is one whose
# bundleRef is file:///app/vscode-site). A Dockerfile has no conditional
# COPY, so the alternatives were: build the sites in every node image (a Node
# toolchain + npm install + vite build on all seven, for bytes six of them
# never serve), or add a second runtime target and duplicate the runtime
# stage. Naming the SOURCE stage instead costs one indirection and leaves
# both runtime stages identical for every node type.
#
# BuildKit only builds stages that are actually referenced, so the default --
# spa-skip, two empty directories -- means a non-edge build never pulls the
# Node image and never runs npm. Its cost is one `mkdir` on a stage that was
# already built.
#
#   docker build --build-arg SPA_DIST_STAGE=spa-build ...   # with the SPA
#   docker build ...                                        # without (default)
#
# scripts/lib/engine_build_args.sh sets it for the edge on the local path;
# .github/workflows/build-engine-images.yml sets it for the release build.
# Those two are the only callers, and both are asserted by
# scripts/ci/spa_image_wiring_test.go.
ARG SPA_DIST_STAGE=spa-skip

# Source topology is an ignored verification output, not an image input.
# Native go-checks generates it strictly; role images need only platform.graph.
FROM golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS builder

WORKDIR /app

COPY go.mod go.sum ./
# The `wire` tier is a set of NESTED modules that the root go.mod `replace`s by
# relative path (memql#3240). `go mod download` resolves those replaces, so the
# nested go.mod/go.sum must exist in this layer -- `COPY . .` below is far too
# late, and without these three lines the dependency-cache layer fails with
# "reading component/bus/gen/go.mod: no such file or directory".
#
# Manifests only, deliberately: copying the sources here would defeat the
# layer-caching this split-COPY exists for. The `go.*` glob is load-bearing --
# an L0 module with no external dependencies has NO go.sum, and Docker fails a
# COPY whose named source does not exist. Add a line per module as each tier
# lands (#3242..#3244).
COPY cockpit/go.* ./cockpit/
COPY component/accountexport/go.* ./component/accountexport/
COPY component/actions/go.* ./component/actions/
COPY component/architecture/go.* ./component/architecture/
COPY component/auth/go.* ./component/auth/
COPY component/automations/go.* ./component/automations/
COPY component/bus/go.* ./component/bus/
COPY component/bus/gen/go.* ./component/bus/gen/
COPY component/calls/go.* ./component/calls/
COPY component/compose/go.* ./component/compose/
COPY component/config/go.* ./component/config/
COPY component/database/go.* ./component/database/
COPY component/deploycontrol/go.* ./component/deploycontrol/
COPY component/events/go.* ./component/events/
COPY component/fileprocessor/go.* ./component/fileprocessor/
COPY component/frontdoor/go.* ./component/frontdoor/
COPY component/envregistry/go.* ./component/envregistry/
COPY component/grpc/go.* ./component/grpc/
COPY component/grpc/gen/go.* ./component/grpc/gen/
COPY component/healing/go.* ./component/healing/
COPY component/identity/go.* ./component/identity/
COPY component/identity/admin/go.* ./component/identity/admin/
COPY component/inbound/go.* ./component/inbound/
COPY component/language/go.* ./component/language/
COPY component/language/annotations/go.* ./component/language/annotations/
COPY component/language/ast/go.* ./component/language/ast/
COPY component/language/dslclause/go.* ./component/language/dslclause/
COPY component/utcp/go.* ./component/utcp/
COPY component/memql/go.* ./component/memql/
COPY component/metadata/go.* ./component/metadata/
COPY component/metrics/go.* ./component/metrics/
COPY component/node/go.* ./component/node/
COPY component/node/gen/go.* ./component/node/gen/
COPY component/observe/go.* ./component/observe/
COPY component/outbound/go.* ./component/outbound/
COPY component/planner/go.* ./component/planner/
COPY component/pipelines/go.* ./component/pipelines/
COPY component/procedure/go.* ./component/procedure/
COPY component/provenance/go.* ./component/provenance/
COPY component/retention/go.* ./component/retention/
COPY component/router/go.* ./component/router/
COPY component/safety/go.* ./component/safety/
COPY component/secret/go.* ./component/secret/
COPY component/server/go.* ./component/server/
COPY component/service/go.* ./component/service/
COPY component/skills/go.* ./component/skills/
COPY component/work/go.* ./component/work/
COPY component/worker/go.* ./component/worker/
COPY component/workjournal/go.* ./component/workjournal/
COPY core/go.* ./core/
COPY docs/go.* ./docs/
COPY dsl/go.* ./dsl/
COPY integrations/go.* ./integrations/
COPY integrations/email/go.* ./integrations/email/
COPY integrations/openai/go.* ./integrations/openai/
COPY integrations/stt/go.* ./integrations/stt/
# BuildKit cache mounts (build-speed #1506): the module cache (/go/pkg/mod)
# and the Go build cache (/root/.cache/go-build) persist across builds, so a
# rebuild of an unchanged tree reuses downloaded modules + already-compiled
# packages instead of redoing both from scratch. Every `go` step below mounts
# the SAME two caches -- the modules fetched here must stay visible to the
# templ-generate + go-build steps, and cache mounts are unmounted after each
# RUN (they are NOT baked into an image layer), so a step without the mount
# would re-download. Requires BuildKit (docker buildx / DOCKER_BUILDKIT=1;
# `az acr build` runs BuildKit when the Dockerfile uses mount syntax).
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download

# Pre-fetch the pinned standalone Tailwind binary into the exact path
# scripts/identity/build-css.sh probes (bin/tools is dockerignored, so the
# source COPY below never clobbers it). Doing this BEFORE the source copy
# keeps the ~100MB download reusable across nodes and source edits when the
# dependencies and tool version are unchanged. Previously source changes
# downloaded it concurrently across builder stages; one TLS hiccup killed the
# whole cluster build (memql#1351). TAILWIND_VERSION must equal the script's
# pin, and scripts/identity/build_css_test.go fails when it does not. The
# script uses a pre-fetched copy only at its pin and downloads the pin over
# any other (with retries), so a missed bump downloads it again in every build.
# A cold local build received only 94.5MB of the 112MB release before the 600s
# cutoff; each retry starts over. Allow 20 minutes per attempt for a slow link,
# while retaining the connection and stalled-transfer limits below.
ARG TAILWIND_VERSION=v4.1.11
RUN set -e; \
    case "$(uname -m)" in \
        x86_64) platform=linux-x64 ;; \
        aarch64|arm64) platform=linux-arm64 ;; \
        *) echo "unsupported arch $(uname -m)" >&2; exit 1 ;; \
    esac; \
    mkdir -p bin/tools; \
    curl -sSL --fail --connect-timeout 30 --speed-limit 1024 --speed-time 30 --max-time 1200 \
        --retry 5 --retry-all-errors --retry-delay 2 \
        -o "bin/tools/tailwindcss-${platform}" \
        "https://github.com/tailwindlabs/tailwindcss/releases/download/${TAILWIND_VERSION}/tailwindcss-${platform}"; \
    chmod +x "bin/tools/tailwindcss-${platform}"

COPY . .

# Keep per-build arguments below the reusable downloads: every following RUN
# inherits ARG values into its cache key, even if the command never reads them.
# Different node types and commit stamps must share the Go and Tailwind layers.
#
# BUILD_TAGS controls which node type binary is compiled.
# Defaults to empty (BFF -- the default node type).
#
# Usage:
#   docker build .                                    # bff (default)
#   docker build --build-arg BUILD_TAGS=bff .         # bff (explicit)
#   docker build --build-arg BUILD_TAGS=agent .       # agent
#   docker build --build-arg BUILD_TAGS=planner .     # planner
#   docker build --build-arg BUILD_TAGS=edge --build-arg SPA_DIST_STAGE=spa-build .   # edge (serves hosted sites, the OS shell among them)
ARG BUILD_TAGS=""

# Operators may bound compiler parallelism and memory on a shared build pool.
# Unset arguments preserve Go's defaults for local development.
ARG GOFLAGS
ARG GOMEMLIMIT
ARG GOGC

# BUILD_TAGS must name a node type this tree actually builds (memql#5057).
#
# THE CHECK ASKS THE TREE, NOT A LIST. `app/build_<type>.go` is what makes a tag
# select a node type, so the files ARE the closed set and this cannot become a
# sixth copy of it that drifts from the other five.
#
# WHY IT IS NEEDED AT ALL. `app/build_default.go` claims every tag combination
# the named types do not:
#
#   //go:build !agent && !planner && !bff && !identity && !workbench && !utcp && !edge
#
# That is a DENY list of live node types, so retiring one is precisely the edit
# that widens what `default` absorbs. Deleting `app/build_voice.go` did not make
# `--build-arg BUILD_TAGS=voice` an error; it made it a spelling of the BFF
# build. The image compiled, imported, and carried the retired name, and the
# only reason it was ever noticed was an unrelated stage deleted in the same
# batch of commits.
#
# An EMPTY BUILD_TAGS is the default build and stays legal -- that is the bff,
# and the loop below has nothing to iterate. `default` itself is refused: it is
# a file name here, never a node type.
#
# Placed before templ/Tailwind so a bad tag fails in a second rather than after
# the asset steps.
RUN set -e; \
    for tag in $(printf '%s' "${BUILD_TAGS}" | tr ', ' '\n\n'); do \
        [ -n "$tag" ] || continue; \
        if [ "$tag" = "default" ] || [ ! -f "app/build_${tag}.go" ]; then \
            echo "ERROR: BUILD_TAGS names '${tag}', which is not a node type this tree builds." >&2; \
            echo "       It would have compiled as the DEFAULT (bff) binary under that name." >&2; \
            echo "       Node types with a build file in app/:" >&2; \
            ls app/build_*.go \
                | sed -e 's|^app/build_||' -e 's|\.go$||' \
                | grep -v -e '^default$' -e '_test$' \
                | sed 's|^|         |' >&2; \
            exit 1; \
        fi; \
    done

# Generate the identity web assets BEFORE compiling so the identity binary
# (BUILD_TAGS=identity) embeds them via //go:embed in component/identity/web:
#   1. templ -> component/identity/web/templ/*_templ.go
#   2. Tailwind -> component/identity/web/static/app.css  (gitignored, generated)
# This Dockerfile once lacked these steps while docker/memql.Dockerfile, since
# retired, had them, so identity images shipped WITHOUT app.css ->
# /static/app.css 404 -> unstyled login page. Cheap (a few seconds) for
# non-identity node builds; kept unconditional so every node type builds the
# same way.
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    go run github.com/a-h/templ/cmd/templ generate -path component/identity/web/templ
RUN bash scripts/identity/build-css.sh

# MEMQL_RELEASE is the release tag this image is being cut at -- e.g. "v0.18.1".
# It is linked into the binary (core/buildinfo) and is the ONLY way a node can
# learn which release it is, so a node reports "dev" when this is unset
# (memql#3998).
#
# Set it ONLY when the build genuinely is a release: build-engine-images.yml
# passes the release tag it was dispatched with, and release.sh passes its
# --version. `make dev` deliberately does not, because a laptop build off a
# branch is not a release and must not name one -- a version a client believes
# and cannot verify is worse than one it knows it cannot compare.
ARG MEMQL_RELEASE=""

# MEMQL_COMMIT is the git revision this image was built from. It is linked into
# the binary beside MEMQL_RELEASE and logged at boot (memql#4486).
#
# It is a SEPARATE fact from the release, and the reason is specific to how this
# repository cuts releases: a tag's image pins are written BEFORE that tag's own
# images exist, so an instance declaring ENGINE_REF=v0.19.6 legitimately runs
# 0.19.5 binaries. "We are on v0.19.6" is then a statement about MANIFESTS that
# every reader hears as a statement about CODE. The revision is the one value
# that settles which source is executing.
#
# A Docker build context carries no .git, so the toolchain cannot stamp this
# itself -- inside an image build this ARG is the only source there is.
# build-engine-images.yml passes github.sha.
ARG MEMQL_COMMIT=""

# The release goes into the BINARY, via the linker, and nowhere else
# (memql#3998). What used to be here instead was:
#
#   RUN prefix=$(head -n1 VERSION | cut -d- -f1) && \
#       echo "${prefix:-0.0.0}-$(date +%s)" > VERSION
#
# -- which read a checked-in file that had said 0.15.0 at every tag since
# v0.16.1 and wrote back `0.15.0-<epoch>`, a form VERSIONING.md forbids in as
# many words ("No -<epoch> suffixes"). Every released image therefore shipped a
# version that was release-shaped, unrelated to the release it was cut at, and
# freshly re-stamped on each build so it looked deliberate. The binary no longer
# reads a VERSION file at all, so neither runtime stage copies one.
#
# Every node type is CGO-free and keeps -ldflags="-s -w" for a stripped static
# binary. The healthcheck takes no release stamp, because it is a probe that
# never introduces itself to a client.
#
# GOARCH follows TARGETARCH (the BuildKit-provided target-platform arch) rather
# than a hardcoded amd64, so an image built on an Apple-Silicon dev machine is
# an arm64 image and one built by the build server is amd64. Defaults to amd64
# if TARGETARCH is somehow unset (preserves the prior behaviour).
ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH:-amd64} go build -tags "${BUILD_TAGS}" -ldflags="-s -w -X github.com/znasllc-io/memql/core/buildinfo.release=${MEMQL_RELEASE} -X github.com/znasllc-io/memql/core/buildinfo.commit=${MEMQL_COMMIT}" -o /app/bin/memql .
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH:-amd64} go build -ldflags="-s -w" -o /app/bin/healthcheck ./cmd/healthcheck
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH:-amd64} go build -ldflags="-s -w" -o /app/bin/installation-source ./cmd/installation-source

# --- MemQL OS shell SPA (memql#3314) ----------------------------------------
#
# A Node stage, entirely separate from the Go builder: nothing here touches
# the Go toolchain and nothing in the Go stages touches Node. That separation
# is the whole reason the bundle is served from a directory instead of being
# //go:embed'ed (component/edge/doc.go) -- every Go lane in CI, and every
# `go build ./...` on a developer machine, stays Node-free.
#
# bookworm-slim rather than alpine: scripts/os/build.sh is a bash script (per
# the Makefile+shell convention in CLAUDE.md) and alpine ships no bash.
# Builder-only, so image size is irrelevant.
FROM node:22-bookworm-slim@sha256:be979e5523c76fa4d5ca4ebd3099078f220aa47ec39c48ad5b5df9314debd6eb AS spa-build

WORKDIR /src

# Manifests first, sources second: the standard layer-caching split, and it
# matters more here than usual because `npm ci` is the slow step. The `file:`
# dependency's manifest comes along because npm has to resolve it to install
# the shell at all -- a `file:` dep is a linked source tree, not a registry
# tarball.
#
# The OS and hosted editor share the TypeScript SDK. The editor also needs
# ts-viewkit; its source is copied with the extension build inputs below.
COPY clients/os/package.json clients/os/package-lock.json ./clients/os/
COPY sdk/ts/package.json ./sdk/ts/

# The brand tree, which the shell's own stylesheet @imports by relative path
# (`../../../../brand/fonts.css`, memql#4266): the faces are shared with the
# identity pages, so they live at the repo root rather than being copied into
# two clients. That makes it a SOURCE INPUT of this stage, and one that is
# invisible from clients/os alone -- which is why the build went red the first
# release after it landed while every developer machine, building from a full
# checkout, stayed green. Kept first among the source copies because it changes
# less often than any of them.
COPY brand ./brand

COPY sdk/ts ./sdk/ts
COPY clients/os ./clients/os
COPY scripts/os ./scripts/os
# Files and the server use the same extension/MIME classification rules.
COPY integrations/library/file_kinds.json ./integrations/library/file_kinds.json

# Training imports the versioned evaluation catalog and setup from the same
# files used by the operator runner. Include them in the isolated SPA build.
COPY test/proving/goals/catalog.json test/proving/goals/matrix.json ./test/proving/goals/

# The VS Code landing page (editors/vscode/site, memql#5518) is the second
# built-in platform site, served at vscode.<domain> from a seeded site row
# exactly as the OS shell is. Its build is Node stdlib only -- no npm install
# -- but it reads OUTSIDE its own directory, and every tree it reaches into
# has to be in this stage's context or the release cut is the first place the
# build runs without it (the memql#4266 shape, which
# scripts/ci/spa_image_wiring_test.go asserts for both sites): the editor
# themes it generates the code-colour CSS from, the research-desk example it
# renders and offers for download, and brand/, copied above.
COPY LICENSE ./LICENSE
COPY sdk/ts-viewkit ./sdk/ts-viewkit
COPY editors/vscode ./editors/vscode
COPY editors/productivity ./editors/productivity
COPY editors/browser ./editors/browser
COPY examples/research-desk ./examples/research-desk

# The local installer builds this stage on the operator's own connection, so
# its network surface is kept to what the bundles need. @vscode/test-web (an
# editors/vscode devDependency) pulls @playwright/browser-chromium, whose
# install script downloads Chromium, its headless shell and ffmpeg -- some
# 270 MB that no step here runs. The npm cache mount keeps every tarball a
# previous or interrupted build fetched, so a retried install resumes instead
# of downloading the registry again; the scripts retry `npm ci` themselves.
ENV PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1

# The SAME commands `make os-build` and `make vscode-site-build` run, so the
# image bundles and locally built ones cannot diverge in how they were
# produced. Each is moved to a fixed path (/os-dist, /vscode-site-dist) so
# both alternatives of the SPA_DIST_STAGE selector expose the bundles at one
# path each -- the runtime's COPY cannot branch on which stage it resolved to.
# The native builder supplies the pinned release, but the independent Node
# stage must declare it too. An empty development value keeps Vite's package
# fallback; no runtime server version or checkout state is substituted.
ARG MEMQL_RELEASE=""
RUN --mount=type=cache,target=/root/.npm,sharing=locked \
    MEMQL_OS_BUILD="${MEMQL_RELEASE}" bash scripts/os/build.sh build && mv clients/os/dist /os-dist
RUN node editors/vscode/site/build.mjs && mv editors/vscode/site/dist /vscode-site-dist
RUN --mount=type=cache,target=/root/.npm,sharing=locked \
    node editors/browser/build.mjs && mv editors/browser/dist /vscode-site-dist/editor

# spa-skip is the empty alternative the SPA_DIST_STAGE selector resolves to by
# default. Derived FROM builder purely because that stage is already built --
# it contributes two empty directories and pulls no additional image.
FROM builder AS spa-skip
RUN mkdir -p /os-dist /vscode-site-dist

FROM ${SPA_DIST_STAGE} AS spa-dist

# --- Runtime: workbench node -- the only image that RUNS SOMEBODY ELSE'S CODE.
#
# The workbench builds packages (epic memql#4900), and a package's build
# command is `npm ci && npm run build` by default: it needs a Node toolchain,
# a shell, git for a dependency pulled from a repository, and a CA bundle. The
# shared runtime stage has the shell and the CA bundle and neither of the other
# two, so a build would fail with "npm: not found" on a cluster that looked
# correctly configured.
#
# NODE IS COPIED FROM THE PINNED node:22 IMAGE rather than apt-installed, for
# two reasons. Debian 12 ships Node 18, which a growing share of front-end
# toolchains refuse outright -- so apt would deliver a build surface that fails
# on a version nobody chose. And the digest above is already the version this
# repo builds its own SPAs with, so a package building here builds against the
# same toolchain the platform's own bundles do.
#
# THE BUILD USER is the other half of "no cluster credentials in the build's
# environment". component/packages hands the command a CONSTRUCTED environment,
# which covers what the child is given -- and covers nothing about what it can
# go and read. The engine runs as root, so a build running as root could read
# /proc/1/environ and take every secret the pod holds. It runs as uid 10001
# instead, which cannot.
FROM debian:12-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS workbench-runtime

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
        git ca-certificates && \
    rm -rf /var/lib/apt/lists/* && \
    useradd --uid 10001 --create-home --home-dir /home/memql-build --shell /usr/sbin/nologin memql-build && \
    mkdir -p /var/lib/memql/workbenches && \
    chown 10001:10001 /var/lib/memql/workbenches

# The Node toolchain, from the same pinned image the SPA build uses. Both
# are bookworm, so the C library matches and the binaries run as they were
# built.
COPY --from=node:22-bookworm-slim@sha256:be979e5523c76fa4d5ca4ebd3099078f220aa47ec39c48ad5b5df9314debd6eb /usr/local/bin/node /usr/local/bin/node
COPY --from=node:22-bookworm-slim@sha256:be979e5523c76fa4d5ca4ebd3099078f220aa47ec39c48ad5b5df9314debd6eb /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -sf /usr/local/lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm && \
    ln -sf /usr/local/lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx && \
    node --version && npm --version && git --version

WORKDIR /app

COPY --from=builder /app/bin/memql ./memql
COPY --from=builder /app/bin/healthcheck ./healthcheck
# Trusted source collector for isolated Workbench Jobs; it invokes only Git object reads.
COPY --from=builder /app/bin/installation-source ./installation-source
# Same site-bundle copies as every other runtime stage: empty for this node
# type, and present so a stage selector change cannot silently ship an image
# with no bundle directory at all.
COPY --from=spa-dist /os-dist ./os
COPY --from=spa-dist /vscode-site-dist ./vscode-site

EXPOSE 8085 50051

ENTRYPOINT ["./memql"]

# --- Runtime: the default for every node type except the workbench.
#
# gcr.io/distroless/base-debian12: no shell, no package manager, glibc and a CA
# bundle and nothing else. Several places in the tree reason from that fact
# (component/deploycontrol/k8sapi.go, integrations/customdomain/provision.go,
# deploy/k8s/base/custom-domain-rbac.yaml), so it is a property of the image
# rather than an incidental choice.
#
# IT IS LAST IN THE FILE ON PURPOSE. A build with no --target resolves to the
# last stage, and this is the one that should win that race. It used to be a
# CGO/libopus `voice-runtime` stage instead, which is how every released image
# came to be debian-slim while every locally built one was distroless. The
# release workflow now also names `target: runtime` explicitly, so the ordering
# is a second line of defence rather than the mechanism.
FROM gcr.io/distroless/base-debian12@sha256:fabbf1c0c357a3d42550111351daed089b20a2c954df13ee2fcff60602515e84 AS runtime

# Environment variables are injected by Cloud Run via service.yaml
# No ENV block needed here - Cloud Run overrides at the service level

WORKDIR /app

COPY --from=builder /app/bin/memql ./memql
COPY --from=builder /app/bin/healthcheck ./healthcheck
# DSL files (concepts, mutations, queries, specs, automations, prompts,
# providers, shapes, tools, policies) are //go:embed-baked into the
# binary at compile time. The on-disk copy is only needed if
# MEMQL_DSL_PATH is set at runtime to override the embedded tree
# (dev/per-deploy patches). Cloud Run runs from the embedded copy.
#
# The built-in site bundles are the opposite: NEVER embedded, always a
# directory, because embedding one would put a Node build in front of every Go
# build (see component/edge/doc.go). /app/os is the directory the OS site
# seed's bundleRef names (file:///app/os, dsl/platform/seeds.memql,
# memql#4705); /app/vscode-site is what the VS Code landing page's seed names
# (file:///app/vscode-site, memql#5518).
# Empty for every node type except the edge -- a site whose bundle directory
# is missing on disk 404s asset-by-asset rather than failing boot
# (component/edge/handler.go resolves against whatever os.DirFS finds there).
COPY --from=spa-dist /os-dist ./os
COPY --from=spa-dist /vscode-site-dist ./vscode-site

EXPOSE 8085 50051

ENTRYPOINT ["./memql"]
