"""Local fake source / fake processing blocks for lifecycle verification.

No real external services are used: everything is in-memory and scripted so
the exact timing scenarios from the task can be reproduced deterministically.
"""
from __future__ import annotations

import asyncio
from typing import Any, AsyncGenerator, Callable, Dict, List, Optional

from datayoga_core.block import Block
from datayoga_core.context import Context
from datayoga_core.job import Job
from datayoga_core.producer import Producer
from datayoga_core.result import BlockResult, Result, Status


def make_record(i: int, **extra: Any) -> Dict[str, Any]:
    """Builds a record carrying the framework message-id field."""
    return {Block.MSG_ID_FIELD: f"msg-{i}", "v": i, **extra}


class ScriptedSource(Producer):
    """A fake source driven by scripted chunks.

    - Emits ``chunks`` (each a list of records) with an optional per-chunk
      delay and/or an optional gate event the read side waits on.
    - Raises ``error`` after emitting all chunks (simulates a mid-stream
      connection drop).
    - Sets ``cleaned_up`` when its async generator is closed/cancelled, which
      proves the cancellation signal penetrated the read side.
    - Records every ``ack`` call (ids only, as the real Producer.ack contract).
    """

    def __init__(
        self,
        properties: Optional[Dict[str, Any]] = None,
        *,
        chunks: Optional[List[List[Dict[str, Any]]]] = None,
        error: Optional[BaseException] = None,
        chunk_delay: float = 0.0,
        gate: Optional[asyncio.Event] = None,
    ):
        self._test_schema = {
            "type": "object",
            "properties": {
                "batch_size": {"type": "integer", "minimum": 1},
                "flush_ms": {"type": ["integer", "null"], "minimum": 1},
            },
        }
        self._chunks = list(chunks or [])
        self._error = error
        self._chunk_delay = chunk_delay
        self._gate = gate
        self.records_read = 0
        self.chunks_emitted = 0
        self.cleaned_up = False
        self.gate_waiting = False
        self.ack_calls: List[List[str]] = []
        super().__init__(properties or {})

    def get_json_schema(self) -> Dict[str, Any]:
        return self._test_schema

    def init(self, context: Optional[Context] = None):
        pass

    async def produce_chunks(self) -> AsyncGenerator[List[Dict[str, Any]], None]:
        try:
            for chunk in self._chunks:
                if self._chunk_delay:
                    await asyncio.sleep(self._chunk_delay)
                if self._gate is not None:
                    # Simulates a blocking socket read that only completes when
                    # the test opens the gate (or cancellation breaks the wait).
                    self.gate_waiting = True
                    try:
                        await self._gate.wait()
                    finally:
                        self.gate_waiting = False
                self.chunks_emitted += 1
                self.records_read += len(chunk)
                yield chunk
            if self._error is not None:
                raise self._error
        finally:
            # Runs when the generator is exhausted, closed, or cancelled.
            self.cleaned_up = True

    def ack(self, msg_ids: List[str]):
        self.ack_calls.append(list(msg_ids))

    def all_acked_ids(self) -> List[str]:
        flat: List[str] = []
        for call in self.ack_calls:
            flat.extend(call)
        return flat


class ScriptedBlock(Block):
    """A fake processing block with scripted classification and optional gates.

    Every batch handed to ``run`` is recorded. Records are classified by
    ``classify(record)`` into SUCCESS / FILTERED / REJECTED, mirroring the
    real block contract (three disjoint Result lists).
    """

    def __init__(
        self,
        properties: Optional[Dict[str, Any]] = None,
        *,
        classify: Optional[Callable[[Dict[str, Any]], Status]] = None,
        delay: float = 0.0,
        gate: Optional[asyncio.Event] = None,
        error: Optional[BaseException] = None,
    ):
        self._test_schema = {"type": "object", "properties": {}}
        self.classify = classify or (lambda _row: Status.SUCCESS)
        self.delay = delay
        self.gate = gate
        self.error = error
        self.batch_calls: List[List[str]] = []
        self.run_durations: List[float] = []
        self.stopped = False
        super().__init__(properties or {})

    def get_json_schema(self) -> Dict[str, Any]:
        return self._test_schema

    def init(self, context: Optional[Context] = None):
        pass

    async def run(self, data: List[Dict[str, Any]]) -> BlockResult:
        import time

        start = time.perf_counter()
        self.batch_calls.append([row[Block.MSG_ID_FIELD] for row in data])
        if self.delay:
            await asyncio.sleep(self.delay)
        if self.gate is not None:
            await self.gate.wait()
        if self.error is not None:
            raise self.error

        result = BlockResult()
        for row in data:
            status = self.classify(row)
            if status == Status.SUCCESS:
                result.processed.append(Result(Status.SUCCESS, payload=row))
            elif status == Status.FILTERED:
                result.filtered.append(Result(Status.FILTERED, payload=row))
            else:
                result.rejected.append(
                    Result(Status.REJECTED, payload=row, message="scripted rejection")
                )
        self.run_durations.append(time.perf_counter() - start)
        return result

    def stop(self):
        self.stopped = True


class RecordingJob(Job):
    """Job that records every root-level receipt callback with its statuses."""

    def __init__(self, *args: Any, **kwargs: Any):
        super().__init__(*args, **kwargs)
        self.receipt_events: List[tuple[List[str], List[Status]]] = []

    def handle_results(self, msg_ids: List[str], results: List[Result]):
        self.receipt_events.append((list(msg_ids), [r.status for r in results]))
        super().handle_results(msg_ids, results)

    def all_receipts(self) -> Dict[str, List[Status]]:
        receipts: Dict[str, List[Status]] = {}
        for ids, statuses in self.receipt_events:
            for mid, status in zip(ids, statuses):
                receipts.setdefault(mid, []).append(status)
        return receipts


def build_job(
    source: ScriptedSource,
    blocks: Optional[List[ScriptedBlock]] = None,
    *,
    error_handling: Optional[str] = None,
) -> RecordingJob:
    """Wires a ScriptedSource and a linear chain of ScriptedBlocks into a Job."""
    from datayoga_core.step import Step

    steps = [Step(f"fake-step-{i}", block) for i, block in enumerate(blocks or [])]
    job = RecordingJob(steps=steps, producer=source, error_handling=error_handling)  # type: ignore[arg-type]
    job.init()
    return job


def pending_lifecycle_tasks() -> List[asyncio.Task]:
    """Returns currently-pending tasks that belong to the pipeline machinery."""
    out = []
    for task in asyncio.all_tasks():
        if task.done():
            continue
        qual = task.get_coro().__qualname__ or ""
        if any(marker in qual for marker in ("Producer.produce", "produce_chunks", "Step.run", "StepBuffer.run")):
            out.append(task)
    return out
