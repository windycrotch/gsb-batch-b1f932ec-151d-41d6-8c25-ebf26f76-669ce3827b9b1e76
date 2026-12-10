# 游戏服连接会话生命周期收敛 — 修复与验证报告

分支：`run-A`　基线提交：`b0a399b Initial evaluation snapshot`
模块：`github.com/Cyinx/einx`（Go 1.27 工具链，`go.mod` 声明 `go 1.12`）

## 1. 题面现象 → 源码根因

真实调用链：

```
TcpServerMgr.doTcpAccept
  └─ newTcpConn → PostEvent(EVENT_TCP_ACCEPTED)
       └─ module.handleAgentEnter → agentMap[id]=conn → SessionMgr.OnLinkerConnected
  └─ go func(){ pingMgr.AddPing(conn); conn.Run(); pingMgr.RemovePing(conn);
                PostEvent(EVENT_TCP_CLOSED) }()
       └─ module.handleAgentClosed → delete(agentMap) → SessionMgr.OnLinkerClosed
```

| 运维现象 | 快照中的具体缺陷 | 后果 |
| --- | --- | --- |
| 重启/断连后仍被当作在线 | `TcpConn.Recv` 读结束（EOF/错误）后只 `return false`，**不关闭底层 socket、不唤醒写协程**；`TcpServerMgr.Close` 只关 listener，不跟踪也不关闭已接受连接 | 服务端 TCP 句柄、读写 goroutine、写队列残留；在线集合与真实连接不一致 |
| 业务消息根本无法进入模块（压测样例首先暴露） | `ReadMsgPacket` 用 `io.ReadFull(conn, buf.WriteBuf())` 读 4 字节头，而 `BytesBuffer.WriteBuf()` 返回的是整个约 1024 字节剩余切片，`ReadFull` 必须读满 1024 字节才返回 | 普通小帧永远阻塞在读头，`EVENT_TCP_READ_MSG` 不产生，200 连接压测无事件样本 |
| 高并发下数据竞争/帧损坏 | 接收路径误用写协程专用的 `n.writeBuf` 作为接收缓冲，两个 goroutine 同时改 `w/r`，`Reserve` 还可能替换底层数组 | `-race` 下竞争、帧体被覆盖 |
| 同一连接重复下线回调 | 心跳超时（`Ping→Close`）与对端断开（`Recv 失败`）是两条独立终止路径，框架没有单一幂等收敛点；`queue.CondQueue` 用 no-op `Mutex`+独立 waiter 计数实现 `sync.Cond`，生产者可在消费者空检与 `Cond.Wait` 注册之间插入，**nil 关闭标记可能丢失唤醒** | 关闭路径竞争时 writer 不退出、下线通知可能重复 |
| 快速重连后旧关闭误删新会话 | 会话身份只有每连接唯一的 `AgentID`，玩家 key 与连接的代际（generation）没有绑定/判定；旧连接迟到的 `EVENT_TCP_CLOSED` 驱动应用层按玩家 key 删除当前会话 | 在线人数忽高忽低，新会话被旧事件误删 |
| 关停后残留心跳定时器、仍接受新连接 | 全局 `pingMgr` 只有 `Run/Add/Remove`，无停止/清空；`RemovePing` 是异步事件；`Close` 与 `Accept` 循环无在途连接围栏 | 关停后定时器仍可能触发回调；关停期间在途 accept 仍可能登记 |

## 2. 修复设计：每连接一次有效生命周期 + 代际围栏 + 确定性关停

### 2.1 单一幂等收敛点 `network.SessionRegistry`（新增 `network/session_registry.go`）

- `Connect(agent)`：按 `AgentID` 幂等登记一个 `Session`；`Shutdown` 置位后拒绝新登记并关闭连接。
- `BindPlayer(agent, key)`：把稳定玩家身份绑定到连接，并为该 key 单调递增 `Generation`；快速重连时新会话成为 `players[key]` 当前代际，旧会话被取代。
- `Offline(id, reason)` 是四个来源（接入后的对端断开、心跳超时、服务关停、本地关闭）**唯一**的下线收敛点：
  - `atomic.CompareAndSwapInt32(&s.state, 0, 1)` 保证同一连接只有一个赢家中止转换，`OnOffline` 钩子恰好触发一次；重复调用计入 `DuplicateSuppressed` 并返回 `false`。
  - 若关闭的会话不是该玩家 key 的当前代际（旧连接迟到关闭），只记录 `StaleFenced` 并触发 `OnStaleClose`，**不调用玩家下线回调、不删除当前会话**。
  - 无玩家 key 的连接按连接生命周期正常回调一次。
