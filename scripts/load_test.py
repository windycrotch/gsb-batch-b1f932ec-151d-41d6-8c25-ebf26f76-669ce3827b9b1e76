#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
load_test.py — 统一认证平台 /api/v1/auth/refresh 本地压测驱动（仅使用 Python 标准库）。

场景（与任务验收口径一致）：
  * N 台设备（默认 200）使用同一账号、同一应用，各自携带独立 X-Device-ID 登录；
  * 每台设备串行连续刷新 R 次（默认 20），刷新令牌按轮换链逐次更新；
  * 统计刷新接口的状态码分布与延迟分位（P50/P95/P99/Max）；
  * 断言：无 5xx、无业务失败；P95 <= 150ms、P99 <= 300ms；
  * 压测结束后直接通过 Redis RESP 协议统计 lauth:sess:* 会话键数量，
    断言有效会话数 == 设备数（每设备恰好一个会话，无残留）。

用法示例：
  python scripts/load_test.py \
      --base-url http://127.0.0.1:8080/api/v1 \
      --app-id 11111111-1111-4111-8111-111111111111 \
      --username loaduser --password 'Load@12345' \
      --devices 200 --rounds 20 \
      --redis-addr 127.0.0.1:6379 --redis-db 0

退出码 0 表示全部断言通过；非 0 表示压测不达标或出现错误。
"""

import argparse
import json
import socket
import statistics
import sys
import threading
import time
from http.client import HTTPConnection, HTTPException
from urllib.parse import urlparse

# Windows 控制台默认 GBK，统一为 UTF-8 输出，避免 ✔/✗ 等字符触发编码异常。
for _stream in (sys.stdout, sys.stderr):
    try:
        _stream.reconfigure(encoding="utf-8", errors="replace")
    except Exception:
        pass

try:
    from concurrent.futures import ThreadPoolExecutor
except ImportError:  # pragma: no cover
    ThreadPoolExecutor = None


# ----------------------------- 极简 Redis RESP 客户端 -----------------------------

class TinyRedis:
    """只实现 SCAN / EXISTS / GET 所需的最小 RESP2 客户端，无第三方依赖。"""

    def __init__(self, addr: str, db: int = 0, timeout: float = 5.0):
        host, port = addr.split(":")
        self.host, self.port, self.db, self.timeout = host, int(port), db, timeout
        self._sock = None
        self._buf = b""
        self._lock = threading.Lock()

    def _connect(self):
        s = socket.create_connection((self.host, self.port), timeout=self.timeout)
        s.settimeout(self.timeout)
        self._sock = s
        self._buf = b""
        if self.db:
            self._command("SELECT", str(self.db))

    def _command(self, *args):
        if self._sock is None:
            self._connect()
        payload = b"*%d\r\n" % len(args)
        for a in args:
            b = str(a).encode("utf-8")
            payload += b"$%d\r\n%s\r\n" % (len(b), b)
        try:
            self._sock.sendall(payload)
            return self._read_reply()
        except (OSError, ConnectionError):
            self._close()
            raise

    def _fill(self, n: int = 4096):
        chunk = self._sock.recv(n)
        if not chunk:
            raise ConnectionError("redis connection closed")
        self._buf += chunk

    def _read_line(self):
        while b"\r\n" not in self._buf:
            self._fill()
        line, self._buf = self._buf.split(b"\r\n", 1)
        return line

    def _read_n(self, n):
        while len(self._buf) < n:
            self._fill(n - len(self._buf) if n - len(self._buf) < 4096 else 4096)
        data, self._buf = self._buf[:n], self._buf[n:]
        return data

    def _read_reply(self):
        line = self._read_line()
        if not line:
            return None
        prefix, rest = line[:1], line[1:]
        if prefix == b"+":
            return rest.decode("utf-8", "replace")
        if prefix == b"-":
            raise RuntimeError("redis error: %s" % rest.decode("utf-8", "replace"))
        if prefix == b":":
            return int(rest)
        if prefix == b"$":
            length = int(rest)
            if length == -1:
                return None
            data = self._read_n(length)
            self._read_line()  # trailing CRLF
            return data
        if prefix == b"*":
            count = int(rest)
            if count == -1:
                return None
            return [self._read_reply() for _ in range(count)]
        raise RuntimeError("unexpected redis reply prefix: %r" % prefix)

    def _close(self):
        try:
            if self._sock is not None:
                self._sock.close()
        except OSError:
            pass
        self._sock = None

    def scan_count(self, pattern: str) -> int:
        """使用 SCAN 迭代统计匹配键数量（不使用 KEYS，避免阻塞）。"""
        with self._lock:
            total = 0
            cursor = 0
            while True:
                reply = self._command("SCAN", cursor, "MATCH", pattern, "COUNT", 500)
                cursor = int(reply[0])
                keys = reply[1] or []
                total += len(keys)
                if cursor == 0:
                    break
            return total

    def exists(self, key: str) -> bool:
        with self._lock:
            return int(self._command("EXISTS", key)) > 0

    def flush_db(self):
        """清空当前逻辑库（仅用于专用压测 Redis/DB，开跑前获得干净计数）。"""
        with self._lock:
            return self._command("FLUSHDB")

    def close(self):
        with self._lock:
            self._close()


# ----------------------------- HTTP 压测客户端 -----------------------------

class HttpClient:
    """每个工作线程持有一个 keep-alive HTTP 连接。"""

    def __init__(self, base_url: str, timeout: float):
        u = urlparse(base_url)
        self.host = u.hostname
        self.port = u.port or (443 if u.scheme == "https" else 80)
        self.prefix = u.path.rstrip("/")
        self.timeout = timeout
        self._conn = None
        self._tls = u.scheme == "https"

    def connection(self) -> HTTPConnection:
        if self._conn is None:
            if self._tls:
                import ssl
                ctx = ssl.create_default_context()
                self._conn = HTTPConnection(self.host, self.port, timeout=self.timeout, context=ctx)
            else:
                self._conn = HTTPConnection(self.host, self.port, timeout=self.timeout)
        return self._conn

    def request(self, method: str, path: str, headers: dict, body: bytes = None):
        conn = self.connection()
        try:
            conn.request(method, self.prefix + path, body=body, headers=headers)
            resp = conn.getresponse()
            data = resp.read()
            return resp.status, data
        except (OSError, HTTPException):
            # 连接级错误：丢弃连接，下一次重建
            self._close_conn()
            raise RuntimeError("http transport error")

    def _close_conn(self):
        try:
            if self._conn is not None:
                self._conn.close()
        except OSError:
            pass
        self._conn = None


def percentile(sorted_values, p):
    if not sorted_values:
        return 0.0
    if len(sorted_values) == 1:
        return sorted_values[0]
    k = (len(sorted_values) - 1) * p
    lo = int(k)
    hi = min(lo + 1, len(sorted_values) - 1)
    frac = k - lo
    return sorted_values[lo] * (1 - frac) + sorted_values[hi] * frac


def main():
    ap = argparse.ArgumentParser(description="Auth refresh load test (stdlib only)")
    ap.add_argument("--base-url", default="http://127.0.0.1:8080/api/v1")
    ap.add_argument("--app-id", default="11111111-1111-4111-8111-111111111111")
    ap.add_argument("--username", default="loaduser")
    ap.add_argument("--password", default="Load@12345")
    ap.add_argument("--devices", type=int, default=200)
    ap.add_argument("--rounds", type=int, default=20)
    ap.add_argument("--login-concurrency", type=int, default=32,
                    help="登录建会话阶段的并发度（登录链路含密码校验，不计入刷新 SLA）")
    ap.add_argument("--device-prefix", default="load")
    ap.add_argument("--timeout", type=float, default=30.0)
    ap.add_argument("--redis-addr", default="127.0.0.1:6379")
    ap.add_argument("--redis-db", type=int, default=0)
    ap.add_argument("--flush-db", action="store_true",
                    help="压测前 FLUSHDB 所选 Redis 逻辑库（仅限专用测试实例）")
    ap.add_argument("--expect-p95-ms", type=float, default=150.0)
    ap.add_argument("--expect-p99-ms", type=float, default=300.0)
    ap.add_argument("--report", default="")
    args = ap.parse_args()

    print("=" * 72)
    print("Auth refresh load test")
    print("base_url=%s devices=%d rounds=%d total_refresh=%d"
          % (args.base_url, args.devices, args.rounds, args.devices * args.rounds))
    print("redis=%s db=%d" % (args.redis_addr, args.redis_db))
    print("=" * 72)

    # 可选：开跑前清空专用逻辑库，保证会话计数精确等于本次设备数。
    redis_client = None
    if args.flush_db:
        try:
            redis_client = TinyRedis(args.redis_addr, args.redis_db)
            redis_client.flush_db()
            print("flushed redis db=%d at %s" % (args.redis_db, args.redis_addr))
        except Exception as e:  # noqa
            print("[WARN] flush redis failed: %s" % e)

    login_status = {}
    refresh_status = {}
    latencies_ms = []
    errors = []
    lat_lock = threading.Lock()
    stat_lock = threading.Lock()

    def record_status(counter: dict, code: int):
        with stat_lock:
            counter[code] = counter.get(code, 0) + 1

    def device_headers(device_id: str, auth: str = None) -> dict:
        h = {
            "Content-Type": "application/json",
            "X-Device-ID": device_id,
            "X-Device-Type": "desktop",
            "User-Agent": "lauth-loadtest/1.0",
        }
        if auth:
            h["Authorization"] = auth
        return h

    # ---------- 阶段 1：登录建会话（不计入刷新延迟；并发度受控） ----------
    # 登录链路包含密码校验与（默认无插件时已短路的）验证编排，与本次验收的
    # “刷新接口 P95/P99”无关；用受控并发为每台设备建立独立会话与令牌链。
    def login_one(i: int):
        device_id = "%s-%04d" % (args.device_prefix, i)
        http = HttpClient(args.base_url, args.timeout)
        headers = device_headers(
            device_id, auth="Bearer lauth-loadtest-client")  # 占位头 => JSON 令牌模式
        login_body = json.dumps({"username": args.username, "password": args.password}).encode("utf-8")
        try:
            status, data = http.request(
                "POST", "/auth/login?app_id=%s" % args.app_id,
                headers=headers, body=login_body)
        except Exception as e:  # noqa
            with stat_lock:
                errors.append("device %s login transport: %s" % (device_id, e))
            record_status(login_status, 0)
            return None
        record_status(login_status, status)
        if status != 200:
            with stat_lock:
                errors.append("device %s login status=%s body=%s"
                              % (device_id, status, data[:300].decode("utf-8", "replace")))
            return None
        try:
            login_resp = json.loads(data.decode("utf-8"))
            return {"i": i, "device": device_id,
                    "access_token": login_resp["access_token"],
                    "refresh_token": login_resp["refresh_token"]}
        except Exception as e:  # noqa
            with stat_lock:
                errors.append("device %s bad login json: %s body=%s"
                              % (device_id, e, data[:300].decode("utf-8", "replace")))
            return None

    t_login_start = time.perf_counter()
    with ThreadPoolExecutor(max_workers=args.login_concurrency) as pool:
        sessions = [r for r in pool.map(login_one, range(args.devices)) if r is not None]
    login_wall = time.perf_counter() - t_login_start
    print("setup: %d/%d devices logged in via %d login workers in %.2fs"
          % (len(sessions), args.devices, args.login_concurrency, login_wall))

    if len(sessions) != args.devices:
        print("\n[ABORT] only %d/%d devices logged in; skipping refresh load."
              % (len(sessions), args.devices))
        report = {"passed": False, "failures": ["login setup incomplete: %d/%d"
                                                % (len(sessions), args.devices)],
                  "errors": errors[:50]}
        if args.report:
            with open(args.report, "w", encoding="utf-8") as f:
                json.dump(report, f, ensure_ascii=False, indent=2)
        sys.exit(2)

    # ---------- 阶段 2：200 设备并发、每设备串行刷新 R 次（被测负载） ----------
    # Barrier 让所有刷新线程在第一轮同时发起，形成严格的 N 并发起点。
    start_barrier = threading.Barrier(args.devices)

    def refresh_worker(sess: dict):
        device_id = sess["device"]
        refresh_token = sess["refresh_token"]
        http = HttpClient(args.base_url, args.timeout)
        start_barrier.wait()
        for r in range(args.rounds):
            headers = device_headers(device_id, auth="Bearer " + refresh_token)
            headers.pop("Content-Type", None)
            t0 = time.perf_counter()
            try:
                status, data = http.request("POST", "/auth/refresh", headers=headers)
            except Exception as e:  # noqa
                dt = (time.perf_counter() - t0) * 1000.0
                with lat_lock:
                    latencies_ms.append(dt)
                record_status(refresh_status, 0)
                with stat_lock:
                    errors.append("device %s round %d transport: %s" % (device_id, r, e))
                return
            dt = (time.perf_counter() - t0) * 1000.0
            with lat_lock:
                latencies_ms.append(dt)
            record_status(refresh_status, status)

            if status != 200:
                with stat_lock:
                    errors.append("device %s round %d status=%s body=%s"
                                  % (device_id, r, status, data[:300].decode("utf-8", "replace")))
                return
            try:
                resp = json.loads(data.decode("utf-8"))
                refresh_token = resp["refresh_token"]
            except Exception as e:  # noqa
                with stat_lock:
                    errors.append("device %s round %d bad refresh json: %s"
                                  % (device_id, r, e))
                return

    t_start = time.perf_counter()
    with ThreadPoolExecutor(max_workers=args.devices) as pool:
        list(pool.map(refresh_worker, sessions))
    wall = time.perf_counter() - t_start

    # ----------------------------- 统计输出 -----------------------------
    lat_sorted = sorted(latencies_ms)
    p50 = percentile(lat_sorted, 0.50)
    p95 = percentile(lat_sorted, 0.95)
    p99 = percentile(lat_sorted, 0.99)
    p999 = percentile(lat_sorted, 0.999) if lat_sorted else 0.0
    mx = lat_sorted[-1] if lat_sorted else 0.0
    avg = statistics.fmean(latencies_ms) if latencies_ms else 0.0

    print("\n----- login status codes -----")
    for code in sorted(login_status):
        print("  %s: %d" % (code, login_status[code]))
    print("----- refresh status codes -----")
    for code in sorted(refresh_status):
        print("  %s: %d" % (code, refresh_status[code]))

    print("\n----- refresh latency (ms) -----")
    print("  samples=%d  wall=%.2fs  throughput=%.1f req/s"
          % (len(latencies_ms), wall, len(latencies_ms) / wall if wall > 0 else 0))
    print("  avg=%.2f  p50=%.2f  p95=%.2f  p99=%.2f  p999=%.2f  max=%.2f"
          % (avg, p50, p95, p99, p999, mx))

    failures = []
    has_5xx = any(code >= 500 for code in refresh_status) or login_status.get(0, 0) > 0 or refresh_status.get(0, 0) > 0
    if has_5xx:
        failures.append("observed 5xx/transport failures")
    if refresh_status.get(200, 0) != args.devices * args.rounds:
        failures.append("successful refreshes %d != expected %d"
                        % (refresh_status.get(200, 0), args.devices * args.rounds))
    if p95 > args.expect_p95_ms:
        failures.append("P95 %.2fms > threshold %.1fms" % (p95, args.expect_p95_ms))
    if p99 > args.expect_p99_ms:
        failures.append("P99 %.2fms > threshold %.1fms" % (p99, args.expect_p99_ms))

    # ----------------------------- Redis 会话计数 -----------------------------
    session_count = None
    redis_error = None
    try:
        if redis_client is None:
            redis_client = TinyRedis(args.redis_addr, args.redis_db)
        session_count = redis_client.scan_count("lauth:sess:*")
        redis_client.close()
        print("\n----- session residue check (Redis db=%d) -----" % args.redis_db)
        print("  active lauth:sess:* keys = %d (devices=%d)" % (session_count, args.devices))
        if session_count != args.devices:
            failures.append("active sessions %d != device count %d (residue/missing)"
                            % (session_count, args.devices))
    except Exception as e:  # noqa
        redis_error = str(e)
        print("\n[WARN] cannot count sessions via Redis %s: %s" % (args.redis_addr, e))
        failures.append("redis session count unavailable: %s" % e)

    if errors:
        print("\n----- first %d error(s) -----" % min(10, len(errors)))
        for e in errors[:10]:
            print("  -", e)
        failures.append("worker errors: %d" % len(errors))

    report = {
        "base_url": args.base_url, "devices": args.devices, "rounds": args.rounds,
        "wall_seconds": round(wall, 3),
        "refresh_status": {str(k): v for k, v in refresh_status.items()},
        "login_status": {str(k): v for k, v in login_status.items()},
        "latency_ms": {"avg": round(avg, 3), "p50": round(p50, 3), "p95": round(p95, 3),
                       "p99": round(p99, 3), "p999": round(p999, 3), "max": round(mx, 3)},
        "session_count": session_count, "redis_error": redis_error,
        "errors": errors[:50], "passed": not failures, "failures": failures,
    }
    if args.report:
        with open(args.report, "w", encoding="utf-8") as f:
            json.dump(report, f, ensure_ascii=False, indent=2)
        print("\nreport written: %s" % args.report)

    print("\n" + "=" * 72)
    if failures:
        print("LOAD TEST FAILED:")
        for f in failures:
            print("  ✗", f)
        print("=" * 72)
        sys.exit(1)
    print("LOAD TEST PASSED ✔  (P95<=%.0fms, P99<=%.0fms, no 5xx, sessions==devices)"
          % (args.expect_p95_ms, args.expect_p99_ms))
    print("=" * 72)
    sys.exit(0)


if __name__ == "__main__":
    main()
