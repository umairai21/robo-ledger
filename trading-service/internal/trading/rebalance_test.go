package trading

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/umairraizan/robo-ledger/trading-service/internal/prices"
	"github.com/umairraizan/robo-ledger/trading-service/internal/store"
)

var threshold = decimal.RequireFromString("0.03")

func investedUser(t *testing.T, s *Service) string {
	t.Helper()
	user := store.NewID()
	if err := s.HandleDepositCompleted(context.Background(), depositMsg(t, store.NewID(), user, "1000.00", balanced)); err != nil {
		t.Fatal(err)
	}
	return user
}

func TestRebalanceAfterPriceJumpSellsThenBuys(t *testing.T) {
	fake := fakePrices()
	s := newService(t, fake)
	user := investedUser(t, s)

	fake.Set(map[string]decimal.Decimal{"VTI": d("1200.00")})
	sum, err := s.RebalanceAll(context.Background(), threshold)
	if err != nil {
		t.Fatal(err)
	}
	if sum.UsersRebalanced != 1 || sum.Orders != 2 {
		t.Fatalf("summary = %+v", sum)
	}

	pos := positions(t, s, user)
	if !pos["VTI"].Equal(d("0.56")) || !pos["BND"].Equal(d("1.65925925")) {
		t.Fatalf("positions = %v", pos)
	}
	evts := outboxEvents(t, s)
	if len(evts) != 4 {
		t.Fatalf("events = %d", len(evts))
	}
	if evts[2].Side != "SELL" || evts[2].Ticker != "VTI" || evts[2].NotionalAED != "48.00" ||
		evts[3].Side != "BUY" || evts[3].Ticker != "BND" || evts[3].NotionalAED != "48.00" {
		t.Fatalf("rebalance events out of order or wrong: %+v %+v", evts[2], evts[3])
	}

	// Second pass at the same prices: nothing to do.
	if sum, _ := s.RebalanceAll(context.Background(), threshold); sum.Orders != 0 {
		t.Fatalf("second pass traded: %+v", sum)
	}
}

func TestNoRebalanceWhenOnTarget(t *testing.T) {
	s := newService(t, fakePrices())
	investedUser(t, s)

	sum, err := s.RebalanceAll(context.Background(), threshold)
	if err != nil || sum.Orders != 0 || sum.UsersChecked != 1 {
		t.Fatalf("summary = %+v, err = %v", sum, err)
	}
}

func TestRebalanceSkipsUsersWithPendingOrders(t *testing.T) {
	fake := fakePrices()
	s := newService(t, prices.NewFakeProvider(nil)) // no prices: deposit parks orders
	user := investedUser(t, s)
	s.Prices = fake
	fake.Set(map[string]decimal.Decimal{"VTI": d("1200.00")})

	sum, err := s.RebalanceAll(context.Background(), threshold)
	if err != nil || sum.UsersSkipped != 1 || sum.Orders != 0 {
		t.Fatalf("summary = %+v, err = %v", sum, err)
	}
	if len(positions(t, s, user)) != 0 {
		t.Fatal("positions moved")
	}
}

func TestRebalanceSkipsUserWhenPriceMissing(t *testing.T) {
	fake := fakePrices()
	s := newService(t, fake)
	investedUser(t, s)
	s.Prices = prices.NewFakeProvider(map[string]decimal.Decimal{"VTI": d("1200")}) // BND gone

	sum, err := s.RebalanceAll(context.Background(), threshold)
	if err != nil || sum.UsersSkipped != 1 || sum.Orders != 0 {
		t.Fatalf("summary = %+v, err = %v", sum, err)
	}
}

func TestPositionsCannotGoNegative(t *testing.T) {
	s := newService(t, fakePrices())
	user := investedUser(t, s)
	ctx := context.Background()

	if err := store.AddPosition(ctx, s.Store.Pool, user, "VTI", d("-0.60000001")); err == nil {
		t.Fatal("overselling VTI was accepted")
	}
	if err := store.AddPosition(ctx, s.Store.Pool, user, "XXX", d("-1")); err == nil {
		t.Fatal("selling a ticker the user does not hold was accepted")
	}
	if !positions(t, s, user)["VTI"].Equal(d("0.6")) {
		t.Fatal("failed sell changed the position")
	}
}
