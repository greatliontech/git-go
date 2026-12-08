// Package merge implements in-memory three-way tree and commit merging,
// recursive virtual-base folding, pluggable merge strategies, index-free commit
// and tag creation, and commit replay sequences (cherry-pick, revert, and
// rebase). Merges operate purely in memory over object readers without
// requiring a staging index or working tree, returning cleanly resolved trees
// alongside structured [Conflict] descriptors unless conflict materialization
// is enabled; callers persist generated objects explicitly. For three-way text
// merging see merge/text, and for working-tree and index-backed merges or
// rebases use package worktree.
//
// # Start Here
//
//   - [Trees] and [Commits]: run three-way tree or recursive two-commit merges
//     with [TreeOptions] and [CommitMergeOptions], inspecting resolved trees
//     and [Conflict] values in [TreeResult] and [CommitMergeResult].
//   - [Octopus] and [RunStrategies]: run multi-parent merges or ordered
//     strategy lists using [OrtStrategy], [ResolveStrategy], [OursStrategy],
//     [OctopusStrategy], [SubtreeStrategy], or a custom [Strategy].
//   - [PathResolver] and [SubmoduleResolver]: customize conflict resolution or
//     submodule merge behavior per path.
//   - [PrepareCommit], [CreateCommit], [PrepareTag], and [CreateTag]: validate
//     messages, run commit hooks, persist objects, and publish commits or
//     annotated tags without a worktree.
//   - [CherryPick], [Revert], and [RebaseStep]: apply individual commit replay
//     steps in memory.
//   - [PlanSequence], [RunSequence], [ContinueSequence], [SkipSequence], and
//     [ParseTodo]: plan and execute multi-step rebase, cherry-pick, and revert
//     sequences.
package merge

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// ErrorKind classifies failure causes in the merge package.
type ErrorKind string

const (
	// ErrInvalidMergeOptions indicates an invalid merge option, out-of-range
	// threshold or limit, unsupported strategy-specific option, or inconsistent
	// tree/commit merge request field.
	ErrInvalidMergeOptions ErrorKind = "merge: invalid merge options"
	// ErrInvalidMergeTree indicates that a rebuilt result tree level failed
	// tree-builder entry admission (duplicate names, inadmissible entry name or
	// mode, absent target ID, or file/directory clash).
	ErrInvalidMergeTree ErrorKind = "merge: invalid merge tree"
	// ErrInvalidSeamAnswer indicates that a path resolver, custom strategy, or
	// pluggable merge seam returned an out-of-domain or invariant-violating answer.
	ErrInvalidSeamAnswer ErrorKind = "merge: invalid seam answer"
	// ErrMergeStrategyFailed indicates that a strategy failed during execution
	// or that every strategy in an ordered strategy list declined the merge.
	ErrMergeStrategyFailed ErrorKind = "merge: merge strategy failed"
	// ErrInvalidCommitOptions indicates an invalid commit or tag option,
	// cleanup mode, comment prefix, missing required expectation, or
	// inconsistent amend context.
	ErrInvalidCommitOptions ErrorKind = "merge: invalid commit options"
	// ErrNoIdentity indicates that a required author, committer, tagger, or
	// reflog history identity was omitted and could not be resolved.
	ErrNoIdentity ErrorKind = "merge: no identity"
	// ErrEmptyCommitRefused indicates that an ordinary non-merge commit had
	// the same tree as its sole parent (or an empty root tree) while empty
	// commits were disallowed.
	ErrEmptyCommitRefused ErrorKind = "merge: empty commit refused"
	// ErrEmptyMessageRefused indicates that a commit or annotated-tag message
	// was empty after cleanup (or had an empty amend! body) while empty
	// messages were disallowed.
	ErrEmptyMessageRefused ErrorKind = "merge: empty message refused"
	// ErrHookRefused indicates that a pre-publication commit hook reported
	// refusal.
	ErrHookRefused ErrorKind = "merge: hook refused"
	// ErrMessageFuncFailed indicates that a caller-supplied message cleanup
	// function returned a non-cancellation error.
	ErrMessageFuncFailed ErrorKind = "merge: message function failed"
	// ErrProgramRefused indicates that execution of an external hook or
	// strategy program was denied by the program permission policy.
	ErrProgramRefused ErrorKind = "merge: program refused"
	// ErrStorageFailure indicates that adapter scratch-context access or
	// cleanup failed.
	ErrStorageFailure ErrorKind = "merge: storage failure"
	// ErrInvalidSequence indicates invalid sequence instruction syntax or
	// arguments, an inadmissible sequence option combination, an unavailable
	// required callback, a missing commit under error policy, an invalid label
	// or label use, a fixup/squash without a preceding commit, an invalid
	// mainline, duplicate final-reference targets, or an invalid continuation
	// answer.
	ErrInvalidSequence ErrorKind = "merge: invalid sequence"
	// ErrSequenceFuncFailed indicates that a sequence exec function reported
	// failure.
	ErrSequenceFuncFailed ErrorKind = "merge: sequence function failed"
	// ErrEmptyContinuationRefused indicates continuation of a conflicted or
	// empty stopped application proposing no new commit and no explicit skip.
	ErrEmptyContinuationRefused ErrorKind = "merge: empty continuation refused"
)

