#!/usr/bin/env bash
# Redis 短暂不可用 -> 恢复 的自愈验证（端到端，针对已启动的服务）。
#
# 前置：scripts/run_local.sh 已启动依赖栈与服务（或手动启动等价环境）。
#
#   bash scripts/run_resilience.sh
#
# 流程：
#   1. 登录一台专用设备并完成一次刷新，落盘令牌状态；
#   2. 停止 Redis（docker compose stop redis，优雅停机保留 RDB/AOF）；
#   3. 故障窗口内刷新应快速失败（5xx/连接错误），进程不退出、不产生永久锁定；
#   4. 重新启动 Redis 并等待健康；
#   5. 用故障前令牌重试刷新（数据持久化时应恢复 200）；若旧会话因无持久化丢失，
#      则验证“重新登录 + 刷新”立即恢复——即不存在永久锁死。
#
# 无 Docker 时可用自定义控制命令（例如本机便携 Redis）：
#   REDIS_STOP_CMD='taskkill //F //IM redis-server.exe' \
#   REDIS_START_CMD='/path/to/redis-server --port 6379 --daemonize yes' \
#   bash scripts/run_resilience.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

BASE_URL="${BASE_URL:-http://127.0.0.1:8080/api/v1}"
APP_ID="${APP_ID:-11111111-1111-4111-8111-111111111111}"
USERNAME="${USERNAME:-loaduser}"
PASSWORD="${PASSWORD:-Load@12345}"
REDIS_ADDR="${REDIS_ADDR:-127.0.0.1:${REDIS_PORT:-6379}}"
REDIS_DB="${REDIS_DB:-0}"
OUTAGE_FILE="${OUTAGE_FILE:-scripts/results/outage-state.json}"
COMPOSE_FILE="${COMPOSE_FILE:-scripts/docker-compose.yml}"

mkdir -p scripts/results

if command -v python3 >/dev/null 2>&1; then PYTHON=python3; else PYTHON=python; fi

echo "==> [1/5] prepare outage session"
"$PYTHON" scripts/concurrency_check.py \
  --base-url "$BASE_URL" --app-id "$APP_ID" \
  --username "$USERNAME" --password "$PASSWORD" \
  --redis-addr "$REDIS_ADDR" --redis-db "$REDIS_DB" \
  --outage-prepare --outage-file "$OUTAGE_FILE"

RT="$("$PYTHON" -c "import json;print(json.load(open('$OUTAGE_FILE'))['refresh_token'])")"

echo "==> [2/5] stop Redis (simulate brief outage)"
if [[ -n "${REDIS_STOP_CMD:-}" ]]; then
  eval "$REDIS_STOP_CMD"
else
  docker compose -f "$COMPOSE_FILE" stop redis
fi
sleep 2

echo "==> [3/5] refresh during outage (expected to fail fast, no crash)"
set +e
curl -s -m 10 -o /dev/null -w "    during-outage refresh HTTP %{http_code} in %{time_total}s\n" \
  -X POST "$BASE_URL/auth/refresh" -H "Authorization: Bearer $RT"
set -e

echo "==> [4/5] start Redis and wait for health"
if [[ -n "${REDIS_START_CMD:-}" ]]; then
  eval "$REDIS_START_CMD"
else
  docker compose -f "$COMPOSE_FILE" start redis
fi
for i in $(seq 1 30); do
  if "$PYTHON" - <<PY
import socket,sys
s=socket.socket(); s.settimeout(2)
try:
    s.connect(("${REDIS_ADDR#*:}", int("${REDIS_ADDR##*:}"))); s.close(); sys.exit(0)
except Exception:
    sys.exit(1)
PY
  then echo "    redis reachable"; break; fi
  sleep 1
done

echo "==> [5/5] verify recovery (old chain or fresh login)"
"$PYTHON" scripts/concurrency_check.py \
  --base-url "$BASE_URL" --app-id "$APP_ID" \
  --username "$USERNAME" --password "$PASSWORD" \
  --redis-addr "$REDIS_ADDR" --redis-db "$REDIS_DB" \
  --outage-verify --outage-file "$OUTAGE_FILE"

echo "==> REDIS OUTAGE RECOVERY VERIFIED"
