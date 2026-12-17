package queue

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Martindeeepdark/go-common/logs"
)

func TestMain(m *testing.M) {
	logs.L().SetLevel(logs.LevelFatal)
	os.Exit(m.Run())
}

// fakeDriver keeps messages in memory so dispatch and execution semantics can
// be tested without Redis.
type fakeDriver struct {
	mu       sync.Mutex
	messages map[string]map[JobID][]byte
	attempts map[JobID]int
}

func newFakeDriver() *fakeDriver {
	return &fakeDriver{messages: map[string]map[JobID][]byte{}, attempts: map[JobID]int{}}
}

func (d *fakeDriver) Push(_ context.Context, queueName string, id JobID, payload []byte, _ time.Duration) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.messages[queueName][id]; ok {
		return false, nil
	}
	if d.messages[queueName] == nil {
		d.messages[queueName] = map[JobID][]byte{}
	}
	d.messages[queueName][id] = payload
	return true, nil
}

func (d *fakeDriver) Exists(_ context.Context, queueName string, id JobID) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.messages[queueName][id]
	return ok, nil
}

func (d *fakeDriver) Reserve(_ context.Context, queues []string, _ time.Duration) (Reservation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, queueName := range queues {
		for id, data := range d.messages[queueName] {
			d.attempts[id]++
			return &fakeReservation{driver: d, queue: queueName, id: id, payload: data, attempts: d.attempts[id]}, nil
		}
	}
	return nil, nil
}

type fakeReservation struct {
	driver   *fakeDriver
	queue    string
	id       JobID
	payload  []byte
	attempts int
}

func (r *fakeReservation) ID() JobID                           { return r.id }
func (r *fakeReservation) Queue() string                       { return r.queue }
func (r *fakeReservation) Payload() []byte                     { return r.payload }
func (r *fakeReservation) Attempts() int                       { return r.attempts }
func (r *fakeReservation) Renew(context.Context) (bool, error) { return true, nil }

func (r *fakeReservation) Delete(context.Context) (bool, error) {
	r.driver.mu.Lock()
	defer r.driver.mu.Unlock()
	delete(r.driver.messages[r.queue], r.id)
	return true, nil
}

func (r *fakeReservation) Release(context.Context, time.Duration) (bool, error) { return true, nil }

func (r *fakeReservation) Doom(_ context.Context, attempts int) (bool, error) {
	r.driver.mu.Lock()
	defer r.driver.mu.Unlock()
	if r.driver.attempts[r.id] != r.attempts {
		return false, nil
	}
	r.driver.attempts[r.id] = attempts
	return true, nil
}

// runOnce reserves and executes one message.
func runOnce(t *testing.T, q *Queue, queueName string) {
	t.Helper()
	reserved, err := q.Driver().Reserve(context.Background(), []string{queueName}, 0)
	if err != nil {
		t.Fatalf("reserve failed: %v", err)
	}
	if reserved == nil {
		t.Fatalf("queue is empty")
	}
	q.Worker(queueName).process(context.Background(), reserved)
}

// counter counts executions and failure settlements per job name. A job is
// rebuilt from its message on every execution, so the counts live outside the
// job value.
type counter struct {
	mu      sync.Mutex
	handled int
	failed  int
}

func (c *counter) incHandled() { c.mu.Lock(); c.handled++; c.mu.Unlock() }
func (c *counter) incFailed()  { c.mu.Lock(); c.failed++; c.mu.Unlock() }
func (c *counter) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.handled, c.failed
}

var counters sync.Map

func counterOf(name string) *counter {
	v, _ := counters.LoadOrStore(name, &counter{})
	return v.(*counter)
}

// countingJob fails with FailWith when it is set, and as a permanent failure
// when FailWith is "permanent".
type countingJob struct {
	Name     string `json:"name"`
	FailWith string `json:"fail_with"`
}

func (j countingJob) Handle(context.Context) error {
	counterOf(j.Name).incHandled()
	if j.FailWith == "" {
		return nil
	}
	err := errors.New(j.FailWith)
	if j.FailWith == "permanent" {
		return Fail(err)
	}
	return err
}

