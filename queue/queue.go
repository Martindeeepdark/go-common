package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/Martindeeepdark/go-common/logs"
)

// Queue is the job registry and dispatch entry point. A process normally
// keeps one instance, installed with [SetDefault], shared by HTTP handlers
// that dispatch jobs and by the worker that consumes them. Sharing one
// registry guarantees that both sides agree on job names, payload fields and
// execution options.
type Queue struct {
	driver Driver

	mu       sync.RWMutex
	jobs     map[string]definition
	types    map[reflect.Type]string
	dispatch chain
	handle   chain
	trace    *traceConfig
}

// New creates a queue with an initial set of job prototypes.
func New(driver Driver, jobs ...Job) (*Queue, error) {
	if driver == nil {
		return nil, errors.New("queue: driver is required")
	}
	q := &Queue{
		driver: driver,
		jobs:   make(map[string]definition),
		types:  make(map[reflect.Type]string),
	}
	if err := q.Register(jobs...); err != nil {
		return nil, err
	}
	return q, nil
}

// Driver returns the underlying queue driver.
func (q *Queue) Driver() Driver { return q.driver }

// Register adds job prototypes to the registry. Register jobs as struct
// values, for example InvoiceJob{}. Duplicate names are rejected so a release
// cannot silently overwrite a registered job. Either every prototype is
// registered or none is.
func (q *Queue) Register(jobs ...Job) error {
	defs := make([]definition, 0, len(jobs))
	for _, job := range jobs {
		def, err := newDefinition(job)
		if err != nil {
			return err
		}
		defs = append(defs, def)
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	for _, def := range defs {
		if _, ok := q.jobs[def.name]; ok {
			return fmt.Errorf("queue: job %q is already registered", def.name)
		}
		q.jobs[def.name] = def
		q.types[def.typ] = def.name
	}
	return nil
}

// Dispatch submits a job with a generated ID.
func (q *Queue) Dispatch(ctx context.Context, job Job) (JobID, error) {
	id := NewID()
	if err := q.DispatchWithID(ctx, id, job); err != nil {
		return "", err
	}
	return id, nil
}

// DispatchWithID submits a job under the given ID. When the ID is already in
// the queue, the dispatch is treated as successful, which makes "one job per
// business record" dispatches idempotent.
func (q *Queue) DispatchWithID(ctx context.Context, id JobID, job Job) error {
	if id == "" {
		return errors.New("queue: job ID is required")
	}
	def, err := q.definitionOf(job)
	if err != nil {
		return err
	}

	q.mu.RLock()
	stack, trace := q.dispatch, q.trace
	q.mu.RUnlock()
	propagator, hooks := trace.resolve()

	info := Info{ID: id, Name: def.name, Queue: def.options.queueName(), TraceID: traceIDOf(ctx)}
	ctx, endSpan := startHook(ctx, info, hooks.Dispatch)
	if info.TraceID == "" {
		info.TraceID = traceIDOf(ctx)
	}
	ctx = context.WithValue(ctx, infoKey{}, info)
	err = stack.run(ctx, func(ctx context.Context) error {
		data, err := json.Marshal(job)
		if err != nil {
			return fmt.Errorf("queue: encode job %s: %w", def.name, err)
		}
		p := newPayload(id, def.name, data, info.TraceID)
		propagator.Inject(ctx, p.Headers)
		encoded, err := p.encode()
		if err != nil {
			return err
		}
		_, err = q.driver.Push(ctx, info.Queue, id, encoded, 0)
		return err
	})
	endSpan(err)
	if err == nil {
		logs.L().CtxInfof(ctx, "queue: job dispatched name=%s id=%s queue=%s", def.name, id, info.Queue)
	}
	return err
}

// definitionOf resolves a job prototype through its registered type. An
// unregistered job is rejected before anything is written: dispatching a
// message no worker can decode would only fill the queue with poison pills.
func (q *Queue) definitionOf(job Job) (definition, error) {
	t := reflect.TypeOf(job)
	if t == nil {
		return definition{}, errors.New("queue: job is nil")
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	q.mu.RLock()
	defer q.mu.RUnlock()
	name, ok := q.types[t]
	if !ok {
		return definition{}, fmt.Errorf("queue: job type %s is not registered", t.String())
	}
	return q.jobs[name], nil
}

func (q *Queue) lookup(name string) (definition, bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	def, ok := q.jobs[name]
	return def, ok
}

// defaultQueueState holds the process-wide queue instance.
var defaultQueueState struct {
	mu sync.RWMutex
	q  *Queue
}

// SetDefault installs the process-wide queue instance. Call it once during
// startup, in both the producer and the worker process.
func SetDefault(q *Queue) {
	defaultQueueState.mu.Lock()
	defer defaultQueueState.mu.Unlock()
	defaultQueueState.q = q
}

// Default returns the process-wide queue instance, or nil before SetDefault.
func Default() *Queue {
	defaultQueueState.mu.RLock()
	defer defaultQueueState.mu.RUnlock()
	return defaultQueueState.q
}

// Dispatch submits a job through the process-wide queue instance.
func Dispatch(ctx context.Context, job Job) (JobID, error) {
	q := Default()
	if q == nil {
		return "", errors.New("queue: default queue is not initialized")
	}
	return q.Dispatch(ctx, job)
}

// DispatchWithID submits a job through the process-wide queue instance under
// the given ID.
func DispatchWithID(ctx context.Context, id JobID, job Job) error {
	q := Default()
	if q == nil {
		return errors.New("queue: default queue is not initialized")
	}
	return q.DispatchWithID(ctx, id, job)
}
