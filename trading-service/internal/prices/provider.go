// Package prices fetches ETF prices in AED: a Finnhub client with per-call timeouts and
// retries, a Redis read-through cache, and a deterministic fake for offline demos.
package prices

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/shopspring/decimal"
)

// ErrUnavailable means a price could not be obtained right now (after retries). Callers
// should treat it as transient: park the work and try again later.
var ErrUnavailable = errors.New("price unavailable")

// ErrUnknownTicker is permanent: retrying will not help.
var ErrUnknownTicker = errors.New("unknown ticker")

// Provider returns the latest price of one share of ticker, in AED with 2dp.
type Provider interface {
	Price(ctx context.Context, ticker string) (decimal.Decimal, error)
}

// Many fetches several tickers. It returns every price it could get plus a joined error
// for the ones it could not, so callers can act on a partial result.
func Many(ctx context.Context, p Provider, tickers []string) (map[string]decimal.Decimal, error) {
	out := make(map[string]decimal.Decimal, len(tickers))
	var errs []error
	for _, t := range tickers {
		price, err := p.Price(ctx, t)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t, err))
			continue
		}
		out[t] = price
	}
	return out, errors.Join(errs...)
}

// FakeProvider serves fixed prices that can be changed at runtime (admin endpoint).
// Used when FINNHUB_API_KEY is empty so the whole demo runs offline and deterministically.
type FakeProvider struct {
	mu     sync.RWMutex
	prices map[string]decimal.Decimal
}

// DefaultFakePrices are the demo prices in AED.
func DefaultFakePrices() map[string]decimal.Decimal {
	return map[string]decimal.Decimal{
		"VTI": decimal.RequireFromString("1000.00"),
		"BND": decimal.RequireFromString("270.00"),
	}
}

// NewFakeProvider copies initial.
func NewFakeProvider(initial map[string]decimal.Decimal) *FakeProvider {
	f := &FakeProvider{prices: map[string]decimal.Decimal{}}
	for t, p := range initial {
		f.prices[t] = p
	}
	return f
}

// Price implements Provider.
func (f *FakeProvider) Price(_ context.Context, ticker string) (decimal.Decimal, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	p, ok := f.prices[ticker]
	if !ok {
		return decimal.Zero, fmt.Errorf("%w: %s", ErrUnknownTicker, ticker)
	}
	return p, nil
}

// Set replaces the prices of the given tickers.
func (f *FakeProvider) Set(prices map[string]decimal.Decimal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for t, p := range prices {
		f.prices[t] = p
	}
}
