"""Double-entry ledger models.

Rules (enforced in services.post_transaction):
- a LedgerTransaction has >= 2 postings
- postings sum to zero per asset
- postings are append-only; balances are always derived, never stored
"""

import uuid

from django.db import models


class Account(models.Model):
    class Kind(models.TextChoices):
        USER_CASH = "user_cash"
        USER_HOLDING = "user_holding"
        SYSTEM = "system"  # incoming_payments, broker_clearing, broker_inventory

    id = models.UUIDField(primary_key=True, default=uuid.uuid4, editable=False)
    owner_id = models.UUIDField(null=True, blank=True, help_text="Null for system accounts")
    kind = models.CharField(max_length=20, choices=Kind.choices)
    name = models.CharField(max_length=64)
    asset = models.CharField(max_length=12, help_text="'AED' or a ticker like 'VTI'")
    created_at = models.DateTimeField(auto_now_add=True)

    class Meta:
        constraints = [
            models.UniqueConstraint(
                fields=["owner_id", "name", "asset"], name="uniq_account_per_owner_name_asset"
            ),
            # Postgres treats NULLs as distinct, so the constraint above does not protect
            # system accounts (owner_id IS NULL). This partial index does.
            models.UniqueConstraint(
                fields=["name", "asset"],
                condition=models.Q(owner_id__isnull=True),
                name="uniq_system_account_name_asset",
            ),
        ]

    def __str__(self) -> str:
        return f"{self.name}:{self.asset}"


class LedgerTransaction(models.Model):
    class Kind(models.TextChoices):
        DEPOSIT = "deposit"
        TRADE = "trade"
        REVERSAL = "reversal"

    id = models.UUIDField(primary_key=True, default=uuid.uuid4, editable=False)
    kind = models.CharField(max_length=20, choices=Kind.choices)
    reference = models.CharField(
        max_length=128,
        unique=True,
        help_text="Business key, e.g. 'deposit:<id>'. Prevents double posting.",
    )
    metadata = models.JSONField(default=dict, blank=True)
    created_at = models.DateTimeField(auto_now_add=True)


class Posting(models.Model):
    transaction = models.ForeignKey(
        LedgerTransaction, on_delete=models.PROTECT, related_name="postings"
    )
    account = models.ForeignKey(Account, on_delete=models.PROTECT, related_name="postings")
    amount = models.DecimalField(
        max_digits=28, decimal_places=8, help_text="Signed, in the account's asset"
    )
    created_at = models.DateTimeField(auto_now_add=True)

    class Meta:
        indexes = [models.Index(fields=["account"])]


class ProcessedWebhook(models.Model):
    """Idempotency table: one row per provider event id we have handled."""

    event_id = models.CharField(max_length=128, unique=True)
    received_at = models.DateTimeField(auto_now_add=True)


class OutboxEvent(models.Model):
    """Transactional outbox: written in the same DB transaction as the ledger change."""

    id = models.UUIDField(primary_key=True, default=uuid.uuid4, editable=False)
    event_type = models.CharField(max_length=64)
    payload = models.JSONField()
    created_at = models.DateTimeField(auto_now_add=True)
    published_at = models.DateTimeField(null=True, blank=True)

    class Meta:
        indexes = [models.Index(fields=["published_at", "created_at"])]
