# Gate-client image: acrmemql.azurecr.io/deploy-gate (deployment-v2 #701/#712).
# The deploy-gate-check entrypoint runs the in-cluster deploy gate
# (/readyz + an authenticated service_account-JWT query). Referenced by the Argo
# Rollouts AnalysisTemplate (deploy/rollouts/analysis/deploy-gate.yaml).
#
# Build (from the repo root):
#   docker build -f cmd/deploy-gate-check/Dockerfile -t acrmemql.azurecr.io/deploy-gate:<tag> .
#   # or: az acr build --registry acrmemql --image deploy-gate:<tag> \
#   #        -f cmd/deploy-gate-check/Dockerfile .
# CI emits the resulting @sha256 digest for the release lockfile (releases/).
FROM golang:1.27.4@sha256:08bcb99a38f85a265f9a93d1d3323e2440eec333380f3ea26ee0dec9264bb41c AS build
WORKDIR /src
COPY go.mod go.sum ./
# The `wire` tier is a set of NESTED modules the root go.mod `replace`s by
# relative path (memql#3240), and `go mod download` resolves those replaces --
# so their manifests must land in this layer, before `COPY . .`. The `go.*`
# glob is load-bearing: an L0 module has no go.sum and Docker fails a COPY
# whose named source does not exist. Add a line per module as each tier lands.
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
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/deploy-gate-check ./cmd/deploy-gate-check

# Distroless static: ships curl-free; deploy-gate-check does /readyz over Go's
# net/http and the query over gRPC, so no shell/curl is needed.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/deploy-gate-check /usr/local/bin/deploy-gate-check
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/deploy-gate-check"]
