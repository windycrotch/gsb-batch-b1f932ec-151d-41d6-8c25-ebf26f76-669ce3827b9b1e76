# 网关单会话确定性接管 — 验收说明

本目录包含本次修复的权威会话状态机 `gate/session` 与全部可重复验收用例。
任务要求的每一条验收标准都有对应的自动化断言，可反复运行复现。

## 1. 修复要点（对应原始缺陷）

原实现中同一账号在两台设备登录时存在以下问题：

1. `WSConn.pid` 在登录后被直接覆盖为账号角色进程 PID，导致连接清理时
   `ServeStop` 错投到角色进程；旧连接（含被踢连接）的延迟清理可能触发
   角色 `stop()`，**把新会话误踢**。
2. 在线表 / 离线表 / 离线计时是 `GateActor` 里的三个裸 map + 递减计数器，
   登录接管、断线、30s 钟摆到期、关停多条路径并发修改，缺少世代围栏，
   交错请求下会出现“同一账号同时在两张表”“计时被反复重置导致长期不恢复”
   “重复到期产生重复 Logout/结算”。
3. 接管链路中存在多处最长 3s 的同步 `RequestFuture`，旧连接关闭经过
   多跳 actor 且无完成时限，抖动重连后恢复慢、甚至登录失败。
4. 关停时 `handlerStop` 固定等待 3s+2s，`main` 退出前又无条件等待 10s，
   关停接近/超过 15s；且关停后没有在状态层拒绝新登录。

修复后的结构：

- **`gate/session.Manager`（纯标准库、线程安全、确定性时钟）** 是账号
  会话的唯一权威表：
  - `Attach(account, conn, connID, role)`：原子分配单调递增 **Generation**，
    绑定新连接；若存在旧在线连接，返回带旧世代的 `Eviction` 由网关立即
    关闭；离线缓存被新登录接管时原子提升并清除到期时间（接管优先于到期）。
  - `Detach(account, gen, connID)`：只有令牌与当前世代完全匹配才把账号
    迁入离线缓存并设置单调时钟 `Deadline`；旧连接的迟到断开一律返回
    `false`，**这是“旧连接关闭不得误踢新会话”的围栏点**。
  - `ExpireDue()`：每个离线片段在锁内标记并删除，`LogoutEvent` 至多
    产生一次；重复扫描、与 `Attach` 竞争都不会重复通知/结算。
  - `Shutdown()`：置关停位（之后 `Attach` 返回 `ErrShuttingDown`），
    一次性返回在线+离线全部动作；离线角色各产生唯一一次 Logout；
    重复调用幂等。
  - `Histogram` 记录“接管提交 → 旧连接关闭完成”的 P50/P95/P99。
- **`gate` 包接线**：
  - `WSConn` 增加唯一 `id`、`account/gen` 令牌、`sync.Once` 幂等 `Close`；
    `ws.pid` 永远是本连接的 WS actor，业务消息改由 `ws.rsPid` 路由到
    角色进程；新增 `kickClose` 经 FIFO `msgCh` 先写 `SLoginOut` 踢人帧
    再关连接，关闭耗时回填直方图。
  - 连接清理路径调用 `handleDisconnect → sessionHub.Detach`，成功才向
    `RoleActor` 发 `roleDisconnected`；`RoleActor` 侧同样按
    `(wsGen, wsConnID)` 围栏执行离线收尾。
  - `GateActor` 删除三张裸表，在线/离线/广播/货币路由全部走 `sessionHub`；
    到期收割 `reapOffline` 负责停止缓存角色并向 dbms/房间发送**唯一一次**
    `pb.Logout`；扫描周期由 30s 改为 1s，过期条目及时清理。
  - 关停顺序改为：先关 WS 监听并断开全部连接（拒绝新连接，等待清理完成）
    → `Stop()` 调 `GateActor.handlerStop`（`sessionHub.Shutdown` 覆盖
    在线/离线角色、下发下线信号与唯一 Logout、有界 drain 2s）→ 主进程
    仅再冲刷 0.5s 即退出。端到端关停实测约 2.0s（预算 15s）。

## 2. 验收命令（推荐，零外部依赖）

`gate/session` 包只依赖 Go 标准库，仓库根目录的最小 `go.mod`
（`module gohappy`）即可在任意 Go 1.21+ 环境运行，无需 mongodb、
无需完整 GOPATH 依赖：

```bash
# 全量验收用例（接管围栏 / 离线唯一通知 / 到期-接管竞争 / 关停 /
# 交错混沌一致性 / 200 并发×3 轮性能阈值），重复 3 遍
go test ./gate/session/... -count=3

# 竞态检测
go test -race ./gate/session -count=1

# 独立压测入口：200 账号 × 25 循环 × 3 轮，打印 P50/P95/P99，
# P95>300ms 或 P99>800ms 或状态不一致时退出码非 0
go run ./gate/session/cmd/stress
```

