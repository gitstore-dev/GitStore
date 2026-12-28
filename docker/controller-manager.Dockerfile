# syntax=docker/dockerfile:1.7

# Multi-stage build for Controller Manager (Go)
FROM --platform=$BUILDPLATFORM golang:1.27.2-alpine3.23 AS builder
ARG TARGETOS TARGETARCH

RUN apk add --no-cache git

WORKDIR /build/gitstore-controller-manager
ENV GOWORK=off

# Copy go modules manifests
COPY gitstore-controller-manager/go.mod gitstore-controller-manager/go.sum ./
COPY shared/secretmaterial/go.mod /build/shared/secretmaterial/go.mod
COPY shared/observability/go.mod /build/shared/observability/go.mod
COPY shared/translation/go.mod /build/shared/translation/go.mod
COPY shared/lifecycle/go.mod /build/shared/lifecycle/go.mod

# Download dependencies
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

# Copy source code
COPY gitstore-controller-manager/ ./
COPY shared/secretmaterial/ /build/shared/secretmaterial/
COPY shared/observability/ /build/shared/observability/
COPY shared/translation/ /build/shared/translation/
COPY shared/lifecycle/ /build/shared/lifecycle/

# Build application
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /build/controller-manager ./cmd/controller

# Runtime stage
FROM alpine:3.23.3

ARG GIT_REVISION=unknown
LABEL org.opencontainers.image.revision=${GIT_REVISION}

RUN apk --no-cache add ca-certificates

WORKDIR /app

COPY --from=builder /build/controller-manager /app/controller-manager

EXPOSE 5001

CMD ["/app/controller-manager"]
