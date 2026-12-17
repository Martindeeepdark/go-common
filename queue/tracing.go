package queue

import (
	"context"
	"sync"

	"github.com/Martindeeepdark/go-common/logs"
)

// Propagator carries the cross-process trace context between dispatch and
// execution, for example a W3C traceparent.
//
// The default implementation uses the W3C Trace Context and Baggage
// propagators, so setting up an OpenTelemetry tracer provider is enough to
// connect producer and worker spans. Replace it with [SetTracing] when the
// host application uses a different propagation format.
type Propagator interface {
	// Inject writes the trace context from ctx into the message headers.
	Inject(ctx context.Context, headers map[string]string)
	// Extract rebuilds the trace context from the message headers.
	Extract(ctx context.Context, headers map[string]string) context.Context
}

// Hooks start and end the spans around dispatch and execution.
//
// Dispatch runs before the message is encoded and pushed, Handle runs before
// the job is executed. The returned end function must be called with the
// operation's error, nil on success; it ends the span and records the error.
type Hooks struct {
	Dispatch func(ctx context.Context, info Info) (context.Context, func(err error))
	Handle   func(ctx context.Context, info Info) (context.Context, func(err error))
}

// noopPropagator is used when propagation is disabled.
type noopPropagator struct{}

func (noopPropagator) Inject(context.Context, map[string]string) {}
func (noopPropagator) Extract(ctx context.Context, _ map[string]string) context.Context {
	return ctx
}

type traceConfig struct {
	propagator Propagator
	hooks      Hooks
}

var tracingState = struct {
	sync.RWMutex
	config traceConfig
}{config: defaultTracing()}

func newTraceConfig(p Propagator, h Hooks) traceConfig {
	if p == nil {
		p = noopPropagator{}
	}
	return traceConfig{p, h}
}

// SetTracing replaces the process default for queues without a local override.
func SetTracing(propagator Propagator, hooks Hooks) {
	tracingState.Lock()
	defer tracingState.Unlock()
	tracingState.config = newTraceConfig(propagator, hooks)
}

// SetTracing overrides propagation and spans only for this queue. Pass nil
// and Hooks{} to disable both while retaining log correlation IDs.
func (q *Queue) SetTracing(propagator Propagator, hooks Hooks) {
	cfg := newTraceConfig(propagator, hooks)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.trace = &cfg
}

func tracing() (Propagator, Hooks) {
	tracingState.RLock()
	defer tracingState.RUnlock()
	return tracingState.config.propagator, tracingState.config.hooks
}

func (cfg *traceConfig) resolve() (Propagator, Hooks) {
	if cfg == nil {
		return tracing()
	}
	return cfg.propagator, cfg.hooks
}

func startHook(ctx context.Context, info Info, hook func(context.Context, Info) (context.Context, func(error))) (context.Context, func(error)) {
	if hook == nil {
		return ctx, func(error) {}
	}
	return hook(ctx, info)
}

// traceIDOf returns the trace ID attached to ctx, preferring the ID stored by
// the logs package so log correlation follows the application's convention.
func traceIDOf(ctx context.Context) string {
	if id := logs.TraceID(ctx); id != "" {
		return id
	}
	return spanTraceID(ctx)
}
