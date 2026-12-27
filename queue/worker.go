package queue

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Martindeeepdark/go-common/logs"
)

// Worker reserves and executes jobs.
type Worker struct {
	queue       *Queue
	queues      []string
	concurrency int
}

// Worker creates a worker for the given queues. Several worker processes or
// replicas may consume the same queue; the driver guarantees that a message
// is reserved by one worker at a time.
func (q *Queue) Worker(queues ...string) *Worker {
	return &Worker{queue: q, queues: queues, concurrency: 1}
}

// WithConcurrency sets the number of execution slots. Heavy jobs such as
// exports should stay at 1 to keep the memory peak of one pod predictable;
// scale out with more pods instead.
func (w *Worker) WithConcurrency(n int) *Worker {
	if n > 0 {
		w.concurrency = n
	}
	return w
}

// Run blocks until ctx is cancelled. After cancellation no new message is
// reserved; executions already in progress run to completion and settle,
// bounded by their own Timeout.
func (w *Worker) Run(ctx context.Context) error {
	if len(w.queues) == 0 {
		return errors.New("queue: worker requires at least one queue name")
	}
	logs.L().CtxInfof(ctx, "queue: worker starting queues=%v concurrency=%d", w.queues, w.concurrency)

	var wg sync.WaitGroup
	for i := 0; i < w.concurrency; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			w.loop(ctx, slot)
		}(i)
	}
	wg.Wait()

	logs.L().CtxInfof(ctx, "queue: worker stopped queues=%v", w.queues)
	return nil
}

// loop is the reservation loop of one execution slot.
func (w *Worker) loop(ctx context.Context, slot int) {
	for ctx.Err() == nil {
		reserved, err := w.queue.driver.Reserve(ctx, w.queues, 0)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			logs.L().CtxErrorf(ctx, "queue: reserve failed slot=%d: %v", slot, err)
			if !sleepCtx(ctx, time.Second) {
				return
			}
			continue
		}
		if reserved == nil {
			continue
		}
		w.process(ctx, reserved)
	}
}

