"""Concurrency tests. These need real row locks / unique-index waits, so Postgres only."""

import threading
from decimal import Decimal

import pytest
from django.db import connection, connections

from funding import services
from funding.models import Deposit, UserProfile
from ledger.models import LedgerTransaction, OutboxEvent
from ledger.services import balance, user_cash_account

pytestmark = [
    pytest.mark.django_db(transaction=True),
    pytest.mark.skipif(connection.vendor != "postgresql", reason="needs Postgres locking"),
]


def run_concurrently(fn, args_list: list[tuple]) -> list:
    barrier = threading.Barrier(len(args_list))
    results: list = [None] * len(args_list)

    def worker(i: int, args: tuple) -> None:
        try:
            barrier.wait()
            results[i] = fn(*args)
        except Exception as exc:  # surfaced via results
            results[i] = exc
        finally:
            connections.close_all()

    threads = [threading.Thread(target=worker, args=(i, a)) for i, a in enumerate(args_list)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    return results


@pytest.fixture
def deposit() -> Deposit:
    user = services.create_user(email="race@example.com", plan=UserProfile.Plan.BALANCED)
    return services.create_deposit(user_id=user.id, amount=Decimal("1000.00"))


def test_concurrent_duplicate_webhooks_credit_once(deposit):
    results = run_concurrently(
        services.handle_payment_webhook,
        [("evt_race", deposit.id, "succeeded")] * 8,
    )

    statuses = sorted(r.status for r in results)
    assert statuses == ["already_processed"] * 7 + ["processed"]
    assert balance(user_cash_account(deposit.user_id)) == Decimal("1000.00")
    assert LedgerTransaction.objects.count() == 1
    assert OutboxEvent.objects.count() == 1


def test_concurrent_webhooks_with_different_event_ids_credit_once(deposit):
    results = run_concurrently(
        services.handle_payment_webhook,
        [(f"evt_{i}", deposit.id, "succeeded") for i in range(8)],
    )

    statuses = sorted(r.status for r in results)
    assert statuses == ["ignored"] * 7 + ["processed"]
    assert balance(user_cash_account(deposit.user_id)) == Decimal("1000.00")
    assert OutboxEvent.objects.count() == 1
