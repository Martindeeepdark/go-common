package logs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"syscall"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var (
	globalLogger FullLogger
)

// zapLogger implements FullLogger interface using zap
type zapLogger struct {
	logger *zap.Logger
	sugar  *zap.SugaredLogger
	level  zap.AtomicLevel
}

// Level and zapcore.Level have different numeric values.
func zapThreshold(l Level) zapcore.Level {
	switch l {
	case LevelTrace, LevelDebug:
		return zapcore.DebugLevel
	case LevelNotice, LevelWarn:
		return zapcore.WarnLevel
	case LevelError:
		return zapcore.ErrorLevel
	case LevelFatal:
		return zapcore.FatalLevel
	default:
		return zapcore.InfoLevel
	}
}

// Init initializes the global logger with zap
func Init(level Level, opts ...Option) error {
	zapLevel := zapThreshold(level)
	atomicLevel := zap.NewAtomicLevelAt(zapLevel)

	// Default encoder config
	encoderConfig := zapcore.EncoderConfig{
		TimeKey:        "time",
		LevelKey:       "level",
		NameKey:        "logger",
		CallerKey:      "caller",
		MessageKey:     "msg",
		StacktraceKey:  "stacktrace",
		LineEnding:     zapcore.DefaultLineEnding,
		EncodeLevel:    zapcore.CapitalLevelEncoder,
		EncodeTime:     zapcore.ISO8601TimeEncoder,
		EncodeDuration: zapcore.SecondsDurationEncoder,
		EncodeCaller:   zapcore.ShortCallerEncoder,
	}

	// Apply options
	config := &Config{
		Level:         level,
		EncoderConfig: encoderConfig,
		AtomicLevel:   atomicLevel,
	}

	for _, opt := range opts {
		opt(config)
	}

	// Set default encoder if not set
	if config.Encoder == nil {
		config.Encoder = zapcore.NewConsoleEncoder(encoderConfig)
	}

	// Set default output if not set
	if config.Output == nil {
		config.Output = zapcore.AddSync(zapcore.Lock(os.Stdout))
	}

	// Build core
	core := zapcore.NewCore(
		config.Encoder,
		config.Output,
		atomicLevel,
	)

	// Create logger
	logger := zap.New(core, zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel))
	z := &zapLogger{
		logger: logger,
		sugar:  logger.Sugar(),
		level:  atomicLevel,
	}

	globalLogger = z
	return nil
}

// Config for logger initialization
type Config struct {
	Level         Level
	Output        zapcore.WriteSyncer
	Encoder       zapcore.Encoder
	EncoderConfig zapcore.EncoderConfig
	AtomicLevel   zap.AtomicLevel
}

// Option for logger configuration
type Option func(*Config)

// WithOutput sets the output destination
func WithOutput(output zapcore.WriteSyncer) Option {
	return func(c *Config) {
		c.Output = output
	}
}

// WithEncoder sets the encoder
func WithEncoder(encoder zapcore.Encoder) Option {
	return func(c *Config) {
		c.Encoder = encoder
	}
}

// WithEncoderConfig sets the encoder config
func WithEncoderConfig(encoderConfig zapcore.EncoderConfig) Option {
	return func(c *Config) {
		c.EncoderConfig = encoderConfig
		c.Encoder = zapcore.NewConsoleEncoder(encoderConfig)
	}
}

// WithDevelopment enables development mode (with debug logging)
func WithDevelopment() Option {
	return func(c *Config) {
		c.EncoderConfig.EncodeLevel = zapcore.CapitalColorLevelEncoder
	}
}

// L returns the global logger instance
func L() FullLogger {
	if globalLogger == nil {
		// Initialize with default config if not initialized
		_ = Init(LevelInfo)
	}
	return globalLogger
}

// Trace logs a message at TraceLevel
func (z *zapLogger) Trace(v ...any) {
	z.sugar.Debug(fmt.Sprint(v...))
}

// Debug logs a message at DebugLevel
func (z *zapLogger) Debug(v ...any) {
	z.sugar.Debug(v...)
}

// Info logs a message at InfoLevel
func (z *zapLogger) Info(v ...any) {
	z.sugar.Info(v...)
}

// Notice logs a message at NoticeLevel (mapped to Warn in zap)
func (z *zapLogger) Notice(v ...any) {
	z.sugar.Warn(v...)
}

