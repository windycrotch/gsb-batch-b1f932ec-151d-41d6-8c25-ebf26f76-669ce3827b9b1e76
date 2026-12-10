"""验收场景 4：并发重连竞争——任意并发度下状态始终收敛为单会话。"""

import threading

from session_hub.session import SessionState
from tests.fakes import InProcessClient


def test_parallel_logins_same_account_converge(hub):
    account_id = 42
    results: list = []
    errors: list[Exception] = []

    def worker(seq: int):
        try:
            client = InProcessClient(
                hub, account_id, f"racer{seq}",
                protocol=["tcp", "websocket", "http"][seq % 3],
            )
            session = client.login()
            results.append((seq, client, session))
        except Exception as exc:  # pragma: no cover - 失败时暴露异常
            errors.append(exc)

    threads = [threading.Thread(target=worker, args=(i,)) for i in range(30)]
    for t in threads:
        t.start()
    for t in threads:
        t.join(timeout=10)

    assert not errors
    assert hub.session_count() == 1
    hub.assert_invariants()

    # 只有最后一个会话存活，其余全部关闭，且每个旧传输只被关闭一次
    winner = hub.active_session(account_id)
    assert winner is not None
    for _, client, session in results:
        if session is winner:
            assert session.active
            assert client.transport.close_count == 0
        else:
            assert session.state == SessionState.CLOSED
            assert client.transport.close_count == 1

    # 接管事件数 = 登录数 - 1，形成一条完整的接管链
    from session_hub.events import EventType
    assert hub.events.count(EventType.SESSION_TAKEOVER) == len(results) - 1


def test_concurrent_disconnect_and_login(hub):
    account_id = 77
    client = InProcessClient(hub, account_id, "orig")
    original = client.login()
    client.join("#lobby")

    stop = threading.Event()

    def churner():
        seq = 0
        while not stop.is_set():
            seq += 1
            c = InProcessClient(
                hub, account_id, f"churn{seq}",
                protocol=["tcp", "websocket", "http"][seq % 3],
            )
            c.login()
            c.join("#lobby")
            c.disconnect()

    def disconnecter():
        # 用原始会话的身份反复断开（它很快就不是有效会话了）
        while not stop.is_set():
            hub.disconnect(account_id, original.session_id, "stale-disconnect")

    t1 = threading.Thread(target=churner, daemon=True)
    t2 = threading.Thread(target=disconnecter, daemon=True)
    t1.start(); t2.start()

    import time
    time.sleep(1.5)
    stop.set()
    t1.join(timeout=5); t2.join(timeout=5)

    # 最终状态自洽：要么 0 条（最后一次是断开），要么 1 条（最后一次是登录）
    assert hub.session_count() in (0, 1)
    assert hub.known_session_count() == hub.session_count()
    hub.assert_invariants()


def test_concurrent_different_accounts(hub):
    errors: list[Exception] = []

    def worker(account_id: int):
        try:
            for _ in range(10):
                client = InProcessClient(hub, account_id, f"u{account_id}")
                client.login()
                client.set_status({"n": account_id})
                client.join("#global")
                client.disconnect()
        except Exception as exc:  # pragma: no cover
            errors.append(exc)

    threads = [threading.Thread(target=worker, args=(1000 + i,)) for i in range(20)]
    for t in threads:
        t.start()
    for t in threads:
        t.join(timeout=15)

    assert not errors
    assert hub.session_count() == 0
    # 所有会话都已离开频道，无成员残留
    assert hub.channels.member_count("#global") == 0
    hub.assert_invariants()
