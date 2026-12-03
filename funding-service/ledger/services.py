"""Ledger domain logic. The ONLY place that creates postings."""

import uuid
from collections import defaultdict
from dataclasses import dataclass, field
from decimal import Decimal
from typing import Any

from django.db import IntegrityError, transaction
from django.db.models import Count, Sum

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


# --- Trades ---------------------------------------------------------------------------------

AED_PLACES = Decimal("0.01")
QTY_PLACES = Decimal("0.00000001")


class InvalidTrade(LedgerError):
    pass


@dataclass(frozen=True)
class TradeFill:
    """An OrderFilled event, already parsed into Decimals."""

    order_id: str
    user_id: str
    ticker: str
    side: str  # BUY | SELL
    quantity: Decimal
    price_aed: Decimal
    notional_aed: Decimal
    event_id: str = ""
    filled_at: str = ""


def _has_places(value: Decimal, places: Decimal) -> bool:
    return value == value.quantize(places)


def trade_legs(fill: TradeFill) -> list[Leg]:
    """BUY: user cash -> broker clearing (AED), broker inventory -> user holdings (shares).
    SELL is the exact mirror. Each asset nets to zero on its own."""
    if fill.side not in ("BUY", "SELL"):
        raise InvalidTrade(f"unknown side {fill.side!r}")
    if fill.quantity <= 0 or not _has_places(fill.quantity, QTY_PLACES):
        raise InvalidTrade(f"quantity {fill.quantity} must be positive with <= 8dp")
    if fill.notional_aed <= 0 or not _has_places(fill.notional_aed, AED_PLACES):
        raise InvalidTrade(f"notional {fill.notional_aed} must be positive with <= 2dp")
    sign = Decimal(1) if fill.side == "BUY" else Decimal(-1)
    cash, qty = fill.notional_aed * sign, fill.quantity * sign
    return [
        Leg(user_cash_account(fill.user_id), -cash),
        Leg(system_account(BROKER_CLEARING, AED), cash),
        Leg(system_account(BROKER_INVENTORY, fill.ticker), -qty),
        Leg(user_holding_account(fill.user_id, fill.ticker), qty),
    ]


def record_trade(fill: TradeFill) -> LedgerTransaction | None:
    """Post a filled order to the ledger. Idempotent: the `order:<id>` reference is unique, so
    a redelivered OrderFilled returns None instead of posting twice."""
    reference = f"order:{fill.order_id}"
    if LedgerTransaction.objects.filter(reference=reference).exists():
        return None
    try:
        with transaction.atomic():
            return post_transaction(
                kind=LedgerTransaction.Kind.TRADE,
                reference=reference,
                legs=trade_legs(fill),
                metadata={
                    "order_id": fill.order_id,
                    "event_id": fill.event_id,
                    "ticker": fill.ticker,
                    "side": fill.side,
                    "price_aed": f"{fill.price_aed:.2f}",
                    "filled_at": fill.filled_at,
                },
            )
    except IntegrityError:
        # A concurrent consumer posted the same order between our check and insert.
        if LedgerTransaction.objects.filter(reference=reference).exists():
            return None
        raise


# --- Integrity ------------------------------------------------------------------------------


def integrity_report() -> dict[str, Any]:
    """Re-check the ledger invariants over every transaction (read-only).

    - every transaction has >= 2 postings
    - postings net to zero per asset within each transaction
    """
    unbalanced = (
        Posting.objects.values("transaction_id", "transaction__reference", "account__asset")
        .annotate(total=Sum("amount"))
        .exclude(total=0)
    )
    too_few = (
        LedgerTransaction.objects.annotate(n=Count("postings"))
        .filter(n__lt=2)
        .values("id", "reference", "n")
    )
    violations: list[dict[str, Any]] = [
        {
            "transaction_id": str(row["transaction_id"]),
            "reference": row["transaction__reference"],
            "problem": "unbalanced",
            "asset": row["account__asset"],
            "net": str(row["total"]),
        }
        for row in unbalanced
    ]
    violations += [
        {
            "transaction_id": str(row["id"]),
            "reference": row["reference"],
            "problem": "fewer_than_two_postings",
            "postings": row["n"],
        }
        for row in too_few
    ]
    return {
        "ok": not violations,
        "transactions_checked": LedgerTransaction.objects.count(),
        "postings_checked": Posting.objects.count(),
        "violations": violations,
    }
