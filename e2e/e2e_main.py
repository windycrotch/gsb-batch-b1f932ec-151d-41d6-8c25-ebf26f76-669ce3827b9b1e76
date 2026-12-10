#!/usr/bin/env python3
"""Full acceptance test against a live jwt-auth-proxy + real MongoDB.

Usage: python -I e2e_main.py
"""
import json
import os
import random
import string
import subprocess
import sys
import threading
import time
import statistics
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta

import requests
from pymongo import MongoClient
import bcrypt
import certifi

BASE = "http://127.0.0.1:18080"
API = BASE + "/auth"
BACKEND = "https://127.0.0.1:18443"
CERTS = r"D:/userfeedback/workspace/12-11/79057/A/attempt-1/repo/dist/certs"
MONGO_URI = os.environ.get("E2E_MONGO_URI", "mongodb://127.0.0.1:27017")
DB_NAME = os.environ.get("E2E_DB", "jwt_auth_proxy_e2e")

FAILS = []


def check(cond, msg):
    if cond:
        print("  PASS:", msg)
    else:
        print("  FAIL:", msg)
        FAILS.append(msg)


def rand_email(tag):
    suffix = "".join(random.choices(string.ascii_lowercase + string.digits, k=12))
    return f"{tag}_{suffix}@example.com"


def mongo():
    return MongoClient(MONGO_URI)[DB_NAME]


def create_user(email, password="12345678", confirmed=True, enabled=True):
    pw = bcrypt.hashpw(password.encode(), bcrypt.gensalt()).decode()
    mongo().users.insert_one({
        "email": email, "password": pw, "confirmed": confirmed, "enabled": enabled,
        "otpEnabled": False, "otpSecret": "", "createDate": datetime.utcnow(),
    })


def login(email, password="12345678"):
    return requests.post(API + "/login", json={"email": email, "password": password}, timeout=10)


def refresh(access, rt):
    return requests.post(API + "/refresh", json={"refreshToken": rt},
                         headers={"Authorization": "Bearer " + access}, timeout=20)


def logout(access, rt):
    return requests.post(API + "/logout", json={"refreshToken": rt},
                         headers={"Authorization": "Bearer " + access}, timeout=10)


def backend(method, path):
    return requests.request(method, BACKEND + path, verify=CERTS + "/ca.crt",
                            cert=(CERTS + "/client.crt", CERTS + "/client.key"), timeout=10)


def lookup_user(email):
    return mongo().users.find_one({"email": email})


