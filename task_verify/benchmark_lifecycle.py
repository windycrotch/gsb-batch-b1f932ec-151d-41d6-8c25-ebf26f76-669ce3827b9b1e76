"""Performance + memory benchmark for the streaming lifecycle.

Scenario from the task: 100,000 records, batch_size=100, fake processing
block. Reports:
  * end-to-end per-batch latency (from handing the batch to the root step to
    the source receipt/ack call for that batch), P50/P95/P99/max;
  * total wall time and throughput;
  * resident-set-size increment of the process around the run.

Thresholds (the task's acceptance constraints):
  * P95 end-to-end single-batch latency <= 200 ms;
  * RSS increment <= 200 MB.

Run:
    PYTHONPATH=core/src python task_verify/benchmark_lifecycle.py
"""
from __future__ import annotations

import asyncio
import gc
import os
import statistics
import sys
import time
from typing import Dict, List

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import psutil  # noqa: E402

from fakes import ScriptedBlock, ScriptedSource, make_record  # noqa: E402
from datayoga_core.result import Status  # noqa: E402

N_RECORDS = 100_000
BATCH_SIZE = 100
P95_LIMIT_MS = 200.0
RSS_LIMIT_MB = 200.0


class LatencyBlock(ScriptedBlock):
    """Fast all-success block; records its own run durations."""

    async def run(self, data):
        start = time.perf_counter()
        # A trivial transformation so the block does a realistic (if tiny)
        # amount of work per record.
        for row in data:
            row["processed"] = True
        result = await super().run(data)
        self.run_durations.append(time.perf_counter() - start)
        return result


def _percentile(sorted_values: List[float], pct: float) -> float:
    if not sorted_values:
        return 0.0
    k = (len(sorted_values) - 1) * (pct / 100.0)
    lo = int(k)
    hi = min(lo + 1, len(sorted_values) - 1)
    if lo == hi:
        return sorted_values[lo]
    return sorted_values[lo] + (sorted_values[hi] - sorted_values[lo]) * (k - lo)


async def run_benchmark(n: int = N_RECORDS, batch_size: int = BATCH_SIZE):
    process = psutil.Process(os.getpid())

    # Build the input first so its memory is part of the baseline, not the
    # pipeline's incremental footprint.
    chunks = [
        [make_record(b * batch_size + j, batch=b) for j in range(batch_size)]
        for b in range(n // batch_size)
    ]
    source = ScriptedSource({"batch_size": batch_size}, chunks=chunks)
    block = LatencyBlock(classify=lambda _row: Status.SUCCESS)

    from datayoga_core.step import Step
    from fakes import RecordingJob

    job = RecordingJob(steps=[Step("bench-step", block)], producer=source)
    job.init()

    # Instrument end-to-end batch latency: enqueue at Job->root.process and
    # receipt at producer.ack, keyed by the first record id of each batch.
    enqueue_times: Dict[str, float] = {}
    ack_times: Dict[str, float] = {}
    orig_root_process = job.root.process
    orig_ack = source.ack

    async def timed_process(messages):
        enqueue_times[messages[0]["__$$msg_id"]] = time.perf_counter()
        return await orig_root_process(messages)

    def timed_ack(msg_ids):
        ack_times[msg_ids[0]] = time.perf_counter()
        return orig_ack(msg_ids)

    job.root.process = timed_process  # type: ignore[method-assign]
    source.ack = timed_ack  # type: ignore[method-assign]

    gc.collect()
    time.sleep(0.1)
    rss_before = process.memory_info().rss

    wall_start = time.perf_counter()
    await job.run()
    wall_elapsed = time.perf_counter() - wall_start

    gc.collect()
    time.sleep(0.2)
    rss_after = process.memory_info().rss
    rss_delta_mb = (rss_after - rss_before) / (1024 * 1024)

    # Correlate per-batch e2e latencies.
    e2e_ms: List[float] = []
    for key, t_enq in enqueue_times.items():
        t_ack = ack_times.get(key)
        if t_ack is not None:
            e2e_ms.append((t_ack - t_enq) * 1000.0)
    e2e_sorted = sorted(e2e_ms)
    block_ms = sorted(d * 1000 for d in block.run_durations)

    acked = source.all_acked_ids()
    result = {
        "n_records": n,
        "batch_size": batch_size,
        "num_batches": len(enqueue_times),
        "acked_records": len(acked),
        "acked_unique": len(set(acked)),
        "wall_seconds": wall_elapsed,
        "throughput_records_per_s": n / wall_elapsed,
        "e2e_p50_ms": _percentile(e2e_sorted, 50),
        "e2e_p95_ms": _percentile(e2e_sorted, 95),
        "e2e_p99_ms": _percentile(e2e_sorted, 99),
        "e2e_max_ms": e2e_sorted[-1] if e2e_sorted else 0.0,
        "block_p95_ms": _percentile(block_ms, 95),
        "block_mean_ms": statistics.mean(block_ms) if block_ms else 0.0,
        "rss_before_mb": rss_before / (1024 * 1024),
        "rss_after_mb": rss_after / (1024 * 1024),
        "rss_delta_mb": rss_delta_mb,
        "leftover_tasks": [
            t.get_coro().__qualname__
            for t in asyncio.all_tasks()
            if not t.done()
            and any(m in (t.get_coro().__qualname__ or "")
                    for m in ("Producer.produce", "produce_chunks", "Step.run"))
        ],
    }
    return result


def main() -> int:
    result = asyncio.run(run_benchmark())
    print("=" * 72)
    print("STREAMING LIFECYCLE BENCHMARK")
    print("=" * 72)
    for key, value in result.items():
        if isinstance(value, float):
            print(f"  {key:28s}: {value:12.3f}")
        else:
            print(f"  {key:28s}: {value}")
    print("-" * 72)
    ok = True
    if result["e2e_p95_ms"] > P95_LIMIT_MS:
        print(f"FAIL: P95 e2e {result['e2e_p95_ms']:.2f}ms > {P95_LIMIT_MS}ms")
        ok = False
    else:
        print(f"PASS: P95 e2e {result['e2e_p95_ms']:.2f}ms <= {P95_LIMIT_MS}ms")
    if result["rss_delta_mb"] > RSS_LIMIT_MB:
        print(f"FAIL: RSS delta {result['rss_delta_mb']:.1f}MB > {RSS_LIMIT_MB}MB")
        ok = False
    else:
        print(f"PASS: RSS delta {result['rss_delta_mb']:.1f}MB <= {RSS_LIMIT_MB}MB")
    if result["acked_unique"] != result["n_records"]:
        print(f"FAIL: acked unique {result['acked_unique']} != {result['n_records']}")
        ok = False
    if result["leftover_tasks"]:
        print(f"FAIL: leftover tasks: {result['leftover_tasks']}")
        ok = False
    print("=" * 72)
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
