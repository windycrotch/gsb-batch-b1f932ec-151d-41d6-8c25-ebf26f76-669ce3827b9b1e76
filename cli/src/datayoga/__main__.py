#!/usr/bin/env python

import asyncio
import logging
import os
import shutil
import signal
import sys
from contextlib import suppress
from os import path
from pathlib import Path
from typing import Optional

import click
import datayoga_core as dy
import jsonschema
from datayoga_core import prometheus, utils
from datayoga_core.connection import Connection

from datayoga import cli_helpers

CONTEXT_SETTINGS = dict(max_content_width=120)
LOG_LEVEL_OPTION = [click.option(
    "--loglevel", '-log-level', type=click.Choice(
        ["DEBUG", "INFO", "WARN", "ERROR", "CRITICAL"],
        case_sensitive=False),
    default="INFO", show_default=True)]

logger = logging.getLogger("dy")

# create console handler with a higher log level
ch = logging.StreamHandler()
ch.setFormatter(cli_helpers.CustomFormatter())
logger.addHandler(ch)


def get_dy_distribution() -> str:
    """Get the installed version of datayoga package.

    Attempts to retrieve version using importlib.metadata (Python 3.8+),
    falling back to pkg_resources for earlier versions. Returns '0.0.0'
    if the package is not found.

    Returns:
        str: The version string of datayoga package, or '0.0.0' if not found.
    """
    try:
        from importlib import metadata
        return metadata.version("datayoga")
    except (ImportError, Exception):
        try:
            import pkg_resources
            return pkg_resources.get_distribution("datayoga").version
        except pkg_resources.DistributionNotFound:
            return "0.0.0"


@click.group(name="datayoga", help="DataYoga command line tool")
@click.version_option(get_dy_distribution())
def cli():
    pass


@cli.command(name="init", help="Scaffolds a new folder with sample configuration files")
@click.argument("project_name")
@cli_helpers.add_options(LOG_LEVEL_OPTION)
def init(
    project_name: str,
    loglevel: str
):
    set_logging_level(loglevel)

    try:
        if os.path.exists(project_name):
            raise ValueError(f"{project_name} is already exists")

        logger.debug(f"Creating {project_name} directory")
        shutil.copytree(utils.get_resource_path("scaffold"), project_name)

        # Explicitly set permissions for created files and directories, because in some cases this may not be correct.
        for root, dirs, files in os.walk(project_name):
            for paths, permissions in ((files, "644"), (dirs, "755")):
                for path in paths:
                    os.chmod(os.path.join(root, path), int(permissions, 8))

        print(f"Initialized {project_name} successfully")
    except Exception as e:
        cli_helpers.handle_critical(logger, f"Error while initializing {project_name}", e)


@cli.command(name="validate", help="Validates a job in dry run mode")
@cli_helpers.add_options(LOG_LEVEL_OPTION)
def validate(
    loglevel: str
):
    set_logging_level(loglevel)


@cli.command(name="run", help="Runs a job", context_settings=CONTEXT_SETTINGS)
@click.argument("job_name")
@click.option('--dir', 'directory', help="DataYoga directory", default=".", show_default=True)
@click.option('--exporter-port', help="Enables Prometheus exporter on specified port", type=int)
@cli_helpers.add_options(LOG_LEVEL_OPTION)
def run(
    job_name: str,
    directory: str,
    exporter_port: Optional[int],
    loglevel: str
):
    set_logging_level(loglevel)

    logger.info("Runner started...")

    # validate the connections
    connections_file = path.join(directory, "connections.dy.yaml")
    try:
        connections = utils.read_yaml(connections_file)
        logger.debug(f"connections: {connections}")
        connections_schema = Connection.get_json_schema()
        logger.debug(f"connections_schema: {connections_schema}")
        jsonschema.validate(instance=connections, schema=connections_schema)
    except jsonschema.exceptions.ValidationError as schema_error:
        # print a validation message with the source lines
        cli_helpers.pprint_yaml_validation_error(connections_file, schema_error, logger)
        sys.exit(1)

    # validate the job
    job_file = path.join(directory, "jobs", job_name.replace(".", os.sep) + ".dy.yaml")
    try:
        job_settings = utils.read_yaml(job_file)
        logger.debug(f"job_settings: {job_settings}")

        context = dy.Context({
            "connections": connections,
            "data_path": path.join(directory, "data"),
            "job_name": Path(job_file).stem
        })

        job = dy.compile(job_settings)

        if exporter_port:
            prometheus.start(exporter_port)
            logger.info(f"Prometheus exporter started on port {exporter_port}")

        producer = job.producer
        logger.info(f"Producing from {producer.__module__}")
        job.init(context)
        run_job_with_signals(job)
    except jsonschema.exceptions.ValidationError as schema_error:
        # print a validation message with the source lines
        cli_helpers.pprint_yaml_validation_error(job_file, schema_error, logger)
    except Exception as e:
        cli_helpers.handle_critical(logger, "Error while running a job", e)


