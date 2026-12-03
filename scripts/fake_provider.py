#!/usr/bin/env python3
"""Fake payment provider: create a user + deposit, then confirm it via webhook TWICE.

The second webhook carries the same event_id, so the funding service must answer
"already_processed" and credit the user only once. Stdlib only, so it runs anywhere.

    FUNDING_URL=http://localhost:8000 python scripts/fake_provider.py --amount 1000.00
"""

import argparse
import json
import os
import sys
import urllib.error
import urllib.request
import uuid
from typing import Any

FUNDING_URL = os.environ.get("FUNDING_URL", "http://localhost:8000").rstrip("/")


def call(method: str, path: str, body: dict[str, Any] | None = None) -> tuple[int, Any]:
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(
        f"{FUNDING_URL}{path}",
        data=data,
        method=method,
        headers={"Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            return resp.status, json.loads(resp.read() or b"null")
    except urllib.error.HTTPError as exc:
        return exc.code, json.loads(exc.read() or b"null")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--amount", default="1000.00")
    parser.add_argument(
        "--plan", default="balanced", choices=["conservative", "balanced", "growth"]
    )
    parser.add_argument("--status", default="succeeded", choices=["succeeded", "failed"])
    args = parser.parse_args()

    email = f"demo-{uuid.uuid4().hex[:8]}@example.com"
    code, user = call("POST", "/api/users", {"email": email, "plan": args.plan})
    print(f"{'create user':<27}-> {code} {user}")
    if code != 201:
        return 1

    code, deposit = call("POST", "/api/deposits", {"user_id": user["id"], "amount": args.amount})
    print(f"{'create deposit':<27}-> {code} {deposit}")
    if code != 201:
        return 1

    event = {
        "event_id": f"evt_{uuid.uuid4().hex}",
        "deposit_id": deposit["id"],
        "status": args.status,
    }
    for attempt in ("webhook #1", "webhook #2 (same event_id)"):
        code, body = call("POST", "/api/webhooks/payments", event)
        print(f"{attempt:<27}-> {code} {body}")

    print(f"\nuser_id={user['id']}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