func (j countingJob) Failed(context.Context, error) error {
	counterOf(j.Name).incFailed()
	return nil
}

func (countingJob) JobOptions() Options {
	return Options{Queue: "test", Tries: 2, Backoff: []time.Duration{0}}
}

func (j countingJob) JobName() string { return j.Name }

func TestDispatchWithIDIsIdempotent(t *testing.T) {
	driver := newFakeDriver()
	job := countingJob{Name: "test-idempotent"}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}

	ctx := context.Background()
	if err := q.DispatchWithID(ctx, "exports:1", job); err != nil {
		t.Fatalf("first dispatch: %v", err)
	}
	if err := q.DispatchWithID(ctx, "exports:1", job); err != nil {
		t.Fatalf("second dispatch of the same ID must succeed: %v", err)
	}

	if count := len(driver.messages["test"]); count != 1 {
		t.Fatalf("a job ID must keep one message, got %d", count)
	}
}

func TestWorkerDeletesMessageOnSuccess(t *testing.T) {
	driver := newFakeDriver()
	job := countingJob{Name: "test-success"}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	if err := q.DispatchWithID(context.Background(), "job-1", job); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	runOnce(t, q, "test")

	if handled, failed := counterOf(job.Name).counts(); handled != 1 || failed != 0 {
		t.Fatalf("expected 1 execution and no failure settlement, got %d/%d", handled, failed)
	}
	if exists, _ := driver.Exists(context.Background(), "test", "job-1"); exists {
		t.Fatalf("a successful message must be acknowledged")
	}
}

func TestWorkerRetriesThenSettlesFailure(t *testing.T) {
	driver := newFakeDriver()
	job := countingJob{Name: "test-fail", FailWith: "boom"}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	if err := q.DispatchWithID(context.Background(), "job-2", job); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	// Tries is 2: the first failure schedules a retry, the second settles the
	// message as failed.
	runOnce(t, q, "test")
	runOnce(t, q, "test")

	if handled, failed := counterOf(job.Name).counts(); handled != 2 {
		t.Fatalf("expected 2 executions, got %d", handled)
	} else if failed != 1 {
		t.Fatalf("expected 1 failure settlement, got %d", failed)
	}
	if exists, _ := driver.Exists(context.Background(), "test", "job-2"); exists {
		t.Fatalf("a finally failed message must be dropped")
	}
}

func TestWorkerPermanentFailureSkipsRetry(t *testing.T) {
	driver := newFakeDriver()
	job := countingJob{Name: "test-permanent", FailWith: "permanent"}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	if err := q.DispatchWithID(context.Background(), "job-3", job); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	runOnce(t, q, "test")

	if handled, failed := counterOf(job.Name).counts(); handled != 1 {
		t.Fatalf("a permanent failure must not be retried, got %d executions", handled)
	} else if failed != 1 {
		t.Fatalf("expected 1 failure settlement, got %d", failed)
	}
}

func TestRegisterRejectsDuplicateName(t *testing.T) {
	driver := newFakeDriver()
	a := countingJob{Name: "dup"}
	b := countingJob{Name: "dup"}
	if _, err := New(driver, a, b); err == nil {
		t.Fatalf("registering two jobs with the same name must fail")
	}
}

// expiryJob exposes the retry window and backoff through its message so one
// test type covers both.
type expiryJob struct {
	Name       string `json:"name"`
	FailWith   string `json:"fail_with"`
	Tries      int    `json:"tries"`
	RetryForMs int    `json:"retry_for_ms"`
	BackoffMs  int    `json:"backoff_ms"`
}

func (j expiryJob) Handle(context.Context) error {
	counterOf(j.Name).incHandled()
	if j.FailWith == "" {
		return nil
	}
	return errors.New(j.FailWith)
}

func (j expiryJob) Failed(context.Context, error) error {
	counterOf(j.Name).incFailed()
	return nil
}

