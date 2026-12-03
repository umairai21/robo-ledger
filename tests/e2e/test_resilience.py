"""Resilience: the trading service is down while a deposit happens.

Events wait in the Redis Stream (trading's consumer group keeps its position) and the
order completes once the service is back. Run with `make e2e-resilience`; it stops and
starts the `trading` container, so do not run it against a stack you are demoing from.
"""

import os
import subprocess
import time
import uuid
from decimal import Decimal
from pathlib import Path

import pytest
import requests
from conftest import TRADING_URL, Api, fully_invested, wait_until

ROOT = Path(__file__).resolve().parents[2]
COMPOSE = os.environ.get("COMPOSE_CMD", "docker compose").split()

pytestmark = pytest.mark.resilience


def compose(*args: str) -> None:
    subprocess.run([*COMPOSE, *args], cwd=ROOT, check=True, capture_output=True, timeout=120)


def trading_healthy() -> bool:
    try:
        return requests.get(f"{TRADING_URL}/health", timeout=1).ok
    except requests.RequestException:
        return False


def test_deposit_completes_after_trading_service_restarts(api: Api, base_prices):
    user = api.create_user("balanced")
    deposit = api.deposit(user["id"], "1000.00")

    compose("stop", "trading")
    try:
        assert not trading_healthy()
        assert api.webhook(deposit["id"], f"evt_{uuid.uuid4().hex}")["status"] == "processed"

        # Funding keeps working: cash is credited, and the portfolio degrades gracefully.
        time.sleep(3)  # outbox has long since published the event
        portfolio = api.portfolio(user["id"])
        assert portfolio["cash"] == "1000.00"
        assert portfolio["price_stale"] is True
        assert all(Decimal(h["quantity"]) == 0 for h in portfolio["holdings"])
    finally:
        compose("start", "trading")

    wait_until(trading_healthy, timeout=60, what="trading to come back")
    wait_until(
        lambda: fully_invested(api.portfolio(user["id"])),
        timeout=60,
        what="the parked DepositCompleted to be consumed after restart",
    )
    assert api.integrity()["ok"]


def test_order_completes_after_funding_consumer_restarts(api: Api, base_prices):
    """Same in the other direction: OrderFilled waits in the stream for funding-consumer."""
    user = api.create_user("conservative")
    deposit = api.deposit(user["id"], "250.00")

    compose("stop", "funding-consumer")
    try:
        api.webhook(deposit["id"], f"evt_{uuid.uuid4().hex}")
        time.sleep(3)  # trading fills and publishes OrderFilled meanwhile
        assert api.portfolio(user["id"])["cash"] == "250.00"  # not yet in the ledger
    finally:
        compose("start", "funding-consumer")

    wait_until(
        lambda: fully_invested(api.portfolio(user["id"])),
        timeout=60,
        what="OrderFilled to be posted after funding-consumer restart",
    )
    assert api.integrity()["ok"]
