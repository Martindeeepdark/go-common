package redisqueue

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"

	"github.com/Martindeeepdark/go-common/logs"
	"github.com/Martindeeepdark/go-common/queue"
)

func TestMain(m *testing.M) {
	logs.L().SetLevel(logs.LevelFatal)
	os.Exit(m.Run())
}

// clock is a manually advanced clock so lease and delay tests do not sleep.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestClient(t *testing.T) (*Client, *clock) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	clk := &clock{t: time.Now()}
	c := New(rdb, "test").WithBlockFor(time.Second)
	c.now = clk.now
	return c, clk
}

func reserveOne(t *testing.T, c *Client) queue.Reservation {
	t.Helper()
	reserved, err := c.Reserve(context.Background(), []string{"default"}, 0)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if reserved == nil {
		t.Fatalf("expected one message")
	}
	return reserved
}

func TestPushStoresMessageOnce(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()

	ok, err := c.Push(ctx, "default", "job-1", []byte("payload"), 0)
	if err != nil || !ok {
		t.Fatalf("first push: ok=%v err=%v", ok, err)
	}
	ok, err = c.Push(ctx, "default", "job-1", []byte("other"), 0)
	if err != nil {
		t.Fatalf("second push: %v", err)
	}
	if ok {
		t.Fatalf("a duplicate job ID must not be stored again")
	}
	if exists, err := c.Exists(ctx, "default", "job-1"); err != nil || !exists {
		t.Fatalf("the message must exist: exists=%v err=%v", exists, err)
	}
}

func TestReserveDeleteAndAttempts(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()
	if _, err := c.Push(ctx, "default", "job-1", []byte("payload"), 0); err != nil {
		t.Fatalf("push: %v", err)
	}

	reserved := reserveOne(t, c)
	if reserved.ID() != "job-1" || reserved.Queue() != "default" || string(reserved.Payload()) != "payload" {
		t.Fatalf("unexpected reservation: id=%s queue=%s payload=%s", reserved.ID(), reserved.Queue(), reserved.Payload())
	}
	if reserved.Attempts() != 1 {
		t.Fatalf("expected the first attempt, got %d", reserved.Attempts())
	}

	ok, err := reserved.Delete(ctx)
	if err != nil || !ok {
		t.Fatalf("delete: ok=%v err=%v", ok, err)
	}
	if exists, _ := c.Exists(ctx, "default", "job-1"); exists {
		t.Fatalf("an acknowledged message must be gone")
	}
}

func TestStaleReservationCannotSettle(t *testing.T) {
	c, clk := newTestClient(t)
	ctx := context.Background()
	if _, err := c.Push(ctx, "default", "job-1", []byte("payload"), 0); err != nil {
		t.Fatalf("push: %v", err)
	}

	stale := reserveOne(t, c)
	clk.advance(queue.Lease + time.Second)

	// The expired lease is recovered on the next reservation.
	fresh := reserveOne(t, c)
	if fresh.Attempts() != 2 {
		t.Fatalf("expected the second attempt, got %d", fresh.Attempts())
	}

	if ok, err := stale.Delete(ctx); err != nil || ok {
		t.Fatalf("a stale reservation must not acknowledge: ok=%v err=%v", ok, err)
	}
	if ok, err := stale.Renew(ctx); err != nil || ok {
		t.Fatalf("a stale reservation must not renew: ok=%v err=%v", ok, err)
	}
	if ok, err := fresh.Delete(ctx); err != nil || !ok {
		t.Fatalf("the current reservation must acknowledge: ok=%v err=%v", ok, err)
	}
}

