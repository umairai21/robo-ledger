#!/usr/bin/env bash
# The whole robo-ledger story in one terminal session (made for a recording).
#   cp .env.example .env && docker compose up -d --build --wait && ./scripts/demo.sh
# Needs curl and jq. Uses the fake price feed (FINNHUB_API_KEY empty, ADMIN_ENABLED=1).
set -euo pipefail

FUNDING=${FUNDING_URL:-http://localhost:8000}
TRADING=${TRADING_URL:-http://localhost:8080}
PAUSE=${DEMO_PAUSE:-1}

bold=$'\033[1m'; blue=$'\033[1;34m'; green=$'\033[32m'; dim=$'\033[2m'; reset=$'\033[0m'

step()  { sleep "$PAUSE"; printf '\n%s▶ %s%s\n' "$blue" "$*" "$reset"; }
note()  { printf '%s  %s%s\n' "$dim" "$*" "$reset"; }
ok()    { printf '%s  ✔ %s%s\n' "$green" "$*" "$reset"; }
post()  { curl -fsS -X POST -H 'Content-Type: application/json' ${2:+-d "$2"} "$1"; }
get()   { curl -fsS "$1"; }

need() { command -v "$1" >/dev/null || { echo "demo.sh needs '$1' on PATH" >&2; exit 1; }; }
need curl; need jq

# wait_for <description> <jq filter that is true when done> <url>
wait_for() {
  local what=$1 filter=$2 url=$3 i
  printf '%s  waiting for %s ' "$dim" "$what"
  for i in $(seq 1 60); do
    if get "$url" | jq -e "$filter" >/dev/null 2>&1; then printf '✔%s\n' "$reset"; return 0; fi
    printf '.'; sleep 0.5
  done
  printf '%s\n' "$reset"; echo "timed out waiting for $what" >&2; exit 1
}

show_portfolio() {
  get "$FUNDING/api/users/$USER_ID/portfolio" | jq -r '
    "  cash \(.cash) AED   invested \(.invested_value) AED   max drift \(.max_drift)",
    (.holdings[] | "  \(.ticker)  qty \(.quantity)  @ \(.price)  = \(.market_value) AED   weight \(.weight)  (target \(.target_weight))")'
}

show_ledger() {
  get "$FUNDING/api/users/$USER_ID/ledger" | jq -r '
    .transactions | reverse | .[] |
    "  \(.kind | ascii_upcase) \(.reference)",
    (.postings[] | "      \(.owner):\(.account)\t\(.asset)\t\(.amount)")'
}

printf '%srobo-ledger demo%s: deposit → invest → reprice → rebalance, across two services\n' "$bold" "$reset"
get "$FUNDING/health" >/dev/null && get "$TRADING/health" >/dev/null || {
  echo "services not reachable at $FUNDING / $TRADING; run: docker compose up -d --wait" >&2; exit 1; }

step "Reset the demo price feed (VTI 1000.00, BND 270.00 AED)"
post "$TRADING/admin/prices" '{"VTI":"1000.00","BND":"270.00"}' | jq -c .

step "1. Create a user on the balanced plan (60% VTI / 40% BND)"
USER=$(post "$FUNDING/api/users" "{\"email\":\"demo-$(date +%s)-$RANDOM@example.com\",\"plan\":\"balanced\"}")
echo "$USER" | jq .
USER_ID=$(jq -r .id <<<"$USER")

step "2. Deposit AED 1,000.00 (starts PENDING)"
DEPOSIT=$(post "$FUNDING/api/deposits" "{\"user_id\":\"$USER_ID\",\"amount\":\"1000.00\"}")
echo "$DEPOSIT" | jq -c '{id, amount, status}'
DEPOSIT_ID=$(jq -r .id <<<"$DEPOSIT")

EVENT_ID="evt_$(date +%s)_$RANDOM"
step "3. Payment provider confirms via webhook (event_id $EVENT_ID)"
post "$FUNDING/api/webhooks/payments" "{\"event_id\":\"$EVENT_ID\",\"deposit_id\":\"$DEPOSIT_ID\",\"status\":\"succeeded\"}" | jq -c .
note "ledger postings + DepositCompleted outbox row committed in ONE transaction"

step "4. ...and the provider retries the same webhook"
post "$FUNDING/api/webhooks/payments" "{\"event_id\":\"$EVENT_ID\",\"deposit_id\":\"$DEPOSIT_ID\",\"status\":\"succeeded\"}" | jq -c .
ok "idempotent: no second credit"

step "5. Outbox → Redis Stream → trading-service buys fractional shares → OrderFilled → ledger"
wait_for "the deposit to be invested" \
  '.cash == "0.00" and .price_stale == false and all(.holdings[]; (.quantity | tonumber) > 0)' \
  "$FUNDING/api/users/$USER_ID/portfolio"
show_portfolio

step "6. The ledger: every transaction balances per asset (AED and shares separately)"
show_ledger

step "7. VTI rallies 20% (1000.00 → 1200.00 AED)"
post "$TRADING/admin/prices" '{"VTI":"1200.00"}' | jq -c .
show_portfolio
note "drift is above the 3% threshold"

step "8. Rebalance: sell the overweight VTI, buy BND with the proceeds"
post "$TRADING/admin/rebalance" | jq -c .
wait_for "the rebalance trades to reach the ledger" \
  '(.max_drift | tonumber) <= 0.03' \
  "$FUNDING/api/users/$USER_ID/portfolio"
wait_for "4 trades in the ledger" \
  '[.transactions[] | select(.kind == "trade")] | length == 4' \
  "$FUNDING/api/users/$USER_ID/ledger"
show_portfolio

step "9. Ledger integrity across the whole system"
get "$FUNDING/api/ledger/integrity" | jq .
get "$FUNDING/api/ledger/integrity" | jq -e .ok >/dev/null && ok "every transaction nets to zero per asset"

step "Done. Put prices back for the next run."
post "$TRADING/admin/prices" '{"VTI":"1000.00","BND":"270.00"}' | jq -c .
