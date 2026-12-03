// Package store is trading-service's Postgres access layer (schema `trading`).
//
// Numeric columns are read as ::text and written as text parameters so values move
// between Postgres NUMERIC and shopspring/decimal without ever becoming floats.
package store

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
)

// Order statuses.
const (
	StatusPendingPrice = "PENDING_PRICE"
	StatusFilled       = "FILLED"
)

// Order reasons.
const (
	ReasonDeposit   = "deposit"
	ReasonRebalance = "rebalance"
)

// Order is a row of trading.orders. Quantity, PriceAED and FilledAt are zero/nil while
// the order is PENDING_PRICE; NotionalAED then holds the AED budget to spend.
type Order struct {
	ID            string
	UserID        string
	Ticker        string
	Side          string
	Quantity      decimal.Decimal
	PriceAED      decimal.Decimal
	NotionalAED   decimal.Decimal
	Status        string
	Reason        string
	SourceEventID string
	CreatedAt     time.Time
	FilledAt      *time.Time
}

// Querier is satisfied by both the pool and a transaction.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Store wraps the pool.
type Store struct {
	Pool *pgxpool.Pool
}

// New returns a Store.
func New(pool *pgxpool.Pool) *Store { return &Store{Pool: pool} }

// InTx runs fn in a transaction, committing if fn returns nil.
func (s *Store) InTx(ctx context.Context, fn func(pgx.Tx) error) error {
	if err := pgx.BeginFunc(ctx, s.Pool, fn); err != nil {
		return fmt.Errorf("tx: %w", err)
	}
	return nil
}

// NewID returns a random (v4) UUID string.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// --- processed events -----------------------------------------------------------------------

// MarkEventProcessed records event_id. It returns false if it was already recorded,
// which is how consumers make duplicate deliveries a no-op.
func MarkEventProcessed(ctx context.Context, q Querier, eventID, eventType string) (bool, error) {
	tag, err := q.Exec(ctx,
		`INSERT INTO trading.processed_events (event_id, event_type) VALUES ($1, $2)
		 ON CONFLICT (event_id) DO NOTHING`, eventID, eventType)
	if err != nil {
		return false, fmt.Errorf("insert processed event: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// EventProcessed is a cheap pre-check (outside the tx) to skip work for known duplicates.
func EventProcessed(ctx context.Context, q Querier, eventID string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM trading.processed_events WHERE event_id = $1)", eventID,
	).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check processed event: %w", err)
	}
	return ok, nil
}

// --- plans ----------------------------------------------------------------------------------

// UpsertUserPlan stores the user's latest target weights.
func UpsertUserPlan(ctx context.Context, q Querier, userID string, plan map[string]decimal.Decimal) error {
	wire := make(map[string]string, len(plan))
	for t, w := range plan {
		wire[t] = w.String()
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		return fmt.Errorf("encode plan: %w", err)
	}
	_, err = q.Exec(ctx,
		`INSERT INTO trading.user_plans (user_id, plan) VALUES ($1, $2)
		 ON CONFLICT (user_id) DO UPDATE SET plan = EXCLUDED.plan, updated_at = now()`,
		userID, raw)
	if err != nil {
		return fmt.Errorf("upsert plan: %w", err)
	}
	return nil
}

// UserPlan returns the user's plan; with forUpdate it also locks the row, which serialises
// rebalancing of one user across goroutines and replicas.
func UserPlan(ctx context.Context, q Querier, userID string, forUpdate bool) (map[string]decimal.Decimal, error) {
	sql := "SELECT plan::text FROM trading.user_plans WHERE user_id = $1"
	if forUpdate {
		sql += " FOR UPDATE"
	}
	var raw string
	if err := q.QueryRow(ctx, sql, userID).Scan(&raw); err != nil {
		return nil, fmt.Errorf("load plan for %s: %w", userID, err)
	}
	return DecodePlan([]byte(raw))
}

// DecodePlan parses {"VTI":"0.60",...}.
func DecodePlan(raw []byte) (map[string]decimal.Decimal, error) {
	var wire map[string]string
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("decode plan: %w", err)
	}
	plan := make(map[string]decimal.Decimal, len(wire))
	for t, w := range wire {
		d, err := decimal.NewFromString(w)
		if err != nil {
			return nil, fmt.Errorf("plan weight %s=%q: %w", t, w, err)
		}
		plan[t] = d
	}
	return plan, nil
}

// UserIDs lists every user with a plan.
func UserIDs(ctx context.Context, q Querier) ([]string, error) {
	rows, err := q.Query(ctx, "SELECT user_id::text FROM trading.user_plans ORDER BY user_id")
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("scan users: %w", err)
	}
	return ids, nil
}

