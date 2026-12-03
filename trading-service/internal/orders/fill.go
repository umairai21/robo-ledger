// Package orders holds the pure money math for splitting a deposit across a plan
// and filling fractional orders. No I/O, so every rounding rule is unit-tested.
package orders

import (
	"errors"
	"fmt"
	"sort"

	"github.com/shopspring/decimal"
)

const (
	// AEDPlaces is the precision of every AED amount.
	AEDPlaces = 2
	// QtyPlaces is the precision of every share quantity.
	QtyPlaces = 8
)

// Side of an order.
const (
	Buy  = "BUY"
	Sell = "SELL"
)

var (
	one = decimal.NewFromInt(1)

	// ErrInvalidPlan means plan weights are not positive or do not sum to exactly 1.
	ErrInvalidPlan = errors.New("invalid plan")
)

// Allocation is the AED budget for one ticker.
type Allocation struct {
	Ticker string
	Amount decimal.Decimal
}

// Allocate splits amount across plan weights. Each share is rounded DOWN to 2dp and the
// last ticker (sorted order) takes the leftover cents, so the allocations always sum to
// exactly amount: never more (overspend), never less (cash left stranded).
func Allocate(amount decimal.Decimal, plan map[string]decimal.Decimal) ([]Allocation, error) {
	if !amount.IsPositive() || !HasPlaces(amount, AEDPlaces) {
		return nil, fmt.Errorf("amount %s must be positive with at most 2dp", amount)
	}
	if err := ValidatePlan(plan); err != nil {
		return nil, err
	}
	tickers := sortedKeys(plan)
	out := make([]Allocation, 0, len(tickers))
	remaining := amount
	for i, t := range tickers {
		share := remaining.Round(AEDPlaces) // exact: amount has <= 2dp
		if i < len(tickers)-1 {
			share = amount.Mul(plan[t]).RoundDown(AEDPlaces)
		}
		remaining = remaining.Sub(share)
		if share.IsPositive() {
			out = append(out, Allocation{Ticker: t, Amount: share})
		}
	}
	return out, nil
}

// HasPlaces reports whether d has no significant digits beyond `places` decimals.
func HasPlaces(d decimal.Decimal, places int32) bool { return d.Equal(d.Truncate(places)) }

// ValidatePlan checks that weights are positive and sum to exactly 1.
func ValidatePlan(plan map[string]decimal.Decimal) error {
	if len(plan) == 0 {
		return fmt.Errorf("%w: empty", ErrInvalidPlan)
	}
	sum := decimal.Zero
	for t, w := range plan {
		if !w.IsPositive() {
			return fmt.Errorf("%w: weight for %s must be positive", ErrInvalidPlan, t)
		}
		sum = sum.Add(w)
	}
	if !sum.Equal(one) {
		return fmt.Errorf("%w: weights sum to %s, want 1", ErrInvalidPlan, sum)
	}
	return nil
}

// FillBuy spends at most budget at price. Quantity is truncated to 8dp, and the notional is
// recomputed as quantity*price rounded to 2dp. Because quantity*price <= budget and budget sits
// on the 2dp grid, the rounded notional can never exceed budget: cash never goes negative.
func FillBuy(budget, price decimal.Decimal) (qty, notional decimal.Decimal, err error) {
	if !price.IsPositive() {
		return decimal.Zero, decimal.Zero, fmt.Errorf("price %s must be positive", price)
	}
	qty, _ = budget.QuoRem(price, QtyPlaces) // truncates toward zero at 8dp
	notional = qty.Mul(price).Round(AEDPlaces)
	return qty, notional, nil
}

// FillSell sells qty at price; proceeds are rounded to 2dp.
func FillSell(qty, price decimal.Decimal) (notional decimal.Decimal, err error) {
	if !price.IsPositive() {
		return decimal.Zero, fmt.Errorf("price %s must be positive", price)
	}
	return qty.Mul(price).Round(AEDPlaces), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// SortedTickers returns the map's keys in a stable order.
func SortedTickers[V any](m map[string]V) []string { return sortedKeys(m) }
