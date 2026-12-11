#!/usr/bin/env bash
#
# acceptance.sh — builds the real service binaries and drives the full
# idempotent-import / observable-reanalysis acceptance suite over genuine
# HTTP and real OS processes.
#
# Topology (all on 127.0.0.1, file storage so no external middleware is
# required):
#
#   authsvc   Kitex RPC on 19002  (issues the JWT the gateway validates)
#   postsvc   Kitex RPC on 19001 + loopback internal HTTP on 19010
#             + in-process reanalysis runner over a durable file store
#   gateway   HTTP on 18080, ABAC-gated /api/v1 surface
#
# Scenarios covered by test/acceptance: duplicate submission, concurrent
# submission, per-item 207 accounting, list visibility, job lifecycle,
# one-way state transitions, and latency SLOs. A separate recovery test
# (acceptance_recovery.sh) covers stop-mid-job -> restart -> resume.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

WORKDIR="$(mktemp -d -t post-analyzer-acceptance-XXXXXX)"
BINDIR="$WORKDIR/bin"
mkdir -p "$BINDIR"
LOGDIR="$WORKDIR/logs"
mkdir -p "$LOGDIR"

GATEWAY_PORT="${GATEWAY_PORT:-18080}"
POSTSVC_RPC_PORT="${POSTSVC_RPC_PORT:-19001}"
AUTHSVC_RPC_PORT="${AUTHSVC_RPC_PORT:-19002}"
INTERNAL_API_PORT="${INTERNAL_API_PORT:-19010}"

export CGO_ENABLED=0
export GOPROXY="${GOPROXY:-https://goproxy.cn,https://goproxy.io,direct}"
export GO111MODULE=on
export DB_TYPE=file
export DB_FILE_PATH="$WORKDIR/posts.json"
export DATA_DIR="$WORKDIR/data"
export ENVIRONMENT=development
export LOG_FORMAT=text
export LOG_LEVEL=error
export RABBITMQ_ENABLED=false
export KAFKA_ENABLED=false
export ROCKETMQ_ENABLED=false
export REDIS_ENABLED=false
export MINIO_ENABLED=false
export TRITON_ENABLED=false
export JWT_SECRET=acceptance-secret
export ADMIN_USERNAME=admin
export ADMIN_PASSWORD=admin123
export JOB_POLL_INTERVAL=100ms
export JOB_HEARTBEAT_INTERVAL=2s
export JOB_STALE_THRESHOLD=5s
# The harness issues hundreds of calls (concurrency bursts, latency
# samples, status polling) from one loopback client; the default
# 100/minute edge limit would reject its own traffic with 429. Lift it
# for the acceptance environment only — production keeps the default.
export RATE_LIMIT_REQUESTS=100000
export RATE_LIMIT_WINDOW=1m
# Windows has no epoll/kqueue, so Kitex's netpoll falls back to its
# gonet transport. Connection multiplexing (RPC_MUX=true, the default)
# installs a netpoll-mux handler that type-asserts a netpoll connection
# and panics on gonet, breaking every RPC. Disable mux for local Windows
# acceptance so client and server both use the plain transport.
export RPC_MUX=false

PIDS=()

log() { printf '\n[acceptance] %s\n' "$*"; }

cleanup() {
  log "cleaning up"
  for pid in "${PIDS[@]:-}"; do
    if kill -0 "$pid" 2>/dev/null; then
      kill -TERM "$pid" 2>/dev/null || true
    fi
  done
  # Give processes a moment to exit, then force.
  sleep 1
  for pid in "${PIDS[@]:-}"; do
    kill -KILL "$pid" 2>/dev/null || true
  done
  if [[ "${KEEP_WORKDIR:-0}" != "1" ]]; then
    rm -rf "$WORKDIR"
  else
    log "workdir preserved at $WORKDIR"
  fi
}
trap cleanup EXIT

