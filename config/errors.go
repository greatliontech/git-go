// Package config implements Git's INI configuration parser, layout-preserving
// byte editor, include and conditional-include expansion, multi-scope effective
// views, URL-scoped matching and rewriting, and typed scalar conversions. All
// operations run on in-memory bytes and explicit interfaces without reading
// ambient files or environment variables. For on-disk configuration files,
// lockfile editing, and isolated or Git-compatible loading profiles, use
// config/file; for typed translation into repository, remote, store, or LFS
// option structs, see config/settings, config/repo, config/remote,
// config/stores, and config/lfs.
//
// # Start Here
//
//   - [Key], [SectionKey], [Entry], [Scope], and [Origin]: parse and represent
//     canonical Git configuration keys ([ParseKey], [NewKey]) and provenance
//     metadata.
//   - [Source], [Parse], [NewValueSource], and [NewMemStore]: parse INI bytes
//     into an ordered configuration source or manage sources in memory
//     ([MemStore]).
//   - [View], [NewView], [ExpandView], and [ExpandProtectedView]: merge
//     ordered sources and expand include and includeIf directives using
//     [IncludeLoader] and [StandardConditions].
//   - [View.Get], [View.GetAll], [View.GetByPattern], and [ValueSelector]:
//     query effective single or multi-valued settings, plus [ParseBool],
//     [ParseSigned], [ParseUnsigned], and [ExpandPath] for typed decoding.
//   - [EditBytes], [EditValueSource], [EditOp], [LookupURL], and
//     [TranslateURLRewrites]: perform layout-preserving edits, evaluate
//     http.<url>.* specificity matching, and apply url.<base>.insteadOf
//     rewrites ([RewriteURL]).
package config

import "fmt"

// ErrorKind identifies the distinct failure classes of configuration
// operations.
type ErrorKind string

// Error sentinels for errors.Is classification.
const (
	ErrInvalidKey     ErrorKind = "config: invalid key"
	ErrInvalidPattern ErrorKind = "config: invalid pattern"
	ErrInvalidConfig  ErrorKind = "config: invalid configuration"
	ErrConflict       ErrorKind = "config: configuration conflict"
	ErrStorageFailure ErrorKind = "config: storage failure"
)

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return k.Error() }

// Error returns the error message for k.
func (k ErrorKind) Error() string {
	if k == "" {
		return "config: unspecified error"
	}
	return string(k)
}

// InvalidKeyError reports a caller-supplied key or section name that violates
// configuration key or section naming syntax.
type InvalidKeyError struct {
	Input     string
	IsSection bool
	Reason    string
}

// Kind returns [ErrInvalidKey], or "" when e is nil.
func (e *InvalidKeyError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidKey
}

// Error formats the invalid key or section error message.
func (e *InvalidKeyError) Error() string {
	if e == nil {
		return "<nil>"
	}
	kind := "key"
	if e.IsSection {
		kind = "section"
	}
	if e.Reason != "" {
		return fmt.Sprintf("config: invalid %s %q: %s", kind, e.Input, e.Reason)
	}
	return fmt.Sprintf("config: invalid %s %q", kind, e.Input)
}

// Is reports whether target matches [ErrInvalidKey].
func (e *InvalidKeyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidKey
}

// InvalidPatternError reports a key or value regular expression that fails to
// compile.
type InvalidPatternError struct {
	Pattern string
	Err     error
}

// Kind returns [ErrInvalidPattern], or "" when e is nil.
func (e *InvalidPatternError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidPattern
}

// Error formats the invalid pattern error message.
func (e *InvalidPatternError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Err != nil {
		return fmt.Sprintf("config: invalid pattern %q: %v", e.Pattern, e.Err)
	}
	return fmt.Sprintf("config: invalid pattern %q", e.Pattern)
}

// Is reports whether target matches [ErrInvalidPattern].
func (e *InvalidPatternError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidPattern
}

