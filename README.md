# robo-ledger

A mini robo-advisor backend: deposit money, pick a risk plan, and the system invests it in fractional
ETF shares, then keeps the portfolio on target as prices move.

Built to practise what real fintech backends need: **double-entry accounting, idempotent payment
webhooks, transactional outbox messaging, event-driven microservices (Python + Go), and resilience
against flaky third-party APIs.**

## Architecture

```
client ──REST──▶ funding-service (Django)  ──Redis Streams──▶  trading-service (Go)
                   │  ledger, deposits,     ◀── OrderFilled ──    prices, orders,
                   │  webhooks, outbox                            rebalancer
                   ▼                                              │
                Postgres  ◀───────────────────────────────────────┘
                                         Redis (streams + price cache)
```

## What happens when a user deposits AED 1,000
1. `POST /api/deposits` creates a pending deposit.
2. The payment provider's webhook confirms it; duplicate webhooks are ignored (idempotency key).
3. Ledger postings + a `DepositCompleted` outbox event are written in **one** DB transaction.
4. The outbox worker publishes the event to Redis Streams.
5. The Go trading service fetches prices (cached, with timeout + retries), buys 60% VTI / 40% BND as fractional shares, and emits `OrderFilled`.
6. The funding service records the trades in the ledger; `GET /api/portfolio` shows the result.

## Run it
```bash
cp .env.example .env
make up          # postgres, redis, funding-service :8000, trading-service :8080
make test
```

## Design decisions & trade-offs
- **Balances are derived, never stored.** A balance is the sum of append-only postings. Slower to read, impossible to silently corrupt. (Next step at scale: periodic balance snapshots.)
- **Postings must sum to zero per asset.** Trades go through clearing accounts so AED and shares never net against each other.
- **Transactional outbox instead of publishing directly.** Writing the event in the same DB transaction as the ledger means a crash can't leave money recorded with no event sent.
- **One Postgres instance, separate schemas per service.** Simpler to run locally; in production each service would own its own database.
- **Webhook idempotency = unique `event_id` row + row lock, in one transaction.** The `processed_webhooks` insert, the deposit `SELECT ... FOR UPDATE`, the postings and the outbox row commit together. Concurrent duplicates block on the unique index and then see "already processed"; different event ids for the same deposit serialise on the row lock and only a `PENDING` deposit can change state. The `deposit:<id>` ledger reference is a third backstop.
- **Unknown deposit → 404 and the idempotency row rolls back.** Otherwise a webhook that raced ahead of our own DB write would be marked "processed" forever and silently lost.
- **Terminal deposits answer 200 `ignored`, not 4xx.** Providers retry on non-2xx; a late "succeeded" for an already-completed or failed deposit must not be retried forever, and must not credit twice.
- **Money crosses the wire as strings** (`"1000.00"`). The API rejects JSON numbers for amounts so no float ever touches a balance.
- **System accounts get a partial unique index.** Postgres treats `NULL` owner ids as distinct, so `UNIQUE(owner_id, name, asset)` alone would allow two `incoming_payments` accounts. They are seeded by a data migration; per-ticker inventory accounts are created lazily with `get_or_create`.

## What I'd do next
Auth (JWT), Kubernetes manifests, OpenTelemetry tracing, balance snapshots, a real broker sandbox.
