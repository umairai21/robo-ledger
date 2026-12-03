"""Thin HTTP layer: validate input, call a service, shape the response."""

from rest_framework import status
from rest_framework.exceptions import NotFound as HttpNotFound
from rest_framework.request import Request
from rest_framework.response import Response
from rest_framework.views import APIView

from ledger.models import Account, LedgerTransaction

from . import services
from .models import Deposit, UserProfile
from .portfolio import get_portfolio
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


def get_user_or_404(user_id: str) -> UserProfile:
    try:
        return UserProfile.objects.get(id=user_id)
    except UserProfile.DoesNotExist as exc:
        raise HttpNotFound("user not found") from exc


class PortfolioView(APIView):
    def get(self, _request: Request, user_id: str) -> Response:
        return Response(get_portfolio(get_user_or_404(user_id)))


class UserLedgerView(APIView):
    """The user's ledger transactions with ALL legs, so the double entry is visible."""

    def get(self, _request: Request, user_id: str) -> Response:
        user = get_user_or_404(user_id)
        account_ids = Account.objects.filter(owner_id=user.id).values("id")
        txns = (
            LedgerTransaction.objects.filter(postings__account_id__in=account_ids)
            .distinct()
            .order_by("-created_at")
            .prefetch_related("postings__account")[:100]
        )
        return Response(
            {
                "user_id": str(user.id),
                "transactions": [
                    {
                        "id": str(t.id),
                        "kind": t.kind,
                        "reference": t.reference,
                        "created_at": t.created_at.isoformat(),
                        "postings": [
                            {
                                "account": p.account.name,
                                "owner": "user" if p.account.owner_id else "system",
                                "asset": p.account.asset,
                                "amount": f"{p.amount.normalize():f}",
                            }
                            for p in t.postings.all()
                        ],
                    }
                    for t in txns
                ],
            }
        )
