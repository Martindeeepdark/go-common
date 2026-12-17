package queue

import (
	"context"
	"time"
)

const (
	// Lease is how long a worker owns a reserved message. A message whose
	// lease expired without being acknowledged is recovered and delivered
	// again, which is how jobs survive process crashes and pod termination.
	Lease = 60 * time.Second
	// Heartbeat is the interval at which a running worker renews its lease.
	// It must be clearly shorter than Lease.
	Heartbeat = 15 * time.Second
	// settleTimeout bounds one acknowledgment or release call.
	settleTimeout = 10 * time.Second
	// settleRetryDelay is the delay used to redeliver a message whose failure
	// settlement could not be written. The next reservation sees an exhausted
	// attempt budget and retries the settlement instead of executing again.
	settleRetryDelay = 10 * time.Second
)

// Driver stores and delivers messages. Implementations must be safe for
// concurrent use. The Redis implementation lives in queue/redisqueue.
type Driver interface {
	// Push stores one message. When the job ID already exists, Push does not
	// write a duplicate and returns false.
	Push(ctx context.Context, queue string, id JobID, payload []byte, delay time.Duration) (bool, error)
	// Exists reports whether the message is still in the queue, including
	// while it is being executed.
	Exists(ctx context.Context, queue string, id JobID) (bool, error)
	// Reserve blocks until one message is available, for at most blockFor.
	// A nil reservation with a nil error means nothing was available.
	Reserve(ctx context.Context, queues []string, blockFor time.Duration) (Reservation, error)
}

// Reservation is a message currently owned by one worker.
type Reservation interface {
	// ID returns the job ID.
	ID() JobID
	// Queue returns the queue the message came from.
	Queue() string
	// Payload returns the raw message envelope.
	Payload() []byte
	// Attempts returns how many times the message has been reserved,
	// including the current attempt.
	Attempts() int
	// Renew extends the lease. It returns false when the lease is gone and
	// the message may already belong to another worker.
	Renew(ctx context.Context) (bool, error)
	// Delete acknowledges the message. It returns false when the lease is
	// gone.
	Delete(ctx context.Context) (bool, error)
	// Release returns the message to the queue after delay, used for retries.
	// It returns false when the lease is gone.
	Release(ctx context.Context, delay time.Duration) (bool, error)
	// Doom marks the message as settle-only: it caps the attempt count at the
	// given value, so every later reservation reports an exhausted budget and
	// the worker runs the failure settlement instead of executing the job
	// again. It returns false when the lease is gone.
	Doom(ctx context.Context, attempts int) (bool, error)
}
