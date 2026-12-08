// Package refspec implements Git's fetch and push refspec syntax, direct
// programmatic mapping construction, negative-refspec filtering, shorthand
// resolution, and pure source-to-destination reference mapping.
package refspec

import "fmt"

// ErrorKind classifies refspec syntax and pure reference-mapping errors.
type ErrorKind string

const (
	// ErrInvalidRefspec reports a refspec string or programmatic operand that
	// violates the selected fetch/push refspec grammar.
	ErrInvalidRefspec ErrorKind = "refspec: invalid refspec"
	// ErrInvalidRemotePlan reports an unmatched explicit source, ambiguous
	// shorthand, uninferable unqualified push destination, invalid deletion
	// destination, or conflicting destination mappings.
	ErrInvalidRemotePlan ErrorKind = "refspec: invalid remote plan"
)

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return string(k) }

// Error implements the standard error interface on scalar [ErrorKind] sentinels.
func (k ErrorKind) Error() string { return string(k) }

// Mode selects fetch vs. push refspec grammar and mapping rules.
type Mode uint8

const (
	// ModeFetch selects fetch refspec syntax and mapping rules.
	ModeFetch Mode = 1
	// ModePush selects push refspec syntax and mapping rules.
	ModePush Mode = 2
)

// Valid reports whether m is [ModeFetch] or [ModePush].
func (m Mode) Valid() bool {
	return m == ModeFetch || m == ModePush
}

// String returns `"fetch"` or `"push"`.
func (m Mode) String() string {
	switch m {
	case ModeFetch:
		return "fetch"
	case ModePush:
		return "push"
	default:
		return fmt.Sprintf("Mode(%d)", m)
	}
}

// InvalidRefspecError reports invalid refspec syntax or programmatic operand
// construction.
type InvalidRefspecError struct {
	Raw    string
	Mode   Mode
	Field  string
	Reason string
}

// Kind returns [ErrInvalidRefspec], or empty when e is nil.
func (e *InvalidRefspecError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidRefspec
}

// Error formats the invalid refspec error message.
func (e *InvalidRefspecError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Field != "" {
		return fmt.Sprintf("refspec: invalid %s refspec %q (%s): %s", e.Mode, e.Raw, e.Field, e.Reason)
	}
	return fmt.Sprintf("refspec: invalid %s refspec %q: %s", e.Mode, e.Raw, e.Reason)
}

// Is reports whether target matches [ErrInvalidRefspec].
func (e *InvalidRefspecError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidRefspec
}

// InvalidRemotePlanError reports a pure mapping failure such as an unmatched
// explicit source, ambiguous shorthand, uninferable destination, or conflicting
// destination updates.
type InvalidRemotePlanError struct {
	Mode        Mode
	Spec        string
	Source      string
	Destination string
	Reason      string
	Cause       error
}

// Kind returns [ErrInvalidRemotePlan], or empty when e is nil.
func (e *InvalidRemotePlanError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidRemotePlan
}

// Error formats the invalid remote mapping plan error message.
func (e *InvalidRemotePlanError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var subject string
	switch {
	case e.Spec != "":
		subject = e.Spec
	case e.Source != "" && e.Destination != "":
		subject = e.Source + ":" + e.Destination
	case e.Source != "":
		subject = e.Source
	default:
		subject = e.Destination
	}
	if subject != "" {
		return fmt.Sprintf("refspec: invalid %s plan (%q): %s", e.Mode, subject, e.Reason)
	}
	return fmt.Sprintf("refspec: invalid %s plan: %s", e.Mode, e.Reason)
}

// Is reports whether target matches [ErrInvalidRemotePlan].
func (e *InvalidRemotePlanError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidRemotePlan
}

// Unwrap returns the underlying cause error, if any.
func (e *InvalidRemotePlanError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