// Error returns the sentinel diagnostic string of k.
func (k ErrorKind) Error() string { return string(k) }

// Valid reports whether k is a defined [ErrorKind].
func (k ErrorKind) Valid() bool {
	switch k {
	case ErrInvalidMergeOptions,
		ErrInvalidMergeTree,
		ErrInvalidSeamAnswer,
		ErrMergeStrategyFailed,
		ErrInvalidCommitOptions,
		ErrNoIdentity,
		ErrEmptyCommitRefused,
		ErrEmptyMessageRefused,
		ErrHookRefused,
		ErrMessageFuncFailed,
		ErrProgramRefused,
		ErrStorageFailure,
		ErrInvalidSequence,
		ErrSequenceFuncFailed,
		ErrEmptyContinuationRefused:
		return true
	default:
		return false
	}
}

// String returns the canonical name of k.
func (k ErrorKind) String() string { return string(k) }

// IsProgramRefusal reports whether k classifies a refused external program execution.
func (k ErrorKind) IsProgramRefusal() bool { return k == ErrProgramRefused }

// InvalidMergeOptionsError reports an invalid tree-merge, commit-merge, or
// strategy option.
type InvalidMergeOptionsError struct {
	Path   string
	Option string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidMergeOptions].
func (e *InvalidMergeOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidMergeOptions
}

// Error formats the invalid merge options diagnostic.
func (e *InvalidMergeOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	loc := e.Option
	if e.Path != "" {
		loc = fmt.Sprintf("%s (path %q)", e.Option, e.Path)
	}
	if e.Value != "" {
		if e.Cause != nil {
			return fmt.Sprintf("merge: invalid merge option %s=%q: %s: %v", loc, e.Value, e.Reason, e.Cause)
		}
		return fmt.Sprintf("merge: invalid merge option %s=%q: %s", loc, e.Value, e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge: invalid merge option %s: %s: %v", loc, e.Reason, e.Cause)
	}
	return fmt.Sprintf("merge: invalid merge option %s: %s", loc, e.Reason)
}

// Unwrap returns Cause if non-nil, or [ErrInvalidMergeOptions].
func (e *InvalidMergeOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidMergeOptions
}

// Is reports whether target matches [ErrInvalidMergeOptions].
func (e *InvalidMergeOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidMergeOptions
}

// InvalidMergeTreeError reports a tree-builder entry refusal on a rebuilt
// result directory level.
type InvalidMergeTreeError struct {
	Path   string
	Check  string
	Field  string
	Detail string
	Cause  error
}

// Kind returns [ErrInvalidMergeTree].
func (e *InvalidMergeTreeError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidMergeTree
}

// Error formats the invalid merge tree diagnostic.
func (e *InvalidMergeTreeError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge: invalid merge tree at %q (%s): %v", e.Path, e.Check, e.Cause)
	}
	return fmt.Sprintf("merge: invalid merge tree at %q (%s): %s", e.Path, e.Check, e.Detail)
}

