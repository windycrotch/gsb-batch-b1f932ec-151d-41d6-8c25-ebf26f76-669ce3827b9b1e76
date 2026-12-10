FROM golang:1.25-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

ARG VERSION=0.2.0
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o /out/gographctx ./cmd/gographctx

FROM alpine:3.21

RUN adduser -D -u 10001 -h /home/ggctx ggctx \
    && mkdir -p /workspace \
    && chown ggctx:ggctx /workspace

COPY --from=builder /out/gographctx /usr/local/bin/gographctx

USER ggctx
WORKDIR /workspace

ENTRYPOINT ["gographctx"]
CMD ["serve", "."]
