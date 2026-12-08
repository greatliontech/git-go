package attr

import "fmt"

// ErrorKind classifies attribute evaluation failure categories.
type ErrorKind string

// Error returns the error message for k.
func (k ErrorKind) Error() string { return string(k) }

// String returns the error message for k.
func (k ErrorKind) String() string { return string(k) }

const (
	// ErrUnavailable indicates that attribute evaluation required a [Reader] or
	// rule source when none was supplied or that a required attribute source or
	// mode lookup failed.
	ErrUnavailable ErrorKind = "attr: attribute rules unavailable"

	// ErrInvalidName indicates that a requested attribute name in a query is
	// syntactically invalid (empty, starts with '-', or contains a byte outside
	// ASCII [-A-Za-z0-9_.]).
	ErrInvalidName ErrorKind = "attr: invalid attribute name"
)

// UnavailableError reports missing or failing attribute rules or mode lookups
// during attribute assembly or evaluation.
type UnavailableError struct {
	// Path is the subject path for which attribute evaluation failed.
	Path string
	// Attr is the attribute name being evaluated when known.
	Attr string
	// Source identifies the rule source or metadata surface that failed when known.
	Source string
	// Detail describes the attribute rule failure.
	Detail string
	// Err is the underlying cause, if any.
	Err error
}

// Kind returns [ErrUnavailable], or "" when e is nil.
func (e *UnavailableError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnavailable
}

// Error formats the unavailable attribute rules error message.
func (e *UnavailableError) Error() string {
	if e == nil {
		return string(ErrUnavailable)
	}
	if e.Path == "" {
		if e.Source != "" {
			if e.Err != nil {
				return fmt.Sprintf("attr: attribute rules unavailable (source %q): %s: %v", e.Source, e.Detail, e.Err)
			}
			return fmt.Sprintf("attr: attribute rules unavailable (source %q): %s", e.Source, e.Detail)
		}
		if e.Err != nil {
			return fmt.Sprintf("attr: attribute rules unavailable: %s: %v", e.Detail, e.Err)
		}
		if e.Detail != "" {
			return fmt.Sprintf("attr: attribute rules unavailable: %s", e.Detail)
		}
		return string(ErrUnavailable)
	}
	if e.Source != "" {
		if e.Err != nil {
			return fmt.Sprintf("attr: attribute rules unavailable for %q (source %q): %s: %v", e.Path, e.Source, e.Detail, e.Err)
		}
		return fmt.Sprintf("attr: attribute rules unavailable for %q (source %q): %s", e.Path, e.Source, e.Detail)
	}
	if e.Err != nil {
		return fmt.Sprintf("attr: attribute rules unavailable for %q: %s: %v", e.Path, e.Detail, e.Err)
	}
	return fmt.Sprintf("attr: attribute rules unavailable for %q: %s", e.Path, e.Detail)
}

// Is matches [ErrUnavailable].
func (e *UnavailableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnavailable
}

// Unwrap returns the underlying cause, if any.
func (e *UnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// InvalidNameError reports an invalid requested attribute name in an attribute
// query.
type InvalidNameError struct {
	// Name is the offending requested attribute name.
	Name string
}

// Kind returns [ErrInvalidName], or "" when e is nil.
func (e *InvalidNameError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidName
}

// Error formats the invalid attribute name error message.
func (e *InvalidNameError) Error() string {
	if e == nil {
		return string(ErrInvalidName)
	}
	return fmt.Sprintf("attr: invalid attribute name %q", e.Name)
}

// Is matches [ErrInvalidName].
func (e *InvalidNameError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidName
}
