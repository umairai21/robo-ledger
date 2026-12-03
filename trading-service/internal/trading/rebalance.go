package trading

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/umairraizan/robo-ledger/trading-service/internal/rebalance"
	"github.com/umairraizan/robo-ledger/trading-service/internal/store"
)

// RebalanceSummary is returned by POST /admin/rebalance and logged by the ticker.
type RebalanceSummary struct {
	UsersChecked    int `json:"users_checked"`
	UsersRebalanced int `json:"users_rebalanced"`
	UsersSkipped    int `json:"users_skipped"`
	Orders          int `json:"orders"`
}

var errSkip = errors.New("skipped")

// RebalanceAll checks every user against one consistent price snapshot. A failure for one
// user is logged and skipped; it never blocks the others.
func (s *Service) RebalanceAll(ctx context.Context, threshold decimal.Decimal) (RebalanceSummary, error) {
	var sum RebalanceSummary
	users, err := store.UserIDs(ctx, s.Store.Pool)
	if err != nil {
		return sum, err
	}
	if len(users) == 0 {
		return sum, nil
	}
	tickers, err := store.AllTickers(ctx, s.Store.Pool)
	if err != nil {
		return sum, err
	}
	px, perr := s.fetchPrices(ctx, tickers)
	if perr != nil {
		s.Log.Warn("rebalance: some prices unavailable; affected users skipped", "err", perr)
	}

	for _, user := range users {
		if ctx.Err() != nil {
			return sum, ctx.Err()
		}
		sum.UsersChecked++
		n, err := s.RebalanceUser(ctx, user, px, threshold)
		switch {
		case errors.Is(err, errSkip):
			sum.UsersSkipped++
		case err != nil:
			sum.UsersSkipped++
			s.Log.Error("rebalance user failed", "user_id", user, "err", err)
		case n > 0:
			sum.UsersRebalanced++
			sum.Orders += n
		}
	}
	if sum.Orders > 0 {
		s.Log.Info("rebalance pass done", "users_checked", sum.UsersChecked,
			"users_rebalanced", sum.UsersRebalanced, "orders", sum.Orders)
	}
	return sum, nil
}

// RebalanceUser trades one user back to target if any weight drifts more than threshold.
// The user's plan row is locked FOR UPDATE, so a concurrent rebalance (ticker + admin call,
// or another replica) or deposit for the same user waits instead of trading on stale data.
// Sells are inserted before buys, so their OrderFilled events are published first.
func (s *Service) RebalanceUser(ctx context.Context, userID string, px map[string]decimal.Decimal, threshold decimal.Decimal) (int, error) {
	n := 0
	err := s.Store.InTx(ctx, func(tx pgx.Tx) error {
		n = 0
		targets, err := store.UserPlan(ctx, tx, userID, true)
		if err != nil {
			return err
		}
		if pending, err := store.HasPendingOrders(ctx, tx, userID); err != nil {
			return err
		} else if pending {
			return fmt.Errorf("%w: user has PENDING_PRICE orders", errSkip)
		}
		pos, err := store.Positions(ctx, tx, userID)
		if err != nil {
			return err
		}
		plan, err := rebalance.Compute(pos, px, targets, threshold)
		if err != nil {
			return fmt.Errorf("%w: %w", errSkip, err)
		}
		now := s.now()
		for _, tr := range plan.Trades {
			o := store.Order{
				ID: store.NewID(), UserID: userID, Ticker: tr.Ticker, Side: tr.Side,
				Quantity: tr.Quantity, PriceAED: tr.Price, NotionalAED: tr.Notional,
				Status: store.StatusFilled, Reason: store.ReasonRebalance, FilledAt: &now,
			}
			if err := store.InsertOrder(ctx, tx, o); err != nil {
				return err
			}
			if err := applyFill(ctx, tx, o); err != nil {
				return err
			}
			n++
		}
		if n > 0 {
			s.Log.Info("portfolio rebalanced", "user_id", userID, "max_drift",
				plan.MaxDrift.StringFixed(4), "orders", n, "cash_delta", plan.CashDelta().StringFixed(2))
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errSkip) {
			s.Log.Info("rebalance skipped", "user_id", userID, "reason", err)
		}
		return 0, err
	}
	return n, nil
}