// Unwrap returns Cause if non-nil, or [ErrInvalidMergeTree].
func (e *InvalidMergeTreeError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidMergeTree
}

// Is reports whether target matches [ErrInvalidMergeTree].
func (e *InvalidMergeTreeError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidMergeTree
}

// InvalidSeamAnswerError reports an invalid or out-of-bounds answer from a
// [PathResolver] or custom [Strategy].
type InvalidSeamAnswerError struct {
	Role       string
	Seam       string
	Path       string
	Check      string
	Detail     string
	GroupPaths []string
	Answer     []PathAssignment
	Cause      error
}

// Kind returns [ErrInvalidSeamAnswer].
func (e *InvalidSeamAnswerError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidSeamAnswer
}

// Error formats the invalid seam answer diagnostic.
func (e *InvalidSeamAnswerError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge: invalid %s answer (%s) at %q [%s]: %s: %v", e.Role, e.Seam, e.Path, e.Check, e.Detail, e.Cause)
	}
	return fmt.Sprintf("merge: invalid %s answer (%s) at %q [%s]: %s", e.Role, e.Seam, e.Path, e.Check, e.Detail)
}

// Unwrap returns Cause if non-nil, or [ErrInvalidSeamAnswer].
func (e *InvalidSeamAnswerError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidSeamAnswer
}

// Is reports whether target matches [ErrInvalidSeamAnswer].
func (e *InvalidSeamAnswerError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidSeamAnswer
}

// StrategyFailedError reports failure to invoke or complete a strategy or
// declination by every strategy in an ordered list.
type StrategyFailedError struct {
	Strategies  []string
	ExitCode    int
	HasExitCode bool
	Diagnostic  string
	Attempts    []StrategyAttempt
	Cause       error
}

// Kind returns [ErrMergeStrategyFailed].
func (e *StrategyFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrMergeStrategyFailed
}

// Error formats the strategy failure diagnostic.
func (e *StrategyFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge: strategy %v failed: %s: %v", e.Strategies, e.Diagnostic, e.Cause)
	}
	return fmt.Sprintf("merge: strategy %v failed: %s", e.Strategies, e.Diagnostic)
}

// Unwrap returns Cause if non-nil, or [ErrMergeStrategyFailed].
func (e *StrategyFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrMergeStrategyFailed
}

// Is reports whether target matches [ErrMergeStrategyFailed].
func (e *StrategyFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMergeStrategyFailed
}

// InvalidCommitOptionsError reports an invalid commit or tag preparation or
// publication option.
type InvalidCommitOptionsError struct {
	Option string
	Value  string
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidCommitOptions].
func (e *InvalidCommitOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidCommitOptions
}

