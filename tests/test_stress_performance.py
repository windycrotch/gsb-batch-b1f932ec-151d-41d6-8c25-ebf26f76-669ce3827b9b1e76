"""性能边界验收：200 并发 + 50 ops/s 混合压力下的延迟、漂移与内存。"""

import pytest

from tests.stress import PROFILES, run_stress


def test_stress_fast_profile_meets_latency_and_zero_drift():
    # 与验收同档的并发/速率，缩短到 ~12 秒用于常规测试
    report = run_stress(profile="fast", progress=lambda _msg: None)

    cfg = PROFILES["fast"]
    assert report.operations > 0
    assert report.p95_ms <= cfg["p95_limit_ms"], report.as_dict()
    assert report.p99_ms <= cfg["p99_limit_ms"], report.as_dict()
    assert report.drift_violations == 0, report.as_dict()
    assert report.invariant_violations == 0, report.as_dict()

    # 收尾阶段：200 个账号全部在线时在线数 == 存活连接数
    assert report.final_online == report.target_sessions
    assert report.final_live_transports == report.target_sessions
    assert report.final_online - report.final_live_transports == 0

    # 全部断开后注册表归零（run_stress 内部已 assert_invariants）
    assert report.rss_growth_ratio <= cfg["memory_growth_ratio"], report.as_dict()


@pytest.mark.slow
def test_stress_full_three_minutes():
    """完整 3 分钟验收档（通过 -m slow 显式启用）。"""
    report = run_stress(profile="acceptance", progress=lambda _msg: None)
    cfg = PROFILES["acceptance"]

    assert report.p95_ms <= cfg["p95_limit_ms"], report.as_dict()
    assert report.p99_ms <= cfg["p99_limit_ms"], report.as_dict()
    assert report.drift_violations == 0
    assert report.invariant_violations == 0
    assert report.rss_growth_ratio <= cfg["memory_growth_ratio"], report.as_dict()
    assert report.duration >= 175.0