def run_job_with_signals(job: "dy.Job") -> None:
    """Runs a compiled job with process-level lifecycle handling.

    The first SIGINT/SIGTERM requests a *graceful* shutdown through the job's
    lifecycle coordinator: the read loop stops pulling, in-flight batches are
    processed and receipted, and resources are released before the process
    exits. A second signal forces cancellation, which propagates into the
    source read side and reaps every pipeline task.

    Normal end-of-stream and source failures are handled inside ``Job.run``
    (source errors drain already-read records first and are then re-raised to
    the caller's error handler).
    """
    loop = asyncio.new_event_loop()
    asyncio.set_event_loop(loop)
    job_task = loop.create_task(job.run(), name="datayoga-job")
    signal_count = {"n": 0}

    def _handle_signal(signum, _frame):
        signal_count["n"] += 1
        if signal_count["n"] == 1:
            logger.info(
                f"Received signal {signum}; gracefully draining in-flight records "
                f"(send the signal again to force cancellation)"
            )
            loop.call_soon_threadsafe(job.request_shutdown)
        else:
            logger.warning(f"Received signal {signum} again; forcing job cancellation")
            loop.call_soon_threadsafe(job.request_cancel)

    installed = []
    for sig_name in ("SIGINT", "SIGTERM"):
        sig = getattr(signal, sig_name, None)
        if sig is None:
            continue
        try:
            previous_handler = signal.signal(sig, _handle_signal)
            installed.append((sig, previous_handler))
        except (ValueError, OSError):
            # signal.signal is only allowed in the main thread; best effort.
            logger.debug(f"Could not install handler for {sig_name}")

    try:
        loop.run_until_complete(job_task)
    except asyncio.CancelledError:
        # Reached via the second-signal force-cancel path; Job.run has already
        # performed its force teardown and re-raised the cancellation.
        logger.error("Job run was cancelled")
        raise SystemExit(130)
    finally:
        for sig, previous_handler in installed:
            try:
                signal.signal(sig, previous_handler)
            except (ValueError, OSError):
                pass
        # Defensive: reap any tasks the job coordinator might have left.
        if not loop.is_closed():
            pending = [task for task in asyncio.all_tasks(loop) if not task.done()]
            for task in pending:
                task.cancel()
            if pending:
                with suppress(Exception):
                    loop.run_until_complete(
                        asyncio.gather(*pending, return_exceptions=True)
                    )
            loop.close()


@cli.command(name="test", help="Unit test one or more job using data test definitions")
@cli_helpers.add_options(LOG_LEVEL_OPTION)
def test(
    loglevel: str
):
    set_logging_level(loglevel)


@cli.command(name="status", help="Displays status and statistics of running and completed jobs")
@cli_helpers.add_options(LOG_LEVEL_OPTION)
def status(
    loglevel: str
):
    set_logging_level(loglevel)


@cli.command(name="stop", help="Stops a job")
@cli_helpers.add_options(LOG_LEVEL_OPTION)
def stop(
    loglevel: str
):
    set_logging_level(loglevel)


@cli.command(name="start", help="Starts a job")
@cli_helpers.add_options(LOG_LEVEL_OPTION)
def start(
    loglevel: str
):
    set_logging_level(loglevel)


@cli.command(name="preview", help="Previews a job using sample data")
@cli_helpers.add_options(LOG_LEVEL_OPTION)
def trace(
    loglevel: str
):
    set_logging_level(loglevel)


def set_logging_level(loglevel: str):
    """Sets logger's log level

    Args:
        loglevel(str): log level
    """
    logger.setLevel(loglevel.upper())
    ch.setLevel(loglevel.upper())


def main():
    cli()


if __name__ == "__main__":
    cli()
