"""私聊与频道消息投递。

投递路径只解析“账号 -> 当前有效会话”这一份映射：

* 目标账号在线 -> 消息进入当前会话，旧会话（已 RETIRED/CLOSED）永远收不到；
* 目标账号离线 -> 返回离线结果，不会创建幽灵会话，也不会投到陈旧会话上；
* 目标开启仅好友私聊且发送方不是好友 -> 明确拒绝并给出可解释原因。
"""

from __future__ import annotations

from dataclasses import dataclass
from enum import Enum
from typing import TYPE_CHECKING, Any

from .events import EventType

if TYPE_CHECKING:
    from .hub import SessionHub


class PmResult(str, Enum):
    DELIVERED = "delivered"
    OFFLINE = "offline"
    BLOCKED_FRIENDS_ONLY = "blocked_friends_only"


@dataclass
class PmOutcome:
    result: PmResult
    detail: str = ""


class MessageRouter:
    def __init__(self, hub: "SessionHub") -> None:
        self._hub = hub

    def send_private(
        self,
        sender_account_id: int,
        target_account_id: int,
        content: str,
    ) -> PmOutcome:
        hub = self._hub
        target = hub.active_session(target_account_id)

        if target is None:
            hub.events.emit(EventType.PM_OFFLINE, {
                "sender": sender_account_id,
                "target": target_account_id,
            })
            return PmOutcome(PmResult.OFFLINE, "target account is not online")

        if target.status.get("friends_only_dms") and not hub.friends.are_friends(
            sender_account_id, target_account_id
        ):
            hub.events.emit(EventType.PM_BLOCKED, {
                "sender": sender_account_id,
                "target": target_account_id,
            })
            return PmOutcome(
                PmResult.BLOCKED_FRIENDS_ONLY,
                "target only accepts private messages from friends",
            )

        payload = {
            "kind": "private_message",
            "sender_id": sender_account_id,
            "target_id": target_account_id,
            "content": content,
        }
        delivered = target.send(payload)
        hub.events.emit(EventType.PM_DELIVERED, {
            "sender": sender_account_id,
            "target": target_account_id,
            "session_id": target.session_id,
            "delivered": delivered,
        })
        if not delivered:
            # 理论上不可达：active_session 只返回 ACTIVE 会话；保留防御分支
            return PmOutcome(PmResult.OFFLINE, "session exited during delivery")
        return PmOutcome(PmResult.DELIVERED)

    def send_channel(
        self,
        sender_account_id: int,
        channel_name: str,
        content: str,
    ) -> int:
        """向频道发送消息，返回实际收到消息的有效会话数量（不含发送者）。"""
        hub = self._hub
        sender = hub.active_session(sender_account_id)
        if sender is None or channel_name not in sender.channels:
            return 0

        message: dict[str, Any] = {
            "kind": "channel_message",
            "channel": channel_name,
            "sender_id": sender_account_id,
            "content": content,
        }
        channel = hub.channels.get(channel_name)
        if channel is None:
            return 0

        delivered = 0
        for member in channel.members():
            if member.session_id == sender.session_id:
                continue
            if member.send(message):
                delivered += 1
        return delivered
