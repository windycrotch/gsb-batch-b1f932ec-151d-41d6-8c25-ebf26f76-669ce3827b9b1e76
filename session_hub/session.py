"""会话与传输层抽象。

一个 :class:`Session` 代表某个账号在某一种接入方式（tcp / websocket / http）
下的一条在线会话。会话本身不关心字节是怎么来的，只通过 :class:`Transport`
协议向对端发送语义化消息（重启提示、被踢下线、私聊等），这样同一份状态机
可以同时驱动真实 socket 与进程内假连接。
"""

from __future__ import annotations

from enum import Enum
from typing import Any, Protocol, runtime_checkable
import itertools
import threading
import time


class LoginRejected(Exception):
    """登录被拒绝（关停中、账号无效等）。"""

    def __init__(self, reason: str, retry_after_ms: int = 0) -> None:
        super().__init__(reason)
        self.reason = reason
        self.retry_after_ms = retry_after_ms


class SessionState(str, Enum):
    PENDING = "pending"      # 已建立传输，尚未完成登录
    ACTIVE = "active"        # 当前有效会话
    RETIRED = "retired"      # 已被新会话接管
    CLOSED = "closed"        # 已断开（超时/异常/主动/关停）


@runtime_checkable
class Transport(Protocol):
    """会话对端的最小传输契约。"""

    @property
    def connected(self) -> bool: ...

    def send(self, message: dict[str, Any]) -> None:
        """发送一条语义化消息；对端已关闭时静默失败（不得抛出到状态机）。"""

    def close(self) -> None:
        """关闭底层连接；重复调用必须安全。"""


class FakeTransport:
    """进程内假传输：把消息写入队列，供测试与压力驱动直接断言。"""

    def __init__(self, label: str = "fake") -> None:
        self.label = label
        self._connected = True
        self._lock = threading.Lock()
        self.sent: list[dict[str, Any]] = []
        self.close_count = 0

    @property
    def connected(self) -> bool:
        with self._lock:
            return self._connected

    def send(self, message: dict[str, Any]) -> None:
        with self._lock:
            if not self._connected:
                return
            self.sent.append(message)

    def close(self) -> None:
        with self._lock:
            if not self._connected:
                return
            self._connected = False
            self.close_count += 1

    # --- 测试辅助 ---
    def messages_of(self, kind: str) -> list[dict[str, Any]]:
        with self._lock:
            return [m for m in self.sent if m.get("kind") == kind]

    def drain(self) -> list[dict[str, Any]]:
        with self._lock:
            out = self.sent
            self.sent = []
            return out


_session_counter = itertools.count(1)


class Session:
    """一条在线会话。

    生命周期状态迁移只允许：

    .. code-block:: text

        PENDING -> ACTIVE -> RETIRED -> CLOSED
                          \\-> CLOSED

    会话对象上不存放任何“账号级”单例资源（在线映射、状态缓存等），
    这些资源由 :class:`~session_hub.hub.SessionHub` 统一管理，从而保证
    重复断开只能影响本会话、不可能误删别的会话的状态。
    """

    def __init__(
        self,
        account_id: int,
        username: str,
        protocol: str,
        transport: Transport,
        remote: str = "local",
        clock=time.monotonic,
    ) -> None:
        if protocol not in ("tcp", "websocket", "http"):
            raise ValueError(f"unsupported protocol: {protocol}")

        self.session_id = next(_session_counter)
        self.account_id = account_id
        self.username = username
        self.protocol = protocol
        self.transport = transport
        self.remote = remote
        self._clock = clock

        self.state = SessionState.PENDING
        self.generation: int = 0          # 由 hub 在接管时分配
        self.created_at = clock()
        self.last_seen = clock()
        self.closed_at: float | None = None
        self.close_reason: str | None = None

        # 本会话加入的频道名集合（会话级，断开即随会话一起回收）
        self.channels: set[str] = set()
        # 玩家状态缓存（最后一次上报的游戏状态）
        self.status: dict[str, Any] = {}

        self._lock = threading.RLock()
        self._restart_notified = False
        self._takeover_notified = False

    # --- 基础属性 ---
    @property
    def active(self) -> bool:
        return self.state == SessionState.ACTIVE

    @property
    def closed(self) -> bool:
        return self.state == SessionState.CLOSED

    def touch(self) -> None:
        with self._lock:
            self.last_seen = self._clock()

    def idle_for(self, now: float | None = None) -> float:
        with self._lock:
            return (now if now is not None else self._clock()) - self.last_seen

    # --- 状态迁移（包级内部使用，外部只应通过 hub 调用） ---
    def mark_active(self, generation: int) -> None:
        with self._lock:
            if self.state != SessionState.PENDING:
                raise RuntimeError(
                    f"session {self.session_id} cannot activate from {self.state}"
                )
            self.generation = generation
            self.state = SessionState.ACTIVE
            self.touch()

    def mark_retired(self, successor_id: int) -> None:
        with self._lock:
            if self.state in (SessionState.RETIRED, SessionState.CLOSED):
                return
            self.state = SessionState.RETIRED
            if not self._takeover_notified:
                self.transport.send({
                    "kind": "session_takeover",
                    "session_id": self.session_id,
                    "successor_session_id": successor_id,
                    "message": "Your session was replaced by a newer login.",
                })
                self._takeover_notified = True

    def mark_closed(self, reason: str) -> bool:
        """关闭会话。返回 ``True`` 表示本次调用真正完成了关闭（幂等判定依据）。"""
        with self._lock:
            if self.state == SessionState.CLOSED:
                return False
            self.state = SessionState.CLOSED
            self.close_reason = reason
            self.closed_at = self._clock()
            self.transport.close()
            return True

    def send_restart(self, retry_in_ms: int) -> bool:
        """发送一次重启提示；返回是否为首次发送（用于恰好一次通知统计）。"""
        with self._lock:
            if self._restart_notified or self.state == SessionState.CLOSED:
                return False
            self._restart_notified = True
            self.transport.send({
                "kind": "server_restart",
                "retry_in_ms": retry_in_ms,
                "message": "Server is restarting.",
            })
            return True

    @property
    def restart_notified(self) -> bool:
        with self._lock:
            return self._restart_notified

    def send(self, message: dict[str, Any]) -> bool:
        """向本会话投递消息；会话已退出时返回 False。"""
        with self._lock:
            if self.state in (SessionState.RETIRED, SessionState.CLOSED):
                return False
            self.transport.send(message)
            return True

    def __repr__(self) -> str:  # pragma: no cover - 调试辅助
        return (
            f"<Session id={self.session_id} acct={self.account_id} "
            f"{self.protocol} {self.state.value}>"
        )
