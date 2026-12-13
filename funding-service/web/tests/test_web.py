import pytest


def test_index_serves_the_app_with_config(client, settings):
    settings.TRADING_PUBLIC_URL = "http://trading.test:9999"

    resp = client.get("/")

    assert resp.status_code == 200
    assert resp["Content-Type"].startswith("text/html")
    body = resp.content.decode()
    assert '"tradingUrl": "http://trading.test:9999"' in body
    assert "/*__CONFIG__*/" not in body
    assert resp["Cache-Control"] == "no-store"


def test_config_cannot_break_out_of_the_script_tag(client, settings):
    settings.TRADING_PUBLIC_URL = "</script><script>alert(1)</script>"

    body = client.get("/").content.decode()

    assert "</script><script>alert(1)" not in body


@pytest.mark.django_db
def test_api_still_works_next_to_the_page(client):
    assert client.get("/health").status_code == 200
