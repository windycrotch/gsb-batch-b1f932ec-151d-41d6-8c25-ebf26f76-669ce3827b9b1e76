"""关停排空控制器。

可观察的排空时序（时间预算可配置，默认满足验收要求）：

1. ``begin_shutdown``：置位关停门闩，此后到达的登录请求**立即被拒绝**，
   不会挂起；
2. ``notify``：2 秒预算内向全部在线会话**恰好一次**发送重启提示；
3. ``close_connections``：宽限期结束后关闭全部连接，会话资源经
   :meth:`SessionHub.disconnect` 幂等释放；
4. 从信号到排空完成默认不超过 5 秒，并产出 :class:`DrainReport` 说明
   每个阶段发生了什么。
"""

from __future__ import annotations

from dataclasses import dataclass, field
from enum import Enum
from threading import RLock
from typing import Callable
import time

from .events import EventType
from .hub import SessionHub


class ShutdownPhase(str, Enum):
    IDLE = "idle"
    DRAINING = "draining"
    NOTIFIED = "notified"
    CLOSED = "closed"
    COMPLETED = "completed"


@dataclass
class DrainReport:
    started_at: float
    completed_at: float = 0.0
    notified_session_ids: list[int] = field(default_factory=list)
    closed_session_ids: list[int] = field(default_factory=list)
    rejected_logins: int = 0
    duplicate_notifications: int = 0
    notify_deadline_seconds: float = 2.0
    total_budget_seconds: float = 5.0

    @property
    def elapsed(self) -> float:
        return max(0.0, self.completed_at - self.started_at)

    @property
    def within_budget(self) -> bool:
        return self.elapsed <= self.total_budget_seconds + 0.25  # 调度容差

    def as_dict(self) -> dict:
        return {
            "elapsed_seconds": round(self.elapsed, 4),
            "notified": len(self.notified_session_ids),
            "closed": len(self.closed_session_ids),
            "rejected_logins": self.rejected_logins,
            "duplicate_notifications": self.duplicate_notifications,
            "within_budget": self.within_budget,
        }


class ShutdownController:
    def __init__(
        self,
        hub: SessionHub,
        notify_deadline_seconds: float = 2.0,
        close_grace_seconds: float = 0.5,
        total_budget_seconds: float = 5.0,
        clock: Callable[[], float] = time.monotonic,
        sleep: Callable[[float], None] = time.sleep,
    ) -> None:
        self._hub = hub
        self._clock = clock
        self._sleep = sleep
        self.notify_deadline_seconds = notify_deadline_seconds
        self.close_grace_seconds = close_grace_seconds
        self.total_budget_seconds = total_budget_seconds

        self._lock = RLock()
        self.phase = ShutdownPhase.IDLE
        self.report: DrainReport | None = None

    def begin_shutdown(self) -> DrainReport:
        """执行完整排空流程。可重复调用：第二次起直接返回已有报告。"""
        with self._lock:
            if self.report is not None:
                return self.report

            start = self._clock()
            report = DrainReport(
                started_at=start,
                notify_deadline_seconds=self.notify_deadline_seconds,
                total_budget_seconds=self.total_budget_seconds,
            )
            self.phase = ShutdownPhase.DRAINING

            # 阶段 1：关门——后续登录立即拒绝
            self._hub.begin_shutdown()
            self._hub.events.emit(EventType.SHUTDOWN_STARTED, {
                "at": start,
            })

            # 阶段 2：2 秒预算内发送重启提示（恰好一次/会话）
            sessions = self._hub.active_sessions_snapshot()
            for session in sessions:
                if session.send_restart(retry_in_ms=5000):
                    report.notified_session_ids.append(session.session_id)
                    self._hub.events.emit(EventType.RESTART_NOTIFIED, {
                        "session_id": session.session_id,
                        "account_id": session.account_id,
                    })
                else:
                    report.duplicate_notifications += 1

            notify_elapsed = self._clock() - start
            if notify_elapsed > self.notify_deadline_seconds:
                # 纯内存投递应当远低于该预算；违例说明存在错误的阻塞点
                raise RuntimeError(
                    f"restart notifications missed 2s deadline "
                    f"({notify_elapsed:.3f}s)"
                )
            self.phase = ShutdownPhase.NOTIFIED

            # 阶段 3：宽限后关闭连接（保证“先提示后断开”的顺序）
            self._sleep(self.close_grace_seconds)
            self.phase = ShutdownPhase.CLOSED

            for session in self._hub.active_sessions_snapshot():
                if self._hub.disconnect(
                    session.account_id,
                    session.session_id,
                    reason="server_shutdown",
                ):
                    report.closed_session_ids.append(session.session_id)

            # 阶段 4：收尾并产出报告
            self._hub.stop_reaper()
            report.rejected_logins = self._hub.stats["shutdown_logins_rejected"]
            report.completed_at = self._clock()
            self.phase = ShutdownPhase.COMPLETED
            self.report = report

            self._hub.events.emit(EventType.SHUTDOWN_COMPLETED,
                                  report.as_dict())

            if report.elapsed > self.total_budget_seconds:
                # 不静默吞掉超时：验收要求信号到退出 <= 5 秒
                raise RuntimeError(
                    f"shutdown drain exceeded 5s budget "
                    f"({report.elapsed:.3f}s)"
                )
            return report
