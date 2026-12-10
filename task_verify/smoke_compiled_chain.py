"""End-to-end smoke test: compile the shipped stdin_to_stdout job YAML with
the real block classes (add_field/jmespath, filter/sql, map/sql, std.write)
and drive it through the hardened Job.run using an in-memory fake source.

This proves the lifecycle changes work with schema-compiled production blocks,
not only with the task fakes.
"""
from __future__ import annotations

import asyncio
import contextlib
import io
import os
import sys

import yaml

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(REPO_ROOT, "core", "src"))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from fakes import ScriptedSource, make_record  # noqa: E402
from datayoga_core import compile as dy_compile  # noqa: E402
from datayoga_core.context import Context  # noqa: E402


JOB_FILE = os.path.join(
    REPO_ROOT, "integration-tests", "resources", "jobs", "tests", "stdin_to_stdout.dy.yaml"
)
CONN_FILE = os.path.join(
    REPO_ROOT, "integration-tests", "resources", "connections.dy.yaml"
)


async def main() -> int:
    with open(JOB_FILE, encoding="utf-8") as f:
        job_settings = yaml.safe_load(f)
    with open(CONN_FILE, encoding="utf-8") as f:
        connections = yaml.safe_load(f)

    job = dy_compile(job_settings)

    # Replace the std.read producer with a deterministic in-memory source
    # carrying the exact record from integration-tests/test_stdin_to_stdout.py.
    raw = {
        "id": 121,
        "fname": "joe",
        "lname": "shmoe",
        "country_code": "US",
        "country_name": "united states",
        "gender": "M",
    }
    source = ScriptedSource({"batch_size": 1000}, chunks=[[make_record(0, **raw)]])
    job.producer = source

    context = Context({
        "connections": connections,
        "data_path": os.path.join(REPO_ROOT, "integration-tests", "resources", "data"),
        "job_name": "tests.stdin_to_stdout",
    })
    job.init(context)

    output = io.StringIO()
    with contextlib.redirect_stdout(output):
        await job.run()

    printed = output.getvalue().strip().splitlines()
    print("stdout blocks:")
    for line in printed:
        print(" ", line)

    assert len(printed) == 1, f"expected exactly one output line, got {printed}"
    import json
    result = json.loads(printed[0])
    expected = {
        "id": 121,
        "full_name": "Joe Shmoe",
        "country": "US - UNITED STATES",
        "gender": "M",
    }
    assert result == expected, f"mismatch:\n got={result}\n exp={expected}"

    # The source (stand-in for std.read) must have acked exactly once.
    assert source.all_acked_ids() == [make_record(0)["__$$msg_id"]]
    print("SMOKE OK: real compiled chain produced the expected record and acked once")
    return 0


if __name__ == "__main__":
    raise SystemExit(asyncio.run(main()))
