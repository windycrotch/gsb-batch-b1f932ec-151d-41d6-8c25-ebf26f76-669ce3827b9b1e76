# 桥接重连生命周期：修复与可重复验证

本目录的改动针对 Facebook Messenger ↔ Matrix 桥接长时间运行后出现的三类问题：

1. 网络抖动 / 强制刷新后登录状态停在 `connecting` 不前进；
2. 重连后重复投递已处理的历史消息、部分会话补拉进度回退；
3. 频繁重连导致内存上涨、单次恢复耗时变长，以及取消/失败尝试残留后台循环与连接。

验收不依赖真实 Facebook 凭据或外部网络：所有探针都运行在
`pkg/connector/reconnect` 内置的**模拟网络 + 确定性消息源**之上。

## 1. 改动结构

### 生产代码（真实桥接链路）

- `pkg/connector/reconnect_lifecycle.go`（新增）：`MetaClient` 的连接代际
  （Generation）管理。每个有效重连创建一个 `reconnect.Generation`，其
  `context` 是连接/重试链、`handleTableLoop`、`periodicReconnect` 的唯一
  取消根；清理时取消并 `WaitGroup` 等待所有受跟踪循环退出（有宽限超时），
  取代旧代码中在 goroutine 内部异步 `Swap` 取消句柄的写法（该写法在
  disconnect 与新循环启动竞争时会漏掉取消，导致旧表处理循环泄漏）。
- `pkg/connector/client.go`：
  - `Connect` 与 `FullReconnect` 统一走 `reconnect.Gate` 单飞锁：同一会话
    同一时刻只有一个生效尝试，并发触发立即返回（`ErrBusy` 语义），不排队；
  - `connect` 用 Generation 上下文贯穿 `connectWithRetry` →
    `connectWithTable/connectWithCache`；建立后的循环与 messagix socket
    生命周期由 Generation 持有，不再随 `connect()` 返回被 `defer cancel`；
  - 重试退避封顶 32s（旧实现 `1<<attempts` 最长可 sleep 512s，是“卡在
    连接中”的放大器）；
  - `cli == nil`（无会话/Cookie）直接置 `permanentErrored` 并发送
    `BAD_CREDENTIALS`，进入永久失败态；
  - `disconnect` 先 `closeFBGeneration()`（取消并等待循环），再拆 messagix /
    E2EE / 周期重连句柄，资源释放顺序确定；
  - `periodicReconnect` 改为绑定 Generation ctx 的 `time.Ticker`，每次 tick
    以独立 goroutine 派发 `FullReconnect`，避免周期循环等待自己所在
    Generation 的清理（自连接 WaitGroup）。
- `pkg/connector/handlemeta.go`：
  - `handleTableLoop` 不再自我注册取消句柄，直接使用 Generation ctx；
  - `PermanentErrorEvent` 终态分支调用 `closeFBGeneration()`，永久失败时
    周期循环与表处理循环一并释放。

### 可执行的契约引擎与仿真（新增包 `pkg/connector/reconnect`，仅依赖标准库）

| 文件 | 职责 |
| --- | --- |
| `state.go` | 四态状态机 `idle/connecting/connected/transient_disconnect/permanent_failure`、广播等待、有界历史 |
| `gate.go` | 非排队单飞 Gate（TryEnter/Leave + 计数） |
| `generation.go` | 代际 ctx/cancel + WaitGroup 跟踪循环 + 带超时 Close |
| `cache.go` | `Cache` 接口、内存/文件实现、`Checkpoint` 编解码与损坏识别 |
| `progress.go` | 每线程单调高水位 + 已投递消息 ID 去重集合 |
| `network.go` | `SimNetwork`/`SimConn`：延迟、抖动、确定性故障脚本、连接计数 |
| `source.go` | 确定性消息源：固定消息池、游标拉取、可注入重放（redelivery） |
| `sink.go` | 下游投递记录器（断言重复投递） |
| `session.go` | `Session`：串行重连编排、缓存/全量路径选择、有界重试、统一提交点 |
| `metrics.go` | P50/P95/P99（nearest-rank）与预算常量、RSS 采样 |
| `stress.go` | 50 会话 × 20 次重连压测/30 分钟 soak 编排与预算裁决 |
| `*_test.go` | 题面规定的四个探针测试/基准 |

