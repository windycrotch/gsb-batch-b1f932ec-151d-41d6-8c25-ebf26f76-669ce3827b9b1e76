#!/usr/bin/env bash
# 运行会话/并发核心的 Go 测试（含竞态检测）。
#
#   bash scripts/run_go_tests.sh            # 常规 + -race 语义/并发用例
#   AUTH_STRICT_PERF=1 bash scripts/run_go_tests.sh   # 额外按 150ms/300ms 严格护栏跑服务层压测
#
# 可选：让同一套用例跑在真实 Redis 上（默认使用进程内 miniredis，无需外部依赖）：
#   REDIS_TEST_ADDR=127.0.0.1:6379 REDIS_TEST_DB=0 bash scripts/run_go_tests.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"

echo "==> go vet (core packages)"
go vet ./internal/service/ ./internal/model/ ./pkg/redis/ ./api/v1/

echo "==> go test -race ./internal/service (session semantics & concurrency)"
go test -race ./internal/service/ \
  -run 'TestMultiDeviceSessionsAreIsolated|TestSameDeviceReloginReplacesOldSession|TestRefreshRotationInvalidatesOldToken|TestConcurrentSameRefreshExactlyOneWins|TestLogoutImmediatelyKillsDeviceAndReplay|TestRefreshLogoutRaceConvergesLoggedOut|TestRedisOutageSelfHeals' \
  -count=1 -v

echo "==> service-layer load guard (200 devices x 20 refreshes)"
if [[ "${AUTH_STRICT_PERF:-0}" == "1" ]]; then
  AUTH_STRICT_PERF=1 go test ./internal/service/ -run 'TestLoad200Devices20Refreshes' -count=1 -v
else
  go test ./internal/service/ -run 'TestLoad200Devices20Refreshes' -count=1 -v
fi

echo "==> ALL GO SESSION TESTS PASSED"
