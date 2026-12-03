package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Message is one stream entry.
type Message struct {
	StreamID  string
	EventID   string
	EventType string
	Payload   []byte
}

// Handler processes one message. Returning nil acks it; returning an error leaves it pending
// so it is retried (via XAUTOCLAIM) - unless the error wraps ErrPoison.
type Handler func(ctx context.Context, msg Message) error

// Consumer reads the stream as a member of a consumer group.
type Consumer struct {
	Redis       *redis.Client
	Stream      string
	Group       string
	Name        string
	Handlers    map[string]Handler
	Batch       int64
	Block       time.Duration // XREADGROUP block time
	ReclaimIdle time.Duration // pending entries idle longer than this are taken over
	Log         *slog.Logger
}

// EnsureGroup creates the consumer group (from id 0, so nothing published earlier is missed).
func (c *Consumer) EnsureGroup(ctx context.Context) error {
	err := c.Redis.XGroupCreateMkStream(ctx, c.Stream, c.Group, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return fmt.Errorf("create group %s: %w", c.Group, err)
	}
	return nil
}

// Run consumes until ctx is cancelled. Redis errors are logged and retried with backoff.
func (c *Consumer) Run(ctx context.Context) error {
	backoff := 200 * time.Millisecond
	groupReady := false
	for ctx.Err() == nil {
		if !groupReady {
			if err := c.EnsureGroup(ctx); err != nil {
				c.Log.Error("consumer group unavailable", "err", err)
				sleep(ctx, backoff)
				backoff = min(backoff*2, 5*time.Second)
				continue
			}
			groupReady = true
		}
		if _, err := c.Poll(ctx); err != nil {
			if ctx.Err() != nil {
				break
			}
			if strings.Contains(err.Error(), "NOGROUP") { // Redis lost its data: recreate
				groupReady = false
			}
			c.Log.Error("consume failed", "err", err)
			sleep(ctx, backoff)
			backoff = min(backoff*2, 5*time.Second)
			continue
		}
		backoff = 200 * time.Millisecond
	}
	return ctx.Err()
}

// Poll does one round: reclaim stuck entries, then read new ones. It returns how many
// messages were handled successfully.
func (c *Consumer) Poll(ctx context.Context) (int, error) {
	handled := 0
	reclaimed, err := c.reclaim(ctx)
	if err != nil {
		return 0, err
	}
	handled += c.handleAll(ctx, reclaimed)

	rctx, cancel := context.WithTimeout(ctx, c.Block+5*time.Second)
	defer cancel()
	streams, err := c.Redis.XReadGroup(rctx, &redis.XReadGroupArgs{
		Group:    c.Group,
		Consumer: c.Name,
		Streams:  []string{c.Stream, ">"},
		Count:    c.Batch,
		Block:    c.Block,
	}).Result()
	if errors.Is(err, redis.Nil) {
		return handled, nil
	}
	if err != nil {
		return handled, fmt.Errorf("xreadgroup: %w", err)
	}
	for _, s := range streams {
		handled += c.handleAll(ctx, s.Messages)
	}
	return handled, nil
}

func (c *Consumer) reclaim(ctx context.Context) ([]redis.XMessage, error) {
	var out []redis.XMessage
	start := "0-0"
	for i := 0; i < 10; i++ { // bounded so one poll cannot spin forever
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		msgs, next, err := c.Redis.XAutoClaim(cctx, &redis.XAutoClaimArgs{
			Stream:   c.Stream,
			Group:    c.Group,
			Consumer: c.Name,
			MinIdle:  c.ReclaimIdle,
			Start:    start,
			Count:    c.Batch,
		}).Result()
		cancel()
		if err != nil {
			return out, fmt.Errorf("xautoclaim: %w", err)
		}
		out = append(out, msgs...)
		if next == "0-0" || next == "" {
			break
		}
		start = next
	}
	if len(out) > 0 {
		c.Log.Info("reclaimed pending messages", "count", len(out))
	}
	return out, nil
}

func (c *Consumer) handleAll(ctx context.Context, msgs []redis.XMessage) int {
	ok := 0
	for _, m := range msgs {
		if ctx.Err() != nil {
			return ok
		}
		if c.handleOne(ctx, m) {
			ok++
		}
	}
	return ok
}

func (c *Consumer) handleOne(ctx context.Context, m redis.XMessage) bool {
	msg := Message{StreamID: m.ID}
	msg.EventID, _ = m.Values[FieldEventID].(string)
	msg.EventType, _ = m.Values[FieldEventType].(string)
	payload, _ := m.Values[FieldPayload].(string)
	msg.Payload = []byte(payload)
	log := c.Log.With("stream_id", m.ID, "event_id", msg.EventID, "event_type", msg.EventType)

	h, known := c.Handlers[msg.EventType]
	var err error
	switch {
	case !known:
		// Not ours (each group sees every event type): ack and move on.
	case payload == "":
		err = fmt.Errorf("%w: empty payload", ErrPoison)
	default:
		err = h(ctx, msg)
	}
	if err != nil && !errors.Is(err, ErrPoison) {
		log.Error("handler failed; message stays pending for retry", "err", err)
		return false
	}
	if err != nil {
		log.Error("dropping poison message", "err", err)
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if aerr := c.Redis.XAck(actx, c.Stream, c.Group, m.ID).Err(); aerr != nil {
		// Handled but not acked: it will be redelivered and deduped by event_id.
		log.Error("ack failed", "err", aerr)
		return false
	}
	return known && err == nil
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
