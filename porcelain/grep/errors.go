// Package grep searches repository trees, index snapshots, and confined
// workspaces using fixed-string, Go RE2, or externally supplied regular
// expression engines, with boolean pattern expressions, context lines,
// function-header attribution, and optional submodule recursion. All inputs,
// ignore rules, and matcher settings are passed explicitly through [Options]
// and [Source] without reading ambient configuration or OS globals.
//
// # Start Here
//
//   - [Search] and [DefaultOptions]: run a full search over a [Source]
//     configured for [SourceTree], [SourceIndex], [SourceWorktree], or
//     [SourceNoIndex].
//   - [OpenStream] and [Quiet]: stream per-file results incrementally or
//     stop on the first match without materializing full match records.
//   - [SearchCompatible] and [DefaultCompatibleOptions]: run with Git-exact
//     line-coordinate and read-error continuation semantics.
//   - [PatternsExpr], [SplitPatternLines], and [BuildClauseExpr]: build
//     [Expr] queries from pattern lists or boolean [And]/[Or]/[Not] clauses.
package grep

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
)

// ErrorKind classifies grep operation errors for [errors.Is] matching.
type ErrorKind string

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return string(k) }

// Error implements the error interface.
func (k ErrorKind) Error() string { return string(k) }

// Sentinel error kinds for [errors.Is] classification.
const (
	ErrInvalidOptions ErrorKind = "grep: invalid options"
	ErrInvalidPattern ErrorKind = "grep: invalid pattern"
	ErrEngineFailed   ErrorKind = "grep: engine failed"
	ErrSizeExceeded   ErrorKind = "grep: size exceeded"
)

// SourceKind identifies which input container produced a searched subject.
type SourceKind uint8

const (
	// SourceTree searches one or more [object.Tree] operands.
	SourceTree SourceKind = iota + 1
	// SourceIndex searches cached stage-0 entries read from an [index.Reader].
	SourceIndex
	// SourceWorktree searches tracked (and optionally untracked) files in a
	// [worktree.Workspace] paired with an [index.Reader].
	SourceWorktree
	// SourceNoIndex searches regular files in a [worktree.Workspace] without a
	// tracking index.
	SourceNoIndex
)

// String returns the canonical name of k.
func (k SourceKind) String() string {
	switch k {
	case SourceTree:
		return "tree"
	case SourceIndex:
		return "index"
	case SourceWorktree:
		return "worktree"
	case SourceNoIndex:
		return "no-index"
	default:
		return fmt.Sprintf("source-kind(%d)", uint8(k))
	}
}

// Valid reports whether k is a defined non-zero [SourceKind].
func (k SourceKind) Valid() bool {
	return k >= SourceTree && k <= SourceNoIndex
}

// SourceIdentity identifies the origin of a searched file or failure.
type SourceIdentity struct {
	Kind          SourceKind
	OperandName   string
	TreeID        object.ID
	ObjectID      object.ID
	SubmodulePath string
}

// InvalidOptionsError reports invalid or contradictory grep options.
type InvalidOptionsError struct {
	Option string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidOptions] when e is non-nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats the invalid-options diagnostic.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	if e.Option != "" && e.Reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrInvalidOptions, e.Option, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s: %s", ErrInvalidOptions, e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", ErrInvalidOptions, e.Cause)
	}
	return string(ErrInvalidOptions)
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

// InvalidPatternError reports invalid boolean expression structure or an
// invalid pattern rejected by the selected engine.
type InvalidPatternError struct {
	Engine    string
	Dialect   regex.Dialect
	Pattern   string
	Origin    string
	Offset    int
	HasOffset bool
	Detail    string
	Cause     error
}

// Kind returns [ErrInvalidPattern] when e is non-nil.
func (e *InvalidPatternError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidPattern
}

// Error formats the invalid-pattern diagnostic.
func (e *InvalidPatternError) Error() string {
	if e == nil {
		return string(ErrInvalidPattern)
	}
	msg := string(ErrInvalidPattern)
	if e.Dialect != "" {
		msg += fmt.Sprintf(" (%s)", e.Dialect)
	}
	if e.Origin != "" {
		msg += fmt.Sprintf(" from %s", e.Origin)
	}
	if e.HasOffset {
		msg += fmt.Sprintf(" at byte %d", e.Offset)
	}
	if e.Pattern != "" {
		msg += fmt.Sprintf(" in %q", e.Pattern)
	}
	switch {
	case e.Detail != "":
		msg += ": " + e.Detail
	case e.Cause != nil:
		msg += ": " + e.Cause.Error()
	}
	return msg
}

