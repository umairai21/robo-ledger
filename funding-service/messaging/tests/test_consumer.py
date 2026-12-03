import json
import time
import uuid
from decimal import Decimal

import fakeredis
import pytest

from ledger.models import LedgerTransaction
from ledger.services import balance, user_holding_account
from messaging import consumer
from messaging.consumer import consume_once, ensure_group

pytestmark = pytest.mark.django_db

STREAM, GROUP = "events", "funding-svc"


@pytest.fixture
def client() -> fakeredis.FakeRedis:
    c = fakeredis.FakeRedis(decode_responses=True)
    ensure_group(c, STREAM, GROUP)
    return c


def order_filled(user: str, order_id: str | None = None, **overrides) -> dict:
    body = {
        "event_id": str(uuid.uuid4()),
        "event_type": "OrderFilled",
        "occurred_at": "2026-12-03T10:00:00Z",
        "order_id": order_id or str(uuid.uuid4()),
        "user_id": user,
        "ticker": "VTI",
        "side": "BUY",
        "quantity": "0.60000000",
        "price_aed": "1000.00",
        "notional_aed": "600.00",
        "filled_at": "2026-12-03T10:00:00Z",
    }
    body.update(overrides)
    return body


def publish(client, body: dict) -> None:
    client.xadd(
        STREAM,
        {
            "event_id": body["event_id"],
            "event_type": body["event_type"],
            "payload": json.dumps(body),
        },
    )


def run(client, **kwargs) -> int:
    kwargs.setdefault("reclaim_idle_ms", 60_000)
    return consume_once(client, consumer="t1", stream=STREAM, group=GROUP, block_ms=1, **kwargs)


def pending(client) -> int:
    return client.xpending(STREAM, GROUP)["pending"]


def test_order_filled_is_posted_and_acked(client):
    user = str(uuid.uuid4())
    publish(client, order_filled(user))

    assert run(client) == 1

    assert balance(user_holding_account(user, "VTI")) == Decimal("0.6")
    assert pending(client) == 0


def test_redelivered_order_filled_posts_once(client):
    user, order = str(uuid.uuid4()), str(uuid.uuid4())
    body = order_filled(user, order)
    publish(client, body)
    publish(client, body)  # at-least-once: the outbox may send the same event twice
    publish(client, order_filled(user, order))  # or the same order under a new event id

    run(client)

    assert LedgerTransaction.objects.filter(reference=f"order:{order}").count() == 1
    assert balance(user_holding_account(user, "VTI")) == Decimal("0.6")
    assert pending(client) == 0


def test_other_event_types_are_acked_without_side_effects(client):
    publish(client, {"event_id": str(uuid.uuid4()), "event_type": "DepositCompleted", "x": 1})

    assert run(client) == 0
    assert pending(client) == 0
    assert LedgerTransaction.objects.count() == 0


@pytest.mark.parametrize(
    "overrides",
    [{"side": "HOLD"}, {"quantity": "abc"}, {"notional_aed": "-1"}, {"user_id": "nope"}],
)
def test_poison_messages_are_acked_and_skipped(client, overrides):
    publish(client, order_filled(str(uuid.uuid4()), **overrides))
    client.xadd(STREAM, {"event_id": "x", "event_type": "OrderFilled", "payload": "{not json"})

    run(client)

    assert pending(client) == 0
    assert LedgerTransaction.objects.count() == 0


def test_transient_failure_is_retried_via_reclaim(client, monkeypatch):
    user = str(uuid.uuid4())
    publish(client, order_filled(user))
    real = consumer.record_trade
    calls = {"n": 0}

    def flaky(fill):
        calls["n"] += 1
        if calls["n"] == 1:
            raise ConnectionError("db blip")
        return real(fill)

    monkeypatch.setattr(consumer, "record_trade", flaky)

    assert run(client) == 0
    assert pending(client) == 1  # not acked

    time.sleep(0.02)
    assert run(client, reclaim_idle_ms=10) == 1
    assert pending(client) == 0
    assert balance(user_holding_account(user, "VTI")) == Decimal("0.6")
