package rebalance

import (
	"math/rand"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/umairraizan/robo-ledger/trading-service/internal/orders"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

var (
	balanced  = map[string]decimal.Decimal{"VTI": d("0.60"), "BND": d("0.40")}
	threshold = d("0.03")
	basePx    = map[string]decimal.Decimal{"VTI": d("1000.00"), "BND": d("270.00")}
)

// apply returns positions after the trades.
func apply(pos map[string]decimal.Decimal, trades []Trade) map[string]decimal.Decimal {
	out := map[string]decimal.Decimal{}
	for t, q := range pos {
		out[t] = q
	}
	for _, tr := range trades {
		if tr.Side == orders.Sell {
			out[tr.Ticker] = out[tr.Ticker].Sub(tr.Quantity)
		} else {
			out[tr.Ticker] = out[tr.Ticker].Add(tr.Quantity)
		}
	}
	return out
}

func TestSixtyFourThirtySixGoesBackToSixtyForty(t *testing.T) {
	pos := map[string]decimal.Decimal{"VTI": d("0.64"), "BND": d("1.33333333")} // 640 / 360
	plan, err := Compute(pos, basePx, balanced, threshold)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Trades) != 2 {
		t.Fatalf("trades = %+v", plan.Trades)
	}
	sell, buy := plan.Trades[0], plan.Trades[1]
	if sell.Side != orders.Sell || sell.Ticker != "VTI" || !sell.Quantity.Equal(d("0.04")) || !sell.Notional.Equal(d("40.00")) {
		t.Fatalf("sell = %+v", sell)
	}
	if buy.Side != orders.Buy || buy.Ticker != "BND" || !buy.Notional.Equal(d("40.00")) {
		t.Fatalf("buy = %+v", buy)
	}
	if plan.CashDelta().IsNegative() {
		t.Fatalf("cash delta %s < 0", plan.CashDelta())
	}

	after, err := Compute(apply(pos, plan.Trades), basePx, balanced, threshold)
	if err != nil {
		t.Fatal(err)
	}
	if after.MaxDrift.GreaterThan(d("0.0001")) {
		t.Fatalf("after rebalance drift = %s, weights %v", after.MaxDrift, after.Weights)
	}
	if len(after.Trades) != 0 {
		t.Fatal("rebalancing a rebalanced portfolio must be a no-op")
	}
}

func TestPriceJumpScenarioFromDemo(t *testing.T) {
	pos := map[string]decimal.Decimal{"VTI": d("0.6"), "BND": d("1.48148148")}
	px := map[string]decimal.Decimal{"VTI": d("1200.00"), "BND": d("270.00")}

	plan, err := Compute(pos, px, balanced, threshold)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Trades) != 2 || !plan.Trades[0].Quantity.Equal(d("0.04")) || !plan.Trades[0].Notional.Equal(d("48.00")) {
		t.Fatalf("trades = %+v", plan.Trades)
	}
	if !plan.Trades[1].Quantity.Equal(d("0.17777777")) || !plan.Trades[1].Notional.Equal(d("48.00")) {
		t.Fatalf("buy = %+v", plan.Trades[1])
	}
}

func TestNoTradeWithinThreshold(t *testing.T) {
	flat := map[string]decimal.Decimal{"VTI": d("100"), "BND": d("100")}
	cases := map[string]struct{ pos, px map[string]decimal.Decimal }{
		"62/38":         {map[string]decimal.Decimal{"VTI": d("0.62"), "BND": d("1.40740740")}, basePx},
		"exactly 63/37": {map[string]decimal.Decimal{"VTI": d("6.3"), "BND": d("3.7")}, flat}, // drift == threshold: not MORE
		"on target":     {map[string]decimal.Decimal{"VTI": d("0.6"), "BND": d("1.48148148")}, basePx},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			plan, err := Compute(c.pos, c.px, balanced, threshold)
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Trades) != 0 {
				t.Fatalf("unexpected trades %+v (drift %s)", plan.Trades, plan.MaxDrift)
			}
		})
	}
	// Just over the threshold does trade.
	plan, _ := Compute(map[string]decimal.Decimal{"VTI": d("6.31"), "BND": d("3.69")}, flat, balanced, threshold)
	if len(plan.Trades) == 0 {
		t.Fatal("63.1/36.9 must rebalance")
	}
}

func TestEmptyPortfolioDoesNothing(t *testing.T) {
	plan, err := Compute(map[string]decimal.Decimal{}, basePx, balanced, threshold)
	if err != nil || len(plan.Trades) != 0 {
		t.Fatalf("plan = %+v, err = %v", plan, err)
	}
}

func TestTickerOutsidePlanIsSoldOff(t *testing.T) {
	pos := map[string]decimal.Decimal{"VTI": d("0.6"), "BND": d("1.48148148"), "OLD": d("2")}
	px := map[string]decimal.Decimal{"VTI": d("1000"), "BND": d("270"), "OLD": d("50")}

	plan, err := Compute(pos, px, balanced, threshold)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Trades[0].Ticker != "OLD" || plan.Trades[0].Side != orders.Sell || !plan.Trades[0].Quantity.Equal(d("2")) {
		t.Fatalf("trades = %+v", plan.Trades)
	}
}

func TestMissingPriceIsAnError(t *testing.T) {
	pos := map[string]decimal.Decimal{"VTI": d("1")}
	if _, err := Compute(pos, map[string]decimal.Decimal{"VTI": d("1")}, balanced, threshold); err == nil {
		t.Fatal("BND has no price; want error")
	}
}

func TestRandomPortfoliosNeverOverspendOrGoNegative(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	plans := []map[string]decimal.Decimal{
		balanced,
		{"VTI": d("0.30"), "BND": d("0.70")},
		{"VTI": d("0.80"), "BND": d("0.20")},
		{"A": d("0.5"), "B": d("0.3"), "C": d("0.2")},
	}
	for i := 0; i < 3000; i++ {
		targets := plans[i%len(plans)]
		pos, px := map[string]decimal.Decimal{}, map[string]decimal.Decimal{}
		for tk := range targets {
			pos[tk] = decimal.New(r.Int63n(10_000_000_000), -8) // 0 .. 100 shares
			px[tk] = decimal.New(r.Int63n(500_000)+100, -2)     // 1.00 .. 5001.00
		}
		plan, err := Compute(pos, px, targets, threshold)
		if err != nil {
			t.Fatal(err)
		}
		if plan.CashDelta().IsNegative() {
			t.Fatalf("case %d overspends: %s", i, plan.CashDelta())
		}
		after := apply(pos, plan.Trades)
		for tk, q := range after {
			if q.IsNegative() {
				t.Fatalf("case %d: %s goes negative", i, tk)
			}
		}
		if len(plan.Trades) > 0 && plan.Total.GreaterThan(d("100")) {
			check, err := Compute(after, px, targets, threshold)
			if err != nil {
				t.Fatal(err)
			}
			if check.MaxDrift.GreaterThan(d("0.001")) {
				t.Fatalf("case %d: drift after rebalance %s (total %s)", i, check.MaxDrift, plan.Total)
			}
		}
	}
}
