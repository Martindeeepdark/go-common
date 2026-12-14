// Package job provides typed dispatch, bounded workers and a Redis execution ledger.
// The broker owns delivery. The ledger counts actual attempts, never early deliveries.
package job

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

type Policy struct {
	Queue       string          `yaml:"queue" json:"queue"`
	Delay       time.Duration   `yaml:"delay" json:"delay"`
	Timeout     time.Duration   `yaml:"timeout" json:"timeout"`
	MaxAttempts int             `yaml:"max_attempts" json:"maxAttempts"`
	Backoff     []time.Duration `yaml:"backoff" json:"backoff"`
	Concurrency int             `yaml:"concurrency" json:"concurrency"`
}

func (p Policy) Validate() error {
	switch {
	case strings.TrimSpace(p.Queue) == "" || strings.ContainsAny(p.Queue, " \r\t\n"):
		return errors.New("invalid queue")
	case p.Delay < 0 || p.Timeout <= 0:
		return errors.New("delay must be nonnegative and timeout positive")
	case p.MaxAttempts < 1 || p.MaxAttempts > 1000:
		return errors.New("max_attempts must be in 1..1000")
	case p.Concurrency < 1 || p.Concurrency > 256:
		return errors.New("concurrency must be in 1..256")
	case p.MaxAttempts > 1 && len(p.Backoff) == 0:
		return errors.New("retry requires backoff")
	}
	for _, d := range p.Backoff {
		if d <= 0 {
			return errors.New("backoff must be positive")
		}
	}
	return nil
}

// Delivery is mapped to the application's wire format by Publish.
type Delivery[T any] struct {
	Queue string
	DueAt time.Time
	Body  T
}
type Dispatcher[T any] struct {
	Policy    Policy
	CreatedAt func(T) time.Time
	Publish   func(context.Context, Delivery[T]) error
}

func (d Dispatcher[T]) Dispatch(ctx context.Context, body T) error {
	if err := d.Policy.Validate(); err != nil {
		return err
	}
	if d.Publish == nil {
		return errors.New("job: missing publisher")
	}
	var base time.Time
	if d.CreatedAt != nil {
		base = d.CreatedAt(body)
	}
	if base.IsZero() {
		base = time.Now()
	}
	return d.Publish(ctx, Delivery[T]{Queue: d.Policy.Queue, DueAt: base.Add(d.Policy.Delay), Body: body})
}

// ID is stable across redeliveries of the same logical job.
func ID(name, ref string) string {
	h := sha256.Sum256([]byte(name + "\x00" + ref))
	return hex.EncodeToString(h[:16])
}

const (
	Pending   = "pending"
	Running   = "running"
	Retrying  = "retrying"
	Failed    = "failed"
	Succeeded = "succeeded"
	Skipped   = "skipped"
)

var states = []string{Pending, Running, Retrying, Failed, Succeeded, Skipped}
var (
	ErrConflict = errors.New("job state changed")
	ErrMissing  = errors.New("job not found")
	ErrPaused   = errors.New("queue is paused")
)

