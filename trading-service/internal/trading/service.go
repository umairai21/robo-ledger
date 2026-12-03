// Package trading holds trading-service's use cases: turning a DepositCompleted into filled
// orders, filling orders parked for lack of a price, and rebalancing drifted portfolios.
// Every state change commits in one transaction together with its OrderFilled outbox rows.
package trading

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/umairraizan/robo-ledger/trading-service/internal/events"
	"github.com/umairraizan/robo-ledger/trading-service/internal/orders"
	"github.com/umairraizan/robo-ledger/trading-service/internal/prices"
	"github.com/umairraizan/robo-ledger/trading-service/internal/store"
)

// Service wires the store and the price provider.
type Service struct {
	Store  *store.Store
	Prices prices.Provider
	Log    *slog.Logger
	// PriceBudget bounds how long one operation may spend fetching prices (all retries).
	PriceBudget time.Duration
	Now         func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// fetchPrices never holds a DB transaction open: prices are fetched first, then the
// transaction does only local work.
func (s *Service) fetchPrices(ctx context.Context, tickers []string) (map[string]decimal.Decimal, error) {
	budget := s.PriceBudget
	if budget <= 0 {
		budget = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return prices.Many(ctx, s.Prices, tickers)
}

// HandleDepositCompleted buys the user's plan with the deposited cash.
//
// One transaction: processed_events insert (duplicate => no-op), plan upsert, one BUY order
// per ticker, position updates and OrderFilled outbox rows. If a price is unavailable after
// retries, that ticker's order is saved as PENDING_PRICE and the event still succeeds (and is
// acked); FillPendingOrders completes it later. Blocking the stream on a flaky API would
// stall every other user.
func (s *Service) HandleDepositCompleted(ctx context.Context, msg events.Message) error {
	evt, err := events.ParseDepositCompleted(msg.Payload)
	if err != nil {
		return err
	}
	if !isUUID(evt.EventID) || !isUUID(evt.UserID) {
		return fmt.Errorf("%w: event_id/user_id must be UUIDs", events.ErrPoison)
	}
	allocs, err := orders.Allocate(evt.AmountAED, evt.Weights)
	if err != nil {
		return fmt.Errorf("%w: %w", events.ErrPoison, err)
	}
	log := s.Log.With("event_id", evt.EventID, "user_id", evt.UserID)

	if dup, err := store.EventProcessed(ctx, s.Store.Pool, evt.EventID); err != nil {
		return err
	} else if dup {
		log.Info("duplicate DepositCompleted ignored")
		return nil
	}

	px, perr := s.fetchPrices(ctx, orders.SortedTickers(evt.Weights))
	if perr != nil {
		log.Warn("prices unavailable; affected orders parked as PENDING_PRICE", "err", perr)
	}

	var filled, pending int
	duplicate := false
	err = s.Store.InTx(ctx, func(tx pgx.Tx) error {
		filled, pending = 0, 0
		fresh, err := store.MarkEventProcessed(ctx, tx, evt.EventID, events.TypeDepositCompleted)
		if err != nil {
			return err
		}
		if !fresh { // lost a race with a concurrent delivery of the same event
			duplicate = true
			return nil
		}
		if err := store.UpsertUserPlan(ctx, tx, evt.UserID, evt.Weights); err != nil {
			return err
		}
		now := s.now()
		for _, a := range allocs {
			o := store.Order{
				ID: store.NewID(), UserID: evt.UserID, Ticker: a.Ticker, Side: orders.Buy,
				NotionalAED: a.Amount, Status: store.StatusPendingPrice,
				Reason: store.ReasonDeposit, SourceEventID: evt.EventID,
			}
			if price, ok := px[a.Ticker]; ok {
				if err := fillBuy(&o, price, now); err != nil {
					return err
				}
			}
			if err := store.InsertOrder(ctx, tx, o); err != nil {
				return err
			}
			if o.Status != store.StatusFilled {
				pending++
				continue
			}
			if err := applyFill(ctx, tx, o); err != nil {
				return err
			}
			filled++
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("handle DepositCompleted %s: %w", evt.EventID, err)
	}
	if duplicate {
		log.Info("duplicate DepositCompleted ignored")
		return nil
	}
	log.Info("deposit invested", "amount", evt.Amount, "filled", filled, "pending_price", pending)
	return nil
}

// FillPendingOrders fills PENDING_PRICE orders whose ticker now has a price.
func (s *Service) FillPendingOrders(ctx context.Context) (int, error) {
	tickers, err := store.PendingTickers(ctx, s.Store.Pool)
	if err != nil || len(tickers) == 0 {
		return 0, err
	}
	px, perr := s.fetchPrices(ctx, tickers)
	if perr != nil {
		s.Log.Warn("pending-order retrier: some prices still unavailable", "err", perr)
	}
	if len(px) == 0 {
		return 0, nil
	}

	n := 0
	err = s.Store.InTx(ctx, func(tx pgx.Tx) error {
		n = 0
		pending, err := store.LockPendingOrders(ctx, tx, 100)
		if err != nil {
			return err
		}
		now := s.now()
		for _, o := range pending {
			price, ok := px[o.Ticker]
			if !ok || o.Side != orders.Buy {
				continue
			}
			if err := fillBuy(&o, price, now); err != nil {
				return err
			}
			if o.Status != store.StatusFilled {
				continue
			}
			if err := store.MarkOrderFilled(ctx, tx, o); err != nil {
				return err
			}
			if err := applyFill(ctx, tx, o); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("fill pending orders: %w", err)
	}
	if n > 0 {
		s.Log.Info("filled pending orders", "count", n)
	}
	return n, nil
}

// fillBuy prices a BUY whose NotionalAED is the budget. A budget too small to buy even
// 1e-8 shares leaves the order pending (unreachable with AED >= 0.01 and real prices).
func fillBuy(o *store.Order, price decimal.Decimal, now time.Time) error {
	qty, notional, err := orders.FillBuy(o.NotionalAED, price)
	if err != nil {
		return fmt.Errorf("fill %s: %w", o.Ticker, err)
	}
	if !qty.IsPositive() || !notional.IsPositive() {
		return nil
	}
	o.Quantity, o.PriceAED, o.NotionalAED = qty, price, notional
	o.Status, o.FilledAt = store.StatusFilled, &now
	return nil
}

// applyFill moves the position and writes the OrderFilled outbox row for a filled order.
func applyFill(ctx context.Context, tx pgx.Tx, o store.Order) error {
	delta := o.Quantity
	if o.Side == orders.Sell {
		delta = delta.Neg()
	}
	if err := store.AddPosition(ctx, tx, o.UserID, o.Ticker, delta); err != nil {
		return err
	}
	eventID := store.NewID()
	filledAt := events.ISO(*o.FilledAt)
	payload, err := json.Marshal(events.OrderFilled{
		EventID:     eventID,
		EventType:   events.TypeOrderFilled,
		OccurredAt:  filledAt,
		OrderID:     o.ID,
		UserID:      o.UserID,
		Ticker:      o.Ticker,
		Side:        o.Side,
		Quantity:    o.Quantity.StringFixed(orders.QtyPlaces),
		PriceAED:    o.PriceAED.StringFixed(orders.AEDPlaces),
		NotionalAED: o.NotionalAED.StringFixed(orders.AEDPlaces),
		FilledAt:    filledAt,
	})
	if err != nil {
		return fmt.Errorf("encode OrderFilled: %w", err)
	}
	return store.InsertOutbox(ctx, tx, eventID, events.TypeOrderFilled, payload)
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}
