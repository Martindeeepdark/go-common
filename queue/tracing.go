package queue

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	oteltrace "go.opentelemetry.io/otel/trace"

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

// otelPropagator is the default Propagator. It deliberately uses the W3C
// propagators directly instead of otel.GetTextMapPropagator so trace context
// propagation works with the default global configuration.
type otelPropagator struct{}

var w3cPropagator = propagation.NewCompositeTextMapPropagator(
	propagation.TraceContext{},
	propagation.Baggage{},
)

func (otelPropagator) Inject(ctx context.Context, headers map[string]string) {
	w3cPropagator.Inject(ctx, propagation.MapCarrier(headers))
}

func (otelPropagator) Extract(ctx context.Context, headers map[string]string) context.Context {
	return w3cPropagator.Extract(ctx, propagation.MapCarrier(headers))
}

// startSpan starts a queue span with the global OpenTelemetry tracer
// provider. When no provider is installed the span is a no-op.
func startSpan(ctx context.Context, name string, kind oteltrace.SpanKind, info Info) (context.Context, oteltrace.Span) {
	attrs := []attribute.KeyValue{
		attribute.String("job.id", string(info.ID)),
		attribute.String("job.name", info.Name),
		attribute.String("queue.name", info.Queue),
	}
	if info.Attempt > 0 {
		attrs = append(attrs, attribute.Int("job.attempt", info.Attempt))
	}
	return otel.Tracer("github.com/Martindeeepdark/go-common/queue").Start(ctx, name,
		oteltrace.WithSpanKind(kind),
		oteltrace.WithAttributes(attrs...),
	)
}

func endSpan(span oteltrace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

func defaultDispatchHook(ctx context.Context, info Info) (context.Context, func(error)) {
	ctx, span := startSpan(ctx, "queue.dispatch", oteltrace.SpanKindProducer, info)
	return ctx, func(err error) { endSpan(span, err) }
}

func defaultHandleHook(ctx context.Context, info Info) (context.Context, func(error)) {
	ctx, span := startSpan(ctx, "queue.process", oteltrace.SpanKindConsumer, info)
	return ctx, func(err error) { endSpan(span, err) }
}

var tracingState = struct {
	mu         sync.RWMutex
	propagator Propagator
	hooks      Hooks
}{
	propagator: otelPropagator{},
	hooks: Hooks{
		Dispatch: defaultDispatchHook,
		Handle:   defaultHandleHook,
	},
}

// SetTracing replaces the trace propagation and span hooks. Call it once
// during startup. A nil propagator disables cross-process propagation; a zero
// Hooks struct disables span creation.
func SetTracing(propagator Propagator, hooks Hooks) {
	tracingState.mu.Lock()
	defer tracingState.mu.Unlock()
	if propagator == nil {
		propagator = noopPropagator{}
	}
	tracingState.propagator = propagator
	tracingState.hooks = hooks
}

func tracing() (Propagator, Hooks) {
	tracingState.mu.RLock()
	defer tracingState.mu.RUnlock()
	propagator := tracingState.propagator
	if propagator == nil {
		propagator = noopPropagator{}
	}
	return propagator, tracingState.hooks
}

func startDispatchSpan(ctx context.Context, info Info) (context.Context, func(error)) {
	_, hooks := tracing()
	if hooks.Dispatch == nil {
		return ctx, func(error) {}
	}
	return hooks.Dispatch(ctx, info)
}

func startHandleSpan(ctx context.Context, info Info) (context.Context, func(error)) {
	_, hooks := tracing()
	if hooks.Handle == nil {
		return ctx, func(error) {}
	}
	return hooks.Handle(ctx, info)
}

// traceIDOf returns the trace ID attached to ctx, preferring the ID stored by
// the logs package so log correlation follows the application's convention.
func traceIDOf(ctx context.Context) string {
	if id := logs.TraceID(ctx); id != "" {
		return id
	}
	spanContext := oteltrace.SpanFromContext(ctx).SpanContext()
	if spanContext.HasTraceID() {
		return spanContext.TraceID().String()
	}
	return ""
}
