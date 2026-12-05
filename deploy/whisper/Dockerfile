# Etapa 2b — ESBOÇO (ainda não construído/testado). whisper.cpp server, CPU arm64 (NEON),
# modelo ggml-small q5_1 (~190 MB), língua pt. Sem acesso à Internet em runtime (rede interna).
# Decisão: whisper.cpp > faster-whisper em arm64 dentro do Docker do Mac (sem Metal/GPU no
# contentor; whisper.cpp tem NEON otimizado, binário C++ pequeno, sem Python/CTranslate2).
FROM debian:bookworm-slim AS build
ARG WHISPER_CPP_REF=v1.8.2
ARG MODEL=small-q5_1
RUN apt-get update && apt-get install -y --no-install-recommends build-essential cmake git ca-certificates curl && rm -rf /var/lib/apt/lists/*
RUN git clone --depth 1 --branch ${WHISPER_CPP_REF} https://github.com/ggml-org/whisper.cpp /w
WORKDIR /w
RUN cmake -B build -DWHISPER_BUILD_SERVER=ON -DGGML_NATIVE=OFF && cmake --build build -j --config Release --target whisper-server
RUN ./models/download-ggml-model.sh ${MODEL} /models

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends libgomp1 ffmpeg && rm -rf /var/lib/apt/lists/*
COPY --from=build /w/build/bin/whisper-server /usr/local/bin/whisper-server
COPY --from=build /models /models
USER 10002:10002
EXPOSE 8080
ENTRYPOINT ["whisper-server", "--host", "0.0.0.0", "--port", "8080", "-m", "/models/ggml-small-q5_1.bin", "-l", "pt", "--convert"]
