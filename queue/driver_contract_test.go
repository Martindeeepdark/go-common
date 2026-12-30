package queue_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Martindeeepdark/go-common/logs"
	"github.com/Martindeeepdark/go-common/queue"
	"github.com/Martindeeepdark/go-common/queue/memoryqueue"
	"github.com/Martindeeepdark/go-common/queue/redisqueue"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func forDrivers(t *testing.T, test func(*testing.T, queue.Driver)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) { test(t, memoryqueue.New()) })
	t.Run("redis", func(t *testing.T) {
		client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
		defer client.Close()
		test(t, redisqueue.New(client, "contract"))
	})
}

func TestDriverContract(t *testing.T) {
	forDrivers(t, func(t *testing.T, d queue.Driver) {
		ctx := context.Background()
		for _, id := range []queue.JobID{"later", "ready"} {
			delay := time.Duration(0)
			if id == "later" {
				delay = time.Hour
			}
			if ok, err := d.Push(ctx, "work", id, []byte("original"), delay); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if ok, err := d.Push(ctx, "work", id, nil, 0); err != nil || ok {
				t.Fatal("duplicate", err)
			}
		}
		r, err := d.Reserve(ctx, []string{"work"}, 0)
		if err != nil || r == nil || r.ID() != "ready" || string(r.Payload()) != "original" {
			t.Fatal("delay or dedup", err)
		}
		if ok, err := d.Push(ctx, "work", r.ID(), nil, 0); err != nil || ok {
			t.Fatal("duplicate in flight", err)
		}
		if ok, err := r.Release(ctx, 0); err != nil || !ok {
			t.Fatal(ok, err)
		}
		r2, err := d.Reserve(ctx, []string{"work"}, 0)
		if err != nil || r2 == nil || r2.Attempts() != 2 {
			t.Fatal("redelivery", err)
		}
		if ok, err := r.Delete(ctx); err != nil || ok {
			t.Fatal("lost lease", err)
		}
		if ok, err := r2.Delete(ctx); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if ok, err := d.Exists(ctx, "work", "ready"); err != nil || ok {
			t.Fatal(ok, err)
		}
		timeout, stop := context.WithTimeout(ctx, 25*time.Millisecond)
		defer stop()
		if got, err := d.Reserve(timeout, []string{"work"}, time.Second); got != nil || timeout.Err() == nil || (err != nil && !errors.Is(err, context.DeadlineExceeded)) {
			t.Fatal("cancel", err)
		}
	})
}

// Avoid waiting for the ten-second settlement backoff. The driver still
// owns the Doom state and must suppress a second execution.
type immediateRetry struct{ queue.Driver }
type retryReservation struct{ queue.Reservation }

func (d immediateRetry) Reserve(ctx context.Context, names []string, wait time.Duration) (queue.Reservation, error) {
	r, err := d.Driver.Reserve(ctx, names, wait)
	if err != nil || r == nil {
		return r, err
	}
	return retryReservation{r}, nil
}
func (r retryReservation) Release(ctx context.Context, _ time.Duration) (bool, error) {
	return r.Reservation.Release(ctx, 0)
}

type settlementJob struct{ Mode string }
type recordKey struct{}
type record struct {
	calls    int
	failures []queue.Info
	stop     context.CancelFunc
	canceled bool
}

func (j settlementJob) JobName() string { return "settlement" }
func (j settlementJob) JobOptions() queue.Options {
	opts := queue.Options{Tries: 2}
	if j.Mode == "expired" {
		opts.RetryFor = time.Nanosecond
	}
	return opts
}
func (j settlementJob) Handle(ctx context.Context) error {
	state := ctx.Value(recordKey{}).(*record)
	state.calls++
	err := errors.New("temporary")
	if j.Mode == "permanent" {
		return queue.Fail(err)
	}
	return err
}
func (j settlementJob) Failed(ctx context.Context, _ error) error {
	state := ctx.Value(recordKey{}).(*record)
	state.canceled = state.canceled || ctx.Err() != nil
	state.failures = append(state.failures, queue.FromContext(ctx))
	if len(state.failures) == 1 {
		return errors.New("write unavailable")
	}
	state.stop()
	return nil
}

func TestSettlementMetadata(t *testing.T) {
	for mode, want := range map[string]int{"permanent": 1, "exhausted": 2, "expired": 0} {
		t.Run(mode, func(t *testing.T) {
			forDrivers(t, func(t *testing.T, d queue.Driver) {
				job := settlementJob{mode}
				q, err := queue.New(immediateRetry{d}, job)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				state := &record{stop: cancel}
				if err = q.DispatchWithID(logs.WithTraceID(ctx, "trace42"), "task42", job); err != nil {
					t.Fatal(err)
				}
				if err = q.Worker("default").Run(context.WithValue(ctx, recordKey{}, state)); err != nil {
					t.Fatal(err)
				}
				if state.calls != want || len(state.failures) != 2 || state.canceled {
					t.Fatalf("calls %d, failed %+v", state.calls, state.failures)
				}
				for i, info := range state.failures {
					attempt := want
					if i == 1 {
						attempt = 0
					}
					if info != (queue.Info{ID: "task42", Name: "settlement", TraceID: "trace42", Queue: "default", Attempt: attempt}) {
						t.Fatalf("callback %d: %+v", i, info)
					}
				}
				if ok, err := d.Exists(context.Background(), "default", "task42"); err != nil || ok {
					t.Fatal("not settled", err)
				}
			})
		})
	}
}
