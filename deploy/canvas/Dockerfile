# Build from the repository root.
FROM node:22-bookworm-slim@sha256:43ac6c60b8f89723f746e8a92ce91abd5017e627ce1ddfe4238355d3a30b772c AS build
WORKDIR /src
COPY sdk/ts sdk/ts
COPY clients/os clients/os
COPY brand brand
COPY scripts/os scripts/os
COPY test/proving/goals/catalog.json test/proving/goals/matrix.json test/proving/goals/
COPY integrations/library/file_kinds.json integrations/library/
RUN --mount=type=cache,target=/root/.npm,sharing=locked bash scripts/os/build.sh install && npm --prefix clients/os run build:contour

FROM caddy:2.11.9-alpine
COPY deploy/canvas/Caddyfile /etc/caddy/Caddyfile
COPY --from=build /src/clients/os/dist-contour/ /srv/canvas/