def main():
    if "reset" in sys.argv:
        mongo().users.delete_many({})
        mongo().refresh_tokens.delete_many({})
        mongo().pending_actions.delete_many({})
        print("db reset")
        return

    print("== 0. readiness ==")
    r = requests.get(API + "/ping", timeout=5)
    check(r.status_code in (204, 401), f"server responding (ping={r.status_code})")

    print("== 1. concurrent single-use refresh (one user, one token, 20 racers) ==")
    email = rand_email("race")
    create_user(email)
    lr = login(email).json()
    access, rt = lr["accessToken"], lr["refreshToken"]
    with ThreadPoolExecutor(max_workers=20) as ex:
        results = list(ex.map(lambda _: refresh(access, rt), range(20)))
    ok = [x for x in results if x.status_code == 200]
    bad = [x for x in results if x.status_code != 200]
    check(len(ok) == 1, f"exactly 1/20 concurrent refresh succeeds (got {len(ok)})")
    check(all(x.status_code in (400, 401) for x in bad),
          f"losers all 4xx: {sorted({x.status_code for x in bad})}")
    check(all(x.status_code != 500 for x in results), "no 5xx on refresh")
    new_rt = ok[0].json()["refreshToken"]
    check(new_rt != rt, "rotated token differs")
    check(refresh(access, rt).status_code != 200, "old token rejected after rotation")
    check(refresh(access, new_rt).status_code == 200, "new token accepted")
    new_rt2 = refresh(access, new_rt)
    check(new_rt2.status_code != 200, "new token is itself single-use")

    print("== 2. per-user 20 tokens, 200 concurrent refresh requests (perf) ==")
    email = rand_email("perf")
    create_user(email)
    tokens = []
    # Create 20 refresh tokens for this user by logging in 20 times.
    last_login = None
    for _ in range(20):
        last_login = login(email).json()
        tokens.append(last_login["refreshToken"])
    access = last_login["accessToken"]

    latencies = []
    statuses = []
    lock = threading.Lock()

    def do_one(tok):
        t0 = time.perf_counter()
        resp = refresh(access, tok)
        dt = (time.perf_counter() - t0) * 1000
        with lock:
            latencies.append(dt)
            statuses.append(resp.status_code)

    work = [tokens[i % 20] for i in range(200)]
    t0 = time.perf_counter()
    with ThreadPoolExecutor(max_workers=200) as ex:
        list(ex.map(do_one, work))
    total = time.perf_counter() - t0
    latencies.sort()
    p95 = latencies[int(len(latencies) * 0.95) - 1]
    p99 = latencies[int(len(latencies) * 0.99) - 1]
    ok_n = statuses.count(200)
    five_xx = [s for s in statuses if 500 <= s < 600]
    print(f"    requests={len(statuses)} ok={ok_n} elapsed={total:.2f}s "
          f"p95={p95:.0f}ms p99={p99:.0f}ms max={max(latencies):.0f}ms")
    check(p95 <= 250, f"P95 {p95:.0f}ms <= 250ms")
    check(p99 <= 500, f"P99 {p99:.0f}ms <= 500ms")
    check(len(five_xx) == 0, f"no 5xx ({len(five_xx)} found)")

    print("== 3. logout invalidates ALL of the user's tokens ==")
    email = rand_email("logout")
    create_user(email)
    a = login(email).json()
    b = login(email).json()
    check(logout(a["accessToken"], a["refreshToken"]).status_code == 204, "logout 204")
    check(refresh(a["accessToken"], a["refreshToken"]).status_code != 200, "logged-out token rejected")
    check(refresh(b["accessToken"], b["refreshToken"]).status_code != 200, "second session token rejected")

    print("== 4. backend disable invalidates all tokens ==")
    email = rand_email("disable")
    create_user(email)
    a = login(email).json()
    uid = str(lookup_user(email)["_id"])
    check(backend("PUT", f"/users/{uid}/disable").status_code == 204, "disable 204")
    check(refresh(a["accessToken"], a["refreshToken"]).status_code != 200, "refresh after disable rejected")
    check(login(email).status_code == 401, "login after disable unauthorized")

    print("== 5. delete invalidates tokens + pending links ==")
    email = rand_email("del")
    create_user(email)
    a = login(email).json()
    uid = str(lookup_user(email)["_id"])
    # create pending actions of all three kinds through mongo (as the app would)
    mongo().pending_actions.insert_many([
        {"userId": mongo().users.find_one({"email": email})["_id"],
         "token": "tok-signup-" + email, "actionType": 1, "payload": "",
         "createDate": datetime.utcnow(), "expiryDate": datetime.utcnow() + timedelta(hours=1)},
        {"userId": mongo().users.find_one({"email": email})["_id"],
         "token": "tok-email-" + email, "actionType": 2, "payload": "new@example.com",
         "createDate": datetime.utcnow(), "expiryDate": datetime.utcnow() + timedelta(hours=1)},
        {"userId": mongo().users.find_one({"email": email})["_id"],
         "token": "tok-reset-" + email, "actionType": 3, "payload": "",
         "createDate": datetime.utcnow(), "expiryDate": datetime.utcnow() + timedelta(hours=1)},
    ])
    check(backend("DELETE", f"/users/{uid}").status_code == 204, "backend delete 204")
    check(refresh(a["accessToken"], a["refreshToken"]).status_code != 200, "refresh after delete rejected")
    for tok in ["tok-signup-" + email, "tok-email-" + email, "tok-reset-" + email]:
        r = requests.post(API + "/confirm/" + tok, timeout=5)
        check(r.status_code == 404, f"old confirm link {tok.split('-')[1]} -> 404 (got {r.status_code})")
    check(mongo().users.find_one({"email": email}) is None, "user gone")

    print("== 6. refresh racing with disable never yields usable token ==")
    race_fail = 0
    for attempt in range(10):
        email = rand_email("mixed")
        create_user(email)
        a = login(email).json()
        uid = str(lookup_user(email)["_id"])
        barrier = threading.Barrier(2)
        outcome = {}

        def do_refresh():
            barrier.wait()
            r = refresh(a["accessToken"], a["refreshToken"])
            outcome["refresh"] = r

        def do_disable():
            barrier.wait()
            outcome["disable"] = backend("PUT", f"/users/{uid}/disable")

        t1 = threading.Thread(target=do_refresh)
        t2 = threading.Thread(target=do_disable)
        t1.start(); t2.start(); t1.join(); t2.join()
        # After both complete, the user is disabled. Any token handed out must
        # no longer be usable.
        r = outcome["refresh"]
        if r.status_code == 200:
            new_rt = r.json()["refreshToken"]
            if refresh(a["accessToken"], new_rt).status_code == 200:
                race_fail += 1
        # also the original token must be dead
        if refresh(a["accessToken"], a["refreshToken"]).status_code == 200:
            race_fail += 1
    check(race_fail == 0, f"no usable token survives refresh/disable race ({race_fail} violations)")

    print()
    if FAILS:
        print(f"RESULT: {len(FAILS)} FAILURES")
        for f in FAILS:
            print(" -", f)
        sys.exit(1)
    print("RESULT: ALL CHECKS PASSED")


if __name__ == "__main__":
    main()