wait_for_tcp() {
  local host="$1" port="$2" timeout_s="${3:-30}"
  local deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    if (exec 3<>"/dev/tcp/$host/$port") 2>/dev/null; then
      exec 3>&- 3<&- || true
      return 0
    fi
    sleep 0.3
  done
  echo "timeout waiting for $host:$port" >&2
  return 1
}

wait_for_http() {
  local url="$1" timeout_s="${2:-30}"
  local deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    if curl -fsS "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.3
  done
  echo "timeout waiting for HTTP $url" >&2
  return 1
}

log "building binaries into $BINDIR"
# retry_build tolerates transient linker/resource failures on heavily
# loaded build machines (the observed symptom is link.exe exiting non-zero
# with no diagnostic under concurrent memory pressure). A real compile
# error fails deterministically and is not helped by retrying, so the
# bounded retry only masks the flaky-environment case.
retry_build() {
  local out="$1" pkg="$2" attempt
  for attempt in 1 2 3; do
    if go build -o "$out" "$pkg"; then
      return 0
    fi
    log "build attempt $attempt failed for $pkg, retrying after brief pause"
    sleep 3
  done
  echo "fatal: could not build $pkg after 3 attempts" >&2
  return 1
}
retry_build "$BINDIR/postsvc.exe"     ./cmd/postsvc
retry_build "$BINDIR/authsvc.exe"    ./cmd/authsvc
retry_build "$BINDIR/gateway.exe"    ./cmd/gateway
retry_build "$BINDIR/acceptance.exe" ./test/acceptance

log "starting authsvc on :$AUTHSVC_RPC_PORT"
AUTHSVC_ADDR="127.0.0.1:$AUTHSVC_RPC_PORT" \
METRICS_PORT=19102 \
"$BINDIR/authsvc.exe" >"$LOGDIR/authsvc.log" 2>&1 &
PIDS+=("$!")

log "starting postsvc (RPC :$POSTSVC_RPC_PORT, internal HTTP :$INTERNAL_API_PORT)"
POSTSVC_ADDR="127.0.0.1:$POSTSVC_RPC_PORT" \
INTERNAL_API_ADDR="127.0.0.1:$INTERNAL_API_PORT" \
METRICS_PORT=19101 \
"$BINDIR/postsvc.exe" >"$LOGDIR/postsvc.log" 2>&1 &
PIDS+=("$!")

wait_for_tcp 127.0.0.1 "$AUTHSVC_RPC_PORT"
wait_for_tcp 127.0.0.1 "$POSTSVC_RPC_PORT"
wait_for_http "http://127.0.0.1:$INTERNAL_API_PORT/internal/v1/health"

log "starting gateway on :$GATEWAY_PORT"
PORT="$GATEWAY_PORT" HOST=127.0.0.1 \
POSTSVC_ADDR="127.0.0.1:$POSTSVC_RPC_PORT" \
AUTHSVC_ADDR="127.0.0.1:$AUTHSVC_RPC_PORT" \
INTERNAL_API_ADDR="127.0.0.1:$INTERNAL_API_PORT" \
METRICS_PORT=19103 \
"$BINDIR/gateway.exe" serve >"$LOGDIR/gateway.log" 2>&1 &
PIDS+=("$!")

wait_for_http "http://127.0.0.1:$GATEWAY_PORT/health"
log "all services are up; running acceptance scenarios"

GATEWAY_BASE_URL="http://127.0.0.1:$GATEWAY_PORT" \
ADMIN_USERNAME=admin ADMIN_PASSWORD=admin123 \
"$BINDIR/acceptance.exe"
rc=$?

log "service logs are in $LOGDIR"
if [[ "$rc" -ne 0 ]]; then
  echo "---- postsvc.log (tail) ----" >&2
  tail -n 40 "$LOGDIR/postsvc.log" >&2 || true
  echo "---- gateway.log (tail) ----" >&2
  tail -n 40 "$LOGDIR/gateway.log" >&2 || true
fi
exit "$rc"