func (j expiryJob) JobOptions() Options {
	tries := j.Tries
	if tries < 1 {
		tries = 1
	}
	return Options{
		Queue:    "test",
		Tries:    tries,
		Backoff:  []time.Duration{time.Duration(j.BackoffMs) * time.Millisecond},
		RetryFor: time.Duration(j.RetryForMs) * time.Millisecond,
	}
}

func (j expiryJob) JobName() string { return j.Name }

// TestRetryForExpirySettlesWithoutRunning covers a message reserved after its
// retry window closed: it must not run Handle and must settle as failed right
// away instead of being redelivered.
func TestRetryForExpirySettlesWithoutRunning(t *testing.T) {
	driver := newFakeDriver()
	job := expiryJob{Name: "test-retryfor-expired", Tries: 5, RetryForMs: 50, BackoffMs: 0}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	if err := q.DispatchWithID(context.Background(), "job-expired", job); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	time.Sleep(100 * time.Millisecond)
	runOnce(t, q, "test")

	if handled, failed := counterOf(job.Name).counts(); handled != 0 || failed != 1 {
		t.Fatalf("an expired message must settle without running, got %d/%d", handled, failed)
	}
	if exists, _ := driver.Exists(context.Background(), "test", "job-expired"); exists {
		t.Fatalf("an expired message must be dropped after settlement")
	}
}

// TestBackoffPastRetryForFailsForGood covers a failing job whose backoff would
// run past its retry window: it settles as failed now instead of waiting for
// one more delivery.
func TestBackoffPastRetryForFailsForGood(t *testing.T) {
	driver := newFakeDriver()
	job := expiryJob{Name: "test-retryfor-outlived", FailWith: "boom", Tries: 5, RetryForMs: 1000, BackoffMs: 600000}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	if err := q.DispatchWithID(context.Background(), "job-outlived", job); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	runOnce(t, q, "test")

	if handled, failed := counterOf(job.Name).counts(); handled != 1 || failed != 1 {
		t.Fatalf("expected 1 execution and 1 failure settlement, got %d/%d", handled, failed)
	}
	if exists, _ := driver.Exists(context.Background(), "test", "job-outlived"); exists {
		t.Fatalf("a finally failed message must be dropped")
	}
}

// failSettling makes settleJob report a failing settlement write.
var failSettling atomic.Bool

// settleJob fails every execution so the failure settlement is the only path
// left.
type settleJob struct {
	Name string `json:"name"`
}

func (j settleJob) Handle(context.Context) error {
	counterOf(j.Name).incHandled()
	return errors.New("boom")
}

func (j settleJob) Failed(context.Context, error) error {
	if failSettling.Load() {
		return errors.New("settlement write failed")
	}
	counterOf(j.Name).incFailed()
	return nil
}

func (settleJob) JobOptions() Options {
	return Options{Queue: "test", Tries: 1, Backoff: []time.Duration{0}}
}

func (j settleJob) JobName() string { return j.Name }

// TestFailedSettleErrorKeepsMessage covers a failure settlement that cannot be
// written: the message is kept and redelivered, and only dropped after the
// settlement succeeds.
func TestFailedSettleErrorKeepsMessage(t *testing.T) {
	driver := newFakeDriver()
	job := settleJob{Name: "test-settle-retry"}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	if err := q.DispatchWithID(context.Background(), "job-settle", job); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	failSettling.Store(true)
	runOnce(t, q, "test")

	if handled, failed := counterOf(job.Name).counts(); handled != 1 || failed != 0 {
		t.Fatalf("a failed settlement write must not count as settled, got %d/%d", handled, failed)
	}
	if exists, _ := driver.Exists(context.Background(), "test", "job-settle"); !exists {
		t.Fatalf("the message must be kept when its settlement write fails")
	}

	failSettling.Store(false)
	runOnce(t, q, "test")

	if handled, failed := counterOf(job.Name).counts(); handled != 1 || failed != 1 {
		t.Fatalf("redelivery must settle the message without running Handle again, got %d/%d", handled, failed)
	}
	if exists, _ := driver.Exists(context.Background(), "test", "job-settle"); exists {
		t.Fatalf("the message must be dropped after the settlement succeeds")
	}
}

