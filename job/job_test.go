package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func fixture(t *testing.T) (*Store, Worker, Record) {
	t.Helper()
	addr := os.Getenv("JOB_TEST_REDIS_ADDR")
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	}
	c := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = c.Close() })
	s := NewStore(c, fmt.Sprintf("test:%d", time.Now().UnixNano()), time.Hour)
	w := Worker{Name: "w", Store: s, Policy: Policy{Queue: "q", Timeout: time.Second, MaxAttempts: 2, Backoff: []time.Duration{time.Millisecond}, Concurrency: 3}}
	return s, w, Record{Name: "close", Queue: "q", Ref: "O1", DueAt: time.Now().Add(-time.Second)}
}
func TestDispatch(t *testing.T) {
	_, w, r := fixture(t)
	w.Policy.Delay = time.Hour
	d := Dispatcher[Record]{Policy: w.Policy, CreatedAt: func(x Record) time.Time { return x.DueAt }, Publish: func(ctx context.Context, m Delivery[Record]) error {
		require.Equal(t, r.DueAt.Add(time.Hour), m.DueAt)
		require.Equal(t, r, m.Body)
		require.Equal(t, "q", m.Queue)
		return ErrMissing
	}}
	require.ErrorIs(t, d.Dispatch(t.Context(), r), ErrMissing)
	d.Policy.Concurrency = 0
	require.Error(t, d.Policy.Validate())
}
func TestLifecycle(t *testing.T) {
	ctx := t.Context()
	s, w, r := fixture(t)
	require.NoError(t, s.Published(ctx, r, nil))
	called := 0
	handle := func(context.Context) error { called++; return errors.New("rpc failed") }
	future := r
	future.DueAt = time.Now().Add(time.Hour)
	d, err := w.Handle(ctx, future, handle)
	require.NoError(t, err)
	require.Positive(t, d.RetryAfter)
	require.Zero(t, called)
	require.NoError(t, s.SetPaused(ctx, "q", "op", true))
	d, err = w.Handle(ctx, r, handle)
	require.NoError(t, err)
	require.False(t, d.Ack)
	require.Zero(t, called)
	require.NoError(t, s.SetPaused(ctx, "q", "op", false))
	d, err = w.Handle(ctx, r, handle)
	require.NoError(t, err)
	require.False(t, d.Ack)
	require.Equal(t, Retrying, d.Record.State)
	time.Sleep(3 * time.Millisecond)
	d, err = w.Handle(ctx, r, handle)
	require.NoError(t, err)
	require.True(t, d.Ack)
	require.Equal(t, Failed, d.Record.State)
	require.Equal(t, 2, d.Record.Attempt)
	require.True(t, d.Record.CanRetry)
	id := d.Record.ID
	d, err = w.Handle(ctx, r, handle)
	require.NoError(t, err)
	require.True(t, d.Ack)
	require.Equal(t, 2, called)
	require.ErrorIs(t, s.Retry(ctx, id, "q", "op", func(context.Context, Record) error { return ErrMissing }), ErrMissing)
	var published atomic.Int32
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.Retry(ctx, id, "q", "op", func(context.Context, Record) error { published.Add(1); return nil })
		}()
	}
	wg.Wait()
	require.Equal(t, int32(1), published.Load())
	d, err = w.Handle(ctx, r, func(context.Context) error { return nil })
	require.NoError(t, err)
	require.True(t, d.Ack)
	require.Equal(t, Succeeded, d.Record.State)
	require.Equal(t, 1, d.Record.Attempt)
	require.Equal(t, 2, d.Record.Replays)
	require.NoError(t, s.Published(ctx, r, nil))
	require.NoError(t, s.Beat(ctx, Heartbeat{ID: "a", Queue: "q", Concurrency: 3}))
	require.NoError(t, s.Observe(ctx, Record{Name: "check", StartedAt: time.Now(), State: Skipped, Error: "no writer"}, time.Hour))
	snap, err := s.Snapshot(ctx, "succeeded", 0)
	require.NoError(t, err)
	require.Len(t, snap.Runs, 1)
	require.Len(t, snap.Workers, 1)
	require.Equal(t, int64(1), snap.Counts[Skipped])
	require.Equal(t, int64(0), snap.Counts[Failed])
	require.Equal(t, Skipped, snap.Schedules["check"].Last.State)
	require.Len(t, snap.Audit, 4)
	require.ErrorIs(t, s.Retry(ctx, id, "q", "op", func(context.Context, Record) error { return nil }), ErrConflict)
}
func TestConcurrentLeaseAndPermanent(t *testing.T) {
	s, w, r := fixture(t)
	ctx := t.Context()
	w.Permanent = func(err error) bool { return errors.Is(err, ErrMissing) }
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		d, err := w.Handle(ctx, r, func(context.Context) error { close(entered); <-release; return ErrMissing })
		if err == nil && (!d.Ack || d.Record.CanRetry) {
			err = errors.New("unsafe terminal state")
		}
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("worker exited: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not start")
	}
	d, err := w.Handle(ctx, r, func(context.Context) error { t.Fatal("duplicate execution"); return nil })
	close(release)
	require.NoError(t, err)
	require.Positive(t, d.RetryAfter)
	require.NoError(t, <-done)
	require.ErrorIs(t, s.Retry(ctx, ID(r.Name, r.Ref), "q", "op", func(context.Context, Record) error { return nil }), ErrConflict)
}
func TestTimeoutPanicAndPool(t *testing.T) {
	_, w, r := fixture(t)
	w.Policy.Timeout = time.Millisecond
	w.Policy.MaxAttempts = 1
	for i, fn := range []func(context.Context) error{
		func(c context.Context) error { <-c.Done(); return nil }, func(context.Context) error { panic("boom") },
	} {
		r.Ref = fmt.Sprint(i)
		d, e := w.Handle(t.Context(), r, fn)
		require.NoError(t, e)
		require.True(t, d.Ack)
		require.Equal(t, Failed, d.Record.State)
		require.NotEmpty(t, d.Record.Error)
	}
	var starts atomic.Int32
	err := w.Pool(t.Context(), func(c context.Context) error {
		if starts.Add(1) == 3 {
			return ErrMissing
		}
		<-c.Done()
		return c.Err()
	})
	require.ErrorIs(t, err, ErrMissing)
}

func TestDeliveryAfterLostPublisherAck(t *testing.T) {
	s, w, r := fixture(t)
	require.NoError(t, s.Published(t.Context(), r, context.DeadlineExceeded))
	d, err := w.Handle(t.Context(), r, func(context.Context) error { return nil })
	require.NoError(t, err)
	require.True(t, d.Ack)
	require.Equal(t, Succeeded, d.Record.State)
	require.Equal(t, 1, d.Record.Attempt)
}