// Warn logs a message at WarnLevel
func (z *zapLogger) Warn(v ...any) {
	z.sugar.Warn(v...)
}

// Error logs a message at ErrorLevel
func (z *zapLogger) Error(v ...any) {
	z.sugar.Error(v...)
}

// Fatal logs a message at FatalLevel and exits
func (z *zapLogger) Fatal(v ...any) {
	z.sugar.Fatal(v...)
}

// Tracef logs a formatted message at TraceLevel
func (z *zapLogger) Tracef(format string, v ...any) {
	z.sugar.Debugf(format, v...)
}

// Debugf logs a formatted message at DebugLevel
func (z *zapLogger) Debugf(format string, v ...any) {
	z.sugar.Debugf(format, v...)
}

// Infof logs a formatted message at InfoLevel
func (z *zapLogger) Infof(format string, v ...any) {
	z.sugar.Infof(format, v...)
}

// Noticef logs a formatted message at NoticeLevel
func (z *zapLogger) Noticef(format string, v ...any) {
	z.sugar.Warnf(format, v...)
}

// Warnf logs a formatted message at WarnLevel
func (z *zapLogger) Warnf(format string, v ...any) {
	z.sugar.Warnf(format, v...)
}

// Errorf logs a formatted message at ErrorLevel
func (z *zapLogger) Errorf(format string, v ...any) {
	z.sugar.Errorf(format, v...)
}

// Fatalf logs a formatted message at FatalLevel and exits
func (z *zapLogger) Fatalf(format string, v ...any) {
	z.sugar.Fatalf(format, v...)
}

// withTraceID 从 context 中提取 traceId 并返回带 traceId 字段的 logger
// 如果 context 为 nil 或没有 traceId，返回原 logger
func (z *zapLogger) withTraceID(ctx context.Context) *zap.SugaredLogger {
	if ctx == nil {
		return z.sugar
	}

	traceID := TraceID(ctx)
	if traceID == "" {
		return z.sugar
	}

	// 返回带 traceId 字段的子 logger
	return z.sugar.With("traceId", traceID)
}

// CtxTracef logs a formatted message with context at TraceLevel
func (z *zapLogger) CtxTracef(ctx context.Context, format string, v ...any) {
	z.withTraceID(ctx).Debugf(format, v...)
}

// CtxDebugf logs a formatted message with context at DebugLevel
func (z *zapLogger) CtxDebugf(ctx context.Context, format string, v ...any) {
	z.withTraceID(ctx).Debugf(format, v...)
}

// CtxInfof logs a formatted message with context at InfoLevel
func (z *zapLogger) CtxInfof(ctx context.Context, format string, v ...any) {
	z.withTraceID(ctx).Infof(format, v...)
}

// CtxNoticef logs a formatted message with context at NoticeLevel
func (z *zapLogger) CtxNoticef(ctx context.Context, format string, v ...any) {
	z.withTraceID(ctx).Warnf(format, v...)
}

// CtxWarnf logs a formatted message with context at WarnLevel
func (z *zapLogger) CtxWarnf(ctx context.Context, format string, v ...any) {
	z.withTraceID(ctx).Warnf(format, v...)
}

// CtxErrorf logs a formatted message with context at ErrorLevel
func (z *zapLogger) CtxErrorf(ctx context.Context, format string, v ...any) {
	z.withTraceID(ctx).Errorf(format, v...)
}

// CtxFatalf logs a formatted message with context at FatalLevel and exits
func (z *zapLogger) CtxFatalf(ctx context.Context, format string, v ...any) {
	z.withTraceID(ctx).Fatalf(format, v...)
}

// SetLevel sets the logging level
func (z *zapLogger) SetLevel(level Level) {
	z.level.SetLevel(zapThreshold(level))
}

// SetOutput sets the output destination
func (z *zapLogger) SetOutput(output any) {
	// This would require recreating the logger, simplified for now
	// In production, you might want to implement this properly
}

// Sync flushes any buffered log entries
func Sync() error {
	if globalLogger != nil {
		if z, ok := globalLogger.(*zapLogger); ok {
			if err := z.logger.Sync(); err != nil {
				if isIgnorableSyncError(err) {
					return nil
				}
				return err
			}
			return nil
		}
	}
	return nil
}

