"""Seed the system accounts every ledger posting relies on. Idempotent (get_or_create)."""
from django.db import migrations

SEED = [
    ("incoming_payments", "AED"),
    ("broker_clearing", "AED"),
    ("broker_inventory", "VTI"),
    ("broker_inventory", "BND"),
]


def seed(apps, schema_editor) -> None:
    Account = apps.get_model("ledger", "Account")
    for name, asset in SEED:
        Account.objects.get_or_create(
            owner_id=None, name=name, asset=asset, defaults={"kind": "system"}
        )


class Migration(migrations.Migration):
    dependencies = [("ledger", "0002_system_account_unique")]

    operations = [migrations.RunPython(seed, migrations.RunPython.noop)]
