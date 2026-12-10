# 多设备会话改造与本地验证指南

本文档说明统一认证平台 `login / refresh / logout / validate` 的多设备会话改造，
以及如何在本地可重复地执行并发验证与 200×20 压测、如何构造多设备样例。

- 接口路径与请求/响应契约**未改变**：
  `POST /api/v1/auth/login`、`POST /api/v1/auth/refresh`、
  `POST /api/v1/auth/logout`、`GET /api/v1/auth/validate`。
- 会话维度由原来的「用户」修正为 **「应用 + 用户 + 设备」**。

---

## 1. 线上问题根因（改造前）

旧实现的会话状态只按 `user_id` 存一份：

```
refresh_token:<user_id>            # 整账号只有一个当前刷新令牌
revoked_token:<完整token>          # 吊销列表
```

由此产生三个反馈问题：

1. **两台设备互相踢下线**：设备 A、B 同账号登录时，`refresh_token:<user_id>` 被后登录者覆盖；
   A 刷新时 `GET refresh_token:<user_id>` 拿到的是 B 的令牌，字符串不匹配 → `invalid token`。
   A 每次刷新（轮换后又覆盖该键）还会进一步让 B 的令牌失配。
2. **登出后旧访问令牌短时仍可用**：登出只吊销「本次提交的那一枚」访问令牌，
   且刷新与登出是「先查后写」的非原子序列；并发刷新签发的新访问令牌不在吊销范围内，
   存在登出后被刷新「复活」的窗口。
3. **刷新偶发「令牌无效」、重试又成功**：同一刷新令牌的并发请求（多标签页、客户端重试、
   多实例）同时通过校验后，`GET 比对 → GenerateTokenPair 覆盖写` 不是原子操作，
   落败请求拿到的新令牌对被最后一次写入覆盖，客户端下一次使用的令牌与 Redis 不一致。

此外，`internal/boot/services.go` 把配置里的 `refresh_token_expire`（注释单位为小时）
按**秒**解析，导致示例配置 `168` 实际只有 168 秒；本次一并修正为小时。

## 2. 新会话模型

### 2.1 Redis 键设计（全部按 应用+用户+设备 隔离）

| 键 | 类型 | 内容 | TTL |
|---|---|---|---|
| `lauth:sess:{appID}:{userID}:{deviceID}` | HASH | `rjti` 当前刷新令牌 jti、`rot` 轮换次数、`iat` 创建时间 | 刷新令牌有效期，登录/轮换滑动续期 |
| `lauth:atjti:{appID}:{userID}:{deviceID}` | SET | 该设备会话签发过的**全部访问令牌 jti** | 同会话键 |
| `lauth:jti:{jti}` | STRING | `1`，令牌 jti 即时吊销标记 | 对应令牌最长剩余寿命 |
| `revoked_token:{完整JWT}` | STRING | 旧版吊销键，继续写入与检查，兼容历史令牌 | 同上 |

令牌新增两个声明：`jti`（UUID，令牌唯一 ID）与 `did`（设备标识，来自登录请求
`X-Device-ID` 头；为空时归一化为 `default`）。

### 2.2 三个原子状态转移（Lua 脚本，Redis 单线程串行执行）

实现在 `internal/service/session_store.go`：

- **登录替换 `loginReplaceScript`**：同一设备重复登录时，先把旧会话的 `rjti` 与
  `atjti` 集合里的全部访问 jti 写入吊销集合，再整体覆盖会话与集合。
  → 同设备重复登录替换旧会话、旧 AT/RT 立即失效；不同设备键不同，并存互不影响。
- **刷新轮换 `rotateRefreshScript`（CAS）**：仅当会话存在且 `rjti == 提交的旧 jti` 时，
  才把旧刷新 jti 写入吊销集合、把 `rjti` 换成新 jti、把新访问 jti 加入集合、滑动 TTL。
  返回三态：`1=成功`、`0=会话不存在（已登出/过期）`、`-1=旧 jti 不匹配（重放/并发落败）`。
  → 同一旧令牌的并发刷新**恰好一个成功**，其余被拒且不产生任何新会话状态；
  旧刷新令牌立即作废，重放返回 401。
