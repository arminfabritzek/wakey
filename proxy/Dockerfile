# Build stage runs on the build host's architecture and cross-compiles,
# so multi-arch images need no emulation. Base images are pinned by digest.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod *.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/wakey-proxy .

# Final image: static binary only. No shell, no package manager, runs as
# the distroless "nonroot" user (65532) and writes nothing to disk, so it
# works with a read-only root filesystem.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/wakey-proxy /wakey-proxy
USER 65532:65532
# The health check binds LISTEN_ADDR instead of connecting to it, so it
# never wakes the target.
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD ["/wakey-proxy", "-healthcheck"]
ENTRYPOINT ["/wakey-proxy"]
