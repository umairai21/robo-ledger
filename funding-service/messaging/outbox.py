"""Transactional-outbox relay: Postgres `OutboxEvent` rows -> Redis Stream `events`."""

import logging
from typing import Protocol

from django.conf import settings
from django.db import connection, transaction
from django.utils import timezone

from ledger.models import OutboxEvent

from .envelope import to_stream_fields

log = logging.getLogger(__name__)


class StreamWriter(Protocol):
    def xadd(self, name: str, fields: dict[str, str]) -> object: ...


def publish_batch(client: StreamWriter, *, limit: int = 100, stream: str | None = None) -> int:
    """Publish up to `limit` unpublished events, oldest first. Returns how many were sent.

    Rows are locked with FOR UPDATE SKIP LOCKED, so several relays can run side by side
    without sending the same row concurrently. XADD happens before the commit that sets
    published_at: a crash in between re-sends the row on the next run (at-least-once),
    it never loses it. Consumers dedupe by event_id.
    """
    stream = stream or settings.EVENTS_STREAM
    skip_locked = connection.features.has_select_for_update_skip_locked
    with transaction.atomic():
        rows = list(
            OutboxEvent.objects.select_for_update(skip_locked=skip_locked)
            .filter(published_at__isnull=True)
            .order_by("created_at")[:limit]
        )
        for row in rows:
            client.xadd(stream, to_stream_fields(row))
        if rows:
            OutboxEvent.objects.filter(id__in=[r.id for r in rows]).update(
                published_at=timezone.now()
            )
    if rows:
        log.info("published outbox events", extra={"count": len(rows)})
    return len(rows)
