"""Thin HTTP layer: validate input, call a service, shape the response."""

from rest_framework import status
from rest_framework.exceptions import NotFound as HttpNotFound
from rest_framework.request import Request
from rest_framework.response import Response
from rest_framework.views import APIView

from . import services
from .models import Deposit
from .serializers import (
    DepositCreateSerializer,
    DepositSerializer,
    PaymentWebhookSerializer,
    UserCreateSerializer,
    UserSerializer,
)


class UserCreateView(APIView):
    def post(self, request: Request) -> Response:
        data = UserCreateSerializer(data=request.data)
        data.is_valid(raise_exception=True)
        try:
            user = services.create_user(**data.validated_data)
        except services.Conflict as exc:
            return Response({"detail": str(exc)}, status=status.HTTP_409_CONFLICT)
        return Response(UserSerializer(user).data, status=status.HTTP_201_CREATED)


class DepositCreateView(APIView):
    def post(self, request: Request) -> Response:
        data = DepositCreateSerializer(data=request.data)
        data.is_valid(raise_exception=True)
        try:
            deposit = services.create_deposit(**data.validated_data)
        except services.NotFound as exc:
            raise HttpNotFound(str(exc)) from exc
        return Response(DepositSerializer(deposit).data, status=status.HTTP_201_CREATED)


class DepositDetailView(APIView):
    def get(self, _request: Request, deposit_id: str) -> Response:
        try:
            deposit = Deposit.objects.select_related("user").get(id=deposit_id)
        except Deposit.DoesNotExist as exc:
            raise HttpNotFound("deposit not found") from exc
        return Response(DepositSerializer(deposit).data)


class PaymentWebhookView(APIView):
    def post(self, request: Request) -> Response:
        data = PaymentWebhookSerializer(data=request.data)
        data.is_valid(raise_exception=True)
        try:
            result = services.handle_payment_webhook(**data.validated_data)
        except services.NotFound as exc:
            raise HttpNotFound(str(exc)) from exc
        body: dict[str, str] = {"status": result.status}
        if result.deposit is not None:
            body["deposit_status"] = result.deposit.status
        return Response(body)
