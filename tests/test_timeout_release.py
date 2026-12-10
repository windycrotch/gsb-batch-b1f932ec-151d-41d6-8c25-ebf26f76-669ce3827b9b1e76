"""验收场景 2：超时释放——在线名额、频道成员关系、状态缓存在有限时间内回收。"""

import time

from session_hub.events import EventType
from session_hub.hub import SessionHub
from session_hub.session import SessionState
from tests.fakes import InProcessClient, wait_until


def test_reaper_closes_idle_session(reaper_hub):
    client = InProcessClient(reaper_hub, 100, "idle")
    session = client.login()
    client.join("#osu")
    client.set_status({"action": "playing"})

    assert reaper_hub.session_count() == 1
    assert reaper_hub.channels.member_count("#osu") == 1
    assert reaper_hub.status_of(100) is not None

    # 不发心跳，等待 reaper 在有限时间内回收（超时阈值 0.3s，轮询间隔 0.02s）
    assert wait_until(lambda: session.state == SessionState.CLOSED, timeout=3.0)

    assert reaper_hub.session_count() == 0
    assert reaper_hub.known_session_count() == 0
    assert reaper_hub.status_of(100) is None
    assert reaper_hub.channels.member_count("#osu") == 0
    assert not client.transport.connected
    assert reaper_hub.stats["timeouts"] == 1

    events = reaper_hub.events.of_type(EventType.SESSION_TIMEOUT)
    assert len(events) == 1
    assert events[0].detail["session_id"] == session.session_id
    reaper_hub.assert_invariants()


def test_heartbeat_keeps_session_alive(reaper_hub):
    client = InProcessClient(reaper_hub, 101, "active")
    session = client.login()

    deadline = time.monotonic() + 1.0
    while time.monotonic() < deadline:
        assert client.heartbeat() is True
        time.sleep(0.05)

    assert session.active
    assert reaper_hub.session_count() == 1
    assert reaper_hub.stats["timeouts"] == 0


def test_manual_reap_once_releases_all_idle(reaper_hub):
    clients = [InProcessClient(reaper_hub, i, f"u{i}") for i in range(5)]
    for client in clients:
        client.login()
        client.join("#lobby")

    # 让全部会话都超时
    future = time.monotonic() + 1.0
    reaped = reaper_hub.reap_once(now=future)

    assert len(reaped) == 5
    assert reaper_hub.session_count() == 0
    assert reaper_hub.channels.member_count("#lobby") == 0
    assert reaper_hub.status_of(2) is None


def test_timeout_does_not_touch_other_sessions():
    # 独立 hub：短超时会话与长超时会话并存，验证回收互不影响
    hub = SessionHub(session_timeout=0.2, reaper_interval=0.02)
    hub.start_reaper()
    try:
        idle = InProcessClient(hub, 200, "idle")
        busy = InProcessClient(hub, 201, "busy")
        idle_session = idle.login()
        busy_session = busy.login()
        idle.join("#osu")
        busy.join("#osu")

        # busy 会话持续心跳，始终刷新 last_seen
        def keep_alive():
            end = time.monotonic() + 1.2
            while time.monotonic() < end:
                busy.heartbeat()
                time.sleep(0.03)

        import threading
        t = threading.Thread(target=keep_alive, daemon=True)
        t.start()

        assert wait_until(lambda: idle_session.state == SessionState.CLOSED,
                          timeout=3.0)
        t.join(timeout=2.0)

        assert busy_session.active
        assert hub.online_accounts() == {201}
        assert hub.channels.member_count("#osu") == 1
        assert busy_session.session_id in hub.channels.get("#osu").member_ids()
        assert hub.status_of(200) is None
        assert hub.status_of(201) is not None
        hub.assert_invariants()
    finally:
        hub.stop_reaper()
