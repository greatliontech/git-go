package mailmap

import (
	"fmt"
	"strings"
)

// ErrorKind classifies mailmap option and source configuration failures for
// [errors.Is] matching.
type ErrorKind string

// Error returns the error message for k.
func (k ErrorKind) Error() string { return string(k) }

// String returns the error message for k.
func (k ErrorKind) String() string { return string(k) }

const (
	// ErrInvalidOptions indicates an invalid source configuration or mutually
	// exclusive compatibility option selection.
	ErrInvalidOptions ErrorKind = "rules/mailmap: invalid options"
)

// InvalidOptionsError reports an invalid mailmap option or source argument
// rejected prior to source reads and cancellation checks.
type InvalidOptionsError struct {
	Option string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidOptions], or "" when e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats the invalid mailmap options error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	var b strings.Builder
	b.WriteString(ErrInvalidOptions.Error())
	if e.Option != "" {
		b.WriteString(" (")
		b.WriteString(e.Option)
		if e.Value != "" {
			_, _ = fmt.Fprintf(&b, "=%q", e.Value)
		}
		b.WriteByte(')')
	} else if e.Value != "" {
		_, _ = fmt.Fprintf(&b, " (%q)", e.Value)
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	}
	if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	return b.String()
}

// Is matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// SourceKind classifies the origin category of a mailmap source.
type SourceKind uint8

const (
	// SourceWorktree identifies the root .mailmap entry of a working tree.
	SourceWorktree SourceKind = iota + 1
	// SourceTree identifies the root .mailmap blob of an object tree.
	SourceTree
	// SourceBlob identifies an explicitly selected blob object or expression.
	SourceBlob
	// SourceFile identifies an external mailmap file stream.
	SourceFile
	// SourceBytes identifies caller-supplied in-memory bytes.
	SourceBytes
)

// Valid reports whether k is a defined non-zero [SourceKind].
func (k SourceKind) Valid() bool {
	return k >= SourceWorktree && k <= SourceBytes
}

// String returns the canonical label of k.
func (k SourceKind) String() string {
	switch k {
	case 0:
		return "unset"
	case SourceWorktree:
		return "worktree"
	case SourceTree:
		return "tree"
	case SourceBlob:
		return "blob"
	case SourceFile:
		return "file"
	case SourceBytes:
		return "bytes"
	default:
		return fmt.Sprintf("SourceKind(%d)", uint8(k))
	}
}

// SourceOrigin identifies the provenance of a mailmap rule source or source
// failure.
type SourceOrigin struct {
	Kind   SourceKind
	Name   string
	Detail string
}

// IsZero reports whether o is the zero [SourceOrigin].
func (o SourceOrigin) IsZero() bool {
	return o == (SourceOrigin{})
}

// String formats o for human-readable diagnostics.
func (o SourceOrigin) String() string {
	if o.IsZero() {
		return ""
	}
	if o.Name != "" && o.Detail != "" {
		return fmt.Sprintf("%s:%s (%s)", o.Kind, o.Name, o.Detail)
	}
	if o.Name != "" {
		return fmt.Sprintf("%s:%s", o.Kind, o.Name)
	}
	if o.Detail != "" {
		return fmt.Sprintf("%s (%s)", o.Kind, o.Detail)
	}
	return o.Kind.String()
}

// SourceError wraps a source read, lookup, or object-type failure together with
// its [SourceOrigin] while preserving the underlying error chain via
// [SourceError.Unwrap].
type SourceError struct {
	Origin SourceOrigin
	Err    error
}

// Error formats the mailmap source failure error message.
func (e *SourceError) Error() string {
	if e == nil {
		return "rules/mailmap: source error"
	}
	orig := e.Origin.String()
	if orig != "" && e.Err != nil {
		return fmt.Sprintf("rules/mailmap: source %s: %v", orig, e.Err)
	}
	if orig != "" {
		return fmt.Sprintf("rules/mailmap: source %s", orig)
	}
	if e.Err != nil {
		return fmt.Sprintf("rules/mailmap: %v", e.Err)
	}
	return "rules/mailmap: source error"
}

// Unwrap returns the underlying source failure error.
func (e *SourceError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
