"""Wire format for the `events` Redis Stream. See docs/events.md."""

import json
from datetime import UTC
from typing import Any

from ledger.models import OutboxEvent


def iso_utc(dt) -> str:
    return dt.astimezone(UTC).isoformat().replace("+00:00", "Z")


def to_stream_fields(event: OutboxEvent) -> dict[str, str]:
    body: dict[str, Any] = {
        "occurred_at": iso_utc(event.created_at),
        **event.payload,
        "event_id": str(event.id),
        "event_type": event.event_type,
    }
    return {
        "event_id": str(event.id),
        "event_type": event.event_type,
        "payload": json.dumps(body, separators=(",", ":"), sort_keys=True),
    }


def parse_stream_fields(fields: dict[str, str]) -> dict[str, Any]:
    """Return the event body. Raises ValueError on a malformed entry."""
    try:
        body = json.loads(fields["payload"])
    except (KeyError, TypeError, json.JSONDecodeError) as exc:
        raise ValueError(f"malformed stream entry: {exc}") from exc
    if not isinstance(body, dict) or "event_id" not in body or "event_type" not in body:
        raise ValueError("payload is missing event_id/event_type")
    return body
