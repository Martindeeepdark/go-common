// Package queue provides an asynchronous job queue: a producer dispatches a
// typed job into a queue, and a worker process executes it later.
//
// A job is a struct value that implements [Job]. Register every job type with
// [New] on both the producer and the worker side. The registered name, the
// job's JSON fields and its [Options] must stay compatible once messages are
// in flight, because messages carry only the name and the encoded struct.
//
//	q, err := queue.New(redisqueue.New(rdb, "billing:prod"), InvoiceJob{})
//	id, err := q.Dispatch(ctx, InvoiceJob{InvoiceID: 42})
//
// Retries, timeouts and the final failure callback are controlled by
// [Options]. A job may implement [Failable] to settle its business record
// after the last attempt.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
)

// JobID is the stable identifier of a job. A producer may choose the ID
// explicitly (for example "export:42") so that dispatching the same business
// task twice is deduplicated by the driver.
type JobID string

// NewID returns a new job ID. UUID v7 is time ordered, which keeps IDs useful
// when sorting logs by creation time.
func NewID() JobID {
	id, err := uuid.NewV7()
	if err != nil {
		return JobID(uuid.NewString())
	}
	return JobID(id.String())
}

const (
	// defaultTimeout is the execution timeout when a job declares none.
	defaultTimeout = 60 * time.Second
	// defaultQueue is the queue name used when a job declares none.
	defaultQueue = "default"
	// payloadVersion is the envelope version. A message with any other
	// version is treated as undecodable and dropped.
	payloadVersion = 1
)

// Options describes how a job is executed.
type Options struct {
	// Queue is the queue the job is dispatched to. Empty means "default".
	Queue string
	// Tries is the maximum number of executions, including the first one.
	// Values below 1 are treated as 1.
	Tries int
	// Backoff is the delay before the next attempt, indexed by the failed
	// attempt number. The last element repeats when attempts exceed its
	// length.
	Backoff []time.Duration
	// Timeout is the time limit of a single execution. A timed out execution
	// is a retryable failure.
	Timeout time.Duration
	// RetryFor is the overall retry window measured from the first dispatch.
	// Once it has passed, the job is settled as failed without another
	// attempt. Zero means the window is unlimited and only Tries applies.
	RetryFor time.Duration
}

func (o Options) tries() int {
	if o.Tries < 1 {
		return 1
	}
	return o.Tries
}

func (o Options) timeout() time.Duration {
	if o.Timeout <= 0 {
		return defaultTimeout
	}
	return o.Timeout
}

func (o Options) queueName() string {
	if o.Queue == "" {
		return defaultQueue
	}
	return o.Queue
}

// backoff returns the delay after the given failed attempt, which starts at 1.
func (o Options) backoff(attempt int) time.Duration {
	if len(o.Backoff) == 0 {
		return 0
	}
	i := attempt - 1
	if i < 0 {
		i = 0
	}
	if i >= len(o.Backoff) {
		i = len(o.Backoff) - 1
	}
	return o.Backoff[i]
}

// Job is an asynchronous task. Handle returns nil on success; any other error
// is a failed execution whose retry is controlled by Options.
type Job interface {
	Handle(ctx context.Context) error
}

// Failable is an optional interface. When a job's final attempt fails, the
// worker calls Failed so the job can settle its business record as
// failed. Failed must be idempotent. The worker may retry it until it returns nil.
type Failable interface {
	Failed(ctx context.Context, err error) error
}

// Named is an optional interface that overrides the registered job name.
// JobName must be stable forever: changing it makes in-flight messages
// unknown to the worker.
type Named interface {
	JobName() string
}

// Optioned is an optional interface that overrides the default Options.
type Optioned interface {
	JobOptions() Options
}

// UnknownJobError reports a message whose job name is not registered in the
// worker's queue.
type UnknownJobError struct {
	Job string
}

func (e *UnknownJobError) Error() string {
	return fmt.Sprintf("queue: job %q is not registered", e.Job)
}

// UndecodableError reports a message or job payload that cannot be decoded.
type UndecodableError struct {
	Job string
	Err error
}

func (e *UndecodableError) Error() string {
	if e.Job == "" {
		return fmt.Sprintf("queue: undecodable message: %v", e.Err)
	}
	return fmt.Sprintf("queue: undecodable payload for job %q: %v", e.Job, e.Err)
}

func (e *UndecodableError) Unwrap() error { return e.Err }

// TimeoutError reports an execution that exceeded its Options.Timeout.
type TimeoutError struct {
	Timeout time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("queue: job execution exceeded %s", e.Timeout)
}

// PanicError reports a panic inside Job.Handle or Failable.Failed. It is
// treated as a retryable failure.
type PanicError struct {
	Value any
	Stack []byte
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("queue: job panicked: %v", e.Value)
}

// permanentError wraps an error that must not be retried.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Fail marks err as permanent: the worker does not retry it and goes straight
// to the Failable settlement. Use it for failures that cannot succeed on a
// later attempt, such as an invalid business state or a deleted account.
func Fail(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

// IsPermanent reports whether err was marked by [Fail].
func IsPermanent(err error) bool {
	var pe *permanentError
	return errors.As(err, &pe)
}

// Info identifies an operation in middleware, Job.Handle and Failable.Failed.
// Attempt starts at one for execution. It is zero at dispatch and on
// settlement-only deliveries (including expiration before execution).
type Info struct {
	ID      JobID
	Name    string
	Queue   string
	Attempt int
	TraceID string
}

type infoKey struct{}

// FromContext returns operation metadata or its zero value when absent.
func FromContext(ctx context.Context) Info {
	if info, ok := ctx.Value(infoKey{}).(Info); ok {
		return info
	}
	return Info{}
}

// definition is the registry entry of one job type.
type definition struct {
	name      string
	typ       reflect.Type // struct type, used to rebuild the job from JSON
	options   Options
	hasFailed bool
}

// newDefinition validates a job prototype and builds its registry entry.
func newDefinition(job Job) (definition, error) {
	t := reflect.TypeOf(job)
	if t == nil || t.Kind() != reflect.Struct {
		return definition{}, fmt.Errorf("queue: jobs must be registered as struct values, got %T", job)
	}

	name := t.Name()
	if named, ok := job.(Named); ok {
		name = named.JobName()
	} else if pkg := t.PkgPath(); pkg != "" {
		// Qualify the type name so equal names from different packages do not
		// collide in one registry.
		name = pkg + "." + t.Name()
	}
	if strings.TrimSpace(name) == "" {
		return definition{}, fmt.Errorf("queue: JobName of %T is empty", job)
	}

	var opts Options
	if optioned, ok := job.(Optioned); ok {
		opts = optioned.JobOptions()
	}
	_, hasFailed := job.(Failable)

	return definition{name: name, typ: t, options: opts, hasFailed: hasFailed}, nil
}

// decode rebuilds a job instance from its JSON payload.
func (d definition) decode(data json.RawMessage) (Job, error) {
	ptr := reflect.New(d.typ)
	job, ok := ptr.Interface().(Job)
	if !ok {
		return nil, fmt.Errorf("queue: registered type %s does not implement Job", d.typ.String())
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, job); err != nil {
			return nil, &UndecodableError{Job: d.name, Err: err}
		}
	}
	return job, nil
}
