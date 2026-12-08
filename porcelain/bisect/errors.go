// Package bisect implements Git's stateful binary-search bisection workflows,
// including session start, commit classification with default or custom terms,
// range skipping, automated predicate runs, log inspection, shell-free replay,
// and reset. Operations run against an explicit [Target] and typed options
// without reading ambient configuration or spawning host subprocesses.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], and [ForStores]: build a [Target] from
//     a worktree, repository, or narrow object and reference readers.
//   - [Start], [Good], [Bad], [Skip], [Classify], and [Next]: initialize a
//     bisection session, record commit verdicts, and advance to the next
//     candidate commit.
//   - [Run]: drive an active bisection automatically using a pure Go test
//     predicate.
//   - [Log], [Replay], and [Terms]: inspect session history, replay a saved
//     bisect log, and query active verdict terms.
//   - [Reset]: end a bisection session and restore the original branch or
//     commit.
package bisect

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
	revbisect "github.com/greatliontech/git-go/revision/bisect"
)

// ErrorKind classifies porcelain-level bisection errors.
type ErrorKind string

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return string(k) }

// Error returns the canonical sentinel message of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions reports invalid porcelain bisection options, term
	// vocabularies, reset-when-found combinations, or unsupported replay commands.
	ErrInvalidOptions ErrorKind = "bisect: invalid porcelain options"

	// ErrPrecondition reports a violated bisection session precondition such as
	// absent active bisection state, unborn HEAD, or missing endpoints on an
	// unauthorized explicit next.
	ErrPrecondition ErrorKind = "bisect: precondition failed"
)

// InvalidOptionsError describes an invalid porcelain bisection option, term, or
// replay command.
type InvalidOptionsError struct {
	Operation string
	Option    string
	Value     string
	Reason    string
	Cause     error
}

// Kind returns [ErrInvalidOptions], or "" when e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Error formats the invalid bisection options error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	if e.Operation != "" && e.Option != "" && e.Reason != "" {
		return fmt.Sprintf("bisect %s: invalid %s %q: %s", e.Operation, e.Option, e.Value, e.Reason)
	}
	if e.Option != "" && e.Reason != "" {
		return fmt.Sprintf("bisect: invalid %s: %s", e.Option, e.Reason)
	}
	if e.Reason != "" {
		return "bisect: " + e.Reason
	}
	if e.Cause != nil {
		return fmt.Sprintf("bisect: invalid options: %v", e.Cause)
	}
	return ErrInvalidOptions.Error()
}

// Is reports whether target matches [ErrInvalidOptions] or [revbisect.ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions || target == revbisect.ErrInvalidOptions
}

// Unwrap returns the underlying cause of e, if any.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PreconditionError describes a violated bisection precondition such as absent
// active bisection state or missing endpoints.
type PreconditionError struct {
	Operation string
	Rule      string
	Reason    string
	Cause     error
}

// Kind returns [ErrPrecondition], or "" when e is nil.
func (e *PreconditionError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrPrecondition
}

// Error formats the bisection precondition error message.
func (e *PreconditionError) Error() string {
	if e == nil {
		return ErrPrecondition.Error()
	}
	if e.Operation != "" && e.Reason != "" {
		return fmt.Sprintf("bisect %s: %s", e.Operation, e.Reason)
	}
	if e.Reason != "" {
		return "bisect: " + e.Reason
	}
	return ErrPrecondition.Error()
}

// Is reports whether target matches [ErrPrecondition].
func (e *PreconditionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrPrecondition
}

// Unwrap returns the underlying cause of e, if any.
func (e *PreconditionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// AppliedClassification records one committed classification reference and log
// update.
type AppliedClassification struct {
	Verdict  revbisect.Verdict
	Term     string
	RefName  string
	CommitID object.ID
	Operand  string
	Subject  string
}

// CanceledError wraps context cancellation while retaining completed
// classifications, automated test steps, and the current recorded testing
// position.
type CanceledError struct {
	Operation              string
	AppliedClassifications []AppliedClassification
	Steps                  []RunStep
	CurrentStopID          object.ID
	Choice                 revbisect.Choice
	Cause                  error
}

// Error formats the canceled bisection error message.
func (e *CanceledError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Operation != "" && e.Cause != nil {
		return fmt.Sprintf("bisect %s canceled: %v", e.Operation, e.Cause)
	}
	if e.Cause != nil {
		return fmt.Sprintf("bisect canceled: %v", e.Cause)
	}
	return "bisect canceled"
}

// Unwrap returns the underlying cancellation error.
func (e *CanceledError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
