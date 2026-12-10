# syntax=docker/dockerfile:1

ARG GO_VERSION=1.27.4

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS builder

WORKDIR /src

ENV CGO_ENABLED=0 \
    GOFLAGS=-trimpath

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev

COPY cmd ./cmd
COPY internal ./internal
COPY docs ./docs

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
        -ldflags="-s -w -X github.com/sandesh-engineering/gatekeeper.git/internal/shared/logger.Version=${VERSION}" \
        -o /out/gatekeeper ./cmd/api && \
    GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
        -ldflags="-s -w" \
        -o /out/healthcheck ./cmd/healthcheck

FROM gcr.io/distroless/static-debian12:nonroot AS runner

COPY --from=builder /out/gatekeeper /gatekeeper
COPY --from=builder /out/healthcheck /healthcheck

ENV APP_ENV=production \
    APP_PORT=8080 \
    GIN_MODE=release

EXPOSE 8080
USER nonroot:nonroot

HEALTHCHECK --interval=15s --timeout=3s --start-period=10s --retries=3 \
    CMD ["/healthcheck"]

ENTRYPOINT ["/gatekeeper"]