一键脚本（Git Bash）：

```bash
bash run-acceptance.sh
```

该脚本依次执行：`go test ./gate/session/... -count=3`、
`go test -race ./gate/session`、`go run ./gate/session/cmd/stress`。

## 3. 真实 websocket 端到端验收（含生产接线）

`gate/session_e2e_test.go` 启动真实 `WSServer`（HTTP 升级、gorilla
读写泵、protoactor WS actor、真实 pb 编解码与 `LoginCheck`），用内存
桩替代 dbms，驱动生产登录/接管/清理/关停代码：

- `TestSessionAcceptanceWS_TakeoverAndFencing`：同账号 A→B→C 三次接管，
  断言旧连接收到 1513(`SLoginOut`) 帧并在 2s 内关闭、新连接 300ms 内
  不被关闭、世代单调。
- `TestSessionAcceptanceWSStress200ThreeRounds`：200 并发账号、
  3 轮 × 每轮 6 次真实 WS 接管（每轮 1200 个服务端延迟样本），
  断言每轮服务端 P95≤300ms、P99≤800ms、样本数与一致性不变量。
- `TestSessionAcceptanceWS_ShutdownFlow`：50 在线连接 → 关 WS 服务 →
  `GateActor.handlerStop` 真实关停流程，断言全部客户端关闭、50 个离线
  角色各恰好 1 次 Logout、关停 <15s、之后 `Attach` 返回
  `ErrShuttingDown`。

在已备好历史依赖的环境中运行：

```bash
bash scripts/run-ws-e2e.sh
```

该脚本会在仓库外构建一个 module 副本（通过 goproxy.cn 解析历史依赖、
以本地 replace 提供裸导入的 `utils`/`go-logging`/`api`），同步当前
`gate/` 源码后执行上述用例。也可直接在具备完整 GOPATH/vendor 依赖的
原始布局中：

```bash
go test ./gate -run 'TestSessionAcceptanceWS' -count=1 -timeout 300s -v
```

> 注：仓库自带的 `gate/*_test.go` 中 `node_test.go`/`ws_test.go`/
> `rs_test.go` 是 2018 年的手工联调测试（含 `console.ReadLine()` 与
> 阻塞式 `TestRunServer`），不应作为自动化验收入口；本任务的可重复
> 验收以 `gate/session` 测试与 `SessionAcceptanceWS*` 为准。

## 4. 本机实测结果（Windows 11 + Go 1.27.4）

纯状态机压测（`go run ./gate/session/cmd/stress`，连续多次）：

```
round=1 samples=4000 p95=0s      p99=0s      max≈1.0ms  pass=true
round=2 samples=4000 p95=0s      p99=0s      max≈0.5ms  pass=true
round=3 samples=4000 p95=0s      p99=0s      max≈1.5ms  pass=true
ACCEPTANCE PASS: P95<=300ms P99<=800ms and state consistent
```

真实 WS 端到端 200 并发 × 3 轮（`TestSessionAcceptanceWSStress200ThreeRounds`）：

```
WS stress round=1 serverSamples=1200 p95=2.02ms p99=4.07ms  max=7.07ms
WS stress round=2 serverSamples=1200 p95=5.29ms p99=9.21ms  max=13.43ms
WS stress round=3 serverSamples=1200 p95=1.03ms p99=3.11ms  max=7.98ms
client-observed takeover->close: n=3600 p95=2.01ms p99=5.10ms max=10.55ms
--- PASS (3 轮结果稳定，距阈值有 60~150 倍余量)
```

关停 E2E：`shutdown flow elapsed=2.00s (budget 15s), logout events=50`
（50 个缓存角色恰好 50 次正式下线通知）。

`go test -race ./gate/session` 通过；WS E2E 组合用例多次重复运行均通过
（含 `-count` 重复与连续多进程复跑）。

## 5. 一致性不变量（被测试持续断言）

- 每个账号在 `Manager` 中至多一个条目、一个 Phase；
- `PhaseOnline` 必绑定非空连接与 ConnID；`PhaseOffline` 必无连接且有
  非零 Deadline；
- Generation 单调递增；任何 `Detach`/关闭事件的 `(gen,connID)` 与当前
  不符即被忽略；
- 每个离线缓存片段的 `LogoutEvent` 最多一次（到期/接管/关停三路径互斥）；
- 压测结束后在线数恰等于账号数、离线数为 0、`ConsistencyError` 为 nil。
