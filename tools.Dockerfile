# Dev/CI toolbox: Go + gcc (for -race and cgo) + golangci-lint + sqlc + ffmpeg.
FROM golangci/golangci-lint:v2.15.0 AS lint
FROM sqlc/sqlc:1.31.1 AS sqlc

FROM golang:1.26.11-bookworm
# ffmpeg: AAC round-trips in the parity tests (S3) and the AAC encoder tests (S4)
RUN apt-get update \
 && apt-get install -y --no-install-recommends ffmpeg \
 && rm -rf /var/lib/apt/lists/*
COPY --from=lint /usr/bin/golangci-lint /usr/local/bin/golangci-lint
COPY --from=sqlc /workspace/sqlc /usr/local/bin/sqlc
ENV CGO_ENABLED=1 GOFLAGS=-buildvcs=false
WORKDIR /src
