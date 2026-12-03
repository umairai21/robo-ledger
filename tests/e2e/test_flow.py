"""The whole story, across both services, through Redis Streams and Postgres."""

import uuid
from decimal import Decimal

from conftest import THRESHOLD, Api, fully_invested, holdings, wait_until


def test_deposit_invest_reprice_rebalance(api: Api, base_prices):
    # 1. A balanced (60/40) user deposits AED 1,000.
    user = api.create_user("balanced")
    deposit = api.deposit(user["id"], "1000.00")
    assert deposit["status"] == "PENDING"

    # 2. The provider confirms - twice, as providers do.
    event_id = f"evt_{uuid.uuid4().hex}"
    assert api.webhook(deposit["id"], event_id)["status"] == "processed"
    assert api.webhook(deposit["id"], event_id) == {"status": "already_processed"}

    # 3. Outbox -> stream -> trading fills orders -> OrderFilled -> ledger.
    def invested() -> dict | None:
        p = api.portfolio(user["id"])
        return p if fully_invested(p) else None

    portfolio = wait_until(invested, what="the deposit to be invested")
    h = holdings(portfolio)
    assert abs(Decimal(h["VTI"]["weight"]) - Decimal("0.60")) <= Decimal("0.001")
    assert abs(Decimal(h["BND"]["weight"]) - Decimal("0.40")) <= Decimal("0.001")
    assert Decimal(portfolio["total_value"]) <= Decimal("1000.00")
    assert Decimal(portfolio["total_value"]) >= Decimal("999.99")

    # 4. The cash was credited exactly once despite the duplicate webhook.
    ledger = api.ledger(user["id"])
    deposits = [t for t in ledger if t["kind"] == "deposit"]
    assert len(deposits) == 1
    credit = [p for p in deposits[0]["postings"] if p["owner"] == "user"]
    assert [Decimal(p["amount"]) for p in credit] == [Decimal("1000")]
    assert len([t for t in ledger if t["kind"] == "trade"]) == 2

    # 5. VTI rallies 20%: the portfolio drifts past the threshold.
    api.set_prices({"VTI": "1200.00"})
    drifted = api.portfolio(user["id"])
    assert Decimal(drifted["max_drift"]) > THRESHOLD

    # 6. Rebalance (the background ticker may get there first; either way works).
    api.rebalance()

    def back_on_target() -> dict | None:
        p = api.portfolio(user["id"])
        trades = [t for t in api.ledger(user["id"]) if t["kind"] == "trade"]
        return p if Decimal(p["max_drift"]) <= THRESHOLD and len(trades) == 4 else None

    rebalanced = wait_until(back_on_target, what="the rebalance trades to reach the ledger")
    assert Decimal(rebalanced["cash"]) >= 0
    assert Decimal(holdings(rebalanced)["VTI"]["quantity"]) < Decimal("0.6")
    assert Decimal(holdings(rebalanced)["BND"]["quantity"]) > Decimal("1.48148148")

    # 7. Every ledger transaction in the system nets to zero per asset.
    report = api.integrity()
    assert report["ok"], report["violations"]


def test_failed_payment_never_reaches_trading(api: Api, base_prices):
    user = api.create_user("growth")
    deposit = api.deposit(user["id"], "500.00")

    assert api.webhook(deposit["id"], f"evt_{uuid.uuid4().hex}", status="failed")["status"] == (
        "processed"
    )

    portfolio = api.portfolio(user["id"])
    assert portfolio["cash"] == "0.00"
    assert all(Decimal(h["quantity"]) == 0 for h in portfolio["holdings"])
    assert api.ledger(user["id"]) == []
