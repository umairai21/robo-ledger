import logging
import os

import redis
from django.conf import settings
from django.core.management.base import BaseCommand
from django.db import close_old_connections

from messaging.outbox import publish_batch
from messaging.worker import Stopper, heartbeat

log = logging.getLogger(__name__)


class Command(BaseCommand):
    help = "Relay unpublished outbox events to the Redis Stream (at-least-once)."

    def add_arguments(self, parser) -> None:
        parser.add_argument("--batch-size", type=int, default=100)
        parser.add_argument(
            "--poll-interval",
            type=float,
            default=float(os.environ.get("OUTBOX_POLL_INTERVAL", "0.5")),
        )

    def handle(self, *args, batch_size: int, poll_interval: float, **options) -> None:
        client = redis.Redis.from_url(
            settings.REDIS_URL, decode_responses=True, socket_timeout=5, socket_connect_timeout=5
        )
        stopper = Stopper()
        backoff = poll_interval
        log.info("outbox relay started")
        while not stopper.stopped:
            heartbeat()
            try:
                close_old_connections()
                sent = publish_batch(client, limit=batch_size)
                backoff = poll_interval
            except Exception:
                log.exception("outbox relay failed; retrying")
                backoff = min(backoff * 2, 10.0)
                stopper.sleep(backoff)
                continue
            if sent < batch_size:  # drained: wait; otherwise go straight for the next batch
                stopper.sleep(poll_interval)
        log.info("outbox relay stopped")
