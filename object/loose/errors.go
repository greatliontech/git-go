package loose

import (
	"context"
	"fmt"
)

// ErrorKind classifies domain errors originating in package loose.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions matches [*InvalidOptionsError].
	ErrInvalidOptions ErrorKind = "object/loose: invalid options"
)

// InvalidOptionsError reports an invalid codec option supplied to package loose.
type InvalidOptionsError struct {
	Field, Value, Detail string
}

// Error formats the invalid codec option error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	return fmt.Sprintf("object/loose: invalid option %s=%q: %s", e.Field, e.Value, e.Detail)
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("loose: nil context.Context is misuse")
	}
	return ctx.Err()
}
