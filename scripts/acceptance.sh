#!/usr/bin/env bash
#
# Repeatable acceptance runner for the room-membership lifecycle work.
#
# Runs the exact toolchain probes from the task contract (repeated), plus the
# real socket.io link tests and the full repository test suite. Every socket
# test uses genuine Socket.IO v3 / Engine.IO v3 connections over WebSocket
# against the real go-socket.io server and the actor event entry — no mocks.
#
# Usage:
#   bash scripts/acceptance.sh            # full acceptance
#   bash scripts/acceptance.sh probes    # only the four contract probes
#   bash scripts/acceptance.sh real      # only the real socket.io link tests
#
set -u

cd "$(dirname "$0")/.." || exit 1
REPO_ROOT="$(pwd)"

# This environment reaches the module mirror via goproxy.cn; keep the default
# from `go env` but fall back to the reachable mirror for fresh shells.
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export GOFLAGS="${GOFLAGS:-}"

GREEN='\033[0;32m'
RED='\033[0;31m'
YELLOW='\033[1;33m'
NC='\033[0m'

FAILED=0

run() {
  local name="$1"
  shift

  echo
  echo "=================================================================="
  echo "▶ $name"
  echo "  \$ $*"
  echo "=================================================================="

  if "$@"; then
    echo -e "${GREEN}✔ PASS: $name${NC}"
  else
    echo -e "${RED}✘ FAIL: $name${NC}"
    FAILED=1
  fi
}

MODE="${1:-full}"

if [ "$MODE" = "probes" ] || [ "$MODE" = "full" ]; then
  # A1/A2/A6 + A8 at the actor entry AND the real socket.io link, repeated 5x.
  run "probe A1/A2/A6/A8 TestRoomMembership x5 (actors+controllers)" \
    go test ./actors/... ./controllers/... -run TestRoomMembership -count=5

  # A7: reconnect/old-message race under the race detector, repeated 5x.
  run "probe A7 TestReconnectRace -race x5" \
    go test ./actors/... -run TestReconnectRace -race -count=5

  # A5: P95/P99 latency budgets + benchmark, repeated 3x.
  run "probe A5 TestRoomLatency x3 + BenchRoomEvent" \
    go test ./actors/... -run TestRoomLatency -count=3 -bench=BenchRoomEvent

  # A3/A4: close drain + explicit rejection, repeated 5x.
  run "probe A3/A4 TestRoomShutdownDrain x5" \
    go test ./actors/... -run TestRoomShutdownDrain -count=5
fi

if [ "$MODE" = "real" ] || [ "$MODE" = "full" ]; then
  # Real socket.io connection chain: membership/reconnect fencing + close
  # rejection over genuine WebSocket links, repeated 3x.
  run "real-link TestRoomMembership + TestRoomSocketCloseRejection x3" \
    go test ./controllers/... -run 'TestRoomMembership|TestRoomSocketCloseRejection' -count=3 -v

  # A5 production check: 200 real socket.io members with P95/P99 budgets.
  run "real-link A5 TestRoomSocketLatency200 (200 genuine socket.io clients)" \
    go test ./controllers/... -run '^TestRoomSocketLatency200$' -count=1 -v -timeout 300s
fi

if [ "$MODE" = "full" ]; then
  # Race-enabled correctness/concurrency sweep (budget tests are run without
  # -race by the exact contract probes above, since race instrumentation
  # inflates latency percentiles).
  run "race sweep actors lifecycle tests" \
    go test -race ./actors/... -run 'TestRoomMembership|TestReconnectRace|TestRoomShutdownDrain' -count=1 -timeout 300s

  run "race sweep controllers real-link lifecycle tests" \
    go test -race ./controllers/... -run 'TestRoomMembership|TestRoomSocketCloseRejection|TestController' -count=1 -timeout 300s

  # Whole repository test suite (models, helpers, views, ...), no race so
  # the latency budget assertions stay meaningful.
  run "full repository go test ./..." \
    go test ./... -count=1 -timeout 300s

  # Build the demo server and client to prove the standalone entry points compile.
  run "build cmd/roomserver + cmd/roomclient" \
    go build ./cmd/roomserver ./cmd/roomclient
fi

echo
echo "=================================================================="
if [ "$FAILED" -eq 0 ]; then
  echo -e "${GREEN}ACCEPTANCE RUN COMPLETED: ALL STAGES PASSED${NC}"
else
  echo -e "${RED}ACCEPTANCE RUN COMPLETED WITH FAILURES${NC}"
fi
echo "Repo: $REPO_ROOT"
echo "=================================================================="

exit "$FAILED"
