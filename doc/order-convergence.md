# 订单收敛：幂等、同单串行与关停排空

本文说明券商网关订单链路（`POST/PUT/DELETE /accounts/{account_id}/orders...`）
如何满足以下验收目标，以及如何在本地可重复地观察下发次数、响应耗时与关停结果。

- 同一账户、同一订单的改单/撤单串行生效；后到请求不能基于过期状态覆盖前一个已成功结果。
- 同一笔业务的重复提交（相同账户 + 相同客户端订单标识 + 相同参数）只向券商下发一次，
  重复请求返回与首次一致的结果；参数不同明确拒绝（409）。
- 上游失败（含超时）后订单不停留在“既非成功也非失败”的状态：能对账则收敛到券商真实状态，
  不能确认则返回明确失败，且幂等记录保证重试不会二次下发。
- 关停时，已进入处理流程的订单请求在 5s 预算内完成或得到明确失败响应；不会出现
  “连接已切断但请求已下发券商”。排空期间查询类请求仍返回明确结果；关停后健康检查
  反映不可用，新订单请求得到显式 503（而非连接重置或静默丢弃）。
- 性能预算（本地模拟上游延迟 20ms）：50 并发重复提交同一订单时券商侧实际下发 1 次；
  订单相关接口 P95 ≤ 200ms、P99 ≤ 400ms；关停排空 ≤ 5s。

## 1. 实现位置

| 组件 | 文件 | 职责 |
| --- | --- | --- |
| 订单协调器 | `internal/server/order_coordinator.go` | 幂等记录与 single-flight 合并、按 `(account, order)` 的互斥锁、终态守卫、模糊失败对账、排空闸门与在途计数 |
| 排空闸门中间件 | `internal/server/order_gate.go` | 仅匹配三个订单变更路由；进入时登记 WaitGroup，排空/关闭后直接返回 503 JSON |
| HTTP 处理器 | `internal/server/handler_orders.go` | 归一化参数、提取 `client_order_id` / `Idempotency-Key`、把券商调用与对账闭包交给协调器 |
| 生命周期 | `internal/server/server.go` | `Shutdown(ctx)` 两阶段排空、`Run` 信号路径、`/health` 三态（ok/draining/unavailable） |
| 公共 API | `pkg/server/server.go` | 暴露 `Server.Shutdown(ctx)` 与 `Options.OrderOpTimeout` |
| 模拟券商 | `internal/orderlab/upstream.go` | 带 20ms 延迟、计数器、操作区间记录、故障模式（拒绝/丢响应/卡死）与按客户端订单号对账的内存券商 |
| 端到端验证器 | `cmd/orderverify/main.go` | 7 个场景 + 39 项断言，打印下发次数/分位耗时/排空结果，失败退出码非 0；`-serve` 提供可 curl 的活体服务器 |
| 自动化测试 | `internal/server/order_convergence_test.go`、`order_gate_test.go` | 与验证器同构的 Go 测试（含真实端口 SIGTERM 之外的 `Shutdown` 排空测试） |

## 2. 关键机制

### 2.1 幂等提交：`(account_id, client_order_id)` + 参数指纹

- 幂等键取请求体 `client_order_id`；为空时回退到标准 `Idempotency-Key` 请求头。
  两者都没有时保持历史行为：每次请求都下发（调用方未提供幂等标识时无法区分重试与新单）。
- 参数指纹 `fingerprintOrderRequest` 对**归一化后**的业务字段（标的、市场、方向、类型、
  有效期、数量/小数数量、价格、金额、高额确认标志）做 SHA-256；账户与客户端订单号本身
  是键的一部分，不参与指纹。因此 `"BUY"` 与 `" buy "` 这类等价写法仍视为同一参数。
- 每个幂等键对应一条 `idemEntry`：
  - 首个请求创建记录并作为 leader 执行一次券商调用；
  - 并发重复请求在 `done` channel 上等待同一结果（single-flight），leader 完成后所有
    等待者拿到**同一个** `OrderResult` / 错误与相同 HTTP 状态；
  - 已完成的记录直接重放，不再调用券商；
  - 同键但指纹不同 → 立即 `409 Conflict`（`ErrIdempotencyParameterMismatch`），
    且不打断在途的首次执行。
