package prices

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/url"
	"time"

	"github.com/shopspring/decimal"
)

// USDToAED is the UAE dirham's fixed peg to the US dollar.
var USDToAED = decimal.RequireFromString("3.6725")

// FinnhubProvider reads USD quotes from Finnhub and converts them to AED.
//
// Each attempt gets its own timeout (default 2s). Network errors, timeouts, 5xx and 429 are
// retried up to MaxRetries times with exponential backoff and full jitter; other 4xx are
// permanent and fail fast.
type FinnhubProvider struct {
	BaseURL    string // e.g. https://finnhub.io/api/v1
	APIKey     string
	Client     *http.Client
	Timeout    time.Duration // per attempt
	MaxRetries int           // retries after the first attempt
	BaseDelay  time.Duration // backoff base; attempt n waits up to BaseDelay*2^n
	MaxDelay   time.Duration
	Log        *slog.Logger
}

// NewFinnhubProvider returns a provider with production defaults.
func NewFinnhubProvider(baseURL, apiKey string, log *slog.Logger) *FinnhubProvider {
	return &FinnhubProvider{
		BaseURL:    baseURL,
		APIKey:     apiKey,
		Client:     &http.Client{},
		Timeout:    2 * time.Second,
		MaxRetries: 3,
		BaseDelay:  200 * time.Millisecond,
		MaxDelay:   2 * time.Second,
		Log:        log,
	}
}

type retryableError struct{ err error }

func (e retryableError) Error() string { return e.err.Error() }
func (e retryableError) Unwrap() error { return e.err }

// Price implements Provider.
func (f *FinnhubProvider) Price(ctx context.Context, ticker string) (decimal.Decimal, error) {
	var lastErr error
	for attempt := 0; attempt <= f.MaxRetries; attempt++ {
		if attempt > 0 {
			if err := sleepCtx(ctx, f.backoff(attempt)); err != nil {
				return decimal.Zero, fmt.Errorf("%w: %s: %w", ErrUnavailable, ticker, err)
			}
		}
		usd, err := f.quote(ctx, ticker)
		if err == nil {
			return usd.Mul(USDToAED).Round(2), nil
		}
		lastErr = err
		var retry retryableError
		if !errors.As(err, &retry) || ctx.Err() != nil {
			break
		}
		f.logger().Warn("finnhub quote failed, will retry",
			"ticker", ticker, "attempt", attempt+1, "err", err)
	}
	if errors.Is(lastErr, ErrUnknownTicker) {
		return decimal.Zero, lastErr
	}
	return decimal.Zero, fmt.Errorf("%w: %s after %d retries: %w", ErrUnavailable, ticker, f.MaxRetries, lastErr)
}

func (f *FinnhubProvider) quote(ctx context.Context, ticker string) (decimal.Decimal, error) {
	ctx, cancel := context.WithTimeout(ctx, f.Timeout)
	defer cancel()

	u := f.BaseURL + "/quote?symbol=" + url.QueryEscape(ticker)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return decimal.Zero, fmt.Errorf("build request: %w", err)
	}
	// Header rather than ?token= so the key never ends up in access logs or error messages.
	req.Header.Set("X-Finnhub-Token", f.APIKey)

	resp, err := f.Client.Do(req)
	if err != nil {
		return decimal.Zero, retryableError{fmt.Errorf("finnhub request: %w", err)}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return decimal.Zero, retryableError{fmt.Errorf("read finnhub body: %w", err)}
	}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return decimal.Zero, retryableError{fmt.Errorf("finnhub status %d", resp.StatusCode)}
	case resp.StatusCode != http.StatusOK:
		return decimal.Zero, fmt.Errorf("finnhub status %d", resp.StatusCode)
	}

	// Decode the price as json.Number so it never passes through float64.
	var q struct {
		Current json.Number `json:"c"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&q); err != nil {
		return decimal.Zero, fmt.Errorf("decode finnhub quote: %w", err)
	}
	price, err := decimal.NewFromString(q.Current.String())
	if err != nil {
		return decimal.Zero, fmt.Errorf("parse finnhub price %q: %w", q.Current, err)
	}
	if !price.IsPositive() { // Finnhub answers 200 {"c":0,...} for unknown symbols
		return decimal.Zero, fmt.Errorf("%w: %s", ErrUnknownTicker, ticker)
	}
	return price, nil
}

// backoff returns a full-jitter delay in [BaseDelay*2^(attempt-1)/2, BaseDelay*2^(attempt-1)].
func (f *FinnhubProvider) backoff(attempt int) time.Duration {
	d := f.BaseDelay << (attempt - 1)
	if f.MaxDelay > 0 && d > f.MaxDelay {
		d = f.MaxDelay
	}
	if d <= 0 {
		return 0
	}
	half := d / 2
	return half + time.Duration(rand.Int63n(int64(half)+1))
}

func (f *FinnhubProvider) logger() *slog.Logger {
	if f.Log != nil {
		return f.Log
	}
	return slog.Default()
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
