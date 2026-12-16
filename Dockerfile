# syntax=docker/dockerfile:1.7
# Multi-stage, multi-arch (arm64 on the Apple Silicon host; amd64 in CI/Linux). Pure Go binary (CGO off,
# modernc.org/sqlite driver) → distroless image without a shell. No secret goes into the image.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/wa-mcp ./cmd/wa-mcp
# Mount points owned by 10001 (the named volume inherits the owner on first creation)
RUN mkdir -p /out/data/db /out/data/media /out/data/raw /out/data/snapshots /out/data/uploads /out/data/pair /out/data/control \
    && chown -R 10001:10001 /out/data && chmod 0700 /out/data/db

# Stage 4b: static ffmpeg/ffprobe (libopus, libx264, aac) for voice notes, video and thumbnails.
FROM mwader/static-ffmpeg:7.1 AS ffmpeg

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=ffmpeg /ffmpeg /ffprobe /usr/local/bin/
COPY --from=build /out/wa-mcp /wa-mcp
COPY --from=build --chown=10001:10001 /out/data /data
USER 10001:10001
EXPOSE 8080 8081
HEALTHCHECK --interval=30s --timeout=5s --retries=3 CMD ["/wa-mcp", "healthcheck"]
ENTRYPOINT ["/wa-mcp"]
CMD ["run"]