// Error formats the invalid commit options diagnostic.
func (e *InvalidCommitOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Value != "" {
		if e.Cause != nil {
			return fmt.Sprintf("merge: invalid commit option %s=%q: %s: %v", e.Option, e.Value, e.Reason, e.Cause)
		}
		return fmt.Sprintf("merge: invalid commit option %s=%q: %s", e.Option, e.Value, e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge: invalid commit option %s: %s: %v", e.Option, e.Reason, e.Cause)
	}
	return fmt.Sprintf("merge: invalid commit option %s: %s", e.Option, e.Reason)
}

// Unwrap returns Cause if non-nil, or [ErrInvalidCommitOptions].
func (e *InvalidCommitOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidCommitOptions
}

// Is reports whether target matches [ErrInvalidCommitOptions].
func (e *InvalidCommitOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidCommitOptions
}

// IdentityRole identifies which actor identity was requested during commit,
// tag, or reflog preparation.
type IdentityRole string

const (
	// IdentityAuthor identifies the commit author role.
	IdentityAuthor IdentityRole = "author"
	// IdentityCommitter identifies the commit committer role.
	IdentityCommitter IdentityRole = "committer"
	// IdentityTagger identifies the annotated-tag tagger role.
	IdentityTagger IdentityRole = "tagger"
	// IdentityReflog identifies the reflog history committer role.
	IdentityReflog IdentityRole = "reflog"
)

// Valid reports whether r is a defined [IdentityRole].
func (r IdentityRole) Valid() bool {
	switch r {
	case IdentityAuthor, IdentityCommitter, IdentityTagger, IdentityReflog:
		return true
	default:
		return false
	}
}

// String returns the canonical name of r.
func (r IdentityRole) String() string { return string(r) }

// NoIdentityError reports that a required identity was omitted and unavailable
// from the supplied [IdentityResolver].
type NoIdentityError struct {
	Role   IdentityRole
	Reason string
	Cause  error
}

// Kind returns [ErrNoIdentity].
func (e *NoIdentityError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNoIdentity
}

// Error formats the missing identity diagnostic.
func (e *NoIdentityError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge: no %s identity: %s: %v", e.Role, e.Reason, e.Cause)
	}
	return fmt.Sprintf("merge: no %s identity: %s", e.Role, e.Reason)
}

// Unwrap returns Cause if non-nil, or [ErrNoIdentity].
func (e *NoIdentityError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrNoIdentity
}

// Is reports whether target matches [ErrNoIdentity].
func (e *NoIdentityError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNoIdentity
}

// EmptyCommitRefusedError reports an unallowed empty root or unchanged-tree
// single-parent commit outside a merge conclusion.
type EmptyCommitRefusedError struct {
	TreeID   object.ID
	ParentID object.ID
}

// Kind returns [ErrEmptyCommitRefused].
func (e *EmptyCommitRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEmptyCommitRefused
}

// Error formats the empty commit refusal diagnostic.
func (e *EmptyCommitRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.ParentID.IsSet() {
		return fmt.Sprintf("merge: empty commit refused: tree %s matches parent %s", e.TreeID, e.ParentID)
	}
	return fmt.Sprintf("merge: empty root commit refused: empty tree %s", e.TreeID)
}

// Unwrap returns [ErrEmptyCommitRefused].
func (e *EmptyCommitRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrEmptyCommitRefused
}

// Is reports whether target matches [ErrEmptyCommitRefused].
func (e *EmptyCommitRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrEmptyCommitRefused
}

// EmptyMessageKind distinguishes an empty commit/tag message from an empty
// amend! fixup body.
type EmptyMessageKind uint8

const (
	// EmptyMessage indicates that the entire cleaned message was empty.
	EmptyMessage EmptyMessageKind = 0
	// EmptyAmendBody indicates that a fixup message starting with "amend! " had
	// an empty body following its subject.
	EmptyAmendBody EmptyMessageKind = 1
)

// String returns the canonical name of k.
func (k EmptyMessageKind) String() string {
	switch k {
	case EmptyMessage:
		return "empty_message"
	case EmptyAmendBody:
		return "empty_amend_body"
	default:
		return fmt.Sprintf("EmptyMessageKind(%d)", uint8(k))
	}
}

// EmptyMessageRefusedError reports an unallowed empty message or empty amend!
// body after cleanup.
type EmptyMessageRefusedError struct {
	MessageKind EmptyMessageKind
	Reason      string
}

// Kind returns [ErrEmptyMessageRefused].
func (e *EmptyMessageRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEmptyMessageRefused
}

// Error formats the empty message refusal diagnostic.
func (e *EmptyMessageRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("merge: empty message refused (%s): %s", e.MessageKind, e.Reason)
}

// Unwrap returns [ErrEmptyMessageRefused].
func (e *EmptyMessageRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrEmptyMessageRefused
}

