#!/usr/bin/env python3
"""Cross-instance consistency test: two proxy processes sharing one MongoDB.

Verifies that a state change applied through instance A is immediately honored
by instance B (the session-epoch fence and the atomic token consumption are
database-level, not in-process):
  - token refresh via A or B is single-use across both
  - disable/delete via A's backend invalidates tokens used against B
"""
import os
import subprocess
import sys
import time
import threading
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime

import bcrypt
import pymongo
import requests

ROOT = "D:/userfeedback/workspace/12-11/79057/A/attempt-1/repo"
DIST = ROOT + "/dist"
EXE = DIST + "/jwt-auth-proxy.exe"
DB = os.environ.get("E2E_MULTI_DB", "jwt_auth_proxy_multi")
MONGO = os.environ.get("E2E_MONGO_URI", "mongodb://127.0.0.1:27017")

FAILS = []


def check(cond, msg):
    print(("  PASS: " if cond else "  FAIL: ") + msg)
    if not cond:
        FAILS.append(msg)


def make_env(pub_port, bk_port, certdir):
    e = dict(os.environ)
    e.update({
        "JWT_SIGNING_KEY": "AmxWhqyWDpp78ZdetaqYF5qA6vVfwjAzquvFFPpHGJZAyC4y44DBVUtTrfnQe9XZkmmDJ6LmkyQttjMXMED8RA78pW6TYuck7f3SjGaDm4rchr6AKvsdzCC8Tke4wqjv",
        "BACKEND_CERT_DIR": certdir + "/",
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
        "PUBLIC_LISTEN_ADDR": f"127.0.0.1:{pub_port}",
        "BACKEND_LISTEN_ADDR": f"127.0.0.1:{bk_port}",
        "MONGO_DB_URL": MONGO,
        "MONGO_DB_NAME": DB,
        "SMTP_SERVER": "127.0.0.1:18026",
    })
    return e


def wait_up(url, timeout=25):
    t0 = time.time()
    while time.time() - t0 < timeout:
        try:
            requests.get(url + "/auth/ping", timeout=1)
            return True
        except Exception:
            time.sleep(0.2)
    return False


def create_user(email):
    db = pymongo.MongoClient(MONGO)[DB]
    db.users.delete_many({"email": email})
    db.users.insert_one({
        "email": email,
        "password": bcrypt.hashpw(b"12345678", bcrypt.gensalt()).decode(),
        "confirmed": True, "enabled": True, "otpEnabled": False, "otpSecret": "",
        "createDate": datetime.utcnow(),
    })
    return str(db.users.find_one({"email": email})["_id"])


def login(url, email):
    return requests.post(url + "/auth/login",
                         json={"email": email, "password": "12345678"}, timeout=10).json()


def refresh(url, access, rt):
    return requests.post(url + "/auth/refresh", json={"refreshToken": rt},
                         headers={"Authorization": "Bearer " + access}, timeout=15)


def main():
    db = pymongo.MongoClient(MONGO)[DB]
    db.users.delete_many({})
    db.refresh_tokens.delete_many({})
    db.pending_actions.delete_many({})

    a_certs, b_certs = DIST + "/certs_a", DIST + "/certs_b"
    for c in (a_certs, b_certs):
        os.makedirs(c, exist_ok=True)
    logs = [open(DIST + "/multi_a.log", "w"), open(DIST + "/multi_b.log", "w")]
    a = subprocess.Popen([EXE], cwd=DIST, env=make_env(18280, 18643, a_certs),
                         stdout=logs[0], stderr=subprocess.STDOUT)
    b = subprocess.Popen([EXE], cwd=DIST, env=make_env(18281, 18644, b_certs),
                         stdout=logs[1], stderr=subprocess.STDOUT)
    A, B = "http://127.0.0.1:18280", "http://127.0.0.1:18281"
    try:
        check(wait_up(A) and wait_up(B), "both instances are up")

        print("== single-use across two instances ==")
        email = "multi_race@example.com"
        create_user(email)
        lr = login(A, email)
        access, rt = lr["accessToken"], lr["refreshToken"]
        urls = [A, B]
        with ThreadPoolExecutor(max_workers=20) as ex:
            results = list(ex.map(lambda i: refresh(urls[i % 2], access, rt), range(20)))
        ok = [r for r in results if r.status_code == 200]
        check(len(ok) == 1, f"exactly one success across both instances ({len(ok)})")
        check(all(r.status_code in (400, 401) for r in results if r.status_code != 200),
              "losers are 4xx")

        print("== disable on A prevents refresh on B ==")
        email = "multi_disable@example.com"
        uid = create_user(email)
        lr = login(A, email)
        access, rt = lr["accessToken"], lr["refreshToken"]
        r = requests.put(f"https://127.0.0.1:18643/users/{uid}/disable",
                         verify=a_certs + "/ca.crt",
                         cert=(a_certs + "/client.crt", a_certs + "/client.key"), timeout=10)
        check(r.status_code == 204, "disable via A 204")
        check(refresh(B, access, rt).status_code != 200, "refresh via B rejected after disable on A")

        print("== delete on A prevents refresh on B ==")
        email = "multi_delete@example.com"
        uid = create_user(email)
        lr = login(B, email)
        access, rt = lr["accessToken"], lr["refreshToken"]
        r = requests.delete(f"https://127.0.0.1:18643/users/{uid}",
                            verify=a_certs + "/ca.crt",
                            cert=(a_certs + "/client.crt", a_certs + "/client.key"), timeout=10)
        check(r.status_code == 204, "delete via A 204")
        check(refresh(B, access, rt).status_code != 200, "refresh via B rejected after delete on A")
    finally:
        for p in (a, b):
            if p.poll() is None:
                p.kill()
        for f in logs:
            f.close()

    print()
    if FAILS:
        print(f"RESULT: {len(FAILS)} FAILURES")
        for f in FAILS:
            print(" -", f)
        sys.exit(1)
    print("RESULT: cross-instance checks passed")


if __name__ == "__main__":
    main()
