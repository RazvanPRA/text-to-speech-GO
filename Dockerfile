# syntax=docker/dockerfile:1.7
# abook-voice-server: cgo build stage + slim runtime.

ARG GO_VERSION=1.26
FROM golang:${GO_VERSION}-bookworm AS build
WORKDIR /src
ENV CGO_ENABLED=1 GOFLAGS=-trimpath
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go build -ldflags "-s -w -X main.version=${VERSION}" -o /out/abook-voice ./cmd/abook-voice \
 && lib="$(go list -m -f '{{.Dir}}' github.com/k2-fsa/sherpa-onnx-go-linux)/lib/x86_64-unknown-linux-gnu" \
 && mkdir -p /out/lib \
 && cp "$lib/libsherpa-onnx-c-api.so" "$lib/libonnxruntime.so" /out/lib/

FROM debian:bookworm-slim AS runtime
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates tzdata ffmpeg \
 && apt-get clean && rm -rf /var/lib/apt/lists/* \
 && groupadd --system --gid 10001 abook \
 && useradd --system --uid 10001 --gid abook --home /data abook \
 && mkdir -p /data/models /data/audio /app/configs \
 && chown -R abook:abook /data
COPY --from=build /out/lib/ /opt/sherpa-onnx/lib/
COPY --from=build /out/abook-voice /usr/local/bin/abook-voice
COPY configs/config.example.yaml /app/configs/config.yaml
COPY models/ /app/models/
USER abook
WORKDIR /data
# sherpa-onnx 1.13.8 shared libraries (the binary's rpath points into the build cache)
ENV ABV_CONFIG=/app/configs/config.yaml \
    LD_LIBRARY_PATH=/opt/sherpa-onnx/lib
EXPOSE 7878
HEALTHCHECK --interval=15s --timeout=4s --start-period=120s --retries=3 \
  CMD ["abook-voice", "healthcheck"]
ENTRYPOINT ["abook-voice"]
CMD ["serve"]
