from decimal import Decimal
from typing import Any

from rest_framework import serializers

from .models import Deposit, UserProfile
from .services import MAX_DEPOSIT, MIN_DEPOSIT


class MoneyField(serializers.DecimalField):
    """Money is accepted only as a JSON string ("1000.00"), never a JSON number (float)."""

    def to_internal_value(self, data: Any) -> Decimal:
        if not isinstance(data, str):
            self.fail("invalid")
        return super().to_internal_value(data)


class UserCreateSerializer(serializers.Serializer):
    email = serializers.EmailField()
    plan = serializers.ChoiceField(choices=UserProfile.Plan.choices)


class UserSerializer(serializers.ModelSerializer):
    class Meta:
        model = UserProfile
        fields = ["id", "email", "plan", "created_at"]


class DepositCreateSerializer(serializers.Serializer):
    user_id = serializers.UUIDField()
    amount = MoneyField(
        max_digits=10, decimal_places=2, min_value=MIN_DEPOSIT, max_value=MAX_DEPOSIT
    )


class DepositSerializer(serializers.ModelSerializer):
    user_id = serializers.UUIDField(source="user.id", read_only=True)

    class Meta:
        model = Deposit
        fields = ["id", "user_id", "amount", "status", "created_at"]


class PaymentWebhookSerializer(serializers.Serializer):
    event_id = serializers.CharField(max_length=128)
    deposit_id = serializers.UUIDField()
    status = serializers.ChoiceField(choices=["succeeded", "failed"])
