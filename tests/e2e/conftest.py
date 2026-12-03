"""Helpers for end-to-end tests against a running stack (`docker compose up -d --wait`)."""

import os
import time
import uuid
from collections.abc import Callable
from decimal import Decimal
from typing import Any

import pytest
import requests

FUNDING_URL = os.environ.get("FUNDING_URL", "http://localhost:8000").rstrip("/")
TRADING_URL = os.environ.get("TRADING_URL", "http://localhost:8080").rstrip("/")
THRESHOLD = Decimal(os.environ.get("REBALANCE_THRESHOLD", "0.03"))
BASE_PRICES = {"VTI": "1000.00", "BND": "270.00"}


def wait_until[T](probe: Callable[[], T | None], *, timeout: float = 45, what: str = "") -> T:
    """Poll probe() until it returns something truthy."""
    deadline = time.monotonic() + timeout
    last: Any = None
    while time.monotonic() < deadline:
        try:
            last = probe()
        except requests.RequestException as exc:
            last = exc
        if last:
            return last
        time.sleep(0.5)
    raise AssertionError(f"timed out after {timeout}s waiting for {what}; last={last!r}")


class Api:
    def __init__(self) -> None:
        self.http = requests.Session()

    def post(self, url: str, body: dict | None = None) -> requests.Response:
        return self.http.post(url, json=body, timeout=10)

    def get(self, url: str) -> requests.Response:
        return self.http.get(url, timeout=10)

    # --- funding ---
    def create_user(self, plan: str = "balanced") -> dict:
        email = f"e2e-{uuid.uuid4().hex[:10]}@example.com"
        resp = self.post(f"{FUNDING_URL}/api/users", {"email": email, "plan": plan})
        assert resp.status_code == 201, resp.text
        return resp.json()

    def deposit(self, user_id: str, amount: str) -> dict:
        resp = self.post(f"{FUNDING_URL}/api/deposits", {"user_id": user_id, "amount": amount})
        assert resp.status_code == 201, resp.text
        return resp.json()

    def webhook(self, deposit_id: str, event_id: str, status: str = "succeeded") -> dict:
        resp = self.post(
            f"{FUNDING_URL}/api/webhooks/payments",
            {"event_id": event_id, "deposit_id": deposit_id, "status": status},
        )
        assert resp.status_code == 200, resp.text
        return resp.json()

    def portfolio(self, user_id: str) -> dict:
        resp = self.get(f"{FUNDING_URL}/api/users/{user_id}/portfolio")
        assert resp.status_code == 200, resp.text
        return resp.json()

    def ledger(self, user_id: str) -> list[dict]:
        resp = self.get(f"{FUNDING_URL}/api/users/{user_id}/ledger")
        assert resp.status_code == 200, resp.text
        return resp.json()["transactions"]

    def integrity(self) -> dict:
        resp = self.get(f"{FUNDING_URL}/api/ledger/integrity")
        assert resp.status_code == 200, resp.text
        return resp.json()

    # --- trading admin ---
    def set_prices(self, prices: dict[str, str]) -> None:
        resp = self.post(f"{TRADING_URL}/admin/prices", prices)
        assert resp.status_code == 200, f"{resp.status_code} {resp.text} (ADMIN_ENABLED=1?)"

    def rebalance(self) -> dict:
        resp = self.post(f"{TRADING_URL}/admin/rebalance")
        assert resp.status_code == 200, resp.text
        return resp.json()


def holdings(portfolio: dict) -> dict[str, dict]:
    return {h["ticker"]: h for h in portfolio["holdings"]}


def fully_invested(portfolio: dict) -> bool:
    """Cash spent and every plan ticker held, with live prices."""
    return (
        not portfolio["price_stale"]
        and portfolio["cash"] == "0.00"
        and all(Decimal(h["quantity"]) > 0 for h in portfolio["holdings"])
    )


@pytest.fixture(scope="session")
def api() -> Api:
    client = Api()
    wait_until(
        lambda: client.get(f"{FUNDING_URL}/health").ok and client.get(f"{TRADING_URL}/health").ok,
        timeout=60,
        what="funding and trading /health",
    )
    return client


@pytest.fixture
def base_prices(api: Api):
    """Start every test from the demo prices and leave them that way."""
    api.set_prices(BASE_PRICES)
    yield
    api.set_prices(BASE_PRICES)
