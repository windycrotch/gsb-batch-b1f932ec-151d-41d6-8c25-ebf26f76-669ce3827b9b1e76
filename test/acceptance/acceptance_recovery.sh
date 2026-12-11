#!/usr/bin/env bash
#
# acceptance_recovery.sh — proves the crash-recovery requirement for
# reanalysis jobs using real processes and real HTTP:
#
#   1. Start the full stack with an artificial per-job delay long enough
#      to SIGTERM postsvc while a job is running.
#   2. Submit a reanalysis job and watch it reach "running".
#   3. Kill postsvc (and its in-process runner) mid-job. The gateway
#      stays up; the job on disk is left in a recoverable "running"
#      state with a stale heartbeat.
#   4. Restart postsvc. Its recovery sweep requeues the stale job, a
#      fresh runner completes it, and the same job id reaches
#      "succeeded" — attempt >= 2 makes the restart observable.
#   5. A job that had already succeeded before the kill keeps its exact
#      status and result after restart.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

WORKDIR="$(mktemp -d -t post-analyzer-recovery-XXXXXX)"
BINDIR="$WORKDIR/bin"
mkdir -p "$BINDIR"
LOGDIR="$WORKDIR/logs"
mkdir -p "$LOGDIR"

GATEWAY_PORT="${GATEWAY_PORT:-18081}"
POSTSVC_RPC_PORT="${POSTSVC_RPC_PORT:-19101}"
AUTHSVC_RPC_PORT="${AUTHSVC_RPC_PORT:-19102}"
INTERNAL_API_PORT="${INTERNAL_API_PORT:-19110}"

export CGO_ENABLED=0
export GOPROXY="${GOPROXY:-https://goproxy.cn,https://goproxy.io,direct}"
export GO111MODULE=on
export DB_TYPE=file
export DB_FILE_PATH="$WORKDIR/posts.json"
export DATA_DIR="$WORKDIR/data"
export ENVIRONMENT=development
export LOG_FORMAT=text
export LOG_LEVEL=error
export RABBITMQ_ENABLED=false KAFKA_ENABLED=false ROCKETMQ_ENABLED=false
export REDIS_ENABLED=false MINIO_ENABLED=false TRITON_ENABLED=false
export JWT_SECRET=acceptance-secret
export ADMIN_USERNAME=admin ADMIN_PASSWORD=admin123
export JOB_POLL_INTERVAL=100ms
export JOB_HEARTBEAT_INTERVAL=20s
# Stale threshold must be shorter than the time the killed process stays
# down so the restarted process requeues promptly.
export JOB_STALE_THRESHOLD=3s
# Same rationale as acceptance.sh: the test client must not throttle
# itself with the edge's default 100/minute rate limit.
export RATE_LIMIT_REQUESTS=100000
export RATE_LIMIT_WINDOW=1m
# See acceptance.sh: mux panics under Kitex's Windows gonet fallback.
export RPC_MUX=false
# Each job sleeps this long inside the runner, giving the test a window
# to kill the process mid-execution.
export JOB_ARTIFICIAL_DELAY=8s

ALL_PIDS=()
cleanup() {
  for pid in "${ALL_PIDS[@]:-}"; do
    kill -KILL "$pid" 2>/dev/null || true
  done
  [[ "${KEEP_WORKDIR:-0}" == "1" ]] || rm -rf "$WORKDIR"
}
trap cleanup EXIT

log() { printf '\n[recovery] %s\n' "$*"; }

wait_for_tcp() {
  local host="$1" port="$2" deadline=$(( $(date +%s) + 30 ))
  while (( $(date +%s) < deadline )); do
    if (exec 3<>"/dev/tcp/$host/$port") 2>/dev/null; then exec 3>&- 3<&- || true; return 0; fi
    sleep 0.3
  done
  echo "timeout waiting for $host:$port" >&2; return 1
}
wait_for_http() {
  local url="$1" deadline=$(( $(date +%s) + 30 ))
  while (( $(date +%s) < deadline )); do
    curl -fsS "$url" >/dev/null 2>&1 && return 0
    sleep 0.3
  done
  echo "timeout waiting for HTTP $url" >&2; return 1
}

log "building binaries"
# See acceptance.sh: tolerate transient linker failures under load.
retry_build() {
  local out="$1" pkg="$2" attempt
  for attempt in 1 2 3; do
    if go build -o "$out" "$pkg"; then
      return 0
    fi
    log "build attempt $attempt failed for $pkg, retrying"
    sleep 3
  done
  echo "fatal: could not build $pkg after 3 attempts" >&2
  return 1
}
retry_build "$BINDIR/postsvc.exe"  ./cmd/postsvc
retry_build "$BINDIR/authsvc.exe" ./cmd/authsvc
retry_build "$BINDIR/gateway.exe" ./cmd/gateway
retry_build "$BINDIR/jobdump.exe" ./test/acceptance/jobdump

