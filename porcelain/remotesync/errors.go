// Package remotesync implements high-level remote management (add, list, show,
// rename, remove, URL, branch, HEAD, and prune operations) together with
// single- and multi-remote fetch, fetch-and-integrate pull, and
// pre-push-hooked push workflows. Operations take an explicit [Target],
// configuration store, and transport options without reading ambient config
// or OS globals.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], [ForStores], and [ForConfig]: build a
//     [Target] for synchronization or remote-configuration management.
//   - [Fetch], [Update], and [DefaultFetchOptions]: fetch from one remote, a
//     remote group, or all configured remotes.
//   - [Pull] and [DefaultPullOptions]: fetch upstream changes and integrate
//     them via fast-forward, merge, or rebase.
//   - [Push] and [DefaultPushOptions]: push branches and tags with optional
//     [PrePushHook] admission and submodule checks.
//   - [Add], [List], [Show], [Rename], [Remove], [Prune], [GetURL], [SetURL],
//     [SetBranches], and [SetHead]: inspect and manage configured remotes.
package remotesync

import (
	"fmt"
	"strings"
)

// ErrorKind classifies errors produced by package remotesync compositions.
type ErrorKind string

const (
	// ErrInvalidOptions reports unknown operation modes, incompatible option
	// choices, or missing required operands before repository mutations.
	ErrInvalidOptions ErrorKind = "remotesync: invalid options"

	// ErrPreconditionFailed reports a failed operation-specific admission check
	// (such as unconfigured/duplicate remote names, URL regex match count
	// mismatches, dirty/unmerged pull state, or pre-push hook refusal) before
	// mutations of that phase.
	ErrPreconditionFailed ErrorKind = "remotesync: precondition failed"
)

// Error returns the canonical sentinel message of k.
func (k ErrorKind) Error() string {
	if k == "" {
		return "remotesync: error"
	}
	return string(k)
}

// String returns k as a string.
func (k ErrorKind) String() string {
	return string(k)
}

// InvalidOptionsError reports invalid or incompatible porcelain options.
type InvalidOptionsError struct {
	Operation string
	Option    string
	Value     string
	Reason    string
	Cause     error
}

// Kind returns [ErrInvalidOptions].
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats the invalid options diagnostic.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	b.WriteString(string(ErrInvalidOptions))
	if e.Operation != "" {
		b.WriteString(" in ")
		b.WriteString(e.Operation)
	}
	if e.Option != "" {
		b.WriteString(" (")
		b.WriteString(e.Option)
		if e.Value != "" {
			b.WriteByte('=')
			b.WriteString(e.Value)
		}
		b.WriteByte(')')
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	} else if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	return b.String()
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// PreconditionFailedError reports a failed admission check carrying the
// operation, check name, affected references or paths, and observed values.
type PreconditionFailedError struct {
	Operation string
	Check     string
	Subject   string
	Observed  string
	Reason    string
	Cause     error
}

// Kind returns [ErrPreconditionFailed].
func (e *PreconditionFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPreconditionFailed
}

// Error formats the precondition failure diagnostic.
func (e *PreconditionFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	b.WriteString(string(ErrPreconditionFailed))
	if e.Operation != "" {
		b.WriteString(" in ")
		b.WriteString(e.Operation)
	}
	if e.Check != "" {
		b.WriteString(" [")
		b.WriteString(e.Check)
		if e.Subject != "" {
			b.WriteByte(' ')
			b.WriteString(e.Subject)
		}
		b.WriteByte(']')
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	} else if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	return b.String()
}

// Unwrap returns the underlying cause, if any.
func (e *PreconditionFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target matches [ErrPreconditionFailed].
func (e *PreconditionFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPreconditionFailed
}

// RemoteFetchFailure pairs a remote name with its fetch error during a
// multi-remote [Fetch] or [Update].
type RemoteFetchFailure struct {
	Remote string
	Err    error
}

// MultiFetchError reports one or more remote failures encountered during a
// multi-remote [Fetch] or [Update] after continuing through all selected
// remotes.
type MultiFetchError struct {
	Failures []RemoteFetchFailure
}

// Error formats the multi-remote fetch failure summary.
func (e *MultiFetchError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if len(e.Failures) == 0 {
		return "remotesync: multi-remote fetch failed"
	}
	if len(e.Failures) == 1 {
		return fmt.Sprintf("remotesync: fetch %s: %v", e.Failures[0].Remote, e.Failures[0].Err)
	}
	return fmt.Sprintf("remotesync: %d remotes failed during fetch (first %s: %v)", len(e.Failures), e.Failures[0].Remote, e.Failures[0].Err)
}

// Unwrap returns the non-nil per-remote fetch errors.
func (e *MultiFetchError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if len(e.Failures) == 0 {
		return nil
	}
	errs := make([]error, 0, len(e.Failures))
	for _, f := range e.Failures {
		if f.Err != nil {
			errs = append(errs, f.Err)
		}
	}
	return errs
}
