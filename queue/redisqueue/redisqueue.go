package redisqueue

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/Martindeeepdark/go-common/queue"
)

// Push stores a message. When ready time is in the future the message enters
// the delayed set. An existing job ID is deduplicated and Push returns false.
func (c *Client) Push(ctx context.Context, queueName string, id queue.JobID, payload []byte, delay time.Duration) (bool, error) {
	k := c.keysOf(queueName)
	var readyAt int64
	if delay > 0 {
		readyAt = c.now().Add(delay).UnixMilli()
	}
	res, err := pushScript.Run(ctx, c.rdb, []string{k.payloads, k.available, k.delayed, k.notify},
		string(id), payload, readyAt).Int()
	if err != nil {
		return false, fmt.Errorf("redisqueue: push %s: %w", id, err)
	}
	return res == 1, nil
}

// Exists reports whether the message is still in the queue, including while
// it is being executed.
func (c *Client) Exists(ctx context.Context, queueName string, id queue.JobID) (bool, error) {
	ok, err := c.rdb.HExists(ctx, c.keysOf(queueName).payloads, string(id)).Result()
	if err != nil {
		return false, fmt.Errorf("redisqueue: check message %s: %w", id, err)
	}
	return ok, nil
}

// Clear empties one queue and returns the number of removed messages. It is
// meant for tests and local debugging.
func (c *Client) Clear(ctx context.Context, queueName string) (int64, error) {
	k := c.keysOf(queueName)
	n, err := clearScript.Run(ctx, c.rdb, []string{
		k.payloads, k.available, k.delayed, k.reserved, k.leases, k.attempts, k.owners, k.notify,
	}).Int64()
	if err != nil {
		return 0, fmt.Errorf("redisqueue: clear queue %s: %w", queueName, err)
	}
	return n, nil
}

// Reservation is a message currently owned by one worker.
type Reservation struct {
	rdb      goredis.UniversalClient
	keys     keys
	now      func() time.Time
	queue    string
	id       queue.JobID
	payload  []byte
	attempts int
	token    string
}

// ID returns the job ID.
func (r *Reservation) ID() queue.JobID { return r.id }

// Queue returns the queue name.
func (r *Reservation) Queue() string { return r.queue }

// Payload returns the raw message envelope.
func (r *Reservation) Payload() []byte { return r.payload }

// Attempts returns how many times the message has been reserved, including
// the current attempt.
func (r *Reservation) Attempts() int { return r.attempts }

// Renew extends the lease. It returns false when this reservation no longer
// owns the message, because the lease expired and another worker recovered it.
func (r *Reservation) Renew(ctx context.Context) (bool, error) {
	expiry := r.now().Add(queue.Lease).UnixMilli()
	n, err := renewScript.Run(ctx, r.rdb, []string{
		r.keys.owners, r.keys.leases,
	}, string(r.id), r.token, expiry).Int()
	if err != nil {
		return false, fmt.Errorf("redisqueue: renew lease of %s: %w", r.id, err)
	}
	return n == 1, nil
}

// Delete acknowledges the message. It returns false when another worker owns
// the message now, in which case this execution must not settle it.
func (r *Reservation) Delete(ctx context.Context) (bool, error) {
	n, err := deleteScript.Run(ctx, r.rdb, []string{
		r.keys.owners, r.keys.leases, r.keys.payloads, r.keys.attempts, r.keys.reserved,
	}, string(r.id), r.token).Int()
	if err != nil {
		return false, fmt.Errorf("redisqueue: acknowledge %s: %w", r.id, err)
	}
	return n == 1, nil
}

// Doom marks the message as settle-only: it caps the attempt count at
// attempts, so every later reservation reports an exhausted budget and the
// worker goes straight to the failure settlement without executing the job
// again. It returns false when this reservation no longer owns the message.
func (r *Reservation) Doom(ctx context.Context, attempts int) (bool, error) {
	n, err := doomScript.Run(ctx, r.rdb, []string{
		r.keys.owners, r.keys.leases, r.keys.attempts,
	}, string(r.id), r.token, attempts).Int()
	if err != nil {
		return false, fmt.Errorf("redisqueue: doom %s: %w", r.id, err)
	}
	return n == 1, nil
}

// Release returns the message to the queue after delay. It returns false when
// another worker owns the message now and the release is rejected.
func (r *Reservation) Release(ctx context.Context, delay time.Duration) (bool, error) {
	var readyAt int64
	if delay > 0 {
		readyAt = r.now().Add(delay).UnixMilli()
	}
	n, err := releaseScript.Run(ctx, r.rdb, []string{
		r.keys.owners, r.keys.leases, r.keys.payloads, r.keys.reserved, r.keys.available, r.keys.delayed, r.keys.notify,
	}, string(r.id), r.token, readyAt).Int()
	if err != nil {
		return false, fmt.Errorf("redisqueue: release %s: %w", r.id, err)
	}
	return n == 1, nil
}

