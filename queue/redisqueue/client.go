// Package redisqueue implements the queue driver on Redis.
//
// Every queue is namespaced under <prefix>:queues:{<name>} and uses these
// keys:
//
//	:payloads  Hash   job_id -> message envelope
//	:available List   job IDs ready to be reserved (right in, left out, FIFO)
//	:delayed   ZSet   job_id -> earliest delivery time in milliseconds
//	:reserved  List   job IDs currently reserved by a worker
//	:leases    ZSet   job_id -> lease expiry in milliseconds
//	:attempts  Hash   job_id -> reservation count
//	:owners    Hash   job_id -> lease token of the current reservation
//	:notify    List   wake-up tokens consumed by BLPop of idle workers
//
// Reserving (migrating due messages, recovering expired leases, popping the
// ID, reading the payload, counting the attempt and writing the lease) runs in
// one Lua script. Every reservation carries a random lease token; renew,
// release and delete verify that token, so competing workers cannot execute,
// settle or lose the same message twice.
package redisqueue

import (
	"context"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// DefaultBlockFor is how long Reserve waits when no message is available.
const DefaultBlockFor = 2 * time.Second

// blockSlack is the allowance on top of blockFor before a blocked call is
// treated as an unresponsive Redis: exceeding blockFor+blockSlack errors out
// instead of hanging forever.
const blockSlack = 5 * time.Second

// Client is a Redis queue driver. It is safe for concurrent use and may be
// shared by several worker goroutines.
type Client struct {
	rdb      goredis.UniversalClient
	prefix   string
	blockFor time.Duration
	now      func() time.Time
}

// New creates a Redis driver. prefix separates environments, for example
// "billing:prod"; actual queue keys become
// "<prefix>:queues:{<name>}".
func New(rdb goredis.UniversalClient, prefix string) *Client {
	prefix = strings.TrimSuffix(strings.TrimSpace(prefix), ":")
	return &Client{
		rdb:      rdb,
		prefix:   prefix,
		blockFor: DefaultBlockFor,
		now:      time.Now,
	}
}

// WithBlockFor changes the default Reserve wait, useful in tests and to
// reduce idle polling overhead.
func (c *Client) WithBlockFor(d time.Duration) *Client {
	if d > 0 {
		c.blockFor = d
	}
	return c
}

// keysOf returns the key set of one queue.
type keys struct {
	payloads  string
	available string
	delayed   string
	reserved  string
	leases    string
	attempts  string
	owners    string
	notify    string
}

func (c *Client) keysOf(queue string) keys {
	base := fmt.Sprintf("%s:queues:{%s}", c.prefix, queue)
	return keys{
		payloads:  base + ":payloads",
		available: base + ":available",
		delayed:   base + ":delayed",
		reserved:  base + ":reserved",
		leases:    base + ":leases",
		attempts:  base + ":attempts",
		owners:    base + ":owners",
		notify:    base + ":notify",
	}
}

// Ping checks Redis connectivity for startup self-checks.
func (c *Client) Ping(ctx context.Context) error {
	if err := c.rdb.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redisqueue: connect to Redis: %w", err)
	}
	return nil
}
