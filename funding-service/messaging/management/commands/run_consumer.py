import logging
import os
import socket

import redis
from django.conf import settings
from django.core.management.base import BaseCommand
from django.db import close_old_connections

from messaging.consumer import GROUP, consume_once, ensure_group
from messaging.worker import Stopper, env_duration, heartbeat

log = logging.getLogger(__name__)


class Command(BaseCommand):
    help = "Consume OrderFilled events from the Redis Stream and post trades to the ledger."

    def add_arguments(self, parser) -> None:
        parser.add_argument(
            "--consumer-name",
            default=os.environ.get("CONSUMER_NAME", f"funding-{socket.gethostname()}"),
        )
        parser.add_argument(
            "--reclaim-idle-ms",
            type=int,
            default=int(env_duration("CONSUMER_RECLAIM_IDLE", "30s") * 1000),
        )

    def handle(self, *args, consumer_name: str, reclaim_idle_ms: int, **options) -> None:
        client = redis.Redis.from_url(
            settings.REDIS_URL, decode_responses=True, socket_timeout=10, socket_connect_timeout=5
        )
        stopper = Stopper()
        backoff = 0.5
        group_ready = False
        log.info("consumer %s started (group %s)", consumer_name, GROUP)
        while not stopper.stopped:
            heartbeat()
            try:
                if not group_ready:
                    ensure_group(client, settings.EVENTS_STREAM, GROUP)
                    group_ready = True
                close_old_connections()
                consume_once(client, consumer=consumer_name, reclaim_idle_ms=reclaim_idle_ms)
                backoff = 0.5
            except Exception as exc:
                if "NOGROUP" in str(exc):  # Redis lost its data: recreate the group
                    group_ready = False
                log.exception("consume failed; retrying in %.1fs", backoff)
                stopper.sleep(backoff)
                backoff = min(backoff * 2, 10.0)
        log.info("consumer stopped")
