package logs

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"go.uber.org/zap/zapcore"
)

func TestContextAtInfoThreshold(t *testing.T) {
	old := globalLogger
	t.Cleanup(func() { globalLogger = old })
	var out bytes.Buffer
	if err := Init(LevelInfo, WithOutput(zapcore.AddSync(&out))); err != nil {
		t.Fatal(err)
	}
	ctx := WithTraceID(context.Background(), "request-42")
	log := GetSlogLogger().With("worker", "one")
	if log.Enabled(ctx, slog.LevelDebug) || !log.Enabled(ctx, slog.LevelInfo) {
		t.Fatal("wrong threshold")
	}
	log.InfoContext(ctx, "dispatch", "traceId", "stale")
	CtxInfof(ctx, "consume")
	if strings.Count(out.String(), "request-42") != 2 || strings.Contains(out.String(), "stale") {
		t.Fatal(out.String())
	}
	globalLogger.SetLevel(LevelWarn)
	out.Reset()
	log.InfoContext(ctx, "hidden")
	log.WarnContext(ctx, "visible")
	if strings.Contains(out.String(), "hidden") || !strings.Contains(out.String(), "visible") {
		t.Fatal(out.String())
	}
}