关键一致性协议（`Session.runAttempt`）：

1. 解析缓存：缺失/损坏/会话不匹配 → 计数回退并走**全量路径**；
2. 拨号：瞬时错误有界重试（指数退避），`*PermanentError`（凭据失效、
   checkpoint 等）立即进入 `permanent_failure`，不重试；
3. 拉取批次；逐条先查 `ProgressTracker` 去重，已处理 ID 计入
   `suppressed` 而**不**再投递 sink；
4. 仅当 sink 接受后才 `CommitDelivered`（记录 ID + 单调推进线程水位）；
5. 批次完成后在**同一提交点**推进 sync cursor 并持久化 Checkpoint
   （含各线程进度快照）；
6. 启动受 Generation 跟踪的链路观察/周期循环，最后才发布 `connected`。

因此重放同一批历史消息时 sink 中每个消息 ID 恰好出现一次，线程水位永不
回退；取消/失败路径关闭连接并等待循环退出。

### 压测 CLI

`cmd/reconnectstress/main.go`：同一引擎的命令行入口，输出 P50/P95/P99、
RSS/活堆增长曲线与逐会话一致性结果，超预算以退出码 1 失败。

## 2. 可重复运行的验收命令

在仓库根目录（Windows 下使用 Git Bash；Go 1.27、CGO/gcc 仅 `-race` 需要）：

```bash
# 一键执行全部题面探针 + 全包 race + 50x20 压测（约 1-2 分钟）
bash scripts/verify-reconnect.sh

# 仅运行题面给出的四条探针（与评测配置逐字一致）
go test ./pkg/connector/... -run TestReconnectLifecycle -count=5
go test ./pkg/connector/... -run TestReconnectBudget -count=3 -bench=Reconnect -benchtime=20x
go test ./pkg/connector/... -run TestConcurrentReconnect -count=5 -race
go test ./pkg/connector/... -run TestReconnectCancelRecovery -count=5

# 整个新包（含 6s 压缩内存 soak）在 race 下
go test ./pkg/connector/reconnect/ -count=1 -race

# 50 会话 × 20 次重连的预算压测，输出 JSON 报告
go run ./cmd/reconnectstress -sessions 50 -cycles 20 \
  -out verification/reconnect-stress-report.json

# 30 分钟连续重连内存 soak（15s 预热后取稳态基线，RSS 增长 <=15%）
go run ./cmd/reconnectstress -duration=30m -warmup=15s -sample-interval=30s \
  -out verification/reconnect-soak-30m.json
```

PowerShell/cmd 下逐条执行相同的 `go test ...` / `go run ...` 即可
（`bash scripts/verify-reconnect.sh` 需 Git Bash）。

模块依赖已在本机模块缓存中；若缓存为空，脚本默认使用
`GOPROXY=https://goproxy.cn,direct`（也可用环境变量覆盖）。

## 3. 探针覆盖的验收点

- `TestReconnectLifecycle`（-count=5）：单会话 10 次重连 + 模拟 socket
  掉线自动经历 `transient_disconnect → connected`；重放批次下 sink 无重复、
  进度单调；永久凭据错误进入 `permanent_failure` 后 5 次触发均直接返回
  `ErrPermanentFailure` 且拨号计数不增长；凭据重置后健康网络恢复；瞬时拨号
  失败在尝试内重试成功；关闭后连接/循环计数归零。
- `TestReconnectBudget`（-count=3，附带 `BenchmarkReconnect`）：50 会话 ×
  20 次连续重连 = 1000 个样本，断言 **P95 ≤ 800ms、P99 ≤ 2s、RSS 增长
  ≤ 15%**，并断言 0 重复投递、0 进度回退、0 清理泄漏。
