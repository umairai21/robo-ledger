import uuid
from decimal import Decimal

import pytest
from django.db import IntegrityError

from ledger.models import Account, OutboxEvent, Posting
from ledger.services import Event, Leg, UnbalancedTransaction, balance, post_transaction

pytestmark = pytest.mark.django_db


@pytest.fixture
def user_id():
    return uuid.uuid4()


@pytest.fixture
def accounts(user_id):
    def acc(name, asset, kind, owner=None):
        return Account.objects.create(owner_id=owner, name=name, asset=asset, kind=kind)

    return {
        "incoming": acc("incoming_payments", "AED", Account.Kind.SYSTEM),
        "clearing": acc("broker_clearing", "AED", Account.Kind.SYSTEM),
        "inventory_vti": acc("broker_inventory", "VTI", Account.Kind.SYSTEM),
        "cash": acc("cash", "AED", Account.Kind.USER_CASH, user_id),
        "vti": acc("holdings", "VTI", Account.Kind.USER_HOLDING, user_id),
    }


def deposit(accounts, amount="1000.00", ref="deposit:1"):
    return post_transaction(
        kind="deposit",
        reference=ref,
        legs=[
            Leg(accounts["incoming"], Decimal(f"-{amount}")),
            Leg(accounts["cash"], Decimal(amount)),
        ],
        events=[Event("DepositCompleted", {"amount": amount})],
    )


def test_deposit_credits_user_and_writes_outbox_event(accounts):
    deposit(accounts)

    assert balance(accounts["cash"]) == Decimal("1000.00")
    assert balance(accounts["incoming"]) == Decimal("-1000.00")
    event = OutboxEvent.objects.get()
    assert event.event_type == "DepositCompleted"
    assert event.published_at is None


def test_unbalanced_transaction_is_rejected_and_writes_nothing(accounts):
    with pytest.raises(UnbalancedTransaction):
        post_transaction(
            kind="deposit",
            reference="bad:1",
            legs=[Leg(accounts["incoming"], Decimal("-1000")), Leg(accounts["cash"], Decimal("999"))],
        )
    assert Posting.objects.count() == 0


def test_same_reference_cannot_be_posted_twice(accounts):
    deposit(accounts, ref="deposit:42")
    with pytest.raises(IntegrityError):
        deposit(accounts, ref="deposit:42")


def test_trade_must_balance_per_asset_via_clearing_accounts(accounts):
    deposit(accounts)
    post_transaction(
        kind="trade",
        reference="order:1",
        legs=[
            Leg(accounts["cash"], Decimal("-600")),
            Leg(accounts["clearing"], Decimal("600")),
            Leg(accounts["inventory_vti"], Decimal("-0.6")),
            Leg(accounts["vti"], Decimal("0.6")),
        ],
    )
    assert balance(accounts["cash"]) == Decimal("400")
    assert balance(accounts["vti"]) == Decimal("0.6")


def test_cross_asset_legs_do_not_net_against_each_other(accounts):
    with pytest.raises(UnbalancedTransaction):
        post_transaction(
            kind="trade",
            reference="order:bad",
            legs=[Leg(accounts["cash"], Decimal("-600")), Leg(accounts["vti"], Decimal("600"))],
        )
