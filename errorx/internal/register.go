package internal

import "sync"

const (
	DefaultErrorMsg          = "Service Internal Error"
	DefaultIsAffectStability = true
)

var (
	registryMu               sync.RWMutex
	ServiceInternalErrorCode int32 = 1
	codeDefinitions                = make(map[int32]CodeDefinition)
)

type CodeDefinition struct {
	Code              int32
	Message           string
	IsAffectStability bool
}

type RegisterOption func(definition *CodeDefinition)

func WithAffectStability(affectStability bool) RegisterOption {
	return func(definition *CodeDefinition) {
		definition.IsAffectStability = affectStability
	}
}

// Register registers an error code with message and options
func Register(code int32, msg string, opts ...RegisterOption) {
	definition := &CodeDefinition{
		Code:              code,
		Message:           msg,
		IsAffectStability: DefaultIsAffectStability,
	}

	for _, opt := range opts {
		opt(definition)
	}

	// Run user options outside the lock. Publish a snapshot, so replacing a
	// registration cannot change errors that have already been returned.
	registryMu.Lock()
	codeDefinitions[code] = *definition
	registryMu.Unlock()
}

// SetDefaultErrorCode sets the default error code for internal errors
func SetDefaultErrorCode(code int32) {
	registryMu.Lock()
	ServiceInternalErrorCode = code
	registryMu.Unlock()
}
