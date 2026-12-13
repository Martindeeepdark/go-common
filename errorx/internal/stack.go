package internal

import (
	"runtime"
)

type StackTracer interface {
	StackTrace() string
}

// stack captures the current stack trace
func stack() string {
	buf := make([]byte, 4096)
	n := runtime.Stack(buf, false)
	return string(buf[:n])
}
