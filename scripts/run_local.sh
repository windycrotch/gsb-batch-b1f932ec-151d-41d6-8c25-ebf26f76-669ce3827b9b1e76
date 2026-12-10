#!/usr/bin/env bash
# =============================================================================
# 统一认证平台：本地一键启动 + 多设备并发验证 + 200x20 压测
#
# 做的事情：
#   1. 用 docker compose 启动 Redis / PostgreSQL / MongoDB（端口可用环境变量覆盖）；
#      若设置 SKIP_COMPOSE=1，则假定依赖已在本机运行（自行保证端口/配置一致）。
#   2. 生成 config/config.yaml 与 OIDC RSA 密钥（如缺失）；
#   3. 构建服务与种子工具，幂等创建压测应用 app_id 与账号 loaduser；
#   4. 后台启动 lauth 服务，等待 HTTP 就绪；
#   5. 运行 scripts/concurrency_check.py（39 项语义/并发断言，含 80 轮刷新/登出竞态）；
#   6. 运行 scripts/load_test.py（200 设备 x 20 次连续刷新，校验 P95<=150ms/P99<=300ms、
#      无 5xx、结束后有效会话数==设备数），报告写入 scripts/results/；
#   7. 可选 RUN_OUTAGE=1 时执行 Redis 停机/恢复自愈验证。
#
# 常用：
#   bash scripts/run_local.sh                      # 完整流程（需要 Docker）
#   RUN_OUTAGE=1 bash scripts/run_local.sh        # 额外做 Redis 故障恢复
#   SKIP_COMPOSE=1 bash scripts/run_local.sh       # 依赖已自行启动（如本机便携服务）
#   KEEP_SERVER=1 bash scripts/run_local.sh         # 结束后保留服务进程
#   DEVICES=200 ROUNDS=20 RACE_ITERATIONS=80 bash scripts/run_local.sh
# =============================================================================
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

# ---- 可调参数（与脚本默认值保持一致） ----
SERVER_PORT="${SERVER_PORT:-8080}"
PG_PORT="${PG_PORT:-5432}"
REDIS_PORT="${REDIS_PORT:-6379}"
MONGO_PORT="${MONGO_PORT:-27017}"
REDIS_DB="${REDIS_DB:-0}"
JWT_SECRET="${JWT_SECRET:-local-loadtest-secret-key-0123456789abcdef}"
APP_ID="${APP_ID:-11111111-1111-4111-8111-111111111111}"
USERNAME="${USERNAME:-loaduser}"
PASSWORD="${PASSWORD:-Load@12345}"
DEVICES="${DEVICES:-200}"
ROUNDS="${ROUNDS:-20}"
LOGIN_CONCURRENCY="${LOGIN_CONCURRENCY:-32}"
RACE_ITERATIONS="${RACE_ITERATIONS:-80}"
COMPOSE_FILE="scripts/docker-compose.yml"
BASE_URL="http://127.0.0.1:${SERVER_PORT}/api/v1"
REDIS_ADDR="127.0.0.1:${REDIS_PORT}"
LOG_DIR="logs"
PID_FILE="logs/lauth-server.pid"

export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
# 跨平台 Python 解释器（Linux 常为 python3，Windows/Git Bash 常为 python）
if command -v python3 >/dev/null 2>&1; then PYTHON=python3; else PYTHON=python; fi
mkdir -p "$LOG_DIR" scripts/results config/keys

cleanup() {
  if [[ "${KEEP_SERVER:-0}" != "1" && -f "$PID_FILE" ]]; then
    local pid; pid="$(cat "$PID_FILE" 2>/dev/null || true)"
    if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
      echo "==> stopping lauth server (pid $pid)"
      kill "$pid" 2>/dev/null || true
      sleep 1
      kill -9 "$pid" 2>/dev/null || true
    fi
    rm -f "$PID_FILE"
  fi
}
trap cleanup EXIT

# ---- 1. 依赖栈 ----
if [[ "${SKIP_COMPOSE:-0}" != "1" ]]; then
  echo "==> [1/7] starting dependency stack via docker compose"
  if ! command -v docker >/dev/null 2>&1; then
    echo "ERROR: docker not found; install Docker or set SKIP_COMPOSE=1 with existing services." >&2
    exit 1
  fi
  PG_PORT="$PG_PORT" REDIS_PORT="$REDIS_PORT" MONGO_PORT="$MONGO_PORT" \
    docker compose -f "$COMPOSE_FILE" up -d
  echo "    waiting for health..."
  for svc in postgres redis mongo; do
    for i in $(seq 1 60); do
      status="$(docker compose -f "$COMPOSE_FILE" ps --format '{{.Health}}' "$svc" 2>/dev/null || true)"
      if [[ "$status" == "healthy" ]]; then echo "    $svc healthy"; break; fi
      sleep 2
    done
  done
else
  echo "==> [1/7] SKIP_COMPOSE=1, using externally running dependencies at $REDIS_ADDR / pg:$PG_PORT / mongo:$MONGO_PORT"
fi