start_authsvc() {
  AUTHSVC_ADDR="127.0.0.1:$AUTHSVC_RPC_PORT" METRICS_PORT=19202 \
    "$BINDIR/authsvc.exe" >"$LOGDIR/authsvc.log" 2>&1 &
  ALL_PIDS+=("$!")
}

POSTSVC_PID=""
start_postsvc() {
  POSTSVC_ADDR="127.0.0.1:$POSTSVC_RPC_PORT" \
  INTERNAL_API_ADDR="127.0.0.1:$INTERNAL_API_PORT" \
  METRICS_PORT=19201 \
    "$BINDIR/postsvc.exe" >"$LOGDIR/postsvc.$1.log" 2>&1 &
  POSTSVC_PID="$!"
  ALL_PIDS+=("$POSTSVC_PID")
}

GATEWAY_PID=""
start_gateway() {
  PORT="$GATEWAY_PORT" HOST=127.0.0.1 \
  POSTSVC_ADDR="127.0.0.1:$POSTSVC_RPC_PORT" \
  AUTHSVC_ADDR="127.0.0.1:$AUTHSVC_RPC_PORT" \
  INTERNAL_API_ADDR="127.0.0.1:$INTERNAL_API_PORT" \
  METRICS_PORT=19203 \
    "$BINDIR/gateway.exe" serve >"$LOGDIR/gateway.log" 2>&1 &
  GATEWAY_PID="$!"
  ALL_PIDS+=("$GATEWAY_PID")
}

login_token() {
  curl -fsS -X POST "http://127.0.0.1:$GATEWAY_PORT/api/v1/auth/login" \
    -H 'Content-Type: application/json' \
    -d '{"username":"admin","password":"admin123"}' \
  | sed -n 's/.*"token":"\([^"]*\)".*/\1/p'
}

job_status() { # $1 token, $2 job id
  curl -fsS -H "Authorization: Bearer $1" \
    "http://127.0.0.1:$GATEWAY_PORT/api/v1/posts/reanalyze/jobs/$2" \
  | sed -n 's/.*"status":"\([^"]*\)".*/\1/p'
}

log "starting stack (first boot)"
start_authsvc
start_postsvc boot1
wait_for_tcp 127.0.0.1 "$AUTHSVC_RPC_PORT"
wait_for_tcp 127.0.0.1 "$POSTSVC_RPC_PORT"
wait_for_http "http://127.0.0.1:$INTERNAL_API_PORT/internal/v1/health"
start_gateway
wait_for_http "http://127.0.0.1:$GATEWAY_PORT/health"

TOKEN="$(login_token)"
[[ -n "$TOKEN" ]] || { echo "login failed" >&2; exit 1; }

# --- Baseline: one job completes fully before the kill, so we can prove
#     terminal states survive the restart unchanged. -------------------
log "submitting baseline job (must finish before kill)"
BASE_JOB="$(curl -fsS -X POST -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"requestId":"recovery-baseline"}' \
  "http://127.0.0.1:$GATEWAY_PORT/api/v1/posts/reanalyze" \
  | sed -n 's/.*"jobId":"\([^"]*\)".*/\1/p')"
for _ in $(seq 1 100); do
  st="$(job_status "$TOKEN" "$BASE_JOB")"
  [[ "$st" == "succeeded" ]] && break
  sleep 0.2
done
[[ "$(job_status "$TOKEN" "$BASE_JOB")" == "succeeded" ]] || {
  echo "baseline job never succeeded" >&2; exit 1; }
BASE_SNAPSHOT="$(curl -fsS -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:$GATEWAY_PORT/api/v1/posts/reanalyze/jobs/$BASE_JOB")"
log "baseline job $BASE_JOB succeeded"

# --- The job we will interrupt. ---------------------------------------
log "submitting job to be interrupted"
VICTIM_JOB="$(curl -fsS -X POST -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"requestId":"recovery-victim"}' \
  "http://127.0.0.1:$GATEWAY_PORT/api/v1/posts/reanalyze" \
  | sed -n 's/.*"jobId":"\([^"]*\)".*/\1/p')"
for _ in $(seq 1 50); do
  st="$(job_status "$TOKEN" "$VICTIM_JOB")"
  [[ "$st" == "running" ]] && break
  sleep 0.1
done
[[ "$(job_status "$TOKEN" "$VICTIM_JOB")" == "running" ]] || {
  echo "victim job never reached running" >&2; exit 1; }
log "victim job $VICTIM_JOB is running; killing postsvc (pid $POSTSVC_PID)"

kill -TERM "$POSTSVC_PID"
# Wait for the process to actually die.
for _ in $(seq 1 50); do kill -0 "$POSTSVC_PID" 2>/dev/null || break; sleep 0.1; done
kill -KILL "$POSTSVC_PID" 2>/dev/null || true

