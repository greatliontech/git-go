// Package revision implements commit-graph ancestry queries, merge-base
// calculation, streaming and collected commit walks, filtered object
// reachability walks, object peeling, and path-level last-modified attribution.
// Traversals honor bound replacement mappings, shallow boundaries, promisor
// cuts, and optional commit-graph or reachability-bitmap accelerators using
// explicit options without accessing ambient configuration or the filesystem.
// For parsing revision expressions such as HEAD~2 or A..B use syntax/revparse;
// for commit-graph, bitmap, blame, bisect, or describe engines see revision/*
// and porcelain/log.
//
// # Start Here
//
//   - [Walk], [WalkSeq], [Collect], and [WalkDefinition]: traverse commit
//     history with topological, date, path-simplified, or follow-rename
//     ordering configured via [WalkOptions].
//   - [IsAncestor], [AheadBehind], [MergeBases], [OctopusMergeBases], and
//     [Independent]: evaluate commit ancestry, divergence counts, and lowest
//     common ancestors.
//   - [WalkObjects], [WalkObjectsSeq], [CollectObjects], and [ObjectFilter]:
//     walk reachable commits, trees, blobs, and tags with Pack Protocol v2
//     partial-clone filters ([ParseFilterSpec], [FormatFilterSpec]).
//   - [PeelObject], [PeelToCommit], [PeelToTree], [StepParent],
//     [StepAncestor], and [LookupTreePath]: dereference tags, step commit
//     parents, and resolve paths within trees.
//   - [LastModified], [GraphAccelerator], and [ObjectReachabilityAccelerator]:
//     attribute path modifications to commits and attach commit-graph or bitmap
//     accelerators from revision/commitgraph and revision/bitmap.
package revision

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

const panicNilContext = "revision: nil context.Context is misuse"

func assertContext(ctx context.Context) {
	if ctx == nil {
		panic(panicNilContext)
	}
}

// ErrorKind classifies domain errors originating in the revision package.
type ErrorKind string

// Error returns the human-readable description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidWalkOptions matches [*InvalidWalkOptionsError].
	ErrInvalidWalkOptions ErrorKind = "revision: invalid walk options"
	// ErrInvalidObjectFilter matches [*InvalidObjectFilterError].
	ErrInvalidObjectFilter ErrorKind = "revision: invalid object filter"
	// ErrTreeTooDeep matches [*TreeTooDeepError].
	ErrTreeTooDeep ErrorKind = "revision: tree too deep"
	// ErrGraphCycle matches [*GraphCycleError].
	ErrGraphCycle ErrorKind = "revision: graph cycle"
	// ErrInvalidExpression matches [*InvalidExpressionError].
	ErrInvalidExpression ErrorKind = "revision: invalid revision expression"
	// ErrUnknownRevision matches [*UnknownRevisionError].
	ErrUnknownRevision ErrorKind = "revision: unknown revision"
	// ErrAmbiguousID matches [*AmbiguousIDError].
	ErrAmbiguousID ErrorKind = "revision: ambiguous object id"
	// ErrFormRefused matches [*FormRefusedError].
	ErrFormRefused ErrorKind = "revision: revision form refused"
	// ErrMissingDependency matches [*MissingDependencyError].
	ErrMissingDependency ErrorKind = "revision: missing revision dependency"
)

// PromisedCut records an absent promised commit encountered and cut from the
// visible commit graph, together with each traversal side on which it was met.
type PromisedCut struct {
	ID       object.ID
	Started  bool
	Excluded bool
}

// FormCategory is a bitmask classifying revision expression forms for caller
// permission allowlists.
type FormCategory uint32

const (
	// FormFullID admits unabbreviated hexadecimal object identifiers.
	FormFullID FormCategory = 1 << iota
	// FormShortID admits abbreviated hexadecimal object-ID prefixes.
	FormShortID
	// FormReferenceName admits branch, tag, and full reference name spellings.
	FormReferenceName
	// FormSpecialName admits pseudorefs and special names such as HEAD or "@".
	FormSpecialName
	// FormDescribeSpelling admits human-readable describe output spellings.
	FormDescribeSpelling
	// FormParentStep admits nth-parent ("^N") step suffixes.
	FormParentStep
	// FormAncestorStep admits first-parent linear ancestor ("~N") suffixes.
	FormAncestorStep
	// FormPeeling admits object-type peeling ("^{type}" and "^{}") suffixes.
	FormPeeling
	// FormReferenceHistory admits ordinal and date-based reflog ("@{N}", "@{date}") lookups.
	FormReferenceHistory
	// FormTracking admits upstream and push ("@{upstream}", "@{push}") tracking suffixes.
	FormTracking
	// FormMessageSearch admits commit-message search (":/text" and "^{/text}") forms.
	FormMessageSearch
	// FormIndexPath admits staged index-entry (":N:path" and ":path") lookups.
	FormIndexPath
	// FormTreePath admits tree-entry ("rev:path") path lookups.
	FormTreePath
	// FormRange admits two-dot ("A..B") and three-dot ("A...B") range expressions.
	FormRange
	// FormParentSet admits merge-parent exclusion ("rev^@" and "rev^!") forms.
	FormParentSet

	// FormAll admits all fifteen defined revision form categories.
	FormAll FormCategory = (1 << 15) - 1
)

