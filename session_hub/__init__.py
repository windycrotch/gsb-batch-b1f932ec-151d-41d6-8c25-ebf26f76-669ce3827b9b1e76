"""
session_hub - 单账号单会话收敛子系统
=====================================

在 TCP / WebSocket / HTTP 三种接入方式下，为同一账号维护唯一的有效在线会话，
并保证：

1. 新会话建立时，旧会话在同一把锁内被接管、下线，外部观察永远不会出现同一账号
   同时存在两个有效会话；
2. 玩家列表、好友可见性、私聊投递只读取“当前有效会话”映射；
3. 会话断开（主动 / 超时 / 异常 / 关停）时，在线名额、频道成员关系、状态缓存
   在有限时间内释放，且断开操作幂等，绝不错误释放其他会话的状态；
4. 关停阶段可观察：立即拒绝新登录、重启提示恰好一次、随后关闭连接，整个排空
   过程有明确的时间预算与阶段报告。

模块只依赖 Python 标准库（测试额外使用 pytest / psutil），可以脱离 Postgres、
Redis、Twisted 独立运行与验收。
"""

from .events import EventBus, Event, EventType
from .session import Session, SessionState, FakeTransport, LoginRejected
from .channels import ChannelManager
from .friends import FriendDirectory
from .messages import MessageRouter, PmResult
from .hub import SessionHub
from .shutdown import ShutdownController, ShutdownPhase, DrainReport

__all__ = [
    "EventBus",
    "Event",
    "EventType",
    "Session",
    "SessionState",
    "FakeTransport",
    "LoginRejected",
    "ChannelManager",
    "FriendDirectory",
    "MessageRouter",
    "PmResult",
    "SessionHub",
    "ShutdownController",
    "ShutdownPhase",
    "DrainReport",
]