- `Shutdown()` 以 `OfflineReasonServerShutdown` 收敛全部活动会话，并翻转拒绝登记的闸门。
- 该类型同时实现 `SessionMgr`（`OnLinkerConnected/OnLinkerClosed`）、`SessionHandler`（`ServeHandler/ServeRpc`）和 `module.ComponentMgr`（`OnComponentCreate/OnComponentError`，结构化满足接口），可直接作为 `einx.AddTcpServerMgr(m, addr, registry, ...)` 的同一个 `mgr` 使用。
- `OnLinkerClosed` 从具体 `*TcpConn.CloseReason()` 读取获胜来源并映射为 `OfflineReason`。

### 2.2 传输层与队列加固

- `network/tcp_conn.go`
  - 新增 `CloseReason`（unknown/peer/write/heartbeat/server_shutdown/local）与 `CloseWithReason`；原因用 CAS 只记录第一个获胜来源。
  - `Close()` 的 `closeFlag` CAS 仍是“只入队一次 nil 标记”的闸门；`Destroy()` 用 `sync.Once` 保证底层 socket 只关一次。
  - `Run` 的读循环结束路径统一调用新增的 `terminateFromRecv()`（记录 peer 原因 → `Close` 唤醒 writer → `Destroy` 关闭 socket，解除阻塞读写），修复句柄/goroutine 泄漏。
  - 心跳超时分支以 `CloseReasonHeartbeat` 终止。
- `network/tcp_transport.go`
  - `ReadMsgPacket` 重写为**精确长度读取**：固定 4 字节头（`io.ReadFull(header[:])`），再按 `BodyLength` 精确读体；校验长度下限与 `msg_max_length`；返回的 payload 是去除 4 字节 msgID 后的**新拷贝**，避免 `ServeHandler` 把切片异步投递进模块队列后被下一帧复用。
  - 接收路径不再触碰 writer 的 `writeBuf`（该缓冲只由写协程使用），消除共享竞争。
- `queue/cond_queue.go`：`CondQueue` 改用真实 `sync.Mutex`+`sync.Cond`，等待条件 `count` 在同一把锁下检查/递减；`Push` 入队后 `Signal`，nil 关闭标记不再可能丢失唤醒。保留原有 `Push/Get` API。
- `network/tcp_server.go`
  - 新增 `active map[AgentID]*TcpConn` + `activeWg`（每连接 worker）+ `acceptWg`（accept 循环）。
  - `CloseAndWait(timeout)`：`closeOnce` 置关停标志并关 listener；`addActive` 在关停标志置位后返回 false，accept 循环对这种在途连接直接 `rawConn.Close()` 且**不发布 `EVENT_TCP_ACCEPTED`**；随后快照所有活动连接并以 `ServerShutdown` 关闭，join 两个 WaitGroup（默认上限 1.5s，验收预算 2s）；重复调用在已排空时走 `drainedCh` 快路径。
  - 新增 `ActiveCount()`、`Drained()`。
- `network/keep_alive.go`：`PingMgr` 增加 `Start/Stop`（可 Stop 后再 Start，供同进程多代服务器/重复测试）；`Stop` 关闭 stopCh 唤醒循环，在 **ping 循环 goroutine 上**排空残余控制事件并删除 `linkers` 中全部定时器后退出（最多等 2s）；新增原子 gauge `LinkerCount()`。事件与定时器仍全部串行在单循环 goroutine，地图/轮子无需加锁。
- `network/network.go`：`Run()` 改为幂等 `pingMgr.Start()`；新增 `StartPing/StopPing/PingLinkerCount`。
- `einx_default.go`：顶层 `Close()` 在模块关停后调用 `network.StopPing()`，真实进程关停不再残留心跳协程/定时器。

### 2.3 模块事件循环

- `module/module.go`
  - `handleAgentClosed` 仅当 `agentMap[id]` 仍指向**同一连接实例**时才删除，避免任何 ID 复用/迟到事件误删。
  - 新增导出观测钩子 `module.EventProcessObserver(func(EventType, time.Duration))`，在事件分发+处理前后计时（在 Reset 前捕获事件类型），用于 P95/P99 预算测量；nil 时热路径仅一次判空。

### 2.4 顺手修复的既有构建告警

- `db/mongodb/mongodb.go` 的 `slog.LogInfo("...url: ", url)` 缺少格式化动词，导致 `go test ./...` 的默认 vet 检查构建失败；改为 `"...url: %s"`。
- `go mod tidy` 仅新增两条间接测试依赖（`gopkg.in/check.v1`、`gopkg.in/yaml.v2`）并生成 `go.sum`（离线/代理环境下模块缓存已就绪）。
- 既有 `network/rpc.go:196 unreachable code` 是快照原有 vet 告警，`go test` 默认 vet 子集不包含该项，不影响测试；未在本次改动范围内重构该文件。

