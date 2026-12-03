# Event contracts

Both services exchange events over one **Redis Stream named `events`**. This file is the contract;
`funding-service/messaging/` and `trading-service/internal/events/` must stay consistent with it.

## Transport

| Thing            | Value                                                                    |
|------------------|--------------------------------------------------------------------------|
| Stream           | `events`                                                                 |
| Consumer groups  | `funding-svc` (funding-service), `trading-svc` (trading-service)         |
| Group start id   | `0`: a group created after events were written still sees all of them    |
| Delivery         | at-least-once; producers use a transactional outbox, consumers dedupe    |
| Ack              | `XACK` only after the handler's DB transaction commits                   |
| Retry            | unacked entries idle > `CONSUMER_RECLAIM_IDLE` (default 30s) are taken over with `XAUTOCLAIM` and handled again |
| Unknown types    | acked and ignored (each group reads every event type)                    |
| Unparseable      | logged and acked (would never succeed; see "What I'd do next": DLQ)       |

Each stream entry has three fields:

```
event_id    <uuid>              # = the producer's outbox row id
event_type  DepositCompleted | OrderFilled
payload     <JSON object>       # the full event, including event_id / event_type / occurred_at
```

`event_id` and `event_type` are duplicated outside the JSON so a consumer can skip types it does not
handle without parsing the payload.

## Common fields

| Field         | Type   | Notes                                        |
|---------------|--------|----------------------------------------------|
| `event_id`    | uuid   | Outbox row id. Consumers dedupe on it.       |
| `event_type`  | string |                                              |
| `occurred_at` | string | ISO 8601, UTC, `Z` suffix                    |

Money and quantities are **strings**, never JSON numbers: AED with exactly 2 decimals, share
quantities with exactly 8.

## `DepositCompleted` (funding → trading)

Written in the same DB transaction as the deposit's ledger postings.

```json
{
  "event_id": "5b0c6c2e-1f0a-4a55-9a0e-2a3a5d1d7e10",
  "event_type": "DepositCompleted",
  "occurred_at": "2026-12-03T10:00:00.123456Z",
  "user_id": "0d4b...",
  "deposit_id": "8e1f...",
  "amount": "1000.00",
  "plan": {"VTI": "0.60", "BND": "0.40"},
  "ledger_transaction_id": "c7a2..."
}
```

`ledger_transaction_id` is informational; consumers must not depend on it.

## `OrderFilled` (trading → funding)

Written in the same DB transaction as the order fill and position update.

```json
{
  "event_id": "1c1d...",
  "event_type": "OrderFilled",
  "occurred_at": "2026-12-03T10:00:01.5Z",
  "order_id": "9f3e...",
  "user_id": "0d4b...",
  "ticker": "VTI",
  "side": "BUY",
  "quantity": "0.60000000",
  "price_aed": "1000.00",
  "notional_aed": "600.00",
  "filled_at": "2026-12-03T10:00:01.5Z"
}
```

The funding service posts it to the ledger with reference `order:<order_id>`, so a duplicate
delivery cannot post twice even if the `event_id` dedupe were bypassed.

## Risk plans

| Plan           | VTI  | BND  |
|----------------|------|------|
| `conservative` | 0.30 | 0.70 |
| `balanced`     | 0.60 | 0.40 |
| `growth`       | 0.80 | 0.20 |

The plan travels inside `DepositCompleted`, so the trading service never needs to look it up.
