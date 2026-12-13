# CLAUDE.md — robo-ledger

Context for Claude Code. Read this before every task.

## What this project is
A mini robo-advisor backend, built as a portfolio project for a backend engineering role at a
regional investing platform. A user deposits money, picks a risk plan (e.g. 60% stocks / 40% bonds),
and the system buys fractional ETF shares to match, then rebalances when prices drift.

The point of the project is to show **production-grade backend habits**, not features:
data consistency, idempotency, event-driven microservices, resilience to third-party failures,
clean architecture, and tests that prove all of it.

## Architecture

```
Mobile/API client
      │  REST
      ▼
funding-service (Python / Django + DRF)        trading-service (Go, stdlib net/http)
  - users & accounts                            - consumes DepositCompleted
  - double-entry ledger (source of truth)       - fetches prices (Redis cache → Finnhub)
  - deposit API + payment webhook               - allocates per risk plan, fills fractional orders
  - idempotency (processed_webhooks)            - publishes OrderFilled
  - transactional outbox → Redis Streams        - scheduled rebalancer (drift > ±3%)
  - consumes OrderFilled → ledger postings
      │                                               │
      └──────────── Redis Streams ────────────────────┘
                 (events: DepositCompleted, OrderFilled)

Postgres: funding-service owns it. trading-service keeps its own tables (orders) in a separate
schema `trading` in the same Postgres instance (documented trade-off: one instance for simplicity,
separate schemas to keep ownership clear).
```

## The end-to-end use case (the demo)
1. `POST /api/deposits` {amount: "1000.00"} → creates a PENDING deposit, returns its id.
2. Fake payment provider calls `POST /api/webhooks/payments` {event_id, deposit_id, status: "succeeded"}.
3. Webhook handler inserts `event_id` into `processed_webhooks` (UNIQUE). Duplicate → 200 "already processed", no side effects.
4. In ONE DB transaction: ledger postings (incoming_payments −1000 AED, user cash +1000 AED) + outbox row `DepositCompleted`.
5. Outbox worker (`python manage.py run_outbox`) publishes unpublished rows to Redis Stream `events`, marks `published_at`. At-least-once delivery.
6. trading-service consumes `DepositCompleted`, gets prices (Redis cache, 60s TTL; Finnhub with 2s timeout, 3 retries with backoff; on failure order → `pending_price` and retried later), splits per plan, fills fractional orders, publishes `OrderFilled` (dedupe by event id).
7. funding-service consumes `OrderFilled` → ledger postings (see "Trades in the ledger").
8. `GET /api/portfolio` → balances computed from postings + current prices.
9. Rebalancer (Go, ticker) detects drift > ±3% from plan, issues sell/buy orders through the same flow.

## Ledger rules (non-negotiable)
- Every `LedgerTransaction` has ≥ 2 `Posting`s, and **postings sum to zero per asset**.
- Amounts are `Decimal`, never float. AED: 2 dp. Share quantities: 8 dp.
- Balances are never stored; they are `SUM(postings.amount)` for an account. No UPDATE on postings, ever (append-only). Corrections are new reversing transactions.
- `LedgerTransaction.reference` is UNIQUE → posting the same business event twice is impossible.
- All writes go through `ledger/services.py::post_transaction`. Views never create postings directly.

### Trades in the ledger
Different assets can't net to zero against each other, so trades use system clearing accounts:
```
Buy 0.6 VTI for 600 AED:
  user cash (AED)               −600
  broker clearing (AED)         +600
  broker inventory (VTI)        −0.6
  user holdings (VTI)           +0.6
```

## Repo layout
```
funding-service/   Django project (config/) + apps: ledger/ (postings, trades, integrity),
                   funding/ (users, deposits, webhook, portfolio), messaging/ (outbox relay, consumer),
                   web/ (demo UI: single static page served at /)
trading-service/   Go module, cmd-less: main.go + internal/{config,prices,orders,rebalance,store,
                   events,trading,httpapi,testdb}
docs/events.md     Redis Stream contract (keep both services consistent with it)
tests/e2e/         end-to-end + resilience tests against the compose stack
scripts/           demo.sh, fake_provider.py
docker-compose.yml postgres, redis, funding, funding-outbox, funding-consumer, trading
.github/workflows/ci.yml
```

## Conventions
- Python: Django 5, Django REST Framework, pytest + pytest-django. Business logic in `services.py`, not views or models. Type hints everywhere.
- Go: stdlib first (net/http, log/slog, context). Only add deps when clearly worth it (go-redis, pgx). Errors wrapped with `%w`. Every outbound call takes a `context.Context` with timeout.
- Config only via env vars (see `.env.example`). No secrets in code.
- Every feature lands with tests. Prefer tests that prove the invariants: duplicate webhook → single credit; crash between steps → no lost/double events; price API 500 → retried, not lost.
- Keep README's "Design decisions & trade-offs" section updated whenever you make a real decision.
- Small commits, conventional-commit messages (`feat(ledger): ...`, `test(trading): ...`).

## Commands
```
make up              # docker compose up --build (cp .env.example .env first)
make test            # python + go tests (DB/Redis integration tests skip unless configured)
make test-py         # cd funding-service && pytest
make test-go         # cd trading-service && go test ./...
make test-all        # throwaway Postgres/Redis (docker-compose.test.yml) + every test
make lint            # ruff check/format, go vet, gofmt
make e2e             # tests/e2e against the running stack
make e2e-resilience  # stops/starts containers mid-flow
./scripts/demo.sh    # curl + jq walkthrough
```

## Build order (roadmap)
- [x] Day 0: scaffold, ledger models, post_transaction with zero-sum invariant, health endpoints, CI
- [x] Day 1: accounts API, deposit API, payment webhook + idempotency, outbox write, fake provider script
- [x] Day 2: outbox worker → Redis Streams; Go consumer, price client (cache + timeout + retry), order fills
- [x] Day 3: OrderFilled consumer → trade postings, portfolio endpoint, rebalancer
- [x] Day 4: integration tests across services, README diagram + trade-offs, demo script/GIF
