import json
import threading

import fakeredis
import pytest
from django.db import connection, connections, transaction

from ledger.models import OutboxEvent
from messaging.outbox import publish_batch

STREAM = "events"


@pytest.fixture
def redis_client() -> fakeredis.FakeRedis:
    return fakeredis.FakeRedis(decode_responses=True)


def make_events(n: int) -> list[OutboxEvent]:
    return [
        OutboxEvent.objects.create(
            event_type="DepositCompleted",
            payload={"user_id": f"u{i}", "amount": "10.00", "occurred_at": "2026-01-01T00:00:00Z"},
        )
        for i in range(n)
    ]


def stream_entries(client) -> list[dict]:
    return [fields for _id, fields in client.xrange(STREAM)]


@pytest.mark.django_db
def test_publishes_in_order_and_marks_published(redis_client):
    events = make_events(3)

    assert publish_batch(redis_client) == 3

    entries = stream_entries(redis_client)
    assert [e["event_id"] for e in entries] == [str(e.id) for e in events]
    first = json.loads(entries[0]["payload"])
    assert first["event_id"] == str(events[0].id)
    assert first["event_type"] == "DepositCompleted"
    assert first["user_id"] == "u0"
    assert entries[0]["event_type"] == "DepositCompleted"
    assert OutboxEvent.objects.filter(published_at__isnull=True).count() == 0


@pytest.mark.django_db
def test_published_rows_are_not_sent_again(redis_client):
    make_events(2)
    publish_batch(redis_client)

    assert publish_batch(redis_client) == 0
    assert len(stream_entries(redis_client)) == 2


@pytest.mark.django_db
def test_batch_limit(redis_client):
    make_events(5)

    assert publish_batch(redis_client, limit=2) == 2
    assert OutboxEvent.objects.filter(published_at__isnull=True).count() == 3


class FlakyRedis:
    """XADD fails on the Nth call, simulating Redis dying mid-batch."""

    def __init__(self, inner, fail_on: int) -> None:
        self.inner, self.fail_on, self.calls = inner, fail_on, 0

    def xadd(self, *args, **kwargs):
        self.calls += 1
        if self.calls == self.fail_on:
            raise ConnectionError("redis went away")
        return self.inner.xadd(*args, **kwargs)


@pytest.mark.django_db
def test_crash_mid_batch_loses_nothing(redis_client):
    """At-least-once: a crash after some XADDs re-sends them, never drops any."""
    events = make_events(3)

    with pytest.raises(ConnectionError):
        publish_batch(FlakyRedis(redis_client, fail_on=2))
    assert OutboxEvent.objects.filter(published_at__isnull=True).count() == 3

    assert publish_batch(redis_client) == 3

    ids = [e["event_id"] for e in stream_entries(redis_client)]
    assert set(ids) == {str(e.id) for e in events}  # nothing lost
    assert ids.count(str(events[0].id)) == 2  # the one sent before the crash is duplicated


@pytest.mark.django_db(transaction=True)
@pytest.mark.skipif(connection.vendor != "postgresql", reason="needs SKIP LOCKED")
def test_rows_locked_by_another_worker_are_skipped(redis_client):
    make_events(2)
    locked, release = threading.Event(), threading.Event()

    def other_worker() -> None:
        try:
            with transaction.atomic():
                list(OutboxEvent.objects.select_for_update())
                locked.set()
                release.wait(timeout=10)
        finally:
            connections.close_all()

    t = threading.Thread(target=other_worker)
    t.start()
    try:
        assert locked.wait(timeout=10)
        assert publish_batch(redis_client) == 0  # skipped, not blocked, not duplicated
    finally:
        release.set()
        t.join()

    assert publish_batch(redis_client) == 2
