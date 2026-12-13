package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/umairraizan/robo-ledger/trading-service/internal/prices"
	"github.com/umairraizan/robo-ledger/trading-service/internal/store"
)

type fakeSetter struct{ f *prices.FakeProvider }

func (s fakeSetter) SetPrices(_ context.Context, p map[string]decimal.Decimal) { s.f.Set(p) }

func newServer(admin bool) (http.Handler, *prices.FakeProvider) {
	f := prices.NewFakeProvider(prices.DefaultFakePrices())
	return New(Deps{
		Prices: f, PriceSetter: fakeSetter{f}, AdminEnabled: admin,
		Rebalance: func(context.Context) (any, error) { return map[string]int{"orders": 2}, nil },
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}), f
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestHealth(t *testing.T) {
	h, _ := newServer(false)
	rec := do(h, "GET", "/health", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"service":"trading"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestGetPrices(t *testing.T) {
	h, _ := newServer(false)
	rec := do(h, "GET", "/prices?tickers=vti,BND", "")
	var body struct {
		Prices map[string]string `json:"prices"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != 200 || body.Prices["VTI"] != "1000.00" || body.Prices["BND"] != "270.00" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "GET", "/prices", ""); rec.Code != 400 {
		t.Fatalf("missing tickers: %d", rec.Code)
	}
	if rec := do(h, "GET", "/prices?tickers=NOPE", ""); rec.Code != 404 {
		t.Fatalf("unknown ticker: %d", rec.Code)
	}
}

func TestAdminDisabledByDefault(t *testing.T) {
	h, _ := newServer(false)
	if rec := do(h, "POST", "/admin/prices", `{"VTI":"1"}`); rec.Code != 404 {
		t.Fatalf("admin prices reachable: %d", rec.Code)
	}
	if rec := do(h, "POST", "/admin/rebalance", ""); rec.Code != 404 {
		t.Fatalf("admin rebalance reachable: %d", rec.Code)
	}
}

func TestAdminSetPrices(t *testing.T) {
	h, f := newServer(true)
	rec := do(h, "POST", "/admin/prices", `{"VTI":"1200.00"}`)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if p, _ := f.Price(context.Background(), "VTI"); !p.Equal(decimal.RequireFromString("1200")) {
		t.Fatalf("VTI = %s", p)
	}
	for _, bad := range []string{`{"VTI":1200}`, `{"VTI":"-1"}`, `{"VTI":"1.001"}`, `{}`, `nope`} {
		if rec := do(h, "POST", "/admin/prices", bad); rec.Code != 400 {
			t.Errorf("%s -> %d, want 400", bad, rec.Code)
		}
	}
}

func TestAdminRebalance(t *testing.T) {
	h, _ := newServer(true)
	rec := do(h, "POST", "/admin/rebalance", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"orders":2`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func newServerWith(d Deps) http.Handler {
	if d.Log == nil {
		d.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if d.Prices == nil {
		d.Prices = prices.NewFakeProvider(prices.DefaultFakePrices())
	}
	return New(d)
}

func TestCORSAllowsOnlyListedOrigins(t *testing.T) {
	h := newServerWith(Deps{CORSOrigins: []string{"http://localhost:8000"}})

	req := httptest.NewRequest("GET", "/prices?tickers=VTI", nil)
	req.Header.Set("Origin", "http://localhost:8000")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:8000" {
		t.Fatalf("allowed origin header = %q", got)
	}

	req = httptest.NewRequest("GET", "/prices?tickers=VTI", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("unlisted origin got CORS header %q", got)
	}
}

func TestCORSPreflight(t *testing.T) {
	h := newServerWith(Deps{CORSOrigins: []string{"http://localhost:8000"}, AdminEnabled: true})
	req := httptest.NewRequest("OPTIONS", "/admin/prices", nil)
	req.Header.Set("Origin", "http://localhost:8000")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || !strings.Contains(rec.Header().Get("Access-Control-Allow-Methods"), "POST") {
		t.Fatalf("preflight = %d %v", rec.Code, rec.Header())
	}
}

func TestAdminOrders(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	user := "0d4b1c2e-1f0a-4a55-9a0e-2a3a5d1d7e10"
	h := newServerWith(Deps{AdminEnabled: true, Orders: func(_ context.Context, id string) ([]store.Order, error) {
		if id != user {
			t.Errorf("user = %s", id)
		}
		return []store.Order{
			{ID: "o1", Ticker: "VTI", Side: "BUY", Status: store.StatusFilled, Reason: "deposit",
				Quantity: decimal.RequireFromString("0.6"), PriceAED: decimal.RequireFromString("1000"),
				NotionalAED: decimal.RequireFromString("600"), CreatedAt: now, FilledAt: &now},
			{ID: "o2", Ticker: "BND", Side: "BUY", Status: store.StatusPendingPrice, Reason: "deposit",
				NotionalAED: decimal.RequireFromString("400"), CreatedAt: now},
		}, nil
	}})

	rec := do(h, "GET", "/admin/orders?user_id="+user, "")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var body struct {
		Orders []orderJSON `json:"orders"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Orders) != 2 || *body.Orders[0].Quantity != "0.60000000" || body.Orders[0].NotionalAED != "600.00" {
		t.Fatalf("orders = %+v", body.Orders)
	}
	if body.Orders[1].Quantity != nil || body.Orders[1].Status != "PENDING_PRICE" {
		t.Fatalf("pending order = %+v", body.Orders[1])
	}

	if rec := do(h, "GET", "/admin/orders?user_id=nope", ""); rec.Code != 400 {
		t.Fatalf("bad id -> %d", rec.Code)
	}
	if rec := do(newServerWith(Deps{}), "GET", "/admin/orders?user_id="+user, ""); rec.Code != 404 {
		t.Fatalf("orders reachable without ADMIN_ENABLED: %d", rec.Code)
	}
}
