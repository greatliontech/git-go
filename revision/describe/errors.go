// Package describe computes nearest-ancestor human-readable commit and blob
// identifiers from reference inventories, tag objects, commit-graph history,
// unique object-ID abbreviations, and optional read-only worktree status probes.
//
// Candidate selection scans a caller-supplied [reference.Scanner] view without
// touching ambient configuration or host state, supporting annotated-tag-only,
// all-tag, and all-reference scopes, case-sensitive non-pathname wildmatch
// include/exclude filters, tag-chain peeling, and deterministic same-commit
// priority and tagger-timestamp tie-breaking. Commit search discovers
// candidates in descending committer-timestamp priority order with unbounded
// candidate-ancestry bitset propagation and consistent parent-selection exact
// distance completion across all discovered candidates, returning both the
// canonical identifier string and structured search diagnostics.
package describe

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
)

const panicNilContext = "describe: nil context.Context is misuse"

func assertContext(ctx context.Context) {
	if ctx == nil {
		panic(panicNilContext)
	}
}

// ErrorKind classifies domain errors originating in the describe package.
type ErrorKind string

// Error returns the human-readable description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions matches [*InvalidOptionsError].
	ErrInvalidOptions ErrorKind = "describe: invalid options"
	// ErrCannotDescribe matches [*CannotDescribeError].
	ErrCannotDescribe ErrorKind = "describe: cannot describe"
)

// InvalidOptionsError reports an invalid option value, mutually incompatible
// option combination, or nil/uninitialized input argument supplied to a
// describe operation.
type InvalidOptionsError struct {
	Option string
	Value  string
	Reason string
	Cause  error
}

// Error returns the formatted error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	switch {
	case e.Option != "" && e.Reason != "":
		return fmt.Sprintf("describe: invalid option %s: %s", e.Option, e.Reason)
	case e.Option != "" && e.Cause != nil:
		return fmt.Sprintf("describe: invalid option %s: %v", e.Option, e.Cause)
	case e.Reason != "":
		return fmt.Sprintf("describe: invalid options: %s", e.Reason)
	case e.Cause != nil:
		return fmt.Sprintf("describe: invalid options: %v", e.Cause)
	case e.Option != "":
		return fmt.Sprintf("describe: invalid option %s", e.Option)
	default:
		return string(ErrInvalidOptions)
	}
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns e.Cause.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CannotDescribeReason classifies why a commit or blob could not be described
// when fallback is disabled or inapplicable.
type CannotDescribeReason string

const (
	// ReasonNoExactMatch reports that MaxCandidates == 0 (exact-match mode)
	// found no eligible candidate on the queried commit itself.
	ReasonNoExactMatch CannotDescribeReason = "no-exact-match"
	// ReasonNoAnnotatedTags reports that ScopeAnnotatedTags found no reachable
	// annotated tag, although at least one reachable unannotated tag was seen.
	ReasonNoAnnotatedTags CannotDescribeReason = "no-annotated-tags"
	// ReasonNoNames reports that no eligible candidate could describe the
	// queried commit.
	ReasonNoNames CannotDescribeReason = "no-names"
	// ReasonBlobNotReachable reports that the queried blob was not encountered
	// in any tree reachable from the starting commit.
	ReasonBlobNotReachable CannotDescribeReason = "blob-not-reachable"
	// ReasonUnbornHEAD reports that HEAD is absent or points to an unborn
	// branch during HEAD-anchored blob discovery.
	ReasonUnbornHEAD CannotDescribeReason = "unborn-head"
)

// Valid reports whether r is a recognized [CannotDescribeReason].
func (r CannotDescribeReason) Valid() bool {
	switch r {
	case ReasonNoExactMatch,
		ReasonNoAnnotatedTags,
		ReasonNoNames,
		ReasonBlobNotReachable,
		ReasonUnbornHEAD:
		return true
	default:
		return false
	}
}

// String returns the reason identifier string.
func (r CannotDescribeReason) String() string {
	if r == "" {
		return "unknown"
	}
	return string(r)
}

// CannotDescribeError reports that no eligible reference or blob introduction
// could describe Subject.
type CannotDescribeError struct {
	Subject         object.ID
	Reason          CannotDescribeReason
	UnannotatedSeen int
}

// Error returns the formatted error message.
func (e *CannotDescribeError) Error() string {
	if e == nil {
		return string(ErrCannotDescribe)
	}
	subj := e.Subject.String()
	switch e.Reason {
	case ReasonNoExactMatch:
		return fmt.Sprintf("describe: no candidate exactly matches %q", subj)
	case ReasonNoAnnotatedTags:
		return fmt.Sprintf("describe: no annotated tags can describe %q (%d unannotated seen)", subj, e.UnannotatedSeen)
	case ReasonNoNames:
		return fmt.Sprintf("describe: no names can describe %q", subj)
	case ReasonBlobNotReachable:
		return fmt.Sprintf("describe: blob %q is not reachable from starting commit", subj)
	case ReasonUnbornHEAD:
		return fmt.Sprintf("describe: cannot search for blob %q on an unborn HEAD", subj)
	default:
		if subj != "" {
			return fmt.Sprintf("describe: cannot describe %q (%s)", subj, e.Reason)
		}
		return string(ErrCannotDescribe)
	}
}

// Is reports whether target matches [ErrCannotDescribe].
func (e *CannotDescribeError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCannotDescribe
}
