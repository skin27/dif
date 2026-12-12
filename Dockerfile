# syntax=docker/dockerfile:1

# The DIF runtime: one static binary in a scratch image (CA roots, UID 65532,
# /data, entrypoint /dif). Build from the repository root:
#
#   docker build -t dif:dev .
#
# Multi-platform builds cross-compile instead of emulating, so they are fast:
#
#   docker buildx build --platform linux/amd64,linux/arm64 --build-arg VERSION=0.1.0 .
#
# Pin the base image by digest before production.

ARG GO_VERSION=1.27.1
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api ./api
COPY cli ./cli
COPY cmd ./cmd
COPY engine ./engine
COPY flows ./flows
COPY internal ./internal
COPY keystore ./keystore
COPY message ./message
COPY steps ./steps
ARG TARGETOS TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X dif/cli.Version=${VERSION}" -o /out/dif ./cmd/dif

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/skin27/dif" \
      org.opencontainers.image.description="DIF, the Data Integration Framework: an integration runtime for DIL flows"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/dif /dif
USER 65532:65532
WORKDIR /data
STOPSIGNAL SIGTERM
ENTRYPOINT ["/dif"]
CMD ["run"]
