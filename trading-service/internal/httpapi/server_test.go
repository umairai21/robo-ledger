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

	"github.com/shopspring/decimal"

	"github.com/umairraizan/robo-ledger/trading-service/internal/prices"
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
