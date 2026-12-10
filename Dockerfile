# syntax=docker/dockerfile:1

# Base images are pinned by digest (multi-arch index) so a re-pushed tag can't
# change what gets built; Dependabot/Renovate update tag and digest together.

# ---- build ----
# Runs on the build host's architecture and cross-compiles for the target,
# so multi-arch images build without QEMU emulation.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:cf2fc05a29c7c40e7e14c6528ed5ca016d2b82daa1104c8004d9679589c7ed4d AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG TARGETOS TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/blocky-dashboard ./cmd/blocky-dashboard

# ---- runtime ----
# Distroless static: no shell or package manager, runs as uid 65532.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=build /out/blocky-dashboard /blocky-dashboard

# Listen on all interfaces inside the container. Mount a config file and set
# BLOCKY_DASHBOARD_CONFIG, or point at a single Blocky with
# BLOCKY_DASHBOARD_BLOCKY_URL.
ENV BLOCKY_DASHBOARD_LISTEN=:3001
EXPOSE 3001
USER nonroot:nonroot

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/blocky-dashboard", "-healthcheck"]

ENTRYPOINT ["/blocky-dashboard"]
