package prices

import (
	"context"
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
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// finnhub returns a fake Finnhub whose responses are scripted per call (last one repeats).
func finnhub(t *testing.T, script ...func(w http.ResponseWriter)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Finnhub-Token"); got != "test-key" {
			t.Errorf("token header = %q", got)
		}
		if r.URL.Query().Get("token") != "" {
			t.Error("API key must not be sent in the query string")
		}
		n := int(calls.Add(1)) - 1
		if n >= len(script) {
			n = len(script) - 1
		}
		script[n](w)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func status(code int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(code) }
}

func quote(body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { _, _ = io.WriteString(w, body) }
}

func newClient(url string) *FinnhubProvider {
	p := NewFinnhubProvider(url, "test-key", quietLog)
	p.BaseDelay = time.Millisecond
	p.MaxDelay = 5 * time.Millisecond
	p.Timeout = 200 * time.Millisecond
	return p
}

func TestFinnhubConvertsUSDToAEDWithoutFloats(t *testing.T) {
	srv, _ := finnhub(t, quote(`{"c":272.29,"h":273,"l":270}`))

	got, err := newClient(srv.URL).Price(context.Background(), "VTI")
	if err != nil {
		t.Fatal(err)
	}
	// 272.29 * 3.6725 = 999.985025 -> 999.99
	if want := decimal.RequireFromString("999.99"); !got.Equal(want) {
		t.Fatalf("price = %s, want %s", got, want)
	}
}

func TestFinnhubRetriesOn500ThenSucceeds(t *testing.T) {
	srv, calls := finnhub(t, status(500), status(503), quote(`{"c":100}`))

	got, err := newClient(srv.URL).Price(context.Background(), "VTI")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(decimal.RequireFromString("367.25")) {
		t.Fatalf("price = %s", got)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

func TestFinnhubRetriesOn429(t *testing.T) {
	srv, calls := finnhub(t, status(429), quote(`{"c":1}`))

	if _, err := newClient(srv.URL).Price(context.Background(), "VTI"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestFinnhubGivesUpAfterThreeRetries(t *testing.T) {
	srv, calls := finnhub(t, status(500))

	_, err := newClient(srv.URL).Price(context.Background(), "VTI")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if calls.Load() != 4 { // 1 attempt + 3 retries
		t.Fatalf("calls = %d, want 4", calls.Load())
	}
}

func TestFinnhubRetriesTimeouts(t *testing.T) {
	slow := func(w http.ResponseWriter) { time.Sleep(300 * time.Millisecond) }
	srv, calls := finnhub(t, slow, quote(`{"c":1}`))

	if _, err := newClient(srv.URL).Price(context.Background(), "VTI"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestFinnhubDoesNotRetryClientErrors(t *testing.T) {
	srv, calls := finnhub(t, status(401))

	_, err := newClient(srv.URL).Price(context.Background(), "VTI")
	if err == nil || calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d; want error after 1 call", err, calls.Load())
	}
}

func TestFinnhubZeroPriceIsUnknownTicker(t *testing.T) {
	srv, calls := finnhub(t, quote(`{"c":0}`))

	_, err := newClient(srv.URL).Price(context.Background(), "NOPE")
	if !errors.Is(err, ErrUnknownTicker) || calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls.Load())
	}
}

func TestFinnhubNetworkErrorIsUnavailable(t *testing.T) {
	srv, _ := finnhub(t, quote(`{"c":1}`))
	url := srv.URL
	srv.Close() // connection refused from now on

	_, err := newClient(url).Price(context.Background(), "VTI")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

type memCache struct {
	mu   sync.Mutex
	data map[string]string
	ttls map[string]time.Duration
	fail bool
}

func newMemCache() *memCache {
	return &memCache{data: map[string]string{}, ttls: map[string]time.Duration{}}
}

func (m *memCache) Get(_ context.Context, k string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return "", false, errors.New("redis down")
	}
	v, ok := m.data[k]
	return v, ok, nil
}

func (m *memCache) Set(_ context.Context, k, v string, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("redis down")
	}
	m.data[k], m.ttls[k] = v, ttl
	return nil
}

func TestCacheHitAvoidsHTTPCall(t *testing.T) {
	srv, calls := finnhub(t, quote(`{"c":100}`))
	cache := newMemCache()
	p := NewCachedProvider(newClient(srv.URL), cache, time.Minute, quietLog)

	for i := 0; i < 3; i++ {
		got, err := p.Price(context.Background(), "VTI")
		if err != nil || !got.Equal(decimal.RequireFromString("367.25")) {
			t.Fatalf("Price = %s, %v", got, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("HTTP calls = %d, want 1", calls.Load())
	}
	if cache.ttls["price:aed:VTI"] != time.Minute {
		t.Fatalf("ttl = %v", cache.ttls["price:aed:VTI"])
	}
}

func TestCacheOutageFallsBackToProvider(t *testing.T) {
	srv, calls := finnhub(t, quote(`{"c":100}`))
	cache := newMemCache()
	cache.fail = true
	p := NewCachedProvider(newClient(srv.URL), cache, time.Minute, quietLog)

	if _, err := p.Price(context.Background(), "VTI"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestFakeProviderIsOverridable(t *testing.T) {
	f := NewFakeProvider(DefaultFakePrices())
	f.Set(map[string]decimal.Decimal{"VTI": decimal.RequireFromString("1200.00")})

	got, _ := f.Price(context.Background(), "VTI")
	if !got.Equal(decimal.RequireFromString("1200")) {
		t.Fatalf("VTI = %s", got)
	}
	if _, err := f.Price(context.Background(), "XXX"); !errors.Is(err, ErrUnknownTicker) {
		t.Fatalf("err = %v", err)
	}
}

func TestManyReturnsPartialResults(t *testing.T) {
	f := NewFakeProvider(DefaultFakePrices())

	got, err := Many(context.Background(), f, []string{"VTI", "XXX"})
	if err == nil || len(got) != 1 {
		t.Fatalf("got %v, err %v", got, err)
	}
}