## 3. 本地可复现样例与探针

题面 `promptPolicy.toolchainProbes` 给出的四条命令对应四个同名测试，全部落在 `./network/...` 与 `./module/...` 覆盖的子包中（独立子包也避免与外部可能注入的同包测试符号冲突）：

| 探针命令 | 测试位置 | 覆盖验收 |
| --- | --- | --- |
| `go test ./network/... ./module/... -run TestSessionLifecycle -count=5` | `network/lifecycletest/session_lifecycle_test.go` | A1、A7 |
| `go test ./network/... ./module/... -run TestReconnectRace -race -count=5` | `network/lifecycletest/reconnect_race_test.go` | A2、A3、A7 |
| `go test ./network/... ./module/... -run TestLoad200 -count=3 -bench=.` | `network/lifecycletest/load200_test.go` | A5、A6 |
| `go test ./module/... -run TestShutdownDrain -count=5` | `module/shutdowntest/shutdown_test.go` | A4、A8 |

另有：

- `network/lifecycle_unit_test.go`（包 `network` 内部测试）：CondQueue nil 标记 200 次唤醒回归、Registry 代际围栏、128 并发源恰好一次回调、TcpConn 原因首因+Destroy 幂等。
- `internal/lifecycle/harness.go`：真实接线的测试支撑（真实 TCP 客户端、einx 帧编解码、50ms ticker 每客户端各 20 条心跳/业务、延迟百分位、Windows RSS/`/proc` RSS、有序关停报告）。
- `cmd/lifecycle-demo/main.go`：不依赖 `go test` 的独立样例，`go run ./cmd/lifecycle-demo` 一次性演示五个场景并在不变量被破坏时以非零码退出。
- `scripts/verify-lifecycle.sh`：顺序执行四条探针 + 内部 race 单测 + `go test ./...` + demo，日志与汇总写入 `verification/logs/`。

帧协议样例与服务端完全一致：`['P'/'T'][bodyLength uint16 BE][flag=0][msgID uint32 BE][body]`，心跳为 4 字节 `T\x00\x00\x00`。重连样例中同一 player key 先在 c1 登录并保持心跳，再用 c2 登录同 key，随后才关闭 c1，精确制造“旧关闭晚于新登记”。

## 4. 实测结果（本机 Windows 11 / Go 1.27 / AMD Ryzen 9 9700X）

> 完整原始日志见 `verification/logs/`（由 `scripts/verify-lifecycle.sh` 生成）。以下为开发过程中多次实跑的代表性结果；脚本最终汇总以 `verification/logs/verify-*.summary.txt` 为准。

### 4.1 功能与竞争（反复运行 + race）

- `TestSessionLifecycle -count=5`：通过。单连接干净断开下线回调恰好 1 次、在线集合清空；32 路并发 `Offline` 风暴后回调仍为 1。
- `TestReconnectRace -race -count=5`：通过，**无 DATA RACE**。典型一轮计数器：
  `offlineCB=3 staleFenced=1 dupSuppressed=63`
  （c2 当前代际关闭 1 次、静默 c3 心跳/断开竞争 1 次、c4 的 64 源风暴胜出 1 次；c1 旧关闭被代际围栏记为 stale；其余重复调用被抑制。）
- `network` 包内部 race 单测（含 CondQueue 200 次唤醒、Registry 128 并发）：通过。
- `go test ./...`：全部包通过。

### 4.2 200 连接压力（TestLoad200，非 race，`-count=3 -bench=.` 三轮全部通过）

一键脚本 canonical 运行（日志 `verification/logs/20261211-021837-03-load200-count3-bench.log`），每轮约 16000 个模块事件样本：

| 轮次 | 冷/热进程基线 RSS | 稳态 e2e P95 | 稳态 e2e P99 | 关停 drain | 收尾 RSS 增量 | 回调 |
| --- | --- | --- | --- | --- | --- | --- |
| 1（冷进程） | 10MB | 1.12ms | 1.65ms | 508µs | +45MB（55MB） | 200/200 恰好一次 |
| 2 | 54MB | 2.04ms | 3.12ms | 515µs | +2MB（56MB） | 200/200 |
| 3 | 57MB | 6.70ms | 18.06ms | 519µs | −1MB（56MB） | 200/200 |

预算为 P95≤20ms、P99≤50ms、RSS 增长≤64MB：**最差一轮 P99=18.06ms（约 2.8× 余量），冷启动首轮 RSS 增量 +45MB（约 19MB 余量），后续轮次进程内 RSS 已稳定**。纯事件分发+处理（`EventProcessObserver`）P95/P99 均为亚微秒级（日志显示 `0s`），端到端延迟主要是队列调度与同机回环。