# postsvc hosts the internal job API, so an HTTP status query is expected
# to fail while it is down — that is not the thing under test. The
# durability guarantee is instead verified straight from the on-disk job
# document (parsed by the jobdump helper, robust to JSON formatting): the
# killed job must be durably recorded in a recoverable "running" state,
# never a terminal one. This reads the same file the restarted postsvc
# will recover from.
sleep 1
JOBS_FILE="$DATA_DIR/reanalysis-jobs.json"
read -r DISK_STATUS DISK_ATTEMPT DISK_FINISHED < <("$BINDIR/jobdump.exe" "$JOBS_FILE" "$VICTIM_JOB" || true)
log "victim durable status after kill: status=$DISK_STATUS attempt=$DISK_ATTEMPT finishedAt=$DISK_FINISHED"
if [[ "$DISK_STATUS" != "running" ]]; then
  echo "FAIL: interrupted job on disk is '$DISK_STATUS', expected a recoverable running" >&2
  exit 1
fi
# Go serializes an unfinished job's zero time as the year-0001 sentinel;
# only a post-year-2000 value means it was really finalized.
if [[ "$DISK_FINISHED" =~ ^[2-9][0-9]{3}- ]]; then
  echo "FAIL: interrupted job was finalized (finishedAt=$DISK_FINISHED) before the kill" >&2
  exit 1
fi
log "OK: job is durably running and recoverable while postsvc is down"

# --- Restart postsvc. The stale-threshold is 3s and the process was down
#     longer, so the recovery sweep must requeue and finish the job. ----
log "restarting postsvc"
start_postsvc boot2
wait_for_tcp 127.0.0.1 "$POSTSVC_RPC_PORT"
wait_for_http "http://127.0.0.1:$INTERNAL_API_PORT/internal/v1/health"

# Gateway should still be running; its RPC client reconnects. Poll the
# same job id through the gateway until it reaches a terminal state.
FINAL="unknown"
for _ in $(seq 1 150); do
  FINAL="$(job_status "$TOKEN" "$VICTIM_JOB" || echo unknown)"
  [[ "$FINAL" == "succeeded" || "$FINAL" == "failed" ]] && break
  sleep 0.2
done
log "victim final status after recovery: $FINAL"
if [[ "$FINAL" != "succeeded" ]]; then
  echo "FAIL: recovered job ended as $FINAL, expected succeeded" >&2
  exit 1
fi

VICTIM_DETAIL="$(curl -fsS -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:$GATEWAY_PORT/api/v1/posts/reanalyze/jobs/$VICTIM_JOB")"
ATTEMPT="$(printf '%s' "$VICTIM_DETAIL" | sed -n 's/.*"attempt":\([0-9]*\).*/\1/p')"
if [[ -z "$ATTEMPT" || "$ATTEMPT" -lt 2 ]]; then
  echo "FAIL: recovered job attempt=$ATTEMPT, expected >= 2" >&2
  exit 1
fi
log "victim job recovered and succeeded on attempt $ATTEMPT"

# --- Terminal stability across the restart. The envelope's per-response
#     meta (request id, timestamp) legitimately changes every HTTP call;
#     what must be immutable is the job payload in data. Compare that.
BASE_AFTER="$(curl -fsS -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:$GATEWAY_PORT/api/v1/posts/reanalyze/jobs/$BASE_JOB")"
extract_data() { sed 's/^[^{]*//' | sed 's/},"meta".*$/}/'; }
BASE_DATA_BEFORE="$(printf '%s' "$BASE_SNAPSHOT" | extract_data)"
BASE_DATA_AFTER="$(printf '%s' "$BASE_AFTER" | extract_data)"
if [[ "$BASE_DATA_AFTER" != "$BASE_DATA_BEFORE" ]]; then
  echo "FAIL: already-terminal baseline job's data changed across restart" >&2
  echo "before: $BASE_DATA_BEFORE" >&2
  echo "after:  $BASE_DATA_AFTER" >&2
  exit 1
fi
log "baseline terminal job data unchanged across restart"

# --- Re-submitting the victim's request id must not create a second job.
DUP="$(curl -fsS -X POST -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"requestId":"recovery-victim"}' \
  "http://127.0.0.1:$GATEWAY_PORT/api/v1/posts/reanalyze")"
DUP_JOB="$(printf '%s' "$DUP" | sed -n 's/.*"jobId":"\([^"]*\)".*/\1/p')"
DUP_REPLAYED="$(printf '%s' "$DUP" | sed -n 's/.*"replayed":\([a-z]*\).*/\1/p')"
if [[ "$DUP_JOB" != "$VICTIM_JOB" || "$DUP_REPLAYED" != "true" ]]; then
  echo "FAIL: re-submit after recovery created a new job: $DUP" >&2
  exit 1
fi
log "re-submitting the victim key correctly replayed the single existing job"

printf '\nRECOVERY ACCEPTANCE PASSED\n'