// Unwrap returns the underlying regular expression compilation error.
func (e *InvalidPatternError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// SyntaxError reports malformed configuration wire syntax with its failing
// source origin and physical line number.
type SyntaxError struct {
	Origin Origin
	Detail string
}

// Kind returns [ErrInvalidConfig], or "" when e is nil.
func (e *SyntaxError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidConfig
}

// Error formats the configuration syntax error message.
func (e *SyntaxError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Origin.HasLine() && e.Origin.Name != "" {
		return fmt.Sprintf("config: bad config line %d in %s %s: %s",
			e.Origin.Line, e.Origin.Kind, e.Origin.Name, e.Detail)
	}
	if e.Origin.HasLine() {
		return fmt.Sprintf("config: bad config line %d: %s", e.Origin.Line, e.Detail)
	}
	if e.Origin.Name != "" {
		return fmt.Sprintf("config: bad config in %s %s: %s", e.Origin.Kind, e.Origin.Name, e.Detail)
	}
	return fmt.Sprintf("config: bad config syntax: %s", e.Detail)
}

// Is reports whether target matches [ErrInvalidConfig].
func (e *SyntaxError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidConfig
}

// ConversionError reports a typed-value conversion failure carrying the key,
// requested type, original value, and origin.
type ConversionError struct {
	Key       Key
	Type      string
	Value     string
	Valueless bool
	Origin    Origin
	Detail    string
	Err       error
}

// Kind returns [ErrInvalidConfig], or "" when e is nil.
func (e *ConversionError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidConfig
}

// Error formats the typed-value conversion error message.
func (e *ConversionError) Error() string {
	if e == nil {
		return "<nil>"
	}
	valDesc := fmt.Sprintf("%q", e.Value)
	if e.Valueless {
		valDesc = "<valueless>"
	}
	if e.Origin.Name != "" && e.Origin.HasLine() {
		return fmt.Sprintf("config: invalid %s value %s for %q at %s:%d: %s",
			e.Type, valDesc, e.Key, e.Origin.Name, e.Origin.Line, e.Detail)
	}
	if e.Detail != "" {
		return fmt.Sprintf("config: invalid %s value %s for %q: %s", e.Type, valDesc, e.Key, e.Detail)
	}
	return fmt.Sprintf("config: invalid %s value %s for %q", e.Type, valDesc, e.Key)
}

// Is reports whether target matches [ErrInvalidConfig].
func (e *ConversionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidConfig
}

// Unwrap returns the underlying conversion error, if any.
func (e *ConversionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IncludeError reports an invalid include directive, excessive include depth,
// or hasconfig URL cycle.
type IncludeError struct {
	Origin Origin
	Target string
	Depth  int
	Detail string
	Err    error
}

// Kind returns [ErrInvalidConfig], or "" when e is nil.
func (e *IncludeError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidConfig
}

// Error formats the configuration include error message.
func (e *IncludeError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Origin.Name != "" && e.Origin.HasLine() {
		return fmt.Sprintf("config: invalid include %q at %s:%d: %s",
			e.Target, e.Origin.Name, e.Origin.Line, e.Detail)
	}
	return fmt.Sprintf("config: invalid include %q: %s", e.Target, e.Detail)
}

// Is reports whether target matches [ErrInvalidConfig].
func (e *IncludeError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidConfig
}

// Unwrap returns the underlying include error, if any.
func (e *IncludeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// InvalidEditError reports an invalid edit input such as a value containing a
// NUL byte or a comment containing a newline.
type InvalidEditError struct {
	Reason string
}

// Kind returns [ErrInvalidConfig], or "" when e is nil.
func (e *InvalidEditError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidConfig
}

// Error formats the invalid edit error message.
func (e *InvalidEditError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("config: invalid edit: %s", e.Reason)
}

// Is reports whether target matches [ErrInvalidConfig].
func (e *InvalidEditError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidConfig
}

// ConflictError reports a configuration edit cardinality conflict or a
// worktree-scope edit refusal when worktreeConfig is off and a linked worktree
// is registered.
type ConflictError struct {
	Origin     Origin
	Key        *Key
	Section    *SectionKey
	Matches    int
	WorktreeID string
	Reason     string
}

// Kind returns [ErrConflict], or "" when e is nil.
func (e *ConflictError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrConflict
}

// Error formats the configuration conflict error message.
func (e *ConflictError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Key != nil {
		return fmt.Sprintf("config: conflict on key %q in %q (matches=%d): %s",
			e.Key.String(), e.Origin.Name, e.Matches, e.Reason)
	}
	if e.Section != nil {
		return fmt.Sprintf("config: conflict on section %q in %q (matches=%d): %s",
			e.Section.String(), e.Origin.Name, e.Matches, e.Reason)
	}
	if e.WorktreeID != "" {
		return fmt.Sprintf("config: worktree edit conflict (linked worktree %q): %s",
			e.WorktreeID, e.Reason)
	}
	return fmt.Sprintf("config: conflict: %s", e.Reason)
}

// Is reports whether target matches [ErrConflict].
func (e *ConflictError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrConflict
}

// StorageFailureError reports an I/O or filesystem failure while reading or
// writing a configuration source or include target.
type StorageFailureError struct {
	Path   string
	Origin Origin
	Op     string
	Err    error
}

// Kind returns [ErrStorageFailure], or "" when e is nil.
func (e *StorageFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStorageFailure
}

// Error formats the configuration storage failure error message.
func (e *StorageFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Origin.Name != "" && e.Origin.HasLine() {
		return fmt.Sprintf("config: storage failure (%s %q from %s:%d): %v",
			e.Op, e.Path, e.Origin.Name, e.Origin.Line, e.Err)
	}
	if e.Err != nil {
		return fmt.Sprintf("config: storage failure (%s %q): %v", e.Op, e.Path, e.Err)
	}
	return fmt.Sprintf("config: storage failure (%s %q)", e.Op, e.Path)
}

// Is reports whether target matches [ErrStorageFailure].
func (e *StorageFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStorageFailure
}

// Unwrap returns the underlying storage error, if any.
func (e *StorageFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