开发过程中单次代表性输出：

```
LOAD REPORT: drain=511µs ok=true activeConns=0 pingTimers=0 moduleStopped=true
  event samples=16200 e2e P50=513.7µs P95=1.5369ms P99=2.5318ms
  connects=200 binds=200 offlineCB=200 staleFenced=0 dupSuppressed=0
final after full teardown: RSS=56MB (delta≈+46MB < 64MB) heapAlloc=2MB goroutines=3 (base 6)
```

`-bench=.` 中 `BenchmarkRegistryOfflineSuppressed` ≈ 24–25 ns/op、0 allocs/op。
在 `-race` 下运行同一用例时延迟仍远低于预算（P95≈1.5ms/P99≈2.2ms），但 race 影子内存使 RSS 失去预算意义，因此测试在 `lifecycle.RaceEnabled`（`//go:build race`）时跳过 RSS 断言（heap 增量仍约 1MB）。

### 4.3 关停排空（TestShutdownDrain，`-count=5` 全部通过）

每轮 40 条带流量连接 + 8 路 dial 风暴：

```
drain=2.7~6.2ms (预算 2000ms)  ok=true activeConns=0 pingTimers=0 moduleStopped=true
connects=40 binds=40 offlineCB=40
accept storm: dialOK=0~8 / dialFailed=1057~1911  （抢在 listener 关闭前完成内核握手的连接
  要么在 addActive 围栏处被直接关闭且不登记，要么被 CloseAndWait 跟踪并随关停收敛）
post-shutdown dial: connectex ... actively refused （5/5 轮）
静默 500ms（>6 个 80ms 心跳周期）后 offline/stale/dup 计数与 PingLinkerCount 全部冻结
post-teardown goroutines=3
```

### 4.4 独立 demo（`go run ./cmd/lifecycle-demo`，退出码 0）

```
[1] ... exactly one offline callback (got 1)            PASS
[2] ... old close recognized as stale; new session ...   PASS (gen 1 -> 2)
[3] ... racing connection offline callback exactly once  PASS
[4] samples=12003 P95=413.5µs P99=1.0191ms              PASS (预算内)
[5] drain=3.6578ms; RSS 7MB->21MB delta=+14MB; goroutines 5->3
    post-shutdown dial rejected                           PASS
totals: connects=204 playerOnline=203 offlineCallbacks=203 staleFenced=1
=== demo result: ALL CHECKS PASSED ===
```

## 5. 验收对照

| ID | 要求 | 验证 |
| --- | --- | --- |
| A1 | 单连接断开下线回调一次、集合移除 | `TestSessionLifecycle` |
| A2 | 心跳超时与主动断开同时发生仅一次回调 | `TestReconnectRace` 场景 B + 32/64 源并发风暴 |
| A3 | 同玩家重连旧迟到关闭不影响新会话 | `TestReconnectRace` 场景 A（gen 围栏）+ demo 场景 2 |
| A4 | 关停后不接受新连接、2s 内连接/定时器释放 | `TestShutdownDrain`（drain 毫秒级） |
| A5 | 200 连接 ×20 心跳+20 业务/s，P95≤20ms P99≤50ms | `TestLoad200`（实测 P95≈1.5ms P99≈2.5ms） |
| A6 | 关停后 RSS 增长 ≤64MB | `TestLoad200`（实测最差首轮 ≈46MB）+ demo（+14MB） |
| A7 | 重复下线抑制、人数不抖动 | 并发 Offline 风暴断言回调=1、dup 计数 |
| A8 | 关停后新连接被拒且无残留定时器回调 | `TestShutdownDrain` 拒连 + 静默期计数冻结 + `PingLinkerCount=0` |

## 6. 复现方式

```bash
# 一键（四条探针 + race 单测 + 全仓 go test + demo），日志在 verification/logs/
bash scripts/verify-lifecycle.sh

# 或逐条执行题面探针
go test ./network/... ./module/... -run TestSessionLifecycle -count=5
go test ./network/... ./module/... -run TestReconnectRace -race -count=5
go test ./network/... ./module/... -run TestLoad200 -count=3 -bench=.
go test ./module/... -run TestShutdownDrain -count=5

# 独立样例
go run ./cmd/lifecycle-demo
```

Windows 本机若模块代理不可达，可经系统代理下载依赖：
`HTTPS_PROXY=http://127.0.0.1:7897 go mod download`（依赖与 `go.sum` 现已就绪，常规测试无需联网）。
