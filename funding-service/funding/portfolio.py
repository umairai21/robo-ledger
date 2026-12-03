"""Portfolio read model: quantities from the ledger, prices from trading-service."""

import uuid
from decimal import ROUND_HALF_UP, Decimal
from typing import Any

from django.db.models import Sum

from ledger.models import Account, Posting
from ledger.services import AED, balance, user_cash_account

from .models import UserProfile
from .plans import RISK_PLANS
from .prices import fetch_prices

CENTS = Decimal("0.01")
QTY = Decimal("0.00000001")
WEIGHT = Decimal("0.0001")


def _money(value: Decimal) -> str:
    return f"{value.quantize(CENTS, rounding=ROUND_HALF_UP):f}"


def _fixed(value: Decimal, places: Decimal) -> str:
    """Always fixed-point with exactly `places` decimals (never '0E-8')."""
    return f"{value.quantize(places, rounding=ROUND_HALF_UP):f}"


def holdings_quantities(user_id: uuid.UUID) -> dict[str, Decimal]:
    """Share balance per ticker, derived from postings in one query."""
    rows = (
        Posting.objects.filter(account__owner_id=user_id, account__kind=Account.Kind.USER_HOLDING)
        .values("account__asset")
        .annotate(total=Sum("amount"))
    )
    return {row["account__asset"]: row["total"] for row in rows}


def get_portfolio(user: UserProfile) -> dict[str, Any]:
    targets = RISK_PLANS[user.plan]
    quantities = holdings_quantities(user.id)
    tickers = sorted(set(targets) | {t for t, q in quantities.items() if q != 0})
    cash = balance(user_cash_account(user.id))

    prices = fetch_prices(tickers)
    stale = prices is None or any(t not in prices for t in tickers)
    prices = prices or {}

    values: dict[str, Decimal] = {}
    for t in tickers:
        if t in prices:
            values[t] = quantities.get(t, Decimal(0)) * prices[t]
    invested = sum(values.values(), Decimal(0)) if not stale else None

    holdings = []
    max_drift: Decimal | None = Decimal(0) if invested else None
    for t in tickers:
        weight = None
        if invested:
            weight = (values[t] / invested).quantize(WEIGHT, rounding=ROUND_HALF_UP)
            drift = abs(weight - targets.get(t, Decimal(0)))
            max_drift = max(max_drift or Decimal(0), drift)
        holdings.append(
            {
                "ticker": t,
                "quantity": _fixed(quantities.get(t, Decimal(0)), QTY),
                "price": _money(prices[t]) if t in prices else None,
                "market_value": _money(values[t]) if t in values else None,
                "weight": _fixed(weight, WEIGHT) if weight is not None else None,
                "target_weight": f"{targets[t]:.2f}" if t in targets else "0.00",
            }
        )

    return {
        "user_id": str(user.id),
        "plan": user.plan,
        "currency": AED,
        "cash": _money(cash),
        "holdings": holdings,
        "invested_value": _money(invested) if invested is not None else None,
        "total_value": _money(invested + cash) if invested is not None else None,
        "max_drift": _fixed(max_drift, WEIGHT) if max_drift is not None else None,
        "price_stale": stale,
    }
