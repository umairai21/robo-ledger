"""Funding use cases: users, deposits, payment webhooks. Views call these; nothing else writes."""

import uuid
from dataclasses import dataclass
from datetime import UTC
from decimal import Decimal
from typing import Literal

from django.db import IntegrityError, transaction
from django.utils import timezone

from ledger.models import LedgerTransaction, ProcessedWebhook
from ledger.services import (
    AED,
    INCOMING_PAYMENTS,
    Event,
    Leg,
    post_transaction,
    system_account,
    user_cash_account,
)

from .models import Deposit, UserProfile
from .plans import plan_payload

MIN_DEPOSIT = Decimal("0.01")
MAX_DEPOSIT = Decimal("1000000.00")

DEPOSIT_COMPLETED = "DepositCompleted"


class FundingError(Exception):
    pass


class NotFound(FundingError):
    pass


class Conflict(FundingError):
    pass


class InvalidAmount(FundingError):
    pass


def iso_utc_now() -> str:
    return timezone.now().astimezone(UTC).isoformat().replace("+00:00", "Z")


def create_user(*, email: str, plan: str) -> UserProfile:
    try:
        with transaction.atomic():
            user = UserProfile.objects.create(email=email.lower(), plan=plan)
            user_cash_account(user.id)
    except IntegrityError as exc:
        raise Conflict(f"user with email {email!r} already exists") from exc
    return user


def validate_amount(amount: Decimal) -> Decimal:
    """Defence in depth: the serializer validates too, but services must not trust callers."""
    if not isinstance(amount, Decimal) or not amount.is_finite():
        raise InvalidAmount("amount must be a finite Decimal")
    if amount.as_tuple().exponent < -2:  # type: ignore[operator]
        raise InvalidAmount("amount must have at most 2 decimal places")
    if not MIN_DEPOSIT <= amount <= MAX_DEPOSIT:
        raise InvalidAmount(f"amount must be between {MIN_DEPOSIT} and {MAX_DEPOSIT}")
    return amount.quantize(Decimal("0.01"))


def create_deposit(*, user_id: uuid.UUID, amount: Decimal) -> Deposit:
    amount = validate_amount(amount)
    try:
        user = UserProfile.objects.get(id=user_id)
    except UserProfile.DoesNotExist as exc:
        raise NotFound(f"user {user_id} not found") from exc
    return Deposit.objects.create(user=user, amount=amount)


WebhookStatus = Literal["processed", "already_processed", "ignored"]


@dataclass(frozen=True)
class WebhookResult:
    status: WebhookStatus
    deposit: Deposit | None = None


def handle_payment_webhook(
    event_id: str, deposit_id: uuid.UUID, status: Literal["succeeded", "failed"]
) -> WebhookResult:
    """Apply a payment-provider webhook exactly once.

    Everything happens in ONE transaction:
      1. insert ProcessedWebhook(event_id) - a duplicate event id short-circuits here. Concurrent
         duplicates block on the unique index until the first commits, then fail the insert.
      2. lock the deposit row (select_for_update) so different event ids for the same deposit
         serialise; only a PENDING deposit can change state.
      3. on success: ledger postings + DepositCompleted outbox row (via post_transaction).
    An unknown deposit raises NotFound, which rolls back the idempotency row too.
    """
    if status not in ("succeeded", "failed"):
        raise ValueError(f"unknown status {status!r}")

    with transaction.atomic():
        try:
            with transaction.atomic():
                ProcessedWebhook.objects.create(event_id=event_id)
        except IntegrityError:
            return WebhookResult("already_processed")

        try:
            deposit = Deposit.objects.select_for_update().select_related("user").get(id=deposit_id)
        except Deposit.DoesNotExist as exc:
            raise NotFound(f"deposit {deposit_id} not found") from exc

        if deposit.status != Deposit.Status.PENDING:
            # Terminal state already reached (e.g. provider re-sent with a new event id).
            return WebhookResult("ignored", deposit)

        if status == "failed":
            deposit.status = Deposit.Status.FAILED
            deposit.save(update_fields=["status", "updated_at"])
            return WebhookResult("processed", deposit)

        deposit.status = Deposit.Status.COMPLETED
        deposit.save(update_fields=["status", "updated_at"])
        user = deposit.user
        amount = deposit.amount
        post_transaction(
            kind=LedgerTransaction.Kind.DEPOSIT,
            reference=f"deposit:{deposit.id}",
            legs=[
                Leg(system_account(INCOMING_PAYMENTS, AED), -amount),
                Leg(user_cash_account(user.id), amount),
            ],
            events=[
                Event(
                    DEPOSIT_COMPLETED,
                    {
                        "user_id": str(user.id),
                        "deposit_id": str(deposit.id),
                        "amount": f"{amount:.2f}",
                        "plan": plan_payload(user.plan),
                        "occurred_at": iso_utc_now(),
                    },
                )
            ],
            metadata={"deposit_id": str(deposit.id), "provider_event_id": event_id},
        )
        return WebhookResult("processed", deposit)
