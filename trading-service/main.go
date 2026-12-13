// trading-service consumes DepositCompleted events, prices and fills fractional ETF
// orders, publishes OrderFilled through its outbox, and rebalances drifted portfolios.
//
//	internal/config     env-only configuration
//	internal/prices     Finnhub client (timeout + retry), Redis cache, fake provider
//	internal/orders     allocation and fill math (pure)
//	internal/rebalance  drift detection and trade planning (pure)
//	internal/store      Postgres schema `trading`, embedded migrations
//	internal/events     Redis Streams consumer group + outbox publisher
//	internal/trading    use cases, one DB transaction each
//	internal/httpapi    /health, /prices, /admin/*
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/umairraizan/robo-ledger/trading-service/internal/config"
	"github.com/umairraizan/robo-ledger/trading-service/internal/events"
	"github.com/umairraizan/robo-ledger/trading-service/internal/httpapi"
	"github.com/umairraizan/robo-ledger/trading-service/internal/prices"
	"github.com/umairraizan/robo-ledger/trading-service/internal/store"
	"github.com/umairraizan/robo-ledger/trading-service/internal/trading"
)

const (
	streamName    = "events"
	consumerGroup = "trading-svc"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-healthcheck" {
		os.Exit(healthcheck())
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)
	if err := run(logger); err != nil {
		logger.Error("trading-service failed", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := connectPostgres(ctx, cfg.DatabaseURL, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	rc, err := connectRedis(ctx, cfg.RedisURL, log)
	if err != nil {
		return err
	}
	defer rc.Close()

	provider, setter := buildPrices(cfg, rc, log)
	svc := &trading.Service{Store: store.New(pool), Prices: provider, Log: log}

	consumer := &events.Consumer{
		Redis: rc, Stream: streamName, Group: consumerGroup, Name: cfg.ConsumerName,
		Handlers:    map[string]events.Handler{events.TypeDepositCompleted: svc.HandleDepositCompleted},
		Batch:       20,
		Block:       2 * time.Second,
		ReclaimIdle: cfg.ConsumerReclaimIdle,
		Log:         log.With("component", "consumer"),
	}
	publisher := &events.Publisher{
		Store: svc.Store, Redis: rc, Stream: streamName, Batch: 100,
		Interval: cfg.OutboxPollInterval, Log: log.With("component", "outbox"),
	}

	var wg sync.WaitGroup
	spawn := func(name string, fn func(context.Context)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn(ctx)
			log.Info("stopped", "component", name)
		}()
	}
	spawn("consumer", func(ctx context.Context) { _ = consumer.Run(ctx) })
	spawn("outbox", publisher.Run)
	spawn("pending-retrier", func(ctx context.Context) {
		every(ctx, cfg.PendingRetryEvery, func(ctx context.Context) error {
			_, err := svc.FillPendingOrders(ctx)
			return err
		}, log.With("component", "pending-retrier"))
	})

	rebalanceNow := func(ctx context.Context) (any, error) {
		return svc.RebalanceAll(ctx, cfg.RebalanceThreshold)
	}
	spawn("rebalancer", func(ctx context.Context) {
		every(ctx, cfg.RebalanceInterval, func(ctx context.Context) error {
			_, err := rebalanceNow(ctx)
			return err
		}, log.With("component", "rebalancer"))
	})

	srv := &http.Server{
		Addr: cfg.Addr,
		Handler: httpapi.New(httpapi.Deps{
			Prices: provider, PriceSetter: setter, AdminEnabled: cfg.AdminEnabled,
			Rebalance: rebalanceNow, Log: log.With("component", "http"),
			Orders: func(ctx context.Context, userID string) ([]store.Order, error) {
				return store.OrdersForUser(ctx, pool, userID)
			},
			CORSOrigins: cfg.CORSAllowOrigins,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      70 * time.Second,
	}
	srvErr := make(chan error, 1)
	go func() {
		log.Info("trading-service listening", "addr", cfg.Addr, "admin", cfg.AdminEnabled,
			"live_prices", setter == nil)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
		}
	}()

	select {
	case <-ctx.Done():
	case err := <-srvErr:
		stop()
		wg.Wait()
		return fmt.Errorf("http server: %w", err)
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	wg.Wait()
	log.Info("trading-service stopped")
	return nil
}

// fakeSetter applies admin price changes to the fake feed and writes them through the cache
// so the new price is visible immediately instead of after the TTL.
type fakeSetter struct {
	fake  *prices.FakeProvider
	cache *prices.CachedProvider
}

func (s fakeSetter) SetPrices(ctx context.Context, p map[string]decimal.Decimal) {
	s.fake.Set(p)
	for t, price := range p {
		s.cache.Put(ctx, t, price)
	}
}

func buildPrices(cfg config.Config, rc *redis.Client, log *slog.Logger) (prices.Provider, httpapi.PriceSetter) {
	cacheLog := log.With("component", "price-cache")
	if cfg.FinnhubAPIKey != "" {
		live := prices.NewFinnhubProvider(cfg.FinnhubBaseURL, cfg.FinnhubAPIKey, log.With("component", "finnhub"))
		return prices.NewCachedProvider(live, prices.RedisCache{Client: rc}, cfg.PriceCacheTTL, cacheLog), nil
	}
	log.Warn("FINNHUB_API_KEY empty: using deterministic fake prices")
	fake := prices.NewFakeProvider(prices.DefaultFakePrices())
	cached := prices.NewCachedProvider(fake, prices.RedisCache{Client: rc}, cfg.PriceCacheTTL, cacheLog)
	setter := fakeSetter{fake: fake, cache: cached}
	setter.SetPrices(context.Background(), prices.DefaultFakePrices()) // reset stale cache on boot
	return cached, setter
}

func every(ctx context.Context, interval time.Duration, fn func(context.Context) error, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := fn(ctx); err != nil && ctx.Err() == nil {
				log.Error("periodic job failed", "err", err)
			}
		}
	}
}

func connectPostgres(ctx context.Context, url string, log *slog.Logger) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("postgres config: %w", err)
	}
	err = retry(ctx, 30, func() error {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return pool.Ping(pctx)
	}, log.With("dependency", "postgres"))
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	return pool, nil
}

func connectRedis(ctx context.Context, url string, log *slog.Logger) (*redis.Client, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redis config: %w", err)
	}
	rc := redis.NewClient(opts)
	err = retry(ctx, 30, func() error {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return rc.Ping(pctx).Err()
	}, log.With("dependency", "redis"))
	if err != nil {
		_ = rc.Close()
		return nil, fmt.Errorf("redis: %w", err)
	}
	return rc, nil
}

func retry(ctx context.Context, attempts int, fn func() error, log *slog.Logger) error {
	var err error
	for i := 0; i < attempts; i++ {
		if err = fn(); err == nil {
			return nil
		}
		log.Warn("dependency not ready, retrying", "attempt", i+1, "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return err
}

// healthcheck is the container healthcheck (the distroless image has no curl).
func healthcheck() int {
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":8080"
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 1
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/health")
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
