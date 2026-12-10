"""最小 WebSocket（RFC 6455）实现：服务端握手、文本帧编解码。

仅实现验收所需子集——文本帧、客户端掩码、ping/pong、close 帧，
不依赖任何第三方库。
"""

from __future__ import annotations

import base64
import hashlib
import os
import socket
import struct

from .framing import ConnectionClosed

WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
OPCODE_CONT = 0x0
OPCODE_TEXT = 0x1
OPCODE_CLOSE = 0x8
OPCODE_PING = 0x9
OPCODE_PONG = 0xA


def accept_key(sec_websocket_key: str) -> str:
    digest = hashlib.sha1((sec_websocket_key + WS_GUID).encode()).digest()
    return base64.b64encode(digest).decode()


def handshake(sock: socket.socket) -> str:
    """完成服务端握手，返回请求路径（可用于路由区分）。"""
    data = b""
    while b"\r\n\r\n" not in data:
        chunk = sock.recv(4096)
        if not chunk:
            raise ConnectionClosed("ws handshake incomplete")
        data += chunk
        if len(data) > 65536:
            raise ConnectionClosed("ws handshake too large")

    head, _, _ = data.partition(b"\r\n\r\n")
    lines = head.decode("latin-1").split("\r\n")
    request_line = lines[0]
    path = request_line.split(" ")[1] if " " in request_line else "/"

    headers: dict[str, str] = {}
    for line in lines[1:]:
        if ":" in line:
            name, _, value = line.partition(":")
            headers[name.strip().lower()] = value.strip()

    key = headers.get("sec-websocket-key")
    if not key:
        raise ConnectionClosed("missing sec-websocket-key")

    response = (
        "HTTP/1.1 101 Switching Protocols\r\n"
        "Upgrade: websocket\r\n"
        "Connection: Upgrade\r\n"
        f"Sec-WebSocket-Accept: {accept_key(key)}\r\n\r\n"
    )
    sock.sendall(response.encode("latin-1"))
    return path


def _recv_exactly(sock: socket.socket, n: int) -> bytes:
    buf = b""
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            raise ConnectionClosed("short read")
        buf += chunk
    return buf


def recv_frame(sock: socket.socket) -> tuple[int, bytes]:
    """读取一帧，返回 (opcode, payload)；自动处理分片与控制帧。"""
    text_parts: list[bytes] = []
    while True:
        b1, b2 = _recv_exactly(sock, 2)
        fin = b1 & 0x80
        opcode = b1 & 0x0F
        masked = b2 & 0x80
        length = b2 & 0x7F

        if length == 126:
            length = struct.unpack("!H", _recv_exactly(sock, 2))[0]
        elif length == 127:
            length = struct.unpack("!Q", _recv_exactly(sock, 8))[0]

        mask = _recv_exactly(sock, 4) if masked else b""
        payload = _recv_exactly(sock, length) if length else b""
        if masked:
            payload = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))

        if opcode == OPCODE_CLOSE:
            raise ConnectionClosed("ws close frame")
        if opcode == OPCODE_PING:
            send_frame(sock, OPCODE_PONG, payload)
            continue
        if opcode in (OPCODE_TEXT, OPCODE_CONT):
            text_parts.append(payload)
            if fin:
                return OPCODE_TEXT, b"".join(text_parts)
        elif opcode == OPCODE_PONG:
            continue


def send_frame(sock: socket.socket, opcode: int, payload: bytes = b"") -> None:
    header = bytes([0x80 | opcode])
    length = len(payload)
    if length < 126:
        header += bytes([length])
    elif length < 65536:
        header += bytes([126]) + struct.pack("!H", length)
    else:
        header += bytes([127]) + struct.pack("!Q", length)
    sock.sendall(header + payload)


def send_text(sock: socket.socket, text: str) -> None:
    send_frame(sock, OPCODE_TEXT, text.encode("utf-8"))


def client_handshake(sock: socket.socket, path: str = "/") -> None:
    """客户端侧握手（测试客户端使用）。"""
    key = base64.b64encode(os.urandom(16)).decode()
    request = (
        f"GET {path} HTTP/1.1\r\n"
        "Host: localhost\r\n"
        "Upgrade: websocket\r\n"
        "Connection: Upgrade\r\n"
        f"Sec-WebSocket-Key: {key}\r\n"
        "Sec-WebSocket-Version: 13\r\n\r\n"
    )
    sock.sendall(request.encode("latin-1"))
    data = b""
    while b"\r\n\r\n" not in data:
        chunk = sock.recv(4096)
        if not chunk:
            raise ConnectionClosed("client handshake failed")
        data += chunk
    if b" 101 " not in data.split(b"\r\n", 1)[0]:
        raise ConnectionClosed(f"bad handshake response: {data[:64]!r}")


def client_send_text(sock: socket.socket, text: str) -> None:
    payload = text.encode("utf-8")
    mask = os.urandom(4)
    masked = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
    length = len(payload)
    header = bytes([0x80 | OPCODE_TEXT])
    if length < 126:
        header += bytes([0x80 | length])
    elif length < 65536:
        header += bytes([0x80 | 126]) + struct.pack("!H", length)
    else:
        header += bytes([0x80 | 127]) + struct.pack("!Q", length)
    sock.sendall(header + mask + masked)


def client_recv_frame(sock: socket.socket) -> tuple[int, bytes]:
    """客户端侧收帧（服务端不掩码）。"""
    b1, b2 = _recv_exactly(sock, 2)
    fin = b1 & 0x80
    opcode = b1 & 0x0F
    length = b2 & 0x7F
    if length == 126:
        length = struct.unpack("!H", _recv_exactly(sock, 2))[0]
    elif length == 127:
        length = struct.unpack("!Q", _recv_exactly(sock, 8))[0]
    payload = _recv_exactly(sock, length) if length else b""

    if opcode == OPCODE_CLOSE:
        raise ConnectionClosed("ws close frame")
    if opcode == OPCODE_PING:
        send_frame(sock, OPCODE_PONG, payload)
        return client_recv_frame(sock)
    if fin and opcode == OPCODE_TEXT:
        return opcode, payload
    # 分片消息（验收场景不主动产生）：简单拼接
    parts = [payload]
    while not fin:
        b1, b2 = _recv_exactly(sock, 2)
        fin = b1 & 0x80
        opcode = b1 & 0x0F
        length = b2 & 0x7F
        if length == 126:
            length = struct.unpack("!H", _recv_exactly(sock, 2))[0]
        elif length == 127:
            length = struct.unpack("!Q", _recv_exactly(sock, 8))[0]
        parts.append(_recv_exactly(sock, length) if length else b"")
    return OPCODE_TEXT, b"".join(parts)
