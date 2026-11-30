from django.http import JsonResponse
from django.urls import include, path


def health(_request):
    return JsonResponse({"status": "ok", "service": "funding"})


urlpatterns = [
    path("health", health),
    path("api/", include("ledger.urls")),
]
