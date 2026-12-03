package trading

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/umairraizan/robo-ledger/trading-service/internal/events"
	"github.com/umairraizan/robo-ledger/trading-service/internal/prices"
	"github.com/umairraizan/robo-ledger/trading-service/internal/store"
	"github.com/umairraizan/robo-ledger/trading-service/internal/testdb"
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func newService(t *testing.T, p prices.Provider) *Service {
	t.Helper()
	return &Service{
		Store:  store.New(testdb.Open(t, "trading_gotest_service")),
		Prices: p,
		Log:    quietLog,
	}
}

func fakePrices() *prices.FakeProvider { return prices.NewFakeProvider(prices.DefaultFakePrices()) }

func depositMsg(t *testing.T, eventID, userID, amount string, plan map[string]string) events.Message {
	t.Helper()
	body, err := json.Marshal(events.DepositCompleted{
		EventID: eventID, EventType: events.TypeDepositCompleted, OccurredAt: "2026-12-03T10:00:00Z",
		UserID: userID, DepositID: store.NewID(), Amount: amount, Plan: plan,
	})
	if err != nil {
		t.Fatal(err)
	}
	return events.Message{EventID: eventID, EventType: events.TypeDepositCompleted, Payload: body}
}

var balanced = map[string]string{"VTI": "0.60", "BND": "0.40"}

