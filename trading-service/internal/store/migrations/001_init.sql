-- trading-service owns the `trading` schema. funding-service never reads or writes it.

CREATE TABLE trading.orders (
    id              uuid PRIMARY KEY,
    user_id         uuid           NOT NULL,
    ticker          text           NOT NULL,
    side            text           NOT NULL CHECK (side IN ('BUY', 'SELL')),
    quantity        numeric(20, 8) CHECK (quantity > 0),
    price_aed       numeric(14, 2) CHECK (price_aed > 0),
    notional_aed    numeric(14, 2) NOT NULL CHECK (notional_aed > 0),
    status          text           NOT NULL CHECK (status IN ('PENDING_PRICE', 'FILLED')),
    reason          text           NOT NULL CHECK (reason IN ('deposit', 'rebalance')),
    source_event_id uuid,
    created_at      timestamptz    NOT NULL DEFAULT clock_timestamp(),
    filled_at       timestamptz,
    CHECK (status = 'PENDING_PRICE'
           OR (quantity IS NOT NULL AND price_aed IS NOT NULL AND filled_at IS NOT NULL))
);

-- Second line of defence behind processed_events: one order per ticker per deposit event.
CREATE UNIQUE INDEX orders_source_event_ticker
    ON trading.orders (source_event_id, ticker) WHERE source_event_id IS NOT NULL;
CREATE INDEX orders_pending ON trading.orders (created_at) WHERE status = 'PENDING_PRICE';
CREATE INDEX orders_user ON trading.orders (user_id);

CREATE TABLE trading.positions (
    user_id    uuid           NOT NULL,
    ticker     text           NOT NULL,
    quantity   numeric(20, 8) NOT NULL CHECK (quantity >= 0),
    updated_at timestamptz    NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, ticker)
);

CREATE TABLE trading.user_plans (
    user_id    uuid PRIMARY KEY,
    plan       jsonb       NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE trading.processed_events (
    event_id     uuid PRIMARY KEY,
    event_type   text        NOT NULL,
    processed_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE trading.outbox (
    id           uuid PRIMARY KEY,
    seq          bigint GENERATED ALWAYS AS IDENTITY UNIQUE, -- publish order, even within one tx
    event_type   text        NOT NULL,
    payload      jsonb       NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    published_at timestamptz
);

CREATE INDEX outbox_unpublished ON trading.outbox (seq) WHERE published_at IS NULL;
