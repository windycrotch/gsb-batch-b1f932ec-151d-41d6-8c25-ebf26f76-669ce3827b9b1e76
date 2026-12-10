"""验收场景 3：关停排空——拒绝新登录、恰好一次重启提示、5 秒内退出。"""

import time

import pytest

from session_hub.events import EventType
from session_hub.session import LoginRejected, SessionState
from session_hub.shutdown import ShutdownController, ShutdownPhase
from tests.fakes import InProcessClient


def make_controller(hub, grace=0.05, budget=5.0, deadline=2.0, sleep=None):
    return ShutdownController(
        hub,
        notify_deadline_seconds=deadline,
        close_grace_seconds=grace,
        total_budget_seconds=budget,
        sleep=sleep or time.sleep,
    )


def test_shutdown_drains_all_sessions_within_budget(hub):
    clients = [InProcessClient(hub, i, f"u{i}") for i in range(20)]
    for client in clients:
        client.login()
        client.join("#osu")

    controller = make_controller(hub, grace=0.05)
    start = time.monotonic()
    report = controller.begin_shutdown()
    elapsed = time.monotonic() - start

    assert controller.phase == ShutdownPhase.COMPLETED
    assert report.within_budget
    assert elapsed < 5.0
    assert len(report.notified_session_ids) == 20
    assert len(report.closed_session_ids) == 20

    # 每个会话恰好一次重启提示、一次连接关闭
    for client in clients:
        restarts = client.messages_of("server_restart")
        assert len(restarts) == 1
        assert restarts[0]["retry_in_ms"] == 5000
        assert client.transport.close_count == 1
        assert client.session.state == SessionState.CLOSED

    assert hub.session_count() == 0
    assert hub.known_session_count() == 0
    assert hub.channels.member_count("#osu") == 0
    hub.assert_invariants()


def test_shutdown_rejects_new_logins_immediately(hub):
    existing = InProcessClient(hub, 1, "existing")
    existing.login()

    controller = make_controller(hub, grace=0.02)
    controller.begin_shutdown()

    # 关停后到达的登录必须立即失败而不是挂起
    started = time.monotonic()
    with pytest.raises(LoginRejected):
        InProcessClient(hub, 2, "late").login()
    assert time.monotonic() - started < 0.5

    assert hub.stats["shutdown_logins_rejected"] >= 1
    rejected = hub.events.of_type(EventType.SHUTDOWN_LOGIN_REJECTED)
    assert any(e.detail["account_id"] == 2 for e in rejected)


def test_shutdown_is_idempotent_and_never_double_notifies(hub):
    client = InProcessClient(hub, 7, "lonely")
    client.login()

    controller = make_controller(hub, grace=0.01)
    first = controller.begin_shutdown()
    second = controller.begin_shutdown()

    assert first is second
    assert len(client.messages_of("server_restart")) == 1
    assert client.transport.close_count == 1


def test_restart_notification_precedes_connection_close(hub):
    client = InProcessClient(hub, 8, "order")
    session = client.login()
    observed: list[str] = []

    transport = client.transport
    original_send = transport.send

    def tracked_send(message):
        observed.append(message["kind"])
        original_send(message)

    transport.send = tracked_send
    original_close = transport.close

    def tracked_close():
        observed.append("transport_close")
        original_close()

    transport.close = tracked_close

    make_controller(hub, grace=0.02).begin_shutdown()
    assert observed.index("server_restart") < observed.index("transport_close")
    assert session.state == SessionState.CLOSED


def test_login_racing_with_shutdown_cannot_slip_through(hub):
    """关停门闩与登录在同一把锁上串行：竞态登录要么成功（随后被排空），
    要么被拒，绝不允许出现关停后仍有新会话长期存活。"""
    import threading

    outcomes: list[str] = []
    barrier = threading.Barrier(2)

    def racer():
        barrier.wait()
        try:
            InProcessClient(hub, 555, "racer").login()
            outcomes.append("accepted")
        except LoginRejected:
            outcomes.append("rejected")

    t = threading.Thread(target=racer)
    t.start()
    barrier.wait()
    report = make_controller(hub, grace=0.01).begin_shutdown()
    t.join(timeout=2.0)

    assert outcomes == ["accepted"] or outcomes == ["rejected"]
    # 无论哪种结果，排空结束后在线数必须为 0
    assert hub.session_count() == 0
    if outcomes == ["accepted"]:
        # 被接受的竞态登录也一定收到了关停通知并被关闭
        assert report.notified_session_ids or hub.events.count(
            EventType.RESTART_NOTIFIED
        ) >= 1


def test_shutdown_report_is_observable(hub):
    for i in range(3):
        InProcessClient(hub, 100 + i, f"u{i}").login()

    report = make_controller(hub, grace=0.01).begin_shutdown()
    payload = report.as_dict()
    assert payload["notified"] == 3
    assert payload["closed"] == 3
    assert payload["duplicate_notifications"] == 0
    assert payload["within_budget"] is True

    completed = hub.events.of_type(EventType.SHUTDOWN_COMPLETED)
    assert len(completed) == 1