func outboxEvents(t *testing.T, s *Service) []events.OrderFilled {
	t.Helper()
	rows, err := s.Store.Pool.Query(context.Background(),
		"SELECT payload::text FROM trading.outbox ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []events.OrderFilled
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var e events.OrderFilled
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func positions(t *testing.T, s *Service, userID string) map[string]decimal.Decimal {
	t.Helper()
	p, err := store.Positions(context.Background(), s.Store.Pool, userID)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func userOrders(t *testing.T, s *Service, userID string) []store.Order {
	t.Helper()
	o, err := store.OrdersForUser(context.Background(), s.Store.Pool, userID)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestDepositCompletedFillsOneOrderPerTicker(t *testing.T) {
	s := newService(t, fakePrices())
	user := store.NewID()

	if err := s.HandleDepositCompleted(context.Background(), depositMsg(t, store.NewID(), user, "1000.00", balanced)); err != nil {
		t.Fatal(err)
	}

	orders := userOrders(t, s, user)
	if len(orders) != 2 {
		t.Fatalf("orders = %d, want 2", len(orders))
	}
	spent := decimal.Zero
	for _, o := range orders {
		if o.Status != store.StatusFilled || o.Side != "BUY" {
			t.Errorf("order %+v not a filled BUY", o)
		}
		spent = spent.Add(o.NotionalAED)
	}
	if spent.GreaterThan(d("1000.00")) {
		t.Fatalf("spent %s > deposit", spent)
	}

	pos := positions(t, s, user)
	if !pos["VTI"].Equal(d("0.6")) || !pos["BND"].Equal(d("1.48148148")) {
		t.Fatalf("positions = %v", pos)
	}

	evts := outboxEvents(t, s)
	if len(evts) != 2 {
		t.Fatalf("outbox events = %d, want 2", len(evts))
	}
	byTicker := map[string]events.OrderFilled{}
	for _, e := range evts {
		byTicker[e.Ticker] = e
	}
	vti := byTicker["VTI"]
	if vti.EventType != "OrderFilled" || vti.Side != "BUY" || vti.Quantity != "0.60000000" ||
		vti.PriceAED != "1000.00" || vti.NotionalAED != "600.00" || vti.UserID != user {
		t.Fatalf("VTI event = %+v", vti)
	}
	if bnd := byTicker["BND"]; bnd.Quantity != "1.48148148" || bnd.NotionalAED != "400.00" {
		t.Fatalf("BND event = %+v", bnd)
	}
}

func TestDuplicateDepositCompletedCreatesNoDuplicateOrders(t *testing.T) {
	s := newService(t, fakePrices())
	user, eventID := store.NewID(), store.NewID()
	msg := depositMsg(t, eventID, user, "1000.00", balanced)

	for i := 0; i < 3; i++ {
		if err := s.HandleDepositCompleted(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
	}

	if n := len(userOrders(t, s, user)); n != 2 {
		t.Fatalf("orders = %d, want 2", n)
	}
	if n := len(outboxEvents(t, s)); n != 2 {
		t.Fatalf("outbox = %d, want 2", n)
	}
	if !positions(t, s, user)["VTI"].Equal(d("0.6")) {
		t.Fatal("position double counted")
	}
}

func TestConcurrentDuplicateDepositCompletedCreatesNoDuplicateOrders(t *testing.T) {
	s := newService(t, fakePrices())
	user := store.NewID()
	msg := depositMsg(t, store.NewID(), user, "1000.00", balanced)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.HandleDepositCompleted(context.Background(), msg)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	if n := len(userOrders(t, s, user)); n != 2 {
		t.Fatalf("orders = %d, want 2", n)
	}
}

func TestPriceOutageParksOrdersThenRetrierFillsThem(t *testing.T) {
	var calls atomic.Int32
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer down.Close()
	finnhub := prices.NewFinnhubProvider(down.URL, "k", quietLog)
	finnhub.BaseDelay, finnhub.MaxDelay = time.Millisecond, time.Millisecond

	s := newService(t, finnhub)
	user := store.NewID()
	if err := s.HandleDepositCompleted(context.Background(), depositMsg(t, store.NewID(), user, "1000.00", balanced)); err != nil {
		t.Fatalf("price outage must not fail the event (it would block the stream): %v", err)
	}

	if calls.Load() != 8 { // 2 tickers x (1 + 3 retries)
		t.Errorf("finnhub calls = %d, want 8", calls.Load())
	}
	orders := userOrders(t, s, user)
	if len(orders) != 2 {
		t.Fatalf("orders = %d", len(orders))
	}
	for _, o := range orders {
		if o.Status != store.StatusPendingPrice {
			t.Fatalf("order %s status = %s, want PENDING_PRICE", o.Ticker, o.Status)
		}
	}
	if len(outboxEvents(t, s)) != 0 || len(positions(t, s, user)) != 0 {
		t.Fatal("pending orders must not move positions or emit OrderFilled")
	}

	// Still down: the retrier leaves them alone.
	if n, err := s.FillPendingOrders(context.Background()); err != nil || n != 0 {
		t.Fatalf("FillPendingOrders while down = %d, %v", n, err)
	}

	// Provider recovers.
	s.Prices = fakePrices()
	n, err := s.FillPendingOrders(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("FillPendingOrders = %d, %v; want 2", n, err)
	}
	for _, o := range userOrders(t, s, user) {
		if o.Status != store.StatusFilled {
			t.Fatalf("order %s still %s", o.Ticker, o.Status)
		}
	}
	if len(outboxEvents(t, s)) != 2 || !positions(t, s, user)["VTI"].Equal(d("0.6")) {
		t.Fatal("filled orders must emit events and move positions")
	}

	// Nothing left to do: idempotent.
	if n, _ := s.FillPendingOrders(context.Background()); n != 0 {
		t.Fatalf("second run filled %d", n)
	}
}

func TestMalformedDepositCompletedIsPoison(t *testing.T) {
	s := newService(t, fakePrices())
	cases := []events.Message{
		{Payload: []byte("{not json")},
		depositMsg(t, store.NewID(), "not-a-uuid", "1000.00", balanced),
		depositMsg(t, store.NewID(), store.NewID(), "abc", balanced),
		depositMsg(t, store.NewID(), store.NewID(), "10", map[string]string{"VTI": "0.5"}),
	}
	for i, msg := range cases {
		if err := s.HandleDepositCompleted(context.Background(), msg); !errors.Is(err, events.ErrPoison) {
			t.Errorf("case %d: err = %v, want ErrPoison", i, err)
		}
	}
}
