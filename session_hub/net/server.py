"""三种接入方式的服务宿主：TCP(JSON-line) / WebSocket / HTTP 长轮询。

三个监听器共享同一个 :class:`SessionHub`，因此无论会话从哪种接入方式建立，
收敛、接管、释放与关停语义完全一致。全部基于标准库实现。
"""

from __future__ import annotations

from collections import deque
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from socketserver import ThreadingTCPServer
from threading import Condition
from typing import Any
import json
import socket

from ..events import EventType
from ..session import LoginRejected, Session
from . import websocket as ws
from .framing import ConnectionClosed, SocketTransport, encode_line, read_line


# --------------------------------------------------------------------- #
# HTTP 逻辑传输：一条会话对应一个 HttpTransport，请求通过长轮询取消息
# --------------------------------------------------------------------- #
class HttpTransport:
    def __init__(self, peer: str) -> None:
        self.peer = peer
        self._cond = Condition()
        self._queue: deque[dict[str, Any]] = deque()
        self._connected = True
        self.close_count = 0

    @property
    def connected(self) -> bool:
        return self._connected

    def send(self, message: dict[str, Any]) -> None:
        with self._cond:
            if not self._connected:
                return
            self._queue.append(message)
            self._cond.notify_all()

    def close(self) -> None:
        with self._cond:
            if not self._connected:
                return
            self._connected = False
            self.close_count += 1
            # 入队终态事件，保证下一次长轮询立即拿到可解释的关闭原因
            self._queue.append({"kind": "connection_closed"})
            self._cond.notify_all()

    def poll(self, timeout: float) -> list[dict[str, Any]]:
        with self._cond:
            if not self._queue and self._connected:
                self._cond.wait(timeout=timeout)
            events = list(self._queue)
            self._queue.clear()
            if not events and not self._connected:
                events = [{"kind": "connection_closed"}]
            return events


# --------------------------------------------------------------------- #
# 共享消息分发（TCP 与 WebSocket 帧处理完全一致）
# --------------------------------------------------------------------- #
def _dispatch(hub, session: Session, msg: dict[str, Any]) -> bool:
    """处理登录后的业务消息。返回 False 表示对端要求登出。"""
    kind = msg.get("kind")
    sid = session.session_id
    acct = session.account_id

    if kind == "heartbeat":
        ok = hub.heartbeat(acct, sid)
        session.transport.send({"kind": "heartbeat_ack", "ok": ok})

    elif kind == "status":
        ok = hub.set_status(acct, sid, msg.get("status", {}))
        session.transport.send({"kind": "status_ack", "ok": ok})

    elif kind == "join":
        ok = hub.join_channel(acct, sid, msg["channel"])
        session.transport.send(
            {"kind": "join_ack", "channel": msg["channel"], "ok": ok}
        )

    elif kind == "leave":
        ok = hub.leave_channel(acct, sid, msg["channel"])
        session.transport.send(
            {"kind": "leave_ack", "channel": msg["channel"], "ok": ok}
        )

    elif kind == "pm":
        outcome = hub.messages.send_private(
            acct, int(msg["target_id"]), str(msg.get("content", ""))
        )
        session.transport.send({
            "kind": "pm_ack",
            "result": outcome.result.value,
            "detail": outcome.detail,
        })

    elif kind == "channel_message":
        delivered = hub.messages.send_channel(
            acct, msg["channel"], str(msg.get("content", ""))
        )
        session.transport.send({
            "kind": "channel_message_ack",
            "channel": msg["channel"],
            "delivered": delivered,
        })

    elif kind == "logout":
        hub.disconnect(acct, sid, reason="client_logout")
        return False

    return True