- 协调器的下游调用上下文派生自服务器持有的 root context（仅在 `Close` 时取消），
  **不派生自 HTTP 请求上下文**：调用方超时断连不会放弃网关仍在负责的下单，leader
  仍会把记录收敛到终态，供重试/其他并发请求重放。

### 2.2 同单改/撤串行与终态守卫

- `keyedLocks` 为每个 `account\x00orderID` 维护一把独立互斥锁：同单的 modify/cancel
  严格串行（券商侧操作区间不重叠），不同订单/账户并行。
- 协调器维护订单状态表 `states` 与券商换单别名 `aliases`（部分券商改单会返回新 order_id，
  新旧 ID 解析到同一把锁与同一条状态）。
- 每次改/撤在持锁后先检查已知终态（`filled/cancelled/rejected`）：若已终态，
  直接返回 `409 Conflict`（`ErrOrderTerminalState`），**不调用券商**。这保证
  “先成功的撤单/改单结果”不会被后到的过期写覆盖。
- 成功的改/撤会更新状态；撤单成功按 `cancelled` 记为终态。

### 2.3 上游失败必须收敛到明确状态

`isAmbiguousUpstreamError` 把 `context.DeadlineExceeded/Canceled`、网络错误
（`net.Error`）与 `broker.ErrServerError`（券商 5xx，语义即“结果未知”）判为**模糊失败**；
4xx 业务拒绝、`ErrOrderNotFound` 等是确定失败，不触发对账。

- 下单模糊失败且券商实现了可选 `FindOrderByClientOrderID`（`clientOrderLocator`）时，
  用独立的 2s 对账上下文查询：若找到订单 → 采纳券商真实结果作为成功（响应 200），
  并登记订单状态；验证场景 [4] 模拟“券商已提交、响应丢失/调用方超时”，首次请求
  经对账返回真实 `LAB-*` 订单，重试仍命中幂等记录，`PlaceOrder` 计数恒为 1。
- 改/撤模糊失败时，若券商实现了 `GetOrder`，用订单号对账当前状态并据此收敛。
- 对账也失败或确认不存在 → 把该幂等记录/操作落为**明确失败**（超时映射 `504`，
  取消/关停映射 `503`，其余按 `statusFromBrokerError` 映射，如业务拒绝 `400`、
  余额不足 `409`、未找到 `404`）。调用方永远拿到一个确定的 HTTP 响应与错误信息，
  网关内不存在“挂起的中间态”。

### 2.4 关停两阶段排空

`Server.Shutdown(ctx)`（`Run` 收到 SIGTERM/SIGINT 与外部调用共用此路径）：

1. `orderFlow.BeginDrain(ctx)`：闸门翻为 `draining`，安装 4s 的操作截止上下文
   （外层预算 5s，留 1s 给响应写入与 HTTP 轮询）。`/health` 立即返回 `503`
   `{"status":"draining",...,"active_order_operations":N}`。
2. 已进入闸门的订单变更由 `WaitGroup` 跟踪；等待其完成（正常情况下就是一次 20ms~300ms
   的上游调用）。若超过外层预算，`ForceCancel` 取消全部在途操作上下文，处理器把它们
   转为明确的 `504/503` 响应，再给 500ms 写响应并释放闸门。
3. `MarkClosed()`：健康检查返回 `503 {"status":"unavailable"}`。
4. 此时才调用 `http.Server.Shutdown` 关闭监听、排空剩余连接（查询、keep-alive、文档），
   最后 `Close()` 停止后台任务与协调器 root。

关键点：**排空订单期间 HTTP 监听器保持打开**，因此：

- 健康探针能观察到 `draining`（503）；
- 普通查询（`GET .../orders/{id}`、fills、行情等不经过订单变更闸门）继续返回 200；
- 排空期间新到的订单变更在闸门处立即得到显式 `503` JSON（带 `Retry-After: 2`），
  而不是连接被切断或被静默丢弃。

`Run` 不再用 `defer Close()` 与外部 `Shutdown` 竞争取消协调器上下文；`errCh` 分支在
HTTP 服务器自行关闭时显式 `Close()`（`closeOnce` 保证幂等）。

## 3. 性能预算（本地实测）

验证器使用 `internal/orderlab` 模拟券商，每个订单操作注入 20ms 延迟（关停场景单独
注入 300ms/卡死故障）。在本机（Windows、Go 1.27、loopback）一次代表性运行：

