"""好友关系目录（进程内版本，替代外部数据库/Redis）。

关系按账号 id 存无向边。可见性查询只经过 :class:`SessionHub` 的当前有效
会话映射，因此“好友列表里出现两个自己”这类问题在可见性层不可能发生。
"""

from __future__ import annotations

from threading import RLock


class FriendDirectory:
    def __init__(self) -> None:
        self._edges: dict[int, set[int]] = {}
        self._lock = RLock()

    def add_friendship(self, account_a: int, account_b: int) -> None:
        if account_a == account_b:
            return
        with self._lock:
            self._edges.setdefault(account_a, set()).add(account_b)
            self._edges.setdefault(account_b, set()).add(account_a)

    def remove_friendship(self, account_a: int, account_b: int) -> None:
        with self._lock:
            self._edges.get(account_a, set()).discard(account_b)
            self._edges.get(account_b, set()).discard(account_a)

    def are_friends(self, account_a: int, account_b: int) -> bool:
        with self._lock:
            return account_b in self._edges.get(account_a, set())

    def friends_of(self, account_id: int) -> set[int]:
        with self._lock:
            return set(self._edges.get(account_id, set()))
