from django.urls import path

from . import views

urlpatterns = [
    path("users", views.UserCreateView.as_view()),
    path("deposits", views.DepositCreateView.as_view()),
    path("deposits/<uuid:deposit_id>", views.DepositDetailView.as_view()),
    path("webhooks/payments", views.PaymentWebhookView.as_view()),
]
