import socket
import threading
import time
import uuid
from decimal import Decimal

import pytest

from funding import portfolio, prices
from ledger.services import TradeFill, record_trade

pytestmark = pytest.mark.django_db


@pytest.fixture
def funded_user(api, user, deposit, webhook):
    webhook(deposit["id"])
    for ticker, qty, notional in (("VTI", "0.6", "600.00"), ("BND", "1.48148148", "400.00")):
        record_trade(
            TradeFill(
                order_id=str(uuid.uuid4()),
                user_id=user["id"],
                ticker=ticker,
                side="BUY",
                quantity=Decimal(qty),
                price_aed=Decimal("1"),
                notional_aed=Decimal(notional),
            )
        )
    return user


def stub_prices(monkeypatch, result):
    monkeypatch.setattr(portfolio, "fetch_prices", lambda tickers, **kw: result)


def by_ticker(body):
    return {h["ticker"]: h for h in body["holdings"]}


def test_portfolio_values_holdings_at_current_prices(api, funded_user, monkeypatch):
    stub_prices(monkeypatch, {"VTI": Decimal("1000.00"), "BND": Decimal("270.00")})

    resp = api.get(f"/api/users/{funded_user['id']}/portfolio")

    assert resp.status_code == 200
    body = resp.json()
    assert body["cash"] == "0.00"
    assert body["price_stale"] is False
    h = by_ticker(body)
    assert h["VTI"] == {
        "ticker": "VTI",
        "quantity": "0.60000000",
        "price": "1000.00",
        "market_value": "600.00",
        "weight": "0.6000",
        "target_weight": "0.60",
    }
    assert h["BND"]["market_value"] == "400.00"  # 1.48148148 * 270 = 399.9999996
    assert h["BND"]["weight"] == "0.4000"
    assert body["invested_value"] == "1000.00"
    assert body["total_value"] == "1000.00"
    assert body["max_drift"] == "0.0000"


def test_portfolio_after_price_move_shows_drift(api, funded_user, monkeypatch):
    stub_prices(monkeypatch, {"VTI": Decimal("1200.00"), "BND": Decimal("270.00")})

    body = api.get(f"/api/users/{funded_user['id']}/portfolio").json()

    # VTI 720 / (720 + 400) = 0.642857...
    assert by_ticker(body)["VTI"]["weight"] == "0.6429"
    assert body["max_drift"] == "0.0429"
    assert body["total_value"] == "1120.00"


def test_portfolio_without_prices_returns_quantities_marked_stale(api, funded_user, monkeypatch):
    stub_prices(monkeypatch, None)

    resp = api.get(f"/api/users/{funded_user['id']}/portfolio")

    assert resp.status_code == 200
    body = resp.json()
    assert body["price_stale"] is True
    assert by_ticker(body)["VTI"]["quantity"] == "0.60000000"
    assert by_ticker(body)["VTI"]["price"] is None
    assert body["cash"] == "0.00"
    assert body["total_value"] is None


def test_portfolio_of_new_user_lists_plan_tickers_with_zero(api, user, monkeypatch):
    stub_prices(monkeypatch, {"VTI": Decimal("1000.00"), "BND": Decimal("270.00")})

    body = api.get(f"/api/users/{user['id']}/portfolio").json()

    assert by_ticker(body)["VTI"]["quantity"] == "0.00000000"
    assert by_ticker(body)["VTI"]["weight"] is None
    assert body["invested_value"] == "0.00"


def test_portfolio_unknown_user_is_404(api):
    assert api.get(f"/api/users/{uuid.uuid4()}/portfolio").status_code == 404


def test_user_ledger_lists_double_entry_transactions(api, funded_user):
    body = api.get(f"/api/users/{funded_user['id']}/ledger").json()

    kinds = sorted(t["kind"] for t in body["transactions"])
    assert kinds == ["deposit", "trade", "trade"]
    for txn in body["transactions"]:
        assert len(txn["postings"]) >= 2


def test_integrity_endpoint(api, funded_user):
    body = api.get("/api/ledger/integrity").json()
    assert body["ok"] is True
    assert body["transactions_checked"] == 3


# --- price client ---------------------------------------------------------------------------


def test_fetch_prices_gives_up_after_timeout(settings):
    """A trading-service that accepts the connection but never answers must not hang us."""
    server = socket.socket()
    server.bind(("127.0.0.1", 0))
    server.listen(1)
    settings.TRADING_URL = f"http://127.0.0.1:{server.getsockname()[1]}"
    try:
        start = time.monotonic()
        assert prices.fetch_prices(["VTI"], timeout=0.3) is None
        assert time.monotonic() - start < 2
    finally:
        server.close()


def test_fetch_prices_parses_response(settings):
    from http.server import BaseHTTPRequestHandler, HTTPServer

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            assert "tickers=VTI%2CBND" in self.path or "tickers=VTI,BND" in self.path
            body = b'{"currency":"AED","prices":{"VTI":"1000.00","BND":"270.00"}}'
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *args):
            pass

    httpd = HTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=httpd.handle_request, daemon=True).start()
    settings.TRADING_URL = f"http://127.0.0.1:{httpd.server_address[1]}"
    try:
        got = prices.fetch_prices(["VTI", "BND"])
    finally:
        httpd.server_close()

    assert got == {"VTI": Decimal("1000.00"), "BND": Decimal("270.00")}


def test_user_events_show_outbox_rows_and_publish_state(api, funded_user):
    from django.utils import timezone

    from ledger.models import OutboxEvent

    body = api.get(f"/api/users/{funded_user['id']}/events").json()
    assert [e["event_type"] for e in body["events"]] == ["DepositCompleted"]
    assert body["events"][0]["amount"] == "1000.00"
    assert body["events"][0]["published_at"] is None

    OutboxEvent.objects.update(published_at=timezone.now())
    body = api.get(f"/api/users/{funded_user['id']}/events").json()
    assert body["events"][0]["published_at"] is not None


def test_user_events_unknown_user_is_404(api):
    assert api.get(f"/api/users/{uuid.uuid4()}/events").status_code == 404
