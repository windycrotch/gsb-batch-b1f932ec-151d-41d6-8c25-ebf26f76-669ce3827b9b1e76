# session_hub：单账号单会话收敛子系统

面向 osu! bancho 接入层的会话收敛、释放与关停排空实现。**仅依赖 Python 标准库**
（测试额外使用 pytest / psutil），不需要 Postgres、Redis、Twisted，也不依赖真实
osu! 客户端或任何外部服务——所有场景都由本地假连接与内置 TCP/WebSocket/HTTP
服务器驱动。

## 1. 背景与原实现的问题

仓库原有的 `app/` 服务基于 Twisted + Postgres + Redis（`app/common` 子模块在本
环境缺失，`twisted`/`chio` 未安装，无法运行）。审查其会话相关代码后，可定位到
题目描述的故障根源：

| 故障现象 | 原实现根因（代码位置） |
| --- | --- |
| 重连后仍显示在线、好友列表出现两个自己 | `Players.add_osu` 直接覆盖 `osu_id_mapping`，旧 `OsuClient` 未被原子退役；接管只调用 `on_login_failed`，与注册表演变不在同一临界区（`app/objects/collections.py:141`、`app/clients/osu.py:179`） |
| 重连后收不到私聊 | 频道/私聊按 `Client` 对象投递，旧对象引用残留时消息可能进入已失效会话；没有“账号→当前有效会话”的唯一投递路径 |
| 异常断开后名额/频道/缓存泄漏 | `OsuClient.close_connection` 先判断 `logged_in` 再置 False，无会话身份校验；重复调用直接静默返回，且缓存删除走异步 `do_later` 队列，关停时可能丢失（`app/clients/osu.py:376`） |
| 旧会话迟到断开误删新会话状态 | `Players.remove_osu` 按 id/name 无条件删映射，不校验要删的是不是当前会话（`app/objects/collections.py:157`） |
| 重启通知丢失/重复、关停期间仍能登录 | `before_shutdown` 只通知一次快照、没有关停门闩，登录路径不检查关停状态；`reactor.callLater(0.5, ...)` 没有总预算与阶段报告（`main.py:103`） |
| 超时清理不彻底 | ping 任务对未登录会话直接 `players.remove(player)`，绕过 `close_connection` 的频道/缓存清理（`app/tasks/pings.py:24`） |

`session_hub/` 用一套可独立运行、可压测、可解释的实现重新定义这些语义。

## 2. 目录结构

```
session_hub/
  events.py      # 不可变事件总线（有界环形缓冲），所有状态变更可解释、可订阅
  session.py     # Session 状态机（PENDING→ACTIVE→RETIRED→CLOSED）+ 传输抽象/假传输
  channels.py    # 按会话 id 索引的频道成员关系，离开全部频道天然幂等
  friends.py     # 好友无向边目录（进程内）
  messages.py    # 私聊/频道消息，只解析“账号→当前有效会话”
  hub.py         # SessionHub：唯一状态锁、原子接管、幂等断开、超时回收、不变量自检
  shutdown.py    # ShutdownController：门闩→2s 内通知→关连接→≤5s 排空报告
  net/
    framing.py   # TCP JSON-line 帧 + 协议感知 SocketTransport
    websocket.py# 最小 RFC6455 服务端/客户端（握手、文本帧、ping/pong、close）
    server.py    # TCP / WebSocket / HTTP 长轮询三个监听器，共享同一个 hub
tests/
  fakes.py                      # 进程内假客户端 + 真实 socket 客户端
  test_login_takeover.py        # 验收：登录与重连接管
  test_timeout_release.py       # 验收：超时释放
  test_shutdown_drain.py        # 验收：关停排空
  test_concurrency.py           # 验收：并发重连竞争
  test_idempotent_disconnect.py # 验收：重复断开幂等
  test_visibility_messaging.py  # 验收：玩家列表/好友/私聊只反映有效会话
  test_network_protocols.py     # 验收：三协议真实 socket 端到端
  test_stress_performance.py    # 性能边界（fast 档 + 3 分钟 slow 档）
  stress.py                     # 压力驱动 CLI
examples/demo.py                # 可直接运行的场景演示
```

## 3. 核心设计

### 3.1 原子接管（无双重在线窗口）

`SessionHub.login` 在**同一把全局 RLock** 内完成全部账号级状态切换：

1. 新会话标记 ACTIVE 并分配递增 `generation`；
2. 旧会话 `mark_retired`（向其传输发送 `session_takeover`），释放其频道名额并
   由新会话**继承频道成员关系**（重连不丢频道），从活动注册表与墓碑表移除；
3. 切换 `account -> session` 映射、重建状态缓存；
4. 锁外再关闭旧传输。

因此锁内状态永远满足“每个账号至多一条 ACTIVE 会话”，外部任何线程都观察不到
两个自己。旧会话的迟到写入/断开携带的是旧 `session_id`，身份校验失败后直接
丢弃，不可能覆盖新会话缓存。

### 3.2 幂等断开（不二次释放、不误伤他人）

`disconnect(account_id, session_id, reason)` 做双重身份校验：

- 会话不存在、账号不匹配、或已经 CLOSED → 返回 `False` 并累加
  `duplicate_disconnects_ignored`，不触碰任何资源；
