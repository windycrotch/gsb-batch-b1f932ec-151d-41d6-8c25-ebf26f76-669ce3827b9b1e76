"""Lifecycle conformance tests for the read-batch-process-ack-shutdown loop.

These tests encode the operational requirements from the task:
  * source failure after some batches -> job fails AFTER pre-read records are
    processed and receipted exactly once;
  * external cancellation -> cancellation penetrates to the source/read side,
    no pipeline tasks survive, repeated cancellation and cancel-then-shutdown
    exit cleanly;
  * clean end-of-stream -> the sub-batch tail is delivered;
  * graceful shutdown -> in-flight batches drain first and new batches are
    rejected afterwards;
  * receipts match final classification exactly once.

Run:
    PYTHONPATH=core/src python -m pytest task_verify/test_lifecycle.py -q
"""
from __future__ import annotations

import asyncio
import os
import sys
import time
from typing import List

import pytest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from fakes import (  # noqa: E402
    RecordingJob,
    ScriptedBlock,
    ScriptedSource,
    build_job,
    make_record,
    pending_lifecycle_tasks,
)
from datayoga_core.block import Block  # noqa: E402
from datayoga_core.result import Status  # noqa: E402


def _records(n: int, start: int = 0) -> List[dict]:
    return [make_record(start + i) for i in range(n)]


async def _wait_for(predicate, timeout: float = 5.0, interval: float = 0.01):
    deadline = time.perf_counter() + timeout
    while time.perf_counter() < deadline:
        if predicate():
            return
        await asyncio.sleep(interval)
    raise AssertionError("condition not met within %.1fs" % timeout)


async def _assert_no_lifecycle_tasks(timeout: float = 1.0):
    deadline = time.perf_counter() + timeout
    while time.perf_counter() < deadline:
        if not pending_lifecycle_tasks():
            return
        await asyncio.sleep(0.02)
    leftovers = [(t.get_coro().__qualname__, t) for t in pending_lifecycle_tasks()]
    raise AssertionError(f"orphaned lifecycle tasks remain: {[q for q, _ in leftovers]}")


# ---------------------------------------------------------------------------
# 1. Source error after batches: drain pre-read records, then fail loudly.
# ---------------------------------------------------------------------------

@pytest.mark.asyncio
async def test_source_error_drains_prefetched_records_before_raise():
    chunks = [_records(10, i * 10) for i in range(5)]  # 50 records, 5 batches of 10
    source = ScriptedSource(
        {"batch_size": 10},
        chunks=chunks,
        error=RuntimeError("source connection lost mid-stream"),
    )
    block = ScriptedBlock()
    job = build_job(source, [block])

    with pytest.raises(RuntimeError, match="source connection lost mid-stream"):
        await asyncio.wait_for(job.run(), timeout=10)

    # Every record read before the error was processed through the chain.
    processed_ids = [mid for call in block.batch_calls for mid in call]
    assert sorted(processed_ids) == sorted(r[Block.MSG_ID_FIELD] for r in _records(50))

    # And receipted exactly once via the source ack contract.
    acked = source.all_acked_ids()
    assert sorted(acked) == sorted(r[Block.MSG_ID_FIELD] for r in _records(50))
    assert len(acked) == len(set(acked)) == 50

    await _assert_no_lifecycle_tasks()
    assert block.stopped is True
    assert source.cleaned_up is True


@pytest.mark.asyncio
async def test_source_error_after_partial_batch_still_delivers_tail():
    # 25 records, batch_size=10 -> producer emits [10, 10, 5], then the source
    # fails. The 5-record tail must be processed+acked before the error rises.
    source = ScriptedSource(
        {"batch_size": 10},
        chunks=[_records(25)],
        error=ConnectionError("reset by peer"),
    )
    block = ScriptedBlock()
    job = build_job(source, [block])

    with pytest.raises(ConnectionError, match="reset by peer"):
        await asyncio.wait_for(job.run(), timeout=10)

    acked = source.all_acked_ids()
    assert len(acked) == 25 and len(set(acked)) == 25
    processed = [mid for call in block.batch_calls for mid in call]
    assert len(processed) == 25
    await _assert_no_lifecycle_tasks()


