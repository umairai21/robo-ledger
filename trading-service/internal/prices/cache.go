package prices

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"
)

// Cache is the small slice of Redis the price cache needs (so tests can use a map).
type Cache interface {
	Get(ctx context.Context, key string) (value string, found bool, err error)
	Set(ctx context.Context, key, value string, ttl time.Duration) error
}

// CachedProvider is a read-through cache in front of another Provider. Cache failures are
// logged and bypassed: a Redis outage makes prices slower, never unavailable.
type CachedProvider struct {
	Inner     Provider
	Cache     Cache
	TTL       time.Duration
	OpTimeout time.Duration // per Redis call
	Log       *slog.Logger
	KeyPrefix string
}

// NewCachedProvider wraps inner with a cache.
func NewCachedProvider(inner Provider, cache Cache, ttl time.Duration, log *slog.Logger) *CachedProvider {
	return &CachedProvider{
		Inner: inner, Cache: cache, TTL: ttl, OpTimeout: 500 * time.Millisecond,
		Log: log, KeyPrefix: "price:aed:",
	}
}

// Price implements Provider.
func (c *CachedProvider) Price(ctx context.Context, ticker string) (decimal.Decimal, error) {
	key := c.KeyPrefix + ticker
	cctx, cancel := context.WithTimeout(ctx, c.OpTimeout)
	raw, found, err := c.Cache.Get(cctx, key)
	cancel()
	if err != nil {
		c.Log.Warn("price cache read failed", "ticker", ticker, "err", err)
	} else if found {
		if p, perr := decimal.NewFromString(raw); perr == nil {
			return p, nil
		}
		c.Log.Warn("ignoring corrupt cached price", "ticker", ticker, "value", raw)
	}

	price, err := c.Inner.Price(ctx, ticker)
	if err != nil {
		return decimal.Zero, err
	}
	c.store(ctx, ticker, price)
	return price, nil
}

// Put writes a price straight into the cache (write-through for admin price changes).
func (c *CachedProvider) Put(ctx context.Context, ticker string, price decimal.Decimal) {
	c.store(ctx, ticker, price)
}

func (c *CachedProvider) store(ctx context.Context, ticker string, price decimal.Decimal) {
	cctx, cancel := context.WithTimeout(ctx, c.OpTimeout)
	defer cancel()
	if err := c.Cache.Set(cctx, c.KeyPrefix+ticker, price.StringFixed(2), c.TTL); err != nil {
		c.Log.Warn("price cache write failed", "ticker", ticker, "err", err)
	}
}

// RedisCache adapts a go-redis client to Cache.
type RedisCache struct{ Client *redis.Client }

// Get implements Cache.
func (r RedisCache) Get(ctx context.Context, key string) (string, bool, error) {
	v, err := r.Client.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("redis get %s: %w", key, err)
	}
	return v, true, nil
}

// Set implements Cache.
func (r RedisCache) Set(ctx context.Context, key, value string, ttl time.Duration) error {
	if err := r.Client.Set(ctx, key, value, ttl).Err(); err != nil {
		return fmt.Errorf("redis set %s: %w", key, err)
	}
	return nil
}