// Is reports whether target matches [ErrEmptyMessageRefused].
func (e *EmptyMessageRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrEmptyMessageRefused
}

// HookRole identifies a commit, patch, or rewrite hook slot.
type HookRole string

const (
	// HookPreCommit identifies the pre-commit hook slot.
	HookPreCommit HookRole = "pre-commit"
	// HookPrepareCommitMsg identifies the prepare-commit-msg hook slot.
	HookPrepareCommitMsg HookRole = "prepare-commit-msg"
	// HookCommitMsg identifies the commit-msg hook slot.
	HookCommitMsg HookRole = "commit-msg"
	// HookPostCommit identifies the post-commit hook slot.
	HookPostCommit HookRole = "post-commit"
	// HookPostRewrite identifies the post-rewrite hook slot.
	HookPostRewrite HookRole = "post-rewrite"
	// HookPreRebase identifies the pre-rebase hook slot.
	HookPreRebase HookRole = "pre-rebase"
	// HookApplypatchMsg identifies the applypatch-msg hook slot.
	HookApplypatchMsg HookRole = "applypatch-msg"
	// HookPreApplypatch identifies the pre-applypatch hook slot.
	HookPreApplypatch HookRole = "pre-applypatch"
	// HookPostApplypatch identifies the post-applypatch hook slot.
	HookPostApplypatch HookRole = "post-applypatch"
	// HookPostMerge identifies the post-merge hook slot.
	HookPostMerge HookRole = "post-merge"
	// HookExec identifies the rebase exec shell command slot.
	HookExec HookRole = "exec"
)

// Valid reports whether r is a defined [HookRole].
func (r HookRole) Valid() bool {
	switch r {
	case HookPreCommit,
		HookPrepareCommitMsg,
		HookCommitMsg,
		HookPostCommit,
		HookPostRewrite,
		HookPreRebase,
		HookApplypatchMsg,
		HookPreApplypatch,
		HookPostApplypatch,
		HookPostMerge,
		HookExec:
		return true
	default:
		return false
	}
}

// String returns the canonical name of r.
func (r HookRole) String() string { return string(r) }

// HookRefusedError reports that a pre-publication hook refused the operation.
type HookRefusedError struct {
	Role           HookRole
	MessageOrdinal int
	Output         []byte
	Cause          error
}

// Kind returns [ErrHookRefused].
func (e *HookRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrHookRefused
}

// Error formats the hook refusal diagnostic.
func (e *HookRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.MessageOrdinal > 0 {
		if e.Cause != nil {
			return fmt.Sprintf("merge: hook %s refused (mail #%d): %v", e.Role, e.MessageOrdinal, e.Cause)
		}
		return fmt.Sprintf("merge: hook %s refused (mail #%d)", e.Role, e.MessageOrdinal)
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge: hook %s refused: %v", e.Role, e.Cause)
	}
	return fmt.Sprintf("merge: hook %s refused", e.Role)
}

// Unwrap returns Cause if non-nil, or [ErrHookRefused].
func (e *HookRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrHookRefused
}

// Is reports whether target matches [ErrHookRefused].
func (e *HookRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrHookRefused
}

// MessageFuncFailedError reports that a caller-supplied message cleanup
// function failed with a non-cancellation error.
type MessageFuncFailedError struct {
	Role  string
	Cause error
}

// Kind returns [ErrMessageFuncFailed].
func (e *MessageFuncFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrMessageFuncFailed
}

// Error formats the message function failure diagnostic.
func (e *MessageFuncFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("merge: message function %q failed: %v", e.Role, e.Cause)
}

// Unwrap returns Cause if non-nil, or [ErrMessageFuncFailed].
func (e *MessageFuncFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrMessageFuncFailed
}

// Is reports whether target matches [ErrMessageFuncFailed].
func (e *MessageFuncFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMessageFuncFailed
}

