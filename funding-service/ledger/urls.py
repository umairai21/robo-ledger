from django.urls import path

from . import views

urlpatterns = [
    path("ledger/integrity", views.IntegrityView.as_view()),
]
