import pytest

from messaging.worker import parse_duration


@pytest.mark.parametrize(
    ("raw", "seconds"),
    [("500ms", 0.5), ("2s", 2.0), ("1m", 60.0), ("30", 30.0), ("0.25", 0.25), (" 10s ", 10.0)],
)
def test_parse_duration_matches_go_style_env_values(raw, seconds):
    assert parse_duration(raw) == seconds


@pytest.mark.parametrize("raw", ["", "soon", "-1s", "1h30m", "5 minutes"])
def test_parse_duration_rejects_garbage(raw):
    with pytest.raises(ValueError):
        parse_duration(raw)
