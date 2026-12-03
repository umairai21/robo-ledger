"""Shared plumbing for long-running worker commands: signals, heartbeat, backoff."""

import logging
import os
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