def _serve_stream(hub, sock: socket.socket, peer: str, *, is_websocket: bool) -> None:
    session: Session | None = None
    transport: SocketTransport | None = None
    try:
        if is_websocket:
            ws.handshake(sock)

            def read_message() -> dict[str, Any]:
                _, payload = ws.recv_frame(sock)
                return json.loads(payload.decode("utf-8"))

            def write_message(message: dict[str, Any]) -> None:
                ws.send_text(sock, json.dumps(message, separators=(",", ":")))
        else:
            def read_message() -> dict[str, Any]:
                return json.loads(read_line(sock))

            def write_message(message: dict[str, Any]) -> None:
                sock.sendall(encode_line(message))

        # 第一条消息必须是 login
        first = read_message()
        if first.get("kind") != "login":
            write_message({"kind": "login_error", "reason": "first frame must be login"})
            return

        transport = SocketTransport(sock, peer, websocket=is_websocket)
        protocol = "websocket" if is_websocket else "tcp"
        try:
            session = hub.login(
                account_id=int(first["account_id"]),
                username=str(first["username"]),
                protocol=protocol,
                transport=transport,
                remote=peer,
            )
        except LoginRejected as exc:
            write_message({
                "kind": "login_error",
                "reason": exc.reason,
                "retry_after_ms": exc.retry_after_ms,
            })
            return

        write_message({
            "kind": "login_ok",
            "session_id": session.session_id,
            "generation": session.generation,
        })

        while True:
            msg = read_message()
            if not _dispatch(hub, session, msg):
                return

    except (ConnectionClosed, ConnectionResetError, BrokenPipeError, OSError):
        # 对端断开（也包括被接管后服务端主动关闭旧传输）
        pass
    except (json.JSONDecodeError, KeyError, ValueError):
        pass
    finally:
        if session is not None:
            # 幂等：若资源已通过接管/关停释放，这里是空操作
            hub.disconnect(session.account_id, session.session_id,
                           reason="transport_lost")


# --------------------------------------------------------------------- #
# TCP / WebSocket 监听器
# --------------------------------------------------------------------- #
class _ThreadingServer(ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True
    is_websocket = False


def _make_stream_server(hub, host: str, is_websocket: bool) -> _ThreadingServer:
    def handler(request, client_address, _server):
        _serve_stream(
            hub, request, f"{client_address[0]}:{client_address[1]}",
            is_websocket=is_websocket,
        )

    server = _ThreadingServer.__new__(_ThreadingServer)
    server.hub = hub
    server.is_websocket = is_websocket
    ThreadingTCPServer.__init__(server, (host, 0), handler)
    return server


# --------------------------------------------------------------------- #
# HTTP 监听器
# --------------------------------------------------------------------- #
class _HttpHandler(BaseHTTPRequestHandler):
    hub = None
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):  # 静音默认访问日志
        pass

    def _json(self, status: int, body: dict[str, Any]) -> None:
        data = json.dumps(body, separators=(",", ":")).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def _read_body(self) -> dict[str, Any]:
        length = int(self.headers.get("Content-Length", 0))
        if not length:
            return {}
        raw = self.rfile.read(length)
        return json.loads(raw.decode("utf-8"))

    def _require_session(self, body: dict[str, Any]) -> Session | None:
        session = self.hub.get_session(int(body["session_id"]))
        if session is None or session.account_id != int(body["account_id"]):
            self._json(404, {"error": "unknown or stale session"})
            return None
        return session

    def do_GET(self) -> None:
        path = self.path.split("?", 1)[0]
        if path == "/health":
            self._json(200, {
                "online": self.hub.session_count(),
                "shutting_down": self.hub.shutting_down,
            })
            return

        if path == "/poll":
            query = self.path.split("?", 1)[1] if "?" in self.path else ""
            params = dict(
                item.split("=", 1) for item in query.split("&") if "=" in item
            )
            session = self.hub.get_session(int(params.get("session_id", "0")))
            if session is None:
                self._json(404, {"error": "unknown session"})
                return
            transport = session.transport
            if not isinstance(transport, HttpTransport):
                self._json(409, {"error": "session is not http"})
                return
            # 长轮询：关停时 transport.close 会立即唤醒；
            # 已关闭会话的最后一次轮询返回终态事件
            events = transport.poll(timeout=20.0)
            self._json(200, {"events": events, "closed": session.closed})
            return

        self._json(404, {"error": "not found"})

    def do_POST(self) -> None:
        try:
            body = self._read_body()
        except (json.JSONDecodeError, ValueError):
            self._json(400, {"error": "bad json"})
            return

        if self.path == "/login":
            if self.hub.shutting_down:
                self.hub.stats["shutdown_logins_rejected"] += 1
                self.hub.events.emit(EventType.SHUTDOWN_LOGIN_REJECTED, {
                    "account_id": body.get("account_id"),
                    "protocol": "http",
                })
                self._json(503, {
                    "error": "server is shutting down",
                    "retry_after_ms": 5000,
                })
                return
            try:
                session = self.hub.login(
                    account_id=int(body["account_id"]),
                    username=str(body["username"]),
                    protocol="http",
                    transport=HttpTransport(self.client_address[0]),
                    remote=self.client_address[0],
                )
            except LoginRejected as exc:
                self._json(503, {"error": exc.reason,
                                 "retry_after_ms": exc.retry_after_ms})
                return
            self._json(200, {
                "session_id": session.session_id,
                "generation": session.generation,
            })
            return

        if self.path == "/logout":
            session = self._require_session(body)
            if session is None:
                return
            self.hub.disconnect(session.account_id, session.session_id,
                                reason="client_logout")
            self._json(200, {"ok": True})
            return

        if self.path == "/heartbeat":
            session = self._require_session(body)
            if session is None:
                return
            self._json(200, {"ok": self.hub.heartbeat(
                session.account_id, session.session_id)})
            return

        if self.path == "/status":
            session = self._require_session(body)
            if session is None:
                return
            ok = self.hub.set_status(
                session.account_id, session.session_id, body.get("status", {})
            )
            self._json(200, {"ok": ok})
            return

        if self.path == "/channels/join":
            session = self._require_session(body)
            if session is None:
                return
            ok = self.hub.join_channel(
                session.account_id, session.session_id, body["channel"]
            )
            self._json(200, {"ok": ok})
            return

        if self.path == "/pm":
            session = self._require_session(body)
            if session is None:
                return
            outcome = self.hub.messages.send_private(
                session.account_id,
                int(body["target_id"]),
                str(body.get("content", "")),
            )
            self._json(200, {"result": outcome.result.value,
                             "detail": outcome.detail})
            return

        self._json(404, {"error": "not found"})