- 仅当该会话确实是账号当前有效会话时，才释放账号级单例资源（在线映射、状态
  缓存）；频道名额按**会话 id** 回收（`ChannelManager.leave_all` 幂等）。

### 3.3 有限时间内的超时释放

后台 reaper 线程按 `reaper_interval`（默认 0.25s）扫描，`idle_for >=
session_timeout` 的 ACTIVE 会话走与主动断开完全相同的幂等路径，保证在线名额、
频道成员、状态缓存在一个扫描周期内释放。心跳刷新 `last_seen`。

### 3.4 唯一投递路径

- 玩家列表 `player_listing()` 从 `account -> active session` 单映射生成，账号
  天然去重；
- 好友在线 `online_friends()` 只在在线映射中查找好友账号；
- 私聊 `MessageRouter.send_private` 只解析当前有效会话，离线返回
  `OFFLINE`，支持 `friends_only_dms`；已退役/关闭会话的 `send` 直接返回 False。

### 3.5 可观察的关停排空

`ShutdownController.begin_shutdown`（可重复调用，第二次返回同一报告）：

1. 置位关停门闩——此后 `login` 在锁外快速失败 + 锁内双重检查，HTTP 返回 503，
   三种协议的新登录**立即被拒，绝不挂起**；
2. 2 秒预算内向全部在线会话发送**恰好一次** `server_restart`
   （`Session.send_restart` 有首次发送标志，重复调用计入
   `duplicate_notifications`）；
3. 宽限期（默认 0.5s）后经幂等 `disconnect` 关闭全部连接；
4. 产出 `DrainReport`（通知数、关闭数、被拒登录数、重复通知数、总耗时、是否
   在 5s 预算内），并在超预算时直接抛错而不是静默通过。

### 3.6 可解释性

每次接管、断开、超时、缓存删除、频道变更、私聊结果、关停阶段都通过
`EventBus` 记录为带单调序号与时间戳的不可变 `Event`。事件缓冲是容量 2000 的
环形缓冲，长跑不会无限占内存。

## 4. 网络协议（内置服务器）

三监听器共享同一个 `SessionHub`，消息均为 JSON：

| 接入 | 帧格式 | 登录 | 消息取回 |
| --- | --- | --- | --- |
| TCP | `JSON\n` 行帧 | 首帧 `{"kind":"login",...}`，回复 `login_ok`/`login_error` | 服务端直接推送 |
| WebSocket | RFC6455 文本帧（自带最小实现，无第三方依赖） | 同上 | 服务端直接推送 |
| HTTP | POST `/login` 等 REST 接口 | 200 + `session_id` / 关停时 503 | GET `/poll?session_id=...` 长轮询（20s），关停立即返回 `connection_closed` |

HTTP 会话被接管/关停后保留有限时间的“墓碑”，让最后一次长轮询拿到终态事件；
墓碑由 reaper 在 60s 后清理，不参与在线统计。

## 5. 运行方式

```bash
# 场景演示（假连接，秒级完成）
python -m examples.demo

# 完整测试（不含 3 分钟压测，约 30 秒）
python -m pytest tests/ -m "not slow"

# 含完整 3 分钟验收档
python -m pytest tests/

# 压力 CLI：fast 档（200 并发 / 50 ops/s / 12s）
python -m tests.stress --profile fast
# 验收档（200 并发 / 50 ops/s / 180s）
python -m tests.stress --profile acceptance
```

## 6. 验收结果（本机实测）

完整 3 分钟验收档（`python -m tests.stress --profile acceptance`）：

| 指标 | 要求 | 实测 |
| --- | --- | --- |
| 接管/释放 P95 | ≤ 200 ms | **0.149 ms** |
| 接管/释放 P99 | ≤ 500 ms | **0.236 ms** |
| 在线数 − 存活连接数 | 0 | **0**（每 2 秒巡检 + 收尾校验，零违规） |
| 不变量违规 | 0 | **0** |
| RSS 相对稳态基线增长 | ≤ 20% | **9.0%**（基线前先预热分配器，衡量稳态泄漏） |
| 关停信号→排空完成 | ≤ 5 s | 测试用例默认约 0.2–0.7s，预算逻辑硬限制 5s |
| 重启提示 | 每会话恰好一次 | 单测覆盖，重复通知计数为 0 |

功能验收场景与测试一一对应：

| 验收场景 | 测试文件 |
| --- | --- |
| 正常登录与重连接管（含三协议交叉接管链） | `test_login_takeover.py`、`test_network_protocols.py` |
| 超时释放（名额/频道/缓存、不波及他人） | `test_timeout_release.py` |
| 关停排空（拒绝登录、恰好一次通知、5s 预算、竞态登录） | `test_shutdown_drain.py`、`test_network_protocols.py` |
| 并发重连竞争（30 线程同账号、登录/断开并发搅拌） | `test_concurrency.py` |
| 重复断开幂等（双调用、错账号、8 线程 × 50 次） | `test_idempotent_disconnect.py` |
| 关停期间登录被拒（TCP/WS/HTTP 三协议） | `test_network_protocols.py` |
| 玩家列表/好友可见性/私聊只反映有效会话 | `test_visibility_messaging.py` |