// Has reports whether c contains every bit in mask (and mask is non-zero).
func (c FormCategory) Has(mask FormCategory) bool {
	return mask != 0 && c&mask == mask
}

// Valid reports whether c contains no undefined category bits.
func (c FormCategory) Valid() bool {
	return c&^FormAll == 0
}

// String returns the pipe-delimited list of active category names in c, "none"
// when c is zero, or "all" when c equals [FormAll].
func (c FormCategory) String() string {
	if c == 0 {
		return "none"
	}
	if c == FormAll {
		return "all"
	}
	names := make([]string, 0, 4)
	for _, entry := range []struct {
		bit  FormCategory
		name string
	}{
		{FormFullID, "full-id"},
		{FormShortID, "short-id"},
		{FormReferenceName, "reference-name"},
		{FormSpecialName, "special-name"},
		{FormDescribeSpelling, "describe-spelling"},
		{FormParentStep, "parent-step"},
		{FormAncestorStep, "ancestor-step"},
		{FormPeeling, "peeling"},
		{FormReferenceHistory, "reference-history"},
		{FormTracking, "tracking"},
		{FormMessageSearch, "message-search"},
		{FormIndexPath, "index-path"},
		{FormTreePath, "tree-path"},
		{FormRange, "range"},
		{FormParentSet, "parent-set"},
	} {
		if c&entry.bit != 0 {
			names = append(names, entry.name)
		}
	}
	if extra := c &^ FormAll; extra != 0 {
		names = append(names, fmt.Sprintf("0x%x", uint32(extra)))
	}
	return strings.Join(names, "|")
}

// InvalidWalkOptionsError reports an invalid or mutually incompatible commit
// walk option combination.
type InvalidWalkOptionsError struct {
	Option string
	Reason string
}

// Error returns the formatted error message.
func (e *InvalidWalkOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidWalkOptions)
	}
	if e.Option != "" {
		return fmt.Sprintf("revision: invalid walk option %s: %s", e.Option, e.Reason)
	}
	return fmt.Sprintf("revision: invalid walk options: %s", e.Reason)
}

// Is reports whether target matches [ErrInvalidWalkOptions].
func (e *InvalidWalkOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidWalkOptions
}

// GraphCycleError reports a directed cycle in the effective commit graph among
// commits read by an ancestry or commit-walk operation. Cycle holds the ordered
// commit IDs of the cycle including the repeated endpoint.
type GraphCycleError struct {
	Cycle []object.ID
}

// Error returns the formatted error message.
func (e *GraphCycleError) Error() string {
	if e == nil {
		return string(ErrGraphCycle)
	}
	if len(e.Cycle) == 0 {
		return string(ErrGraphCycle)
	}
	parts := make([]string, len(e.Cycle))
	for i, id := range e.Cycle {
		parts[i] = id.String()
	}
	return fmt.Sprintf("revision: graph cycle: %s", strings.Join(parts, " -> "))
}

// Is reports whether target matches [ErrGraphCycle].
func (e *GraphCycleError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrGraphCycle
}

// InvalidExpressionError reports a syntactically or semantically malformed
// revision expression.
type InvalidExpressionError struct {
	Expression string
	Operand    string
	Form       string
	Reason     string
}

