# syntax=docker/dockerfile:1.7
# Multi-stage, multi-arch (arm64 no Mac Mini; amd64 na CI/Linux). Binário Go puro (CGO off,
# driver modernc.org/sqlite) → imagem distroless sem shell. Nenhum segredo entra na imagem.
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
# Pontos de montagem com dono 10001 (o volume nomeado herda o dono na 1.ª criação)
RUN mkdir -p /out/data/db /out/data/media /out/data/raw /out/data/snapshots /out/data/uploads /out/data/pair /out/data/control \
    && chown -R 10001:10001 /out/data && chmod 0700 /out/data/db

# Etapa 4b: ffmpeg/ffprobe estáticos (libopus, libx264, aac) para notas de voz, vídeo e miniaturas.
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
