# robo-ledger

[![CI](https://github.com/umairai21/robo-ledger/actions/workflows/ci.yml/badge.svg)](https://github.com/umairai21/robo-ledger/actions/workflows/ci.yml)

A mini robo-advisor backend. A customer deposits money and picks a risk plan (say 60% stocks /
40% bonds). The system invests the money in fractional ETF shares, then rebalances the portfolio
when prices drift.

The features are deliberately small. The point is the **production habits a fintech backend
needs**, each backed by tests:

- **Double-entry ledger.** Every money movement is a set of postings that sum to zero per asset. Balances are derived, never stored, and the database rejects edits to history.
- **Idempotent payment webhooks.** The same bank event can arrive twice, or concurrently, and the customer is credited exactly once.
- **Transactional outbox.** Ledger changes and the events announcing them commit together, so a crash can't lose or invent an event.
- **Event-driven microservices.** A Python service and a Go service talk only through a Redis Stream, with at-least-once delivery and idempotent consumers.
- **Resilience to flaky third parties.** The price API gets timeouts, retries with backoff and a cache. When it's down, orders wait in `PENDING_PRICE` and nothing is lost.

![Live demo: customer app on the left, the backend's view on the right](docs/demo.png)

*The built-in demo UI. Left: the customer's app. Right: each step of the latest deposit, a
plain-English feed of what the backend just did, and the raw ledger, orders and outbox.*

## Tech stack

| Part | Built with |
|---|---|
| **funding-service** (accounts, deposits, ledger, webhook, portfolio) | Python 3.12 · Django 5 · Django REST Framework · gunicorn |
| **trading-service** (prices, orders, rebalancer) | Go 1.22 · stdlib `net/http` · `log/slog` · pgx · go-redis · shopspring/decimal |
| **Storage & messaging** | PostgreSQL 16 (one schema per service) · Redis 7 Streams + price cache |
| **Prices** | Finnhub API, or a deterministic offline fake feed (the default) |
| **Quality** | pytest · Go tests incl. `-race` · end-to-end + container-restart tests · ruff · GitHub Actions |
| **Demo UI** | One static HTML page with no framework or build step, served by Django |

## Quick start

You only need **[Docker Desktop](https://www.docker.com/products/docker-desktop/)** (or Docker
Engine with Compose). Python, Go, Postgres and Redis all run in containers. No API key is
needed.

```bash
git clone https://github.com/umairai21/robo-ledger.git
cd robo-ledger
cp .env.example .env
docker compose up -d --build --wait     # first build takes a few minutes
```

Then open **http://localhost:8000/**. Ports 8000 and 8080 need to be free.

### Try this in the demo
1. **Open an account** and pick a plan, then **deposit** 1,000. It waits as `PENDING`, as a real bank transfer would.
2. Click **Confirm** (you're playing the bank). Watch the five steps go green: cash credited → event sent to the stream → Go service buys the shares → trades posted to the ledger. It takes about a second.
3. Click **Send again** to replay the exact same webhook. The feed says `already_processed`, and your balance doesn't change.
4. Click **VTI +20%**. The stock side of the portfolio is now overweight. Click **Rebalance** to sell some VTI, buy BND and land back on target.
5. Open the **Ledger** tab. Every transaction is marked "sums to zero ✓", and the header badge re-checks the whole ledger.

Prefer the terminal? `./scripts/demo.sh` tells the same story with curl and jq, and
`python scripts/fake_provider.py` plays the payment provider (a deposit plus a duplicate webhook).

### Stop it

```bash
docker compose stop        # stop; data is kept
docker compose down -v     # remove everything, including the database
```

## Architecture

```mermaid
flowchart LR
    client([client / payment provider])

    subgraph funding["funding-service · Django + DRF"]
        api["REST API<br/>users · deposits · webhook<br/>portfolio · ledger"]
        outbox["run_outbox<br/>(outbox relay)"]
        consumer["run_consumer<br/>(OrderFilled → ledger)"]
    end

    subgraph trading["trading-service · Go"]
        tconsumer["consumer group<br/>trading-svc"]
        engine["allocate · fill<br/>rebalancer · retrier"]
        toutbox["outbox publisher"]
        prices["price client<br/>timeout + retry"]
    end

    pg[("Postgres<br/>public: ledger (funding)<br/>trading: orders, positions")]
    redis[("Redis<br/>Stream 'events'<br/>price cache")]
    finnhub[(Finnhub<br/>or fake feed)]

    client -- REST --> api
    api -- "postings + outbox row<br/>(one tx)" --> pg
    outbox -- "SKIP LOCKED → XADD" --> redis
    redis -- DepositCompleted --> tconsumer
    tconsumer --> engine
    engine --> prices
    prices -- cache --> redis
    prices -- "2s timeout, 3 retries" --> finnhub
    engine -- "orders + positions + outbox (one tx)" --> pg
    toutbox -- XADD OrderFilled --> redis
    redis -- OrderFilled --> consumer
    consumer -- "trade postings" --> pg
    api -- "GET /prices (1s timeout)" --> trading
```

Both services share one Postgres instance but own separate schemas, and they talk only through
the `events` Redis Stream and the read-only `GET /prices`. The wire contract is in
**[docs/events.md](docs/events.md)**.

## What happens when a user deposits AED 1,000

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant P as Payment provider
    participant F as funding API
    participant O as run_outbox
    participant S as Redis Stream
    participant T as trading-service
    participant K as run_consumer

    C->>F: POST /api/deposits {amount: "1000.00"}
    F-->>C: 201 PENDING
    P->>F: POST /api/webhooks/payments (event_id)
    Note over F: ONE tx: processed_webhooks insert,<br/>lock deposit, postings, outbox row
    F-->>P: 200 processed
    P->>F: same webhook again
    F-->>P: 200 already_processed (no side effects)
    O->>S: XADD DepositCompleted
    S->>T: XREADGROUP (trading-svc)
    Note over T: prices (cache → Finnhub)<br/>ONE tx: processed_events, BUY orders,<br/>positions, OrderFilled outbox rows
    T->>S: XADD OrderFilled ×2
    S->>K: XREADGROUP (funding-svc)
    Note over K: post_transaction(reference order:{order_id})
    C->>F: GET /api/users/{id}/portfolio
    F->>T: GET /prices (1s timeout)
    F-->>C: cash 0.00 · VTI 60% · BND 40%
```

When prices later move, the rebalancer (every `REBALANCE_INTERVAL`, or `POST /admin/rebalance`)
sells the overweight ticker and buys the underweight one with the proceeds. Those trades travel
through the same outbox → `OrderFilled` → ledger path.

## Configuration

Everything is configured with environment variables; `.env.example` lists them all with working
defaults. The ones you might change:

| Variable | Default | Purpose |
|---|---|---|
| `FINNHUB_API_KEY` | *(empty)* | Empty → deterministic fake prices (VTI 1000.00, BND 270.00 AED), fully offline. Set it for live quotes, converted from USD at the AED peg |
| `REBALANCE_INTERVAL` / `REBALANCE_THRESHOLD` | `60s` / `0.03` | How often the rebalancer runs, and the drift (±3%) that triggers a trade |
| `ADMIN_ENABLED` | `1` | Enables `/admin/*` on trading (price moves, rebalance now, order list). Turn it off anywhere public |
| `TRADING_PUBLIC_URL`, `CORS_ALLOW_ORIGINS` | `localhost` URLs | Where the browser reaches trading, and which page origins may call it. Change both if you host the demo elsewhere |

## API

**funding-service** (`:8000`)

| Method | Path                               | What it does                                                 |
|--------|------------------------------------|--------------------------------------------------------------|
| POST   | `/api/users`                       | `{email, plan}` → user + AED cash account. Plans: `conservative`, `balanced`, `growth` |
| POST   | `/api/deposits`                    | `{user_id, amount: "1000.00"}` → `PENDING` deposit (0.01 – 1,000,000, max 2dp, string only) |
| GET    | `/api/deposits/{id}`               | Deposit status                                               |
| POST   | `/api/webhooks/payments`           | `{event_id, deposit_id, status: succeeded\|failed}`; idempotent on `event_id` |
| GET    | `/api/users/{id}/portfolio`        | Cash, holdings, prices, market value, current vs target weights, `price_stale` |
| GET    | `/api/users/{id}/ledger`           | The user's ledger transactions with every leg               |
| GET    | `/api/users/{id}/events`           | The user's outbox rows (`DepositCompleted`), with `published_at` once relayed |
| GET    | `/api/ledger/integrity`            | Re-checks every transaction: ≥ 2 postings, zero-sum per asset |
| GET    | `/health`                          | Liveness                                                     |
| GET    | `/`                                | Demo UI (see above)                                          |

**trading-service** (`:8080`)

| Method | Path               | What it does                                                         |
|--------|--------------------|----------------------------------------------------------------------|
| GET    | `/prices?tickers=` | Latest AED prices (cached)                                           |
| POST   | `/admin/prices`    | `{"VTI": "1200.00"}`: move the fake feed. Only when `ADMIN_ENABLED=1` |
| POST   | `/admin/rebalance` | Run a rebalance pass now. Only when `ADMIN_ENABLED=1`               |
| GET    | `/admin/orders?user_id=` | A user's orders (status, reason, fill qty/price). Only when `ADMIN_ENABLED=1` |
| GET    | `/health`          | Liveness (also `trading-service -healthcheck` for Docker)            |

## Tests

| Command               | What runs                                                                    |
|-----------------------|------------------------------------------------------------------------------|
| `make test`           | Python + Go unit tests. DB/Redis integration tests skip unless configured    |
| `make test-all`       | Starts throwaway Postgres/Redis (`docker-compose.test.yml`) and runs **everything**, including the Postgres concurrency tests |
| `make lint`           | `ruff check`, `ruff format --check`, `go vet`, `gofmt`                       |
| `make e2e`            | `tests/e2e/test_flow.py` against the running stack                           |
| `make e2e-resilience` | Stops `trading` (then `funding-consumer`) mid-flow, restarts it, and asserts the deposit still completes |

No `make` (e.g. on Windows)? The targets are thin wrappers: `cd funding-service && pytest` and
`cd trading-service && go test ./...` run the unit tests directly; see the `Makefile` for the rest.

Run the e2e suites against a running stack: `docker compose up -d --wait`, then
`pip install -r tests/e2e/requirements.txt`. The resilience suite really stops containers, so
don't point it at a stack you're demoing from. CI runs all of the above: unit tests with Go's
`-race`, lint, compose + e2e + resilience + the demo script.

Invariants with a dedicated test:

- Duplicate webhook (sequential, or 8 concurrent threads on Postgres) → exactly one credit and one outbox event.
- Failed payment → no postings; unknown deposit → 404 and nothing recorded.
- Outbox crash between XADD and COMMIT → re-sent, never lost; rows locked by another relay are skipped.
- Price API returns 500 → retried with backoff; after 3 retries → order `PENDING_PRICE` → filled by the retrier once prices return. A cache hit skips HTTP.
- Duplicate `DepositCompleted` (sequential and concurrent) → no duplicate orders.
- Allocation and fills never overspend (randomised over 20,000 cases); rebalancing never overspends or goes negative (3,000 cases).
- SELL legs balance per asset; duplicate `OrderFilled` → single posting; `UPDATE`/`DELETE` on postings is rejected by the database.
- 64/36 → back to 60/40; no trade at or under the threshold.
- End to end: deposit, double webhook, invest, +20% VTI, rebalance; the whole ledger still nets to zero.

## Design decisions & trade-offs

**Money and the ledger**
- **Balances are derived, never stored.** A balance is the sum of append-only postings: slower to read, impossible to silently corrupt. At scale I'd add periodic balance snapshots.
- **Postings must sum to zero per asset.** Trades go through system clearing and inventory accounts, so AED and shares never net against each other (see CLAUDE.md, "Trades in the ledger").
- **Append-only is enforced by the database.** A trigger rejects `UPDATE`/`DELETE` on postings and ledger transactions, so the rule holds even against a bug or a manual `psql` session. `GET /api/ledger/integrity` re-checks the invariants across the whole ledger.
- **System accounts get a partial unique index.** Postgres treats `NULL` owner ids as distinct, so `UNIQUE(owner_id, name, asset)` alone would allow two `incoming_payments` accounts. They are seeded by a data migration; per-ticker inventory accounts are created lazily.
- **Money crosses the wire as strings** (`"1000.00"`). The API rejects JSON numbers for amounts, and Finnhub quotes are parsed as `json.Number`, so no float ever touches a balance.
- **Fill rounding: truncate the quantity, then round the notional.** `qty = trunc8(budget / price)` and `notional = round2(qty × price)`. Since `qty × price ≤ budget` and the budget is a 2dp amount, the notional can never exceed it, so cash never goes negative. Allocations round down per ticker and give the leftover cents to the last ticker, so they sum to the deposit exactly.

**Idempotency and delivery**
- **Transactional outbox instead of publishing directly.** The event row is written in the same DB transaction as the ledger change. A crash can't leave money recorded with no event, or an event for money that was never recorded. The cost is a relay process and a little latency.
- **Webhook idempotency = unique `event_id` row + row lock, in one transaction.** Concurrent duplicates block on the unique index and then see "already processed". Different event ids for the same deposit serialise on `SELECT ... FOR UPDATE`, and only a `PENDING` deposit can change state. The unique `deposit:<id>` ledger reference is a third backstop.
- **Unknown deposit → 404, and the idempotency row rolls back.** Otherwise a webhook that raced ahead of our own write would be marked "processed" forever and lost.
- **Terminal deposits answer 200 `ignored`, not 4xx.** Providers retry on non-2xx, and a late "succeeded" for a completed or failed deposit must neither credit twice nor retry forever.
- **Relays use `FOR UPDATE SKIP LOCKED` and XADD before COMMIT.** Several relays can run side by side without sending the same row at the same time, and a crash between XADD and COMMIT re-sends rather than drops. That makes delivery at-least-once.
- **At-least-once delivery + idempotent consumers.** Trading dedupes on `event_id` (`processed_events`, inserted in the same transaction as the orders; a unique `(source_event_id, ticker)` index backs it up). Funding dedupes on the unique `order:<id>` ledger reference, so it needs no extra table.
- **One stream, one consumer group per service, created from id `0`.** A service that starts late or restarts still sees every event; each group acks types it doesn't handle. A handler error leaves the entry pending, and `XAUTOCLAIM` retries it after `CONSUMER_RECLAIM_IDLE`. Malformed events are logged and acked instead of blocking the group (a DLQ is the next step).

**Resilience**
- **A price outage does not block the stream.** Each Finnhub call has a 2s timeout and gets 3 retries with exponential backoff and jitter, only for network errors, 5xx and 429. If it still fails, the order is saved as `PENDING_PRICE`, the event is acked, and a background retrier fills the order later. Retrying the event itself would stall every other user behind one flaky API.
- **No DB transaction is held open across network calls.** Prices are fetched first; the transaction then does only local writes.
- **Price cache failures degrade, never fail.** If Redis is down, prices are slower, not unavailable.
- **Portfolio degrades instead of failing.** Quantities come from the ledger (the source of truth) and prices from trading-service with a 1s timeout. Without prices, the response still lists quantities, with `"price_stale": true`.
- **Every service has a healthcheck.** The workers touch a heartbeat file each loop, and the distroless Go image checks itself via `trading-service -healthcheck`.

**Rebalancing**
- **Sells first, and buys use only the sale proceeds.** Each overweight ticker sells its excess (truncated, capped at the position). The proceeds are split across underweight tickers by shortfall, using the never-overspend fill rule. Net cash ≥ 0 and positions can't go negative (also a DB `CHECK`). Drift exactly at the threshold doesn't trade; only drift *beyond* it does.
- **One price snapshot per pass; one row lock per user.** `SELECT ... FOR UPDATE` on the user's plan serialises the ticker, the admin endpoint, other replicas and concurrent deposits for that user. Users with `PENDING_PRICE` orders or missing prices are skipped this pass rather than traded on partial data.
- **The ledger can briefly show negative cash mid-rebalance.** It only happens if a SELL's `OrderFilled` fails and is retried after its BUY. The ledger records what the broker did and doesn't enforce cash ≥ 0; trading only ever spends sale proceeds, so the final balance is never negative.

**Operations and scope**
- **One Postgres instance, separate schemas per service.** Simpler to run locally. Funding owns `public`, trading owns `trading` (with its own embedded migrations), and neither reads the other's tables. In production each service would get its own database.
- **Fake price feed when `FINNHUB_API_KEY` is empty.** Deterministic prices make the demo and e2e tests reproducible and offline. `POST /admin/prices` changes them and writes through the cache. Live quotes are USD, converted at the fixed AED peg (3.6725).
- **`GET /prices` is always on; only `/admin/*` is gated by `ADMIN_ENABLED`.** The portfolio endpoint depends on it, and it's read-only.
- **Postgres and Redis are not published on host ports.** A clean clone starts even on a machine already running Postgres on 5432; use `docker compose exec` to reach them.
- **Integration tests use real Postgres and Redis, in dedicated databases.** Mocks can't prove `SKIP LOCKED`, unique-index waits or row locks. The tests skip when not configured, so `go test ./...` and `pytest` work anywhere, and they never touch a running stack's data.
- **Demo UI is one static HTML file with no framework or build step, served by Django at `/`.** It's a window into the backend, not a product. There's no node toolchain to maintain, and it ships inside the funding image. The trading URL is injected as JSON (with `<` escaped) at serve time.
- **The UI calls trading directly via CORS, not through a proxy.** Trading allows only the exact origins in `CORS_ALLOW_ORIGINS` (no wildcard), and only for `GET`/`POST` with `Content-Type`. A proxy in funding would hide which service answers, and the demo is meant to show that. Order history sits under `/admin/orders` because a customer-facing order API would need auth first.
- **Risk plans are code constants, not a table.** Three fixed plans, validated to sum to 1 at import; the plan travels inside `DepositCompleted`, so trading never needs to look it up.

## What I'd do next
- **Auth (JWT)** on the public API and HMAC signature verification on the payment webhook.
- **DLQ for poison messages**: move entries that fail N times (`XPENDING` delivery count) to `events.dlq` with the error, instead of logging and acking.
- **OpenTelemetry tracing** across HTTP → outbox → stream → consumer (trace id carried in the event).
- **Balance snapshots** (periodic per-account checkpoints) so balance reads stay O(recent postings).
- **Real broker sandbox** (e.g. Alpaca paper trading) behind the same fill interface, with async fills and partial fills.
- **Kubernetes manifests**: separate deployments for API, relay and consumer, which can scale independently thanks to `SKIP LOCKED` and consumer groups.
- Database per service; stream trimming (`XTRIM MINID`) once every group has acked.

## Repo layout

```
funding-service/   Django project (config/) + apps:
  ledger/          models, post_transaction, trades, integrity (the only code that writes postings)
  funding/         users, deposits, webhook, portfolio, price client
  web/             demo UI: one static page served at /
  messaging/       outbox relay + OrderFilled consumer (run_outbox, run_consumer)
trading-service/   Go module: main.go + internal/{config,prices,orders,rebalance,store,events,trading,httpapi}
docs/events.md     event contract shared by both services (+ demo.png)
tests/e2e/         end-to-end and resilience tests against the compose stack
scripts/           demo.sh, fake_provider.py
```
