# Build from the repository root.
FROM node:22-bookworm-slim@sha256:43ac6c60b8f89723f746e8a92ce91abd5017e627ce1ddfe4238355d3a30b772c AS build
WORKDIR /src
COPY sdk/ts sdk/ts
RUN --mount=type=cache,target=/root/.npm,sharing=locked npm --prefix sdk/ts ci && npm --prefix sdk/ts run build
COPY clients/meli clients/meli
RUN --mount=type=cache,target=/root/.npm,sharing=locked npm --prefix clients/meli ci && npm --prefix clients/meli run build

FROM caddy:2.11.9-alpine
COPY deploy/meli/Caddyfile /etc/caddy/Caddyfile
COPY --from=build /src/clients/meli/dist/ /srv/meli/
