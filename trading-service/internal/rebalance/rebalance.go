// Package rebalance decides which trades bring a portfolio back to its target weights.
// It is pure (no I/O): positions, prices and targets in, trades out.
package rebalance

import (
	"fmt"
	"sort"

	"github.com/shopspring/decimal"

	"github.com/umairraizan/robo-ledger/trading-service/internal/orders"
)

// Trade is one order the rebalancer wants filled at Price.
type Trade struct {
	Ticker   string
	Side     string
	Quantity decimal.Decimal
	Price    decimal.Decimal
	Notional decimal.Decimal
}

// Plan is the outcome of Compute.
type Plan struct {
	Total    decimal.Decimal            // market value of all positions, AED
	Weights  map[string]decimal.Decimal // current weight per ticker
	MaxDrift decimal.Decimal            // max |weight - target|
	Trades   []Trade                    // sells first, then buys; empty if within threshold
}

// CashDelta is sale proceeds minus purchase cost. Compute guarantees it is >= 0.
func (p Plan) CashDelta() decimal.Decimal {
	d := decimal.Zero
	for _, t := range p.Trades {
		if t.Side == orders.Sell {
			d = d.Add(t.Notional)
		} else {
			d = d.Sub(t.Notional)
		}
	}
	return d
}

// Compute returns the trades that restore targets if any ticker drifts MORE than threshold.
//
// Sells come first: each overweight ticker sells its excess value (quantity truncated to 8dp,
// capped at the position). The proceeds - and only the proceeds - are then split across
// underweight tickers in proportion to their shortfall, each buy using the never-overspend
// fill rule. So the net cash change is >= 0 (a few cents at most) and no position goes negative.
// Tickers held but absent from targets have a target of 0 and are sold.
func Compute(positions, prices, targets map[string]decimal.Decimal, threshold decimal.Decimal) (Plan, error) {
	if err := orders.ValidatePlan(targets); err != nil {
		return Plan{}, err
	}
	tickers := map[string]struct{}{}
	for t := range targets {
		tickers[t] = struct{}{}
	}
	for t, q := range positions {
		if q.IsNegative() {
			return Plan{}, fmt.Errorf("negative position %s=%s", t, q)
		}
		if q.IsPositive() {
			tickers[t] = struct{}{}
		}
	}
	sorted := make([]string, 0, len(tickers))
	for t := range tickers {
		sorted = append(sorted, t)
	}
	sort.Strings(sorted)

	values := map[string]decimal.Decimal{}
	total := decimal.Zero
	for _, t := range sorted {
		price, ok := prices[t]
		if !ok || !price.IsPositive() {
			return Plan{}, fmt.Errorf("no usable price for %s", t)
		}
		values[t] = positions[t].Mul(price)
		total = total.Add(values[t])
	}
	plan := Plan{Total: total, Weights: map[string]decimal.Decimal{}, MaxDrift: decimal.Zero}
	if total.IsZero() {
		return plan, nil
	}
	for _, t := range sorted {
		w := values[t].Div(total)
		plan.Weights[t] = w
		if drift := w.Sub(targets[t]).Abs(); drift.GreaterThan(plan.MaxDrift) {
			plan.MaxDrift = drift
		}
	}
	if plan.MaxDrift.LessThanOrEqual(threshold) {
		return plan, nil
	}

	// Sells.
	proceeds := decimal.Zero
	type shortfall struct {
		ticker string
		amount decimal.Decimal
	}
	var under []shortfall
	totalShort := decimal.Zero
	for _, t := range sorted {
		gap := total.Mul(targets[t]).Sub(values[t]) // > 0: underweight, < 0: overweight
		if gap.IsPositive() {
			under = append(under, shortfall{t, gap})
			totalShort = totalShort.Add(gap)
			continue
		}
		qty, _ := gap.Neg().QuoRem(prices[t], orders.QtyPlaces)
		if qty.GreaterThan(positions[t]) {
			qty = positions[t]
		}
		if !qty.IsPositive() {
			continue
		}
		notional, err := orders.FillSell(qty, prices[t])
		if err != nil {
			return Plan{}, err
		}
		if !notional.IsPositive() {
			continue // dust: worth less than half a cent
		}
		proceeds = proceeds.Add(notional)
		plan.Trades = append(plan.Trades, Trade{t, orders.Sell, qty, prices[t], notional})
	}

	// Buys, funded only by the proceeds.
	remaining := proceeds
	for i, u := range under {
		if !remaining.IsPositive() {
			break
		}
		budget := remaining
		if i < len(under)-1 {
			budget = proceeds.Mul(u.amount).Div(totalShort).RoundDown(orders.AEDPlaces)
		}
		remaining = remaining.Sub(budget)
		qty, notional, err := orders.FillBuy(budget, prices[u.ticker])
		if err != nil {
			return Plan{}, err
		}
		if qty.IsPositive() && notional.IsPositive() {
			plan.Trades = append(plan.Trades, Trade{u.ticker, orders.Buy, qty, prices[u.ticker], notional})
		}
	}
	return plan, nil
}
