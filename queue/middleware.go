package queue

import (
	"context"
	"errors"
	"runtime/debug"
	"time"

	"github.com/Martindeeepdark/go-common/logs"
)

// Next runs the remaining middleware and the operation. Call it synchronously,
// at most once, with ctx or a context derived from it.
type Next func(context.Context) error

// Middleware wraps one dispatch or one execution attempt. Read metadata with
// FromContext. Return an error before calling next to reject the operation.
// Once next runs, its result is authoritative for delivery and retries.
type Middleware func(ctx context.Context, next Next) error

// ErrSkipped indicates middleware returned nil without running the operation.
var ErrSkipped = errors.New("queue: middleware returned nil without calling next")

// Use appends middleware to both chains of this Queue. The first registered
// middleware runs outermost. An in-flight operation keeps its original chain.
func (q *Queue) Use(m ...Middleware) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dispatch = append(q.dispatch, m...)
	q.handle = append(q.handle, m...)
}

// UseDispatch appends middleware for validated dispatches, before encoding.
func (q *Queue) UseDispatch(m ...Middleware) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dispatch = append(q.dispatch, m...)
}

// UseHandle appends middleware for each execution attempt, excluding settlement.
func (q *Queue) UseHandle(m ...Middleware) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.handle = append(q.handle, m...)
}

// Observe reports elapsed time and the downstream result once per operation.
// Attempt is zero for dispatch and starts at one for execution. The observer
// runs synchronously and must be safe to call from concurrent workers.
func Observe(report func(context.Context, Info, time.Duration, error)) Middleware {
	return func(ctx context.Context, next Next) error {
		start := time.Now()
		err := next(ctx)
		report(ctx, FromContext(ctx), time.Since(start), err)
		return err
	}
}

type chain []Middleware

// Each frame protects its caller from a panic. Once a push or a handler
// completes, a broken observer must neither trigger a retry nor hide a failure.
func (c chain) run(ctx context.Context, terminal Next) (err error) {
	var completed bool
	var result error
	defer func() {
		if v := recover(); v != nil {
			if completed {
				logs.L().CtxErrorf(ctx, "queue: middleware panicked after next: %v\n%s", v, debug.Stack())
				err = result
			} else {
				err = &PanicError{Value: v, Stack: debug.Stack()}
			}
		}
	}()
	if len(c) == 0 {
		return terminal(ctx)
	}
	err = c[0](ctx, func(child context.Context) error {
		if !completed {
			result = c[1:].run(child, terminal)
			completed = true
		}
		return result
	})
	if completed {
		return result
	}
	if err == nil {
		return ErrSkipped
	}
	return err
}
