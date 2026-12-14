package queue

import (
	"context"
	"sync"
	"testing"

	"github.com/Martindeeepdark/go-common/logs"
)

type traceCtxKey struct{}

// fakePropagator behaves like the W3C propagator: dispatch writes a header and
// execution restores it into the context.
type fakePropagator struct{}

func (fakePropagator) Inject(_ context.Context, headers map[string]string) {
	headers["traceparent"] = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
}

func (fakePropagator) Extract(ctx context.Context, headers map[string]string) context.Context {
	if v := headers["traceparent"]; v != "" {
		return context.WithValue(ctx, traceCtxKey{}, v)
	}
	return ctx
}

type traceRecord struct {
	mu        sync.Mutex
	dispatch  []Info
	handle    []Info
	ended     int
	traceSeen string
}

func (r *traceRecord) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dispatch, r.handle, r.ended, r.traceSeen = nil, nil, 0, ""
}

func (r *traceRecord) recordDispatch(info Info) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dispatch = append(r.dispatch, info)
}

func (r *traceRecord) recordHandle(ctx context.Context, info Info) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handle = append(r.handle, info)
	if v, ok := ctx.Value(traceCtxKey{}).(string); ok {
		r.traceSeen = v
	}
}

func (r *traceRecord) recordEnd() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ended++
}

var traceRec traceRecord

// traceJob checks whether execution can read the trace context propagated at
// dispatch time.
type traceJob struct {
	Tag string `json:"tag"`
}

func (traceJob) JobName() string { return "test-trace" }

func (traceJob) JobOptions() Options { return Options{Queue: "test", Tries: 1} }

func (traceJob) Handle(ctx context.Context) error {
	traceRec.recordHandle(ctx, FromContext(ctx))
	return nil
}

// restoreTracing puts the previous tracing configuration back after a test.
func restoreTracing(t *testing.T) {
	t.Helper()
	propagator, hooks := tracing()
	t.Cleanup(func() { SetTracing(propagator, hooks) })
}

func TestTracingHooksInjectAndRestoreContext(t *testing.T) {
	restoreTracing(t)
	traceRec.reset()
	SetTracing(fakePropagator{}, Hooks{
		Dispatch: func(ctx context.Context, info Info) (context.Context, func(error)) {
			traceRec.recordDispatch(info)
			return ctx, func(error) { traceRec.recordEnd() }
		},
		Handle: func(ctx context.Context, info Info) (context.Context, func(error)) {
			traceRec.recordHandle(ctx, info)
			return ctx, func(error) { traceRec.recordEnd() }
		},
	})

	driver := newFakeDriver()
	job := traceJob{Tag: "trace"}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	ctx := logs.WithTraceID(context.Background(), "trace-1")
	if err := q.DispatchWithID(ctx, "job-trace", job); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	traceRec.mu.Lock()
	if len(traceRec.dispatch) != 1 {
		traceRec.mu.Unlock()
		t.Fatalf("the dispatch hook must run once, got %d", len(traceRec.dispatch))
	}
	dispatchInfo := traceRec.dispatch[0]
	traceRec.mu.Unlock()
	if dispatchInfo.ID != "job-trace" || dispatchInfo.Name != "test-trace" || dispatchInfo.Queue != "test" {
		t.Fatalf("unexpected dispatch info: %+v", dispatchInfo)
	}

	runOnce(t, q, "test")

	traceRec.mu.Lock()
	defer traceRec.mu.Unlock()
	if traceRec.ended != 2 {
		t.Fatalf("both end callbacks must run, got %d", traceRec.ended)
	}
	if traceRec.traceSeen == "" {
		t.Fatalf("the job did not see the propagated trace context")
	}
	if traceRec.handle[0].TraceID != "trace-1" {
		t.Fatalf("the handle hook must see the payload trace ID, got %q", traceRec.handle[0].TraceID)
	}
	if traceRec.handle[0].Attempt != 1 {
		t.Fatalf("the handle hook must see the attempt count, got %d", traceRec.handle[0].Attempt)
	}
}

func TestPayloadCarriesTraceHeaders(t *testing.T) {
	restoreTracing(t)
	SetTracing(fakePropagator{}, Hooks{})

	driver := newFakeDriver()
	job := traceJob{Tag: "header"}
	q, err := New(driver, job)
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	if err := q.DispatchWithID(context.Background(), "job-header", job); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	p := driver.messages["test"]["job-header"]
	if p == nil {
		t.Fatalf("the message was not stored")
	}
	decoded, err := decodePayload(p)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if decoded.Headers["traceparent"] == "" {
		t.Fatalf("the payload did not carry the trace context: %+v", decoded.Headers)
	}
}