// ProgramRefusedError reports that execution of an external hook or strategy
// program was denied by the program permission policy.
type ProgramRefusedError struct {
	Program string
	Role    string
	Reason  string
	Cause   error
}

// Kind returns [ErrProgramRefused].
func (e *ProgramRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrProgramRefused
}

// IsProgramRefusal reports true for cross-package program-refusal detection.
func (e *ProgramRefusedError) IsProgramRefusal() bool { return e != nil }

// Error formats the refused external program diagnostic.
func (e *ProgramRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge: program %q (%s) refused: %s: %v", e.Program, e.Role, e.Reason, e.Cause)
	}
	return fmt.Sprintf("merge: program %q (%s) refused: %s", e.Program, e.Role, e.Reason)
}

// Unwrap returns Cause if non-nil, or [ErrProgramRefused].
func (e *ProgramRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrProgramRefused
}

// Is reports whether target matches [ErrProgramRefused].
func (e *ProgramRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrProgramRefused
}

// StorageFailureError reports that adapter scratch-context access or cleanup
// failed.
type StorageFailureError struct {
	Operation     string
	RetainedPaths []string
	Cause         error
}

// Kind returns [ErrStorageFailure].
func (e *StorageFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStorageFailure
}

// Error formats the storage failure diagnostic.
func (e *StorageFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge: storage failure during %s: %v", e.Operation, e.Cause)
	}
	return fmt.Sprintf("merge: storage failure during %s", e.Operation)
}

// Unwrap returns Cause if non-nil, or [ErrStorageFailure].
func (e *StorageFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrStorageFailure
}

// Is reports whether target matches [ErrStorageFailure].
func (e *StorageFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStorageFailure
}

// CommitPhase identifies the execution phase at which a commit or tag operation
// failed.
type CommitPhase string

const (
	// PhaseValidate identifies initial option, format, and reference-name admission.
	PhaseValidate CommitPhase = "validate"
	// PhasePermission identifies pre-persistence post-hook program permission checks.
	PhasePermission CommitPhase = "permission"
	// PhaseAmendLoad identifies reading the amended commit's parents, author, headers, and message.
	PhaseAmendLoad CommitPhase = "amend_load"
	// PhaseIdentity identifies resolving omitted author, committer, tagger, or history identities and times.
	PhaseIdentity CommitPhase = "identity"
	// PhasePreCommitHook identifies running the pre-commit hook.
	PhasePreCommitHook CommitPhase = "pre_commit_hook"
	// PhaseCleanup identifies preliminary or final message cleanup and signoff assembly.
	PhaseCleanup CommitPhase = "cleanup"
	// PhasePrepareCommitMsgHook identifies running the prepare-commit-msg hook.
	PhasePrepareCommitMsgHook CommitPhase = "prepare_commit_msg_hook"
	// PhaseCommitMsgHook identifies running the commit-msg hook.
	PhaseCommitMsgHook CommitPhase = "commit_msg_hook"
	// PhaseCheckEmpty identifies empty-message, amend-body, and empty-commit checks.
	PhaseCheckEmpty CommitPhase = "check_empty"
	// PhaseBuild identifies building the unsigned commit or tag object.
	PhaseBuild CommitPhase = "build"
	// PhaseSign identifies signing the built commit or tag object.
	PhaseSign CommitPhase = "sign"
	// PhasePersist identifies persisting the prepared object graph to the object store.
	PhasePersist CommitPhase = "persist"
	// PhaseReferenceBatch identifies applying the target reference and reflog batch.
	PhaseReferenceBatch CommitPhase = "reference_batch"
)

// String returns the canonical name of p.
func (p CommitPhase) String() string { return string(p) }

// PersistenceStatus records whether object persistence was selected and its
// completion state on failure.
type PersistenceStatus uint8

