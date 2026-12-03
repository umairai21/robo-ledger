import uuid
from decimal import Decimal

import pytest
from django.db import DatabaseError, connection

from ledger.models import Account, LedgerTransaction, Posting
from ledger.services import (
    BROKER_CLEARING,
    BROKER_INVENTORY,
    INCOMING_PAYMENTS,
    InvalidTrade,
    Leg,
    TradeFill,
    balance,
    integrity_report,
    post_transaction,
    record_trade,
    system_account,
    user_cash_account,
    user_holding_account,
)

pytestmark = pytest.mark.django_db


@pytest.fixture
def user_id() -> uuid.UUID:
    uid = uuid.uuid4()
    post_transaction(
        kind="deposit",
        reference=f"deposit:{uuid.uuid4()}",
        legs=[
            Leg(system_account(INCOMING_PAYMENTS, "AED"), Decimal("-1000.00")),
            Leg(user_cash_account(uid), Decimal("1000.00")),
        ],
    )
    return uid


def fill(user_id, side="BUY", qty="0.60000000", notional="600.00", ticker="VTI", order_id=None):
    return TradeFill(
        order_id=order_id or str(uuid.uuid4()),
        user_id=str(user_id),
        ticker=ticker,
        side=side,
        quantity=Decimal(qty),
        price_aed=Decimal("1000.00"),
        notional_aed=Decimal(notional),
        event_id=str(uuid.uuid4()),
    )


def legs_by_account(txn: LedgerTransaction) -> dict[tuple[str, str], Decimal]:
    return {(p.account.name, p.account.asset): p.amount for p in txn.postings.all()}


def test_buy_posts_four_legs_through_clearing_accounts(user_id):
    txn = record_trade(fill(user_id))

    assert legs_by_account(txn) == {
        ("cash", "AED"): Decimal("-600.00"),
        (BROKER_CLEARING, "AED"): Decimal("600.00"),
        (BROKER_INVENTORY, "VTI"): Decimal("-0.6"),
        ("holdings", "VTI"): Decimal("0.6"),
    }
    assert balance(user_cash_account(user_id)) == Decimal("400.00")
    assert balance(user_holding_account(user_id, "VTI")) == Decimal("0.6")


def test_sell_legs_are_reversed_and_balance_per_asset(user_id):
    record_trade(fill(user_id))
    txn = record_trade(fill(user_id, side="SELL", qty="0.04000000", notional="48.00"))

    legs = legs_by_account(txn)
    assert legs == {
        ("cash", "AED"): Decimal("48.00"),
        (BROKER_CLEARING, "AED"): Decimal("-48.00"),
        (BROKER_INVENTORY, "VTI"): Decimal("0.04"),
        ("holdings", "VTI"): Decimal("-0.04"),
    }
    assert sum(v for (_, asset), v in legs.items() if asset == "AED") == 0
    assert sum(v for (_, asset), v in legs.items() if asset == "VTI") == 0
    assert balance(user_holding_account(user_id, "VTI")) == Decimal("0.56")
    assert balance(user_cash_account(user_id)) == Decimal("448.00")


def test_duplicate_order_fill_posts_once(user_id):
    f = fill(user_id)

    assert record_trade(f) is not None
    assert record_trade(f) is None  # same order_id => same reference => no-op

    assert LedgerTransaction.objects.filter(reference=f"order:{f.order_id}").count() == 1
    assert balance(user_holding_account(user_id, "VTI")) == Decimal("0.6")


def test_holding_account_is_created_on_first_fill(user_id):
    assert not Account.objects.filter(owner_id=user_id, asset="VTI").exists()

    record_trade(fill(user_id))

    acc = Account.objects.get(owner_id=user_id, asset="VTI")
    assert acc.kind == Account.Kind.USER_HOLDING


def test_new_ticker_gets_an_inventory_account_lazily(user_id):
    record_trade(fill(user_id, ticker="VXUS"))
    assert balance(system_account(BROKER_INVENTORY, "VXUS")) == Decimal("-0.6")


@pytest.mark.parametrize(
    "kwargs",
    [
        {"side": "HOLD"},
        {"qty": "0"},
        {"qty": "-1"},
        {"qty": "0.123456789"},
        {"notional": "0"},
        {"notional": "1.001"},
    ],
)
def test_invalid_fills_are_rejected(user_id, kwargs):
    with pytest.raises(InvalidTrade):
        record_trade(fill(user_id, **kwargs))
    assert not LedgerTransaction.objects.filter(kind="trade").exists()


def test_integrity_report_is_clean_for_service_written_data(user_id):
    record_trade(fill(user_id))
    record_trade(fill(user_id, side="SELL", qty="0.1", notional="100.00"))

    report = integrity_report()

    assert report["ok"] is True
    assert report["transactions_checked"] == 3
    assert report["violations"] == []


def test_integrity_report_catches_tampering(user_id):
    txn = record_trade(fill(user_id))
    # Bypass the service to simulate a bug or manual tampering.
    Posting.objects.create(
        transaction=txn, account=user_cash_account(user_id), amount=Decimal("-0.01")
    )
    lonely = LedgerTransaction.objects.create(kind="trade", reference="order:lonely")
    Posting.objects.create(
        transaction=lonely, account=user_cash_account(user_id), amount=Decimal("5")
    )

    report = integrity_report()

    assert report["ok"] is False
    problems = {(v["reference"], v["problem"]) for v in report["violations"]}
    assert (txn.reference, "unbalanced") in problems
    assert ("order:lonely", "fewer_than_two_postings") in problems


@pytest.mark.skipif(connection.vendor != "postgresql", reason="trigger is Postgres-only")
@pytest.mark.parametrize(
    "statement", ["UPDATE ledger_posting SET amount = 0", "DELETE FROM ledger_posting"]
)
def test_postings_are_append_only_at_the_database_level(user_id, statement):
    with pytest.raises(DatabaseError, match="append-only"), connection.cursor() as cur:
        cur.execute(statement)