class _HttpServer(ThreadingHTTPServer):
    allow_reuse_address = True
    daemon_threads = True

    def __init__(self, addr, hub):
        self.hub = hub
        handler = type("BoundHttpHandler", (_HttpHandler,), {"hub": hub})
        super().__init__(addr, handler)


# --------------------------------------------------------------------- #
# 宿主
# --------------------------------------------------------------------- #
class ServerHost:
    """同时拉起 TCP / WebSocket / HTTP 三个监听器。"""

    def __init__(self, hub, host: str = "127.0.0.1") -> None:
        self.hub = hub
        self.host = host
        self._tcp: _ThreadingServer | None = None
        self._ws: _ThreadingServer | None = None
        self._http: _HttpServer | None = None

    @property
    def tcp_port(self) -> int:
        return self._tcp.server_address[1]

    @property
    def ws_port(self) -> int:
        return self._ws.server_address[1]

    @property
    def http_port(self) -> int:
        return self._http.server_address[1]

    def start(self) -> "ServerHost":
        self._tcp = _make_stream_server(self.hub, self.host, is_websocket=False)
        self._ws = _make_stream_server(self.hub, self.host, is_websocket=True)
        self._http = _HttpServer((self.host, 0), self.hub)

        import threading
        for server, name in (
            (self._tcp, "tcp"),
            (self._ws, "websocket"),
            (self._http, "http"),
        ):
            thread = threading.Thread(
                target=server.serve_forever,
                name=f"session-hub-{name}",
                daemon=True,
            )
            thread.start()
        return self

    def stop(self) -> None:
        for server in (self._tcp, self._ws, self._http):
            if server is not None:
                server.shutdown()
                server.server_close()
        self._tcp = self._ws = self._http = None
