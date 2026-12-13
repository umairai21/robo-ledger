// Package config reads trading-service settings from environment variables only.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Config is the whole runtime configuration.
type Config struct {
	Addr                string
	DatabaseURL         string
	RedisURL            string
	FinnhubAPIKey       string
	FinnhubBaseURL      string
	PriceCacheTTL       time.Duration
	RebalanceThreshold  decimal.Decimal
	RebalanceInterval   time.Duration
	PendingRetryEvery   time.Duration
	OutboxPollInterval  time.Duration
	ConsumerName        string
	ConsumerReclaimIdle time.Duration
	AdminEnabled        bool
	CORSAllowOrigins    []string // browser origins allowed to call this API (the demo UI)
}

// Load reads the environment. Durations accept Go syntax ("60s") or plain seconds ("60").
func Load() (Config, error) {
	host, _ := os.Hostname()
	c := Config{
		Addr:           env("ADDR", ":8080"),
		DatabaseURL:    env("DATABASE_URL", "postgres://robo:robo@localhost:5432/robo?sslmode=disable"),
		RedisURL:       env("REDIS_URL", "redis://localhost:6379/0"),
		FinnhubAPIKey:  os.Getenv("FINNHUB_API_KEY"),
		FinnhubBaseURL: env("FINNHUB_BASE_URL", "https://finnhub.io/api/v1"),
		ConsumerName:   env("CONSUMER_NAME", "trading-"+host),
		AdminEnabled:   os.Getenv("ADMIN_ENABLED") == "1",
	}
	for _, o := range strings.Split(os.Getenv("CORS_ALLOW_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			c.CORSAllowOrigins = append(c.CORSAllowOrigins, o)
		}
	}
	var err error
	if c.PriceCacheTTL, err = duration("PRICE_CACHE_TTL_SECONDS", "60"); err != nil {
		return c, err
	}
	if c.RebalanceInterval, err = duration("REBALANCE_INTERVAL", "60s"); err != nil {
		return c, err
	}
	if c.PendingRetryEvery, err = duration("PENDING_RETRY_INTERVAL", "10s"); err != nil {
		return c, err
	}
	if c.OutboxPollInterval, err = duration("OUTBOX_POLL_INTERVAL", "500ms"); err != nil {
		return c, err
	}
	if c.ConsumerReclaimIdle, err = duration("CONSUMER_RECLAIM_IDLE", "30s"); err != nil {
		return c, err
	}
	if c.RebalanceThreshold, err = decimal.NewFromString(env("REBALANCE_THRESHOLD", "0.03")); err != nil {
		return c, fmt.Errorf("REBALANCE_THRESHOLD: %w", err)
	}
	if !c.RebalanceThreshold.IsPositive() || c.RebalanceThreshold.GreaterThanOrEqual(decimal.NewFromInt(1)) {
		return c, fmt.Errorf("REBALANCE_THRESHOLD must be in (0, 1), got %s", c.RebalanceThreshold)
	}
	return c, nil
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func duration(key, fallback string) (time.Duration, error) {
	raw := env(key, fallback)
	if secs, err := strconv.Atoi(raw); err == nil {
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s=%q: %w", key, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return d, nil
}