// Reserve takes one message: it first runs one atomic take per queue; when all
// are empty and blockFor is positive it blocks on the notify token lists for
// at most blockFor, then takes one more time. A nil reservation with a nil
// error means nothing became available during the wait.
//
// Blocking happens only on the notify token lists, never on job data: a
// timeout or a process that stops waiting cannot leave a message in a
// half-reserved state.
func (c *Client) Reserve(ctx context.Context, queues []string, blockFor time.Duration) (queue.Reservation, error) {
	if len(queues) == 0 {
		return nil, errors.New("redisqueue: Reserve requires at least one queue name")
	}
	if blockFor <= 0 {
		blockFor = c.blockFor
	}
	// go-redis truncates blocking timeouts to whole seconds. Keep the lower
	// bound at one second so the actual wait matches the intent.
	if blockFor < time.Second {
		blockFor = time.Second
	}

	for _, name := range queues {
		res, err := c.take(ctx, name, false)
		if err != nil {
			return nil, err
		}
		if res != nil {
			return res, nil
		}
	}

	notify, err := c.wait(ctx, queues, blockFor)
	if err != nil {
		return nil, err
	}
	// Take again after a wake-up or a timeout: a delayed message that became
	// due during the wait has no notify token and must be migrated here
	// instead of waiting for the next Reserve.
	popped := notify != ""
	for _, name := range queues {
		res, err := c.take(ctx, name, popped && c.keysOf(name).notify == notify)
		if err != nil {
			return nil, err
		}
		if res != nil {
			return res, nil
		}
	}
	return nil, nil
}

// take atomically reserves one message from a single queue. The same Lua
// script migrates due delayed messages, recovers expired leases, pops the
// oldest available ID, reads its payload, increments the attempt count, writes
// the lease and registers the reservation, so no interruption can leave a
// message popped without a lease. poppedNotify reports that BLPop already
// consumed this queue's wake-up token.
func (c *Client) take(ctx context.Context, queueName string, poppedNotify bool) (queue.Reservation, error) {
	k := c.keysOf(queueName)
	popped := 0
	if poppedNotify {
		popped = 1
	}
	token, err := newLeaseToken()
	if err != nil {
		return nil, fmt.Errorf("redisqueue: reserve from queue %s: %w", queueName, err)
	}
	res, err := takeScript.Run(ctx, c.rdb, []string{
		k.payloads, k.available, k.delayed, k.leases, k.attempts, k.reserved, k.notify, k.owners,
	}, c.now().UnixMilli(), int64(queue.Lease/time.Millisecond), popped, token).Result()
	if errors.Is(err, goredis.Nil) {
		return nil, nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("redisqueue: reserve from queue %s: %w", queueName, err)
	}

	values, ok := res.([]any)
	if !ok || len(values) != 3 {
		return nil, fmt.Errorf("redisqueue: unexpected reserve result for queue %s: %v", queueName, res)
	}
	id, _ := values[0].(string)
	payload, _ := values[1].(string)
	attempts, err := strconv.Atoi(values[2].(string))
	if err != nil {
		return nil, fmt.Errorf("redisqueue: parse attempts of %s: %w", id, err)
	}
	return &Reservation{
		rdb:      c.rdb,
		keys:     k,
		now:      c.now,
		queue:    queueName,
		id:       queue.JobID(id),
		payload:  []byte(payload),
		attempts: attempts,
		token:    token,
	}, nil
}

// newLeaseToken returns the random ownership token of one reservation. Every
// reservation gets its own token, so a stale worker that reserved an earlier
// message with the same ID cannot settle the new one.
func newLeaseToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate lease token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// wait blocks on the notify token lists of all queues for at most blockFor and
// returns the key that woke it, or an empty string on timeout. A wait longer
// than blockFor+blockSlack is reported as an unresponsive Redis, so the worker
// cannot hang forever.
func (c *Client) wait(ctx context.Context, queues []string, blockFor time.Duration) (string, error) {
	notifyKeys := make([]string, len(queues))
	for i, name := range queues {
		notifyKeys[i] = c.keysOf(name).notify
	}

	waitCtx, cancel := context.WithTimeout(ctx, blockFor+blockSlack)
	defer cancel()
	popped, err := c.rdb.BLPop(waitCtx, blockFor, notifyKeys...).Result()
	switch {
	case errors.Is(err, goredis.Nil):
		return "", nil
	case err != nil && ctx.Err() == nil && waitCtx.Err() != nil:
		return "", fmt.Errorf("redisqueue: Redis did not answer a %s blocking wait: %w", blockFor+blockSlack, err)
	case err != nil:
		return "", err
	}
	return popped[0], nil
}

var _ queue.Driver = (*Client)(nil)
var _ queue.Reservation = (*Reservation)(nil)
