"""验收场景 6：玩家列表、好友可见性、私聊投递只反映当前有效会话。"""

from session_hub.messages import PmResult
from tests.fakes import InProcessClient


def test_player_listing_deduplicates_accounts(hub):
    alice = InProcessClient(hub, 1, "alice")
    alice.login()

    # 重连多次后列表里仍然只有一个 alice
    for proto in ("websocket", "http", "tcp"):
        InProcessClient(hub, 1, "alice", protocol=proto).login()

    listing = hub.player_listing()
    assert len(listing) == 1
    assert listing[0]["account_id"] == 1
    assert len({row["session_id"] for row in listing}) == 1


def test_friend_visibility_tracks_only_active_sessions(hub):
    hub.friends.add_friendship(1, 2)
    hub.friends.add_friendship(1, 3)

    alice = InProcessClient(hub, 1, "alice")
    bob = InProcessClient(hub, 2, "bob")
    alice.login(); bob.login()

    assert hub.online_friends(1) == {2}
    assert hub.online_friends(2) == {1}
    # 未上线的账号 3 视角：好友 1 在线
    assert hub.online_friends(3) == {1}
    # 无好友关系的账号看不到任何人
    assert hub.online_friends(42) == set()

    # bob 重连后可见性不变、且不会出现两个 bob
    bob2 = InProcessClient(hub, 2, "bob", protocol="websocket")
    bob2.login()
    assert hub.online_friends(1) == {2}
    assert len(hub.online_friends(1)) == 1

    # bob 下线后可见性立即消失
    bob2.disconnect()
    assert hub.online_friends(1) == set()


def test_pm_delivered_to_current_session_only(hub):
    alice = InProcessClient(hub, 1, "alice")
    bob_old = InProcessClient(hub, 2, "bob")
    alice.login(); bob_old.login()

    bob_new = InProcessClient(hub, 2, "bob", protocol="websocket")
    bob_new.login()

    outcome = alice.pm(2, "hello after reconnect")
    assert outcome.result is PmResult.DELIVERED

    # 新会话收到，旧会话（已关闭）一条都收不到
    new_messages = bob_new.messages_of("private_message")
    assert len(new_messages) == 1
    assert new_messages[0]["content"] == "hello after reconnect"
    assert bob_old.messages_of("private_message") == []


def test_pm_to_offline_account_is_reported(hub):
    alice = InProcessClient(hub, 1, "alice")
    alice.login()

    outcome = alice.pm(999, "anyone there?")
    assert outcome.result is PmResult.OFFLINE
    assert "not online" in outcome.detail


def test_friends_only_dm_enforcement(hub):
    hub.friends.add_friendship(1, 2)

    alice = InProcessClient(hub, 1, "alice")
    dave = InProcessClient(hub, 4, "dave")
    bob = InProcessClient(hub, 2, "bob")
    alice.login(); dave.login(); bob.login()
    bob.set_status({"friends_only_dms": True})

    # 非好友被明确拒绝
    blocked = dave.pm(2, "spam")
    assert blocked.result is PmResult.BLOCKED_FRIENDS_ONLY
    assert bob.messages_of("private_message") == []

    # 好友正常投递
    ok = alice.pm(2, "hey friend")
    assert ok.result is PmResult.DELIVERED
    assert len(bob.messages_of("private_message")) == 1


def test_channel_membership_and_delivery_follow_active_session(hub):
    alice = InProcessClient(hub, 1, "alice")
    bob = InProcessClient(hub, 2, "bob")
    alice.login(); bob.login()
    alice.join("#osu"); bob.join("#osu")

    delivered = alice.channel_message("#osu", "hi channel")
    assert delivered == 1
    assert len(bob.messages_of("channel_message")) == 1

    # bob 重连并继承频道后，消息继续可达
    bob2 = InProcessClient(hub, 2, "bob", protocol="http")
    bob2.login()
    assert "#osu" in bob2.session.channels

    delivered = alice.channel_message("#osu", "hi again")
    assert delivered == 1
    assert len(bob2.messages_of("channel_message")) == 1


def test_status_cache_owned_by_current_session(hub):
    bob = InProcessClient(hub, 2, "bob")
    old = bob.login()
    bob.set_status({"action": "multiplayer"})
    assert hub.status_of(2) == {"action": "multiplayer"}

    bob2 = InProcessClient(hub, 2, "bob", protocol="websocket")
    bob2.login()
    # 接管后缓存被重置为新会话的状态
    assert hub.status_of(2) == {}

    bob2.set_status({"action": "menu"})
    assert hub.status_of(2) == {"action": "menu"}

    # 旧会话的写入被身份校验拒绝
    assert hub.set_status(2, old.session_id, {"action": "ghost"}) is False
    assert hub.status_of(2) == {"action": "menu"}
