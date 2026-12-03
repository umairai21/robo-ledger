package events

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/umairraizan/robo-ledger/trading-service/internal/store"
)

// StreamAdder is the slice of Redis the publisher needs (lets tests inject failures).
type StreamAdder interface {
	XAdd(ctx context.Context, a *redis.XAddArgs) *redis.StringCmd
}

// Publisher relays trading.outbox rows to the stream: same pattern as funding's run_outbox.
type Publisher struct {
	Store    *store.Store
	Redis    StreamAdder
	Stream   string
	Batch    int
	Interval time.Duration
	Log      *slog.Logger
}

// PublishBatch sends up to Batch unpublished rows, oldest first, then marks them published
// in the same transaction that holds their row locks (FOR UPDATE SKIP LOCKED). A crash
// between XADD and COMMIT re-sends them: at-least-once, never lost.
func (p *Publisher) PublishBatch(ctx context.Context) (int, error) {
	sent := 0
	err := p.Store.InTx(ctx, func(tx pgx.Tx) error {
		rows, err := store.LockUnpublishedOutbox(ctx, tx, p.Batch)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(rows))
		for _, r := range rows {
			xctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := p.Redis.XAdd(xctx, &redis.XAddArgs{
				Stream: p.Stream,
				Values: []any{
					FieldEventID, r.ID,
					FieldEventType, r.EventType,
					FieldPayload, string(r.Payload),
				},
			}).Err()
			cancel()
			if err != nil {
				return fmt.Errorf("xadd %s: %w", r.ID, err)
			}
			ids = append(ids, r.ID)
		}
		if len(ids) == 0 {
			return nil
		}
		sent = len(ids)
		return store.MarkOutboxPublished(ctx, tx, ids)
	})
	if err != nil {
		return 0, err
	}
	return sent, nil
}

// Run publishes until ctx is cancelled.
func (p *Publisher) Run(ctx context.Context) {
	backoff := p.Interval
	for ctx.Err() == nil {
		n, err := p.PublishBatch(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			p.Log.Error("outbox publish failed", "err", err)
			backoff = min(backoff*2, 10*time.Second)
			sleep(ctx, backoff)
			continue
		case n > 0:
			p.Log.Info("published outbox events", "count", n)
		}
		backoff = p.Interval
		if n < p.Batch {
			sleep(ctx, p.Interval)
		}
	}
}
