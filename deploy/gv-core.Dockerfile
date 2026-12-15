# Multi-stage build for gv-core. Modules are downloaded from the proxy
# (override: docker build --build-arg GOPROXY=...). The repo does not
# commit vendor/, so a fresh clone builds as-is.

FROM golang:1.26-alpine AS build
ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 go build -o /out/gvos-core ./cmd/gvos-core

FROM alpine:3.19
# Spike: root for the TLS bind-mount permission; production uses
# secrets (k8s secret / docker secret) with an unprivileged user.
COPY --from=build /out/gvos-core /usr/local/bin/gvos-core
EXPOSE 8080
ENTRYPOINT ["gvos-core"]
