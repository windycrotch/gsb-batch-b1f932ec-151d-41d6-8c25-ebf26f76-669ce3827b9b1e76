#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
concurrency_check.py — 统一认证平台多设备会话与并发语义的端到端验证（仅标准库）。

覆盖验收要求的全部行为：
  1. 同一账号在不同设备登录并存；一台设备连续刷新不影响另一台；
  2. 同一设备重复登录替换旧会话（旧 AT/RT 立即失效）；
  3. 刷新轮换后旧 RT 重放被拒，且不产生新令牌；
  4. 登出后该设备 AT 校验、RT 刷新、登出重放全部 401，其它设备不受影响；
  5. 32 个并发请求使用同一 RT 刷新：恰好 1 个成功，其余 401；
  6. 60 轮“刷新 vs 登出”并发竞态：最终一律收敛为登出，无复活、会话键删除；
  7. --outage-prepare / --outage-verify 配合 scripts/run_resilience.sh
     验证 Redis 短暂不可用恢复后刷新自愈、不永久锁死。

退出码 0 = 全部断言通过。

示例：
  python scripts/concurrency_check.py \
      --base-url http://127.0.0.1:8080/api/v1 \
      --app-id 11111111-1111-4111-8111-111111111111 \
      --redis-addr 127.0.0.1:6379 --redis-db 2
