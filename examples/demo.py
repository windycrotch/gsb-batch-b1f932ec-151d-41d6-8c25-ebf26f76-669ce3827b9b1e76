"""端到端演示：用本地假连接驱动会话收敛、超时释放与关停排空。

运行：``python -m examples.demo``（仅依赖标准库）
"""

from __future__ import annotations

import time

from session_hub import (
    EventType,
    FakeTransport,
    LoginRejected,
    SessionHub,
    ShutdownController,
)
from session_hub.session import Session


class FakeClient:
    def __init__(self, hub: SessionHub, account_id: int, name: str,
                 protocol: str = "tcp") -> None:
        self.hub = hub
        self.account_id = account_id
        self.name = name
        self.protocol = protocol
        self.transport = FakeTransport(label=f"{protocol}:{name}")
        self.session: Session | None = None

    def login(self) -> Session:
        self.session = self.hub.login(
            account_id=self.account_id,
            username=self.name,
            protocol=self.protocol,
            transport=self.transport,
        )
        return self.session

    def disconnect(self) -> bool:
        assert self.session is not None
        return self.hub.disconnect(
            self.account_id, self.session.session_id, "demo-disconnect"
        )

    def join(self, channel: str) -> bool:
        assert self.session is not None
        return self.hub.join_channel(
            self.account_id, self.session.session_id, channel
        )


def main() -> None:
    hub = SessionHub(session_timeout=2.0, reaper_interval=0.1)
    hub.start_reaper()
    hub.friends.add_friendship(1, 2)

    import threading
    stop_heartbeats = threading.Event()

    def keep_alive(*clients: "FakeClient") -> None:
        while not stop_heartbeats.wait(0.2):
            for client in clients:
                if client.session is not None:
                    hub.heartbeat(client.account_id, client.session.session_id)

    print("== 1. 正常登录 ==")
    alice = FakeClient(hub, 1, "alice", "tcp")
    bob = FakeClient(hub, 2, "bob", "websocket")
    alice.login(); bob.login()
    print("在线玩家:", [p["username"] for p in hub.player_listing()])

    print("\n== 2. 重连接管（同账号 WebSocket -> HTTP）==")
    alice_http = FakeClient(hub, 1, "alice", "http")
    new_session = alice_http.login()
    print(f"旧会话状态: {alice.session.state.value}，旧连接关闭次数: "
          f"{alice.transport.close_count}")
    print(f"当前有效会话 id: {hub.active_session(1).session_id} "
          f"(新会话 id: {new_session.session_id})")
    print("旧会话收到的通知:",
          alice.transport.messages_of("session_takeover")[0]["kind"])

    print("\n== 3. 重复断开幂等 ==")
    first = alice.disconnect()  # 旧会话早已退役，这里是空操作
    second = alice.disconnect()
    print(f"旧会话重复断开: 第一次={first}，第二次={second}，"
          f"忽略计数={hub.stats['duplicate_disconnects_ignored']}")
    print("新会话仍然在线:", alice_http.session.active)

    print("\n== 4. 私聊只投递到当前会话 ==")
    bob.pm = lambda *a: hub.messages.send_private(2, 1, "hello alice")
    bob.pm()
    print("新会话收到私聊:",
          alice_http.transport.messages_of("private_message")[0]["content"])
    print("旧会话收到私聊:", alice.transport.messages_of("private_message"))

    print("\n== 5. 超时释放 ==")
    idle = FakeClient(hub, 3, "idle-guy", "tcp")
    idle.login()
    idle.join("#osu")
    # alice/bob 持续心跳保持在线；idle 不心跳，等待 reaper 回收
    heartbeat_thread = threading.Thread(
        target=keep_alive, args=(alice_http, bob), daemon=True
    )
    heartbeat_thread.start()
    print(f"超时前在线数: {hub.session_count()}，#osu 成员: "
          f"{hub.channels.member_count('#osu')}")
    time.sleep(2.6)
    print(f"超时后在线数: {hub.session_count()}，#osu 成员: "
          f"{hub.channels.member_count('#osu')}，状态缓存: {hub.status_of(3)}")

    print("\n== 6. 关停排空 ==")
    controller = ShutdownController(
        hub, notify_deadline_seconds=2.0, close_grace_seconds=0.2,
        total_budget_seconds=5.0,
    )
    report = controller.begin_shutdown()
    stop_heartbeats.set()
    print("排空报告:", report.as_dict())
    print("bob 收到的重启提示数:",
          len(bob.transport.messages_of("server_restart")))

    try:
        FakeClient(hub, 99, "late").login()
    except LoginRejected as exc:
        print("关停后登录被拒:", exc.reason)

    print("\n事件流（可解释状态）:")
    for event_type in (
        EventType.SESSION_TAKEOVER,
        EventType.SESSION_TIMEOUT,
        EventType.SHUTDOWN_STARTED,
        EventType.RESTART_NOTIFIED,
        EventType.SHUTDOWN_COMPLETED,
    ):
        print(f"  {event_type.value}: {hub.events.count(event_type)} 条")

    hub.stop_reaper()


if __name__ == "__main__":
    main()
