// Package httpapi is trading-service's HTTP surface: health, prices and (opt-in) admin.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/umairraizan/robo-ledger/trading-service/internal/orders"
	"github.com/umairraizan/robo-ledger/trading-service/internal/prices"
)

// PriceSetter changes demo prices (only available with the fake provider).
type PriceSetter interface {
	SetPrices(ctx context.Context, p map[string]decimal.Decimal)
}

// Deps are the server's collaborators.
type Deps struct {
	Prices       prices.Provider
	PriceSetter  PriceSetter // nil when using a real price feed
	Rebalance    func(ctx context.Context) (any, error)
	AdminEnabled bool
	Log          *slog.Logger
}

const maxTickers = 20

// New returns the HTTP handler.
func New(d Deps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "trading"})
	})
	mux.HandleFunc("GET /prices", d.getPrices)
	if d.AdminEnabled {
		mux.HandleFunc("POST /admin/prices", d.setPrices)
		mux.HandleFunc("POST /admin/rebalance", d.rebalance)
	}
	return mux
}

// getPrices: GET /prices?tickers=VTI,BND -> {"currency":"AED","prices":{"VTI":"1000.00"}}.
// It is read-only and is what funding-service's portfolio endpoint calls, so it stays
// enabled even when admin endpoints are off.
func (d Deps) getPrices(w http.ResponseWriter, r *http.Request) {
	var tickers []string
	for _, t := range strings.Split(r.URL.Query().Get("tickers"), ",") {
		if t = strings.ToUpper(strings.TrimSpace(t)); t != "" {
			tickers = append(tickers, t)
		}
	}
	if len(tickers) == 0 || len(tickers) > maxTickers {
		writeError(w, http.StatusBadRequest, "pass 1-20 comma-separated tickers in ?tickers=")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	px, err := prices.Many(ctx, d.Prices, tickers)
	out := map[string]string{}
	for t, p := range px {
		out[t] = p.StringFixed(orders.AEDPlaces)
	}
	body := map[string]any{"currency": "AED", "prices": out}
	if err != nil {
		body["error"] = err.Error()
		d.Log.Warn("price lookup failed", "err", err)
	}
	status := http.StatusOK
	if len(out) == 0 {
		status = http.StatusServiceUnavailable
		if errors.Is(err, prices.ErrUnknownTicker) {
			status = http.StatusNotFound
		}
	}
	writeJSON(w, status, body)
}

// setPrices: POST /admin/prices {"VTI":"1200.00"}.
func (d Deps) setPrices(w http.ResponseWriter, r *http.Request) {
	if d.PriceSetter == nil {
		writeError(w, http.StatusConflict, "prices come from a live feed (FINNHUB_API_KEY is set)")
		return
	}
	var raw map[string]string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&raw); err != nil || len(raw) == 0 {
		writeError(w, http.StatusBadRequest, `body must be {"TICKER":"price"} with string prices`)
		return
	}
	update := make(map[string]decimal.Decimal, len(raw))
	for t, s := range raw {
		p, err := decimal.NewFromString(s)
		if err != nil || !p.IsPositive() || !orders.HasPlaces(p, orders.AEDPlaces) {
			writeError(w, http.StatusBadRequest, "price for "+t+" must be a positive amount with <= 2dp")
			return
		}
		update[strings.ToUpper(t)] = p
	}
	d.PriceSetter.SetPrices(r.Context(), update)
	d.Log.Info("demo prices changed", "prices", raw)
	out := map[string]string{}
	for t, p := range update {
		out[t] = p.StringFixed(orders.AEDPlaces)
	}
	writeJSON(w, http.StatusOK, map[string]any{"currency": "AED", "prices": out})
}

// rebalance: POST /admin/rebalance runs one rebalance pass now.
func (d Deps) rebalance(w http.ResponseWriter, r *http.Request) {
	if d.Rebalance == nil {
		writeError(w, http.StatusNotImplemented, "rebalancer not configured")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	summary, err := d.Rebalance(ctx)
	if err != nil {
		d.Log.Error("rebalance failed", "err", err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