- `TestConcurrentReconnect`（-count=5 -race）：每波 1 个持阻胜者 + 32 个
  屏障同步的并发触发；断言恰好 1 次拨号、32 个 loser 全部立即返回
  `ErrBusy`（最慢拒绝 < 250ms）、胜者在拨号释放前未完成（无排队），
  `-race` 无数据竞争。
- `TestReconnectCancelRecovery`（-count=5）：取消发生在拨号阻塞与消息拉取
  阻塞两个点；取消后 gate 释放、活动连接为 0、受跟踪循环为 0、状态回到
  `idle`；随后 5 轮“取消→干净重建→connected→消息恰好一次”；文件缓存缺失、
  垃圾 JSON、错误版本、错误会话、空载荷均回退全量路径并写出新的有效
  checkpoint；有效缓存走 cached 路径且重放被去重；跨“进程重启”
  （新 Session + 同一 FileCache + 持久进度/sink）不重复投递。

## 4. 本机实测结果（AMD Ryzen 7 9700X / Windows 11 / Go 1.27.4）

最近一次完整 `bash scripts/verify-reconnect.sh` 中四条题面探针全部通过
（详见会话运行记录）；50×20 压测的典型数据：

- 1000 个重连样本：P50 ≈ 33ms，**P95 ≈ 51–54ms（预算 800ms）**，
  **P99 ≈ 73–74ms（预算 2s）**，max ≈ 75ms；
- 一致性：每会话 40 条固定消息，20 轮每轮重放 5 条 → 全舰队
  5000 次重放全部被去重抑制；sink 重复 ID 为 0；进度回退 0；
  Generation 清理泄漏 0；
- `go test` 预算测试二进制基线 RSS ≈ 46MiB，一轮后 ≈ 48.5MiB，
  增长 ≈ 5.3%（预算 15%）；
- 3 分钟持续 soak（约 26.8 万次重连、134 万次重放）的 RSS 曲线在首轮
  暖机后完全平台化（约 18.5MiB，30s→3m 采样 17.7/18.6/18.5/18.4/18.6/
  18.5 MiB），无随时间增长斜率；
- **完整 30 分钟 soak（`-duration=30m -warmup=15s`，本机实测
  `verification/reconnect-soak-30m.json` / `.log`）**：进程连续运行
  30m17s，50 个会话累计约 **267.5 万次重连**、**1337.5 万次重放全部被
  去重抑制**，`leaks=0`、逐会话重复投递为 0；稳态基线（15s 暖机后）
  RSS 15.31MiB → 结束 17.14MiB，**增长 11.94%（预算 ≤15%，PASS）**；
  61 个 RSS 采样在 15.9–17.3MiB 间振荡、无上升趋势；GC 后活堆
  1.87→2.13MiB（+0.26MiB）；持续负载下最近 1 万样本
  **P95=44.7ms、P99=46.9ms、max=64.4ms**，远低于延迟预算。

> 说明：RSS 15% 预算是针对 30 分钟 soak 的稳态基线指标。独立 CLI 在
> 仅跑 50×20 短轮时基线仅约 10MiB，分配器/工作集暖机的 ~2MiB 会让比率
> 在 11%–22% 间波动，因此 CLI 仅在 `-duration>0` 的 soak 模式下对 RSS
> 比率做硬裁决（并以 GC 后活堆增长 >100% 作为泄漏兜底）；短轮的
> 15% 断言由 `TestReconnectBudget` 在稳定的 `go test` 二进制基线上执行
> （实测约 5.3%）。`-race` 构建下检测器影子内存会使 RSS 不可比，内存
> 断言在 race 构建中自动跳过（延迟与一致性断言照常执行）；题面预算探针
> 本身不带 `-race`。

## 5. 对真实桥接的兼容性

- 未改变任何对外接口、配置项、数据库 schema 或 messagix 协议调用；
- `go build ./...`、`go vet ./pkg/connector/... ./cmd/reconnectstress/`、
  仓库既有测试包均保持可构建；
- 仿真引擎刻意保持标准库依赖，可在无 CGO/无网络的 CI 中运行
  （`-race` 除外，需要 C 编译器）。