- **设备登出 `logoutDeviceScript`**：把当前 `rjti` 与集合内全部访问 jti 批量吊销，
  然后删除会话键与集合键。
  → 登出立即让该设备**所有**已签发访问令牌（含轮换过程中产生的）与当前刷新令牌失效；
  之后 `validate / refresh / logout 重放` 全部 401。

刷新与登出的脚本在 Redis 内串行、原子：

- 登出先提交 → 刷新脚本看到会话不存在 → 返回 `NoSession` → 服务层映射为 `ErrTokenRevoked`；
- 刷新先提交（含新 AT jti 入集、新 RT jti 生效）→ 登出脚本随后快照到最新 `rjti/atjti`
  并全部吊销、删键 → 竞态中刷新抢先签发的新令牌也立即失效。

因此**最终状态必然收敛为登出，不会复活**。Go 层另有 60 轮、HTTP 层 80 轮
「刷新 vs 登出」并发竞态用例验证这一点（`-race` 干净）。

### 2.3 其他配套改动

- `internal/service/token.go`：重写 `TokenService`；JWT 解析错误归一化为
  `ErrInvalidToken/ErrTokenExpired`（HTTP 层据此返回 401 而非 500）；
  校验时同时检查 jti 吊销标记与旧版完整令牌吊销键；新增 `LogoutDevice`；
  `GenerateTokenPair` 增加 `deviceID` 参数。
- `internal/service/auth_token.go`：登出改为按访问令牌声明定位设备会话并原子收敛；
  刷新的用户信息读取优先走短 TTL 档案缓存。
- `internal/service/user_profile_cache.go`（新增）：进程内 10 分钟 TTL 用户档案缓存，
  登录时用已加载的完整用户行预热。刷新热路径因此不再每次同步查 PostgreSQL，
  这是 200×20 压测 P95/P99 达标的关键之一（数据库连接池/慢盘不再进入刷新关键路径）；
  管理员禁用/改资料最长一个 TTL 生效。
- `internal/service/auth_account.go`：登录把 `X-Device-ID` 透传到令牌会话；
  验证插件流程在「没有任何启用插件」的默认场景下短路（不再创建/删除验证会话），
  并对真正需要插件的同账号登录用 `KeyedMutex`（`internal/service/keyed_lock.go`）
  按 `应用|用户|动作` 串行化，消除验证会话子系统「删旧建新会被并发踩踏」导致的登录 500。
- `pkg/middleware/audit.go`：审计落盘（全局互斥 + 每请求重写 index.json）与 WS 广播
  改为**有界队列 + 单 worker 异步**（队列满丢弃计数，绝不阻塞请求），哈希链顺序由单 worker 保证。
- `pkg/middleware/auth.go`、`api/v1/auth.go`：错误映射改用 `errors.Is`，
  被 `%w` 包装的令牌哨兵也能正确返回 401；刷新对 `ErrUserDisabled` 返回 403。
- `pkg/redis/redis.go`：补充连接池与生命周期参数（`PoolSize=100`、`ConnMaxIdleTime`、
  `ConnMaxLifetime`、有限重试与超时），便于 Redis 重启后自动重连自愈。

## 3. 改动文件清单

```
internal/model/token.go                     # Claims 增加 JTI / DeviceID
internal/service/session_store.go           # 【新】设备会话 + Lua 原子脚本
internal/service/token.go                   # 重写：设备维度签发/校验/轮换/登出
internal/service/auth_token.go            # 设备登出、缓存读用户
internal/service/user_profile_cache.go     # 【新】刷新链路用户档案短 TTL 缓存
internal/service/keyed_lock.go             # 【新】验证编排按 key 串行锁
internal/service/auth_account.go           # 透传 deviceID、验证流程短路/加锁、预热缓存
internal/service/auth.go                   # 组装共享缓存
internal/service/authorization.go          # OAuth 令牌签发适配新签名（device="" → default）
internal/boot/services.go                  # 修正 refresh 过期单位为小时
pkg/redis/redis.go                         # 连接池/生命周期/重试参数
pkg/middleware/audit.go                    # 审计异步化
pkg/middleware/auth.go                      # errors.Is 错误映射
api/v1/auth.go                             # errors.Is 统一 401/403/500 映射
internal/service/session_test.go           # 【新】8 组语义/并发/压测/故障用例（miniredis）
cmd/loadseed/main.go                       # 【新】幂等压测应用+账号种子
scripts/docker-compose.yml                 # 【新】Redis/Postgres/Mongo 本地依赖栈
scripts/load_test.py                       # 【新】零依赖 200×20 HTTP 压测驱动
scripts/concurrency_check.py               # 【新】39 项端到端并发语义断言 + 故障恢复模式
scripts/run_go_tests.sh                    # 【新】Go 测试/-race/严格性能护栏
scripts/run_local.sh                       # 【新】一键：依赖→配置→构建→种子→并发→压测
scripts/run_resilience.sh                 # 【新】Redis 停机/恢复自愈验证
```