@pytest.mark.asyncio
async def test_source_error_waits_for_slow_inflight_batches():
    """With slow processing, the source error must not short-circuit the drain:
    all batches read before the error are processed and receipted first."""
    n_batches = 6
    source = ScriptedSource(
        {"batch_size": 10},
        chunks=[_records(10, i * 10) for i in range(n_batches)],
        error=RuntimeError("source dropped"),
    )
    block = ScriptedBlock(delay=0.05)  # 50ms per batch
    job = build_job(source, [block])

    start = time.perf_counter()
    with pytest.raises(RuntimeError, match="source dropped"):
        await asyncio.wait_for(job.run(), timeout=15)
    elapsed = time.perf_counter() - start

    acked = source.all_acked_ids()
    assert len(acked) == n_batches * 10 and len(set(acked)) == n_batches * 10
    # The drain genuinely waited for the slow chain (not an immediate raise).
    assert elapsed >= 0.2, f"error surfaced too fast ({elapsed:.3f}s); drain likely skipped"
    await _assert_no_lifecycle_tasks()


# ---------------------------------------------------------------------------
# 2. Clean EOS: trailing partial batch is delivered, job returns cleanly.
# ---------------------------------------------------------------------------

@pytest.mark.asyncio
async def test_normal_eos_delivers_sub_batch_tail_and_returns():
    source = ScriptedSource({"batch_size": 1000}, chunks=[_records(1234)])
    block = ScriptedBlock()
    job = build_job(source, [block])

    await asyncio.wait_for(job.run(), timeout=10)

    acked = source.all_acked_ids()
    assert len(acked) == 1234 and len(set(acked)) == 1234
    processed = [mid for call in block.batch_calls for mid in call]
    assert len(processed) == 1234
    # Producer re-chunked into one full 1000 + one 234 tail at the Job boundary;
    # the block receives exactly the batches the producer emitted.
    assert sorted(len(c) for c in block.batch_calls) == [234, 1000]
    await _assert_no_lifecycle_tasks()
    assert block.stopped is True


@pytest.mark.asyncio
async def test_empty_stream_completes_without_batches():
    source = ScriptedSource({"batch_size": 100}, chunks=[])
    block = ScriptedBlock()
    job = build_job(source, [block])
    await asyncio.wait_for(job.run(), timeout=10)
    assert block.batch_calls == []
    assert source.ack_calls == []
    await _assert_no_lifecycle_tasks()


@pytest.mark.asyncio
async def test_shutdown_without_run_is_safe_and_idempotent():
    """A Job that was initialized but never run can still be shut down."""
    source = ScriptedSource({"batch_size": 10}, chunks=[])
    block = ScriptedBlock()
    job = build_job(source, [block])
    await asyncio.wait_for(job.shutdown(), timeout=3)
    await asyncio.wait_for(job.shutdown(), timeout=3)
    assert block.stopped is True


@pytest.mark.asyncio
async def test_direct_feeding_then_job_shutdown_drains():
    """Callers that feed root.process themselves (Step-level usage) can drain
    via Job.shutdown(); every batch is receipted before stop returns."""
    source = ScriptedSource({"batch_size": 10}, chunks=[])
    block = ScriptedBlock(delay=0.01)
    job = build_job(source, [block])
    records = _records(30)
    for i in range(0, 30, 10):
        await job.root.process(records[i:i + 10])
    await asyncio.wait_for(job.shutdown(), timeout=10)
    acked = source.all_acked_ids()
    assert sorted(acked) == sorted(r[Block.MSG_ID_FIELD] for r in records)
    assert len(set(acked)) == 30
    await _assert_no_lifecycle_tasks()


# ---------------------------------------------------------------------------
# 3. External cancellation: penetrates to the read side, no orphan tasks.
# ---------------------------------------------------------------------------

@pytest.mark.asyncio
async def test_cancel_while_reading_penetrates_to_source_and_cleans_up():
    gate = asyncio.Event()  # source read blocks here until cancelled
    source = ScriptedSource(
        {"batch_size": 10},
        chunks=[_records(10), _records(10)],
        gate=gate,
    )
    block = ScriptedBlock(delay=0.0)
    job = build_job(source, [block])

    run_task = asyncio.create_task(job.run())
    # The source parks inside its read gate before emitting the first chunk,
    # i.e. cancellation will land while a read is in flight.
    await _wait_for(lambda: source.gate_waiting)
    await asyncio.sleep(0.05)
    assert not run_task.done()

    run_task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await asyncio.wait_for(run_task, timeout=5)

    # Cancellation reached the source generator's finally.
    await _wait_for(lambda: source.cleaned_up, timeout=3)
    await _assert_no_lifecycle_tasks()

    # Cancel-then-shutdown must be a clean, non-hanging no-op-ish call.
    await asyncio.wait_for(job.shutdown(), timeout=3)
    await asyncio.wait_for(job.shutdown(), timeout=3)