// Is matches [ErrInvalidPattern] and [regex.ErrInvalidPattern].
func (e *InvalidPatternError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidPattern || target == regex.ErrInvalidPattern
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidPatternError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// EngineFailedError refines [regex.ErrEngineFailed] with grep source path and
// 1-based line context when matching source content, or pattern origin when
// compiling.
type EngineFailedError struct {
	Engine  string
	Dialect regex.Dialect
	Origin  string
	Path    string
	Line    int
	Detail  string
	Cause   error
}

// Kind returns [ErrEngineFailed] when e is non-nil.
func (e *EngineFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEngineFailed
}

// Error formats the engine-failure diagnostic.
func (e *EngineFailedError) Error() string {
	if e == nil {
		return string(ErrEngineFailed)
	}
	msg := string(ErrEngineFailed)
	if e.Engine != "" || e.Dialect != "" {
		msg += fmt.Sprintf(" (%s/%s)", e.Engine, e.Dialect)
	}
	if e.Path != "" {
		if e.Line > 0 {
			msg += fmt.Sprintf(" at %s:%d", e.Path, e.Line)
		} else {
			msg += fmt.Sprintf(" at %s", e.Path)
		}
	} else if e.Origin != "" {
		msg += fmt.Sprintf(" from %s", e.Origin)
	}
	switch {
	case e.Detail != "":
		msg += ": " + e.Detail
	case e.Cause != nil:
		msg += ": " + e.Cause.Error()
	}
	return msg
}

// Is matches [ErrEngineFailed] and [regex.ErrEngineFailed].
func (e *EngineFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrEngineFailed || target == regex.ErrEngineFailed
}

// Unwrap returns the underlying cause, if any.
func (e *EngineFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PatternTooCostlyError refines [regex.ErrPatternTooCostly] with grep path and
// 1-based line context when matching source content.
type PatternTooCostlyError struct {
	Engine      string
	Dialect     regex.Dialect
	Phase       string
	Limit       string
	Bound       int64
	Observed    int64
	HasObserved bool
	Origin      string
	Path        string
	Line        int
	Cause       error
}

// Error formats the pattern-too-costly diagnostic.
func (e *PatternTooCostlyError) Error() string {
	if e == nil {
		return string(regex.ErrPatternTooCostly)
	}
	msg := string(regex.ErrPatternTooCostly)
	if e.Path != "" && e.Line > 0 {
		msg += fmt.Sprintf(" at %s:%d", e.Path, e.Line)
	} else if e.Origin != "" {
		msg += fmt.Sprintf(" from %s", e.Origin)
	}
	if e.Limit != "" {
		msg += fmt.Sprintf(": %s exceeded bound %d", e.Limit, e.Bound)
	} else if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg
}

// Is matches [regex.ErrPatternTooCostly].
func (e *PatternTooCostlyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == regex.ErrPatternTooCostly
}

// Unwrap returns the underlying cause, if any.
func (e *PatternTooCostlyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// SizeExceededError reports that a selected file's raw or text-converted byte
// count exceeded [Options.MaxFileBytes].
type SizeExceededError struct {
	Source   SourceIdentity
	Path     string
	Bound    int64
	Observed int64
	Textconv bool
	Prefix   []FileResult
}

// Kind returns [ErrSizeExceeded] when e is non-nil.
func (e *SizeExceededError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrSizeExceeded
}

// Error formats the file-size-exceeded diagnostic.
func (e *SizeExceededError) Error() string {
	if e == nil {
		return string(ErrSizeExceeded)
	}
	kind := "raw"
	if e.Textconv {
		kind = "textconv"
	}
	return fmt.Sprintf("%s: %s (%s size %d exceeds bound %d)", ErrSizeExceeded, e.Path, kind, e.Observed, e.Bound)
}

// Is matches [ErrSizeExceeded].
func (e *SizeExceededError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrSizeExceeded
}

// ReadError reports a dependency read or conversion failure during grep while
// retaining already-yielded file results in Prefix.
type ReadError struct {
	Source SourceIdentity
	Path   string
	Prefix []FileResult
	Cause  error
}

// Error formats the read-failure diagnostic.
func (e *ReadError) Error() string {
	if e == nil {
		return "grep: read failed"
	}
	if e.Path != "" && e.Cause != nil {
		return fmt.Sprintf("grep: read failed (%s %q): %v", e.Source.Kind, e.Path, e.Cause)
	}
	if e.Cause != nil {
		return fmt.Sprintf("grep: read failed (%s): %v", e.Source.Kind, e.Cause)
	}
	return "grep: read failed"
}

// Unwrap returns the underlying dependency error.
func (e *ReadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CanceledError reports cancellation of a grep search while retaining any
// already-yielded file results as a partial prefix without certifying
// exhaustion.
type CanceledError struct {
	Prefix []FileResult
	Cause  error
}

// Error formats the cancellation diagnostic.
func (e *CanceledError) Error() string {
	if e == nil {
		return "grep: canceled"
	}
	if e.Cause != nil {
		return fmt.Sprintf("grep: canceled (%d file results yielded): %v", len(e.Prefix), e.Cause)
	}
	return fmt.Sprintf("grep: canceled (%d file results yielded)", len(e.Prefix))
}

// Unwrap returns the underlying context cancellation error.
func (e *CanceledError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