| 场景 | 结果 | 预算 |
| --- | --- | --- |
| 50 并发相同重复提交 | 券商 `PlaceOrder` 调用 = **1**，50 个响应均 200 且体完全一致；合并后 P95 ≈ 24–35ms、P99 ≈ 26–35ms | 下发 1 次；P95 ≤ 200ms、P99 ≤ 400ms ✅ |
| 100 个不同键 POST（并发 20） | P50 ≈ 21–26ms，P95 ≈ 30–79ms，P99 ≈ 32–104ms | P95 ≤ 200、P99 ≤ 400 ✅ |
| GET /orders/{id} ×100 | P95 ≈ 24–35ms，P99 ≈ 24–104ms | ✅ |
| PUT /orders/{id} ×100（不同订单） | P95 ≈ 23–27ms，P99 ≈ 24–28ms | ✅ |
| DELETE /orders/{id} ×100（不同订单） | P95 ≈ 24ms，P99 ≈ 24ms | ✅ |
| 10 并发同单改单 | 10/10 成功，券商 Modify 调用 = 10，区间最大重叠 = 1 | 串行 ✅ |
| 12 并发同单改/撤混合 | 响应仅 200/409；区间最大重叠 = 1；网关与券商终态一致 | 串行 + 终态守卫 ✅ |
| 关停排空（在途 300ms 下单） | drain ≈ **302ms**；在途 POST 200；排空期 health=503 draining、查询 200；关停后 health=unavailable、新单 503、券商未多下发 | ≤ 5s ✅ |
| 关停时上游卡死（操作超时 300ms） | 调用方收到明确 `504 context deadline exceeded`；drain ≈ 324ms | ≤ 5s，无切断 ✅ |

验证器共 39 项断言，连续多次运行（含 `go test -count=5` 与 `-race`）全部通过。
数值随机器负载有波动，但距预算有数量级余量。

## 4. 如何重复验证

### 4.1 一键脚本（推荐）

```bash
# Git Bash / Linux / macOS：构建 + 聚焦 Go 测试 + 端到端验证器
bash scripts/verify-orders.sh

# 透传参数给验证器，例如调整样本数/延迟/并发
bash scripts/verify-orders.sh -samples=200 -delay=20ms -concurrency=50

# 额外对聚焦测试启用 race 检测
VERIFY_RACE=1 bash scripts/verify-orders.sh
```

Windows PowerShell（原生）：

```powershell
powershell -ExecutionPolicy Bypass -File scripts\verify-orders.ps1
# 或
$env:VERIFY_RACE=1; powershell -ExecutionPolicy Bypass -File scripts\verify-orders.ps1
```

Make：

```bash
make verify-orders          # 测试 + 验证器
make verify-orders-race    # 带 -race
```

### 4.2 只跑 Go 测试

```bash
go test -count=1 -timeout 240s -v -run 'TestOrder|TestIsOrderMutationRoute' ./internal/server/
go test -race  -count=1 -timeout 300s -run 'TestOrder|TestIsOrderMutationRoute' ./internal/server/
```

关键测试：

- `TestOrderConvergence_50DuplicateSubmissionsDispatchOnce`
- `TestOrderIdempotency_ParameterMismatchRejectedAndOriginalReplayed`
- `TestOrderIdempotency_ScopedPerAccount`
- `TestOrderSerialize_ConcurrentModifyAndCancel`
- `TestOrderFailure_TimeoutReconcilesAndRetryDispatchesOnce`
- `TestOrderFailure_DefinitiveRejectionCached`
- `TestOrderShutdown_DrainsInFlightAndHealthReflectsUnavailable`
- `TestOrderShutdown_StuckOperationFailsExplicitlyWithinBudget`
- `TestRun_GracefulShutdownOnSIGTERM`（Unix 下真实投递 SIGTERM；Windows 跳过，
  同一 `Shutdown` 路径由上面两个测试覆盖）

全量 `go test ./...` 在本机（Windows）已全部通过；并顺手修复了
`internal/fsutil` 原子写在 Windows 高并发 rename 下的瞬时 `Access is denied`
（有限退避重试）以及该测试的 Unix 权限位断言的平台差异。

### 4.3 直接运行可观察的验证器

```bash
go run ./cmd/orderverify                      # 7 场景 / 39 断言，失败退出码 1
go run ./cmd/orderverify -h                   # -delay -concurrency -samples -serve -addr
```

