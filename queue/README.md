# Queue

`queue` moves slow work out of the request path. Producers dispatch a typed job, a worker process reserves it, executes it and settles the result. `queue/redisqueue` is the Redis driver.

```go
rdb := goredis.NewClient(&goredis.Options{Addr: addr})
q, err := queue.New(redisqueue.New(rdb, "billing:prod"), InvoiceJob{})
queue.SetDefault(q)

id, err := q.Dispatch(ctx, InvoiceJob{InvoiceID: 42})
```

Run the worker in its own process. It blocks until the context is cancelled; jobs already running finish and settle under their own timeout.

```go
err := q.Worker("invoices", "default").WithConcurrency(4).Run(ctx)
```

Register job prototypes as struct values. The name comes from `JobName()` or from the package path and type name. `JobOptions()` supplies the queue name (default `default`), `Tries` (default 1), `Backoff`, `Timeout` (default 60s) and `RetryFor`. Dispatch resolves the value's type through the registry, so dispatching an unregistered type fails before anything is written.

`Dispatch` generates a UUID v7. `DispatchWithID` uses a caller-chosen ID and is idempotent: an ID already in the queue succeeds without a second message. Use the business record reference, for example `invoice:42`, when a record must produce one job. A message already executed and acknowledged can be dispatched again under the same ID.

## Single-process development

For a small local service, share one in-memory driver between dispatchers and
workers. The same Worker handles timeouts, retries and failure settlement.

```go
// import "github.com/Martindeeepdark/go-common/queue/memoryqueue"
q, err := queue.New(memoryqueue.New(), InvoiceJob{})
if err != nil {
    return err
}
if err := q.DispatchWithID(ctx, "invoice:42", InvoiceJob{InvoiceID: 42}); err != nil {
    return err
}
return q.Worker("invoices", "default").Run(ctx)
```

The driver scans the requested queues for the next visible message. It copies
payloads, deduplicates by queue and ID, and recovers expired leases on reserve.
Each instance is isolated. Stopping the process loses the entire queue,
including retry counts and delayed messages. Use Redis for durable handoff
between processes. Keep recoverable business state in your own store.

## Middleware

Register middleware once at startup on each queue instance. When producers and workers run in separate processes, configure each process independently. Jobs keep their existing `Handle` signature.

```go
q.Use(queue.Observe(func(ctx context.Context, info queue.Info, elapsed time.Duration, err error) {
    slog.InfoContext(ctx, "queue operation", "name", info.Name, "attempt", info.Attempt,
        "elapsed", elapsed, "err", err)
}))
q.UseDispatch(func(ctx context.Context, next queue.Next) error {
    if err := ctx.Err(); err != nil {
        return err
    }
    return next(ctx)
})
q.UseHandle(func(ctx context.Context, next queue.Next) error {
    info := queue.FromContext(ctx)
    slog.DebugContext(ctx, "starting job", "id", info.ID)
    return next(ctx)
})
```

The first registered middleware runs outermost. In this example the observer sees dispatch rejections and the worker's execution result. Registering middleware while a job runs affects future operations only. Middleware may run concurrently across producers and workers.

| Registration | Scope | Metadata |
| --- | --- | --- |
| `q.Use` | Both chains | `queue.FromContext(ctx)` |
| `q.UseDispatch` | After ID and type validation, around encoding and push | Attempt 0 |
| `q.UseHandle` | Each decoded execution attempt, including retries | Attempt 1 and up |

Call `next(ctx)` synchronously once. You can pass a derived context. Only the configured propagator transfers trace headers across processes. Returning an error before calling next prevents the push or execution. A consumer rejection follows the normal retry policy, including `queue.Fail(err)` for permanent failures. Returning nil without calling next yields `queue.ErrSkipped`.

Once next returns, the downstream result determines delivery and retry decisions. Calling next again returns the cached result. A panic before next becomes a `PanicError`. A panic after next is logged and preserves the result. Observers see handler panics and the job deadline as errors. They measure individual attempts, excluding acknowledgement, failure settlement, and subsequent redeliveries. Keep callbacks short.

