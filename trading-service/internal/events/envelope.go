// Package events implements the Redis Stream contract in docs/events.md: a consumer-group
// reader with reclaim of stuck entries, and the trading-service outbox publisher.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
)

// Event types.
const (
	TypeDepositCompleted = "DepositCompleted"
	TypeOrderFilled      = "OrderFilled"
)

// Stream entry field names.
const (
	FieldEventID   = "event_id"
	FieldEventType = "event_type"
	FieldPayload   = "payload"
)

// ErrPoison marks a message that can never be handled (malformed). It is acked and logged
// instead of being retried forever.
var ErrPoison = errors.New("poison message")

// DepositCompleted is published by funding-service.
type DepositCompleted struct {
	EventID    string            `json:"event_id"`
	EventType  string            `json:"event_type"`
	OccurredAt string            `json:"occurred_at"`
	UserID     string            `json:"user_id"`
	DepositID  string            `json:"deposit_id"`
	Amount     string            `json:"amount"`
	Plan       map[string]string `json:"plan"`
}

// Parsed is a validated DepositCompleted with decimal values.
type Parsed struct {
	DepositCompleted
	AmountAED decimal.Decimal
	Weights   map[string]decimal.Decimal
}

// ParseDepositCompleted decodes and validates the payload. Validation failures wrap ErrPoison.
func ParseDepositCompleted(payload []byte) (Parsed, error) {
	var e DepositCompleted
	if err := json.Unmarshal(payload, &e); err != nil {
		return Parsed{}, fmt.Errorf("%w: decode DepositCompleted: %w", ErrPoison, err)
	}
	if e.EventID == "" || e.UserID == "" || e.Amount == "" || len(e.Plan) == 0 {
		return Parsed{}, fmt.Errorf("%w: DepositCompleted missing fields", ErrPoison)
	}
	amount, err := decimal.NewFromString(e.Amount)
	if err != nil {
		return Parsed{}, fmt.Errorf("%w: amount %q: %w", ErrPoison, e.Amount, err)
	}
	weights := make(map[string]decimal.Decimal, len(e.Plan))
	for t, w := range e.Plan {
		d, err := decimal.NewFromString(w)
		if err != nil {
			return Parsed{}, fmt.Errorf("%w: weight %s=%q: %w", ErrPoison, t, w, err)
		}
		weights[t] = d
	}
	return Parsed{DepositCompleted: e, AmountAED: amount, Weights: weights}, nil
}

// OrderFilled is published by trading-service.
type OrderFilled struct {
	EventID     string `json:"event_id"`
	EventType   string `json:"event_type"`
	OccurredAt  string `json:"occurred_at"`
	OrderID     string `json:"order_id"`
	UserID      string `json:"user_id"`
	Ticker      string `json:"ticker"`
	Side        string `json:"side"`
	Quantity    string `json:"quantity"`
	PriceAED    string `json:"price_aed"`
	NotionalAED string `json:"notional_aed"`
	FilledAt    string `json:"filled_at"`
}

// ISO formats t as ISO 8601 UTC with a Z suffix.
func ISO(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000Z07:00") }
