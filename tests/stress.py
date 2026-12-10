"""压力与性能验收驱动。

场景（与验收指标一一对应）：

* 维持 200 个并发会话；
* 每秒 50 次“重连 / 断开”混合操作，全部使用进程内假连接，不依赖真实
  osu! 客户端或外部服务；
* 测量会话接管与释放的 P95 / P99 延迟；
* 周期性校验“在线会话数 == 实际存活连接数”，最终偏差必须为 0；
* 使用 psutil 对比基线与结束后的常驻内存（RSS），增长不得超过 20%。

完整时长 180 秒可通过 ``python -m tests.stress --duration 180`` 运行；
测试套件默认运行短档（约 12 秒）验证逻辑与延迟边界。
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Callable
import argparse
import gc
import random
import threading
import time

from session_hub.hub import SessionHub
from session_hub.session import FakeTransport, Session

try:
    import psutil
except ImportError:  # pragma: no cover
    psutil = None


PROFILES = {
    # 验收档位
    "acceptance": dict(
        sessions=200, rate_per_second=50, duration=180.0,
        p95_limit_ms=200.0, p99_limit_ms=500.0, memory_growth_ratio=0.20,
    ),
    # CI 快速档位：同样的速率与并发，缩短时长，验证延迟与零漂移
    "fast": dict(
        sessions=200, rate_per_second=50, duration=12.0,
        p95_limit_ms=200.0, p99_limit_ms=500.0, memory_growth_ratio=0.20,
    ),
}


@dataclass
class StressReport:
    duration: float
    target_sessions: int
    operations: int
    reconnects: int
    disconnects: int
    latencies_ms: list[float] = field(repr=False)
    drift_violations: int
    invariant_violations: int
    rss_baseline: int = 0
    rss_final: int = 0
    gc_objects_baseline: int = 0
    gc_objects_final: int = 0
    final_online: int = 0
    final_live_transports: int = 0

    @staticmethod
    def percentile(sorted_values: list[float], pct: float) -> float:
        if not sorted_values:
            return 0.0
        index = min(len(sorted_values) - 1,
                    int(round((pct / 100.0) * (len(sorted_values) - 1))))
        return sorted_values[index]

    @property
    def p95_ms(self) -> float:
        return self.percentile(sorted(self.latencies_ms), 95)

    @property
    def p99_ms(self) -> float:
        return self.percentile(sorted(self.latencies_ms), 99)

    @property
    def max_ms(self) -> float:
        return max(self.latencies_ms, default=0.0)

    @property
    def rss_growth_ratio(self) -> float:
        if self.rss_baseline <= 0:
            return 0.0
        return (self.rss_final - self.rss_baseline) / self.rss_baseline

    @property
    def gc_object_growth(self) -> int:
        return self.gc_objects_final - self.gc_objects_baseline

    def as_dict(self) -> dict:
        return {
            "duration_seconds": round(self.duration, 2),
            "operations": self.operations,
            "reconnects": self.reconnects,
            "disconnects": self.disconnects,
            "p95_ms": round(self.p95_ms, 3),
            "p99_ms": round(self.p99_ms, 3),
            "max_ms": round(self.max_ms, 3),
            "drift_violations": self.drift_violations,
            "invariant_violations": self.invariant_violations,
            "online_minus_live": self.final_online - self.final_live_transports,
            "rss_baseline_bytes": self.rss_baseline,
            "rss_final_bytes": self.rss_final,
            "rss_growth_pct": round(self.rss_growth_ratio * 100, 2),
            "gc_object_growth": self.gc_object_growth,
        }


class _ManagedClient:
    """绑定一个存活假连接的可重连客户端。"""

    def __init__(self, hub: SessionHub, account_id: int) -> None:
        self.hub = hub
        self.account_id = account_id
        self.transport: FakeTransport | None = None
        self.session: Session | None = None
        self.protocols = ("tcp", "websocket", "http")

    def connect(self) -> Session:
        self.transport = FakeTransport(label=f"stress:{self.account_id}")
        self.session = self.hub.login(
            account_id=self.account_id,
            username=f"user{self.account_id}",
            protocol=random.choice(self.protocols),
            transport=self.transport,
        )
        return self.session

    def disconnect(self) -> bool:
        assert self.session is not None
        ok = self.hub.disconnect(
            self.account_id, self.session.session_id, "stress-disconnect"
        )
        self.session = None
        self.transport = None
        return ok


def _live_transport_count(hub: SessionHub) -> int:
    return sum(
        1 for s in hub.online_sessions() if s.transport.connected
    )


def run_stress(
    profile: str = "fast",
    duration_override: float | None = None,
    seed: int = 1234,
    progress: Callable[[str], None] = print,
) -> StressReport:
    cfg = dict(PROFILES[profile])
    if duration_override is not None:
        cfg["duration"] = duration_override

    random.seed(seed)
    hub = SessionHub(session_timeout=60.0, reaper_interval=0.1)
    hub.start_reaper()

    clients = [_ManagedClient(hub, account_id=i + 1)
               for i in range(cfg["sessions"])]

    # 预热：先跑一轮与正式压力同形态的重连/断开，让 pymalloc  arena 与
    # 各有界缓冲（事件环、队列）先扩张到稳态，再取基线 RSS。
    # 这样验收衡量的是“稳态长跑是否持续泄漏”，而不是冷启动扩容。
    for _ in range(cfg["rate_per_second"]):
        client = random.choice(clients)
        if client.session is None or random.random() < 0.7:
            client.connect()
        else:
            client.disconnect()
    for client in clients:
        if client.session is None:
            client.connect()
    gc.collect()

    proc = psutil.Process() if psutil else None
    rss_baseline = proc.memory_info().rss if proc else 0
    gc_counts_baseline = len(gc.get_objects())

    latencies: list[float] = []
    drift_violations = 0
    invariant_violations = 0
    reconnects = 0
    disconnects = 0
    operations = 0

    stop_event = threading.Event()
    interval = 1.0 / cfg["rate_per_second"]
    start = time.monotonic()
    next_tick = start
    last_check = start

    try:
        while True:
            now = time.monotonic()
            if now - start >= cfg["duration"]:
                break
            next_tick += interval
            sleep_for = next_tick - time.monotonic()
            if sleep_for > 0:
                if stop_event.wait(sleep_for):
                    break

            client = random.choice(clients)
            op_start = time.monotonic()

            if client.session is None:
                client.connect()
                reconnects += 1
            elif random.random() < 0.7:
                # 重连 = 同账号新会话接管旧会话
                client.connect()
                reconnects += 1
            else:
                client.disconnect()
                disconnects += 1

            latencies.append((time.monotonic() - op_start) * 1000.0)
            operations += 1

            # 每 2 秒做一次漂移与不变量巡检
            if time.monotonic() - last_check >= 2.0:
                last_check = time.monotonic()
                online = hub.session_count()
                live = _live_transport_count(hub)
                if online != live:
                    drift_violations += 1
                try:
                    hub.assert_invariants()
                except AssertionError:
                    invariant_violations += 1
    finally:
        elapsed = time.monotonic() - start
        # 收尾：把所有离线账号重新连回，再统一断开，验证最终零漂移
        for client in clients:
            if client.session is None:
                client.connect()

        final_online = hub.session_count()
        final_live = _live_transport_count(hub)
        if final_online != final_live:
            drift_violations += 1
        try:
            hub.assert_invariants()
        except AssertionError:
            invariant_violations += 1

        for client in clients:
            if client.session is not None:
                client.disconnect()

        hub.assert_invariants()
        hub.stop_reaper()
        gc.collect()
        rss_final = proc.memory_info().rss if proc else 0
        gc_objects_final = len(gc.get_objects())

    report = StressReport(
        duration=elapsed,
        target_sessions=cfg["sessions"],
        operations=operations,
        reconnects=reconnects,
        disconnects=disconnects,
        latencies_ms=latencies,
        drift_violations=drift_violations,
        invariant_violations=invariant_violations,
        rss_baseline=rss_baseline,
        rss_final=rss_final,
        gc_objects_baseline=gc_counts_baseline,
        gc_objects_final=gc_objects_final,
        final_online=final_online,
        final_live_transports=final_live,
    )
    progress(f"[stress:{profile}] {report.as_dict()}")
    return report


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--profile", choices=tuple(PROFILES), default="acceptance")
    parser.add_argument("--duration", type=float, default=None)
    args = parser.parse_args()

    report = run_stress(args.profile, args.duration)
    cfg = PROFILES[args.profile]

    failures: list[str] = []
    if report.p95_ms > cfg["p95_limit_ms"]:
        failures.append(f"P95 {report.p95_ms:.1f}ms > {cfg['p95_limit_ms']}ms")
    if report.p99_ms > cfg["p99_limit_ms"]:
        failures.append(f"P99 {report.p99_ms:.1f}ms > {cfg['p99_limit_ms']}ms")
    if report.drift_violations or report.invariant_violations:
        failures.append("drift/invariant violations detected")
    if report.rss_growth_ratio > cfg["memory_growth_ratio"]:
        failures.append(
            f"RSS growth {report.rss_growth_ratio * 100:.1f}% > "
            f"{cfg['memory_growth_ratio'] * 100:.0f}%"
        )

    if failures:
        print("STRESS FAILED:")
        for failure in failures:
            print(f"  - {failure}")
        return 1
    print("STRESS PASSED")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
