package events

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/umairraizan/robo-ledger/trading-service/internal/store"
	"github.com/umairraizan/robo-ledger/trading-service/internal/testdb"
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// --- publisher (Postgres + fake stream) -----------------------------------------------------

type fakeStream struct {
	mu     sync.Mutex
	added  []map[string]any
	failOn int // 1-based call number that fails; 0 = never
	calls  int
}

func (f *fakeStream) XAdd(ctx context.Context, a *redis.XAddArgs) *redis.StringCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	cmd := redis.NewStringCmd(ctx)
	if f.calls == f.failOn {
		cmd.SetErr(errors.New("redis went away"))
		return cmd
	}
	vals := a.Values.([]any)
	m := map[string]any{}
	for i := 0; i < len(vals); i += 2 {
		m[vals[i].(string)] = vals[i+1]
	}
	f.added = append(f.added, m)
	cmd.SetVal("1-0")
	return cmd
}

func seedOutbox(t *testing.T, st *store.Store, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = store.NewID()
		if err := store.InsertOutbox(context.Background(), st.Pool, ids[i], TypeOrderFilled,
			[]byte(`{"event_id":"`+ids[i]+`","event_type":"OrderFilled"}`)); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

func newPublisher(t *testing.T, stream StreamAdder) *Publisher {
	return &Publisher{
		Store: store.New(testdb.Open(t, "trading_gotest_events")), Redis: stream,
		Stream: "events", Batch: 100, Interval: time.Millisecond, Log: quietLog,
	}
}

func TestPublisherSendsInOrderAndMarksPublished(t *testing.T) {
	fs := &fakeStream{}
	p := newPublisher(t, fs)
	ids := seedOutbox(t, p.Store, 3)

	n, err := p.PublishBatch(context.Background())
	if err != nil || n != 3 {
		t.Fatalf("PublishBatch = %d, %v", n, err)
	}
	for i, m := range fs.added {
		if m[FieldEventID] != ids[i] || m[FieldEventType] != TypeOrderFilled || m[FieldPayload] == "" {
			t.Fatalf("entry %d = %v", i, m)
		}
	}
	if left, _ := store.UnpublishedCount(context.Background(), p.Store.Pool); left != 0 {
		t.Fatalf("unpublished = %d", left)
	}
	if n, _ := p.PublishBatch(context.Background()); n != 0 {
		t.Fatalf("re-published %d rows", n)
	}
}

func TestPublisherCrashMidBatchLosesNothing(t *testing.T) {
	fs := &fakeStream{failOn: 2}
	p := newPublisher(t, fs)
	ids := seedOutbox(t, p.Store, 3)

	if _, err := p.PublishBatch(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if left, _ := store.UnpublishedCount(context.Background(), p.Store.Pool); left != 3 {
		t.Fatalf("unpublished after crash = %d, want 3 (rolled back)", left)
	}

	if n, err := p.PublishBatch(context.Background()); err != nil || n != 3 {
		t.Fatalf("retry = %d, %v", n, err)
	}
	seen := map[any]int{}
	for _, m := range fs.added {
		seen[m[FieldEventID]]++
	}
	for _, id := range ids {
		if seen[id] == 0 {
			t.Fatalf("event %s lost", id)
		}
	}
	if seen[ids[0]] != 2 {
		t.Fatalf("first event sent %d times, want 2 (at-least-once)", seen[ids[0]])
	}
}

// --- consumer (real Redis) ------------------------------------------------------------------

func redisClient(t *testing.T) *redis.Client {
	t.Helper()
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL not set; skipping Redis integration test")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	c := redis.NewClient(opts)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func newConsumer(t *testing.T, rc *redis.Client, handlers map[string]Handler) *Consumer {
	t.Helper()
	stream := "test-events-" + store.NewID()
	t.Cleanup(func() { rc.Del(context.Background(), stream) })
	c := &Consumer{
		Redis: rc, Stream: stream, Group: "test-group", Name: "c1", Handlers: handlers,
		Batch: 10, Block: 50 * time.Millisecond, ReclaimIdle: 100 * time.Millisecond, Log: quietLog,
	}
	if err := c.EnsureGroup(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func add(t *testing.T, rc *redis.Client, stream, eventType, payload string) {
	t.Helper()
	err := rc.XAdd(context.Background(), &redis.XAddArgs{Stream: stream, Values: []any{
		FieldEventID, store.NewID(), FieldEventType, eventType, FieldPayload, payload,
	}}).Err()
	if err != nil {
		t.Fatal(err)
	}
}

func pending(t *testing.T, c *Consumer) int64 {
	t.Helper()
	p, err := c.Redis.XPending(context.Background(), c.Stream, c.Group).Result()
	if err != nil {
		t.Fatal(err)
	}
	return p.Count
}

func TestConsumerRetriesFailedMessageViaReclaim(t *testing.T) {
	rc := redisClient(t)
	attempts := 0
	c := newConsumer(t, rc, map[string]Handler{
		TypeDepositCompleted: func(context.Context, Message) error {
			attempts++
			if attempts == 1 {
				return errors.New("db down")
			}
			return nil
		},
	})
	add(t, rc, c.Stream, TypeDepositCompleted, `{"x":1}`)

	if n, err := c.Poll(context.Background()); err != nil || n != 0 {
		t.Fatalf("first poll = %d, %v", n, err)
	}
	if pending(t, c) != 1 {
		t.Fatal("failed message must stay pending (not acked)")
	}

	time.Sleep(150 * time.Millisecond) // > ReclaimIdle
	if n, err := c.Poll(context.Background()); err != nil || n != 1 {
		t.Fatalf("second poll = %d, %v", n, err)
	}
	if pending(t, c) != 0 || attempts != 2 {
		t.Fatalf("pending = %d, attempts = %d", pending(t, c), attempts)
	}
}

func TestConsumerAcksUnknownTypesAndPoison(t *testing.T) {
	rc := redisClient(t)
	called := 0
	c := newConsumer(t, rc, map[string]Handler{
		TypeDepositCompleted: func(context.Context, Message) error {
			called++
			return ErrPoison
		},
	})
	add(t, rc, c.Stream, TypeOrderFilled, `{}`)        // not ours
	add(t, rc, c.Stream, TypeDepositCompleted, `{bad`) // poison

	if _, err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if pending(t, c) != 0 || called != 1 {
		t.Fatalf("pending = %d, called = %d", pending(t, c), called)
	}
}

func TestConsumerGroupSeesEventsPublishedBeforeItExisted(t *testing.T) {
	rc := redisClient(t)
	stream := "test-events-" + store.NewID()
	t.Cleanup(func() { rc.Del(context.Background(), stream) })
	add(t, rc, stream, TypeDepositCompleted, `{}`) // before the group exists

	got := 0
	c := &Consumer{
		Redis: rc, Stream: stream, Group: "late-group", Name: "c1", Batch: 10,
		Block: 50 * time.Millisecond, ReclaimIdle: time.Minute, Log: quietLog,
		Handlers: map[string]Handler{TypeDepositCompleted: func(context.Context, Message) error {
			got++
			return nil
		}},
	}
	if err := c.EnsureGroup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Poll(context.Background()); err != nil || got != 1 {
		t.Fatalf("got %d, err %v", got, err)
	}
}