// Error returns the formatted error message.
func (e *InvalidExpressionError) Error() string {
	if e == nil {
		return string(ErrInvalidExpression)
	}
	if e.Expression != "" && e.Reason != "" {
		return fmt.Sprintf("revision: invalid expression %q: %s", e.Expression, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("revision: invalid expression: %s", e.Reason)
	}
	if e.Expression != "" {
		return fmt.Sprintf("revision: invalid expression %q", e.Expression)
	}
	return string(ErrInvalidExpression)
}

// Is reports whether target matches [ErrInvalidExpression].
func (e *InvalidExpressionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidExpression
}

// UnknownRevisionError reports a revision operand, parent/ancestor step,
// selector, or tree/index path that matches no object.
type UnknownRevisionError struct {
	Expression string
	Operand    string
	Form       string
	Reason     string
}

// Error returns the formatted error message.
func (e *UnknownRevisionError) Error() string {
	if e == nil {
		return string(ErrUnknownRevision)
	}
	subject := e.Operand
	if subject == "" {
		subject = e.Expression
	}
	if subject != "" && e.Reason != "" {
		return fmt.Sprintf("revision: unknown revision %q: %s", subject, e.Reason)
	}
	if subject != "" {
		return fmt.Sprintf("revision: unknown revision %q", subject)
	}
	if e.Reason != "" {
		return fmt.Sprintf("revision: unknown revision: %s", e.Reason)
	}
	return string(ErrUnknownRevision)
}

// Is reports whether target matches [ErrUnknownRevision].
func (e *UnknownRevisionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnknownRevision
}

// AmbiguousCandidate identifies one competing object candidate for an ambiguous
// abbreviated hexadecimal prefix.
type AmbiguousCandidate struct {
	ID   object.ID
	Kind object.Kind
}

func ambiguousKindRank(k object.Kind) int {
	switch k {
	case object.KindTag:
		return 0
	case object.KindCommit:
		return 1
	case object.KindTree:
		return 2
	case object.KindBlob:
		return 3
	default:
		return 4
	}
}

// SortAmbiguousCandidates returns a deduplicated copy of candidates ordered by
// object kind (tag, commit, tree, blob) and then ascending full object ID.
func SortAmbiguousCandidates(candidates []AmbiguousCandidate) []AmbiguousCandidate {
	if len(candidates) == 0 {
		return nil
	}
	out := slices.Clone(candidates)
	slices.SortFunc(out, func(a, b AmbiguousCandidate) int {
		if c := cmp.Compare(ambiguousKindRank(a.Kind), ambiguousKindRank(b.Kind)); c != 0 {
			return c
		}
		return object.CompareID(a.ID, b.ID)
	})
	out = slices.CompactFunc(out, func(a, b AmbiguousCandidate) bool {
		return a.ID == b.ID && a.Kind == b.Kind
	})
	return out
}

// AmbiguousIDError reports an unresolved short-ID tie, carrying the prefix and
// all matching candidates ordered by kind (tag, commit, tree, blob) then ID.
type AmbiguousIDError struct {
	Expression string
	Operand    string
	Prefix     string
	Candidates []AmbiguousCandidate
}

// Error returns the formatted error message.
func (e *AmbiguousIDError) Error() string {
	if e == nil {
		return string(ErrAmbiguousID)
	}
	return fmt.Sprintf("revision: short object id %q is ambiguous (%d candidates)", e.Prefix, len(e.Candidates))
}

// Is reports whether target matches [ErrAmbiguousID].
func (e *AmbiguousIDError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrAmbiguousID
}

// FormRefusedError reports an expression or lookup step disallowed by the
// caller's allowed [FormCategory] mask.
type FormRefusedError struct {
	Expression string
	Operand    string
	Form       string
	Categories FormCategory
}

// Error returns the formatted error message.
func (e *FormRefusedError) Error() string {
	if e == nil {
		return string(ErrFormRefused)
	}
	if e.Form != "" {
		return fmt.Sprintf("revision: form %q (%s) refused", e.Form, e.Categories)
	}
	return fmt.Sprintf("revision: form (%s) refused", e.Categories)
}

// Is reports whether target matches [ErrFormRefused].
func (e *FormRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrFormRefused
}

// MissingDependencyError reports an admitted revision form whose required
// capability or dependency was not supplied by the caller.
type MissingDependencyError struct {
	Expression string
	Operand    string
	Form       string
	Dependency string
}

// Error returns the formatted error message.
func (e *MissingDependencyError) Error() string {
	if e == nil {
		return string(ErrMissingDependency)
	}
	if e.Form != "" && e.Dependency != "" {
		return fmt.Sprintf("revision: form %q requires missing dependency %s", e.Form, e.Dependency)
	}
	if e.Dependency != "" {
		return fmt.Sprintf("revision: missing dependency %s", e.Dependency)
	}
	return string(ErrMissingDependency)
}

// Is reports whether target matches [ErrMissingDependency].
func (e *MissingDependencyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMissingDependency
}

// InvalidObjectFilterError reports an unknown object filter, invalid numeric
// limit or depth, unknown object kind, malformed combined-filter encoding, or
// sparse filter operand resolving to a non-blob or invalid sparse specification.
type InvalidObjectFilterError struct {
	Spec   string
	Reason string
	Cause  error
}

// Error returns the formatted error message.
func (e *InvalidObjectFilterError) Error() string {
	if e == nil {
		return string(ErrInvalidObjectFilter)
	}
	if e.Spec != "" && e.Reason != "" {
		return fmt.Sprintf("revision: invalid object filter %q: %s", e.Spec, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("revision: invalid object filter: %s", e.Reason)
	}
	if e.Spec != "" {
		return fmt.Sprintf("revision: invalid object filter %q", e.Spec)
	}
	return string(ErrInvalidObjectFilter)
}

// Is reports whether target matches [ErrInvalidObjectFilter].
func (e *InvalidObjectFilterError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidObjectFilter
}

// Unwrap returns e.Cause.
func (e *InvalidObjectFilterError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// TreeTooDeepError reports that object traversal encountered a tree whose depth
// exceeds the configured non-negative tree depth limit.
type TreeTooDeepError struct {
	ID    object.ID
	Depth int
	Limit int
}

// Error returns the formatted error message.
func (e *TreeTooDeepError) Error() string {
	if e == nil {
		return string(ErrTreeTooDeep)
	}
	return fmt.Sprintf("revision: tree %s at depth %d exceeds limit %d", e.ID, e.Depth, e.Limit)
}

// Is reports whether target matches [ErrTreeTooDeep].
func (e *TreeTooDeepError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrTreeTooDeep
}
