import uuid
from decimal import Decimal

import pytest

from funding.models import Deposit
from ledger.models import LedgerTransaction, OutboxEvent, Posting, ProcessedWebhook
from ledger.services import INCOMING_PAYMENTS, balance, system_account, user_cash_account

pytestmark = pytest.mark.django_db


def cash(user) -> Decimal:
    return balance(user_cash_account(user["id"]))


# --- users ----------------------------------------------------------------------------------


def test_create_user_creates_cash_account(api):
    resp = api.post("/api/users", {"email": "bob@example.com", "plan": "growth"}, format="json")

    assert resp.status_code == 201
    body = resp.json()
    assert body["plan"] == "growth"
    assert user_cash_account(body["id"]).asset == "AED"


def test_duplicate_email_is_conflict(api, user):
    resp = api.post("/api/users", {"email": "ada@example.com", "plan": "growth"}, format="json")
    assert resp.status_code == 409


def test_unknown_plan_is_rejected(api):
    resp = api.post("/api/users", {"email": "x@example.com", "plan": "yolo"}, format="json")
    assert resp.status_code == 400


# --- deposits -------------------------------------------------------------------------------


def test_create_deposit_is_pending(api, user):
    resp = api.post("/api/deposits", {"user_id": user["id"], "amount": "250.50"}, format="json")

    assert resp.status_code == 201
    assert resp.json()["status"] == "PENDING"
    assert resp.json()["amount"] == "250.50"
    assert cash(user) == 0  # nothing credited until the provider confirms


@pytest.mark.parametrize(
    "amount",
    ["0", "0.00", "-5.00", "10.001", "1000000.01", "abc", "NaN", "Infinity", 100.5, None],
)
def test_deposit_amount_validation(api, user, amount):
    resp = api.post("/api/deposits", {"user_id": user["id"], "amount": amount}, format="json")
    assert resp.status_code == 400, amount
    assert Deposit.objects.count() == 0


@pytest.mark.parametrize("amount", ["0.01", "1000000", "1000000.00", "42"])
def test_deposit_amount_boundaries_accepted(api, user, amount):
    resp = api.post("/api/deposits", {"user_id": user["id"], "amount": amount}, format="json")
    assert resp.status_code == 201, resp.content


def test_deposit_for_unknown_user_is_404(api):
    resp = api.post("/api/deposits", {"user_id": str(uuid.uuid4()), "amount": "10"}, format="json")
    assert resp.status_code == 404


# --- webhook --------------------------------------------------------------------------------


def test_succeeded_webhook_credits_cash_and_writes_outbox_event(api, user, deposit, webhook):
    resp = webhook(deposit["id"])

    assert resp.status_code == 200
    assert resp.json()["status"] == "processed"
    assert cash(user) == Decimal("1000.00")
    assert balance(system_account(INCOMING_PAYMENTS, "AED")) == Decimal("-1000.00")
    assert Deposit.objects.get(id=deposit["id"]).status == Deposit.Status.COMPLETED

    event = OutboxEvent.objects.get()
    assert event.event_type == "DepositCompleted"
    assert event.payload["user_id"] == user["id"]
    assert event.payload["deposit_id"] == deposit["id"]
    assert event.payload["amount"] == "1000.00"
    assert event.payload["plan"] == {"VTI": "0.60", "BND": "0.40"}
    assert event.payload["occurred_at"].endswith("Z")


def test_duplicate_webhook_credits_exactly_once(api, user, deposit, webhook):
    first = webhook(deposit["id"], event_id="evt_dup")
    second = webhook(deposit["id"], event_id="evt_dup")

    assert first.json()["status"] == "processed"
    assert second.status_code == 200
    assert second.json() == {"status": "already_processed"}
    assert cash(user) == Decimal("1000.00")
    assert LedgerTransaction.objects.count() == 1
    assert OutboxEvent.objects.count() == 1


def test_second_success_with_new_event_id_does_not_double_credit(api, user, deposit, webhook):
    webhook(deposit["id"], event_id="evt_a")
    resp = webhook(deposit["id"], event_id="evt_b")

    assert resp.status_code == 200
    assert resp.json()["status"] == "ignored"
    assert cash(user) == Decimal("1000.00")
    assert OutboxEvent.objects.count() == 1


def test_failed_payment_marks_deposit_failed_without_postings(api, user, deposit, webhook):
    resp = webhook(deposit["id"], status="failed")

    assert resp.status_code == 200
    assert Deposit.objects.get(id=deposit["id"]).status == Deposit.Status.FAILED
    assert Posting.objects.count() == 0
    assert OutboxEvent.objects.count() == 0


def test_success_after_failure_is_ignored(api, user, deposit, webhook):
    webhook(deposit["id"], event_id="evt_fail", status="failed")
    resp = webhook(deposit["id"], event_id="evt_ok", status="succeeded")

    assert resp.json()["status"] == "ignored"
    assert Posting.objects.count() == 0


def test_unknown_deposit_is_404_and_leaves_no_trace(api, webhook):
    resp = webhook(str(uuid.uuid4()), event_id="evt_404")

    assert resp.status_code == 404
    # The idempotency row is rolled back with the rest, so a later retry can still succeed.
    assert not ProcessedWebhook.objects.filter(event_id="evt_404").exists()


@pytest.mark.parametrize(
    "body",
    [
        {"deposit_id": "not-a-uuid", "event_id": "e", "status": "succeeded"},
        {"event_id": "e", "status": "succeeded"},
        {"deposit_id": str(uuid.uuid4()), "event_id": "e", "status": "refunded"},
        {"deposit_id": str(uuid.uuid4()), "event_id": "", "status": "succeeded"},
    ],
)
def test_webhook_validation(api, body):
    resp = api.post("/api/webhooks/payments", body, format="json")
    assert resp.status_code == 400
