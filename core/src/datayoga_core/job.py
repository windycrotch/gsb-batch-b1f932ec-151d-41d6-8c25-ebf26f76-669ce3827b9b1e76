from __future__ import annotations

import asyncio
import logging
import marshal
import os
import sys
from contextlib import suppress
from enum import Enum, unique
from pathlib import Path
from typing import Any, Dict, List, Optional

import jsonschema
from datayoga_core import blocks, prometheus, utils
from datayoga_core.block import Block
from datayoga_core.context import Context
from datayoga_core.producer import Producer
from datayoga_core.result import JobResult, Result, Status
from datayoga_core.step import Step

logger = logging.getLogger("dy")


@unique
class ErrorHandling(str, Enum):
    ABORT = "abort"
    IGNORE = "ignore"


class Job:
    """Job.

    Attributes:
        steps List[Block]: List of steps.
    """

    def __init__(self, steps: Optional[List[Step]] = None, producer: Optional[Producer] = None,
                 error_handling: Optional[ErrorHandling] = None):
        """Constructs a job and its blocks.

        Args:
            steps (List[Dict[str, Any]]): Job steps.
            producer (Optional[Producer]): Block to be used as a producer.
            error_handling (Optional[ErrorHandling]): error handling strategy.
        """
        self.producer = producer
        self.steps = steps
        self.error_handling = error_handling if error_handling else ErrorHandling.IGNORE
        self.initialized = False
        self.root = None

        # Lifecycle coordination state (asyncio primitives are created lazily
        # inside the running loop so a Job can be compiled outside one).
        self._lifecycle_lock: Optional[asyncio.Lock] = None
        self._stop_event: Optional[asyncio.Event] = None
        self._run_task: Optional[asyncio.Task] = None
        self._producer_gen: Optional[Any] = None
        self._teardown_done = False

    def init(self, context: Optional[Context] = None):
        # open any connections or setup needed
        self.context = context

        if self.steps is not None and len(self.steps) > 0:
            # set the first step as root
            self.root = self.steps[0]
            self.root.init(context)
            self.root.add_done_callback(self.handle_results)
            last_step = self.root

            # create the step sequence
            for step in self.steps[1:]:
                step.init(context)

                last_step = last_step.append(step)

        if self.producer:
            self.producer.init(context)

        self.initialized = True

    def transform(self, data: List[Dict[str, Any]], deepcopy: bool = True) -> JobResult:
        """Transforms data.

        Args:
            data (List[Dict[str, Any]]): Data.
            deepcopy (bool): If set to True, performs a deepcopy before modifying records;
                             otherwise, it modifies them in place. This can affect performance.

        Returns:
            JobResult: Job result.
        """
        if not self.initialized:
            logger.debug("job has not been initialized yet, initializing...")
            self.init()
        # use marshal. faster than deepcopy
        transformed_data = marshal.loads(marshal.dumps(data)) if deepcopy else data

        result = JobResult()
        # create an event loop for the duration of the transformation
        loop = asyncio.new_event_loop()

        try:
            for step in self.steps:
                try:
                    if len(transformed_data) == 0:
                        # in case all records have been filtered, stop sending
                        break
                    processed, filtered, rejected = loop.run_until_complete(step.block.run(transformed_data))
                    result.filtered.extend(filtered)
                    result.rejected.extend(rejected)
                    transformed_data = [result.payload for result in processed]
                except ConnectionError as e:
                    # connection errors are thrown back to the caller to handle
                    raise e
                except Exception as e:
                    # other exceptions are rejected
                    logger.error(f"Error while transforming data: {e}")
                    result.rejected.extend(
                        [Result(Status.REJECTED, payload=row, message=f"{e}") for row in transformed_data])
                    return result

            # the processed records are those that make it to the end
            result.processed = [Result(Status.SUCCESS, payload=row) for row in transformed_data]
        finally:
            # close the event loop
            with suppress(NotImplementedError):
                # for pyodide. doesn't implement loop.close, ignore
                loop.close()

        return result

    async def async_transform(self, data: List[Dict[str, Any]], deepcopy: bool = True) -> JobResult:
        """Transforms data (async version).

        Args:
            data (List[Dict[str, Any]]): Data.
            deepcopy (bool): If set to True, performs a deepcopy before modifying records;
                             otherwise, it modifies them in place. This can affect performance.

        Returns:
            JobResult: Job result.
        """
        if not self.initialized:
            logger.debug("job has not been initialized yet, initializing...")
            self.init()
        # use marshal. faster than deepcopy
        transformed_data = marshal.loads(marshal.dumps(data)) if deepcopy else data

        result = JobResult()

        for step in self.steps:
            try:
                if len(transformed_data) == 0:
                    # in case all records have been filtered, stop sending
                    break
                processed, filtered, rejected = await step.block.run(transformed_data)
                result.filtered.extend(filtered)
                result.rejected.extend(rejected)
                transformed_data = [result.payload for result in processed]
            except ConnectionError as e:
                # connection errors are thrown back to the caller to handle
                raise e
            except Exception as e:
                # other exceptions are rejected
                logger.error(f"Error while transforming data: {e}")
                result.rejected.extend(
                    [Result(Status.REJECTED, payload=row, message=f"{e}") for row in transformed_data])
                return result

        # the processed records are those that make it to the end
        result.processed = [Result(Status.SUCCESS, payload=row) for row in transformed_data]

        return result

    def _ensure_lifecycle_primitives(self):
        """Creates loop-bound asyncio primitives on first use inside a loop."""
        if self._lifecycle_lock is None:
            self._lifecycle_lock = asyncio.Lock()
        if self._stop_event is None:
            self._stop_event = asyncio.Event()

    async def run(self):
        """Runs the read -> batch -> process -> ack pipeline to completion.

        Lifecycle guarantees:

        * Clean end-of-stream (or a graceful ``shutdown()`` request): every
          batch, including a sub-batch tail, is processed and receipted before
          resources are released; ``run()`` returns normally.
        * Source failure: the error is held until all batches already read from
          the source have traversed the processing chain and been receipted;
          only then is the original error re-raised so the job fails loudly.
        * External cancellation (the ``run`` task is cancelled): the
          cancellation is propagated into the producer generator (and through
          its pump into the source read side), all pipeline worker tasks are
          cancelled and reaped, and source/block resources are released. The
          cancellation is then re-raised. Repeated cancellation and a later
          ``shutdown()`` both return/clean up cleanly.
        """
        self._ensure_lifecycle_primitives()
        if not self.initialized:
            logger.debug("job has not been initialized yet, initializing...")
            self.init()
        self._run_task = asyncio.current_task()
        self._teardown_done = False

        producer_gen = None
        try:
            producer_gen = self.producer.produce()
            self._producer_gen = producer_gen

            while True:
                try:
                    records = await self._next_batch(producer_gen)
                except StopAsyncIteration:
                    # Source reached end-of-stream.
                    break

                if records is None:
                    # A graceful shutdown was requested while blocked reading;
                    # stop pulling and drain what is already in the pipeline.
                    break

                prometheus.incoming_records.inc(len(records))
                logger.debug(f"Retrieved records:\n\t{records}")
                await self.root.process(records)

            # Normal EOS or graceful-stop break: drain in-flight records and
            # release resources. Idempotent if shutdown() already ran.
            await self.shutdown()

        except asyncio.CancelledError:
            # External cancellation: penetrate to the read side and reap every
            # pipeline task, tolerating repeated cancellation during cleanup.
            await self._force_teardown_despite_repeated_cancel(producer_gen)
            raise
        except Exception as exc:
            # Source error (or a processing failure): first deliver everything
            # already read, then fail with the original error.
            logger.error(f"Job failed: {repr(exc)}; draining already-read records before exiting")
            try:
                await self._graceful_teardown()
            except BaseException:
                # Cancellation/error interrupted the drain: force cleanup in a
                # cancellation-resistant way before propagating the failure.
                await self._force_teardown_despite_repeated_cancel(producer_gen)
                raise
            raise
        finally:
            self._producer_gen = None

    async def _next_batch(self, producer_gen):
        """Pulls the next batch from the producer.

        The ``__anext__`` drive runs in a child task so a graceful shutdown
        request can interrupt a read blocked inside the source. Cancelling that
        drive propagates cancellation into the producer's pump and the source
        generator, running their cleanup. Returns ``None`` when a graceful
        shutdown was requested and the next read was still pending.
        """
        assert self._stop_event is not None
        anext_task = asyncio.ensure_future(producer_gen.__anext__())
        stop_task = asyncio.ensure_future(self._stop_event.wait())
        try:
            await asyncio.wait(
                {anext_task, stop_task}, return_when=asyncio.FIRST_COMPLETED
            )
        except asyncio.CancelledError:
            # The run task itself was cancelled: stop both helper drives and
            # let the outer handler perform the full force teardown.
            anext_task.cancel()
            stop_task.cancel()
            await asyncio.gather(anext_task, stop_task, return_exceptions=True)
            raise

        # A produced batch always wins over a concurrent stop request so no
        # already-read record is dropped.
        if anext_task.done():
            stop_task.cancel()
            with suppress(asyncio.CancelledError, Exception):
                await stop_task
            if anext_task.cancelled():
                raise asyncio.CancelledError
            # Retrieve the exception so it is not logged as "never retrieved".
            task_exc = anext_task.exception()
            if task_exc is not None:
                raise task_exc
            return anext_task.result()

        # The read is still pending and the stop event fired.
        anext_task.cancel()
        await asyncio.gather(anext_task, return_exceptions=True)
        stop_task.cancel()
        with suppress(asyncio.CancelledError, Exception):
            await stop_task
        return None

    def request_shutdown(self):
        """Requests a graceful shutdown of a running ``run()`` loop.

        Safe to call from another task or a signal handler scheduled on the
        loop. The loop stops pulling new batches, drains in-flight records and
        releases resources; ``run()`` then returns normally.
        """
        if self._stop_event is not None:
            self._stop_event.set()

    def request_cancel(self):
        """Hard-cancels the task executing ``run()`` (external cancellation)."""
        if self._run_task is not None and not self._run_task.done():
            self._run_task.cancel()

    async def shutdown(self):
        """Gracefully shuts the job down.

        Signals the read loop to stop accepting new batches, waits for all
        in-flight records to be processed and receipted, then releases the
        processing steps and the source. Idempotent: calling it after a
        completed/cancelled run returns immediately. May be called from the
        run task itself or from another task while ``run()`` is active.
        """
        if self._teardown_done:
            return

        self._ensure_lifecycle_primitives()
        self.request_shutdown()

        current_task = asyncio.current_task()
        run_task = self._run_task
        if run_task is not None and run_task is not current_task and not run_task.done():
            # An external caller asks for shutdown while run() is active. The
            # run loop observes the stop event and performs the coordinated
            # drain/teardown; wait for it (never propagate its outcome to the
            # shutdown caller), then make sure teardown completed.
            await asyncio.gather(run_task, return_exceptions=True)
            await self._graceful_teardown()
            return

        await self._graceful_teardown()

    async def _graceful_teardown(self):
        """Drain the chain and release all resources exactly once."""
        if self._teardown_done:
            return
        self._ensure_lifecycle_primitives()
        async with self._lifecycle_lock:
            if self._teardown_done:
                return
            logger.info("Shutting down job gracefully: draining in-flight records")

            # 1. Wait for every accepted record to traverse the chain and be
            #    receipted (root active entries are removed via the callback
            #    chain from the terminal step).
            if self.root is not None:
                await self.root.join()

            # 2. Stop the step chain: each step drains again, releases its
            #    block and cancels/reaps its workers. After this no new batch
            #    can be accepted (process() raises).
            if self.root is not None:
                await self.root.stop()

            # 3. Close the producer generator (reaps the pump and lets the
            #    source run its cleanup) and release source resources.
            producer_gen = self._producer_gen
            if producer_gen is not None:
                with suppress(asyncio.CancelledError, Exception):
                    await producer_gen.aclose()
            if self.producer is not None:
                with suppress(Exception):
                    self.producer.stop()

            self._teardown_done = True
            logger.info("Job shutdown complete")

    async def _force_teardown(self, producer_gen=None):
        """Abort-style teardown used after external cancellation.

        Cancels the producer drive so the signal reaches the source read side,
        force-stops the step workers (no drain), and releases resources.
        """
        if self._teardown_done:
            return
        self._ensure_lifecycle_primitives()
        async with self._lifecycle_lock:
            if self._teardown_done:
                return
            logger.warning("Force-stopping job after cancellation")

            gen = producer_gen if producer_gen is not None else self._producer_gen
            if gen is not None:
                # Throwing GeneratorExit into produce() runs its finally: the
                # pump task is cancelled and awaited, which cancels the source
                # read and runs the source generator's cleanup.
                with suppress(asyncio.CancelledError, Exception):
                    await gen.aclose()

            if self.root is not None:
                with suppress(asyncio.CancelledError, Exception):
                    await self.root.stop(force=True)

            if self.producer is not None:
                with suppress(Exception):
                    self.producer.stop()

            self._teardown_done = True

    async def _force_teardown_despite_repeated_cancel(self, producer_gen):
        """Runs force teardown in a detached task so a second cancellation of
        the run task cannot interrupt cleanup and leave orphan tasks behind."""
        cleanup_task = asyncio.create_task(
            self._force_teardown(producer_gen), name="Job.force_teardown"
        )
        while not cleanup_task.done():
            try:
                await asyncio.wait_for(asyncio.shield(cleanup_task), timeout=30.0)
            except asyncio.CancelledError:
                # Repeated external cancellation: keep waiting for cleanup to
                # finish instead of abandoning the pipeline tasks.
                continue
            except asyncio.TimeoutError:
                cleanup_task.cancel()
                with suppress(asyncio.CancelledError, Exception):
                    await cleanup_task
                break
        if not cleanup_task.cancelled():
            cleanup_exc = cleanup_task.exception()
            if cleanup_exc is not None:
                logger.error(f"Error during forced job teardown: {cleanup_exc!r}")

    def handle_results(self, msg_ids: List[str], results: List[Result]):
        if any(x.status == Status.REJECTED for x in results) and self.error_handling == ErrorHandling.ABORT:
            logger.critical("Aborting due to rejected record(s)")
            sys.exit(1)

        self.producer.ack(msg_ids)

    @staticmethod
    def validate(source: Dict[str, Any], whitelisted_blocks: Optional[List[str]] = None):
        jsonschema.validate(instance=source, schema=Job.get_json_schema(whitelisted_blocks))

    @staticmethod
    def compile(source: Dict[str, Any], whitelisted_blocks: Optional[List[str]] = None) -> Job:
        Job.validate(source, whitelisted_blocks=whitelisted_blocks)
        steps: List[Step] = []
        # parse the steps
        for step_definition in source.get("steps"):
            block_type = step_definition.get("uses")
            block: Block = Block.create(block_type, step_definition.get("with"))
            step: Step = Step(step_definition.get("id", block_type), block)
            steps.append(step)

        # parse the input
        input_block = None
        if source.get("input") is not None:
            input_definition = source.get("input")
            input_block = Block.create(input_definition.get("uses"), input_definition.get("with"))

        return Job(steps, input_block, source.get("error_handling"))

    @staticmethod
    def get_json_schema(whitelisted_blocks: Optional[List[str]] = None) -> Dict[str, Any]:
        """"Compiles a complete json schema of the job and all possible blocks"""
        # we traverse the json schemas directly instead of 'walk_packages'
        # to avoid importing all of the block classes
        blocks_dir = (os.path.join(utils.get_bundled_dir(), "blocks") if utils.is_bundled() else
                      os.path.dirname(os.path.realpath(blocks.__file__)))

        # First, collect all block types and their schema paths
        block_info = []
        for schema_path in Path(blocks_dir).rglob("**/block.schema.json"):
            block_type = os.path.relpath(
                os.path.dirname(schema_path),
                os.path.dirname(os.path.realpath(blocks.__file__))
            )
            block_type = block_type.replace(os.path.sep, ".")

            if not (whitelisted_blocks is not None and block_type not in whitelisted_blocks):
                block_info.append((block_type, schema_path))

        # Sort by block_type for deterministic output
        block_info.sort(key=lambda x: x[0])

        # Now build the sorted lists
        block_types = []
        block_schemas = []
        # Lazy import: schema_utils -> utils -> block creates a circular import at module load.
        from datayoga_core.schema_utils import resolve_refs
        for block_type, schema_path in block_info:
            block_types.append(block_type)
            # load schema file
            schema = resolve_refs(utils.read_json(f"{schema_path}"), schema_path=f"{schema_path}")
            # append to the array of allOf for the full schema
            # we use allOf for better error reporting
            block_schemas.append({
                "if": {
                    "properties": {
                        "uses": {
                            "description": "Block type",
                            "type": "string",
                            "const": block_type
                        },
                    },
                    "required": ["uses"]
                },
                "then": {
                    "properties": {
                        "with": schema,
                    }
                }
            })

        job_schema = utils.read_json(
            os.path.join(
                utils.get_bundled_dir() if utils.is_bundled() else os.path.dirname(os.path.realpath(__file__)),
                "resources", "schemas", "job.schema.json"))
        job_schema["definitions"]["block"] = {
            "type": "object",
            "properties": {
                "uses": {
                    "enum": block_types,
                }
            },
            "allOf": block_schemas
        }

        return job_schema
