import os
import sys

import pytest

# 让测试可以从仓库根目录直接 import session_hub / tests
sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from session_hub.hub import SessionHub
from session_hub.net.server import ServerHost
from tests.fakes import InProcessClient


@pytest.fixture
def hub():
    h = SessionHub(session_timeout=30.0, reaper_interval=0.05)
    yield h
    h.stop_reaper()


@pytest.fixture
def reaper_hub():
    h = SessionHub(session_timeout=0.3, reaper_interval=0.02)
    h.start_reaper()
    yield h
    h.stop_reaper()


@pytest.fixture
def shutdown_hub():
    h = SessionHub(session_timeout=30.0, reaper_interval=0.05)
    yield h
    h.stop_reaper()


@pytest.fixture
def network_host(hub):
    host = ServerHost(hub, host="127.0.0.1").start()
    yield host
    host.stop()


def make_clients(hub, account_ids, protocol="tcp"):
    clients = []
    for account_id in account_ids:
        client = InProcessClient(hub, account_id, protocol=protocol)
        client.login()
        clients.append(client)
    return clients
