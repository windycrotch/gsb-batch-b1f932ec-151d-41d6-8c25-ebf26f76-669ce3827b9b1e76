"""验收场景 5：重复断开幂等——不二次释放，也不误删其他会话的状态。"""

from session_hub.events import EventType
from session_hub.session import SessionState
from tests.fakes import InProcessClient


def test_double_disconnect_is_noop(hub):
    client = InProcessClient(hub, 1, "alice")
    session = client.login()
    client.join("#osu")
    client.set_status({"action": "idle"})

    assert client.disconnect() is True
    assert session.state == SessionState.CLOSED

    ignored_before = hub.stats["duplicate_disconnects_ignored"]
    assert client.disconnect() is False
    assert client.disconnect("late duplicate") is False
    assert hub.stats["duplicate_disconnects_ignored"] == ignored_before + 2

    # 只产生了一次断开事件、一次缓存删除
    disconnects = hub.events.of_type(EventType.SESSION_DISCONNECTED)
    assert len(disconnects) == 1
    cache_deletes = hub.events.of_type(EventType.STATUS_CACHE_DELETED)
    assert len(cache_deletes) == 1
    assert client.transport.close_count == 1
    hub.assert_invariants()


def test_stale_session_cannot_delete_successor_state(hub):
    first = InProcessClient(hub, 10, "bob")
    old = first.login()
    first.join("#osu")
    first.set_status({"action": "v1"})

    second = InProcessClient(hub, 10, "bob", protocol="websocket")
    new = second.login()
    second.set_status({"action": "v2"})

    # 旧会话的迟到断开：必须是空操作，新会话的名额/缓存/频道全部保留
    assert hub.disconnect(10, old.session_id, "late transport close") is False
    assert hub.session_count() == 1
    assert hub.active_session(10).session_id == new.session_id
    assert hub.status_of(10) == {"action": "v2"}
    assert new.session_id in hub.channels.get("#osu").member_ids()
    assert second.transport.connected
    hub.assert_invariants()


def test_disconnect_with_foreign_account_id_is_rejected(hub):
    client = InProcessClient(hub, 20, "carol")
    session = client.login()

    # 用错误的账号 id 配合真实 session id，也不能释放资源
    assert hub.disconnect(999, session.session_id, "spoofed") is False
    assert hub.session_count() == 1
    assert session.active
    assert hub.stats["duplicate_disconnects_ignored"] >= 1


def test_disconnect_unknown_session(hub):
    assert hub.disconnect(1, 999999, "never existed") is False
    assert hub.session_count() == 0


def test_repeated_disconnect_under_threads(hub):
    import threading

    client = InProcessClient(hub, 30, "dave")
    session = client.login()
    client.join("#a"); client.join("#b")

    errors: list[Exception] = []

    def worker():
        try:
            for _ in range(50):
                hub.disconnect(30, session.session_id, "duplicate")
        except Exception as exc:  # pragma: no cover
            errors.append(exc)

    threads = [threading.Thread(target=worker) for _ in range(8)]
    for t in threads:
        t.start()
    for t in threads:
        t.join(timeout=10)

    assert not errors
    assert hub.session_count() == 0
    assert hub.known_session_count() == 0
    assert hub.channels.member_count("#a") == 0
    assert hub.channels.member_count("#b") == 0
    assert hub.status_of(30) is None
    assert client.transport.close_count == 1
    hub.assert_invariants()


def test_retired_session_channels_are_released_once(hub):
    first = InProcessClient(hub, 40, "erin")
    old = first.login()
    first.join("#osu"); first.join("#english")

    second = InProcessClient(hub, 40, "erin", protocol="http")
    new = second.login()

    # 接管时旧会话的频道名额已被回收并由新会话继承
    assert old.channels == set()
    assert new.channels == {"#osu", "#english"}
    assert hub.channels.member_count("#osu") == 1
    assert hub.channels.member_count("#english") == 1

    # 旧会话随后的断开不得再次操作频道
    hub.disconnect(40, old.session_id, "late")
    assert hub.channels.member_count("#osu") == 1
    assert hub.channels.member_count("#english") == 1
    hub.assert_invariants()