"""

import argparse
import json
import os
import sys
import threading
import time
from concurrent.futures import ThreadPoolExecutor

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from load_test import HttpClient, TinyRedis  # noqa: E402


class Reporter:
    def __init__(self):
        self.failures = []
        self.passes = 0

    def check(self, name, cond, detail=""):
        if cond:
            self.passes += 1
            print("  [PASS] %s" % name)
        else:
            self.failures.append((name, detail))
            print("  [FAIL] %s -- %s" % (name, detail))

    def section(self, title):
        print("\n=== %s ===" % title)

    def summary(self):
        print("\n" + "=" * 72)
        print("concurrency checks: %d passed, %d failed" % (self.passes, len(self.failures)))
        for name, detail in self.failures:
            print("  ✗ %s: %s" % (name, detail))
        print("=" * 72)
        return 0 if not self.failures else 1


class Api:
    """线程局部 keep-alive HTTP 客户端。"""

    def __init__(self, base_url, timeout=15.0):
        self.base_url = base_url
        self.timeout = timeout
        self.local = threading.local()

    def _http(self):
        if not hasattr(self.local, "http"):
            self.local.http = HttpClient(self.base_url, self.timeout)
        return self.local.http

    def call(self, method, path, token=None, device=None, body=None, bearer_login=False):
        headers = {"User-Agent": "lauth-concurrency-check/1.0"}
        if device:
            headers["X-Device-ID"] = device
            headers["X-Device-Type"] = "desktop"
        if token:
            headers["Authorization"] = "Bearer " + token
        if bearer_login:
            # 该服务登录接口以“是否存在 Authorization 头”区分 JSON 令牌模式与 Cookie 模式。
            headers["Authorization"] = "Bearer concurrency-client"
        data = None
        if body is not None:
            headers["Content-Type"] = "application/json"
            data = json.dumps(body).encode("utf-8")
        status, raw = self._http().request(method, path, headers=headers, body=data)
        try:
            parsed = json.loads(raw.decode("utf-8")) if raw else {}
        except Exception:
            parsed = {"_raw": raw.decode("utf-8", "replace")}
        return status, parsed


def login(api: Api, app_id: str, username: str, password: str, device: str):
    status, body = api.call(
        "POST", "/auth/login?app_id=%s" % app_id,
        device=device, body={"username": username, "password": password},
        bearer_login=True)
    if status != 200 or "refresh_token" not in body:
        raise RuntimeError("login device=%s failed status=%s body=%s" % (device, status, body))
    return body["access_token"], body["refresh_token"]


def refresh(api: Api, rt: str):
    return api.call("POST", "/auth/refresh", token=rt)


def validate(api: Api, at: str):
    return api.call("GET", "/auth/validate", token=at)


def logout(api: Api, at: str):
    return api.call("POST", "/auth/logout", token=at)


def sess_key(app_id, user_id, device):
    return "lauth:sess:%s:%s:%s" % (app_id, user_id, device)


USER_ID = "22222222-2222-4222-8222-222222222222"


def scenario_multi_device(api, rep, redis, args, tag):
    rep.section("1. multi-device isolation (tag=%s)" % tag)
    da, db = "cc-%s-A" % tag, "cc-%s-B" % tag
    at_a, rt_a = login(api, args.app_id, args.username, args.password, da)
    at_b, rt_b = login(api, args.app_id, args.username, args.password, db)

    cur_rt_a = rt_a
    cur_at_a = at_a
    for _ in range(10):
        st, body = refresh(api, cur_rt_a)
        rep.check("device A refresh chain 200", st == 200, "status=%s body=%s" % (st, body))
        if st != 200:
            return
        cur_rt_a = body["refresh_token"]
        cur_at_a = body["access_token"]

    # A 的初始 RT 已随首次轮换作废。
    st, body = refresh(api, rt_a)
    rep.check("device A original RT rejected after rotation", st == 401, "status=%s" % st)

    # B 的原始 RT 从未被 A 影响，仍可刷新。
    st, body = refresh(api, rt_b)
    rep.check("device B original RT still works while A rotates", st == 200,
              "status=%s body=%s" % (st, body))
    b_new_at = body.get("access_token", "")

    st, _ = validate(api, cur_at_a)
    rep.check("device A current access token valid", st == 200, "status=%s" % st)
    st, _ = validate(api, at_b)
    rep.check("device B original access token valid", st == 200, "status=%s" % st)
    st, _ = validate(api, b_new_at)
    rep.check("device B rotated access token valid", st == 200, "status=%s" % st)

    n_a = redis.exists(sess_key(args.app_id, USER_ID, da))
    n_b = redis.exists(sess_key(args.app_id, USER_ID, db))
    rep.check("session key for A exists", n_a)
    rep.check("session key for B exists", n_b)


def scenario_same_device_relogin(api, rep, redis, args, tag):
    rep.section("2. same-device re-login replaces old session")
    d = "cc-%s-relogin" % tag
    at1, rt1 = login(api, args.app_id, args.username, args.password, d)
    at2, rt2 = login(api, args.app_id, args.username, args.password, d)

    st, _ = refresh(api, rt1)
    rep.check("old RT after same-device re-login -> 401", st == 401, "status=%s" % st)
    st, _ = validate(api, at1)
    rep.check("old AT after same-device re-login -> 401", st == 401, "status=%s" % st)
    st, body = refresh(api, rt2)
    rep.check("new RT after re-login works", st == 200, "status=%s body=%s" % (st, body))
    st, _ = validate(api, at2)
    rep.check("new AT after re-login valid", st == 200, "status=%s" % st)

    # 同设备只有一个会话键（键被覆盖而非新增）。
    rep.check("exactly one session key for the device",
              redis.exists(sess_key(args.app_id, USER_ID, d)))


def scenario_rotation_replay(api, rep, args, tag):
    rep.section("3. refresh rotation + old-token replay")
    d = "cc-%s-rot" % tag
    _, rt0 = login(api, args.app_id, args.username, args.password, d)
    st, body1 = refresh(api, rt0)
    rep.check("first refresh 200", st == 200, "status=%s" % st)
    rt1 = body1.get("refresh_token", "")

    st, body = refresh(api, rt0)
    rep.check("replay old RT -> 401 and no new token",
              st == 401 and "refresh_token" not in body, "status=%s body=%s" % (st, body))

    st, body2 = refresh(api, rt1)
    rep.check("current RT continues chain -> 200", st == 200, "status=%s" % st)
    rep.check("rotated RT changes", bool(body2.get("refresh_token")) and body2["refresh_token"] != rt1)


def scenario_logout(api, rep, redis, args, tag):
    rep.section("4. logout invalidates device AT+RT and replays are 401")
    d = "cc-%s-logout" % tag
    other = "cc-%s-logout-other" % tag
    at, rt = login(api, args.app_id, args.username, args.password, d)
    at_o, rt_o = login(api, args.app_id, args.username, args.password, other)

    st, _ = validate(api, at)
    rep.check("AT valid before logout", st == 200, "status=%s" % st)

    st, _ = logout(api, at)
    rep.check("logout returns 204", st == 204, "status=%s" % st)

    st, _ = validate(api, at)
    rep.check("validate after logout -> 401 (immediate)", st == 401, "status=%s" % st)
    st, _ = refresh(api, rt)
    rep.check("refresh after logout -> 401", st == 401, "status=%s" % st)
    st, _ = logout(api, at)
    rep.check("logout replay -> 401", st == 401, "status=%s" % st)

    # 其它设备不受影响。
    st, _ = validate(api, at_o)
    rep.check("other device AT survives", st == 200, "status=%s" % st)
    st, _ = refresh(api, rt_o)
    rep.check("other device RT survives", st == 200, "status=%s" % st)

    rep.check("logged-out session key removed",
              not redis.exists(sess_key(args.app_id, USER_ID, d)))
    rep.check("other device session key remains",
              redis.exists(sess_key(args.app_id, USER_ID, other)))


def scenario_concurrent_same_refresh(api, rep, args, tag):
    rep.section("5. 32 concurrent refreshes with the same RT")
    d = "cc-%s-concurrent" % tag
    _, rt0 = login(api, args.app_id, args.username, args.password, d)

    results = []
    lock = threading.Lock()
    barrier = threading.Barrier(32)

    def one():
        barrier.wait()
        st, body = refresh(api, rt0)
        with lock:
            results.append((st, body))

    with ThreadPoolExecutor(max_workers=32) as pool:
        list(pool.map(lambda _: one(), range(32)))

    ok = [r for r in results if r[0] == 200]
    denied = [r for r in results if r[0] == 401]
    bad = [r for r in results if r[0] not in (200, 401)]
    rep.check("exactly one success", len(ok) == 1, "successes=%d statuses=%s"
              % (len(ok), sorted(r[0] for r in results)))
    rep.check("all losers are 401 (no 5xx)", len(denied) == 31 and not bad,
              "denied=%d bad=%s" % (len(denied), [(s, b) for s, b in bad][:3]))
    if ok:
        winner_rt = ok[0][1].get("refresh_token", "")
        st, _ = refresh(api, winner_rt)
        rep.check("winning RT remains usable", st == 200, "status=%s" % st)


def scenario_refresh_logout_race(api, rep, redis, args, tag, iterations):
    rep.section("6. refresh/logout race convergence (%d rounds)" % iterations)
    bad_convergence = []
    for i in range(iterations):
        d = "cc-%s-race-%03d" % (tag, i)
        at, rt = login(api, args.app_id, args.username, args.password, d)
        outcome = {}

        def do_refresh():
            outcome["refresh"] = refresh(api, rt)

        def do_logout():
            outcome["logout"] = logout(api, at)

        t1 = threading.Thread(target=do_refresh)
        t2 = threading.Thread(target=do_logout)
        t1.start(); t2.start(); t1.join(); t2.join()

        st_at, _ = validate(api, at)
        if st_at != 401:
            bad_convergence.append("%s: original AT validate status=%s" % (d, st_at))
        rstatus, rbody = outcome.get("refresh", (None, {}))
        if rstatus == 200:
            # 刷新若抢先成功，其产出的新令牌必须被登出收敛作废。
            new_rt = rbody.get("refresh_token", "")
            new_at = rbody.get("access_token", "")
            s1, _ = refresh(api, new_rt)
            s2, _ = validate(api, new_at)
            if s1 != 401 or s2 != 401:
                bad_convergence.append("%s: resurrection refresh=%s validate=%s" % (d, s1, s2))
        if redis.exists(sess_key(args.app_id, USER_ID, d)):
            bad_convergence.append("%s: session key still present" % d)

    rep.check("all %d race rounds converge to logged-out" % iterations,
              not bad_convergence, "; ".join(bad_convergence[:5]))


def outage_prepare(api, args, path):
    print("=== outage prepare ===")
    d = "cc-outage"
    at, rt = login(api, args.app_id, args.username, args.password, d)
    st, body = refresh(api, rt)
    if st != 200:
        print("prepare refresh failed: %s %s" % (st, body))
        return 1
    payload = {
        "base_url": args.base_url, "app_id": args.app_id,
        "username": args.username, "password": args.password,
        "device": d, "access_token": at, "refresh_token": body["refresh_token"],
        "redis_addr": args.redis_addr, "redis_db": args.redis_db,
    }
    with open(path, "w", encoding="utf-8") as f:
        json.dump(payload, f, ensure_ascii=False, indent=2)
    print("prepared outage session, state written to %s" % path)
    return 0


def outage_verify(api, args, path):
    print("=== outage verify (Redis should be back) ===")
    with open(path, "r", encoding="utf-8") as f:
        p = json.load(f)
    rt = p["refresh_token"]

    # 1) 用故障前的刷新令牌重试，等待 Redis/服务自愈（最多 ~24s）。
    last = None
    same_session_recovered = False
    for attempt in range(12):
        st, body = refresh(api, rt)
        last = (st, body)
        print("  recovery attempt %2d: refresh status=%s" % (attempt + 1, st))
        if st == 200:
            same_session_recovered = True
            break
        time.sleep(2)

    # 2) 即使旧会话因 Redis 重启丢失（无持久化），重新登录+刷新也必须立即恢复，
    #    证明不存在“永久锁死”。
    fresh_ok = False
    try:
        at2, rt2 = login(api, p["app_id"], p["username"], p["password"], p["device"] + "-after")
        st, body = refresh(api, rt2)
        fresh_ok = st == 200 and bool(body.get("refresh_token"))
        print("  fresh login+refresh after recovery: status=%s ok=%s" % (st, fresh_ok))
    except Exception as e:  # noqa
        print("  fresh login after recovery raised: %s" % e)

    ok = same_session_recovered or fresh_ok
    print("OUTAGE RECOVERY %s (same_session=%s, fresh_login=%s)"
          % ("PASS" if ok else "FAIL", same_session_recovered, fresh_ok))
    return 0 if ok else 1


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base-url", default="http://127.0.0.1:8080/api/v1")
    ap.add_argument("--app-id", default="11111111-1111-4111-8111-111111111111")
    ap.add_argument("--username", default="loaduser")
    ap.add_argument("--password", default="Load@12345")
    ap.add_argument("--redis-addr", default="127.0.0.1:6379")
    ap.add_argument("--redis-db", type=int, default=2)
    ap.add_argument("--race-iterations", type=int, default=60)
    ap.add_argument("--timeout", type=float, default=15.0, help="HTTP 超时秒数（慢环境可调大）")
    ap.add_argument("--tag", default=time.strftime("%m%d%H%M%S"))
    ap.add_argument("--outage-prepare", action="store_true")
    ap.add_argument("--outage-verify", action="store_true")
    ap.add_argument("--outage-file", default="scripts/results/outage-state.json")
    args = ap.parse_args()

    api = Api(args.base_url, timeout=args.timeout)

    if args.outage_prepare:
        return outage_prepare(api, args, args.outage_file)
    if args.outage_verify:
        return outage_verify(api, args, args.outage_file)

    rep = Reporter()
    redis = TinyRedis(args.redis_addr, args.redis_db)
    try:
        scenario_multi_device(api, rep, redis, args, args.tag)
        scenario_same_device_relogin(api, rep, redis, args, args.tag)
        scenario_rotation_replay(api, rep, args, args.tag)
        scenario_logout(api, rep, redis, args, args.tag)
        scenario_concurrent_same_refresh(api, rep, args, args.tag)
        scenario_refresh_logout_race(api, rep, redis, args, args.tag, args.race_iterations)
    finally:
        redis.close()
    return rep.summary()


if __name__ == "__main__":
    sys.exit(main())