## 4. 如何构造多设备样例

登录接口从请求头 `X-Device-ID`（以及 `X-Device-Type`）读取设备标识；
查询参数 `app_id` 必填。注意该接口的一个既有约定：
**请求中带任意 `Authorization` 头时，响应体返回 JSON 令牌对**；
不带 `Authorization` 时走 Cookie 模式（`Set-Cookie`，响应体只有 `user/expires_in`）。
API/压测客户端请发送一个占位 `Authorization: Bearer <client>` 以拿到 JSON 令牌。

预置固定样例（`cmd/loadseed` 幂等创建，`run_local.sh` 会自动执行）：

- `app_id = 11111111-1111-4111-8111-111111111111`
- 用户名 `loaduser`，密码 `Load@12345`

手工构造两台设备（Git Bash / curl）：

```bash
APP=11111111-1111-4111-8111-111111111111
BASE=http://127.0.0.1:8080/api/v1

# 设备 A（手机）
curl -s -X POST "$BASE/auth/login?app_id=$APP" \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer demo-client' \
  -H 'X-Device-ID: phone-A' -H 'X-Device-Type: mobile' \
  -d '{"username":"loaduser","password":"Load@12345"}' > A.json
AT_A=$(python -c "import json;print(json.load(open('A.json'))['access_token'])")
RT_A=$(python -c "import json;print(json.load(open('A.json'))['refresh_token'])")

# 设备 B（电脑）—— 同账号、不同 X-Device-ID
curl -s -X POST "$BASE/auth/login?app_id=$APP" \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer demo-client' \
  -H 'X-Device-ID: laptop-B' -H 'X-Device-Type: desktop' \
  -d '{"username":"loaduser","password":"Load@12345"}' > B.json
RT_B=$(python -c "import json;print(json.load(open('B.json'))['refresh_token'])")

# A 连续刷新 5 次（每次用响应里的新 refresh_token）
RT=$RT_A
for i in 1 2 3 4 5; do
  curl -s -X POST "$BASE/auth/refresh" -H "Authorization: Bearer $RT" > r.json
  RT=$(python -c "import json;print(json.load(open('r.json'))['refresh_token'])")
done

# B 的原始刷新令牌仍然有效（多设备互不干扰）
curl -s -o /dev/null -w 'B refresh after A rotations: %{http_code}\n' \
  -X POST "$BASE/auth/refresh" -H "Authorization: Bearer $RT_B"

# 旧 RT 重放 → 401
curl -s -o /dev/null -w 'replay A old RT: %{http_code}\n' \
  -X POST "$BASE/auth/refresh" -H "Authorization: Bearer $RT_A"

# A 登出后：校验/刷新/登出重放全部 401，B 不受影响
curl -s -o /dev/null -w 'A logout: %{http_code}\n' -X POST "$BASE/auth/logout" -H "Authorization: Bearer $AT_A"
curl -s -o /dev/null -w 'A validate after logout: %{http_code}\n' "$BASE/auth/validate" -H "Authorization: Bearer $AT_A"
curl -s -o /dev/null -w 'A refresh after logout: %{http_code}\n' -X POST "$BASE/auth/refresh" -H "Authorization: Bearer $RT"
curl -s -o /dev/null -w 'A logout replay: %{http_code}\n' -X POST "$BASE/auth/logout" -H "Authorization: Bearer $AT_A"
curl -s -o /dev/null -w 'B validate still ok: %{http_code}\n' "$BASE/auth/validate" -H "Authorization: Bearer $(python -c "import json;print(json.load(open('B.json'))['access_token'])")"
```

也可以直接运行 `python scripts/concurrency_check.py`，它会自动完成上述全部断言
（多设备隔离、同设备换登、轮换重放、登出即时失效、32 并发同 RT 唯一成功、
80 轮刷新/登出竞态收敛）。

