from django.http import HttpRequest, JsonResponse
from django.urls import include, path

from web.views import index


def health(_request: HttpRequest) -> JsonResponse:
    return JsonResponse({"status": "ok", "service": "funding"})


urlpatterns = [
    path("", index),
    path("health", health),
    path("api/", include("funding.urls")),
    path("api/", include("ledger.urls")),
]
