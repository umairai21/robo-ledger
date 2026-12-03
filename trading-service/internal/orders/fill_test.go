package orders

import (
	"errors"
	"math/rand"
	"testing"

	"github.com/shopspring/decimal"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func plan(kv ...string) map[string]decimal.Decimal {
	m := map[string]decimal.Decimal{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = d(kv[i+1])
	}
	return m
}

func TestAllocateSixtyForty(t *testing.T) {
	got, err := Allocate(d("1000.00"), plan("VTI", "0.60", "BND", "0.40"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"BND": "400", "VTI": "600"}
	if len(got) != 2 {
		t.Fatalf("got %d allocations", len(got))
	}
	for _, a := range got {
		if !a.Amount.Equal(d(want[a.Ticker])) {
			t.Errorf("%s = %s, want %s", a.Ticker, a.Amount, want[a.Ticker])
		}
	}
}

func TestAllocateAlwaysSumsExactlyToAmount(t *testing.T) {
	plans := []map[string]decimal.Decimal{
		plan("VTI", "0.60", "BND", "0.40"),
		plan("VTI", "0.30", "BND", "0.70"),
		plan("VTI", "0.80", "BND", "0.20"),
		plan("A", "0.33", "B", "0.33", "C", "0.34"),
	}
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 2000; i++ {
		amount := decimal.New(r.Int63n(100_000_000)+1, -2) // 0.01 .. 1,000,000.00
		p := plans[i%len(plans)]
		allocs, err := Allocate(amount, p)
		if err != nil {
			t.Fatal(err)
		}
		sum := decimal.Zero
		for _, a := range allocs {
			if !HasPlaces(a.Amount, AEDPlaces) {
				t.Fatalf("allocation %s has more than 2dp", a.Amount)
			}
			sum = sum.Add(a.Amount)
		}
		if !sum.Equal(amount) {
			t.Fatalf("allocations of %s sum to %s", amount, sum)
		}
	}
}

func TestAllocateRejectsBadInput(t *testing.T) {
	cases := []struct {
		amount string
		plan   map[string]decimal.Decimal
	}{
		{"0", plan("VTI", "1")},
		{"-5", plan("VTI", "1")},
		{"10.001", plan("VTI", "1")},
		{"10", plan("VTI", "0.6", "BND", "0.3")},
		{"10", plan("VTI", "1.2", "BND", "-0.2")},
		{"10", plan()},
	}
	for _, c := range cases {
		if _, err := Allocate(d(c.amount), c.plan); err == nil {
			t.Errorf("Allocate(%s, %v) = nil error", c.amount, c.plan)
		}
	}
	if _, err := Allocate(d("10"), plan("VTI", "0.5")); !errors.Is(err, ErrInvalidPlan) {
		t.Errorf("want ErrInvalidPlan, got %v", err)
	}
}

func TestFillBuyExample(t *testing.T) {
	qty, notional, err := FillBuy(d("400.00"), d("270.00"))
	if err != nil {
		t.Fatal(err)
	}
	if !qty.Equal(d("1.48148148")) {
		t.Errorf("qty = %s", qty)
	}
	if !notional.Equal(d("400.00")) { // 399.9999996 rounds to 400.00, still <= budget
		t.Errorf("notional = %s", notional)
	}
}

func TestFillBuyNeverOverspends(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	for i := 0; i < 20000; i++ {
		budget := decimal.New(r.Int63n(100_000_000)+1, -2)
		price := decimal.New(r.Int63n(500_000)+1, -2)
		qty, notional, err := FillBuy(budget, price)
		if err != nil {
			t.Fatal(err)
		}
		if notional.GreaterThan(budget) {
			t.Fatalf("budget %s price %s: notional %s overspends", budget, price, notional)
		}
		if !HasPlaces(qty, QtyPlaces) {
			t.Fatalf("qty %s has more than 8dp", qty)
		}
		if qty.Mul(price).GreaterThan(budget) {
			t.Fatalf("qty*price %s > budget %s", qty.Mul(price), budget)
		}
		// Truncation must not leave a whole extra unit of qty on the table.
		if qty.Add(decimal.New(1, -QtyPlaces)).Mul(price).LessThanOrEqual(budget) {
			t.Fatalf("budget %s price %s: qty %s truncated too far", budget, price, qty)
		}
	}
}

func TestFillSellRoundsProceeds(t *testing.T) {
	got, err := FillSell(d("0.04"), d("1200.00"))
	if err != nil || !got.Equal(d("48.00")) {
		t.Fatalf("FillSell = %s, %v", got, err)
	}
	if _, err := FillSell(d("1"), decimal.Zero); err == nil {
		t.Fatal("zero price accepted")
	}
}
