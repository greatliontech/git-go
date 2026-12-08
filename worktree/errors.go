package worktree

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
)

// ErrorKind classifies worktree and workspace errors for [errors.Is] matching.
type ErrorKind string

// Error returns the sentinel diagnostic string of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrWouldLoseWork indicates that an unforced operation would discard untracked
	// or modified workspace entries, staged changes, or an active multi-step
	// operation.
	ErrWouldLoseWork ErrorKind = "worktree: would lose work"
	// ErrWorktreeLocked indicates that an operation attempted to move or remove a
	// locked worktree without unlocking or overriding.
	ErrWorktreeLocked ErrorKind = "worktree: worktree locked"
	// ErrNotRegistered indicates that a registry operation named a worktree not
	// present in the repository's worktree registry.
	ErrNotRegistered ErrorKind = "worktree: not registered"
	// ErrWorktreeExists indicates that adding or moving a worktree named an
	// occupied path or an already-taken registration name.
	ErrWorktreeExists ErrorKind = "worktree: worktree exists"
	// ErrMainWorktreeRefused indicates that a move or removal named the main
	// worktree.
	ErrMainWorktreeRefused ErrorKind = "worktree: main worktree refused"
	// ErrNoEntry indicates that a workspace path or required ancestor directory
	// does not exist or has the wrong entry kind.
	ErrNoEntry ErrorKind = "worktree: no entry"
	// ErrEntryExists indicates that a workspace target path is already occupied
	// or names a non-empty directory on removal.
	ErrEntryExists ErrorKind = "worktree: entry exists"
	// ErrOutsideRoot indicates that a workspace path is invalid, escapes the
	// workspace root, or traverses a forbidden symbolic link.
	ErrOutsideRoot ErrorKind = "worktree: outside root"
	// ErrCorrupt indicates that worktree administrative or operation state could
	// not be decoded or lacked mandatory fields.
	ErrCorrupt ErrorKind = "worktree: corrupt"
	// ErrUnknownOperation indicates that operation state records an unsupported
	// operation command or extension feature.
	ErrUnknownOperation ErrorKind = "worktree: unknown operation"
	// ErrStorageFailure indicates an underlying workspace or state storage I/O
	// failure before publication or during cleanup.
	ErrStorageFailure ErrorKind = "worktree: storage failure"
	// ErrOutcomeUnknown indicates that a mutation may have taken effect before
	// post-publication durability synchronization failed.
	ErrOutcomeUnknown ErrorKind = "worktree: outcome unknown"

	// ErrInvalidOptions indicates an unrecognized or contradictory option value
	// supplied to a worktree operation.
	ErrInvalidOptions ErrorKind = "worktree: invalid options"
	// ErrCheckoutConflict indicates that a planned checkout, export, or merge
	// installation would overwrite uncommitted staged/local changes or unrecorded
	// files, or encountered an unmerged index or blocking operation in progress.
	ErrCheckoutConflict ErrorKind = "worktree: checkout conflict"
	// ErrStalePlan indicates that the index, HEAD, target, or a bound workspace
	// file changed between planning and application.
	ErrStalePlan ErrorKind = "worktree: stale plan"
	// ErrUnsafePath indicates that an operation named or encountered a path
	// violating structural or policy path-safety rules or traversing a symbolic
	// link.
	ErrUnsafePath ErrorKind = "worktree: unsafe path"
	// ErrNotRepresentable indicates that a target tree contains case/Unicode
	// collisions, reserved names, or required read-only attributes that the
	// destination workspace cannot represent.
	ErrNotRepresentable ErrorKind = "worktree: not representable"
	// ErrIgnoredPathRefused indicates that an add explicitly named an ignored
	// untracked path without force.
	ErrIgnoredPathRefused ErrorKind = "worktree: ignored path refused"
	// ErrNothingMatched indicates that an add pathspec item matched no path in the
	// workspace or non-skipped index.
	ErrNothingMatched ErrorKind = "worktree: nothing matched"
	// ErrSkippedPathRefused indicates that an add named or matched only
	// skip-worktree index entries without authorization.
	ErrSkippedPathRefused ErrorKind = "worktree: skipped path refused"

	// ErrOperationNotReady indicates that an operation transition is still pending
	// recovery before concluding, advancing, or starting a nested step.
	ErrOperationNotReady ErrorKind = "worktree: operation not ready"
	// ErrOperationBusy indicates that starting a requested operation conflicts with
	// an incompatible operation already in progress.
	ErrOperationBusy ErrorKind = "worktree: operation busy"
	// ErrOperationPreconditionFailed indicates that an index/workspace cleanliness
	// precondition failed or no matching operation is active for continue, skip,
	// abort, or quit.
	ErrOperationPreconditionFailed ErrorKind = "worktree: operation precondition failed"
	// ErrMergeAbandonmentRefused indicates that aborting an operation would
	// overwrite unstaged edits on reset paths or obstructing untracked files.
	ErrMergeAbandonmentRefused ErrorKind = "worktree: merge abandonment refused"
	// ErrRecoveryStateChanged indicates that HEAD, index, native state files, or
	// touched workspace paths diverged from every state permitted at a recovery,
	// conclusion, or stash-abandonment boundary.
	ErrRecoveryStateChanged ErrorKind = "worktree: recovery state changed"
	// ErrNativeProgressBeyondRecovery indicates that native Git advanced an
	// operation beyond a retained in-process recovery frame's last ready point.
	ErrNativeProgressBeyondRecovery ErrorKind = "worktree: native progress beyond recovery"
	// ErrEmptyContinuationRefused indicates that continuing a stopped sequence step
	// would create an empty commit without explicit allow-empty or skip.
	ErrEmptyContinuationRefused ErrorKind = "worktree: empty continuation refused"

	// ErrInvalidStash indicates that a supplied commit does not satisfy stash
	// parent/tree topology requirements.
	ErrInvalidStash ErrorKind = "worktree: invalid stash"
	// ErrStashPreconditionFailed indicates that stash capture or application
	// preconditions failed (such as unborn HEAD, unmerged index, unmatched
	// pathspec, or inapplicable index-restoration patch).
	ErrStashPreconditionFailed ErrorKind = "worktree: stash precondition failed"
	// ErrStashSelectionEmpty indicates that hunk-filtered stash capture selected
	// zero changes.
	ErrStashSelectionEmpty ErrorKind = "worktree: stash selection empty"
)

