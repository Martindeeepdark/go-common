// Package memoryqueue provides a process-local queue.Driver for development
// and tests. Messages and leases live only as long as the driver instance.
package memoryqueue

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Martindeeepdark/go-common/queue"
)

// Driver is safe to share between producers and workers in one process.
// Each queue is scanned in memory, so this driver is intended for small queues.
type Driver struct {
	mu      sync.Mutex
	queues  map[string]map[queue.JobID]*message
	changed chan struct{}
	seq     uint64
	now     func() time.Time
}

type message struct {
	data     []byte
	ready    time.Time // while reserved, the time the lease expires
	order    uint64
	attempts int
	owner    *reservation
}

// New creates an empty, isolated driver. Share this instance across queues
// that need to see the same messages.
func New() *Driver {
	return &Driver{queues: make(map[string]map[queue.JobID]*message), changed: make(chan struct{}), now: time.Now}
}

var _ queue.Driver = (*Driver)(nil)

// schedule wakes all waiters: they may be listening on different queues.
// The mutex protects the availability check and subscription as a unit.
func (d *Driver) schedule(m *message, ready time.Time) {
	d.seq++
	m.ready, m.order, m.owner = ready, d.seq, nil
	close(d.changed)
	d.changed = make(chan struct{})
}

// Push copies the payload and deduplicates by queue and ID until deletion.
func (d *Driver) Push(ctx context.Context, name string, id queue.JobID, payload []byte, delay time.Duration) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	q := d.queues[name]
	if q == nil {
		q = make(map[queue.JobID]*message)
		d.queues[name] = q
	}
	if q[id] != nil {
		return false, nil
	}
	m := &message{data: bytes.Clone(payload)}
	q[id] = m
	d.schedule(m, d.now().Add(max(delay, 0)))
	return true, nil
}

// Exists includes delayed and reserved messages.
func (d *Driver) Exists(ctx context.Context, name string, id queue.JobID) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return d.queues[name][id] != nil, nil
}

// Reserve checks queues in caller order. Within a queue the earliest visible
// message wins, with insertion order breaking ties. No janitor is needed.
func (d *Driver) Reserve(ctx context.Context, names []string, blockFor time.Duration) (queue.Reservation, error) {
	if len(names) == 0 {
		return nil, errors.New("memoryqueue: at least one queue is required")
	}
	if blockFor <= 0 {
		blockFor = 2 * time.Second
	}
	deadline := time.Now().Add(blockFor)
	for {
		d.mu.Lock()
		if err := ctx.Err(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
		r, wait := d.take(names, time.Until(deadline))
		changed := d.changed
		d.mu.Unlock()
		if r != nil {
			return r, nil
		}
		if wait <= 0 {
			return nil, nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (d *Driver) take(names []string, wait time.Duration) (*reservation, time.Duration) {
	now := d.now()
	for _, name := range names {
		var best *message
		var id queue.JobID
		for key, m := range d.queues[name] {
			if m.ready.After(now) {
				wait = min(wait, m.ready.Sub(now))
				continue
			}
			if best == nil || m.ready.Before(best.ready) || (m.ready.Equal(best.ready) && m.order < best.order) {
				best, id = m, key
			}
		}
		if best != nil {
			best.attempts++
			r := &reservation{driver: d, name: name, id: id, data: bytes.Clone(best.data), attempts: best.attempts}
			best.owner = r
			best.ready = now.Add(queue.Lease)
			return r, 0
		}
	}
	return nil, wait
}

type reservation struct {
	driver   *Driver
	name     string
	id       queue.JobID
	data     []byte
	attempts int
}

func (r *reservation) ID() queue.JobID { return r.id }
func (r *reservation) Queue() string   { return r.name }
func (r *reservation) Attempts() int   { return r.attempts }
func (r *reservation) Payload() []byte { return r.data }

// Pointer identity fences stale reservations even if an ID is reused.
func (r *reservation) owned(ctx context.Context, f func(*message, time.Time)) (bool, error) {
	d := r.driver
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m := d.queues[r.name][r.id]
	now := d.now()
	if m == nil || m.owner != r || !m.ready.After(now) {
		return false, nil
	}
	f(m, now)
	return true, nil
}
func (r *reservation) Renew(ctx context.Context) (bool, error) {
	return r.owned(ctx, func(m *message, now time.Time) { m.ready = now.Add(queue.Lease) })
}
func (r *reservation) Delete(ctx context.Context) (bool, error) {
	return r.owned(ctx, func(_ *message, _ time.Time) {
		q := r.driver.queues[r.name]
		delete(q, r.id)
		if len(q) == 0 {
			delete(r.driver.queues, r.name)
		}
	})
}
func (r *reservation) Release(ctx context.Context, delay time.Duration) (bool, error) {
	return r.owned(ctx, func(m *message, now time.Time) { r.driver.schedule(m, now.Add(max(delay, 0))) })
}
func (r *reservation) Doom(ctx context.Context, attempts int) (bool, error) {
	return r.owned(ctx, func(m *message, _ time.Time) { m.attempts = max(m.attempts, attempts) })
}