const (
	// PersistenceNotSelected indicates an independent preparation call that
	// requested no object persistence.
	PersistenceNotSelected PersistenceStatus = 0
	// PersistenceNotReached indicates that failure occurred before persistence began.
	PersistenceNotReached PersistenceStatus = 1
	// PersistenceCompleted indicates that object persistence completed before a later failure.
	PersistenceCompleted PersistenceStatus = 2
	// PersistenceFailed indicates that failure occurred during object persistence.
	PersistenceFailed PersistenceStatus = 3
)

// String returns the canonical name of s.
func (s PersistenceStatus) String() string {
	switch s {
	case PersistenceNotSelected:
		return "not_selected"
	case PersistenceNotReached:
		return "not_reached"
	case PersistenceCompleted:
		return "completed"
	case PersistenceFailed:
		return "failed"
	default:
		return fmt.Sprintf("PersistenceStatus(%d)", uint8(s))
	}
}

// BatchStatus records whether reference publication was selected and its
// completion state on failure.
type BatchStatus uint8

const (
	// BatchNotSelected indicates preparation or stage-only persistence with no reference update.
	BatchNotSelected BatchStatus = 0
	// BatchNotReached indicates that failure occurred before the reference batch began.
	BatchNotReached BatchStatus = 1
	// BatchCompleted indicates that the reference batch completed.
	BatchCompleted BatchStatus = 2
	// BatchFailed indicates that failure occurred during the reference batch.
	BatchFailed BatchStatus = 3
)

// String returns the canonical name of s.
func (s BatchStatus) String() string {
	switch s {
	case BatchNotSelected:
		return "not_selected"
	case BatchNotReached:
		return "not_reached"
	case BatchCompleted:
		return "completed"
	case BatchFailed:
		return "failed"
	default:
		return fmt.Sprintf("BatchStatus(%d)", uint8(s))
	}
}

// PersistedObject records an object inspected or written during persistence.
type PersistedObject struct {
	ID          object.ID
	Kind        object.Kind
	AlreadyHeld bool
}

// CommitOperationError attaches phase, responsible input or hook, built ID, and
// persistence/batch completion state to a commit or tag preparation/creation
// failure while preserving the underlying error's sentinels and typed data via
// Unwrap.
type CommitOperationError struct {
	Phase       CommitPhase
	Input       string
	Hook        HookRole
	BuiltID     object.ID
	Persistence PersistenceStatus
	Persisted   []PersistedObject
	Batch       BatchStatus
	Cause       error
}

// Error formats the commit or tag operation failure diagnostic.
func (e *CommitOperationError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Hook != "" {
		return fmt.Sprintf("merge: %s (%s): %v", e.Phase, e.Hook, e.Cause)
	}
	if e.Input != "" {
		return fmt.Sprintf("merge: %s (%s): %v", e.Phase, e.Input, e.Cause)
	}
	return fmt.Sprintf("merge: %s: %v", e.Phase, e.Cause)
}

// Unwrap returns the underlying Cause error.
func (e *CommitOperationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// SequenceValidationIssue identifies one position and reason detected during
// todo parsing, sequence planning, or edited-plan validation.
type SequenceValidationIssue struct {
	Position int
	Input    string
	Reason   string
}

// InvalidSequenceError reports invalid sequence syntax, options, missing
// commits under error policy, invalid labels, duplicate reference targets, or
// invalid continuation answers.
type InvalidSequenceError struct {
	Position int
	Input    string
	Reason   string
	Issues   []SequenceValidationIssue
	Missing  []object.ID
	Cause    error
}

// Kind returns [ErrInvalidSequence].
func (e *InvalidSequenceError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidSequence
}

// Error formats the invalid sequence diagnostic.
func (e *InvalidSequenceError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Position >= 0 && e.Input != "" {
		return fmt.Sprintf("merge: invalid sequence at %d (%q): %s", e.Position, e.Input, e.Reason)
	}
	if e.Input != "" {
		return fmt.Sprintf("merge: invalid sequence (%q): %s", e.Input, e.Reason)
	}
	return fmt.Sprintf("merge: invalid sequence: %s", e.Reason)
}

// Unwrap returns Cause if non-nil, or [ErrInvalidSequence].
func (e *InvalidSequenceError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidSequence
}

// Is reports whether target matches [ErrInvalidSequence].
func (e *InvalidSequenceError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidSequence
}

// SequenceFuncFailedError reports that a sequence `exec` function failed,
// carrying its zero-based instruction position, raw command bytes, captured
// output, and original failure.
type SequenceFuncFailedError struct {
	Position int
	Command  []byte
	Output   []byte
	Cause    error
}

// Kind returns [ErrSequenceFuncFailed].
func (e *SequenceFuncFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrSequenceFuncFailed
}

// Error formats the sequence exec function failure diagnostic.
func (e *SequenceFuncFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("merge: sequence exec at %d (%q) failed: %v", e.Position, string(e.Command), e.Cause)
	}
	return fmt.Sprintf("merge: sequence exec at %d (%q) failed", e.Position, string(e.Command))
}