// --- positions ------------------------------------------------------------------------------

// AddPosition adds delta (negative for sells) to the user's position. The CHECK constraint
// rejects anything that would go below zero. Sells use a plain UPDATE: with INSERT ... ON
// CONFLICT, Postgres checks the CHECK constraint against the proposed (negative) row first.
func AddPosition(ctx context.Context, q Querier, userID, ticker string, delta decimal.Decimal) error {
	if delta.IsNegative() {
		tag, err := q.Exec(ctx,
			`UPDATE trading.positions SET quantity = quantity + $3::numeric, updated_at = now()
			  WHERE user_id = $1 AND ticker = $2`, userID, ticker, delta.String())
		if err != nil {
			return fmt.Errorf("reduce position %s/%s: %w", userID, ticker, err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("reduce position %s/%s: no position to sell", userID, ticker)
		}
		return nil
	}
	_, err := q.Exec(ctx,
		`INSERT INTO trading.positions (user_id, ticker, quantity) VALUES ($1, $2, $3::numeric)
		 ON CONFLICT (user_id, ticker)
		 DO UPDATE SET quantity = trading.positions.quantity + EXCLUDED.quantity, updated_at = now()`,
		userID, ticker, delta.String())
	if err != nil {
		return fmt.Errorf("update position %s/%s: %w", userID, ticker, err)
	}
	return nil
}

// Positions returns the user's non-zero positions.
func Positions(ctx context.Context, q Querier, userID string) (map[string]decimal.Decimal, error) {
	rows, err := q.Query(ctx,
		`SELECT ticker, quantity::text FROM trading.positions
		 WHERE user_id = $1 AND quantity > 0`, userID)
	if err != nil {
		return nil, fmt.Errorf("load positions: %w", err)
	}
	defer rows.Close()
	out := map[string]decimal.Decimal{}
	for rows.Next() {
		var ticker, qty string
		if err := rows.Scan(&ticker, &qty); err != nil {
			return nil, fmt.Errorf("scan position: %w", err)
		}
		out[ticker] = decimal.RequireFromString(qty)
	}
	return out, rows.Err()
}

// --- orders ---------------------------------------------------------------------------------

func nullable(d decimal.Decimal, set bool) any {
	if !set {
		return nil
	}
	return d.String()
}

func nullUUID(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// InsertOrder writes a new order.
func InsertOrder(ctx context.Context, q Querier, o Order) error {
	filled := o.Status == StatusFilled
	_, err := q.Exec(ctx,
		`INSERT INTO trading.orders
		   (id, user_id, ticker, side, quantity, price_aed, notional_aed, status, reason,
		    source_event_id, filled_at)
		 VALUES ($1, $2, $3, $4, $5::numeric, $6::numeric, $7::numeric, $8, $9, $10, $11)`,
		o.ID, o.UserID, o.Ticker, o.Side,
		nullable(o.Quantity, filled), nullable(o.PriceAED, filled), o.NotionalAED.String(),
		o.Status, o.Reason, nullUUID(o.SourceEventID), o.FilledAt)
	if err != nil {
		return fmt.Errorf("insert order: %w", err)
	}
	return nil
}

// MarkOrderFilled moves a PENDING_PRICE order to FILLED.
func MarkOrderFilled(ctx context.Context, q Querier, o Order) error {
	tag, err := q.Exec(ctx,
		`UPDATE trading.orders
		    SET status = 'FILLED', quantity = $2::numeric, price_aed = $3::numeric,
		        notional_aed = $4::numeric, filled_at = $5
		  WHERE id = $1 AND status = 'PENDING_PRICE'`,
		o.ID, o.Quantity.String(), o.PriceAED.String(), o.NotionalAED.String(), o.FilledAt)
	if err != nil {
		return fmt.Errorf("fill order %s: %w", o.ID, err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("fill order %s: %w", o.ID, ErrNotPending)
	}
	return nil
}

// ErrNotPending means the order was already filled by someone else.
var ErrNotPending = errors.New("order is not pending")

const orderColumns = `id::text, user_id::text, ticker, side, COALESCE(quantity, 0)::text,
	COALESCE(price_aed, 0)::text, notional_aed::text, status, reason,
	COALESCE(source_event_id::text, ''), created_at, filled_at`

func scanOrder(row pgx.Row) (Order, error) {
	var o Order
	var qty, price, notional string
	if err := row.Scan(&o.ID, &o.UserID, &o.Ticker, &o.Side, &qty, &price, &notional,
		&o.Status, &o.Reason, &o.SourceEventID, &o.CreatedAt, &o.FilledAt); err != nil {
		return Order{}, err
	}
	o.Quantity = decimal.RequireFromString(qty)
	o.PriceAED = decimal.RequireFromString(price)
	o.NotionalAED = decimal.RequireFromString(notional)
	return o, nil
}

func collectOrders(rows pgx.Rows, err error) ([]Order, error) {
	if err != nil {
		return nil, fmt.Errorf("query orders: %w", err)
	}
	defer rows.Close()
	var out []Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, fmt.Errorf("scan order: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// LockPendingOrders claims up to limit PENDING_PRICE orders. SKIP LOCKED lets several
// retriers (or replicas) work in parallel without filling the same order twice.
func LockPendingOrders(ctx context.Context, tx pgx.Tx, limit int) ([]Order, error) {
	return collectOrders(tx.Query(ctx,
		`SELECT `+orderColumns+` FROM trading.orders
		  WHERE status = 'PENDING_PRICE'
		  ORDER BY created_at LIMIT $1 FOR UPDATE SKIP LOCKED`, limit))
}

// PendingTickers lists tickers that have orders waiting for a price.
func PendingTickers(ctx context.Context, q Querier) ([]string, error) {
	rows, err := q.Query(ctx,
		"SELECT DISTINCT ticker FROM trading.orders WHERE status = 'PENDING_PRICE' ORDER BY ticker")
	if err != nil {
		return nil, fmt.Errorf("pending tickers: %w", err)
	}
	t, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("scan pending tickers: %w", err)
	}
	return t, nil
}

// HasPendingOrders reports whether the user still has orders waiting for a price.
func HasPendingOrders(ctx context.Context, q Querier, userID string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM trading.orders
		                 WHERE user_id = $1 AND status = 'PENDING_PRICE')`, userID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check pending orders: %w", err)
	}
	return ok, nil
}

// OrdersForUser returns the user's orders, oldest first.
func OrdersForUser(ctx context.Context, q Querier, userID string) ([]Order, error) {
	return collectOrders(q.Query(ctx,
		`SELECT `+orderColumns+` FROM trading.orders WHERE user_id = $1 ORDER BY created_at, id`,
		userID))
}

// --- outbox ---------------------------------------------------------------------------------

// OutboxRow is an unpublished event.
type OutboxRow struct {
	ID        string
	EventType string
	Payload   []byte
}

// InsertOutbox writes an event in the caller's transaction.
func InsertOutbox(ctx context.Context, q Querier, id, eventType string, payload []byte) error {
	_, err := q.Exec(ctx,
		"INSERT INTO trading.outbox (id, event_type, payload) VALUES ($1, $2, $3)",
		id, eventType, payload)
	if err != nil {
		return fmt.Errorf("insert outbox: %w", err)
	}
	return nil
}

// LockUnpublishedOutbox claims up to limit unpublished rows in insertion order.
func LockUnpublishedOutbox(ctx context.Context, tx pgx.Tx, limit int) ([]OutboxRow, error) {
	rows, err := tx.Query(ctx,
		`SELECT id::text, event_type, payload::text FROM trading.outbox
		  WHERE published_at IS NULL ORDER BY seq LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
	if err != nil {
		return nil, fmt.Errorf("lock outbox: %w", err)
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		var r OutboxRow
		var payload string
		if err := rows.Scan(&r.ID, &r.EventType, &payload); err != nil {
			return nil, fmt.Errorf("scan outbox: %w", err)
		}
		r.Payload = []byte(payload)
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkOutboxPublished stamps published_at.
func MarkOutboxPublished(ctx context.Context, tx pgx.Tx, ids []string) error {
	if _, err := tx.Exec(ctx,
		"UPDATE trading.outbox SET published_at = now() WHERE id = ANY($1::uuid[])", ids); err != nil {
		return fmt.Errorf("mark published: %w", err)
	}
	return nil
}

// UnpublishedCount is used by tests and health reporting.
func UnpublishedCount(ctx context.Context, q Querier) (int, error) {
	var n int
	err := q.QueryRow(ctx, "SELECT count(*) FROM trading.outbox WHERE published_at IS NULL").Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count outbox: %w", err)
	}
	return n, nil
}

// AllTickers lists every ticker in any plan or any open position.
func AllTickers(ctx context.Context, q Querier) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT jsonb_object_keys(plan) FROM trading.user_plans
		UNION
		SELECT ticker FROM trading.positions WHERE quantity > 0
		ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("all tickers: %w", err)
	}
	t, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("scan tickers: %w", err)
	}
	return t, nil
}