# ---- 2. 配置与密钥 ----
echo "==> [2/7] writing config/config.yaml"
cat > config/config.yaml <<YAML
# 由 scripts/run_local.sh 生成（本地验证用；该文件已被 .gitignore 忽略）
server:
  port: ${SERVER_PORT}
  mode: "release"
  auth_enabled: true
database:
  host: "127.0.0.1"
  port: ${PG_PORT}
  user: "postgres"
  password: "${POSTGRES_PASSWORD:-lauth-local-pwd}"
  dbname: "lauth"
  sslmode: "disable"
mongodb:
  uri: "mongodb://127.0.0.1:${MONGO_PORT}"
  database: "lauth"
  max_pool_size: 100
  min_pool_size: 10
redis:
  host: "127.0.0.1"
  port: ${REDIS_PORT}
  password: ""
  db: ${REDIS_DB}
jwt:
  secret: "${JWT_SECRET}"
  access_token_expire: 1      # 小时
  refresh_token_expire: 24    # 小时（代码按小时解析）
oidc:
  issuer: "http://127.0.0.1:${SERVER_PORT}"
  private_key_path: "config/keys/oidc.key"
  public_key_path: "config/keys/oidc.pub"
audit:
  log_dir: "logs/audit"
  rotation_size: 10485760
  retention_days: 90
  websocket:
    ping_interval: 30
    write_wait: 10
    read_wait: 60
    max_message_size: 1024
smtp:
  host: "smtp.example.com"
  port: 465
  username: ""
  password: ""
  from_name: "Lauth System"
  from_email: "noreply@example.com"
  template_path: "templates/email"
  insecure_skip_verify: false
  connect_timeout: 30
  send_timeout: 30
YAML

if [[ ! -s config/keys/oidc.key ]]; then
  echo "==> generating OIDC RSA keys"
  go run ./cmd/genkeys -dir config/keys >/dev/null
fi

# ---- 3. 构建 ----
echo "==> [3/7] building server and seed tool"
go build -o bin/lauth-server .
go build -o bin/loadseed ./cmd/loadseed

# ---- 4. 启动服务 ----
echo "==> [4/7] starting lauth server on :${SERVER_PORT}"
# 若端口上已有旧实例（例如手工启动），先提示；这里不强制杀进程。
nohup ./bin/lauth-server > "$LOG_DIR/local-server.log" 2>&1 &
SERVER_PID=$!
echo "$SERVER_PID" > "$PID_FILE"

ready=0
for i in $(seq 1 90); do
  code="$(curl -s -o /dev/null -m 3 -w '%{http_code}' "http://127.0.0.1:${SERVER_PORT}/api/v1/auth/validate" 2>/dev/null || true)"
  if [[ "$code" == "401" || "$code" == "200" ]]; then ready=1; break; fi
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    echo "ERROR: server exited early; last log lines:" >&2
    tail -40 "$LOG_DIR/local-server.log" >&2 || true
    exit 1
  fi
  sleep 1
done
[[ "$ready" == "1" ]] || { echo "ERROR: server not ready in time" >&2; tail -40 "$LOG_DIR/local-server.log" >&2; exit 1; }
echo "    server ready (pid $SERVER_PID)"

# ---- 5. 种子数据 ----
echo "==> [5/7] seeding app + user (idempotent)"
./bin/loadseed -config config/config.yaml

# ---- 6. 并发语义验证 ----
echo "==> [6/7] concurrency & multi-device verification"
"$PYTHON" scripts/concurrency_check.py \
  --base-url "$BASE_URL" --app-id "$APP_ID" \
  --username "$USERNAME" --password "$PASSWORD" \
  --redis-addr "$REDIS_ADDR" --redis-db "$REDIS_DB" \
  --race-iterations "$RACE_ITERATIONS"

# ---- 7. 压测 ----
echo "==> [7/7] load test ${DEVICES} devices x ${ROUNDS} refreshes"
"$PYTHON" scripts/load_test.py \
  --base-url "$BASE_URL" --app-id "$APP_ID" \
  --username "$USERNAME" --password "$PASSWORD" \
  --devices "$DEVICES" --rounds "$ROUNDS" \
  --login-concurrency "$LOGIN_CONCURRENCY" \
  --redis-addr "$REDIS_ADDR" --redis-db "$REDIS_DB" \
  --flush-db \
  --report "scripts/results/load-$(date +%Y%m%d-%H%M%S).json"

if [[ "${RUN_OUTAGE:-0}" == "1" ]]; then
  echo "==> optional Redis outage recovery"
  BASE_URL="$BASE_URL" APP_ID="$APP_ID" USERNAME="$USERNAME" PASSWORD="$PASSWORD" \
  REDIS_ADDR="$REDIS_ADDR" REDIS_DB="$REDIS_DB" \
  COMPOSE_FILE="$COMPOSE_FILE" bash scripts/run_resilience.sh
fi

echo ""
echo "=================================================================="
echo " ALL LOCAL VERIFICATION PASSED"
echo " - concurrency report: see output above"
echo " - load JSON reports : scripts/results/"
echo " - server log        : $LOG_DIR/local-server.log"
if [[ "${KEEP_SERVER:-0}" == "1" ]]; then
  echo " - server kept running (pid $SERVER_PID); stop with: kill $SERVER_PID"
fi
echo "=================================================================="
