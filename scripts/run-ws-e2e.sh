#!/usr/bin/env bash
# 真实 websocket 端到端验收 runner：
#   TestSessionAcceptanceWS_TakeoverAndFencing
#   TestSessionAcceptanceWSStress200ThreeRounds   (200 并发 x 3 轮, P95/P99)
#   TestSessionAcceptanceWS_ShutdownFlow          (15s 关停 + 唯一下线通知)
#
# gate 包是 2018 年的 GOPATH/vendor 工程，裸导入 utils / go-logging / api，
# 且仓库自带 vendor 不完整。本脚本在仓库外准备一个 module 副本：
# 以 goproxy.cn 解析历史第三方依赖，用本地 replace 提供三个裸导入包，
# 然后把当前仓库的 gate 源码同步进去执行测试。
#
# 在本评测工作区中会复用已准备好的 $ATTEMPT/temp/gopath 构建副本与缓存。
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
ATTEMPT="$(cd "$REPO/.." && pwd)"
PROVEN_COPY="$ATTEMPT/temp/gopath/src/gohappy"

if [ -f "$PROVEN_COPY/go.mod" ] && grep -q "replace" "$PROVEN_COPY/go.mod" 2>/dev/null; then
  COPY="$PROVEN_COPY"
  GPATH="$ATTEMPT/temp/gopath"
  GOCACHE_DIR="$ATTEMPT/temp/gocache"
  GOMODCACHE_DIR="$ATTEMPT/temp/gomodcache"
  echo "[run-ws-e2e] reuse prepared module copy: $COPY"
else
  # ---- 全新准备（网络可用时）----
  WORK="$ATTEMPT/.e2e-work"
  GPATH="$WORK/gopath"
  COPY="$GPATH/src/gohappy"
  GOCACHE_DIR="$WORK/gocache"
  GOMODCACHE_DIR="$WORK/gomodcache"
  mkdir -p "$GPATH/src" "$GOCACHE_DIR" "$GOMODCACHE_DIR"
  echo "[run-ws-e2e] prepare fresh copy: $COPY"
  if command -v robocopy >/dev/null 2>&1; then
    powershell.exe -NoProfile -Command "robocopy '$(cygpath -w "$REPO")' '$(cygpath -w "$COPY")' /MIR /NFL /NDL /NJH /NJS /NP /XD .git | Out-Null; exit 0"
  else
    mkdir -p "$COPY"
    cp -r "$REPO"/. "$COPY"/
    rm -rf "$COPY/.git"
  fi
  clone_retry() { # url dest
    local url="$1" dest="$2" i
    [ -d "$dest" ] && return 0
    for i in 1 2 3 4; do
      git clone --depth 1 "$url" "$dest" && return 0
      sleep 3
    done
    echo "failed to clone $url" >&2
    return 1
  }
  clone_retry https://github.com/piaohua/utils.git      "$GPATH/src/utils"
  clone_retry https://github.com/piaohua/go-logging.git "$GPATH/src/go-logging"
  clone_retry https://github.com/piaohua/api.git       "$GPATH/src/api"
  printf 'module utils\n\ngo 1.21\n'      > "$GPATH/src/utils/go.mod"
  printf 'module go-logging\n\ngo 1.21\n' > "$GPATH/src/go-logging/go.mod"
  printf 'module api\n\ngo 1.21\n'        > "$GPATH/src/api/go.mod"
  cat > "$COPY/go.mod" <<'EOF'
module gohappy

go 1.21

require github.com/AsynkronIT/protoactor-go v0.0.0-20180411025028-3992780c0af6
require github.com/gogo/protobuf v1.3.2

replace (
	utils => ../utils
	go-logging => ../go-logging
	api => ../api
)
EOF
fi

# 同步当前仓库的 gate 源码（含新增验收测试）到构建副本。
mkdir -p "$COPY/gate/session/cmd/stress"
cp "$REPO"/gate/*.go "$COPY/gate/"
cp "$REPO"/gate/session/*.go "$COPY/gate/session/"
cp "$REPO"/gate/session/cmd/stress/*.go "$COPY/gate/session/cmd/stress/"

export GOPATH="$GPATH"
export GO111MODULE=on
export GOCACHE="$GOCACHE_DIR"
export GOMODCACHE="$GOMODCACHE_DIR"
export GOPROXY="https://goproxy.cn,direct"
export GOFLAGS="-mod=mod"

cd "$COPY"
echo "[run-ws-e2e] go test ./gate -run TestSessionAcceptanceWS ..."
go test ./gate -run 'TestSessionAcceptanceWS' -count=1 -timeout 300s -v
echo "[run-ws-e2e] WS E2E ACCEPTANCE PASSED"
