#!/usr/bin/env python3
"""Graceful shutdown / drain test for the real server process.

Starts the proxy (with MongoDB reachable), keeps one request in flight (a signup
blocked on a black-hole SMTP listener), delivers a console control event
(CTRL_BREAK on Windows, SIGINT/SIGTERM elsewhere), then verifies:
  - process exits within 15s
  - the in-flight request completes rather than being aborted
  - new connections are refused after exit
"""
import ctypes
import os
import signal
import socket
import subprocess
import sys
import threading
import time

import requests

ROOT = "D:/userfeedback/workspace/12-11/79057/A/attempt-1/repo"
DIST = ROOT + "/dist"
EXE = DIST + "/jwt-auth-proxy.exe"
PUB = "http://127.0.0.1:18180"
CERTS = DIST + "/certs_drain"
DB = os.environ.get("E2E_DRAIN_DB", "jwt_auth_proxy_drain")

env = dict(os.environ)
env.update({
    "JWT_SIGNING_KEY": "AmxWhqyWDpp78ZdetaqYF5qA6vVfwjAzquvFFPpHGJZAyC4y44DBVUtTrfnQe9XZkmmDJ6LmkyQttjMXMED8RA78pW6TYuck7f3SjGaDm4rchr6AKvsdzCC8Tke4wqjv",
    "BACKEND_CERT_DIR": CERTS + "/",
    "TEMPLATE_SIGNUP": DIST + "/res/signup.tpl",
    "TEMPLATE_CHANGE_EMAIL": DIST + "/res/changeemail.tpl",
    "TEMPLATE_RESET_PASSWORD": DIST + "/res/resetpassword.tpl",
    "TEMPLATE_NEW_PASSWORD": DIST + "/res/newpassword.tpl",
    "PROXY_TARGET": "http://127.0.0.1:18190",
    "CORS_ENABLE": "1",
    "BACKEND_GENERATE_CERT": "1",
    "BACKEND_CERT_HOSTNAMES": "localhost",
    "BACKEND_CERT_IPS": "127.0.0.1",
    "TOTP_ENABLE": "0",
    "PUBLIC_LISTEN_ADDR": "127.0.0.1:18180",
    "BACKEND_LISTEN_ADDR": "127.0.0.1:18543",
    "MONGO_DB_URL": os.environ.get("E2E_MONGO_URI", "mongodb://127.0.0.1:27017"),
    "MONGO_DB_NAME": DB,
    # Proxy target is a local server that answers slowly (3s), so an
    # authenticated proxied request stays in flight long enough for the
    # termination signal to arrive while it is still being handled.
    "SMTP_SERVER": "127.0.0.1:18026",
})

FAILS = []


def check(cond, msg):
    print(("  PASS: " if cond else "  FAIL: ") + msg)
    if not cond:
        FAILS.append(msg)


def wait_up(timeout=25):
    t0 = time.time()
    while time.time() - t0 < timeout:
        try:
            requests.get(PUB + "/auth/ping", timeout=1)
            return True
        except Exception:
            time.sleep(0.2)
    return False


def send_termination(proc):
    """Deliver a graceful termination request to the child."""
    if os.name == "nt":
        k = ctypes.windll.kernel32
        k.FreeConsole()
        if not k.AttachConsole(proc.pid):
            return False
        try:
            # CTRL_BREAK (1) to the child's process group; the Go runtime turns
            # this into os.Interrupt.
            ok = k.GenerateConsoleCtrlEvent(1, proc.pid)
        finally:
            time.sleep(0.1)
            k.FreeConsole()
        return bool(ok)
    proc.send_signal(signal.SIGTERM)
    return True


def main():
    os.makedirs(CERTS, exist_ok=True)
    logf = open(DIST + "/drain.log", "w")
    flags = 0
    if os.name == "nt":
        CREATE_NEW_CONSOLE = 0x00000010
        CREATE_NEW_PROCESS_GROUP = 0x00000200
        flags = CREATE_NEW_CONSOLE | CREATE_NEW_PROCESS_GROUP
    proc = subprocess.Popen([EXE], cwd=DIST, env=env, stdout=logf, stderr=subprocess.STDOUT,
                            creationflags=flags)
    try:
        check(wait_up(), "server is up")

        # Slow upstream for the proxy: accepts, waits 3s, answers 200.
        upstream = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        upstream.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        upstream.bind(("127.0.0.1", 18190))
        upstream.listen(8)

        def upstream_forever():
            while True:
                try:
                    c, _ = upstream.accept()
                except OSError:
                    return

                def handle(conn):
                    time.sleep(3.0)
                    try:
                        conn.recv(65535)
                        conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nOK")
                    except Exception:
                        pass
                    finally:
                        try:
                            conn.close()
                        except Exception:
                            pass

                threading.Thread(target=handle, args=(c,), daemon=True).start()

        threading.Thread(target=upstream_forever, daemon=True).start()

        # Create a confirmed user and log in to get a valid access token.
        import bcrypt
        import pymongo
        from datetime import datetime
        db = pymongo.MongoClient(os.environ.get("E2E_MONGO_URI", "mongodb://127.0.0.1:27017"))[DB]
        db.users.delete_many({})
        db.users.insert_one({
            "email": "drain@example.com",
            "password": bcrypt.hashpw(b"12345678", bcrypt.gensalt()).decode(),
            "confirmed": True, "enabled": True, "otpEnabled": False,
            "otpSecret": "", "createDate": datetime.utcnow(),
        })
        lr = requests.post(PUB + "/auth/login",
                           json={"email": "drain@example.com", "password": "12345678"},
                           timeout=10).json()
        token = lr["accessToken"]

        result = {}

        def slow_request():
            try:
                r = requests.get(PUB + "/some/slow/route", timeout=40,
                                 headers={"Authorization": "Bearer " + token})
                result["status"] = r.status_code
            except Exception as e:
                result["error"] = repr(e)

        th = threading.Thread(target=slow_request)
        th.start()
        time.sleep(1.0)  # request is now blocked on the slow upstream

        t0 = time.time()
        check(send_termination(proc), "delivered termination signal")
        exited_in = None
        while time.time() - t0 < 25:
            if proc.poll() is not None:
                exited_in = time.time() - t0
                break
            time.sleep(0.05)
        check(exited_in is not None and exited_in <= 15,
              f"process exited within 15s (took {exited_in})")
        th.join(timeout=15)
        check(result.get("status") == 200,
              f"in-flight request was drained and completed ({result})")
        refused = False
        try:
            requests.get(PUB + "/auth/ping", timeout=1)
        except Exception:
            refused = True
        check(refused, "no new requests accepted after exit")
        upstream.close()
    finally:
        if proc.poll() is None:
            proc.kill()
        logf.close()

    print()
    if FAILS:
        print(f"RESULT: {len(FAILS)} FAILURES")
        sys.exit(1)
    print("RESULT: shutdown checks passed")


if __name__ == "__main__":
    main()
