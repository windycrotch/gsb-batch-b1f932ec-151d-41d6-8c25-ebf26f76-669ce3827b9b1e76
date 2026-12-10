"""频道成员关系管理。

频道只持有“当前有效会话”的成员关系。会话断开时 :class:`SessionHub` 会调用
:meth:`ChannelManager.leave_all` 回收其全部频道名额；该方法按会话身份回收，
重复调用是无操作，因此重复断开不会二次释放，更不会影响其他会话。
"""

from __future__ import annotations

from threading import RLock
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    from .session import Session


class Channel:
    def __init__(self, name: str, topic: str = "", public: bool = True) -> None:
        self.name = name
        self.topic = topic
        self.public = public
        # session_id -> Session；按会话而非账号索引，天然支持接管语义
        self._members: dict[int, "Session"] = {}
        self._lock = RLock()

    def add(self, session: "Session") -> bool:
        with self._lock:
            if session.session_id in self._members:
                return False
            self._members[session.session_id] = session
            return True

    def discard(self, session: "Session") -> bool:
        with self._lock:
            return self._members.pop(session.session_id, None) is not None

    def members(self) -> list["Session"]:
        with self._lock:
            return list(self._members.values())

    def member_ids(self) -> set[int]:
        with self._lock:
            return set(self._members.keys())

    def account_ids(self) -> set[int]:
        with self._lock:
            return {s.account_id for s in self._members.values()}

    def __len__(self) -> int:
        with self._lock:
            return len(self._members)

    def __contains__(self, session: object) -> bool:
        sid = getattr(session, "session_id", None)
        with self._lock:
            return sid in self._members


class ChannelManager:
    def __init__(self) -> None:
        self._channels: dict[str, Channel] = {}
        self._lock = RLock()

    def ensure(self, name: str, topic: str = "", public: bool = True) -> Channel:
        with self._lock:
            channel = self._channels.get(name)
            if channel is None:
                channel = Channel(name, topic=topic, public=public)
                self._channels[name] = channel
            return channel

    def get(self, name: str) -> Channel | None:
        with self._lock:
            return self._channels.get(name)

    def join(self, session: "Session", channel_name: str) -> bool:
        channel = self.ensure(channel_name)
        added = channel.add(session)
        if added:
            session.channels.add(channel_name)
        return added

    def leave(self, session: "Session", channel_name: str) -> bool:
        with self._lock:
            channel = self._channels.get(channel_name)
            removed = channel.discard(session) if channel else False
        session.channels.discard(channel_name)
        return removed

    def leave_all(self, session: "Session") -> list[str]:
        """回收会话占用的全部频道名额。幂等：第二次调用返回空列表。"""
        affected: list[str] = []
        with self._lock:
            for name in list(session.channels):
                channel = self._channels.get(name)
                if channel and channel.discard(session):
                    affected.append(name)
            session.channels.clear()
        return affected

    def channels_of(self, session: "Session") -> list[str]:
        return sorted(session.channels)

    def member_count(self, channel_name: str) -> int:
        channel = self.get(channel_name)
        return len(channel) if channel else 0

    def snapshot(self) -> dict[str, set[int]]:
        """返回 {频道名: 成员会话 id 集合} 的深拷贝快照。"""
        with self._lock:
            return {name: ch.member_ids() for name, ch in self._channels.items()}

    def broadcast(self, channel_name: str, message: dict[str, Any]) -> int:
        """向频道内当前有效会话广播，返回实际投递数。"""
        channel = self.get(channel_name)
        if channel is None:
            return 0
        delivered = 0
        for member in channel.members():
            if member.send(message):
                delivered += 1
        return delivered
