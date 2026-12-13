"""Serves the single-page demo UI. The page itself is static; only its config is injected."""

import json
from functools import cache
from pathlib import Path

from django.conf import settings
from django.http import HttpRequest, HttpResponse

PAGE = Path(__file__).resolve().parent / "index.html"


@cache
def _template() -> str:
    return PAGE.read_text(encoding="utf-8")


def index(_request: HttpRequest) -> HttpResponse:
    config = json.dumps({"tradingUrl": settings.TRADING_PUBLIC_URL}).replace("<", "\\u003c")
    html = _template().replace("/*__CONFIG__*/{}", config, 1)
    resp = HttpResponse(html, content_type="text/html; charset=utf-8")
    # The page ships inside the image: never let a browser keep an old copy after a rebuild.
    resp["Cache-Control"] = "no-store"
    return resp