// TestStaleReservationCannotSettleNewMessageWithSameID covers the ownership
// ABA: a task with ID X is executed and acknowledged, the same ID is
// dispatched again, and a worker holding the stale first reservation (same
// attempt count as the new message's first reservation) must not be able to
// settle the new message.
func TestStaleReservationCannotSettleNewMessageWithSameID(t *testing.T) {
	c, clk := newTestClient(t)
	ctx := context.Background()
	if _, err := c.Push(ctx, "default", "job-1", []byte("payload"), 0); err != nil {
		t.Fatalf("push: %v", err)
	}

	stale := reserveOne(t, c)
	clk.advance(queue.Lease + time.Second)

	fresh := reserveOne(t, c)
	if fresh.Attempts() != 2 {
		t.Fatalf("expected the second attempt, got %d", fresh.Attempts())
	}
	if ok, err := fresh.Delete(ctx); err != nil || !ok {
		t.Fatalf("the recovered reservation must acknowledge: ok=%v err=%v", ok, err)
	}

	if ok, err := c.Push(ctx, "default", "job-1", []byte("payload-2"), 0); err != nil || !ok {
		t.Fatalf("re-dispatch of the same ID: ok=%v err=%v", ok, err)
	}
	next := reserveOne(t, c)
	if next.Attempts() != 1 {
		t.Fatalf("the re-dispatched message must start at attempt 1, got %d", next.Attempts())
	}

	if ok, err := stale.Delete(ctx); err != nil || ok {
		t.Fatalf("a stale reservation must not acknowledge the new message: ok=%v err=%v", ok, err)
	}
	if ok, err := stale.Renew(ctx); err != nil || ok {
		t.Fatalf("a stale reservation must not renew the new message: ok=%v err=%v", ok, err)
	}
	if ok, err := stale.Release(ctx, 0); err != nil || ok {
		t.Fatalf("a stale reservation must not release the new message: ok=%v err=%v", ok, err)
	}
	if exists, _ := c.Exists(ctx, "default", "job-1"); !exists {
		t.Fatalf("the new message must survive the stale settlement")
	}
}

// TestDoomCapsAttemptsForNextReservation covers the settle-only mark: after
// Doom the next reservation reports an exhausted attempt budget, and the
// current owner still settles normally.
func TestDoomCapsAttemptsForNextReservation(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()
	if _, err := c.Push(ctx, "default", "job-1", []byte("payload"), 0); err != nil {
		t.Fatalf("push: %v", err)
	}

	reserved := reserveOne(t, c)
	if ok, err := reserved.Doom(ctx, 4); err != nil || !ok {
		t.Fatalf("doom: ok=%v err=%v", ok, err)
	}
	if ok, err := reserved.Release(ctx, 0); err != nil || !ok {
		t.Fatalf("release: ok=%v err=%v", ok, err)
	}

	next := reserveOne(t, c)
	if next.Attempts() <= 4 {
		t.Fatalf("a doomed message must report an exhausted budget, got attempt %d", next.Attempts())
	}
	if ok, err := next.Delete(ctx); err != nil || !ok {
		t.Fatalf("the current reservation must still settle: ok=%v err=%v", ok, err)
	}
}

func TestRenewExtendsLease(t *testing.T) {
	c, clk := newTestClient(t)
	ctx := context.Background()
	if _, err := c.Push(ctx, "default", "job-1", []byte("payload"), 0); err != nil {
		t.Fatalf("push: %v", err)
	}

	reserved := reserveOne(t, c)
	clk.advance(queue.Lease - time.Second)
	if ok, err := reserved.Renew(ctx); err != nil || !ok {
		t.Fatalf("renew: ok=%v err=%v", ok, err)
	}

	// Past the original expiry the extended lease still holds the message.
	clk.advance(2 * time.Second)
	again, err := c.Reserve(ctx, []string{"default"}, 0)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if again != nil {
		t.Fatalf("a renewed lease must not be recovered")
	}
	if ok, err := reserved.Delete(ctx); err != nil || !ok {
		t.Fatalf("delete: ok=%v err=%v", ok, err)
	}
}

