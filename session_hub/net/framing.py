"""TCP 行帧与 socket 传输封装。"""

from __future__ import annotations

from typing import Any
import json
import socket
import threading


MAX_LINE_BYTES = 1 * 1024 * 1024  # 单行消息上限，防止异常对端拖垮内存


class ConnectionClosed(Exception):
    pass


def encode_line(message: dict[str, Any]) -> bytes:
    return (json.dumps(message, separators=(",", ":")) + "\n").encode("utf-8")


def read_line(sock: socket.socket, max_bytes: int = MAX_LINE_BYTES) -> str:
    """读取以 ``\\n`` 结尾的一行（不含换行符）；连接关闭时抛 ConnectionClosed。"""
    chunks: list[bytes] = []
    total = 0
    while True:
        byte = sock.recv(1)
        if not byte:
            raise ConnectionClosed("peer closed connection")
        if byte == b"\n":
            return b"".join(chunks).decode("utf-8").rstrip("\r")
        chunks.append(byte)
        total += 1
        if total > max_bytes:
            raise ConnectionClosed("line exceeds maximum frame size")


class SocketTransport:
    """TCP JSON-line 传输（也可配置为 WebSocket 文本帧），线程安全且 close 幂等。"""

    def __init__(self, sock: socket.socket, peer: str, *, websocket: bool = False) -> None:
        self._sock = sock
        self.peer = peer
        self._websocket = websocket
        self._lock = threading.Lock()
        self._connected = True

    @property
    def connected(self) -> bool:
        return self._connected

    def send(self, message: dict[str, Any]) -> None:
        if not self._connected:
            return
        text = json.dumps(message, separators=(",", ":"))
        with self._lock:
            if not self._connected:
                return
            try:
                if self._websocket:
                    # 延迟导入，避免纯 TCP 使用方承担 websocket 模块开销
                    from .websocket import send_text
                    send_text(self._sock, text)
                else:
                    self._sock.sendall((text + "\n").encode("utf-8"))
            except OSError:
                # 对端已不可达；状态机侧的 disconnect 会完成资源回收
                self._connected = False

    def close(self) -> None:
        with self._lock:
            if not self._connected:
                return
            self._connected = False
            try:
                self._sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            try:
                self._sock.close()
            except OSError:
                pass