func isIgnorableSyncError(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, syscall.EINVAL) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "invalid argument")
}

// Helper functions for quick access

func Trace(v ...any) {
	L().Trace(v...)
}

func Debug(v ...any) {
	L().Debug(v...)
}

func Info(v ...any) {
	L().Info(v...)
}

func Notice(v ...any) {
	L().Notice(v...)
}

func Warn(v ...any) {
	L().Warn(v...)
}

func Error(v ...any) {
	L().Error(v...)
}

func Fatal(v ...any) {
	L().Fatal(v...)
}

func Tracef(format string, v ...any) {
	L().Tracef(format, v...)
}

func Debugf(format string, v ...any) {
	L().Debugf(format, v...)
}

func Infof(format string, v ...any) {
	L().Infof(format, v...)
}

func Noticef(format string, v ...any) {
	L().Noticef(format, v...)
}

func Warnf(format string, v ...any) {
	L().Warnf(format, v...)
}

func Errorf(format string, v ...any) {
	L().Errorf(format, v...)
}

func Fatalf(format string, v ...any) {
	L().Fatalf(format, v...)
}

func CtxTracef(ctx context.Context, format string, v ...any) {
	L().CtxTracef(ctx, format, v...)
}

func CtxDebugf(ctx context.Context, format string, v ...any) {
	L().CtxDebugf(ctx, format, v...)
}

func CtxInfof(ctx context.Context, format string, v ...any) {
	L().CtxInfof(ctx, format, v...)
}

func CtxNoticef(ctx context.Context, format string, v ...any) {
	L().CtxNoticef(ctx, format, v...)
}

func CtxWarnf(ctx context.Context, format string, v ...any) {
	L().CtxWarnf(ctx, format, v...)
}

func CtxErrorf(ctx context.Context, format string, v ...any) {
	L().CtxErrorf(ctx, format, v...)
}

func CtxFatalf(ctx context.Context, format string, v ...any) {
	L().CtxFatalf(ctx, format, v...)
}

// GetSlogLogger 返回一个 *slog.Logger 用于向后兼容
// 这是一个适配层，底层仍使用 zap，但提供 slog 接口给需要的基础设施代码
func GetSlogLogger() *slog.Logger {
	if globalLogger == nil {
		_ = Init(LevelInfo)
	}

	z, ok := globalLogger.(*zapLogger)
	if !ok {
		// 降级：返回默认 slog logger
		return slog.Default()
	}

	// 创建 slog.Handler 适配器包装 zap
	handler := &zapSlogHandler{sugar: z.sugar}
	return slog.New(handler)
}

// zapSlogHandler 是 slog.Handler 的实现，底层使用 zap SugaredLogger
type zapSlogHandler struct {
	sugar *zap.SugaredLogger
}

func slogThreshold(level slog.Level) zapcore.Level {
	switch {
	case level >= slog.LevelError:
		return zapcore.ErrorLevel
	case level >= slog.LevelWarn:
		return zapcore.WarnLevel
	case level >= slog.LevelInfo:
		return zapcore.InfoLevel
	default:
		return zapcore.DebugLevel
	}
}

func (h *zapSlogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return h.sugar.Desugar().Core().Enabled(slogThreshold(level))
}

func (h *zapSlogHandler) Handle(ctx context.Context, record slog.Record) error {
	id := TraceID(ctx)
	args := make([]any, 0, 2*record.NumAttrs()+2)
	if id != "" {
		args = append(args, "traceId", id)
	}
	record.Attrs(func(attr slog.Attr) bool {
		if id == "" || attr.Key != "traceId" {
			args = append(args, attr.Key, attr.Value.Any())
		}
		return true
	})
	h.sugar.Logw(slogThreshold(record.Level), record.Message, args...)
	return nil
}

func (h *zapSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	// 将 attrs 转换为 zap fields
	var args []any
	for _, attr := range attrs {
		args = append(args, attr.Key, attr.Value.Any())
	}
	return &zapSlogHandler{sugar: h.sugar.With(args...)}
}

func (h *zapSlogHandler) WithGroup(name string) slog.Handler {
	// zap 不直接支持 group，简单实现：将 group name 作为前缀
	return &zapSlogHandler{sugar: h.sugar.Named(name)}
}
