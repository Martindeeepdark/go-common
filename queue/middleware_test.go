package queue

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Martindeeepdark/go-common/logs"
)

type middlewareKey struct{}
type middlewareJob struct{ Mode string }

func (middlewareJob) JobOptions() Options { return Options{Tries: 2, Timeout: 80 * time.Millisecond} }
func (j middlewareJob) Handle(ctx context.Context) error {
	switch j.Mode {
	case "context":
		if ctx.Value(middlewareKey{}) != "worker" {
			return errors.New("worker context missing")
		}
	case "panic":
		panic("handler panic")
	case "timeout":
		<-ctx.Done()
	case "retry":
		if FromContext(ctx).Attempt == 1 {
			return errors.New("retry me")
		}
	}
	return nil
}

type contextDriver struct{ *fakeDriver }

func (d contextDriver) Push(ctx context.Context, name string, id JobID, b []byte, delay time.Duration) (bool, error) {
	if ctx.Value(middlewareKey{}) != "producer" {
		return false, errors.New("producer context missing")
	}
	return d.fakeDriver.Push(ctx, name, id, b, delay)
}

func TestMiddlewareOrderAndContext(t *testing.T) {
	q, err := New(contextDriver{newFakeDriver()}, middlewareJob{})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	mark := func(name string) Middleware {
		return func(ctx context.Context, next Next) error {
			order = append(order, "+"+name)
			err := next(context.WithValue(ctx, middlewareKey{}, name))
			order = append(order, "-"+name)
			return err
		}
	}
	var attempts []int
	q.Use(mark("outer"))
	q.UseDispatch(mark("producer"))
	q.UseHandle(mark("worker"))
	q.Use(Observe(func(ctx context.Context, i Info, elapsed time.Duration, err error) {
		if i.ID != "id" || i.Queue != "default" || i.Name == "" || i.TraceID != "abc" || elapsed < 0 || err != nil {
			t.Errorf("info=%+v elapsed=%s err=%v", i, elapsed, err)
		}
		attempts = append(attempts, i.Attempt)
	}))
	if err := q.DispatchWithID(logs.WithTraceID(context.Background(), "abc"), "id", middlewareJob{"context"}); err != nil {
		t.Fatal(err)
	}
	runOnce(t, q, "default")
	want := []string{"+outer", "+producer", "-producer", "-outer", "+outer", "+worker", "-worker", "-outer"}
	if !slices.Equal(order, want) || !slices.Equal(attempts, []int{0, 1}) {
		t.Fatalf("order=%v attempts=%v", order, attempts)
	}
}

func TestMiddlewareExecutionResults(t *testing.T) {
	for _, mode := range []string{"panic", "timeout", "retry", "reject", "skip", "middleware panic"} {
		t.Run(mode, func(t *testing.T) {
			q, err := New(newFakeDriver(), middlewareJob{})
			if err != nil {
				t.Fatal(err)
			}
			var results []error
			q.UseHandle(Observe(func(_ context.Context, i Info, _ time.Duration, err error) {
				results = append(results, err)
				if i.Attempt != len(results) {
					t.Errorf("attempt %d", i.Attempt)
				}
			}), func(ctx context.Context, next Next) error {
				switch mode {
				case "reject":
					return Fail(errors.New("rejected"))
				case "skip":
					return nil
				case "middleware panic":
					panic("before")
				}
				return next(ctx)
			})
			ctx := context.Background()
			id, err := q.Dispatch(ctx, middlewareJob{mode})
			if err != nil {
				t.Fatal(err)
			}
			runOnce(t, q, "default")
			if len(results) != 1 || results[0] == nil {
				t.Fatalf("unexpected results %v", results)
			}
			exists, err := q.Driver().Exists(ctx, "default", id)
			if err != nil || exists != (mode != "reject") {
				t.Fatalf("pending=%t err=%v", exists, err)
			}
			switch mode {
			case "panic", "middleware panic":
				var p *PanicError
				if !errors.As(results[0], &p) {
					t.Fatalf("panic result %v", results)
				}
			case "timeout":
				var timeout *TimeoutError
				if !errors.As(results[0], &timeout) {
					t.Fatalf("timeout result %v", results)
				}
			case "skip":
				if !errors.Is(results[0], ErrSkipped) {
					t.Fatalf("skip result %v", results)
				}
			case "retry":
				runOnce(t, q, "default")
				if len(results) != 2 || results[1] != nil {
					t.Fatalf("retry result %v", results)
				}
			}
		})
	}
}

func TestMiddlewarePreservesResult(t *testing.T) {
	for _, result := range []error{nil, Fail(errors.New("permanent"))} {
		calls := 0
		stack := chain{
			func(ctx context.Context, next Next) error {
				_ = next(ctx)
				return errors.New("replacement")
			},
			func(ctx context.Context, next Next) error {
				_ = next(ctx)
				_ = next(ctx)
				panic("observer")
			},
		}
		err := stack.run(context.Background(), func(context.Context) error { calls++; return result })
		if calls != 1 || err != result {
			t.Fatalf("calls=%d err=%v want=%v", calls, err, result)
		}
	}
}

func TestMiddlewareDispatchVetoAndTraceIsolation(t *testing.T) {
	restoreTracing(t)
	var ends []error
	SetTracing(fakePropagator{}, Hooks{Dispatch: func(ctx context.Context, _ Info) (context.Context, func(error)) {
		return ctx, func(err error) { ends = append(ends, err) }
	}})
	d := newFakeDriver()
	q, err := New(d, middlewareJob{})
	if err != nil {
		t.Fatal(err)
	}
	other, err := New(d, middlewareJob{})
	if err != nil {
		t.Fatal(err)
	}
	other.SetTracing(nil, Hooks{})
	denied := errors.New("denied")
	q.UseDispatch(func(context.Context, Next) error { return denied })
	ctx := context.Background()
	if err := q.DispatchWithID(ctx, "blocked", middlewareJob{}); err != denied {
		t.Fatal(err)
	}
	if err := other.DispatchWithID(ctx, "sent", middlewareJob{}); err != nil {
		t.Fatal(err)
	}
	if len(ends) != 1 || ends[0] != denied || len(d.messages["default"]) != 1 {
		t.Fatalf("ends=%v messages=%v", ends, d.messages)
	}
	p, err := decodePayload(d.messages["default"]["sent"])
	if err != nil || len(p.Headers) > 0 {
		t.Fatalf("unexpected propagation %+v err=%v", p, err)
	}
}

func TestMiddlewareConcurrentRegistration(t *testing.T) {
	q, err := New(newFakeDriver(), middlewareJob{})
	if err != nil {
		t.Fatal(err)
	}
	var observed atomic.Int32
	q.Use(Observe(func(context.Context, Info, time.Duration, error) { observed.Add(1) }))
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q.Use(func(ctx context.Context, next Next) error { return next(ctx) })
			if _, err := q.Dispatch(context.Background(), middlewareJob{}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if observed.Load() != 16 {
		t.Fatalf("reported %d operations", observed.Load())
	}
}
