# Postbox: two static binaries, the web mail server with the frontend embedded and the mail MCP
# server (run with --entrypoint postbox-mcp). Build context is the repository root.
# Both build stages run on the builder's own platform; Go cross-compiles, so a multi-platform
# build never runs a toolchain under emulation.
FROM --platform=$BUILDPLATFORM node:26-trixie-slim@sha256:a74d637856659a6f5bb7e8e815a0c9c0be1901711ae0d0279c1e8a53e8d0c27e AS web
WORKDIR /src/web
# Keep in step with "packageManager" in web/package.json.
RUN npm install --global pnpm@10.28.0
COPY web/package.json web/pnpm-lock.yaml ./
RUN --mount=type=cache,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm run build

FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS build
ARG TARGETOS TARGETARCH
# Empty for a release. The test stack sets "citest", which adds endpoints only tests may have.
ARG GO_TAGS=""
WORKDIR /src
COPY go.mod go.sum* ./
# go.mod replaces go-message and go-imap with these copies, which go mod download must find.
COPY third_party/ ./third_party/
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
# CGO off: the result needs no libc, which is what lets the final image be distroless.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH CGO_ENABLED=0 \
    go build -trimpath -ldflags="-s -w" -tags="$GO_TAGS" -o /out/ ./cmd/postbox ./cmd/postbox-mcp ./cmd/postbox-triage
# The final image has no shell to create the default state directory with.
RUN mkdir -p /out/data/postbox

# Distroless publishes no version tags, so the digest is the pin. Runs as uid 65532.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/postbox /out/postbox-mcp /out/postbox-triage /usr/local/bin/
# Owned by the runtime user, so a new named volume mounted here starts out writable.
COPY --from=build --chown=65532:65532 /out/data /data
EXPOSE 8080
ENTRYPOINT ["postbox"]
CMD ["serve"]