## 5. 可重复执行的验证方式

### 5.1 一键本地全流程（推荐，需要 Docker）

```bash
bash scripts/run_local.sh                 # 起 compose 依赖 + 构建 + 种子 + 并发断言 + 200x20 压测
RUN_OUTAGE=1 bash scripts/run_local.sh    # 追加 Redis 停机/恢复自愈验证
KEEP_SERVER=1 bash scripts/run_local.sh   # 结束后保留服务
```

脚本会：用 `scripts/docker-compose.yml` 启动 `redis:7-alpine / postgres:16-alpine / mongo:7`
（端口可用 `REDIS_PORT/PG_PORT/MONGO_PORT` 覆盖）；生成 `config/config.yaml` 与 OIDC 密钥；
构建 `bin/lauth-server` 与 `bin/loadseed`；幂等种子；依次跑并发脚本与压测脚本；
压测报告写到 `scripts/results/load-*.json`。

> 若依赖已在本机运行（例如自行安装的 Redis/Postgres/Mongo），用
> `SKIP_COMPOSE=1 REDIS_PORT=6399 PG_PORT=5439 MONGO_PORT=27019 REDIS_DB=2 bash scripts/run_local.sh`
> 并让 `config/config.yaml` 指向对应端口（脚本在 SKIP_COMPOSE 下仍会重写配置，注意端口变量）。

### 5.2 只跑 Go 核心测试（无需外部依赖，默认 miniredis 进程内）

```bash
bash scripts/run_go_tests.sh
# 或手动：
go test -race ./internal/service/ -run 'TestMultiDevice|TestSameDevice|TestRefreshRotation|TestConcurrentSameRefresh|TestLogout|TestRefreshLogoutRace|TestRedisOutage' -count=1 -v
AUTH_STRICT_PERF=1 go test ./internal/service/ -run TestLoad200Devices20Refreshes -count=1 -v
```

用真实 Redis 复跑同一套用例（Lua 脚本在真实 Redis 5/7 上的语义）：

```bash
REDIS_TEST_ADDR=127.0.0.1:6379 REDIS_TEST_DB=0 go test ./internal/service/ -count=1 -v
```

用例覆盖：多设备隔离、同设备换登替换、轮换旧令牌作废、32 并发同 RT 恰好 1 成功、
登出即时失效与重放、60 轮刷新/登出竞态收敛、200×20 服务层负载与会话计数、
Redis 关闭-重启后重连恢复（不永久锁死）。

### 5.3 单独运行 HTTP 并发验证

```bash
python scripts/concurrency_check.py \
  --base-url http://127.0.0.1:8080/api/v1 \
  --redis-addr 127.0.0.1:6379 --redis-db 0 \
  --race-iterations 80 --timeout 30
```

输出 `concurrency checks: 39 passed, 0 failed` 即通过；退出码非 0 表示有断言失败。
脚本自带最小 RESP 客户端，可直接 `SCAN lauth:sess:*` 核对会话数，无需 redis-py。

### 5.4 200 并发 × 每设备 20 次刷新压测

```bash
python scripts/load_test.py \
  --base-url http://127.0.0.1:8080/api/v1 \
  --app-id 11111111-1111-4111-8111-111111111111 \
  --devices 200 --rounds 20 --login-concurrency 32 \
  --redis-addr 127.0.0.1:6379 --redis-db 0 --flush-db \
  --report scripts/results/load.json
```

判定（脚本内置并以退出码体现）：

- 4000 次刷新全部 `200`，无 5xx / 传输错误；
- **P95 ≤ 150ms、P99 ≤ 300ms**（可用 `--expect-p95-ms/--expect-p99-ms` 调整）；
- 压测后 `SCAN lauth:sess:*` 存活会话数 **恰好等于设备数 200**（每设备一个会话键，无残留）。

驱动模型：阶段一以受控并发登录 200 台设备（建立独立设备会话与令牌链，登录延迟不计入刷新 SLA）；
阶段二用 `Barrier(200)` 让所有设备第一轮刷新同时发起，之后每台设备串行沿轮换链刷新 20 次，
每请求使用上一轮返回的新 refresh_token；按客户端实测延迟计算分位。

