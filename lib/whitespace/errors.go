package whitespace

import "fmt"

// ErrorKind classifies errors returned by package whitespace via [errors.Is].
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

// ErrInvalidRule reports an invalid whitespace rule specification, tab width,
// or mutually exclusive rule combination.
const ErrInvalidRule ErrorKind = "whitespace: invalid rule"

// InvalidRuleError reports an invalid whitespace rule option or specification.
type InvalidRuleError struct {
	Option string
	Value  string
	Reason string
}

// Error formats the invalid whitespace rule diagnostic.
func (e *InvalidRuleError) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Option != "" && e.Value != "" && e.Reason != "":
		return fmt.Sprintf("whitespace: invalid rule %s (%q): %s", e.Option, e.Value, e.Reason)
	case e.Option != "" && e.Reason != "":
		return fmt.Sprintf("whitespace: invalid rule %s: %s", e.Option, e.Reason)
	case e.Reason != "":
		return fmt.Sprintf("whitespace: invalid rule: %s", e.Reason)
	default:
		return string(ErrInvalidRule)
	}
}

// Is reports whether target matches [ErrInvalidRule].
func (e *InvalidRuleError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidRule
}
