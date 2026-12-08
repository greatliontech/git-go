// Package midx implements Git multi-pack-index (.midx) v1 and v2 wire codecs,
// zero-allocation byte-slice views, reverse-index (.rev) sidecars, incremental
// chain and batch selection algorithms, layer verification, and OS-free
// multi-pack object reading.
package midx

import (
	"context"
	"fmt"
)

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("midx: nil context.Context is misuse")
	}
	return ctx.Err()
}

// ErrorKind classifies domain errors originating in package midx.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions indicates invalid multi-pack-index encoding or selection options.
	ErrInvalidOptions ErrorKind = "midx: invalid multi-pack-index options"
)

// InvalidOptionsError reports an invalid multi-pack-index option field and value.
type InvalidOptionsError struct {
	Field, Value, Reason string
}

// Error formats the invalid multi-pack-index option error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	if e.Field != "" && e.Value != "" && e.Reason != "" {
		return fmt.Sprintf("midx: invalid MIDX option %s (%s): %s", e.Field, e.Value, e.Reason)
	}
	if e.Field != "" && e.Reason != "" {
		return fmt.Sprintf("midx: invalid MIDX option %s: %s", e.Field, e.Reason)
	}
	if e.Field != "" && e.Value != "" {
		return fmt.Sprintf("midx: invalid MIDX option %s (%s)", e.Field, e.Value)
	}
	if e.Field != "" {
		return fmt.Sprintf("midx: invalid MIDX option %s", e.Field)
	}
	if e.Reason != "" {
		return fmt.Sprintf("midx: invalid multi-pack-index options: %s", e.Reason)
	}
	return ErrInvalidOptions.Error()
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}
