"""funding-service's Redis Streams consumer (group `funding-svc`). See docs/events.md."""

import logging
import uuid
from collections.abc import Callable
from decimal import Decimal, InvalidOperation
from typing import Any

import redis
from django.conf import settings

from ledger.services import InvalidTrade, TradeFill, record_trade

from .envelope import parse_stream_fields

log = logging.getLogger(__name__)

GROUP = "funding-svc"
ORDER_FILLED = "OrderFilled"


class PoisonMessage(Exception):
    """The event can never be handled; ack it and log loudly instead of retrying forever."""


def parse_order_filled(body: dict[str, Any]) -> TradeFill:
    try:
        fill = TradeFill(
            order_id=str(uuid.UUID(body["order_id"])),
            user_id=str(uuid.UUID(body["user_id"])),
            ticker=str(body["ticker"]),
            side=str(body["side"]),
            quantity=Decimal(body["quantity"]),
            price_aed=Decimal(body["price_aed"]),
            notional_aed=Decimal(body["notional_aed"]),
            event_id=str(body.get("event_id", "")),
            filled_at=str(body.get("filled_at", "")),
        )
    except (KeyError, TypeError, ValueError, InvalidOperation) as exc:
        raise PoisonMessage(f"malformed OrderFilled: {exc!r}") from exc
    if not fill.ticker or not all(v.is_finite() for v in (fill.quantity, fill.notional_aed)):
        raise PoisonMessage("malformed OrderFilled: empty ticker or non-finite amount")
    return fill


def handle_order_filled(body: dict[str, Any]) -> None:
    fill = parse_order_filled(body)
    try:
        txn = record_trade(fill)
    except InvalidTrade as exc:
        raise PoisonMessage(str(exc)) from exc
    if txn is None:
        log.info("duplicate OrderFilled ignored order_id=%s", fill.order_id)
    else:
        log.info(
            "trade posted order_id=%s side=%s ticker=%s qty=%s notional=%s",
            fill.order_id,
            fill.side,
            fill.ticker,
            fill.quantity,
            fill.notional_aed,
        )


HANDLERS: dict[str, Callable[[dict[str, Any]], None]] = {ORDER_FILLED: handle_order_filled}


def ensure_group(client: redis.Redis, stream: str, group: str) -> None:
    """Create the group from id 0 so events published before we first started are not lost."""
    try:
        client.xgroup_create(stream, group, id="0", mkstream=True)
    except redis.ResponseError as exc:
        if "BUSYGROUP" not in str(exc):
            raise


def process_entry(
    client: redis.Redis, stream: str, group: str, entry_id: str, fields: dict[str, str]
) -> bool:
    """Handle one entry. Returns True when it was handled successfully (and acked)."""
    event_type = fields.get("event_type", "")
    handler = HANDLERS.get(event_type)
    handled = False
    if handler is not None:
        try:
            handler(parse_stream_fields(fields))
            handled = True
        except (PoisonMessage, ValueError) as exc:
            log.error("dropping poison message id=%s type=%s: %s", entry_id, event_type, exc)
        except Exception:
            log.exception("handler failed id=%s; left pending for retry", entry_id)
            return False
    client.xack(stream, group, entry_id)
    return handled


def consume_once(
    client: redis.Redis,
    *,
    consumer: str,
    stream: str | None = None,
    group: str = GROUP,
    count: int = 50,
    block_ms: int = 2000,
    reclaim_idle_ms: int = 30_000,
) -> int:
    """One round: take over entries stuck with any consumer for longer than reclaim_idle_ms
    (crashed worker or failed handler), then read new entries. Returns successes."""
    stream = stream or settings.EVENTS_STREAM
    claimed = client.xautoclaim(
        stream, group, consumer, min_idle_time=reclaim_idle_ms, start_id="0-0", count=count
    )
    entries: list[tuple[str, dict[str, str] | None]] = list(claimed[1])
    for _stream, messages in (
        client.xreadgroup(group, consumer, {stream: ">"}, count=count, block=block_ms) or []
    ):
        entries.extend(messages)

    handled = 0
    for entry_id, fields in entries:
        if fields is None:  # trimmed from the stream while pending
            client.xack(stream, group, entry_id)
            continue
        if process_entry(client, stream, group, entry_id, fields):
            handled += 1
    return handled
