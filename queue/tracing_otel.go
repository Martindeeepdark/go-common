//go:build !nootel

package queue

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	oteltrace "go.opentelemetry.io/otel/trace"
)

func defaultTracing() traceConfig {
	return traceConfig{otelPropagator{}, Hooks{Dispatch: defaultDispatchHook, Handle: defaultHandleHook}}
}

func spanTraceID(ctx context.Context) string {
	spanContext := oteltrace.SpanFromContext(ctx).SpanContext()
	if spanContext.HasTraceID() {
		return spanContext.TraceID().String()
	}
	return ""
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