// process executes and settles one reserved message.
func (w *Worker) process(ctx context.Context, reserved Reservation) {
	started := time.Now()
	p, err := decodePayload(reserved.Payload())
	if err != nil {
		// The message itself is broken. It can never succeed, so drop it
		// instead of letting it circulate forever.
		logs.L().CtxErrorf(ctx, "queue: undecodable message dropped: %v", err)
		w.deleteQuietly(ctx, reserved)
		return
	}

	def, ok := w.queue.lookup(p.Job)
	if !ok {
		logs.L().CtxErrorf(ctx, "queue: unregistered job dropped name=%s id=%s", p.Job, p.ID)
		w.deleteQuietly(ctx, reserved)
		return
	}

	attempts := reserved.Attempts()
	logs.L().CtxInfof(ctx, "queue: job started name=%s id=%s queue=%s attempts=%d",
		def.name, p.ID, reserved.Queue(), attempts)

	// Settlement contexts are created when the settlement happens: a job can
	// run for a long time (an export may take 30 minutes), so a short-lived
	// context created up front would already be expired. They ignore
	// cancellation so a SIGTERM still writes the business result back and
	// acknowledges the message instead of leaving a finished task marked as
	// running.
	settleCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	}

	var runErr error
	expired := false
	if reason, exhausted := w.exhausted(p, def, attempts); exhausted {
		runErr = &ExhaustedError{Reason: reason}
		expired = true
	} else {
		runErr = w.execute(ctx, def, p, reserved)
	}

	if runErr == nil {
		w.deleteQuietly(ctx, reserved)
		logs.L().CtxInfof(ctx, "queue: job succeeded name=%s id=%s attempts=%d cost=%s",
			def.name, p.ID, attempts, time.Since(started))
		return
	}

	// The lease was recovered and the message redelivered: this execution
	// must not touch the queue state anymore.
	var leaseLost *LeaseLostError
	if errors.As(runErr, &leaseLost) {
		logs.L().CtxWarnf(ctx, "queue: job lease lost, settlement abandoned name=%s id=%s",
			def.name, p.ID)
		return
	}

	// A message past its retry window is not retried: the next reservation
	// could only settle it as failed, so retrying would add a pointless
	// delivery and wait.
	retryable := !expired && !IsPermanent(runErr) && !isUnrecoverable(runErr)
	if retryable && attempts < def.options.tries() && !w.outlivedRetryFor(p, def, attempts) {
		delay := def.options.backoff(attempts)
		sctx, cancel := settleCtx()
		ok, err := reserved.Release(sctx, delay)
		cancel()
		if err != nil || !ok {
			logs.L().CtxWarnf(ctx, "queue: job retry release failed name=%s id=%s delay=%s: %v",
				def.name, p.ID, delay, err)
		} else {
			logs.L().CtxWarnf(ctx, "queue: job failed, retry scheduled name=%s id=%s delay=%s: %v",
				def.name, p.ID, delay, runErr)
		}
		return
	}

	// Final failure: exhausted retries, permanent error, undecodable job,
	// expired window or a backoff that runs past the window. The message is
	// marked settle-only before the settlement runs: whether the settlement
	// write fails and the message is redelivered, or the process crashes
	// mid-settlement and the lease is recovered, the next reservation reports
	// an exhausted attempt budget and enters the settlement again — Handle
	// never runs a second time.
	doomCtx, cancelDoom := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	doomed, doomErr := reserved.Doom(doomCtx, def.options.tries()+1)
	cancelDoom()
	if doomErr != nil {
		// The mark could not be written. Execution may repeat on redelivery,
		// bounded by Tries as the attempt count keeps growing.
		logs.L().CtxWarnf(ctx, "queue: settle-only mark failed name=%s id=%s: %v", def.name, p.ID, doomErr)
	} else if !doomed {
		logs.L().CtxWarnf(ctx, "queue: job lease lost before settlement name=%s id=%s", def.name, p.ID)
		return
	}

	// Run the Failed settlement and drop the message only after the
	// settlement is written. When writing fails, keep the message and
	// redeliver it shortly; the next reservation is over the attempt budget
	// and enters the settlement again until the failed state is written.
	if def.hasFailed {
		// A delivery used solely for settlement has no Handle attempt.
		// Its reservation counter can include the synthetic Doom value.
		info := Info{ID: p.ID, Name: def.name, Queue: reserved.Queue(), TraceID: p.TraceID}
		if !expired {
			info.Attempt = attempts
		}
		if info.TraceID != "" {
			ctx = logs.WithTraceID(ctx, info.TraceID)
		}
		ctx = context.WithValue(ctx, infoKey{}, info)
		if err := w.failed(ctx, def, p, runErr); err != nil {
			sctx, cancel := settleCtx()
			ok, rerr := reserved.Release(sctx, settleRetryDelay)
			cancel()
			if rerr != nil || !ok {
				logs.L().CtxWarnf(ctx, "queue: failure settlement and release both failed, waiting for lease recovery name=%s id=%s: %v", def.name, p.ID, err)
			} else {
				logs.L().CtxWarnf(ctx, "queue: failure settlement not written, redelivered in %s name=%s id=%s: %v",
					settleRetryDelay, def.name, p.ID, err)
			}
			return
		}
	}
	w.deleteQuietly(ctx, reserved)
	logs.L().CtxErrorf(ctx, "queue: job failed name=%s id=%s attempts=%d cost=%s: %v",
		def.name, p.ID, attempts, time.Since(started), runErr)
}

// execute calls Job.Handle under a timeout and a panic guard, renewing the
// lease while it runs.
func (w *Worker) execute(ctx context.Context, def definition, p *payload, reserved Reservation) (err error) {
	job, err := def.decode(p.Data)
	if err != nil {
		return err
	}

	// Restore the producer's trace context (for example W3C traceparent), so
	// spans created below become its children.
	w.queue.mu.RLock()
	stack, trace := w.queue.handle, w.queue.trace
	w.queue.mu.RUnlock()
	propagator, hooks := trace.resolve()
	if len(p.Headers) > 0 {
		ctx = propagator.Extract(ctx, p.Headers)
	}

	traceID := p.TraceID
	if traceID == "" {
		traceID = traceIDOf(ctx)
	}
	info := Info{
		ID:      p.ID,
		Name:    def.name,
		Queue:   reserved.Queue(),
		Attempt: reserved.Attempts(),
		TraceID: traceID,
	}
	ctx, endSpan := startHook(ctx, info, hooks.Handle)
	defer func() { endSpan(err) }()

	// The execution context ignores the worker's cancellation and lives
	// under the job's Timeout instead.
	timeout := def.options.timeout()
	jobCtx, cancel := context.WithTimeoutCause(context.WithoutCancel(ctx), timeout, &TimeoutError{Timeout: timeout})
	defer cancel()

	jobCtx = context.WithValue(jobCtx, infoKey{}, info)
	if traceID != "" {
		jobCtx = logs.WithTraceID(jobCtx, traceID)
	}

	var lostLease atomic.Bool
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		w.heartbeat(jobCtx, reserved, cancel, &lostLease)
	}()

	// Keep renewing during middleware post-processing. An observer sees
	// the result of the attempt, while settlement still checks ownership
	// after the entire chain has returned.
	err = stack.run(jobCtx, func(ctx context.Context) error {
		var result error
		if jobCtx.Err() == nil && ctx.Err() == nil {
			result = callHandle(job, ctx)
		} else {
			result = ctx.Err()
		}
		if lostLease.Load() {
			return &LeaseLostError{ID: p.ID}
		}
		if cause := context.Cause(jobCtx); cause != nil {
			return cause
		}
		return result
	})
	cancel()
	<-heartbeatDone
	if lostLease.Load() {
		return &LeaseLostError{ID: p.ID}
	}
	return err
}