@pytest.mark.asyncio
async def test_cancel_fast_stream_then_shutdown_is_clean():
    source = ScriptedSource(
        {"batch_size": 5},
        chunks=[_records(5) for _ in range(2000)],
        chunk_delay=0.002,
    )
    block = ScriptedBlock()
    job = build_job(source, [block])

    run_task = asyncio.create_task(job.run())
    await _wait_for(lambda: source.records_read >= 100)
    run_task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await asyncio.wait_for(run_task, timeout=5)

    await _assert_no_lifecycle_tasks(timeout=2)
    # Repeated shutdown after cancellation must return promptly.
    await asyncio.wait_for(job.shutdown(), timeout=3)


@pytest.mark.asyncio
async def test_double_cancel_does_not_hang_cleanup():
    source = ScriptedSource(
        {"batch_size": 5},
        chunks=[_records(5) for _ in range(500)],
        chunk_delay=0.005,
    )
    block = ScriptedBlock(delay=0.01)
    job = build_job(source, [block])

    run_task = asyncio.create_task(job.run())
    await _wait_for(lambda: source.records_read >= 50)
    run_task.cancel()
    run_task.cancel()  # repeated cancellation while unwinding
    with pytest.raises(asyncio.CancelledError):
        await asyncio.wait_for(run_task, timeout=10)
    await _assert_no_lifecycle_tasks(timeout=2)
    await asyncio.wait_for(job.shutdown(), timeout=3)


# ---------------------------------------------------------------------------
# 4. Graceful shutdown: drain in-flight, then reject new batches.
# ---------------------------------------------------------------------------

class InfiniteSource(ScriptedSource):
    """A source that keeps emitting small chunks until its generator closes."""

    def __init__(self, properties=None, **kwargs):
        super().__init__(properties=properties, **kwargs)
        self._stop = asyncio.Event()

    async def produce_chunks(self):
        try:
            i = 0
            while True:
                await asyncio.sleep(0.01)
                chunk = _records(10, i * 10)
                i += 1
                self.chunks_emitted += 1
                self.records_read += len(chunk)
                yield chunk
        finally:
            self.cleaned_up = True


@pytest.mark.asyncio
async def test_graceful_shutdown_drains_inflight_and_rejects_new_batches():
    block_gate = asyncio.Event()
    source = InfiniteSource({"batch_size": 10})
    block = ScriptedBlock(gate=block_gate)
    job = build_job(source, [block])

    run_task = asyncio.create_task(job.run())
    # Wait until the first batch is inside the processing block and parked.
    await _wait_for(lambda: len(block.batch_calls) >= 1)
    await asyncio.sleep(0.05)

    # Trigger graceful shutdown from outside the run task.
    shutdown_task = asyncio.create_task(job.shutdown())
    await asyncio.sleep(0.1)
    # The parked in-flight batch is still being processed; release it.
    block_gate.set()

    await asyncio.wait_for(shutdown_task, timeout=5)

    # Everything that was accepted before shutdown completed and was receipted.
    acked = source.all_acked_ids()
    assert len(acked) == len(set(acked))
    assert len(acked) >= 10  # at least the first batch made it
    for mid in acked:
        assert any(mid in call for call in block.batch_calls)

    # After shutdown, new batches are rejected rather than queued forever.
    with pytest.raises(RuntimeError):
        await asyncio.wait_for(job.root.process([make_record(999999)]), timeout=2)

    # The run task must now finish (its loop was stopped by shutdown).
    await asyncio.wait_for(run_task, timeout=5)
    await _assert_no_lifecycle_tasks()
    assert block.stopped is True
    assert source.cleaned_up is True


# ---------------------------------------------------------------------------
# 5. Receipt consistency: success / filtered / rejected exactly once.
# ---------------------------------------------------------------------------

