//go:build !nootel

package queue

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestMiddlewareTraceContinuity(t *testing.T) {
	old := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	defer otel.SetTracerProvider(old)
	q, err := New(newFakeDriver(), middlewareJob{})
	if err != nil {
		t.Fatal(err)
	}
	var observed []trace.SpanContext
	q.Use(Observe(func(ctx context.Context, info Info, _ time.Duration, err error) {
		sc := trace.SpanContextFromContext(ctx)
		if !sc.IsValid() || sc.TraceID().String() != info.TraceID {
			t.Errorf("missing trace on %+v", info)
		}
		if (info.Attempt > 0) != (err != nil) {
			t.Errorf("bad outcome attempt=%d err=%v", info.Attempt, err)
		}
		observed = append(observed, sc)
	}))
	if _, err := q.Dispatch(context.Background(), middlewareJob{"panic"}); err != nil {
		t.Fatal(err)
	}
	runOnce(t, q, "default")
	spans := recorder.Ended()
	if len(spans) != 2 || len(observed) != 2 {
		t.Fatalf("ended=%d observed=%d", len(spans), len(observed))
	}
	if spans[1].Parent().SpanID() != observed[0].SpanID() || observed[1].TraceID() != observed[0].TraceID() || spans[1].Status().Code != codes.Error {
		t.Fatal("consumer span lost the parent or failed to record the recovered panic")
	}
}
