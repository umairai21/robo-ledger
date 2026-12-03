import pytest
from rest_framework.test import APIClient


@pytest.fixture
def api() -> APIClient:
    return APIClient()


@pytest.fixture
def user(api):
    resp = api.post("/api/users", {"email": "ada@example.com", "plan": "balanced"}, format="json")
    assert resp.status_code == 201, resp.content
    return resp.json()


@pytest.fixture
def deposit(api, user):
    resp = api.post("/api/deposits", {"user_id": user["id"], "amount": "1000.00"}, format="json")
    assert resp.status_code == 201, resp.content
    return resp.json()


@pytest.fixture
def webhook(api):
    def fire(deposit_id: str, event_id: str = "evt_1", status: str = "succeeded"):
        return api.post(
            "/api/webhooks/payments",
            {"event_id": event_id, "deposit_id": deposit_id, "status": status},
            format="json",
        )

    return fire
