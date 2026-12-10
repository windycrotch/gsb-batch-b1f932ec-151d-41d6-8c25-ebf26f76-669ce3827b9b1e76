"""验收场景 1：正常登录与重连接管（TCP / WebSocket / HTTP 三种接入）。"""

import pytest

from session_hub.events import EventType
from session_hub.session import LoginRejected, SessionState
from tests.fakes import InProcessClient


def test_basic_login_registers_single_active_session(hub):
    client = InProcessClient(hub, 1001, "alice")
    session = client.login()

    assert session.active
    assert hub.session_count() == 1
    assert hub.online_accounts() == {1001}
    assert hub.active_session(1001).session_id == session.session_id

    listing = hub.player_listing()
    assert len(listing) == 1 and listing[0]["account_id"] == 1001
    hub.assert_invariants()


def test_takeover_replaces_old_session_atomically(hub):
    first = InProcessClient(hub, 1001, "alice", protocol="tcp")
    old_session = first.login()
    old_session_id = old_session.session_id

    # 旧会话先加入频道、写入状态
    first.join("#osu")
    first.set_status({"action": "idle"})
    assert hub.status_of(1001) == {"action": "idle"}

    # 同账号通过 WebSocket 重新登录
    second = InProcessClient(hub, 1001, "alice", protocol="websocket")
    new_session = second.login()

    # 任何时刻只有一条 ACTIVE 会话
    assert hub.session_count() == 1
    current = hub.active_session(1001)
    assert current.session_id == new_session.session_id
    assert old_session.state == SessionState.CLOSED
    assert old_session.close_reason == "replaced_by_newer_session"

    # 旧传输收到了明确的接管通知，且连接被关闭
    takeovers = first.messages_of("session_takeover")
    assert len(takeovers) == 1
    assert takeovers[0]["successor_session_id"] == new_session.session_id
    assert first.transport.close_count == 1
    assert not first.transport.connected

    # 新会话继承频道成员关系（重连不丢频道）
    assert "#osu" in new_session.channels
    assert hub.channels.member_count("#osu") == 1

    # 状态缓存只属于新会话
    assert hub.get_session(old_session_id) is None
    assert hub.status_of(1001) == {}

    # 旧会话的迟到操作全部被拒绝，不能污染新状态
    assert first.set_status({"action": "stale"}) is False
    assert hub.status_of(1001) == {}
    hub.assert_invariants()


def test_repeated_takeover_chain_keeps_single_session(hub):
    sessions = []
    for i in range(5):
        client = InProcessClient(hub, 2002, f"bob{i}", protocol=["tcp", "websocket", "http"][i % 3])
        sessions.append(client.login())

    assert hub.session_count() == 1
    assert hub.known_session_count() == 1  # 旧会话全部已关闭并移出注册表
    assert hub.active_session(2002).session_id == sessions[-1].session_id
    assert all(s.state == SessionState.CLOSED for s in sessions[:-1])
    hub.assert_invariants()


def test_takeover_event_stream_is_explainable(hub):
    first = InProcessClient(hub, 3003, "carol")
    first.login()
    second = InProcessClient(hub, 3003, "carol", protocol="websocket")
    second.login()

    takeovers = hub.events.of_type(EventType.SESSION_TAKEOVER)
    assert len(takeovers) == 1
    detail = takeovers[0].detail
    assert detail["account_id"] == 3003
    assert detail["new_session_id"] == second.session.session_id
    assert detail["old_session_id"] == first.session.session_id


def test_different_accounts_coexist(hub):
    a = InProcessClient(hub, 1, "a")
    b = InProcessClient(hub, 2, "b")
    c = InProcessClient(hub, 3, "c", protocol="http")
    a.login(); b.login(); c.login()

    assert hub.session_count() == 3
    assert hub.online_accounts() == {1, 2, 3}
    hub.assert_invariants()


def test_takeover_over_http_protocol(hub):
    first = InProcessClient(hub, 4004, "dave", protocol="http")
    old = first.login()
    second = InProcessClient(hub, 4004, "dave", protocol="http")
    new = second.login()

    assert old.state == SessionState.CLOSED
    assert hub.active_session(4004).session_id == new.session_id
    hub.assert_invariants()


def test_login_during_shutdown_is_rejected(shutdown_hub):
    from session_hub.shutdown import ShutdownController

    client = InProcessClient(shutdown_hub, 9009, "early")
    client.login()

    controller = ShutdownController(
        shutdown_hub,
        notify_deadline_seconds=2.0,
        close_grace_seconds=0.01,
        total_budget_seconds=5.0,
    )
    controller.begin_shutdown()

    late = InProcessClient(shutdown_hub, 9010, "late")
    with pytest.raises(LoginRejected) as exc_info:
        late.login()
    assert exc_info.value.reason == "server is shutting down"
    assert shutdown_hub.stats["shutdown_logins_rejected"] >= 1
