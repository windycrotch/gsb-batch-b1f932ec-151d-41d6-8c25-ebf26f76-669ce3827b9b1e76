"""Verifies datayoga.__main__.run_job_with_signals signal lifecycle.

Real OS signal delivery is platform-fiddly on Windows, so we capture the
handlers the helper installs (via a signal.signal wrapper) and invoke them from
a watchdog thread exactly as a signal delivery would. Two scenarios:

  graceful : one signal -> job drains in-flight batches and helper returns 0
  force    : two signals -> second triggers hard cancel -> SystemExit(130)
"""
from __future__ import annotations

import asyncio
import os
import signal
import sys
import threading
import time

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(REPO_ROOT, "core", "src"))
sys.path.insert(0, os.path.join(REPO_ROOT, "cli", "src"))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import datayoga.__main__ as climain  # noqa: E402
from fakes import ScriptedBlock, build_job  # noqa: E402
from test_lifecycle import InfiniteSource  # noqa: E402


def _capture_handlers():
    captured = {}
    real_signal = signal.signal

    def wrapped(sig, handler):
        captured[sig] = handler
        return real_signal(sig, handler)

    signal.signal = wrapped  # type: ignore[assignment]
    return captured, real_signal


def run_graceful() -> int:
    captured, real_signal = _capture_handlers()
    source = InfiniteSource({"batch_size": 10})
    block = ScriptedBlock()
    job = build_job(source, [block])

    def watchdog():
        time.sleep(0.4)
        handler = captured.get(signal.SIGINT)
        assert handler is not None, "SIGINT handler was not installed"
        handler(signal.SIGINT, None)  # simulate first Ctrl+C / SIGTERM

    t = threading.Thread(target=watchdog, daemon=True)
    t.start()
    start = time.perf_counter()
    climain.run_job_with_signals(job)
    elapsed = time.perf_counter() - start
    t.join(timeout=2)

    acked = source.all_acked_ids()
    print(f"[graceful] helper returned in {elapsed:.2f}s; acked={len(acked)} "
          f"unique={len(set(acked))}; block.stopped={block.stopped}; "
          f"source.cleaned_up={source.cleaned_up}")
    assert elapsed < 15, "graceful shutdown hung"
    assert len(acked) > 0 and len(acked) == len(set(acked))
    assert block.stopped and source.cleaned_up
    signal.signal = real_signal  # type: ignore[assignment]
    print("[graceful] PASS")
    return 0


def run_force() -> int:
    captured, real_signal = _capture_handlers()
    source = InfiniteSource({"batch_size": 10})
    # Park the first in-flight batch on a gate that is never opened, so the
    # graceful drain requested by signal #1 is still blocked when signal #2
    # arrives and forces cancellation.
    stuck_gate = asyncio.Event()
    block = ScriptedBlock(gate=stuck_gate)
    job = build_job(source, [block])

    def watchdog():
        time.sleep(0.3)
        captured[signal.SIGINT](signal.SIGINT, None)  # first: graceful request
        time.sleep(0.2)
        captured[signal.SIGINT](signal.SIGINT, None)  # second: force cancel

    t = threading.Thread(target=watchdog, daemon=True)
    t.start()
    try:
        climain.run_job_with_signals(job)
    except SystemExit as e:
        code = e.code
        print(f"[force] helper raised SystemExit({code})")
        assert code == 130, f"expected exit 130, got {code}"
    else:
        raise AssertionError("expected SystemExit(130) on repeated signal")
    finally:
        t.join(timeout=2)
        signal.signal = real_signal  # type: ignore[assignment]

    time.sleep(0.2)
    print(f"[force] source.cleaned_up={source.cleaned_up}; "
          f"block.stopped={block.stopped}; acked={len(source.all_acked_ids())}")
    assert source.cleaned_up, "source read side was not cleaned up on force cancel"
    print("[force] PASS")
    return 0


if __name__ == "__main__":
    rc = 0
    try:
        rc |= run_graceful()
        rc |= run_force()
    except Exception as e:
        print(f"VERIFY FAILED: {type(e).__name__}: {e}")
        raise
    print("CLI SIGNAL HELPER VERIFICATION OK")
    raise SystemExit(rc)
