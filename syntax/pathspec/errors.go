// Package pathspec implements programmatic Git path selection ([New], [Spec]),
// Git CLI pathspec magic string parsing ([Parse], [ParseWithCompiler], and
// [ParseItem] for ":(glob)", ":/", ":!", and ":(attr:...)"), root-relative path
// matching, attribute predicate evaluation, and shape-aware tree and index
// entry selection.
package pathspec

import "fmt"

// ErrorKind classifies pathspec failure categories.
type ErrorKind string

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return string(k) }

// Error returns the error message for k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidPathspec indicates invalid pathspec magic syntax, unknown magic
	// words or short signatures, incompatible literal and glob magic, an empty
	// input item, invalid attribute requirements, an embedded NUL byte, an absolute
	// host path, or a prefix or normalized pattern path that escapes the tree root.
	ErrInvalidPathspec ErrorKind = "pathspec: invalid pathspec"
)

// InvalidPathspecError carries structured diagnostic data for an invalid
// pathspec item or command prefix.
type InvalidPathspecError struct {
	// Item is the offending raw pathspec item or command prefix.
	Item string
	// Value is the invalid syntax fragment, magic word, or attribute clause.
	Value string
	// Detail describes why the pathspec or prefix is invalid.
	Detail string
	// Err is the optional underlying error cause.
	Err error
}

// Kind returns [ErrInvalidPathspec], or empty when e is nil.
func (e *InvalidPathspecError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidPathspec
}

// Error formats the invalid pathspec error message.
func (e *InvalidPathspecError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Value != "" && e.Value != e.Item {
		return fmt.Sprintf("pathspec: invalid pathspec %q (%q): %s", e.Item, e.Value, e.Detail)
	}
	if e.Item != "" {
		return fmt.Sprintf("pathspec: invalid pathspec %q: %s", e.Item, e.Detail)
	}
	return fmt.Sprintf("pathspec: invalid pathspec: %s", e.Detail)
}

// Is matches [ErrInvalidPathspec].
func (e *InvalidPathspecError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidPathspec
}

// Unwrap returns the underlying error, if any.
func (e *InvalidPathspecError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
