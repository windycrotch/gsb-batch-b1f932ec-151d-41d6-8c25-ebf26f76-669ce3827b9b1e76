"""可观察事件总线。

会话接管、释放、关停排空等关键动作都会记录为一条不可变的 :class:`Event`，
测试与运维侧通过事件流即可还原“为什么当前是这份在线状态”，即题目要求的
“可解释的状态”。
"""

from __future__ import annotations

from dataclasses import dataclass, field
from enum import Enum
from threading import Condition
from typing import Callable, Any
import itertools
import time


class EventType(str, Enum):
    LOGIN_ACCEPTED = "login_accepted"
    LOGIN_REJECTED = "login_rejected"
    SESSION_TAKEOVER = "session_takeover"     # 旧会话被新会话接管
    SESSION_DISCONNECTED = "session_disconnected"
    SESSION_TIMEOUT = "session_timeout"
    CHANNEL_JOINED = "channel_joined"
    CHANNEL_LEFT = "channel_left"
    STATUS_CACHE_SET = "status_cache_set"
    STATUS_CACHE_DELETED = "status_cache_deleted"
    PM_DELIVERED = "pm_delivered"
    PM_OFFLINE = "pm_offline"
    PM_BLOCKED = "pm_blocked"
    SHUTDOWN_STARTED = "shutdown_started"
    SHUTDOWN_LOGIN_REJECTED = "shutdown_login_rejected"
    RESTART_NOTIFIED = "restart_notified"
    CONNECTION_CLOSED = "connection_closed"
    SHUTDOWN_COMPLETED = "shutdown_completed"


@dataclass(frozen=True)
class Event:
    """一条不可变的状态变更记录。"""

    seq: int
    type: EventType
    timestamp: float
    detail: dict[str, Any] = field(default_factory=dict)

    def __repr__(self) -> str:  # pragma: no cover - 调试辅助
        return f"Event(#{self.seq} {self.type.value} {self.detail})"


EventHandler = Callable[[Event], None]


class EventBus:
    """线程安全的事件缓冲 + 可选订阅。

    事件先落环形/线性缓冲（保留最近 ``capacity`` 条），再通知订阅者；
    订阅者回调内部抛异常不会影响状态机本身。
    """

    def __init__(self, capacity: int = 2_000) -> None:
        self._cond = Condition()
        self._events: list[Event] = []
        self._capacity = capacity
        self._counter = itertools.count(1)
        self._handlers: list[EventHandler] = []

    def subscribe(self, handler: EventHandler) -> None:
        with self._cond:
            self._handlers.append(handler)

    def emit(self, event_type: EventType, detail: dict[str, Any] | None = None,
             clock: Callable[[], float] = time.monotonic) -> Event:
        event = Event(
            seq=next(self._counter),
            type=event_type,
            timestamp=clock(),
            detail=dict(detail or {}),
        )
        with self._cond:
            self._events.append(event)
            # 有界环形缓冲：超容量立即弹出最旧事件，缓冲占用永远有上界，
            # 避免长跑（如 3 分钟重连压力）下事件历史拖大常驻内存
            if len(self._events) > self._capacity:
                del self._events[: len(self._events) - self._capacity]
            handlers = list(self._handlers)

        for handler in handlers:
            try:
                handler(event)
            except Exception:  # pragma: no cover - 订阅者错误隔离
                continue
        return event

    def snapshot(self) -> list[Event]:
        with self._cond:
            return list(self._events)

    def types(self) -> list[EventType]:
        with self._cond:
            return [e.type for e in self._events]

    def of_type(self, event_type: EventType) -> list[Event]:
        with self._cond:
            return [e for e in self._events if e.type == event_type]

    def count(self, event_type: EventType) -> int:
        with self._cond:
            return sum(1 for e in self._events if e.type == event_type)

    def wait_for(self, event_type: EventType, timeout: float = 2.0) -> Event | None:
        """阻塞等待某类事件出现（测试辅助）。"""
        deadline = time.monotonic() + timeout
        with self._cond:
            while True:
                for event in reversed(self._events):
                    if event.type == event_type:
                        return event
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return None
                self._cond.wait(timeout=remaining)

    def clear(self) -> None:
        with self._cond:
            self._events.clear()
