"""本地假连接与真实 socket 客户端，用于驱动全部验收场景。

不依赖真实 osu! 客户端或任何外部服务。
"""

from __future__ import annotations

from typing import Any
import json
import socket
import time
import urllib.request
import urllib.error

from session_hub.net import websocket as ws
from session_hub.net.framing import ConnectionClosed, encode_line, read_line
from session_hub.session import FakeTransport


# --------------------------------------------------------------------- #
# 进程内客户端：直接驱动 SessionHub，压力测试用它避免 socket 开销噪音
# --------------------------------------------------------------------- #
class InProcessClient:
    def __init__(self, hub, account_id: int, username: str | None = None,
                 protocol: str = "tcp") -> None:
        self.hub = hub
        self.account_id = account_id
        self.username = username or f"user{account_id}"
        self.protocol = protocol
        self.transport = FakeTransport(label=f"{protocol}:{account_id}")
        self.session = None

    def login(self):
        self.session = self.hub.login(
            account_id=self.account_id,
            username=self.username,
            protocol=self.protocol,
            transport=self.transport,
        )
        return self.session

    def disconnect(self, reason: str = "test_disconnect") -> bool:
        assert self.session is not None
        return self.hub.disconnect(self.account_id, self.session.session_id, reason)

    def heartbeat(self) -> bool:
        return self.hub.heartbeat(self.account_id, self.session.session_id)

    def join(self, channel: str) -> bool:
        return self.hub.join_channel(
            self.account_id, self.session.session_id, channel
        )

    def leave(self, channel: str) -> bool:
        return self.hub.leave_channel(
            self.account_id, self.session.session_id, channel
        )

    def set_status(self, status: dict[str, Any]) -> bool:
        return self.hub.set_status(
            self.account_id, self.session.session_id, status
        )

    def pm(self, target_id: int, content: str):
        return self.hub.messages.send_private(
            self.account_id, target_id, content
        )

    def channel_message(self, channel: str, content: str) -> int:
        return self.hub.messages.send_channel(
            self.account_id, channel, content
        )

    def messages_of(self, kind: str):
        return self.transport.messages_of(kind)

    def drain(self):
        return self.transport.drain()


# --------------------------------------------------------------------- #
# 真实 TCP JSON-line 客户端
# --------------------------------------------------------------------- #
class TcpClient:
    def __init__(self, host: str, port: int, timeout: float = 5.0) -> None:
        self.sock = socket.create_connection((host, port), timeout=timeout)
        self.sock.settimeout(timeout)

    def _send(self, message: dict[str, Any]) -> None:
        self.sock.sendall(encode_line(message))

    def _recv(self) -> dict[str, Any]:
        return json.loads(read_line(self.sock))

    def login(self, account_id: int, username: str):
        self._send({"kind": "login", "account_id": account_id,
                    "username": username})
        return self._recv()

    def heartbeat(self):
        self._send({"kind": "heartbeat"})
        return self._recv()

    def join(self, channel: str):
        self._send({"kind": "join", "channel": channel})
        return self._recv()

    def pm(self, target_id: int, content: str):
        self._send({"kind": "pm", "target_id": target_id, "content": content})
        return self._recv()

    def logout(self):
        self._send({"kind": "logout"})

    def recv(self, timeout: float | None = None):
        if timeout is not None:
            self.sock.settimeout(timeout)
        try:
            return self._recv()
        except (socket.timeout, ConnectionClosed, OSError):
            return None
        finally:
            if timeout is not None:
                self.sock.settimeout(5.0)

    def close(self) -> None:
        try:
            self.sock.close()
        except OSError:
            pass


# --------------------------------------------------------------------- #
# 真实 WebSocket 客户端
# --------------------------------------------------------------------- #
class WebSocketClient:
    def __init__(self, host: str, port: int, timeout: float = 5.0) -> None:
        self.sock = socket.create_connection((host, port), timeout=timeout)
        self.sock.settimeout(timeout)
        ws.client_handshake(self.sock)

    def _send(self, message: dict[str, Any]) -> None:
        ws.client_send_text(
            self.sock, json.dumps(message, separators=(",", ":"))
        )

    def _recv(self) -> dict[str, Any]:
        _, payload = ws.client_recv_frame(self.sock)
        return json.loads(payload.decode("utf-8"))

    def login(self, account_id: int, username: str):
        self._send({"kind": "login", "account_id": account_id,
                    "username": username})
        return self._recv()

    def heartbeat(self):
        self._send({"kind": "heartbeat"})
        return self._recv()

    def join(self, channel: str):
        self._send({"kind": "join", "channel": channel})
        return self._recv()

    def pm(self, target_id: int, content: str):
        self._send({"kind": "pm", "target_id": target_id, "content": content})
        return self._recv()

    def recv(self, timeout: float | None = None):
        if timeout is not None:
            self.sock.settimeout(timeout)
        try:
            return self._recv()
        except (socket.timeout, ConnectionClosed, OSError):
            return None
        finally:
            if timeout is not None:
                self.sock.settimeout(5.0)

    def close(self) -> None:
        try:
            self.sock.close()
        except OSError:
            pass


# --------------------------------------------------------------------- #
# 真实 HTTP 客户端（长轮询）
# --------------------------------------------------------------------- #
class HttpClient:
    def __init__(self, base_url: str, timeout: float = 25.0) -> None:
        self.base_url = base_url.rstrip("/")
        self.timeout = timeout
        self.session_id: int | None = None
        self.account_id: int | None = None

    def _post(self, path: str, body: dict[str, Any]) -> tuple[int, dict]:
        data = json.dumps(body).encode("utf-8")
        request = urllib.request.Request(
            self.base_url + path,
            data=data,
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        try:
            with urllib.request.urlopen(request, timeout=self.timeout) as resp:
                return resp.status, json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as exc:
            return exc.code, json.loads(exc.read().decode("utf-8"))

    def login(self, account_id: int, username: str):
        status, body = self._post("/login", {
            "account_id": account_id, "username": username,
        })
        if status == 200:
            self.session_id = body["session_id"]
            self.account_id = account_id
        return status, body

    def heartbeat(self):
        return self._post("/heartbeat", {
            "account_id": self.account_id, "session_id": self.session_id,
        })

    def join(self, channel: str):
        return self._post("/channels/join", {
            "account_id": self.account_id,
            "session_id": self.session_id,
            "channel": channel,
        })

    def pm(self, target_id: int, content: str):
        return self._post("/pm", {
            "account_id": self.account_id,
            "session_id": self.session_id,
            "target_id": target_id,
            "content": content,
        })

    def logout(self):
        status, body = self._post("/logout", {
            "account_id": self.account_id, "session_id": self.session_id,
        })
        self.session_id = None
        return status, body

    def poll(self, timeout: float = 22.0):
        old = self.timeout
        self.timeout = timeout
        try:
            with urllib.request.urlopen(
                f"{self.base_url}/poll?session_id={self.session_id}",
                timeout=timeout,
            ) as resp:
                return json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as exc:
            # 会话墓碑也被回收时，向调用方呈现为连接关闭终态
            if exc.code == 404:
                return {"events": [{"kind": "connection_closed"}], "closed": True}
            raise
        finally:
            self.timeout = old


def wait_until(condition, timeout: float = 3.0, interval: float = 0.02) -> bool:
    """轮询等待条件成立（测试辅助）。"""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if condition():
            return True
        time.sleep(interval)
    return condition()