// CheckoutConflictCause classifies why a path or worktree state caused a
// [CheckoutConflictError].
type CheckoutConflictCause string

const (
	// ConflictLocalChange indicates that a tracked file's workspace state
	// differs from its index entry and would be overwritten or removed.
	ConflictLocalChange CheckoutConflictCause = "local-change"
	// ConflictStagedChange indicates that an index entry differs from both the
	// baseline and target trees and would be overwritten.
	ConflictStagedChange CheckoutConflictCause = "staged-change"
	// ConflictUntrackedOverwrite indicates that an unrecorded (untracked or
	// ignored) entry occupies a target path, ancestor, or descendant.
	ConflictUntrackedOverwrite CheckoutConflictCause = "untracked-overwrite"
	// ConflictUntrackedRemoved indicates that removing a path or directory
	// would lose unrecorded entries beneath it.
	ConflictUntrackedRemoved CheckoutConflictCause = "untracked-removed"
	// ConflictDirectoryFile indicates a self-collision in an export path set
	// or directory/file obstruction.
	ConflictDirectoryFile CheckoutConflictCause = "directory-file"
	// ConflictUnmergedIndex indicates that the index contains unresolved
	// conflict stages (1..3).
	ConflictUnmergedIndex CheckoutConflictCause = "unmerged-index"
	// ConflictOperationInProgress indicates that an active merge, rebase,
	// cherry-pick, revert, or patch-mail operation blocks whole-worktree checkout.
	ConflictOperationInProgress CheckoutConflictCause = "operation-in-progress"
	// ConflictSubmodule indicates that a supplied submodule checkout handler
	// refused the transition for a gitlink entry.
	ConflictSubmodule CheckoutConflictCause = "submodule"
)

// CheckoutConflict describes one conflicting path or worktree condition in a
// [CheckoutPlan] or [CheckoutConflictError].
type CheckoutConflict struct {
	Path   string
	Cause  CheckoutConflictCause
	Detail string
}

// TransitionPhase identifies the lifecycle phase of an active or interrupted
// worktree operation transition.
type TransitionPhase string