type Record struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Queue       string    `json:"queue"`
	Ref         string    `json:"ref,omitempty"`
	TraceID     string    `json:"traceId,omitempty"`
	TraceParent string    `json:"traceParent,omitempty"`
	State       string    `json:"state"`
	Worker      string    `json:"worker,omitempty"`
	Attempt     int       `json:"attempt"`
	Replays     int       `json:"replays"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	DueAt       time.Time `json:"dueAt"`
	Next        time.Time `json:"next"`
	StartedAt   time.Time `json:"startedAt"`
	DurationMS  int64     `json:"durationMs"`
	LateMS      int64     `json:"lateMs"`
	Processed   int       `json:"processed"`
	Error       string    `json:"error,omitempty"`
	CanRetry    bool      `json:"canRetry"`
	Revision    int64     `json:"revision"`
}

func (r Record) terminal() bool {
	return r.State == Succeeded || r.State == Failed || r.State == Skipped
}

// Decision.Ack is true only after the terminal outcome has been saved.
// A non-nil infrastructure error requires a broker redelivery.
type Decision struct {
	Ack        bool
	RetryAfter time.Duration
	Record     Record
}
type Worker struct {
	Policy    Policy
	Store     *Store
	Name      string
	Permanent func(error) bool
}

// Pool cancels sibling consumers on exit and waits for in-flight handlers.
func (w Worker) Pool(ctx context.Context, consume func(context.Context) error) error {
	if err := w.Policy.Validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, w.Policy.Concurrency)
	for range w.Policy.Concurrency {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- consume(ctx); cancel() }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return ctx.Err()
}

func execute(ctx context.Context, timeout time.Duration, handler func(context.Context) error) (err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer func() {
		if recover() != nil {
			err = errors.New("job handler panicked")
		}
	}()
	err = handler(ctx)
	if err == nil {
		err = ctx.Err()
	}
	return err
}

// Handle claims a lease before running the handler. Handlers must honor
// cancellation and remain idempotent across a crash between work and ACK.
func (w Worker) Handle(ctx context.Context, r Record, handler func(context.Context) error) (Decision, error) {
	p := w.Policy
	if err := p.Validate(); err != nil {
		return Decision{}, err
	}
	if w.Store == nil || handler == nil || r.Name == "" || r.Ref == "" {
		return Decision{}, errors.New("job: missing store, handler, name or reference")
	}
	r.Queue = p.Queue
	r.ID = ID(r.Name, r.Ref)
	now := time.Now()
	if r.DueAt.After(now) {
		return Decision{RetryAfter: r.DueAt.Sub(now)}, nil
	}
	paused, err := w.Store.Paused(ctx, p.Queue)
	if err != nil {
		return Decision{}, err
	}
	if paused {
		return Decision{RetryAfter: time.Second}, nil
	}
	var decision Decision
	claimed, err := w.Store.change(ctx, r.ID, func(cur *Record) error {
		if cur.ID == "" {
			*cur = r
			cur.CreatedAt = now
		}
		// A broker publish can time out after accepting the message.
		// A real delivery supersedes an initial, unconfirmed publish failure.
		unconfirmed := cur.State == Failed && cur.Attempt == 0 && cur.CanRetry
		if cur.terminal() && !unconfirmed {
			decision.Ack = true
			return errNoChange
		}
		if cur.Next.After(now) {
			decision.RetryAfter = cur.Next.Sub(now)
			if cur.State == Pending && cur.CanRetry {
				decision.RetryAfter = min(decision.RetryAfter, 250*time.Millisecond)
			}
			return errNoChange
		}
		if cur.Attempt >= p.MaxAttempts {
			cur.State = Failed
			cur.CanRetry = true
			cur.Error = "worker lease expired at attempt limit"
			cur.Next = time.Time{}
			decision.Ack = true
			return nil
		}
		cur.State = Running
		cur.Attempt++
		cur.Worker = w.Name
		cur.StartedAt = now
		cur.Next = now.Add(p.Timeout + 5*time.Second)
		cur.CanRetry = false
		if !cur.DueAt.IsZero() {
			cur.LateMS = max(0, now.Sub(cur.DueAt).Milliseconds())
		}
		return nil
	})
	if err != nil {
		return Decision{}, err
	}
	if decision.Ack || decision.RetryAfter > 0 {
		decision.Record = claimed
		return decision, nil
	}
	runErr := execute(ctx, p.Timeout, handler)
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	finished, err := w.Store.change(finish, r.ID, func(cur *Record) error {
		if cur.Revision != claimed.Revision || cur.State != Running {
			return ErrConflict
		}
		cur.DurationMS = time.Since(now).Milliseconds()
		cur.Next = time.Time{}
		cur.Error = ""
		cur.State = Succeeded
		decision.Ack = true
		if runErr == nil {
			return nil
		}
		cur.Error = shortError(runErr)
		if w.Permanent != nil && w.Permanent(runErr) {
			cur.State = Failed
			return nil
		}
		if cur.Attempt >= p.MaxAttempts {
			cur.State = Failed
			cur.CanRetry = true
			return nil
		}
		delay := p.Backoff[min(cur.Attempt-1, len(p.Backoff)-1)]
		cur.Next = time.Now().Add(delay)
		cur.State = Retrying
		decision = Decision{RetryAfter: delay}
		return nil
	})
	if err != nil {
		return Decision{}, fmt.Errorf("job: persist outcome: %w", err)
	}
	decision.Record = finished
	return decision, nil
}
func shortError(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	return strings.ToValidUTF8(s[:min(len(s), 512)], "?")
}
