# whisper.cpp server (Etapa 2b) — compilado a partir do código, no próprio Mac (evita o SIGILL das
# imagens pré-compiladas arm64). Modelo small q5_1 incluído e verificado por sha256.
# Sem rede para fora em funcionamento: só escuta na rede interna do compose.
ARG WHISPER_REF=v1.9.6

FROM debian:bookworm-slim AS build
ARG WHISPER_REF
RUN apt-get update && apt-get install -y --no-install-recommends build-essential cmake git ca-certificates curl && rm -rf /var/lib/apt/lists/*
WORKDIR /src
RUN git clone --depth 1 --branch ${WHISPER_REF} https://github.com/ggml-org/whisper.cpp .
RUN cmake -B build -DCMAKE_BUILD_TYPE=Release -DGGML_NATIVE=OFF -DBUILD_SHARED_LIBS=OFF -DWHISPER_BUILD_TESTS=OFF \
    && cmake --build build -j"$(nproc)" --target whisper-server
ARG MODEL=ggml-small-q5_1.bin
ARG MODEL_SHA256=ae85e4a935d7a567bd102fe55afc16bb595bdb618e11b2fc7591bc08120411bb
RUN curl -fsSL -o /model.bin "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/${MODEL}" \
    && echo "${MODEL_SHA256}  /model.bin" | sha256sum -c -

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg ca-certificates curl && rm -rf /var/lib/apt/lists/* \
    && useradd -u 10002 -r -s /usr/sbin/nologin whisper
COPY --from=build /src/build/bin/whisper-server /usr/local/bin/whisper-server
COPY --from=build /model.bin /models/ggml-small-q5_1.bin
USER whisper
WORKDIR /tmp
EXPOSE 8080
HEALTHCHECK --interval=60s --timeout=5s --start-period=60s CMD curl -fsS http://127.0.0.1:8080/ >/dev/null || exit 1
ENTRYPOINT ["whisper-server", "--host", "0.0.0.0", "--port", "8080", "-m", "/models/ggml-small-q5_1.bin", "-l", "pt", "--convert", "--tmp-dir", "/tmp"]
CMD ["-t", "4"]
