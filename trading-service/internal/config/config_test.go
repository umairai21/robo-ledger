package config

import (
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.RebalanceInterval != time.Minute || c.PriceCacheTTL != time.Minute ||
		c.RebalanceThreshold.String() != "0.03" || c.AdminEnabled {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestOverrides(t *testing.T) {
	t.Setenv("REBALANCE_INTERVAL", "5")
	t.Setenv("PRICE_CACHE_TTL_SECONDS", "2s")
	t.Setenv("REBALANCE_THRESHOLD", "0.05")
	t.Setenv("ADMIN_ENABLED", "1")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.RebalanceInterval != 5*time.Second || c.PriceCacheTTL != 2*time.Second ||
		c.RebalanceThreshold.String() != "0.05" || !c.AdminEnabled {
		t.Fatalf("overrides not applied: %+v", c)
	}
}

func TestRejectsBadValues(t *testing.T) {
	for key, val := range map[string]string{
		"REBALANCE_THRESHOLD":  "1.5",
		"REBALANCE_INTERVAL":   "soon",
		"OUTBOX_POLL_INTERVAL": "-1s",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, val)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%s accepted", key, val)
			}
		})
	}
}

func TestCORSOrigins(t *testing.T) {
	t.Setenv("CORS_ALLOW_ORIGINS", " http://localhost:8000 , http://127.0.0.1:8000,")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.CORSAllowOrigins) != 2 || c.CORSAllowOrigins[0] != "http://localhost:8000" {
		t.Fatalf("origins = %q", c.CORSAllowOrigins)
	}
}
