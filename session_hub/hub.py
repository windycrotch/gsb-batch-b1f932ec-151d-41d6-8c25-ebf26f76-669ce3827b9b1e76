"""会话注册中心：单账号单会话收敛的全部并发原语都在这里。

不变量（任何公开方法返回后都成立）：

1. ``account -> session`` 映射中的会话状态一定是 ACTIVE，每个账号至多一条；
2. 新会话登录在同一把全局锁内完成“旧会话退役 + 新会话激活”，外部任何时刻
   都观察不到同一账号存在两条 ACTIVE 会话；
3. 断开按 (account_id, session_id) 双重身份校验，旧会话重复断开是空操作，
   绝不会误删新会话占用的在线名额与状态缓存；
4. 所有账号级资源（在线映射、状态缓存、好友可见性）只由本 hub 持有，
   会话对象自身只携带会话级资源（频道集合等）。
"""

from __future__ import annotations

from threading import RLock, Event, Thread
from typing import Any, Callable, Optional
import copy
import time

from .channels import ChannelManager
from .events import EventBus, EventType
from .friends import FriendDirectory
from .messages import MessageRouter
from .session import (
    LoginRejected,
    Session,
    SessionState,
    Transport,
)


class SessionHub:
    def __init__(
        self,
        session_timeout: float = 30.0,
        reaper_interval: float = 0.25,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self._clock = clock
        self.session_timeout = session_timeout
        self.reaper_interval = reaper_interval

        self.events = EventBus()
        self.channels = ChannelManager()
        self.friends = FriendDirectory()
        self.messages = MessageRouter(self)

        # 唯一的状态锁。所有账号级映射的读写都在这把锁内完成；
        # transport I/O 在锁外执行，避免对端慢响应阻塞状态机。
        self._lock = RLock()
        self._sessions_by_id: dict[int, Session] = {}
        # 已关闭会话的“墓碑”：仅保留给 HTTP 终态轮询，定期清理，
        # 不参与任何在线统计与不变量校验
        self._all_sessions: dict[int, Session] = {}
        self._active_by_account: dict[int, Session] = {}
        self._status_cache: dict[int, dict[str, Any]] = {}
        self._generations: dict[int, int] = {}

        self._shutting_down = False
        self._stop = Event()
        self._reaper_thread: Thread | None = None

        # 可观察计数器
        self.stats: dict[str, int] = {
            "logins_accepted": 0,
            "logins_rejected": 0,
            "takeovers": 0,
            "disconnects": 0,
            "duplicate_disconnects_ignored": 0,
            "timeouts": 0,
            "shutdown_logins_rejected": 0,
        }

    # ------------------------------------------------------------------ #
    # 登录 / 接管
    # ------------------------------------------------------------------ #
    def login(
        self,
        account_id: int,
        username: str,
        protocol: str,
        transport: Transport,
        remote: str = "local",
    ) -> Session:
        """建立一条新会话并原子接管同账号旧会话。

        关停期间调用会抛出 :class:`LoginRejected`，且请求立即失败、绝不挂起。
        """
        if self._shutting_down:
            self.stats["shutdown_logins_rejected"] += 1
            self.events.emit(EventType.SHUTDOWN_LOGIN_REJECTED, {
                "account_id": account_id,
                "protocol": protocol,
            })
            raise LoginRejected("server is shutting down", retry_after_ms=5000)

        new_session = Session(
            account_id=account_id,
            username=username,
            protocol=protocol,
            transport=transport,
            remote=remote,
            clock=self._clock,
        )

        with self._lock:
            if self._shutting_down:
                # 双重检查：拿到锁之前可能刚好进入关停
                self.stats["shutdown_logins_rejected"] += 1
                self.events.emit(EventType.SHUTDOWN_LOGIN_REJECTED, {
                    "account_id": account_id,
                    "protocol": protocol,
                })
                new_session.mark_closed("login_during_shutdown")
                raise LoginRejected("server is shutting down", retry_after_ms=5000)

            old = self._active_by_account.get(account_id)
            generation = self._generations.get(account_id, 0) + 1
            self._generations[account_id] = generation

            self._sessions_by_id[new_session.session_id] = new_session
            self._all_sessions[new_session.session_id] = new_session
            new_session.mark_active(generation)

            # 先在锁内完成全部账号级状态切换
            if old is not None:
                old.mark_retired(new_session.session_id)
                self._retire_locked(old, successor=new_session)
                # 旧会话已退役且资源已在锁内回收，立即移出活动注册表；
                # 锁外只负责关闭传输，避免 CLOSED 会话残留在总表中
                self._sessions_by_id.pop(old.session_id, None)
                # 仅 HTTP 会话保留墓碑供终态长轮询，其余立即清除
                if old.protocol != "http":
                    self._all_sessions.pop(old.session_id, None)

            self._active_by_account[account_id] = new_session
            self._status_cache[account_id] = copy.deepcopy(new_session.status)

            self.stats["logins_accepted"] += 1
            if old is not None:
                self.stats["takeovers"] += 1

            old_snapshot = None
            if old is not None:
                old_snapshot = {
                    "session_id": old.session_id,
                    "protocol": old.protocol,
                }
            self.events.emit(EventType.LOGIN_ACCEPTED, {
                "account_id": account_id,
                "username": username,
                "protocol": protocol,
                "session_id": new_session.session_id,
                "generation": generation,
                "replaced": old_snapshot,
            })
            if old is not None:
                self.events.emit(EventType.SESSION_TAKEOVER, {
                    "account_id": account_id,
                    "old_session_id": old.session_id,
                    "new_session_id": new_session.session_id,
                })
                self.events.emit(EventType.STATUS_CACHE_DELETED, {
                    "account_id": account_id,
                    "session_id": old.session_id,
                    "reason": "takeover",
                })
            self.events.emit(EventType.STATUS_CACHE_SET, {
                "account_id": account_id,
                "session_id": new_session.session_id,
            })

        # 锁外关闭旧传输；旧会话此时已不在任何账号级映射中
        if old is not None:
            old.mark_closed("replaced_by_newer_session")
            self.events.emit(EventType.CONNECTION_CLOSED, {
                "session_id": old.session_id,
                "account_id": account_id,
                "reason": "takeover",
            })

        return new_session

    def _retire_locked(self, old: Session, successor: Optional[Session]) -> None:
        """调用方已持锁：释放旧会话占用的会话级/账号级资源。"""
        # 频道名额按旧会话身份回收，与新会话互不干扰
        left_channels = self.channels.leave_all(old)
        for name in left_channels:
            self.events.emit(EventType.CHANNEL_LEFT, {
                "account_id": old.account_id,
                "session_id": old.session_id,
                "channel": name,
                "reason": "takeover",
            })

        if successor is not None:
            # 接管语义：新会话继承旧会话的频道成员关系，玩家不会因重连丢频道
            for name in left_channels:
                self.channels.join(successor, name)
                self.events.emit(EventType.CHANNEL_JOINED, {
                    "account_id": successor.account_id,
                    "session_id": successor.session_id,
                    "channel": name,
                    "reason": "takeover_inherit",
                })

    # ------------------------------------------------------------------ #
    # 断开（幂等）
    # ------------------------------------------------------------------ #
    def disconnect(
        self,
        account_id: int,
        session_id: int,
        reason: str = "client_disconnect",
    ) -> bool:
        """断开会话并释放其占用的全部资源。

        返回 ``True`` 表示本次调用真正执行了释放；``False`` 表示这是一次
        重复断开（或会话已不存在），所有资源保持原样。双重身份校验保证
        旧会话的迟到断开不会误删新会话的状态。
        """
        with self._lock:
            session = self._sessions_by_id.get(session_id)

            if session is None or session.account_id != account_id:
                self.stats["duplicate_disconnects_ignored"] += 1
                return False

            if session.state == SessionState.CLOSED:
                self.stats["duplicate_disconnects_ignored"] += 1
                return False

            was_active = self._active_by_account.get(account_id) is session

            # 只有当前有效会话才释放账号级单例资源
            if was_active:
                del self._active_by_account[account_id]
                self._status_cache.pop(account_id, None)

            # 频道名额按会话身份回收；对 RETIRED 会话来说集合通常已清空，
            # leave_all 本身也是幂等的
            left_channels = self.channels.leave_all(session)
            for name in left_channels:
                self.events.emit(EventType.CHANNEL_LEFT, {
                    "account_id": account_id,
                    "session_id": session_id,
                    "channel": name,
                    "reason": reason,
                })

            closed = session.mark_closed(reason)
            if not closed:  # 极端竞态下的防御分支
                self.stats["duplicate_disconnects_ignored"] += 1
                return False

            self._sessions_by_id.pop(session_id, None)
            # HTTP 传输保留在墓碑表中直到终态轮询结束或下次回收；
            # 非 HTTP 传输没有轮询方，立即移除，避免长跑堆积
            if session.protocol != "http":
                self._all_sessions.pop(session_id, None)
            self.stats["disconnects"] += 1

            if was_active:
                self.events.emit(EventType.STATUS_CACHE_DELETED, {
                    "account_id": account_id,
                    "session_id": session_id,
                    "reason": reason,
                })

            self.events.emit(EventType.SESSION_DISCONNECTED, {
                "account_id": account_id,
                "session_id": session_id,
                "was_active": was_active,
                "reason": reason,
            })

        # 锁外执行传输关闭
        session.transport.close()
        self.events.emit(EventType.CONNECTION_CLOSED, {
            "session_id": session_id,
            "account_id": account_id,
            "reason": reason,
        })
        return True

    # ------------------------------------------------------------------ #
    # 心跳 / 超时
    # ------------------------------------------------------------------ #
    def heartbeat(self, account_id: int, session_id: int) -> bool:
        with self._lock:
            session = self._sessions_by_id.get(session_id)
            if (
                session is None
                or session.account_id != account_id
                or session.state != SessionState.ACTIVE
            ):
                return False
            session.touch()
            return True

    def reap_once(self, now: Optional[float] = None) -> list[int]:
        """扫描并释放超时会话，返回被回收的 session_id 列表。有界时间内完成。"""
        now = now if now is not None else self._clock()
        timed_out: list[Session] = []
        with self._lock:
            # 清理超过 60 秒无人轮询的 HTTP 墓碑会话，防止长跑内存堆积
            stale_tombstones = [
                sid for sid, session in self._all_sessions.items()
                if session.state == SessionState.CLOSED
                and session.closed_at is not None
                and now - session.closed_at > 60.0
            ]
            for sid in stale_tombstones:
                self._all_sessions.pop(sid, None)

            for session in list(self._sessions_by_id.values()):
                if session.state != SessionState.ACTIVE:
                    continue
                if session.idle_for(now) >= self.session_timeout:
                    timed_out.append(session)

        reaped_ids: list[int] = []
        for session in timed_out:
            if self.disconnect(
                session.account_id,
                session.session_id,
                reason="idle_timeout",
            ):
                self.stats["timeouts"] += 1
                self.events.emit(EventType.SESSION_TIMEOUT, {
                    "account_id": session.account_id,
                    "session_id": session.session_id,
                    "idle_for": session.idle_for(now),
                })
                reaped_ids.append(session.session_id)
        return reaped_ids

    def start_reaper(self) -> None:
        if self._reaper_thread is not None and self._reaper_thread.is_alive():
            return
        self._stop.clear()

        def loop() -> None:
            while not self._stop.wait(self.reaper_interval):
                try:
                    self.reap_once()
                except Exception:  # pragma: no cover - 回收线程不能因异常退出
                    continue

        self._reaper_thread = Thread(
            target=loop, name="session-hub-reaper", daemon=True
        )
        self._reaper_thread.start()

    def stop_reaper(self) -> None:
        self._stop.set()
        if self._reaper_thread is not None:
            self._reaper_thread.join(timeout=2.0)
            self._reaper_thread = None

    # ------------------------------------------------------------------ #
    # 状态缓存 / 频道操作（薄封装，统一走锁与事件）
    # ------------------------------------------------------------------ #
    def set_status(
        self, account_id: int, session_id: int, status: dict[str, Any]
    ) -> bool:
        with self._lock:
            session = self._sessions_by_id.get(session_id)
            if (
                session is None
                or session.account_id != account_id
                or session.state != SessionState.ACTIVE
            ):
                # 陈旧会话（已被接管）的上报直接丢弃，不能覆盖新会话缓存
                return False
            session.status = dict(status)
            self._status_cache[account_id] = copy.deepcopy(session.status)
            self.events.emit(EventType.STATUS_CACHE_SET, {
                "account_id": account_id,
                "session_id": session_id,
            })
            return True

    def join_channel(
        self, account_id: int, session_id: int, channel_name: str
    ) -> bool:
        with self._lock:
            session = self._sessions_by_id.get(session_id)
            if (
                session is None
                or session.account_id != account_id
                or session.state != SessionState.ACTIVE
            ):
                return False
            added = self.channels.join(session, channel_name)
        if added:
            self.events.emit(EventType.CHANNEL_JOINED, {
                "account_id": account_id,
                "session_id": session_id,
                "channel": channel_name,
            })
        return added

    def leave_channel(
        self, account_id: int, session_id: int, channel_name: str
    ) -> bool:
        with self._lock:
            session = self._sessions_by_id.get(session_id)
            if session is None or session.account_id != account_id:
                return False
            removed = self.channels.leave(session, channel_name)
        if removed:
            self.events.emit(EventType.CHANNEL_LEFT, {
                "account_id": account_id,
                "session_id": session_id,
                "channel": channel_name,
            })
        return removed

    # ------------------------------------------------------------------ #
    # 只读视图：玩家列表 / 好友可见性 / 状态
    # ------------------------------------------------------------------ #
    def active_session(self, account_id: int) -> Session | None:
        with self._lock:
            return self._active_by_account.get(account_id)

    def get_session(self, session_id: int) -> Session | None:
        """按会话 id 查找会话（HTTP 轮询鉴权使用）。

        已关闭的 HTTP 会话仍可被查到，以便最后一次长轮询拿到
        ``connection_closed`` 终态事件而不是 404；调用方据此自行退出。
        """
        with self._lock:
            return self._all_sessions.get(session_id)

    def online_accounts(self) -> set[int]:
        with self._lock:
            return set(self._active_by_account.keys())

    def online_sessions(self) -> list[Session]:
        with self._lock:
            return list(self._active_by_account.values())

    def player_listing(self) -> list[dict[str, Any]]:
        """玩家列表：每个在线账号恰好一条，只反映当前有效会话。"""
        with self._lock:
            return [
                {
                    "account_id": s.account_id,
                    "username": s.username,
                    "protocol": s.protocol,
                    "session_id": s.session_id,
                    "generation": s.generation,
                }
                for s in self._active_by_account.values()
            ]

    def online_friends(self, account_id: int) -> set[int]:
        """好友在线可见性：账号去重，不可能出现重复的自己/好友。"""
        friend_ids = self.friends.friends_of(account_id)
        with self._lock:
            return {fid for fid in friend_ids if fid in self._active_by_account}

    def status_of(self, account_id: int) -> dict[str, Any] | None:
        with self._lock:
            value = self._status_cache.get(account_id)
            return copy.deepcopy(value) if value is not None else None

    def session_count(self) -> int:
        """在线会话数（应等于实际存活的有效连接数）。"""
        with self._lock:
            return len(self._active_by_account)

    def known_session_count(self) -> int:
        """含 RETIRED 但尚未关闭的会话数（诊断用）。"""
        with self._lock:
            return len(self._sessions_by_id)

    # ------------------------------------------------------------------ #
    # 关停门闩
    # ------------------------------------------------------------------ #
    def begin_shutdown(self) -> None:
        with self._lock:
            self._shutting_down = True

    @property
    def shutting_down(self) -> bool:
        return self._shutting_down

    def active_sessions_snapshot(self) -> list[Session]:
        with self._lock:
            return list(self._active_by_account.values())

    # ------------------------------------------------------------------ #
    # 一致性自检（测试与长跑漂移校验使用）
    # ------------------------------------------------------------------ #
    def assert_invariants(self) -> None:
        """校验全部核心不变量，违例时抛出 AssertionError。"""
        with self._lock:
            # 1. 映射中的每个会话都是 ACTIVE
            for account_id, session in self._active_by_account.items():
                assert session.state == SessionState.ACTIVE, (
                    f"account {account_id} maps to non-active session "
                    f"{session.session_id} ({session.state})"
                )
                assert session.account_id == account_id

            # 2. 每个账号至多一条 ACTIVE 会话
            active_ids = [s.session_id for s in self._active_by_account.values()]
            assert len(active_ids) == len(set(active_ids)), "duplicate active sessions"

            # 3. ACTIVE 会话一定能在总表中找到，且传输仍然连通
            for session in self._active_by_account.values():
                assert session.session_id in self._sessions_by_id
                assert session.transport.connected, (
                    f"active session {session.session_id} transport is dead"
                )

            # 4. 总表里没有 CLOSED 会话残留
            for session in self._sessions_by_id.values():
                assert session.state != SessionState.CLOSED, (
                    f"closed session {session.session_id} leaked into registry"
                )

            # 5. 状态缓存键与在线账号严格一致
            assert set(self._status_cache.keys()) == set(
                self._active_by_account.keys()
            ), "status cache keys diverge from online accounts"

            # 6. 频道成员只包含存活会话，且会话的频道集合双向一致
            alive = set(self._sessions_by_id.keys())
            for channel in self.channels.snapshot().values():
                assert channel <= alive, "channel contains dead session"
            for session in self._sessions_by_id.values():
                for name in session.channels:
                    channel = self.channels.get(name)
                    assert channel is not None and session in channel, (
                        f"session {session.session_id} channel set inconsistent"
                    )
