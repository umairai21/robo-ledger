"""Ledger domain logic. The ONLY place that creates postings."""

import uuid
from collections import defaultdict
from dataclasses import dataclass, field
from decimal import Decimal
from typing import Any

from django.db import transaction
from django.db.models import Sum

from .models import Account, LedgerTransaction, OutboxEvent, Posting


class LedgerError(Exception):
    pass


class UnbalancedTransaction(LedgerError):
    pass


@dataclass(frozen=True)
class Leg:
    account: Account
    amount: Decimal


@dataclass(frozen=True)
class Event:
    event_type: str
    payload: dict[str, Any] = field(default_factory=dict)


def post_transaction(
    *,
    kind: str,
    reference: str,
    legs: list[Leg],
    events: list[Event] | None = None,
    metadata: dict[str, Any] | None = None,
) -> LedgerTransaction:
    """Atomically write a balanced ledger transaction plus any outbox events.

    Raises UnbalancedTransaction if legs don't sum to zero per asset.
    Raises django.db.IntegrityError if `reference` was already posted.
    """
    if len(legs) < 2:
        raise UnbalancedTransaction("a transaction needs at least two legs")

    totals: dict[str, Decimal] = defaultdict(Decimal)
    for leg in legs:
        if not isinstance(leg.amount, Decimal):
            raise LedgerError("amounts must be Decimal")
        if leg.amount == 0:
            raise LedgerError("zero-amount legs are not allowed")
        totals[leg.account.asset] += leg.amount
    unbalanced = {asset: total for asset, total in totals.items() if total != 0}
    if unbalanced:
        raise UnbalancedTransaction(f"legs do not net to zero per asset: {unbalanced}")

    with transaction.atomic():
        txn = LedgerTransaction.objects.create(
            kind=kind, reference=reference, metadata=metadata or {}
        )
        Posting.objects.bulk_create(
            [Posting(transaction=txn, account=leg.account, amount=leg.amount) for leg in legs]
        )
        for event in events or []:
            OutboxEvent.objects.create(
                event_type=event.event_type,
                payload={**event.payload, "ledger_transaction_id": str(txn.id)},
            )
    return txn


def balance(account: Account) -> Decimal:
    """Balances are derived from postings, never stored."""
    total = account.postings.aggregate(total=Sum("amount"))["total"]
    return total if total is not None else Decimal("0")


# --- Accounts -------------------------------------------------------------------------------

AED = "AED"
SUPPORTED_TICKERS: tuple[str, ...] = ("VTI", "BND")

INCOMING_PAYMENTS = "incoming_payments"
BROKER_CLEARING = "broker_clearing"
BROKER_INVENTORY = "broker_inventory"
USER_CASH = "cash"
USER_HOLDINGS = "holdings"


def system_account(name: str, asset: str) -> Account:
    """Idempotent: system accounts are seeded by migration, created lazily for new tickers."""
    account, _ = Account.objects.get_or_create(
        owner_id=None, name=name, asset=asset, defaults={"kind": Account.Kind.SYSTEM}
    )
    return account


def user_cash_account(user_id: uuid.UUID | str) -> Account:
    account, _ = Account.objects.get_or_create(
        owner_id=user_id, name=USER_CASH, asset=AED, defaults={"kind": Account.Kind.USER_CASH}
    )
    return account


def user_holding_account(user_id: uuid.UUID | str, ticker: str) -> Account:
    account, _ = Account.objects.get_or_create(
        owner_id=user_id,
        name=USER_HOLDINGS,
        asset=ticker,
        defaults={"kind": Account.Kind.USER_HOLDING},
    )
    return account
