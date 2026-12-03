from rest_framework.request import Request
from rest_framework.response import Response
from rest_framework.views import APIView

from .services import integrity_report


class IntegrityView(APIView):
    """Read-only re-check of the ledger invariants (>= 2 legs, zero-sum per asset)."""

    def get(self, _request: Request) -> Response:
        return Response(integrity_report())
