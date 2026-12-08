// Package clone implements both on-disk repository cloning and store-agnostic
// repository population. It supports atomic and Git-compatible failure
// profiles, local object adoption, alternates and dissociation, bundle-URI
// bootstrap, sparse checkout, and recursive submodule initialization. All
// sources, transport settings, and configuration hooks are supplied explicitly
// through options rather than read from ambient config or OS globals.
//
// # Start Here
//
//   - [Clone] and [DefaultOptions]: create and populate a new on-disk
//     repository directory from a URL or local path.
//   - [Populate] and [DefaultPopulateOptions]: populate an existing
//     store-backed repository or worktree without assuming an on-disk layout.
//   - [FromURL], [FromDir], [FromPeer], [FromRepository], [FromWorktree], and
//     [FromStores]: construct a [Source] for [Populate].
//   - [ForRepository] and [ForWorktree]: construct a [PopulateTarget] for
//     [Populate].
package clone

import (
	"strings"

	"github.com/greatliontech/git-go/repository"
)

// ErrorKind classifies errors produced by package clone compositions.
type ErrorKind string

const (
	// ErrInvalidOptions reports unknown modes, incompatible option combinations,
	// or missing required operands before repository creation or mutation.
	ErrInvalidOptions ErrorKind = "clone: invalid options"

	// ErrPreconditionFailed reports a failed clone admission check (such as a
	// shallow source under `RejectShallow`, an unusable required reference
	// repository, or an unmatched requested branch/tag).
	ErrPreconditionFailed ErrorKind = "clone: precondition failed"
)

// Error returns the canonical sentinel message of k.
func (k ErrorKind) Error() string {
	if k == "" {
		return "clone: error"
	}
	return string(k)
}

// String returns k as a string.
func (k ErrorKind) String() string {
	return string(k)
}

// InvalidOptionsError reports invalid or incompatible porcelain clone options.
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

// Error formats the invalid clone options error message.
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

// Unwrap returns the underlying cause of e, if any.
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

// PreconditionFailedError reports a failed clone admission check before
// mutation.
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

// Error formats the clone precondition error message.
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

// Unwrap returns the underlying cause of e, if any.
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

// CompatibleCheckoutError reports a checkout or recursive-submodule failure
// under [ProfileExactGit] after the populated repository has already been
// published and retained openable on storage.
type CompatibleCheckoutError struct {
	Repository *repository.Repository
	Phase      string
	Result     Result
	Cause      error
}

// Error formats the post-publication checkout failure message.
func (e *CompatibleCheckoutError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return "clone (" + e.Phase + " failed after repository publication): " + e.Cause.Error()
	}
	return "clone (" + e.Phase + " failed after repository publication)"
}

// Unwrap returns the underlying checkout or submodule error.
func (e *CompatibleCheckoutError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
