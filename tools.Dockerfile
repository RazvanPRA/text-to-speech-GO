# Dev/CI toolbox: Go + gcc (for -race and cgo) + golangci-lint.
FROM golangci/golangci-lint:v2.15.0 AS lint

FROM golang:1.26.11-bookworm
COPY --from=lint /usr/bin/golangci-lint /usr/local/bin/golangci-lint
ENV CGO_ENABLED=1 GOFLAGS=-buildvcs=false
WORKDIR /src
