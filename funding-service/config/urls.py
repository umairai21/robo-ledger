from django.http import HttpRequest, JsonResponse
from django.urls import include, path


def health(_request: HttpRequest) -> JsonResponse:
    return JsonResponse({"status": "ok", "service": "funding"})


urlpatterns = [
    path("health", health),
    path("api/", include("funding.urls")),
    path("api/", include("ledger.urls")),
]