// Unwrap returns Cause if non-nil, or [ErrSequenceFuncFailed].
func (e *SequenceFuncFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrSequenceFuncFailed
}

// Is reports whether target matches [ErrSequenceFuncFailed].
func (e *SequenceFuncFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrSequenceFuncFailed
}

// EmptyContinuationRefusedError reports continuation of a stopped application
// proposing no new commit and a tree identical to the pre-step tree without
// explicit empty permission or skip.
type EmptyContinuationRefusedError struct {
	Position  int
	SourceID  object.ID
	PreStepID object.ID
}

// Kind returns [ErrEmptyContinuationRefused].
func (e *EmptyContinuationRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEmptyContinuationRefused
}

// Error formats the empty continuation refusal diagnostic.
func (e *EmptyContinuationRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("merge: empty continuation refused at step %d (tree %s unchanged without explicit allow-empty or skip)", e.Position, e.PreStepID)
}

// Unwrap returns [ErrEmptyContinuationRefused].
func (e *EmptyContinuationRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrEmptyContinuationRefused
}

// Is reports whether target matches [ErrEmptyContinuationRefused].
func (e *EmptyContinuationRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrEmptyContinuationRefused
}

// SequencePhase identifies the sequence execution phase where failure occurred.
type SequencePhase string

const (
	// SeqPhaseValidate indicates sequence/plan/continuation validation.
	SeqPhaseValidate SequencePhase = "validate"
	// SeqPhasePermission indicates pre-execution external program permission checks.
	SeqPhasePermission SequencePhase = "permission"
	// SeqPhasePreRebase indicates the pre-rebase hook phase.
	SeqPhasePreRebase SequencePhase = "pre_rebase"
	// SeqPhaseStep indicates execution of a sequence instruction.
	SeqPhaseStep SequencePhase = "step"
	// SeqPhasePersist indicates object persistence.
	SeqPhasePersist SequencePhase = "persist"
	// SeqPhaseReferenceBatch indicates the final reference/reflog batch.
	SeqPhaseReferenceBatch SequencePhase = "reference_batch"
)

// SequenceOperationError attaches instruction position, phase, completed step
// outcomes, retained in-memory objects, persistence status, and reference batch
// outcomes to a sequence execution or continuation failure while preserving the
// underlying error via Unwrap.
type SequenceOperationError struct {
	Position        int
	Phase           SequencePhase
	CompletedSteps  []SequenceStepOutcome
	RetainedObjects []object.Object
	Persistence     PersistenceStatus
	Persisted       []PersistedObject
	Batch           BatchStatus
	BatchOutcomes   []reference.UpdateOutcome
	Cause           error
}

// Error formats the sequence operation failure diagnostic.
func (e *SequenceOperationError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Position >= 0 {
		return fmt.Sprintf("merge: sequence %s at step %d: %v", e.Phase, e.Position, e.Cause)
	}
	return fmt.Sprintf("merge: sequence %s: %v", e.Phase, e.Cause)
}

// Unwrap returns Cause.
func (e *SequenceOperationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