Run the [producer and worker example](example_middleware_test.go) with `go test ./queue -run '^ExampleQueue_Use$' -v`. It uses an in-memory Redis server.

## Execution

- Return nil on success, an error to retry, `queue.Fail(err)` for a permanent failure. Panics are caught and retried as `PanicError`.
- `Tries` includes the first execution. `Backoff` is indexed by attempt and the last entry repeats.
- `RetryFor` bounds the retry window from dispatch time. A message reserved after the window settles as failed without running; a backoff that would end past the window settles immediately instead of waiting for another delivery.
- `Timeout` is enforced by the worker: a Handle that swallows the deadline and returns nil still counts as a failed execution.
- `Failed(ctx, err)` on the job runs at the final failure, whether from exhausted retries, a permanent error or an expired window. The message is acknowledged only after `Failed` returns nil. Before the settlement runs, the message is marked settle-only, so a settlement that errors or a process that crashes mid-settlement leads to a redelivery that settles again without executing Handle; the business write must still be idempotent.
- A payload that cannot be decoded and a job name that is not registered are logged and dropped: they can never succeed.
- Use `queue.FromContext(ctx)` inside `Handle` and `Failed` for the job ID, name, queue, attempt and trace ID. A failure immediately following execution carries its attempt number. When the job expires before execution or only the failure write is retried, Attempt is zero. The failure callback receives a fresh timeout even when the execution context expired.

The reservation lease is 60 seconds and is renewed every 15 seconds while the job runs. A crashed worker's message is recovered at lease expiry and costs one attempt. An execution that loses its lease stops at the next heartbeat and settles nothing: the new owner decides the outcome. Concurrency runs slots inside one process; keep heavy jobs at 1 and scale out with more worker processes.

## Tracing

Dispatch starts a `queue.dispatch` producer span, injects a W3C traceparent into the payload and creates a `queue.process` consumer span when the job runs, so both spans share one trace. `SetTracing` replaces the propagator and span hooks: a nil propagator disables cross-process propagation, a zero `Hooks` disables spans. The payload trace ID is also set with `logs.WithTraceID`, so job logs keep the producer's trace.

Use `q.SetTracing(nil, queue.Hooks{})` on one queue to disable span creation and header propagation there. Other queues still use the process defaults. A log correlation ID may still travel in the payload. With the default build, spans surround the middleware chain. The queue does not register an exporter.

Build with `-tags=nootel` to exclude the built-in OpenTelemetry implementation from `queue` and `queue/redisqueue`. Custom hooks and log IDs remain available. This tag does not remove imports in unrelated packages.

## Redis layout

Each queue is `<prefix>:queues:{<name>}` with a payload hash, an available list (FIFO), a delayed sorted set, a reserved list, a lease sorted set, an attempt hash, an owner-token hash and a notify list for blocked workers.

Push, reserve, renew, release and delete are single Lua scripts. Reserving migrates due delayed messages, recovers expired leases, pops the oldest available ID, increments its attempt count, writes the lease and registers the reservation in one step, so an interruption cannot leave a message popped without a lease. Every reservation carries a fresh random lease token: renew, release and delete check that token and the lease, so a worker whose lease was recovered cannot execute or settle the message a second time — including when the same job ID was dispatched again after the earlier message completed.

Idle workers block on the notify list instead of polling, with a 2 second default. When no message arrives they take one more look so a delayed message that became due during the wait is picked up.

Acknowledged messages leave no trace. Business history belongs in the application's own tables.

Use one prefix per environment on one Redis primary with persistence and a no-eviction policy.

```go
err := q.Driver().(*redisqueue.Client).Ping(ctx)
```

## Tests

Run `go test -race ./queue/...`. Tests run the Redis driver against miniredis, including dispatch, reservation, lease recovery, delayed release, wake-up on push, a stale reservation facing a re-dispatched message with the same ID, a worker executing a dispatched job, settle-only redelivery and a timeout swallowed by Handle.
