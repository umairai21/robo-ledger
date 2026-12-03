"""Risk plans: target weight per ticker. Weights are Decimal and must sum to exactly 1."""

from decimal import Decimal

RISK_PLANS: dict[str, dict[str, Decimal]] = {
    "conservative": {"VTI": Decimal("0.30"), "BND": Decimal("0.70")},
    "balanced": {"VTI": Decimal("0.60"), "BND": Decimal("0.40")},
    "growth": {"VTI": Decimal("0.80"), "BND": Decimal("0.20")},
}

for _name, _weights in RISK_PLANS.items():
    assert sum(_weights.values()) == Decimal("1"), f"plan {_name} does not sum to 1"


def plan_payload(plan: str) -> dict[str, str]:
    """Wire format used in events: {"VTI": "0.60", "BND": "0.40"}."""
    return {ticker: f"{weight:.2f}" for ticker, weight in RISK_PLANS[plan].items()}