报告中可直接观察：

- **下发次数**：每个场景打印 `broker PlaceOrder dispatch count = N`、
  `broker ModifyOrder calls=... CancelOrder calls=...` 与 `MaxOverlap`
  （模拟券商 `orderlab.Upstream` 的原子计数器与操作区间是权威计数）。
- **响应耗时**：每个端点打印 n、P50/P95/P99，并逐条对照 200ms/400ms 预算断言。
- **关停结果**：场景 [6]/[7] 打印 drain 时长、在途请求状态、排空期 health 体、
  排空期查询状态、关停后 health 与新单 503。

### 4.4 活体服务器 + 手工 curl + 真实信号

```bash
go run ./cmd/orderverify -serve -addr 127.0.0.1:18099
```

按启动日志中的 curl 示例操作。观察下发次数有两种方式：

1. 同一 `client_order_id` 并发 50 次 POST 后，重复请求均返回同一 `order_id`；
   服务器端协调器只下发一次（自动化场景给出权威计数）。
2. 对进程发送 SIGTERM（Linux/macOS：`kill -TERM <pid>`；容器中由编排系统发送），
   观察日志 `order drain started ... active_order_ops=N` → 各请求响应 →
   `order drain complete` → `shutdown complete`；进程退出时打印
   `Broker-side counters: PlaceOrder=... ModifyOrder=... CancelOrder=...`。
   同时可在排空期间 `curl -i http://127.0.0.1:18099/health` 看到 503 `draining`，
   对已有订单的 GET 仍为 200。

也可以用真实网关入口 + `examples/custom-broker-server` 同款自定义券商方式嵌入
`pkg/server`，通过 `Server.Shutdown(ctx)` 或 `Run()` 的信号处理获得相同行为。

## 5. HTTP 语义速查

| 请求 | 行为变化 |
| --- | --- |
| `POST /accounts/{id}/orders` 带相同 `client_order_id`（或 `Idempotency-Key`）+ 相同参数 | 首次下发；并发/重试返回首次结果（同状态、同 order_id、同响应体） |
| 同键但参数不同 | `409`，错误信息含 `idempotency key reused with different order parameters`，不下发 |
| 不带幂等标识 | 与旧行为一致，每次都下发 |
| `PUT/DELETE /accounts/{id}/orders/{oid}` 并发 | 同单串行；订单已知终态后的迟到写返回 `409`（`order already reached a terminal state`），不到券商 |
| 上游超时/5xx/网络错误 | 尝试按 client_order_id 或 order_id 对账；收敛为成功或返回明确 `504/502/4xx`；幂等记录终态化 |
| 关停排空期间 `GET /health` | `503`，`status`/`drain_state` 为 `draining`，含 `active_order_operations` |
| 关停完成后 `GET /health` | `503`，`status=unavailable` |
| 排空/关停后新的订单变更 | `503` `server is shutting down...`（JSON 信封，带 `Retry-After`） |
| 排空期间查询类请求 | 正常返回（200/对应错误），不被闸门拦截 |

## 6. 边界与部署说明

- 协调器状态（幂等记录、订单状态、同单锁）是**单进程内**的，适合当前单网关实例
  前面有负载均衡的部署；幂等键在进程重启后不保留（响应缓存/锁为内存态）。
  若未来多副本水平扩展并要求跨副本 exactly-once，需要把幂等记录与订单锁下沉到
  共享存储（Redis/数据库），或在负载均衡层按 `account_id` 粘性路由；现有
  `internal/orderctxstore` 的原子持久化可作为订单上下文落盘的基础。
- 对账能力依赖券商适配器实现可选的 `FindOrderByClientOrderID` / 已有的 `GetOrder`；
  内置适配器目前均实现 `GetOrder`（订单查询路由已在用），按客户端订单号对账的
  可选接口由验证用模拟券商与未来支持 client order id 的适配器实现。即使没有对账能力，
  模糊失败也会返回明确错误且幂等层保证同键不重复下发，不会留下网关侧中间态。
- 关停预算常量 `shutdownDrainTimeout = 5s`、`drainOperationBudget = 4s`
  （`internal/server/server.go`、`order_coordinator.go`），可按编排的
  `terminationGracePeriodSeconds` 调整；`ServerOptions.OrderOpTimeout` 控制单次
  下游调用的常规超时（默认 15s）。