### 5.5 Redis 短暂不可用恢复

```bash
RUN_OUTAGE=1 bash scripts/run_local.sh        # 一键流程末尾自动执行
# 或对已运行的环境单独执行：
bash scripts/run_resilience.sh
```

脚本流程：准备专用设备会话 → `docker compose stop redis` → 故障窗口刷新应快速失败
（5xx，服务进程不退出）→ `docker compose start redis` 并等待健康 →
用故障前令牌重试（compose 的 Redis 开启 AOF/RDB，优雅停机后同会话应恢复 200）；
若环境无持久化导致旧会话丢失，则自动验证「重新登录 + 刷新」立即恢复，
以证明**没有永久锁死**。Go 层 `TestRedisOutageSelfHeals` 对同一客户端跨 Redis 重启的
重连自愈做了确定性验证。

## 6. 本次在交付环境的实测结果

在本机（Windows 11 + Git Bash，Go 1.27，便携 Redis 5.0.14 / PostgreSQL 16.4 / MongoDB 7.0，
服务以 `go build` 产物直接运行）完成的验证：

- `go test -race ./internal/service` 全部通过，无数据竞争；
- 同一套会话用例在 **miniredis** 与**真实 Redis 5.0** 上均通过（真实 Redis 下严格性能护栏
  服务层 4000 次刷新 P95≈81ms / P99≈93ms）；
- HTTP 端到端并发脚本多轮运行 **39/39 断言通过**，其中刷新/登出竞态分别跑了 60 与 80 轮，
  全部收敛为登出；32 并发同一 RT 恰好 1 个成功、其余 401；
- `load_test.py` 连续 3 次 200×20 压测全部 PASS（最终缓存+异步审计版本）：

| 轮次 | 成功刷新 | P50 | P95 | P99 | 会话数 |
|---|---|---|---|---|---|
| 1 | 4000/4000 | 38.2ms | 120.8ms | 206.1ms | 200 |
| 2 | 4000/4000 | 34.5ms | 86.2ms | 128.6ms | 200 |
| 3 | 4000/4000 | 39.0ms | 81.3ms | 150.6ms | 200 |

均满足 P95≤150ms、P99≤300ms、无 5xx、会话数==设备数。

> 环境限制说明：该会话中 Docker Desktop 后端无法启动（`com.docker.backend` 反复退出），
> 因此 Docker Compose 路径未能在本机实际执行；上述端到端结果使用等价的便携版
> Redis/PostgreSQL/MongoDB 直接进程获得。`scripts/docker-compose.yml` 与 `run_local.sh`
> 面向标准 Docker/Linux 评估环境提供，依赖与端口可由环境变量覆盖。

## 7. 设计权衡与注意事项

- **设备标识来源**：以登录请求的 `X-Device-ID` 为准并写入刷新令牌声明；刷新/登出不再依赖
  客户端重发设备头（令牌自包含）。未携带设备头的客户端归入 `default` 设备维度，
  行为等同于「每账号一个默认设备」，不会回退到旧的全账号共享键。
- **旧令牌兼容**：改造前签发的无 `jti` 令牌无法参与设备会话 CAS，刷新会得到 401
  （`ErrInvalidToken`），客户端重新登录即可；旧版 `revoked_token:<完整token>` 吊销键
  仍被检查，历史登出状态在其 TTL 内继续生效。
- **访问令牌的即时失效范围**：登出/同设备换登通过「会话内全部 AT jti 集合批量吊销」实现
  立即失效，而不是依赖短有效期；正常刷新轮换**不**吊销旧访问令牌（旧 AT 在其自然过期前
  仍可用，这是 access/refresh 分离的标准语义，客户端应使用刷新响应中的新 AT）。
- **用户状态缓存**：刷新不再逐次查库，用户禁用/资料变更最多 10 分钟反映到刷新链路；
  登出/会话吊销不受缓存影响（Redis 原子状态即时生效）。如需禁用立即生效，可在用户管理
  禁用路径调用 `userProfileCache.Invalidate(userID)`（缓存为服务内单例，已在
  `NewAuthService` 组装）。
- **审计异步化**：审计日志变为尽力而为的异步写入，队列满时丢弃并计数，不影响认证可用性；
  压测后审计 worker 可能仍在排空，不影响会话计数与接口结果。
