# Job

`job.Dispatcher[T]` accepts the payload and a context. Build it once from configuration. Its Publish callback maps the typed delivery to the broker's existing message format. CreatedAt is optional. Preserve DueAt on redelivery.

```go
policy := job.Policy{Queue: "invoices", Delay: time.Minute, Timeout: 15*time.Second,
    MaxAttempts: 3, Backoff: []time.Duration{time.Second, 5*time.Second}, Concurrency: 4}
dispatcher := job.Dispatcher[Invoice]{Policy: policy, Publish: publishInvoice}
err := dispatcher.Dispatch(ctx, invoice)
```

Validate the policy on startup. Each worker uses the same queue name, a unique worker name, an idempotent handler and a Redis ledger. Use one ledger prefix per environment and a globally distinct job name per task type.

- Call Store.Published with the publish result for visibility before consumption. A late publisher cannot overwrite a running attempt.
- Use Worker.Pool with a blocking consumer. Call Worker.Handle for one delivery, passing its name, stable business reference, trace ID and original due time. Acknowledge only a nil error and Decision.Ack. Otherwise redeliver using RetryAfter, with an infrastructure fallback delay on errors.
- MaxAttempts includes the first execution. Early deliveries and queue pauses do not consume attempts. A worker crash costs one attempt. A lease covers the timeout plus five seconds. Handlers must respect context cancellation. Fence the underlying side effect by business key because broker delivery is at least once.
- Persist a failed result before ACK. Permanent failures cannot be manually replayed. Store.Retry claims exhausted jobs and calls the supplied publisher with the stored reference. On publish failure the job is retryable. An interrupted replay is recoverable after 15 seconds. The audit list records up to 500 operator requests. Protect write endpoints and authorize operators in the host application.
- Store.Observe records scheduled runs. Use Schedule for the first expected tick and Heartbeats for worker liveness. Snapshot pages through 100 current states and returns the latest 500 terminal results and 20 audit events. State indexes are ordered by expiry, so delayed entries can appear first. Counters cover retained records only.

Use a single Redis primary with persistence, sufficient memory and a no-eviction policy. Losing the ledger loses retry budgets, pause flags and history. Set retention above the worst-case broker redelivery window. Failed runs must be reviewed within retention. Do not persist credentials, raw payloads or personal information in error strings or references. Publishing and recording are separate operations. Use a transactional outbox where the business write and initial dispatch must be atomic.

Run `go test -race ./job`. Tests use miniredis unless JOB_TEST_REDIS_ADDR points to an isolated Redis test instance.