const (
	// PhaseReady indicates a quiescent installed stop awaiting user resolution,
	// continuation, conclusion, abandonment, or quit.
	PhaseReady TransitionPhase = "ready"
	// PhaseInstalling indicates an in-flight file/index/state installation that
	// has not yet reached its ready boundary.
	PhaseInstalling TransitionPhase = "installing"
	// PhaseConcluding indicates an in-flight commit/reference conclusion.
	PhaseConcluding TransitionPhase = "concluding"
	// PhaseAbandoning indicates an in-flight abort/undo restoration.
	PhaseAbandoning TransitionPhase = "abandoning"
	// PhaseQuitting indicates an in-flight state-withdrawal quit transition.
	PhaseQuitting TransitionPhase = "quitting"
)

// WouldLoseWorkError reports that an operation was refused because it would
// discard uncommitted workspace paths, staged index changes, or an operation in
// progress.
type WouldLoseWorkError struct {
	Paths            []string
	HasStagedChanges bool
	Operation        OperationKind
	Reason           string
}

// Error formats the work-loss refusal diagnostic.
func (e *WouldLoseWorkError) Error() string {
	if e == nil {
		return ErrWouldLoseWork.Error()
	}
	var parts []string
	if len(e.Paths) > 0 {
		parts = append(parts, fmt.Sprintf("paths=%v", e.Paths))
	}
	if e.HasStagedChanges {
		parts = append(parts, "staged changes")
	}
	if e.Operation != "" {
		parts = append(parts, fmt.Sprintf("operation=%q", e.Operation))
	}
	if e.Reason != "" {
		parts = append(parts, e.Reason)
	}
	if len(parts) == 0 {
		return ErrWouldLoseWork.Error()
	}
	return fmt.Sprintf("worktree: would lose work (%s)", strings.Join(parts, "; "))
}

// Kind returns [ErrWouldLoseWork].
func (e *WouldLoseWorkError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrWouldLoseWork
}

// Is reports whether target matches [ErrWouldLoseWork].
func (e *WouldLoseWorkError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrWouldLoseWork
}

// LockedError reports that an operation was refused because the target worktree
// is locked.
type LockedError struct {
	ID     string
	Path   string
	Reason string
}

// Error formats the locked-worktree refusal diagnostic.
func (e *LockedError) Error() string {
	if e == nil {
		return ErrWorktreeLocked.Error()
	}
	subject := e.ID
	if subject == "" {
		subject = e.Path
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: %q is locked: %s", subject, e.Reason)
	}
	return fmt.Sprintf("worktree: %q is locked", subject)
}

// Kind returns [ErrWorktreeLocked].
func (e *LockedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrWorktreeLocked
}

// Is reports whether target matches [ErrWorktreeLocked].
func (e *LockedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrWorktreeLocked
}

// NotRegisteredError reports that the named worktree is not listed in the
// repository's worktree registry.
type NotRegisteredError struct {
	Name   string
	Reason string
	Cause  error
}

// Error formats the unregistered-worktree diagnostic.
func (e *NotRegisteredError) Error() string {
	if e == nil {
		return ErrNotRegistered.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: %q is not registered: %s", e.Name, e.Reason)
	}
	return fmt.Sprintf("worktree: %q is not registered", e.Name)
}

// Kind returns [ErrNotRegistered].
func (e *NotRegisteredError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNotRegistered
}

// Is reports whether target matches [ErrNotRegistered].
func (e *NotRegisteredError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNotRegistered
}

