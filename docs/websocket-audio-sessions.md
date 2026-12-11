# WebSocket 音频会话：协议与生命周期

本文说明 `/ws` 上音频会话的归属、顺序、幂等与关停语义，对应实现见
`internal/server/`（`handlers.go`、`session_manager.go`、`audio_tasks.go`、
`connection.go`、`server.go`）。

## 1. 归属模型

会话（session）隶属于**单个 WebSocket 连接**。每个连接各自持有自己的
`SessionManager`，因此不同标签页 / 浏览器永远不会共享音频缓冲或结果。

- 同一连接内，每个 `session_id` 拥有**独立 buffer**，互不覆盖。
- 不同连接上的同名 `session_id` 也不共享数据（归属以连接为界）。

## 2. 控制消息

均为 JSON 文本帧，`type` 决定语义；`session_id` 为会话标识。

| type            | 作用                                                        |
| --------------- | ----------------------------------------------------------- |
| `audio_start`   | 开始会话，分配独立 buffer。可带 `one_shot`。               |
| `audio_metadata`| 把后续二进制帧显式路由到某会话（可为尚未 start 的会话兜底）。|
| `audio_end`     | 结束会话：原子摘下 buffer，异步存储 + 转写 + 推送结果。     |

二进制帧默认追加到**当前会话**（最近一次 `audio_start`/`audio_metadata`
指向的会话）。

### 幂等语义

- 重复 `audio_start`：不会重置已有音频，仅把该会话重新设为当前。
- 重复 `audio_end`：会话只能被摘下一次；第二次起直接忽略，
  不会产生第二份存储或第二条完成消息。
- 未知会话的 `audio_end`：忽略，不触发存储。

### 顺序语义

每个连接只有一个读循环 goroutine，因此同一连接内
`audio_start → 二进制帧 → audio_end` 严格按到达顺序处理。
`audio_end` 之后到达的、无法归属的二进制帧会被丢弃（不会回退到别的会话，
避免跨会话串台）。

## 3. 结果消息

会话结束后，该会话会收到且仅收到：

```json
{"type":"audio_stored","session_id":"...","audio_url":"..."}
{"type":"recognition_complete","session_id":"...","text":"..."}
```

存储失败时以 `storage_error` 代替 `audio_stored`；转写失败时以
`recognition_error` 代替 `recognition_complete`。所有结果消息都带
`session_id`，客户端据此归属。

## 4. 生命周期与关停

- **连接断开**：取消该连接上所有在途任务 → 释放全部会话缓存 → 关闭连接
  → 等待任务退出。断开后不再写任何消息。
- **服务关停**（`Server.Shutdown`，默认 `5s`）：
  1. 进入 draining：拒绝新连接与新 `audio_start`；
  2. 等待在途 `存储/转写` 任务收敛；
  3. 超过 5s 仍未完成则取消剩余任务、关闭所有连接并释放缓存。

取消后（连接已断或已关停）的任务不会向连接写入任何消息。

## 5. 性能约束（参考实现）

- 单会话 200 段追加：P95 追加耗时约 1µs（远低于 20ms）。
- 20 会话并发结束：全部完成消息通常在数十毫秒内送达（< 3s 上限）。
- 录音期间内存随缓存音频线性增长；测试中 20×200×4KB 场景堆增量约 20MB
  （< 64MB 上限）。

上述指标由 `internal/server/session_test.go` 覆盖。
