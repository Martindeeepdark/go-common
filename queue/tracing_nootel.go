//go:build nootel

package queue

import "context"

func defaultTracing() traceConfig        { return traceConfig{propagator: noopPropagator{}} }
func spanTraceID(context.Context) string { return "" }
