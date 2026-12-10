"""验收场景 7：真实 TCP / WebSocket / HTTP 接入的端到端行为。"""

import threading
import time

from session_hub.events import EventType
from session_hub.shutdown import ShutdownController
from tests.fakes import (
    HttpClient,
    TcpClient,
    WebSocketClient,
    wait_until,
)


def test_tcp_login_and_takeover(network_host, hub):
    port = network_host.tcp_port
    first = TcpClient("127.0.0.1", port)
    reply = first.login(1, "alice")
    assert reply["kind"] == "login_ok"

    second = TcpClient("127.0.0.1", port)
    reply2 = second.login(1, "alice")
    assert reply2["kind"] == "login_ok"
    assert reply2["generation"] == 2

    # 旧连接收到接管通知后被服务端关闭
    pushed = first.recv(timeout=3.0)
    assert pushed is not None and pushed["kind"] == "session_takeover"
    assert wait_until(lambda: hub.session_count() == 1, timeout=2.0)
    assert hub.active_session(1).session_id == reply2["session_id"]

    # 旧 socket 已关闭
    assert first.recv(timeout=2.0) is None
    second.close()
    assert wait_until(lambda: hub.session_count() == 0, timeout=2.0)
    hub.assert_invariants()


def test_websocket_login_heartbeat_and_pm(network_host, hub):
    ws_port = network_host.ws_port
    tcp_port = network_host.tcp_port

    alice = WebSocketClient("127.0.0.1", ws_port)
    assert alice.login(1, "alice")["kind"] == "login_ok"

    bob = TcpClient("127.0.0.1", tcp_port)
    bob_reply = bob.login(2, "bob")
    assert bob_reply["kind"] == "login_ok"

    assert alice.heartbeat()["ok"] is True
    ack = alice.pm(2, "hello over ws")
    assert ack["kind"] == "pm_ack" and ack["result"] == "delivered"

    pushed = bob.recv(timeout=3.0)
    assert pushed["kind"] == "private_message"
    assert pushed["content"] == "hello over ws"

    alice.close(); bob.close()
    assert wait_until(lambda: hub.session_count() == 0, timeout=2.0)


def test_http_login_longpoll_and_takeover(network_host, hub):
    base = f"http://127.0.0.1:{network_host.http_port}"
    alice = HttpClient(base)
    status, body = alice.login(10, "alice-http")
    assert status == 200
    old_session = body["session_id"]

    # 长轮询在没有事件时挂起，由新消息唤醒
    polled: dict = {}

    def poller():
        polled["result"] = alice.poll(timeout=5.0)

    t = threading.Thread(target=poller, daemon=True)
    t.start()
    time.sleep(0.2)

    # 另一账号通过 TCP 登录并发私聊
    bob = TcpClient("127.0.0.1", network_host.tcp_port)
    bob.login(20, "bob")
    bob.pm(10, "wake up")
    t.join(timeout=6.0)

    events = polled["result"]["events"]
    assert any(e["kind"] == "private_message" and e["content"] == "wake up"
               for e in events)

    # 同账号重新登录（HTTP），旧会话被接管
    alice2 = HttpClient(base)
    status, body2 = alice2.login(10, "alice-http")
    assert status == 200 and body2["session_id"] != old_session
    assert wait_until(lambda: hub.active_session(10).session_id == body2["session_id"],
                      timeout=2.0)

    # 旧会话的轮询立即收到连接关闭事件而不是继续挂起
    stale_poll = alice.poll(timeout=3.0)
    assert any(e["kind"] == "connection_closed" for e in stale_poll["events"])

    status, _ = alice2.logout()
    assert status == 200
    bob.close()
    assert wait_until(lambda: hub.session_count() == 0, timeout=2.0)
    hub.assert_invariants()


def test_login_rejected_during_shutdown_over_all_protocols(network_host, hub):
    controller = ShutdownController(
        hub, notify_deadline_seconds=2.0, close_grace_seconds=0.05,
        total_budget_seconds=5.0,
    )

    # 先各放一个在线会话
    tcp_client = TcpClient("127.0.0.1", network_host.tcp_port)
    assert tcp_client.login(1, "t")["kind"] == "login_ok"

    ws_client = WebSocketClient("127.0.0.1", network_host.ws_port)
    assert ws_client.login(2, "w")["kind"] == "login_ok"

    http_client = HttpClient(f"http://127.0.0.1:{network_host.http_port}")
    status, _ = http_client.login(3, "h")
    assert status == 200

    report = controller.begin_shutdown()
    assert report.within_budget

    # TCP 新登录被拒
    late_tcp = TcpClient("127.0.0.1", network_host.tcp_port)
    reply = late_tcp.login(99, "late")
    assert reply["kind"] == "login_error"
    assert reply["reason"] == "server is shutting down"

    # WebSocket 新登录被拒
    late_ws = WebSocketClient("127.0.0.1", network_host.ws_port)
    reply_ws = late_ws.login(100, "late")
    assert reply_ws["kind"] == "login_error"

    # HTTP 新登录返回 503 而不是挂起
    late_http = HttpClient(f"http://127.0.0.1:{network_host.http_port}")
    status, body = late_http.login(101, "late")
    assert status == 503
    assert body["retry_after_ms"] == 5000

    # 在线会话都收到了重启提示，随后连接关闭
    assert tcp_client.recv(timeout=3.0)["kind"] == "server_restart"
    assert ws_client.recv(timeout=3.0)["kind"] == "server_restart"
    poll = http_client.poll(timeout=3.0)
    assert any(e["kind"] == "server_restart" for e in poll["events"])

    assert wait_until(lambda: hub.session_count() == 0, timeout=3.0)
    assert hub.events.count(EventType.SHUTDOWN_LOGIN_REJECTED) >= 3


def test_cross_protocol_takeover_chain(network_host, hub):
    """同一账号依次经 HTTP -> TCP -> WebSocket 接入，始终只有一条有效会话。"""
    http = HttpClient(f"http://127.0.0.1:{network_host.http_port}")
    _, body = http.login(77, "nomad")
    first_id = body["session_id"]

    tcp = TcpClient("127.0.0.1", network_host.tcp_port)
    second = tcp.login(77, "nomad")
    second_id = second["session_id"]

    # 旧 HTTP 会话已被踢
    poll = http.poll(timeout=3.0)
    assert any(e["kind"] in ("session_takeover", "connection_closed")
               for e in poll["events"])

    web = WebSocketClient("127.0.0.1", network_host.ws_port)
    third = web.login(77, "nomad")
    third_id = third["session_id"]

    assert wait_until(
        lambda: hub.active_session(77).session_id == third_id, timeout=2.0
    )
    assert hub.session_count() == 1
    assert len({first_id, second_id, third_id}) == 3

    web.close()
    assert wait_until(lambda: hub.session_count() == 0, timeout=2.0)
    hub.assert_invariants()