// callHandle converts a panic in Job.Handle into a retryable error.
func callHandle(job Job, ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &PanicError{Value: r, Stack: debug.Stack()}
		}
	}()
	return job.Handle(ctx)
}

// heartbeat renews the lease and cancels the execution when the lease is
// lost.
func (w *Worker) heartbeat(ctx context.Context, reserved Reservation, cancel context.CancelFunc, lost *atomic.Bool) {
	ticker := time.NewTicker(Heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			renewCtx, cancelRenew := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			ok, err := reserved.Renew(renewCtx)
			cancelRenew()
			if err != nil {
				logs.L().CtxWarnf(ctx, "queue: job lease renewal failed: %v", err)
				continue
			}
			if !ok {
				lost.Store(true)
				cancel()
				return
			}
		}
	}
}

// failed runs the job's Failed settlement. It reports the settlement error so
// the caller can keep and redeliver the message; a nil result means the
// settlement succeeded or there is nothing to settle.
func (w *Worker) failed(ctx context.Context, def definition, p *payload, runErr error) error {
	job, err := def.decode(p.Data)
	if err != nil {
		return nil
	}
	hook, ok := job.(Failable)
	if !ok {
		return nil
	}

	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), def.options.timeout())
	defer cancel()
	if err := callFailed(hook, settleCtx, runErr); err != nil {
		logs.L().CtxErrorf(ctx, "queue: failure settlement failed name=%s id=%s cause=%v: %v",
			def.name, p.ID, runErr, err)
		return err
	}
	logs.L().CtxInfof(ctx, "queue: failure settlement completed name=%s id=%s", def.name, p.ID)
	return nil
}

// outlivedRetryFor reports whether the backoff wait would run past the job's
// retry window. Such a job is settled as failed now instead of after another
// delivery.
func (w *Worker) outlivedRetryFor(p *payload, def definition, attempts int) bool {
	if def.options.RetryFor <= 0 {
		return false
	}
	deadline := time.Unix(p.DispatchedAt, 0).Add(def.options.RetryFor)
	return !deadline.After(time.Now().Add(def.options.backoff(attempts)))
}

// callFailed calls the Failed hook under a panic guard.
func callFailed(job Failable, ctx context.Context, cause error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &PanicError{Value: r, Stack: debug.Stack()}
		}
	}()
	return job.Failed(ctx, cause)
}

// exhausted reports why a message can no longer succeed: it passed its retry
// window or already consumed its attempt budget.
func (w *Worker) exhausted(p *payload, def definition, attempts int) (string, bool) {
	opts := def.options
	if opts.RetryFor > 0 {
		deadline := time.Unix(p.DispatchedAt, 0).Add(opts.RetryFor)
		if !deadline.After(time.Now()) {
			return fmt.Sprintf("job exceeded its %s retry window", opts.RetryFor), true
		}
	}
	if attempts > opts.tries() {
		return fmt.Sprintf("attempts %d exceeded the limit %d", attempts, opts.tries()), true
	}
	return "", false
}

// deleteQuietly acknowledges the message. A failed acknowledgment is only
// logged: once the lease expires the message is recovered, and the business
// record must be idempotent anyway.
func (w *Worker) deleteQuietly(ctx context.Context, reserved Reservation) {
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	if _, err := reserved.Delete(deleteCtx); err != nil {
		logs.L().CtxWarnf(ctx, "queue: acknowledge failed id=%s: %v", reserved.ID(), err)
	}
}

// isUnrecoverable reports errors that retrying cannot fix because the message
// or its payload is invalid.
func isUnrecoverable(err error) bool {
	var unknown *UnknownJobError
	if errors.As(err, &unknown) {
		return true
	}
	var undecodable *UndecodableError
	return errors.As(err, &undecodable)
}

// ExhaustedError reports a job that was reserved after its retry window or
// attempt budget had already expired, so it went straight to settlement.
type ExhaustedError struct {
	Reason string
}

func (e *ExhaustedError) Error() string { return "queue: " + e.Reason }

// LeaseLostError reports that the execution lease was recovered and the
// message redelivered; the current execution no longer settles anything.
type LeaseLostError struct {
	ID JobID
}

func (e *LeaseLostError) Error() string {
	return fmt.Sprintf("queue: execution lease of job %s was lost", e.ID)
}

// sleepCtx returns false when ctx is cancelled before d elapses.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
