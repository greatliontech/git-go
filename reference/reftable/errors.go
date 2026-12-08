package reftable

import "fmt"

// ErrorKind classifies reftable-specific option and compaction-factor errors,
// distinct from [object.ErrorKind] and [reference.ErrorKind].
type ErrorKind string

const (
	// ErrInvalidOptions reports out-of-range writer or compaction options.
	ErrInvalidOptions ErrorKind = "reftable: invalid options"
	// ErrInvalidCompactionFactor reports an auto-compaction factor outside [0, 255].
	ErrInvalidCompactionFactor ErrorKind = "reftable: invalid compaction factor"
	// ErrOpenReaderBusy is an injectable sentinel representing sharing prevention
	// when unlinking a retired table still held open by an active reader.
	ErrOpenReaderBusy ErrorKind = "reftable: table held open by active reader"
)

// Error returns the diagnostic string of k.
func (k ErrorKind) Error() string { return string(k) }

// InvalidOptionsError reports an invalid reftable writer or compaction option.
type InvalidOptionsError struct {
	Option string
	Value  string
	Reason string
}

// Error formats the invalid-option diagnostic.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	if e.Value != "" && e.Reason != "" {
		return fmt.Sprintf("reftable: invalid option %s (%s): %s", e.Option, e.Value, e.Reason)
	}
	if e.Value != "" {
		return fmt.Sprintf("reftable: invalid option %s (%s)", e.Option, e.Value)
	}
	if e.Reason != "" {
		return fmt.Sprintf("reftable: invalid option %s: %s", e.Option, e.Reason)
	}
	if e.Option != "" {
		return fmt.Sprintf("reftable: invalid option %s", e.Option)
	}
	return ErrInvalidOptions.Error()
}

// Is reports whether target is [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// InvalidCompactionFactorError reports a geometric compaction factor outside [0, 255].
type InvalidCompactionFactorError struct {
	Factor int
}

// Error formats the invalid-compaction-factor diagnostic.
func (e *InvalidCompactionFactorError) Error() string {
	return fmt.Sprintf("reftable: invalid compaction factor %d (must be 0..255)", e.Factor)
}

// Is reports whether target is [ErrInvalidCompactionFactor].
func (e *InvalidCompactionFactorError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidCompactionFactor
}