// Unwrap returns Cause.
func (e *NotRegisteredError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ExistsError reports that a worktree registration name or destination path is
// already occupied.
type ExistsError struct {
	Name   string
	Path   string
	Reason string
}

// Error formats the worktree-exists diagnostic.
func (e *ExistsError) Error() string {
	if e == nil {
		return ErrWorktreeExists.Error()
	}
	subject := e.Path
	if subject == "" {
		subject = e.Name
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: %q already exists: %s", subject, e.Reason)
	}
	return fmt.Sprintf("worktree: %q already exists", subject)
}

// Kind returns [ErrWorktreeExists].
func (e *ExistsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrWorktreeExists
}

// Is reports whether target matches [ErrWorktreeExists].
func (e *ExistsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrWorktreeExists
}

// MainWorktreeRefusedError reports that an operation applicable only to linked
// worktrees named the main worktree.
type MainWorktreeRefusedError struct {
	Operation string
	Path      string
}

// Error formats the main-worktree refusal diagnostic.
func (e *MainWorktreeRefusedError) Error() string {
	if e == nil {
		return ErrMainWorktreeRefused.Error()
	}
	if e.Path != "" {
		return fmt.Sprintf("worktree: %s refused on main worktree %q", e.Operation, e.Path)
	}
	return fmt.Sprintf("worktree: %s refused on main worktree", e.Operation)
}

// Kind returns [ErrMainWorktreeRefused].
func (e *MainWorktreeRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrMainWorktreeRefused
}

// Is reports whether target matches [ErrMainWorktreeRefused].
func (e *MainWorktreeRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMainWorktreeRefused
}

// CorruptStateError reports malformed or incomplete worktree operation state.
type CorruptStateError struct {
	Operation OperationKind
	Path      string
	Reason    string
	Cause     error
}

// Error formats the corrupt worktree state diagnostic.
func (e *CorruptStateError) Error() string {
	if e == nil {
		return ErrCorrupt.Error()
	}
	if e.Operation != "" && e.Path != "" {
		return fmt.Sprintf("worktree: corrupt %s state at %q: %s", e.Operation, e.Path, e.Reason)
	}
	if e.Path != "" {
		return fmt.Sprintf("worktree: corrupt state at %q: %s", e.Path, e.Reason)
	}
	return fmt.Sprintf("worktree: corrupt state: %s", e.Reason)
}

// Kind returns [ErrCorrupt].
func (e *CorruptStateError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCorrupt
}

// Is reports whether target matches [ErrCorrupt].
func (e *CorruptStateError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCorrupt
}

// Unwrap returns Cause.
func (e *CorruptStateError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// UnknownOperationError reports an unrecognized operation command or extension
// feature in worktree operation state.
type UnknownOperationError struct {
	Paths   []string
	Feature string
	Cause   error
}

// Error formats the unknown operation-state feature diagnostic.
func (e *UnknownOperationError) Error() string {
	if e == nil {
		return ErrUnknownOperation.Error()
	}
	if len(e.Paths) > 0 {
		return fmt.Sprintf("worktree: unknown operation feature %q in %v", e.Feature, e.Paths)
	}
	return fmt.Sprintf("worktree: unknown operation feature %q", e.Feature)
}

// Kind returns [ErrUnknownOperation].
func (e *UnknownOperationError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnknownOperation
}

// Is reports whether target matches [ErrUnknownOperation].
func (e *UnknownOperationError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnknownOperation
}

// Unwrap returns Cause.
func (e *UnknownOperationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// WorkspaceError classifies a [Workspace] failure under a [ErrorKind] sentinel
// while preserving any underlying cause via [WorkspaceError.Unwrap].
type WorkspaceError struct {
	Kind  ErrorKind
	Op    string
	Path  string
	Cause error
}

// Error formats the workspace operation failure diagnostic.
func (e *WorkspaceError) Error() string {
	if e == nil {
		return "worktree: workspace error"
	}
	if e.Cause != nil {
		if e.Op != "" {
			return fmt.Sprintf("worktree: workspace %s %q (%s): %v", e.Op, e.Path, e.Kind, e.Cause)
		}
		return fmt.Sprintf("worktree: workspace %q (%s): %v", e.Path, e.Kind, e.Cause)
	}
	if e.Op != "" {
		return fmt.Sprintf("worktree: workspace %s %q: %s", e.Op, e.Path, e.Kind)
	}
	return fmt.Sprintf("worktree: workspace %q: %s", e.Path, e.Kind)
}

// Is reports whether target matches the error's non-empty [WorkspaceError.Kind].
func (e *WorkspaceError) Is(target error) bool {
	if e == nil {
		return false
	}
	return e.Kind != "" && target == e.Kind
}

// Unwrap returns Cause.
func (e *WorkspaceError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ProviderRelocationError reports a non-directory worktree provider relocation
// failure or interrupted phased relocation carrying recoverable location data.
type ProviderRelocationError struct {
	Kind            ErrorKind
	ID              string
	OldPath         string
	NewPath         string
	CompletedPhases []string
	Cause           error
}

// Error formats the provider relocation failure diagnostic.
func (e *ProviderRelocationError) Error() string {
	if e == nil {
		return ErrOutcomeUnknown.Error()
	}
	kind := e.Kind
	if kind == "" {
		kind = ErrOutcomeUnknown
	}
	if e.Cause != nil {
		return fmt.Sprintf("worktree: relocate %q (%q -> %q, completed=%v, %s): %v", e.ID, e.OldPath, e.NewPath, e.CompletedPhases, kind, e.Cause)
	}
	return fmt.Sprintf("worktree: relocate %q (%q -> %q, completed=%v): %s", e.ID, e.OldPath, e.NewPath, e.CompletedPhases, kind)
}

// Is reports whether target matches the error's non-empty [ProviderRelocationError.Kind].
func (e *ProviderRelocationError) Is(target error) bool {
	if e == nil {
		return false
	}
	return e.Kind != "" && target == e.Kind
}

// Unwrap returns Cause.
func (e *ProviderRelocationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// InvalidOptionsError reports invalid or contradictory worktree operation options.
type InvalidOptionsError struct {
	Option string
	Value  string
	Reason string
	Cause  error
}

// Error formats the invalid worktree options diagnostic.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	if e.Value != "" {
		return fmt.Sprintf("worktree: invalid option %s (%q): %s", e.Option, e.Value, e.Reason)
	}
	if e.Option != "" {
		return fmt.Sprintf("worktree: invalid option %s: %s", e.Option, e.Reason)
	}
	return fmt.Sprintf("worktree: invalid options: %s", e.Reason)
}

// Kind returns [ErrInvalidOptions].
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns Cause.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CheckoutConflictError reports that a planned checkout, export, or merge
// installation was refused due to conflicting paths or worktree state.
type CheckoutConflictError struct {
	Conflicts []CheckoutConflict
	Operation OperationKind
	Reason    string
}

// Error formats the checkout conflict diagnostic.
func (e *CheckoutConflictError) Error() string {
	if e == nil {
		return ErrCheckoutConflict.Error()
	}
	if len(e.Conflicts) > 0 {
		first := e.Conflicts[0]
		if first.Path != "" {
			return fmt.Sprintf("worktree: checkout conflict on %q (%s; %d total)", first.Path, first.Cause, len(e.Conflicts))
		}
		return fmt.Sprintf("worktree: checkout conflict (%s; %d total)", first.Cause, len(e.Conflicts))
	}
	if e.Operation != "" {
		return fmt.Sprintf("worktree: checkout conflict (%s in progress)", e.Operation)
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: checkout conflict: %s", e.Reason)
	}
	return ErrCheckoutConflict.Error()
}

// Kind returns [ErrCheckoutConflict].
func (e *CheckoutConflictError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrCheckoutConflict
}

// Is reports whether target matches [ErrCheckoutConflict].
func (e *CheckoutConflictError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrCheckoutConflict
}

// StalePlanError reports that bound state (index, HEAD, target, or workspace
// files) changed between planning and applying an installation.
type StalePlanError struct {
	Parts          []string
	Paths          []string
	CompletedPaths []string
	HeadMoved      bool
	Reason         string
}

// Error formats the stale checkout plan diagnostic.
func (e *StalePlanError) Error() string {
	if e == nil {
		return ErrStalePlan.Error()
	}
	var details []string
	if len(e.Parts) > 0 {
		details = append(details, fmt.Sprintf("parts=%v", e.Parts))
	}
	if len(e.Paths) > 0 {
		details = append(details, fmt.Sprintf("paths=%v", e.Paths))
	}
	if e.Reason != "" {
		details = append(details, e.Reason)
	}
	if len(details) == 0 {
		return ErrStalePlan.Error()
	}
	return fmt.Sprintf("worktree: stale plan (%s)", strings.Join(details, "; "))
}

// Kind returns [ErrStalePlan].
func (e *StalePlanError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStalePlan
}

// Is reports whether target matches [ErrStalePlan].
func (e *StalePlanError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStalePlan
}

// UnsafePathError reports that an operation was asked to read, write, remove,
// or record an unsafe path or traverse a symbolic link.
type UnsafePathError struct {
	Path  string
	Rule  string
	Cause error
}

// Error formats the unsafe-path refusal diagnostic.
func (e *UnsafePathError) Error() string {
	if e == nil {
		return ErrUnsafePath.Error()
	}
	if e.Rule != "" {
		return fmt.Sprintf("worktree: unsafe path %q (%s)", e.Path, e.Rule)
	}
	return fmt.Sprintf("worktree: unsafe path %q", e.Path)
}

// Kind returns [ErrUnsafePath].
func (e *UnsafePathError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUnsafePath
}

// Is reports whether target matches [ErrUnsafePath].
func (e *UnsafePathError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnsafePath
}

// Unwrap returns Cause.
func (e *UnsafePathError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// NotRepresentableError reports that target paths or properties cannot be
// represented on the destination workspace.
type NotRepresentableError struct {
	Paths    []string
	Property string
	Reason   string
}

// Error formats the unrepresentable-path diagnostic.
func (e *NotRepresentableError) Error() string {
	if e == nil {
		return ErrNotRepresentable.Error()
	}
	if len(e.Paths) > 0 && e.Reason != "" {
		return fmt.Sprintf("worktree: not representable for %v: %s", e.Paths, e.Reason)
	}
	if len(e.Paths) > 0 {
		return fmt.Sprintf("worktree: not representable for %v (%s)", e.Paths, e.Property)
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: not representable: %s", e.Reason)
	}
	return ErrNotRepresentable.Error()
}

// Kind returns [ErrNotRepresentable].
func (e *NotRepresentableError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNotRepresentable
}

// Is reports whether target matches [ErrNotRepresentable].
func (e *NotRepresentableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNotRepresentable
}

// IgnoredPathError reports that an add explicitly named an ignored untracked
// path without force.
type IgnoredPathError struct {
	Paths []string
}

// Error formats the ignored-path refusal diagnostic.
func (e *IgnoredPathError) Error() string {
	if e == nil {
		return ErrIgnoredPathRefused.Error()
	}
	if len(e.Paths) > 0 {
		return fmt.Sprintf("worktree: ignored path refused: %v", e.Paths)
	}
	return ErrIgnoredPathRefused.Error()
}

// Kind returns [ErrIgnoredPathRefused].
func (e *IgnoredPathError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrIgnoredPathRefused
}

// Is reports whether target matches [ErrIgnoredPathRefused].
func (e *IgnoredPathError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrIgnoredPathRefused
}

// NothingMatchedError reports that one or more add pathspec items matched no
// workspace file or non-skipped index entry.
type NothingMatchedError struct {
	Items []string
}

// Error formats the unmatched-pathspec diagnostic.
func (e *NothingMatchedError) Error() string {
	if e == nil {
		return ErrNothingMatched.Error()
	}
	if len(e.Items) > 0 {
		return fmt.Sprintf("worktree: pathspec %v did not match any files", e.Items)
	}
	return ErrNothingMatched.Error()
}

// Kind returns [ErrNothingMatched].
func (e *NothingMatchedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNothingMatched
}

// Is reports whether target matches [ErrNothingMatched].
func (e *NothingMatchedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNothingMatched
}

// SkippedPathError reports that an add named a skip-worktree entry or matched
// only skip-worktree entries without sparse override.
type SkippedPathError struct {
	Paths []string
	Items []string
}

// Error formats the skip-worktree refusal diagnostic.
func (e *SkippedPathError) Error() string {
	if e == nil {
		return ErrSkippedPathRefused.Error()
	}
	if len(e.Paths) > 0 {
		return fmt.Sprintf("worktree: skipped path refused: %v", e.Paths)
	}
	if len(e.Items) > 0 {
		return fmt.Sprintf("worktree: skipped pathspec refused: %v", e.Items)
	}
	return ErrSkippedPathRefused.Error()
}

// Kind returns [ErrSkippedPathRefused].
func (e *SkippedPathError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrSkippedPathRefused
}

// Is reports whether target matches [ErrSkippedPathRefused].
func (e *SkippedPathError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrSkippedPathRefused
}

// OperationNotReadyError reports that recovery of an interrupted transition is
// required before concluding, advancing, or starting a nested operation.
type OperationNotReadyError struct {
	Operation OperationKind
	Phase     TransitionPhase
	Step      string
	Reason    string
}

// Error formats the operation-not-ready diagnostic.
func (e *OperationNotReadyError) Error() string {
	if e == nil {
		return ErrOperationNotReady.Error()
	}
	if e.Operation != "" && e.Phase != "" {
		return fmt.Sprintf("worktree: operation %q is not ready (phase=%s): %s", e.Operation, e.Phase, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: operation not ready: %s", e.Reason)
	}
	return ErrOperationNotReady.Error()
}

// Kind returns [ErrOperationNotReady].
func (e *OperationNotReadyError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOperationNotReady
}

// Is reports whether target matches [ErrOperationNotReady].
func (e *OperationNotReadyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOperationNotReady
}

// OperationBusyError reports that starting an operation conflicts with an
// incompatible operation already in progress.
type OperationBusyError struct {
	Requested   OperationKind
	ActiveKinds []OperationKind
	Obstructing OperationKind
	Reason      string
}

// Error formats the operation-busy diagnostic.
func (e *OperationBusyError) Error() string {
	if e == nil {
		return ErrOperationBusy.Error()
	}
	if e.Requested != "" && e.Obstructing != "" {
		return fmt.Sprintf("worktree: cannot start %q while %q is in progress", e.Requested, e.Obstructing)
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: operation busy: %s", e.Reason)
	}
	return ErrOperationBusy.Error()
}

// Kind returns [ErrOperationBusy].
func (e *OperationBusyError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOperationBusy
}

// Is reports whether target matches [ErrOperationBusy].
func (e *OperationBusyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOperationBusy
}

// OperationPreconditionError reports that cleanliness, active-operation, or
// native-state preconditions failed.
type OperationPreconditionError struct {
	Operation       OperationKind
	Precondition    string
	Paths           []string
	OrigHeadUpdated bool
	Reason          string
	Cause           error
}

// Error formats the operation precondition failure diagnostic.
func (e *OperationPreconditionError) Error() string {
	if e == nil {
		return ErrOperationPreconditionFailed.Error()
	}
	if e.Operation != "" && e.Reason != "" {
		return fmt.Sprintf("worktree: %s precondition failed (%s): %s", e.Operation, e.Precondition, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: operation precondition failed: %s", e.Reason)
	}
	return ErrOperationPreconditionFailed.Error()
}

// Kind returns [ErrOperationPreconditionFailed].
func (e *OperationPreconditionError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOperationPreconditionFailed
}

// Is reports whether target matches [ErrOperationPreconditionFailed].
func (e *OperationPreconditionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOperationPreconditionFailed
}

// Unwrap returns Cause.
func (e *OperationPreconditionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// MergeAbandonmentRefusedError reports that aborting an operation would
// overwrite unstaged edits or obstructing untracked files.
type MergeAbandonmentRefusedError struct {
	Operation OperationKind
	Paths     []string
	Reason    string
}

// Error formats the merge abandonment refusal diagnostic.
func (e *MergeAbandonmentRefusedError) Error() string {
	if e == nil {
		return ErrMergeAbandonmentRefused.Error()
	}
	if len(e.Paths) > 0 {
		return fmt.Sprintf("worktree: %s abandonment refused on %v: %s", e.Operation, e.Paths, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: merge abandonment refused: %s", e.Reason)
	}
	return ErrMergeAbandonmentRefused.Error()
}

// Kind returns [ErrMergeAbandonmentRefused].
func (e *MergeAbandonmentRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrMergeAbandonmentRefused
}

// Is reports whether target matches [ErrMergeAbandonmentRefused].
func (e *MergeAbandonmentRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMergeAbandonmentRefused
}

// RecoveryStateChangedError reports that HEAD, index, native state files, or
// touched paths changed outside permitted transition boundaries.
type RecoveryStateChangedError struct {
	Operation OperationKind
	Phase     TransitionPhase
	Part      string
	Paths     []string
	Expected  string
	Observed  string
	Reason    string
}

// Error formats the recovery state divergence diagnostic.
func (e *RecoveryStateChangedError) Error() string {
	if e == nil {
		return ErrRecoveryStateChanged.Error()
	}
	if e.Part != "" {
		return fmt.Sprintf("worktree: recovery state changed in %s (%s): %s", e.Part, e.Operation, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: recovery state changed: %s", e.Reason)
	}
	return ErrRecoveryStateChanged.Error()
}

// Kind returns [ErrRecoveryStateChanged].
func (e *RecoveryStateChangedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrRecoveryStateChanged
}

// Is reports whether target matches [ErrRecoveryStateChanged].
func (e *RecoveryStateChangedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrRecoveryStateChanged
}

// NativeProgressError reports that native Git progressed past an in-process
// recovery frame's last recorded ready point.
type NativeProgressError struct {
	Operation     OperationKind
	LastReadyStep string
	ObservedState string
	Reason        string
}

// Error formats the native-progress divergence diagnostic.
func (e *NativeProgressError) Error() string {
	if e == nil {
		return ErrNativeProgressBeyondRecovery.Error()
	}
	if e.Operation != "" && e.Reason != "" {
		return fmt.Sprintf("worktree: native progress beyond recovery for %s: %s", e.Operation, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: native progress beyond recovery: %s", e.Reason)
	}
	return ErrNativeProgressBeyondRecovery.Error()
}

// Kind returns [ErrNativeProgressBeyondRecovery].
func (e *NativeProgressError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNativeProgressBeyondRecovery
}

// Is reports whether target matches [ErrNativeProgressBeyondRecovery].
func (e *NativeProgressError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNativeProgressBeyondRecovery
}

// EmptyContinuationError reports that continuing a stopped sequence step would
// produce an empty commit without explicit allow-empty or skip.
type EmptyContinuationError struct {
	Operation OperationKind
	CommitID  object.ID
	Reason    string
}

// Error formats the empty continuation refusal diagnostic.
func (e *EmptyContinuationError) Error() string {
	if e == nil {
		return ErrEmptyContinuationRefused.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: empty continuation refused (%s): %s", e.Operation, e.Reason)
	}
	return ErrEmptyContinuationRefused.Error()
}

// Kind returns [ErrEmptyContinuationRefused].
func (e *EmptyContinuationError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEmptyContinuationRefused
}

// Is reports whether target matches [ErrEmptyContinuationRefused] or [merge.ErrEmptyContinuationRefused].
func (e *EmptyContinuationError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrEmptyContinuationRefused || target == merge.ErrEmptyContinuationRefused
}

// InvalidStashError reports that a commit does not satisfy stash topology or
// header requirements.
type InvalidStashError struct {
	ID     object.ID
	Check  string
	Reason string
	Cause  error
}

// Error formats the invalid stash commit diagnostic.
func (e *InvalidStashError) Error() string {
	if e == nil {
		return ErrInvalidStash.Error()
	}
	if e.ID.IsSet() {
		return fmt.Sprintf("worktree: invalid stash %s (%s): %s", e.ID, e.Check, e.Reason)
	}
	return fmt.Sprintf("worktree: invalid stash (%s): %s", e.Check, e.Reason)
}

// Kind returns [ErrInvalidStash].
func (e *InvalidStashError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidStash
}

// Is reports whether target matches [ErrInvalidStash].
func (e *InvalidStashError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidStash
}

// Unwrap returns Cause.
func (e *InvalidStashError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// StashPreconditionError reports that stash capture or application
// preconditions failed.
type StashPreconditionError struct {
	Operation string
	Paths     []string
	Items     []string
	Reason    string
	Cause     error
}

// Error formats the stash precondition failure diagnostic.
func (e *StashPreconditionError) Error() string {
	if e == nil {
		return ErrStashPreconditionFailed.Error()
	}
	if e.Operation != "" && e.Reason != "" {
		return fmt.Sprintf("worktree: stash %s precondition failed: %s", e.Operation, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: stash precondition failed: %s", e.Reason)
	}
	return ErrStashPreconditionFailed.Error()
}

// Kind returns [ErrStashPreconditionFailed].
func (e *StashPreconditionError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStashPreconditionFailed
}

// Is reports whether target matches [ErrStashPreconditionFailed].
func (e *StashPreconditionError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStashPreconditionFailed
}

// Unwrap returns Cause.
func (e *StashPreconditionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// StashSelectionEmptyError reports that hunk-filtered stash capture selected
// zero changes.
type StashSelectionEmptyError struct {
	Reason string
}

// Error formats the empty stash selection diagnostic.
func (e *StashSelectionEmptyError) Error() string {
	if e == nil {
		return ErrStashSelectionEmpty.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("worktree: stash selection empty: %s", e.Reason)
	}
	return ErrStashSelectionEmpty.Error()
}

// Kind returns [ErrStashSelectionEmpty].
func (e *StashSelectionEmptyError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrStashSelectionEmpty
}

// Is reports whether target matches [ErrStashSelectionEmpty].
func (e *StashSelectionEmptyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrStashSelectionEmpty
}