// permanentSettleJob fails every execution permanently; whether its failure
// settlement can be written is controlled by failSettling.
type permanentSettleJob struct {
	Name string `json:"name"`
}

func (j permanentSettleJob) Handle(context.Context) error {
	counterOf(j.Name).incHandled()
	return Fail(errors.New("permanent boom"))
}

func (j permanentSettleJob) Failed(context.Context, error) error {
	if failSettling.Load() {
		return errors.New("settlement write failed")
	}
	counterOf(j.Name).incFailed()
	return nil
}

func (permanentSettleJob) JobOptions() Options {
	return Options{Queue: "test", Tries: 3, Backoff: []time.Duration{0}}
}

func (j permanentSettleJob) JobName() string { return j.Name }

// TestPermanentFailureWithFailingSettlementDoesNotReexecute covers a permanent
// failure whose settlement write fails while attempts remain: the redelivered
// message must settle without running Handle again.
func TestPermanentFailureWithFailingSettlementDoesNotReexecute(t *testing.T) {
	driver := newFakeDriver()
	job := permanentSettleJob{Name: "test-permanent-settle"}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	if err := q.DispatchWithID(context.Background(), "job-perm", job); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	failSettling.Store(true)
	runOnce(t, q, "test")
	runOnce(t, q, "test")

	if handled, failed := counterOf(job.Name).counts(); handled != 1 || failed != 0 {
		t.Fatalf("a redelivered permanent failure must not run Handle again, got %d/%d", handled, failed)
	}
	if exists, _ := driver.Exists(context.Background(), "test", "job-perm"); !exists {
		t.Fatalf("the message must be kept while its settlement write fails")
	}

	failSettling.Store(false)
	runOnce(t, q, "test")

	if handled, failed := counterOf(job.Name).counts(); handled != 1 || failed != 1 {
		t.Fatalf("expected one execution and one settlement in total, got %d/%d", handled, failed)
	}
	if exists, _ := driver.Exists(context.Background(), "test", "job-perm"); exists {
		t.Fatalf("the message must be dropped after the settlement succeeds")
	}
}

// timeoutJob swallows the execution timeout and returns nil, so the worker
// must detect the deadline itself.
type timeoutJob struct {
	Name string `json:"name"`
}

func (j timeoutJob) Handle(ctx context.Context) error {
	counterOf(j.Name).incHandled()
	<-ctx.Done()
	return nil
}

func (j timeoutJob) Failed(context.Context, error) error {
	counterOf(j.Name).incFailed()
	return nil
}

func (timeoutJob) JobOptions() Options {
	return Options{Queue: "test", Tries: 1, Timeout: 50 * time.Millisecond}
}

func (j timeoutJob) JobName() string { return j.Name }

// TestTimedOutJobReturningNilIsFailure covers a Handle that swallows the
// timeout and returns nil: the execution must still be judged as failed.
func TestTimedOutJobReturningNilIsFailure(t *testing.T) {
	driver := newFakeDriver()
	job := timeoutJob{Name: "test-timeout-nil"}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	if err := q.DispatchWithID(context.Background(), "job-timeout", job); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	runOnce(t, q, "test")

	if handled, failed := counterOf(job.Name).counts(); handled != 1 || failed != 1 {
		t.Fatalf("a timed-out execution must settle as failed, got %d executions %d settlements", handled, failed)
	}
	if exists, _ := driver.Exists(context.Background(), "test", "job-timeout"); exists {
		t.Fatalf("the message must be dropped after the settlement")
	}
}

func TestPayloadRejectsUnknownVersion(t *testing.T) {
	if _, err := decodePayload([]byte(`{"version":99,"id":"1","job":"x"}`)); err == nil {
		t.Fatalf("an unsupported payload version must be rejected")
	}
}