@pytest.mark.asyncio
async def test_receipts_match_classification_exactly_once():
    n = 100
    source = ScriptedSource({"batch_size": 10}, chunks=[_records(n)])

    def classify(row: dict) -> Status:
        v = row["v"]
        if v % 7 == 0:
            return Status.FILTERED
        if v % 11 == 0:  # disjoint from multiples of 7 for v in 0..99? 77 is both!
            return Status.REJECTED
        return Status.SUCCESS

    # 77 is divisible by both 7 and 11; make the rules disjoint explicitly.
    def classify_disjoint(row: dict) -> Status:
        v = row["v"]
        if v % 11 == 0 and v % 7 != 0:
            return Status.REJECTED
        if v % 7 == 0:
            return Status.FILTERED
        return Status.SUCCESS

    block = ScriptedBlock(classify=classify_disjoint)
    job: RecordingJob = build_job(source, [block])
    await asyncio.wait_for(job.run(), timeout=10)

    receipts = job.all_receipts()
    all_ids = [r[Block.MSG_ID_FIELD] for r in _records(n)]

    # Every record has exactly one receipt event status list entry... note
    # receipts dict maps id -> list of statuses across callback propagations.
    assert set(receipts) == set(all_ids), "receipt id set must equal source id set"
    for mid, statuses in receipts.items():
        assert len(statuses) == 1, f"{mid} receipted {len(statuses)} times: {statuses}"
        v = int(mid.split("-")[1])
        expected = classify_disjoint(make_record(v))
        assert statuses[0] == expected, f"{mid}: expected {expected}, got {statuses[0]}"

    # The source ack stream is also exactly-once over all ids.
    acked = source.all_acked_ids()
    assert sorted(acked) == sorted(all_ids)
    assert len(acked) == n

    # Block saw every record exactly once across its batches.
    seen = [mid for call in block.batch_calls for mid in call]
    assert sorted(seen) == sorted(all_ids)
    assert len(seen) == n


@pytest.mark.asyncio
async def test_multi_step_chain_receipts_still_exactly_once():
    n = 60
    source = ScriptedSource({"batch_size": 10}, chunks=[_records(n)])

    def first(row: dict) -> Status:
        return Status.FILTERED if row["v"] % 3 == 0 else Status.SUCCESS

    def second(row: dict) -> Status:
        return Status.REJECTED if row["v"] % 5 == 0 else Status.SUCCESS

    b1 = ScriptedBlock(classify=first)
    b2 = ScriptedBlock(classify=second)
    job = build_job(source, [b1, b2])
    await asyncio.wait_for(job.run(), timeout=10)

    receipts = job.all_receipts()
    all_ids = {r[Block.MSG_ID_FIELD] for r in _records(n)}
    assert set(receipts) == all_ids
    for mid, statuses in receipts.items():
        assert len(statuses) == 1
        v = int(mid.split("-")[1])
        if v % 3 == 0:
            expected = Status.FILTERED
        elif v % 5 == 0:
            expected = Status.REJECTED
        else:
            expected = Status.SUCCESS
        assert statuses[0] == expected

    acked = source.all_acked_ids()
    assert len(acked) == n and len(set(acked)) == n
    await _assert_no_lifecycle_tasks()


# ---------------------------------------------------------------------------
# 6. Backpressure at job level: the reader cannot run away from the chain.
# ---------------------------------------------------------------------------

@pytest.mark.asyncio
async def test_reader_stays_close_to_slow_processor():
    gate = asyncio.Event()
    num_chunks = 200
    chunk_size = 100
    source = ScriptedSource(
        {"batch_size": 100},
        chunks=[_records(chunk_size, i * chunk_size) for i in range(num_chunks)],
    )
    block = ScriptedBlock(gate=gate)
    job = build_job(source, [block])

    run_task = asyncio.create_task(job.run())
    await _wait_for(lambda: len(block.batch_calls) >= 1)
    # Give the bounded queues a moment to ramp ahead of the gated worker.
    await asyncio.sleep(0.1)
    emitted = source.chunks_emitted
    gate.set()
    await asyncio.wait_for(run_task, timeout=20)

    # At the moment the first batch was stuck in processing, the source had
    # produced only a handful of chunks (bounded queues), not the whole stream.
    assert emitted <= 12, f"reader ran ahead: {emitted} chunks emitted while 1 processing"
    assert source.records_read == num_chunks * chunk_size
    assert len(source.all_acked_ids()) == num_chunks * chunk_size
    await _assert_no_lifecycle_tasks()
