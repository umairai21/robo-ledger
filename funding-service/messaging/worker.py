"""Shared plumbing for long-running worker commands: signals, heartbeat, backoff."""

import logging
import os
import re
import signal
import time
from pathlib import Path

log = logging.getLogger(__name__)

HEARTBEAT_FILE = Path(os.environ.get("WORKER_HEARTBEAT_FILE", "/tmp/worker-heartbeat"))


class Stopper:
    """Flips to stopped on SIGINT/SIGTERM so the loop finishes its current batch cleanly."""

    def __init__(self) -> None:
        self.stopped = False
        signal.signal(signal.SIGINT, self._stop)
        signal.signal(signal.SIGTERM, self._stop)

    def _stop(self, *_args: object) -> None:
        log.info("shutdown requested")
        self.stopped = True

    def sleep(self, seconds: float) -> None:
        deadline = time.monotonic() + seconds
        while not self.stopped and time.monotonic() < deadline:
            time.sleep(min(0.1, seconds))


def heartbeat() -> None:
    """Docker healthchecks look at this file's mtime."""
    try:
        HEARTBEAT_FILE.touch()
    except OSError:
        pass


_DURATION = re.compile(r"^\s*(\d+(?:\.\d+)?)\s*(ms|s|m)?\s*$")
_UNITS = {"ms": 0.001, "s": 1.0, "m": 60.0, None: 1.0}


def parse_duration(raw: str) -> float:
    """Seconds from "500ms", "2s", "1m" or a bare number of seconds - the same .env values
    the Go service reads with time.ParseDuration."""
    match = _DURATION.match(raw)
    if not match:
        raise ValueError(f"invalid duration {raw!r} (use e.g. 500ms, 2s, 1m)")
    return float(match.group(1)) * _UNITS[match.group(2)]


def env_duration(key: str, default: str) -> float:
    return parse_duration(os.environ.get(key) or default)