func TestReleaseRedeliversAfterReadyTime(t *testing.T) {
	c, clk := newTestClient(t)
	ctx := context.Background()
	if _, err := c.Push(ctx, "default", "job-1", []byte("payload"), 0); err != nil {
		t.Fatalf("push: %v", err)
	}

	reserved := reserveOne(t, c)
	ok, err := reserved.Release(ctx, 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("release: ok=%v err=%v", ok, err)
	}

	reserved, err = c.Reserve(ctx, []string{"default"}, 0)
	if err != nil {
		t.Fatalf("reserve before the ready time: %v", err)
	}
	if reserved != nil {
		t.Fatalf("a delayed message must not be reserved early")
	}

	clk.advance(31 * time.Second)
	reserved = reserveOne(t, c)
	if reserved.Attempts() != 2 {
		t.Fatalf("expected the second attempt, got %d", reserved.Attempts())
	}
}

func TestReserveDeliversInDispatchOrder(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()
	for _, id := range []queue.JobID{"job-1", "job-2", "job-3"} {
		if _, err := c.Push(ctx, "default", id, []byte("payload"), 0); err != nil {
			t.Fatalf("push %s: %v", id, err)
		}
	}

	for _, want := range []queue.JobID{"job-1", "job-2", "job-3"} {
		if got := reserveOne(t, c).ID(); got != want {
			t.Fatalf("expected %s, got %s", want, got)
		}
	}
}

func TestReserveWakesUpWhenMessageIsPushed(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()

	type result struct {
		reserved queue.Reservation
		err      error
	}
	done := make(chan result, 1)
	go func() {
		reserved, err := c.Reserve(ctx, []string{"default"}, 5*time.Second)
		done <- result{reserved: reserved, err: err}
	}()

	time.Sleep(100 * time.Millisecond)
	if _, err := c.Push(ctx, "default", "job-1", []byte("payload"), 0); err != nil {
		t.Fatalf("push: %v", err)
	}

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("reserve: %v", got.err)
		}
		if got.reserved == nil || got.reserved.ID() != "job-1" {
			t.Fatalf("the blocked worker was not woken with the pushed message: %+v", got.reserved)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the blocked worker was not woken by the push")
	}
}

func TestClearEmptiesQueue(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()
	if _, err := c.Push(ctx, "default", "job-1", []byte("payload"), 0); err != nil {
		t.Fatalf("push: %v", err)
	}

	n, err := c.Clear(ctx, "default")
	if err != nil || n != 1 {
		t.Fatalf("clear: n=%d err=%v", n, err)
	}
	if exists, _ := c.Exists(ctx, "default", "job-1"); exists {
		t.Fatalf("the queue must be empty after Clear")
	}
}

// handledValues receives the payloads executed by the worker.
var handledValues = make(chan string, 4)

// echoJob reports its value back through handledValues so the test can see
// that a dispatched message reached execution.
type echoJob struct {
	Value string `json:"value"`
}

func (echoJob) JobName() string { return "test.echo" }

func (echoJob) JobOptions() queue.Options {
	return queue.Options{Queue: "default", Tries: 1, Timeout: 5 * time.Second}
}

func (j echoJob) Handle(context.Context) error {
	handledValues <- j.Value
	return nil
}

// TestWorkerProcessesDispatchedJob runs a worker against the Redis driver so
// dispatch, reservation, execution and acknowledgment are covered end to end.
func TestWorkerProcessesDispatchedJob(t *testing.T) {
	c, _ := newTestClient(t)
	q, err := queue.New(c, echoJob{})
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	workerDone := make(chan error, 1)
	go func() { workerDone <- q.Worker("default").Run(ctx) }()

	if _, err := q.Dispatch(ctx, echoJob{Value: "hello"}); err != nil {
		cancel()
		t.Fatalf("dispatch: %v", err)
	}

	select {
	case got := <-handledValues:
		if got != "hello" {
			cancel()
			t.Fatalf("expected the dispatched value, got %q", got)
		}
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("the worker did not execute the dispatched job")
	}

	cancel()
	select {
	case err := <-workerDone:
		if err != nil {
			t.Fatalf("worker: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the worker did not stop after cancellation")
	}
}
