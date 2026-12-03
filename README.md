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
- **Outbox relays use `FOR UPDATE SKIP LOCKED` and XADD before COMMIT.** Several relays can run side by side without sending the same row at the same time, and a crash between XADD and COMMIT re-sends rather than drops (at-least-once). Every consumer therefore dedupes on `event_id` (trading: `processed_events`; funding: the unique `order:<id>` ledger reference).
- **One stream, one consumer group per service, group created from id `0`.** A service that starts late, or after a restart, still sees every event. Each group acks event types it does not handle. A handler error leaves the entry pending, and `XAUTOCLAIM` retries it after `CONSUMER_RECLAIM_IDLE`. Malformed events are logged and acked, not retried forever (a DLQ is on the next-steps list).
- **A price outage does not block the stream.** After 3 retries (exponential backoff + jitter, 2s timeout per attempt, retrying only network errors, 5xx and 429) the order is saved as `PENDING_PRICE`, the event is acked, and a background retrier fills it once prices return. Retrying the event itself would stall every other user's deposit behind one flaky API.
- **No DB transaction is held open across network calls.** Prices are fetched first; the transaction then does only local writes (processed event, plan, orders, positions, outbox).
- **Fill rounding: truncate quantity, then round notional.** `qty = trunc8(budget / price)` and `notional = round2(qty × price)`. Since `qty × price ≤ budget` and the budget is a 2dp amount, the notional can never exceed it, so cash never goes negative. Deposit allocations round down per ticker and give the leftover cents to the last ticker, so they sum to the deposit exactly. Randomised tests check both rules.
- **Fake price feed when `FINNHUB_API_KEY` is empty.** VTI 1000.00 / BND 270.00 AED, changeable through `POST /admin/prices` (written through the Redis cache). The whole demo then runs offline and gives the same result every time. Live quotes are USD, converted at the fixed AED peg of 3.6725.
- **Go integration tests use real Postgres and Redis, in dedicated databases.** They skip when `TEST_DATABASE_URL` / `TEST_REDIS_URL` are unset, so `go test ./...` works anywhere, and they never touch a running stack's data.
- **Ledger append-only is enforced by the database.** A trigger rejects `UPDATE`/`DELETE` on postings and ledger transactions, so the rule holds even against a bug or a manual `psql` session. `GET /api/ledger/integrity` re-checks "≥ 2 postings, zero-sum per asset" across the whole ledger.
- **OrderFilled idempotency comes from the ledger reference.** `order:<order_id>` is unique, so funding needs no separate processed-events table: a redelivery, or the same order under a new event id, posts nothing.
- **Portfolio degrades instead of failing.** Quantities come from the ledger (the source of truth); prices come from trading-service with a 1s timeout. If prices are missing, the response still lists quantities, with `"price_stale": true`.
- **Rebalancing: sells first, buys funded only by the proceeds.** Each overweight ticker sells its excess (quantity truncated, capped at the position). The proceeds are split across underweight tickers by shortfall, using the never-overspend fill rule. Net cash is ≥ 0 (cents at most) and positions can't go negative (a DB `CHECK` too). A drift exactly at the threshold does not trade; only drift *beyond* it does.
- **One price snapshot per rebalance pass; one row lock per user.** `SELECT ... FOR UPDATE` on the user's plan serialises the ticker, the admin endpoint, other replicas and concurrent deposits for that user. Users with `PENDING_PRICE` orders, or missing prices, are skipped this pass rather than traded on partial data.
- **The ledger can briefly show negative cash during a rebalance.** Sells are published before buys, and the consumer is sequential, so this only happens if a SELL fails processing and is retried after its BUY. The ledger records what the broker did; it doesn't enforce cash ≥ 0. Trading only ever spends sale proceeds, so the final balance is never negative.
- **`GET /prices` is always on; only `/admin/*` is gated by `ADMIN_ENABLED`.** The portfolio endpoint depends on `GET /prices`, and it is read-only.

## What I'd do next
Auth (JWT), Kubernetes manifests, OpenTelemetry tracing, balance snapshots, a real broker sandbox.
