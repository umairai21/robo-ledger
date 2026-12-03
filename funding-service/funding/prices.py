"""Client for trading-service's price endpoint. Never raises: the portfolio degrades instead."""

import json
import logging
import urllib.error
import urllib.parse
import urllib.request
from decimal import Decimal, InvalidOperation

from django.conf import settings

log = logging.getLogger(__name__)


def fetch_prices(tickers: list[str], *, timeout: float = 1.0) -> dict[str, Decimal] | None:
    """GET {TRADING_URL}/prices?tickers=... with a hard timeout. Returns whatever prices came
    back (possibly a subset), or None if trading-service is unreachable or answered garbage."""
    if not tickers:
        return {}
    query = urllib.parse.urlencode({"tickers": ",".join(tickers)})
    url = f"{settings.TRADING_URL.rstrip('/')}/prices?{query}"
    try:
        with urllib.request.urlopen(url, timeout=timeout) as resp:
            body = json.loads(resp.read(64 * 1024))
    except urllib.error.HTTPError as exc:
        try:
            body = json.loads(exc.read(64 * 1024))  # partial results come with an error status
        except (ValueError, OSError):
            log.warning("price service returned %s", exc.code)
            return None
    except (OSError, ValueError) as exc:  # URLError, timeouts, bad JSON
        log.warning("price service unavailable: %s", exc)
        return None
    try:
        return {str(t): Decimal(str(p)) for t, p in (body.get("prices") or {}).items()}
    except (AttributeError, InvalidOperation) as exc:
        log.warning("price service sent malformed prices: %s", exc)
        return None
