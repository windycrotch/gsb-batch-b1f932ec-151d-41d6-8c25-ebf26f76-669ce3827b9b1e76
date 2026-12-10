import asyncio
import contextlib
import logging
from asyncio import Task
from typing import Any, Callable, Dict, List, Optional

from datayoga_core import prometheus
from datayoga_core.block import Block
from datayoga_core.context import Context
from datayoga_core.result import Result, Status

logger = logging.getLogger("dy")

# How long to wait for worker tasks to exit after cancellation before giving
# up. Well-behaved blocks return/raise promptly; this bound guarantees that a
# misbehaving block can never make shutdown hang forever.
WORKER_CANCEL_TIMEOUT_SECONDS = 5.0
# Poll interval for the active-entries drain wait. The wait is normally woken
# by completion; the short poll only guards against missed notifications and
# keeps the implementation dependency-free.
JOIN_POLL_SECONDS = 0.02


class Step:
    """One processing stage in the job chain.

    A step owns a bounded input queue and a pool of worker tasks running
    ``run()``. Records carry a ``Block.MSG_ID_FIELD`` id; every id accepted by
    the step is tracked in ``active_entries`` until the result is receipted
    through the callback chain (success is propagated downstream and receipted
    by the terminal step; filtered/rejected records are receipted immediately).

    Lifecycle::

        process()  -> workers run -> done() callbacks propagate receipts
        join()     -> wait until all tracked ids are receipted end-to-end
        stop()     -> graceful: join, release block, stop downstream, reap workers
        stop(force=True) -> cancellation: drop tracking, cancel/reap workers
    """

    def __init__(self, step_id: str, block: Optional[Block], concurrency=1):
        self.id = step_id
        self.block = block
        self.next_step = None
        self.active_entries = set()
        self.concurrency = concurrency
        self.workers: List[Optional[Task]] = [None] * self.concurrency
        self.done_callback = None
        self.initialized = False
        # Lifecycle flags. ``_closing`` rejects newly accepted batches;
        # ``_stopped`` makes stop() idempotent.
        self._closing = False
        self._stopped = False
        self.queue: Optional[asyncio.Queue] = None

    def init(self, context: Optional[Context] = None):
        # initialize the block
        self.block.init(context)

    async def start_pool(self):
        # start pool of workers for parallelization. Idempotent: a pool is only
        # created once and dead workers are replaced.
        logger.debug("starting pool for step %s", self.id)
        if self.queue is None:
            self.queue = asyncio.Queue(maxsize=1)
        for worker_id in range(self.concurrency):
            worker = self.workers[worker_id]
            if worker is None or worker.done():
                self.workers[worker_id] = asyncio.create_task(
                    self.run(worker_id), name=f"Step.run[{self.id}#{worker_id}]"
                )
            else:
                logger.debug(f"worker {worker_id} in step {self.id} is already running")

    def add_done_callback(self, callback: Callable[[List[str], List[Result]], None]):
        self.done_callback = callback

    def __or__(self, other: Step):
        return self.append(other)

    def append(self, next_step: Step):
        self.next_step = next_step
        self.next_step.add_done_callback(self.done)
        return self.next_step

    async def process(self, messages: List[Dict[str, Any]]):
        """Accepts a batch for processing.

        Backpressure is provided by the bounded queue (maxsize=1): the caller
        blocks until a worker drains the previous batch. Once shutdown has
        started, new batches are rejected so no records can be queued behind a
        stopping pipeline.
        """
        if self._closing or self._stopped:
            raise RuntimeError(f"step {self.id} is shutting down; no new batches accepted")

        if not self.initialized:
            await self.start_pool()
            self.initialized = True

        assert self.queue is not None
        msg_ids = [x[Block.MSG_ID_FIELD] for x in messages]
        self.active_entries.update(msg_ids)
        try:
            await self.queue.put(messages)
        except BaseException:
            # If the enqueue wait is cancelled (external cancellation) or fails,
            # the batch was not queued; remove its tracking ids so a later
            # join()/shutdown() cannot wait on phantom records.
            self.active_entries.difference_update(msg_ids)
            raise

    async def run(self, worker_id: int):
        assert self.queue is not None
        while True:
            entry = await self.queue.get()
            logger.debug(f"{self.id}-{worker_id} processing {[i[Block.MSG_ID_FIELD] for i in entry]}")
            try:
                processed_entries, filtered_entries, rejected_entries = await self.block.run(entry)

                prometheus.processed_entries.labels(step=self.id).inc(len(processed_entries))
                prometheus.filtered_records.labels(step=self.id).inc(len(filtered_entries))
                prometheus.rejected_records.labels(step=self.id).inc(len(rejected_entries))

                # handle filtered. anything not processed or rejected
                logger.debug(
                    f"filtered entries: {filtered_entries}, processed entries: {processed_entries}, rejected entries: {rejected_entries}")
                if filtered_entries:
                    # ack the filtered entries
                    self.done([row.payload[Block.MSG_ID_FIELD] for row in filtered_entries],
                              [Result(Status.FILTERED)] * len(filtered_entries))

                # handle rejected
                if rejected_entries:
                    # ack the rejected entries
                    self.done([row.payload[Block.MSG_ID_FIELD] for row in rejected_entries], rejected_entries)

                if processed_entries:
                    # check if we have a next step
                    if self.next_step:
                        # process downstream
                        await self.next_step.process([result.payload for result in processed_entries])
                    else:
                        # we are a last channel, propagate the ack upstream
                        # TODO: verify that all entries have a msg id otherwise raise consistency error
                        self.done([row.payload[Block.MSG_ID_FIELD] for row in processed_entries], processed_entries)

            except asyncio.CancelledError:
                # Shutdown/cancellation: do NOT synthesize rejection receipts
                # for a batch that may be partially processed; let the task end
                # and the lifecycle coordinator reap/reset tracking.
                raise
            except Exception as e:
                # we caught an exception. the entire batch is considered rejected
                logger.exception(e)
                # verify that all messages still have a msg_id property
                # if next(filter(lambda x: not Block.MSG_ID_FIELD in x,entry),None) is not None
                self.done([x[Block.MSG_ID_FIELD] for x in entry], [
                          Result(Status.REJECTED, f"Error in step {self.id}: {repr(e)}")] * len(entry))
            finally:
                self.queue.task_done()
            logger.debug(f"{self.id}-{worker_id} done processing {entry}")

    def done(self, msg_ids: List[str], results: List[Result]):
        logger.debug(f"{self.id} acking {msg_ids}")
        self.active_entries.difference_update(msg_ids)
        if self.done_callback is not None:
            self.done_callback(msg_ids, results)

    async def join(self):
        # wait for all active entries to be receipted (the callback chain from
        # the terminal step removes ids from every upstream step's set).
        while len(self.active_entries) > 0:
            logger.debug(f"{self.id} waiting for dangling messages: {self.active_entries}")
            await asyncio.sleep(JOIN_POLL_SECONDS)

    async def _cancel_workers(self):
        """Cancels all pool workers and waits for them to actually exit."""
        workers = [worker for worker in self.workers if worker is not None]
        for worker in workers:
            if not worker.done():
                worker.cancel()

        # StepBuffer owns a flush timer task that is not part of the worker
        # pool; reap it too so long-running buffered jobs do not leak tasks.
        timer = getattr(self, "timer", None)
        if isinstance(timer, Task) and not timer.done():
            timer.cancel()
            workers.append(timer)

        if not workers:
            return
        try:
            await asyncio.wait_for(
                asyncio.gather(*workers, return_exceptions=True),
                timeout=WORKER_CANCEL_TIMEOUT_SECONDS,
            )
        except asyncio.TimeoutError:
            logger.warning(
                f"step {self.id}: {len(workers)} worker(s) did not exit within "
                f"{WORKER_CANCEL_TIMEOUT_SECONDS}s after cancellation"
            )

    async def stop(self, *, force: bool = False):
        """Stops the step and (recursively) its downstream chain.

        Graceful mode (``force=False``): marks the step closing, waits for all
        tracked records to be receipted, releases the block's resources, stops
        the downstream chain, then cancels and reaps the idle workers.

        Force mode (``force=True``, used after external cancellation): skips
        the drain, clears stranded tracking ids, and cancels/reaps workers so
        no task survives. Safe to call repeatedly; subsequent calls are no-ops.
        """
        if self._stopped:
            return

        self._closing = True

        if force:
            # Cancellation may have stranded ids for batches whose enqueue was
            # interrupted; drop them so later join()/shutdown() cannot hang.
            self.active_entries.clear()
        else:
            # Wait for in-flight records to complete and be receipted before
            # releasing anything.
            await self.join()

        # Stop downstream first so the terminal stage releases its resources
        # before upstream workers are torn down.
        if self.next_step is not None:
            await self.next_step.stop(force=force)

        # stop the block and release its connections/resources
        if self.block:
            with contextlib.suppress(Exception):
                self.block.stop()

        # stop all workers in the pool and wait for their termination
        await self._cancel_workers()

        self._stopped = True
        logger.debug(f"step {self.id} stopped (force={force})")
