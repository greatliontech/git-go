package worktree

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	porcsub "github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

// SwitchMode distinguishes strict branch-switch (`git switch`, requiring
// explicit `Detach` for non-branch revisions) from permissive branch/revision
// checkout (`git checkout`, permitting implicit detachment at non-branch
// revisions).
type SwitchMode uint8

const (
	// SwitchBranchMode requires an existing/guessed/created local branch unless
	// `Detach` is explicitly true (`git switch` default).
	SwitchBranchMode SwitchMode = iota
	// SwitchCheckoutMode attaches to a local/guessed branch when matched and
	// implicitly detaches `HEAD` when the target resolves to a non-branch commit
	// (`git checkout`).
	SwitchCheckoutMode
)

// Valid reports whether m is [SwitchBranchMode] or [SwitchCheckoutMode].
func (m SwitchMode) Valid() bool {
	return m <= SwitchCheckoutMode
}

// String returns the canonical name of m.
func (m SwitchMode) String() string {
	switch m {
	case SwitchBranchMode:
		return "switch"
	case SwitchCheckoutMode:
		return "checkout"
	default:
		return fmt.Sprintf("SwitchMode(%d)", uint8(m))
	}
}

// OrphanTreeMode selects whether an orphan branch starts with the resolved
// start-point tree (`git checkout --orphan`) or an empty tracked tree (`git
// switch --orphan`).
type OrphanTreeMode uint8

const (
	// OrphanEmptyTree initializes the orphan branch with an empty tracked tree
	// (`git switch --orphan` default).
	OrphanEmptyTree OrphanTreeMode = iota
	// OrphanFromStartPoint initializes the orphan branch from the start-point
	// commit's tree (`HEAD` when `StartPoint` is empty, matching `git checkout
	// --orphan`).
	OrphanFromStartPoint
)

// Valid reports whether m is [OrphanEmptyTree] or [OrphanFromStartPoint].
func (m OrphanTreeMode) Valid() bool {
	return m <= OrphanFromStartPoint
}

// String returns the canonical name of m.
func (m OrphanTreeMode) String() string {
	switch m {
	case OrphanEmptyTree:
		return "empty"
	case OrphanFromStartPoint:
		return "start-point"
	default:
		return fmt.Sprintf("OrphanTreeMode(%d)", uint8(m))
	}
}

// SwitchOutcome classifies the completed or stopped state of [Switch].
type SwitchOutcome uint8

const (
	switchOutcomeInvalid SwitchOutcome = iota
	// SwitchOutcomeAlreadyOnBranch indicates HEAD was already attached to the target branch.
	SwitchOutcomeAlreadyOnBranch
	// SwitchOutcomeSwitched indicates HEAD switched to an existing local branch.
	SwitchOutcomeSwitched
	// SwitchOutcomeCreatedAndSwitched indicates a local branch was created and checked out.
	SwitchOutcomeCreatedAndSwitched
	// SwitchOutcomeDetached indicates HEAD detached onto the target commit.
	SwitchOutcomeDetached
	// SwitchOutcomeUnborn indicates HEAD switched to an unborn branch.
	SwitchOutcomeUnborn
	// SwitchOutcomeStoppedAutostashConflict indicates switching completed but reapplying autostash stopped on conflicts.
	SwitchOutcomeStoppedAutostashConflict
)

// Valid reports whether o is a defined [SwitchOutcome].
func (o SwitchOutcome) Valid() bool {
	return o >= SwitchOutcomeAlreadyOnBranch && o <= SwitchOutcomeStoppedAutostashConflict
}

// String returns the canonical name of o.
func (o SwitchOutcome) String() string {
	switch o {
	case SwitchOutcomeAlreadyOnBranch:
		return "already-on-branch"
	case SwitchOutcomeSwitched:
		return "switched"
	case SwitchOutcomeCreatedAndSwitched:
		return "created-and-switched"
	case SwitchOutcomeDetached:
		return "detached"
	case SwitchOutcomeUnborn:
		return "unborn"
	case SwitchOutcomeStoppedAutostashConflict:
		return "stopped-autostash-conflict"
	default:
		return fmt.Sprintf("SwitchOutcome(%d)", uint8(o))
	}
}

// GuessMode controls remote-tracking DWIM branch creation during [Switch].
type GuessMode uint8

const (
	// GuessDefault defers to `checkout.guess` in `Target.Config()` when present,
	// or enables remote-tracking DWIM guessing (`true`) when `Target.Config()` is nil.
	GuessDefault GuessMode = iota
	// GuessDisabled (`--no-guess`) disables remote-tracking DWIM branch creation.
	GuessDisabled
	// GuessEnabled (`--guess`) enables remote-tracking DWIM branch creation
	// regardless of `checkout.guess`.
	GuessEnabled
)

// Valid reports whether m is a defined [GuessMode].
func (m GuessMode) Valid() bool {
	return m <= GuessEnabled
}

// String returns the canonical name of m.
func (m GuessMode) String() string {
	switch m {
	case GuessDefault:
		return "default"
	case GuessDisabled:
		return "disabled"
	case GuessEnabled:
		return "enabled"
	default:
		return fmt.Sprintf("GuessMode(%d)", uint8(m))
	}
}

// SubmoduleRecurseMode controls post-switch submodule recursion during
// [Switch].
type SubmoduleRecurseMode uint8

const (
	// SubmoduleRecurseDefault defers to `submodule.recurse` in `Target.Config()`
	// when present, or disables submodule recursion (`false`) when nil.
	SubmoduleRecurseDefault SubmoduleRecurseMode = iota
	// SubmoduleRecurseFalse (`--no-recurse-submodules`) disables submodule recursion.
	SubmoduleRecurseFalse
	// SubmoduleRecurseTrue (`--recurse-submodules`) updates active submodules recursively.
	SubmoduleRecurseTrue
)

// Valid reports whether m is a defined [SubmoduleRecurseMode].
func (m SubmoduleRecurseMode) Valid() bool {
	return m <= SubmoduleRecurseTrue
}

// String returns the canonical name of m.
func (m SubmoduleRecurseMode) String() string {
	switch m {
	case SubmoduleRecurseDefault:
		return "default"
	case SubmoduleRecurseFalse:
		return "false"
	case SubmoduleRecurseTrue:
		return "true"
	default:
		return fmt.Sprintf("SubmoduleRecurseMode(%d)", uint8(m))
	}
}

// LocalChangePolicy controls how local index and working-tree modifications are
// handled across [Switch].
type LocalChangePolicy uint8

const (
	// LocalChangesPreserve retains non-conflicting local changes and refuses
	// conflicting switches with [*worktree.CheckoutConflictError] (default).
	LocalChangesPreserve LocalChangePolicy = iota
	// LocalChangesDiscard (`--discard-changes` / `--force`) overwrites local
	// modifications from the target tree.
	LocalChangesDiscard
	// LocalChangesMerge (`--merge`) merges local changes across the switch via
	// autostash when ordinary checkout conflicts.
	LocalChangesMerge
)

// Valid reports whether p is a defined [LocalChangePolicy].
func (p LocalChangePolicy) Valid() bool {
	return p <= LocalChangesMerge
}

// String returns the canonical name of p.
func (p LocalChangePolicy) String() string {
	switch p {
	case LocalChangesPreserve:
		return "preserve"
	case LocalChangesDiscard:
		return "discard"
	case LocalChangesMerge:
		return "merge"
	default:
		return fmt.Sprintf("LocalChangePolicy(%d)", uint8(p))
	}
}

type switchTargetKind uint8

const (
	switchTargetUnset switchTargetKind = iota
	switchTargetDestination
	switchTargetBranchRef
	switchTargetCreate
	switchTargetCreateRef
	switchTargetForceCreate
	switchTargetForceCreateRef
	switchTargetOrphan
	switchTargetOrphanRef
	switchTargetDetach
)

// SwitchTarget identifies the destination transition for [Switch]. The zero
// value is unset.
type SwitchTarget struct {
	kind       switchTargetKind
	spelling   string
	branch     reference.Name
	orphanTree OrphanTreeMode
}

// SwitchTo constructs a [SwitchTarget] resolving destination as a local branch,
// remote-tracking DWIM candidate, `"-"` (`@{-1}`), or (under
// [SwitchCheckoutMode]) a detached commit revision.
func SwitchTo(destination string) SwitchTarget {
	return SwitchTarget{kind: switchTargetDestination, spelling: destination}
}

// SwitchToBranch constructs a [SwitchTarget] switching to an existing typed
// `refs/heads/*` branch reference.
func SwitchToBranch(branch reference.Name) SwitchTarget {
	return SwitchTarget{kind: switchTargetBranchRef, branch: branch}
}

// SwitchCreateBranch constructs a [SwitchTarget] creating and switching to a
// new local branch by short name (`-c` / `-b`).
func SwitchCreateBranch(name string) SwitchTarget {
	return SwitchTarget{kind: switchTargetCreate, spelling: name}
}

// SwitchCreateBranchRef constructs a [SwitchTarget] creating and switching to a
// new local branch by typed `refs/heads/*` reference.
func SwitchCreateBranchRef(branch reference.Name) SwitchTarget {
	return SwitchTarget{kind: switchTargetCreateRef, branch: branch}
}

// SwitchForceCreateBranch constructs a [SwitchTarget] creating or resetting and
// switching to a local branch by short name (`-C` / `-B`).
func SwitchForceCreateBranch(name string) SwitchTarget {
	return SwitchTarget{kind: switchTargetForceCreate, spelling: name}
}

// SwitchForceCreateBranchRef constructs a [SwitchTarget] creating or resetting
// and switching to a local branch by typed `refs/heads/*` reference.
func SwitchForceCreateBranchRef(branch reference.Name) SwitchTarget {
	return SwitchTarget{kind: switchTargetForceCreateRef, branch: branch}
}

// SwitchOrphanBranch constructs a [SwitchTarget] switching to an unborn local
// branch by short name (`--orphan`).
func SwitchOrphanBranch(name string, treeMode OrphanTreeMode) SwitchTarget {
	return SwitchTarget{kind: switchTargetOrphan, spelling: name, orphanTree: treeMode}
}

// SwitchOrphanBranchRef constructs a [SwitchTarget] switching to an unborn
// local branch by typed `refs/heads/*` reference.
func SwitchOrphanBranchRef(branch reference.Name, treeMode OrphanTreeMode) SwitchTarget {
	return SwitchTarget{kind: switchTargetOrphanRef, branch: branch, orphanTree: treeMode}
}

// SwitchDetach constructs a [SwitchTarget] detaching `HEAD` at
// `SwitchOptions.StartPoint` (or `HEAD` when `StartPoint` is unset).
func SwitchDetach() SwitchTarget {
	return SwitchTarget{kind: switchTargetDetach}
}

// IsZero reports whether t is the unset zero [SwitchTarget].
func (t SwitchTarget) IsZero() bool {
	return t.kind == switchTargetUnset
}

type switchStartKind uint8

const (
	switchStartUnset switchStartKind = iota
	switchStartRevision
	switchStartRef
	switchStartCommit
)

// SwitchStartPoint identifies an optional starting revision, reference, or
// commit for branch creation, orphan initialization, or [SwitchDetach]. The
// zero value defaults to `HEAD`.
type SwitchStartPoint struct {
	kind     switchStartKind
	revision string
	ref      reference.Name
	commitID object.ID
}

// StartAtRevision constructs a [SwitchStartPoint] evaluated as a revision
// expression (including `"-"` for `@{-1}`).
func StartAtRevision(rev string) SwitchStartPoint {
	return SwitchStartPoint{kind: switchStartRevision, revision: rev}
}

// StartAtRef constructs a [SwitchStartPoint] resolved directly from ref.
func StartAtRef(ref reference.Name) SwitchStartPoint {
	return SwitchStartPoint{kind: switchStartRef, ref: ref}
}

// StartAtCommit constructs a [SwitchStartPoint] targeting commitID directly.
func StartAtCommit(commitID object.ID) SwitchStartPoint {
	return SwitchStartPoint{kind: switchStartCommit, commitID: commitID}
}

// IsZero reports whether s is the unset zero [SwitchStartPoint].
func (s SwitchStartPoint) IsZero() bool {
	return s.kind == switchStartUnset
}

// SwitchOptions configures [Switch].
type SwitchOptions struct {
	Mode                   SwitchMode
	Target                 SwitchTarget
	StartPoint             SwitchStartPoint
	Guess                  GuessMode
	DefaultRemote          string
	Track                  porcrefs.TrackMode
	AutoMerge              settings.AutoMergePolicy
	AutoRebase             settings.AutoRebasePolicy
	LocalChanges           LocalChangePolicy
	OverwriteIgnore        bool
	RecurseSubmodules      SubmoduleRecurseMode
	Sparse                 worktree.SparseMatcher
	Filter                 worktree.Filter
	ReadOnly               worktree.ReadOnlyRule
	PathValidator          index.EntryValidator
	Committer              *merge.Actor
	IdentityResolver       merge.IdentityResolver
	Clock                  object.Clock
	HistoryMessageOverride string
	DateParser             revparse.DateParser
	AllowPromisorFetch     bool
	LockWaitBound          time.Duration
	Events                 EventSink
}

// DefaultSwitchOptions returns default [SwitchOptions] (`SwitchBranchMode`,
// `GuessDefault`, `LocalChangesPreserve`, `SubmoduleRecurseDefault`).
func DefaultSwitchOptions() SwitchOptions {
	return SwitchOptions{}
}

// SwitchResult reports the structured outcome of [Switch].
type SwitchResult struct {
	Outcome                SwitchOutcome
	Stopped                bool
	OldHead                reference.Value
	HadOldHead             bool
	NewHead                reference.Value
	OldBranch              reference.Name
	NewBranch              reference.Name
	DetachedCommitID       object.ID
	GuessedRemote          string
	GuessedTrackingRef     reference.Name
	RetainedLocalPaths     []string
	SwitchReport           worktree.SwitchResult
	Tracking               porcrefs.TrackingSetupReport
	ProposedTracking       *settings.ProposedBranchTracking
	AutostashID            object.ID
	AutostashStackOrdinal  int
	HasAutostashStackEntry bool
	ConflictedPaths        []string
	SubmoduleResult        *porcsub.UpdateResult
	Notices                []string
	Steps                  []StepRecord
}

// ValidateLocalBranchName validates raw as a non-empty local branch short name
// (`!= "HEAD"`, no leading `"-"`, and valid `"refs/heads/" + raw` reference
// syntax), returning the canonical `"refs/heads/<raw>"` [reference.Name] or
// [*InvalidOptionsError].
func ValidateLocalBranchName(op, optionName, raw string) (reference.Name, error) {
	return validateShortSwitchBranchName(op, optionName, raw)
}

func validateShortSwitchBranchName(op, optionName, raw string) (reference.Name, error) {
	if raw == "" || raw == "HEAD" || strings.HasPrefix(raw, "-") {
		return reference.Name{}, &InvalidOptionsError{
			Operation: op,
			Option:    optionName,
			Value:     raw,
			Reason:    "not a valid branch name",
		}
	}
	full := "refs/heads/" + raw
	if !refpolicy.IsValidRefName(full) {
		return reference.Name{}, &InvalidOptionsError{
			Operation: op,
			Option:    optionName,
			Value:     raw,
			Reason:    "branch name fails reference-format rules",
		}
	}
	return reference.NewName(full)
}

func expandPreviousBranchSpelling(ctx context.Context, target Target, spelling string) (string, error) {
	if spelling != "-" {
		return spelling, nil
	}
	objRes, err := resolveSingleRevision(ctx, target, "Switch", "Destination", "@{-1}", revision.HintCommittish, nil, false)
	if err != nil {
		return "", err
	}
	if !objRes.ResolvedReference.IsZero() && strings.HasPrefix(objRes.ResolvedReference.String(), "refs/heads/") {
		return strings.TrimPrefix(objRes.ResolvedReference.String(), "refs/heads/"), nil
	}
	if !objRes.MatchedReference.IsZero() && strings.HasPrefix(objRes.MatchedReference.String(), "refs/heads/") {
		return strings.TrimPrefix(objRes.MatchedReference.String(), "refs/heads/"), nil
	}
	return objRes.ID.String(), nil
}

func validateTypedSwitchBranchRef(optionName string, ref reference.Name) (string, error) {
	s := ref.String()
	short, ok := strings.CutPrefix(s, "refs/heads/")
	if !ok || short == "" || short == "HEAD" || strings.HasPrefix(short, "-") || !refpolicy.IsValidRefName(s) {
		return "", &InvalidOptionsError{
			Operation: "Switch",
			Option:    optionName,
			Value:     s,
			Reason:    "must be a valid refs/heads/* branch reference",
		}
	}
	return short, nil
}

// Switch switches branches, detaches `HEAD`, creates or resets a branch, enters
// an orphan branch, or merges local changes across the transition via
// autostash.
func Switch(ctx context.Context, target Target, opts SwitchOptions) (SwitchResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in Switch is misuse")
	}
	wt, err := target.requireWorktree("Switch", true, true)
	if err != nil {
		return SwitchResult{}, err
	}
	if !opts.Mode.Valid() {
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "Mode",
			Value:     opts.Mode.String(),
			Reason:    "unknown SwitchMode",
		}
	}
	if !opts.Guess.Valid() {
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "Guess",
			Value:     opts.Guess.String(),
			Reason:    "unknown GuessMode",
		}
	}
	if !opts.RecurseSubmodules.Valid() {
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "RecurseSubmodules",
			Value:     opts.RecurseSubmodules.String(),
			Reason:    "unknown SubmoduleRecurseMode",
		}
	}
	if !opts.Track.Valid() {
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "Track",
			Value:     opts.Track.String(),
			Reason:    "unknown TrackMode",
		}
	}
	if !opts.AutoMerge.Valid() {
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "AutoMerge",
			Value:     opts.AutoMerge.String(),
			Reason:    "unknown AutoMergePolicy",
		}
	}
	if !opts.AutoRebase.Valid() {
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "AutoRebase",
			Value:     opts.AutoRebase.String(),
			Reason:    "unknown AutoRebasePolicy",
		}
	}
	if !opts.LocalChanges.Valid() {
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "LocalChanges",
			Value:     opts.LocalChanges.String(),
			Reason:    "unknown LocalChangePolicy",
		}
	}

	var (
		validatedBranchRef   reference.Name
		validatedBranchShort string
		wantOrphan           bool
		wantCreate           bool
		wantForceCreate      bool
		wantExistingTyped    bool
		wantDetach           bool
		orphanTreeMode       OrphanTreeMode
	)
	switch opts.Target.kind {
	case switchTargetUnset:
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "Target",
			Reason:    "SwitchTarget is required",
		}
	case switchTargetDestination:
		if opts.Target.spelling == "" {
			return SwitchResult{}, &InvalidOptionsError{
				Operation: "Switch",
				Option:    "Target",
				Reason:    "SwitchTo requires a non-empty destination",
			}
		}
	case switchTargetBranchRef:
		short, vErr := validateTypedSwitchBranchRef("Target", opts.Target.branch)
		if vErr != nil {
			return SwitchResult{}, vErr
		}
		validatedBranchRef = opts.Target.branch
		validatedBranchShort = short
		wantExistingTyped = true
	case switchTargetCreate:
		ref, vErr := validateShortSwitchBranchName("Switch", "Target", opts.Target.spelling)
		if vErr != nil {
			return SwitchResult{}, vErr
		}
		validatedBranchRef = ref
		validatedBranchShort = opts.Target.spelling
		wantCreate = true
	case switchTargetCreateRef:
		short, vErr := validateTypedSwitchBranchRef("Target", opts.Target.branch)
		if vErr != nil {
			return SwitchResult{}, vErr
		}
		validatedBranchRef = opts.Target.branch
		validatedBranchShort = short
		wantCreate = true
	case switchTargetForceCreate:
		ref, vErr := validateShortSwitchBranchName("Switch", "Target", opts.Target.spelling)
		if vErr != nil {
			return SwitchResult{}, vErr
		}
		validatedBranchRef = ref
		validatedBranchShort = opts.Target.spelling
		wantForceCreate = true
	case switchTargetForceCreateRef:
		short, vErr := validateTypedSwitchBranchRef("Target", opts.Target.branch)
		if vErr != nil {
			return SwitchResult{}, vErr
		}
		validatedBranchRef = opts.Target.branch
		validatedBranchShort = short
		wantForceCreate = true
	case switchTargetOrphan:
		if !opts.Target.orphanTree.Valid() {
			return SwitchResult{}, &InvalidOptionsError{
				Operation: "Switch",
				Option:    "Target",
				Value:     opts.Target.orphanTree.String(),
				Reason:    "unknown OrphanTreeMode",
			}
		}
		ref, vErr := validateShortSwitchBranchName("Switch", "Target", opts.Target.spelling)
		if vErr != nil {
			return SwitchResult{}, vErr
		}
		validatedBranchRef = ref
		validatedBranchShort = opts.Target.spelling
		orphanTreeMode = opts.Target.orphanTree
		wantOrphan = true
	case switchTargetOrphanRef:
		if !opts.Target.orphanTree.Valid() {
			return SwitchResult{}, &InvalidOptionsError{
				Operation: "Switch",
				Option:    "Target",
				Value:     opts.Target.orphanTree.String(),
				Reason:    "unknown OrphanTreeMode",
			}
		}
		short, vErr := validateTypedSwitchBranchRef("Target", opts.Target.branch)
		if vErr != nil {
			return SwitchResult{}, vErr
		}
		validatedBranchRef = opts.Target.branch
		validatedBranchShort = short
		orphanTreeMode = opts.Target.orphanTree
		wantOrphan = true
	case switchTargetDetach:
		wantDetach = true
	default:
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "Target",
			Reason:    "unrecognized SwitchTarget kind",
		}
	}

	if (wantOrphan || wantDetach) && opts.Track != porcrefs.TrackDefault {
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "Track",
			Value:     opts.Track.String(),
			Reason:    "Track cannot be combined with SwitchDetach or orphan mode",
		}
	}

	switch opts.StartPoint.kind {
	case switchStartUnset:
	case switchStartRevision:
		if opts.StartPoint.revision == "" {
			return SwitchResult{}, &InvalidOptionsError{
				Operation: "Switch",
				Option:    "StartPoint",
				Reason:    "StartAtRevision requires a non-empty revision",
			}
		}
	case switchStartRef:
		if opts.StartPoint.ref.IsZero() {
			return SwitchResult{}, &InvalidOptionsError{
				Operation: "Switch",
				Option:    "StartPoint",
				Reason:    "StartAtRef requires a non-zero reference.Name",
			}
		}
		if _, rErr := reference.NewName(opts.StartPoint.ref.String()); rErr != nil {
			return SwitchResult{}, &InvalidOptionsError{
				Operation: "Switch",
				Option:    "StartPoint",
				Value:     opts.StartPoint.ref.String(),
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
	case switchStartCommit:
		if !opts.StartPoint.commitID.IsSet() {
			return SwitchResult{}, &InvalidOptionsError{
				Operation: "Switch",
				Option:    "StartPoint",
				Reason:    "StartAtCommit requires a set object.ID",
			}
		}
		if opts.StartPoint.commitID.Format() != wt.Format() {
			return SwitchResult{}, &object.FormatMismatchError{
				Expected: wt.Format(),
				Actual:   opts.StartPoint.commitID.Format(),
			}
		}
		if opts.StartPoint.commitID.IsNull() {
			return SwitchResult{}, &InvalidOptionsError{
				Operation: "Switch",
				Option:    "StartPoint",
				Value:     opts.StartPoint.commitID.String(),
				Reason:    "StartAtCommit must not be null",
			}
		}
	default:
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "StartPoint",
			Reason:    "unrecognized SwitchStartPoint kind",
		}
	}

	if !opts.StartPoint.IsZero() && !wantOrphan && !wantCreate && !wantForceCreate && !wantDetach {
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "StartPoint",
			Reason:    "StartPoint requires branch creation, orphan mode, or SwitchDetach",
		}
	}
	if opts.LockWaitBound < 0 {
		return SwitchResult{}, &InvalidOptionsError{
			Operation: "Switch",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if err := validateWorktreeCommitterInputs("Switch", opts.Committer, opts.IdentityResolver, opts.Clock); err != nil {
		return SwitchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return SwitchResult{}, err
	}
	committer, err := resolveReflogCommitter(ctx, "Switch", opts.Committer, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return SwitchResult{}, err
	}

	curBranch, curDetached, curUnborn, curCommitID, _, err := inspectHeadState(ctx, target)
	if err != nil {
		return SwitchResult{}, err
	}

	effGuess := true
	var cfgDefaultRemote string
	var cfgRecurseSubmodules bool
	if target.cfg != nil {
		gInfo, gErr := target.cfg.GuessCheckoutRemoteBranches(ctx, "", wt.Format())
		if gErr != nil {
			return SwitchResult{}, gErr
		}
		effGuess = gInfo.Guess
		cfgDefaultRemote = gInfo.DefaultRemote
		cfgRecurseSubmodules = gInfo.RecurseSubmodules
	}
	switch opts.Guess {
	case GuessDisabled:
		effGuess = false
	case GuessEnabled:
		effGuess = true
	}
	effDefaultRemote := cmp.Or(opts.DefaultRemote, cfgDefaultRemote)
	effRecurseSub := cfgRecurseSubmodules
	switch opts.RecurseSubmodules {
	case SubmoduleRecurseFalse:
		effRecurseSub = false
	case SubmoduleRecurseTrue:
		effRecurseSub = true
	}

	var (
		targetBranch       reference.Name
		targetBranchShort  string
		targetCommitID     object.ID
		orphanTree         object.Tree
		isOrphan           bool
		isDetach           bool
		isCreate           bool
		isForceCreate      bool
		destSpelling       string
		guessedRemote      string
		guessedTrackRef    reference.Name
		startSpecForTrack  string
		realStartRef       reference.Name
		ambiguousStartRef  bool
		shouldPlanTrack    bool
		requireDirectTrack bool
	)

	switch {
	case wantOrphan:
		isOrphan = true
		targetBranch = validatedBranchRef
		targetBranchShort = validatedBranchShort
		destSpelling = targetBranchShort
		if _, lErr := wt.References().Lookup(ctx, targetBranch); lErr == nil {
			return SwitchResult{}, &PreconditionFailedError{
				Operation: "Switch",
				Check:     "branch-absent",
				Subject:   targetBranch.String(),
				Reason:    fmt.Sprintf("a branch named %q already exists", targetBranchShort),
			}
		} else if !errors.Is(lErr, reference.ErrNotExist) {
			return SwitchResult{}, lErr
		}
		if orphanTreeMode == OrphanFromStartPoint || !opts.StartPoint.IsZero() {
			switch opts.StartPoint.kind {
			case switchStartCommit:
				tr, tErr := peelObjectIDToTree(ctx, wt.Objects(), opts.StartPoint.commitID)
				if tErr != nil {
					return SwitchResult{}, tErr
				}
				orphanTree = tr
			case switchStartRef:
				res, rErr := reference.Resolve(ctx, wt.References(), opts.StartPoint.ref)
				if rErr != nil || res.Unborn || !res.ID.IsSet() {
					return SwitchResult{}, &PreconditionFailedError{
						Operation: "Switch",
						Check:     "StartRef",
						Subject:   opts.StartPoint.ref.String(),
						Reason:    fmt.Sprintf("start reference %q does not resolve to an object", opts.StartPoint.ref),
						Cause:     rErr,
					}
				}
				tr, tErr := peelObjectIDToTree(ctx, wt.Objects(), res.ID)
				if tErr != nil {
					return SwitchResult{}, tErr
				}
				orphanTree = tr
			default:
				sp := opts.StartPoint.revision
				if sp != "" || !curUnborn {
					objRes, rErr := resolveSingleRevision(ctx, target, "Switch", "StartPoint", sp, revision.HintTreeish, opts.DateParser, opts.AllowPromisorFetch)
					if rErr != nil {
						return SwitchResult{}, rErr
					}
					tr, tErr := peelObjectIDToTree(ctx, wt.Objects(), objRes.ID)
					if tErr != nil {
						return SwitchResult{}, tErr
					}
					orphanTree = tr
				}
			}
		}

	case wantCreate || wantForceCreate:
		isCreate = wantCreate
		isForceCreate = wantForceCreate
		targetBranch = validatedBranchRef
		targetBranchShort = validatedBranchShort
		destSpelling = targetBranchShort

		if _, lErr := wt.References().Lookup(ctx, targetBranch); lErr == nil {
			if !isForceCreate {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     "branch-absent",
					Subject:   targetBranch.String(),
					Reason:    fmt.Sprintf("a branch named %q already exists", targetBranchShort),
				}
			}
			// Check multi-worktree checked-out protection on other worktrees.
			if target.worktrees != nil {
				atts, aErr := target.worktrees.WorktreeAttachments(ctx)
				if aErr != nil {
					return SwitchResult{}, aErr
				}
				for _, att := range atts {
					if !att.Detached && att.CheckedOutBranch == targetBranch && att.WorktreeID != wt.ID() {
						return SwitchResult{}, &PreconditionFailedError{
							Operation: "Switch",
							Check:     "not-checked-out-elsewhere",
							Subject:   targetBranch.String(),
							Observed:  att.WorktreeID,
							Reason:    fmt.Sprintf("cannot force-reset branch %q checked out in worktree %q", targetBranchShort, att.WorktreeID),
						}
					}
				}
			}
		} else if !errors.Is(lErr, reference.ErrNotExist) {
			return SwitchResult{}, lErr
		}

		switch opts.StartPoint.kind {
		case switchStartCommit:
			cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), opts.StartPoint.commitID)
			if cErr != nil {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     "start-commit",
					Subject:   opts.StartPoint.commitID.String(),
					Reason:    "start object does not peel to a commit",
					Cause:     cErr,
				}
			}
			targetCommitID = cm.ID()
			startSpecForTrack = opts.StartPoint.commitID.String()
			shouldPlanTrack = true
		case switchStartRef:
			res, rErr := reference.Resolve(ctx, wt.References(), opts.StartPoint.ref)
			if rErr != nil || res.Unborn || !res.ID.IsSet() {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     "StartRef",
					Subject:   opts.StartPoint.ref.String(),
					Reason:    fmt.Sprintf("start reference %q does not resolve to a commit", opts.StartPoint.ref),
					Cause:     rErr,
				}
			}
			cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), res.ID)
			if cErr != nil {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     "start-commit",
					Subject:   opts.StartPoint.ref.String(),
					Reason:    "start reference does not peel to a commit",
					Cause:     cErr,
				}
			}
			targetCommitID = cm.ID()
			startSpecForTrack = opts.StartPoint.ref.String()
			if !res.Name.IsZero() && strings.HasPrefix(res.Name.String(), "refs/") {
				realStartRef = res.Name
			}
			shouldPlanTrack = true
		default:
			sp := opts.StartPoint.revision
			if sp == "" {
				objRes, rErr := resolveSingleRevision(ctx, target, "Switch", "StartPoint", "", revision.HintCommittish, opts.DateParser, opts.AllowPromisorFetch)
				if rErr != nil {
					return SwitchResult{}, rErr
				}
				headLabel := target.headRefName().String()
				cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), objRes.ID)
				if cErr != nil {
					return SwitchResult{}, &PreconditionFailedError{
						Operation: "Switch",
						Check:     "start-commit",
						Subject:   headLabel,
						Reason:    "start point does not peel to a commit",
						Cause:     cErr,
					}
				}
				targetCommitID = cm.ID()
				startSpecForTrack = headLabel
				if !objRes.ResolvedReference.IsZero() && strings.HasPrefix(objRes.ResolvedReference.String(), "refs/") {
					realStartRef = objRes.ResolvedReference
				}
				shouldPlanTrack = true
			} else {
				sp, err = expandPreviousBranchSpelling(ctx, target, sp)
				if err != nil {
					return SwitchResult{}, err
				}
				objRes, rErr := resolveSingleRevision(ctx, target, "Switch", "StartPoint", sp, revision.HintCommittish, opts.DateParser, opts.AllowPromisorFetch)
				if rErr != nil {
					return SwitchResult{}, rErr
				}
				cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), objRes.ID)
				if cErr != nil {
					return SwitchResult{}, &PreconditionFailedError{
						Operation: "Switch",
						Check:     "start-commit",
						Subject:   sp,
						Reason:    "start point does not peel to a commit",
						Cause:     cErr,
					}
				}
				targetCommitID = cm.ID()
				startSpecForTrack = sp
				var refErr error
				realStartRef, ambiguousStartRef, refErr = porcrefs.ResolveStartRefForTrackingWithHead(ctx, wt.References(), sp, target.headRefName())
				if refErr != nil {
					return SwitchResult{}, refErr
				}
				shouldPlanTrack = true
			}
		}

	case wantExistingTyped:
		res, rErr := reference.Resolve(ctx, wt.References(), validatedBranchRef)
		if rErr != nil || res.Unborn || !res.ID.IsSet() {
			return SwitchResult{}, &PreconditionFailedError{
				Operation: "Switch",
				Check:     "branch-exists",
				Subject:   validatedBranchRef.String(),
				Reason:    fmt.Sprintf("branch %q does not exist", validatedBranchShort),
				Cause:     rErr,
			}
		}
		cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), res.ID)
		if cErr != nil {
			return SwitchResult{}, &PreconditionFailedError{
				Operation: "Switch",
				Check:     "destination-commit",
				Subject:   validatedBranchRef.String(),
				Reason:    "branch does not peel to a commit",
				Cause:     cErr,
			}
		}
		targetBranch = validatedBranchRef
		targetBranchShort = validatedBranchShort
		targetCommitID = cm.ID()
		destSpelling = validatedBranchShort
		if target.worktrees != nil {
			atts, aErr := target.worktrees.WorktreeAttachments(ctx)
			if aErr != nil {
				return SwitchResult{}, aErr
			}
			for _, att := range atts {
				if !att.Detached && att.CheckedOutBranch == targetBranch && att.WorktreeID != wt.ID() {
					return SwitchResult{}, &PreconditionFailedError{
						Operation: "Switch",
						Check:     "not-checked-out-elsewhere",
						Subject:   targetBranch.String(),
						Observed:  att.WorktreeID,
						Reason:    fmt.Sprintf("branch %q is already checked out in worktree %q", targetBranchShort, att.WorktreeID),
					}
				}
			}
		}

	case wantDetach:
		isDetach = true
		headLabel := target.headRefName().String()
		switch opts.StartPoint.kind {
		case switchStartCommit:
			cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), opts.StartPoint.commitID)
			if cErr != nil {
				return SwitchResult{}, cErr
			}
			targetCommitID = cm.ID()
			destSpelling = targetCommitID.String()
		case switchStartRef:
			res, rErr := reference.Resolve(ctx, wt.References(), opts.StartPoint.ref)
			if rErr != nil || res.Unborn || !res.ID.IsSet() {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     "StartRef",
					Subject:   opts.StartPoint.ref.String(),
					Reason:    fmt.Sprintf("start reference %q does not resolve to a commit", opts.StartPoint.ref),
					Cause:     rErr,
				}
			}
			cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), res.ID)
			if cErr != nil {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     "detach-commit",
					Subject:   opts.StartPoint.ref.String(),
					Reason:    "start reference does not peel to a commit",
					Cause:     cErr,
				}
			}
			targetCommitID = cm.ID()
			destSpelling = opts.StartPoint.ref.String()
		default:
			specToResolve := opts.StartPoint.revision
			if specToResolve != "" {
				specToResolve, err = expandPreviousBranchSpelling(ctx, target, specToResolve)
				if err != nil {
					return SwitchResult{}, err
				}
			}
			destSpelling = cmp.Or(specToResolve, headLabel)
			objRes, rErr := resolveSingleRevision(ctx, target, "Switch", "StartPoint", specToResolve, revision.HintCommittish, opts.DateParser, opts.AllowPromisorFetch)
			if rErr != nil {
				return SwitchResult{}, rErr
			}
			cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), objRes.ID)
			if cErr != nil {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     "detach-commit",
					Subject:   destSpelling,
					Reason:    "destination does not peel to a commit",
					Cause:     cErr,
				}
			}
			targetCommitID = cm.ID()
		}

	default:
		dest, dErr := expandPreviousBranchSpelling(ctx, target, opts.Target.spelling)
		if dErr != nil {
			return SwitchResult{}, dErr
		}
		headLabel := target.headRefName().String()
		destSpelling = cmp.Or(dest, headLabel)

		// 1. Check existing local branch `refs/heads/<dest>`.
		candLocal := dest
		if after, ok := strings.CutPrefix(dest, "refs/heads/"); ok {
			candLocal = after
		}
		foundLocal := false
		if candRef, nErr := reference.NewName("refs/heads/" + candLocal); nErr == nil && refpolicy.IsValidRefName(candRef.String()) {
			if res, rErr := reference.Resolve(ctx, wt.References(), candRef); rErr == nil && !res.Unborn && res.ID.IsSet() {
				cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), res.ID)
				if cErr == nil {
					foundLocal = true
					targetBranch = candRef
					targetBranchShort = candLocal
					targetCommitID = cm.ID()
					destSpelling = candLocal
				}
			}
		}

		// Also check if `dest` is checked out in another worktree.
		if foundLocal && target.worktrees != nil {
			atts, aErr := target.worktrees.WorktreeAttachments(ctx)
			if aErr != nil {
				return SwitchResult{}, aErr
			}
			for _, att := range atts {
				if !att.Detached && att.CheckedOutBranch == targetBranch && att.WorktreeID != wt.ID() {
					return SwitchResult{}, &PreconditionFailedError{
						Operation: "Switch",
						Check:     "not-checked-out-elsewhere",
						Subject:   targetBranch.String(),
						Observed:  att.WorktreeID,
						Reason:    fmt.Sprintf("branch %q is already checked out in worktree %q", targetBranchShort, att.WorktreeID),
					}
				}
			}
		}

		// 2. Remote-tracking DWIM guess.
		if !foundLocal && effGuess && !strings.HasPrefix(dest, "refs/") && refpolicy.IsValidRefName("refs/heads/"+candLocal) {
			var candRemotes []string
			var candRefs []reference.Name
			var candCommits []object.ID
			if target.cfg != nil {
				gInfo, gErr := target.cfg.GuessCheckoutRemoteBranches(ctx, candLocal, wt.Format())
				if gErr != nil {
					return SwitchResult{}, gErr
				}
				for _, cand := range gInfo.Candidates {
					res, rErr := reference.Resolve(ctx, wt.References(), cand.TrackingRef)
					if rErr != nil || res.Unborn || !res.ID.IsSet() {
						continue
					}
					cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), res.ID)
					if cErr != nil {
						continue
					}
					candRemotes = append(candRemotes, cand.RemoteName)
					candRefs = append(candRefs, cand.TrackingRef)
					candCommits = append(candCommits, cm.ID())
				}
			} else if candLocal != "HEAD" {
				var scanner reference.Scanner
				if sc, ok := wt.References().(reference.Scanner); ok && sc != nil {
					scanner = sc
				} else if sc, ok := reference.UnwrapAs[reference.Scanner](wt.References()); ok && sc != nil {
					scanner = sc
				}
				if scanner != nil {
					type rawCand struct {
						rem string
						ref reference.Name
						cid object.ID
					}
					var found []rawCand
					seenRem := make(map[string]bool)
					if sErr := scanner.Each(ctx, "refs/remotes/", func(ent reference.Ref) error {
						rest, ok := strings.CutPrefix(ent.Name, "refs/remotes/")
						if !ok {
							return nil
						}
						rem, branchPart, ok := strings.Cut(rest, "/")
						if !ok || rem == "" || branchPart != candLocal || seenRem[rem] {
							return nil
						}
						rn, nErr := reference.NewName(ent.Name)
						if nErr != nil {
							return nil
						}
						res, rErr := reference.Resolve(ctx, wt.References(), rn)
						if rErr != nil || res.Unborn || !res.ID.IsSet() {
							return nil
						}
						cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), res.ID)
						if cErr != nil {
							return nil
						}
						seenRem[rem] = true
						found = append(found, rawCand{rem: rem, ref: rn, cid: cm.ID()})
						return nil
					}); sErr != nil {
						return SwitchResult{}, sErr
					}
					slices.SortFunc(found, func(a, b rawCand) int {
						return strings.Compare(a.rem, b.rem)
					})
					for _, fc := range found {
						candRemotes = append(candRemotes, fc.rem)
						candRefs = append(candRefs, fc.ref)
						candCommits = append(candCommits, fc.cid)
					}
				}
			}
			if len(candRefs) > 1 && effDefaultRemote != "" {
				idx := slices.Index(candRemotes, effDefaultRemote)
				if idx >= 0 {
					candRemotes = []string{candRemotes[idx]}
					candRefs = []reference.Name{candRefs[idx]}
					candCommits = []object.ID{candCommits[idx]}
				}
			}
			if len(candRefs) > 1 {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     "guess-unambiguous",
					Subject:   candLocal,
					Observed:  strings.Join(candRemotes, ","),
					Reason:    fmt.Sprintf("%q matched multiple remote-tracking branches (%s)", candLocal, strings.Join(candRemotes, ", ")),
				}
			}
			if len(candRefs) == 1 {
				foundLocal = true
				isCreate = true
				targetBranch = reference.MustNewName("refs/heads/" + candLocal)
				targetBranchShort = candLocal
				targetCommitID = candCommits[0]
				destSpelling = candLocal
				guessedRemote = candRemotes[0]
				guessedTrackRef = candRefs[0]
				startSpecForTrack = candRefs[0].String()
				realStartRef = candRefs[0]
				shouldPlanTrack = opts.Track != porcrefs.TrackNone
				requireDirectTrack = opts.Track == porcrefs.TrackDefault
			}
		}

		// 3. Non-branch revision fallback (`SwitchCheckoutMode` permits implicit
		// detach; `SwitchBranchMode` requires explicit `SwitchDetach`).
		if !foundLocal {
			objRes, rErr := resolveSingleRevision(ctx, target, "Switch", "Target", dest, revision.HintCommittish, opts.DateParser, opts.AllowPromisorFetch)
			if rErr != nil {
				return SwitchResult{}, rErr
			}
			cm, cErr := peelObjectIDToCommit(ctx, wt.Objects(), objRes.ID)
			if cErr != nil {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     "destination-commit",
					Subject:   destSpelling,
					Reason:    "destination does not peel to a commit",
					Cause:     cErr,
				}
			}
			if opts.Mode == SwitchBranchMode {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     "explicit-detach-required",
					Subject:   destSpelling,
					Observed:  cm.ID().String(),
					Reason:    fmt.Sprintf("a branch is expected, got commit %q (use SwitchDetach to detach HEAD)", destSpelling),
				}
			}
			isDetach = true
			targetCommitID = cm.ID()
		}
	}

	// Plan and validate branch tracking BEFORE mutating HEAD or worktree files.
	var trackPlan porcrefs.PlannedBranchTracking
	if shouldPlanTrack && targetBranchShort != "" {
		refsTgt, rErr := target.refsTarget()
		if rErr != nil {
			return SwitchResult{}, rErr
		}
		var pErr error
		trackPlan, pErr = porcrefs.PlanBranchTracking(
			ctx,
			refsTgt,
			"Switch",
			targetBranchShort,
			startSpecForTrack,
			realStartRef,
			ambiguousStartRef,
			opts.Track,
			opts.AutoMerge,
			opts.AutoRebase,
			requireDirectTrack,
		)
		if pErr != nil {
			var preErr *porcrefs.PreconditionFailedError
			if errors.As(pErr, &preErr) && preErr != nil {
				return SwitchResult{}, &PreconditionFailedError{
					Operation: "Switch",
					Check:     preErr.Check,
					Subject:   preErr.Subject,
					Observed:  preErr.Observed,
					Reason:    preErr.Reason,
					Cause:     pErr,
				}
			}
			var optErr *porcrefs.InvalidOptionsError
			if errors.As(pErr, &optErr) && optErr != nil {
				return SwitchResult{}, &InvalidOptionsError{
					Operation: "Switch",
					Option:    optErr.Option,
					Value:     optErr.Value,
					Reason:    optErr.Reason,
					Cause:     pErr,
				}
			}
			return SwitchResult{}, pErr
		}
	}

	var cfgStore ConfigStore
	if trackPlan.Apply && !trackPlan.SelfSkip && target.cfg != nil {
		var capErr error
		cfgStore, capErr = target.requireConfigStore("Switch")
		if capErr != nil {
			return SwitchResult{
				GuessedRemote:      guessedRemote,
				GuessedTrackingRef: guessedTrackRef,
				ProposedTracking: &settings.ProposedBranchTracking{
					Branch:    targetBranchShort,
					Remote:    trackPlan.RemoteName,
					MergeRefs: slices.Clone(trackPlan.MergeRefs),
					Rebase:    trackPlan.SetRebase,
					Applied:   false,
				},
			}, capErr
		}
	}

	swOpts := worktree.DefaultSwitchOptions()
	swOpts.TargetBranch = targetBranch
	if isDetach || isCreate || isForceCreate {
		swOpts.TargetCommit = targetCommitID
	}
	swOpts.CreateBranch = isCreate
	swOpts.ForceCreateBranch = isForceCreate
	swOpts.Detach = isDetach
	swOpts.Orphan = isOrphan
	swOpts.DestinationSpelling = destSpelling
	swOpts.Committer = opt.Of(committer)
	swOpts.HistoryMessage = opts.HistoryMessageOverride
	swOpts.Checkout.Sparse = opts.Sparse
	swOpts.Checkout.Filter = opts.Filter
	swOpts.Checkout.ReadOnly = opts.ReadOnly
	swOpts.Checkout.PathValidator = opts.PathValidator
	swOpts.Checkout.Ignore = target.checkoutIgnore()
	swOpts.Checkout.AllowOverwriteIgnored = opts.OverwriteIgnore
	swOpts.Checkout.LockWaitBound = opts.LockWaitBound
	if isOrphan && orphanTree != nil {
		swOpts.Checkout.TargetTree = orphanTree
	}
	if opts.LocalChanges == LocalChangesDiscard {
		swOpts.Checkout.Mode = worktree.CheckoutReset
	}

	alreadyOnSameBranch := !isCreate && !isForceCreate && !isOrphan && !isDetach && !curDetached && curBranch == targetBranch && !curUnborn && curCommitID == targetCommitID

	// Execute switch (falling back to autostash merge when LocalChangesMerge is
	// enabled and ordinary two-tree switch refuses with CheckoutConflictError).
	swRes, swErr := wt.Switch(ctx, swOpts)
	if swErr != nil && opts.LocalChanges == LocalChangesMerge {
		var confErr *worktree.CheckoutConflictError
		if errors.As(swErr, &confErr) {
			swOpts.Autostash = true
			swRes, swErr = wt.Switch(ctx, swOpts)
		}
	}
	if swErr != nil {
		return SwitchResult{}, swErr
	}

	out := SwitchResult{
		OldHead:            swRes.OldHead,
		HadOldHead:         swRes.HadOldHead,
		NewHead:            swRes.NewHead,
		OldBranch:          curBranch,
		NewBranch:          targetBranch,
		GuessedRemote:      guessedRemote,
		GuessedTrackingRef: guessedTrackRef,
		SwitchReport:       swRes,
		AutostashID:        swRes.AutostashID,
	}
	if isDetach {
		out.DetachedCommitID = targetCommitID
	}

	recordCompletedStep(ctx, opts.Events, &out.Steps, "Switch", "switch-worktree", destSpelling)

	if swRes.AutostashConflicted {
		out.Stopped = true
		out.Outcome = SwitchOutcomeStoppedAutostashConflict
		out.AutostashStackOrdinal = 0
		out.HasAutostashStackEntry = swRes.AutostashID.IsSet()
		if curIdx, iErr := wt.Index(ctx); iErr == nil && curIdx != nil {
			out.ConflictedPaths = curIdx.ConflictedPaths()
		}
		emitNotice(
			ctx,
			opts.Events,
			&out.Notices,
			"Switch",
			"autostash-apply",
			destSpelling,
			fmt.Sprintf("autostash restoration stopped with conflicts; saved as stash@{0} (%s)", swRes.AutostashID),
		)
		return out, nil
	}

	switch {
	case isOrphan:
		out.Outcome = SwitchOutcomeUnborn
	case isDetach:
		out.Outcome = SwitchOutcomeDetached
	case isCreate || isForceCreate:
		out.Outcome = SwitchOutcomeCreatedAndSwitched
	case alreadyOnSameBranch:
		out.Outcome = SwitchOutcomeAlreadyOnBranch
	default:
		out.Outcome = SwitchOutcomeSwitched
	}

	// Capture local changes retained across the switch.
	if stRep, stErr := wt.Status(ctx, worktree.DefaultStatusOptions()); stErr == nil {
		for _, it := range stRep.Staged {
			out.RetainedLocalPaths = append(out.RetainedLocalPaths, it.Path)
		}
		for _, it := range stRep.Unstaged {
			if !slices.Contains(out.RetainedLocalPaths, it.Path) {
				out.RetainedLocalPaths = append(out.RetainedLocalPaths, it.Path)
			}
		}
		slices.Sort(out.RetainedLocalPaths)
	}

	// Apply preflight-planned tracking config via `Target.Config`.
	if trackPlan.SelfSkip {
		emitNotice(
			ctx,
			opts.Events,
			&out.Notices,
			"Switch",
			"tracking",
			targetBranch.String(),
			fmt.Sprintf("not setting branch %q as its own upstream", targetBranchShort),
		)
	} else if trackPlan.Apply {
		prop := &settings.ProposedBranchTracking{
			Branch:    targetBranchShort,
			Remote:    trackPlan.RemoteName,
			MergeRefs: slices.Clone(trackPlan.MergeRefs),
			Rebase:    trackPlan.SetRebase,
		}
		out.ProposedTracking = prop
		if target.cfg != nil {
			if cfgStore == nil {
				var capErr error
				cfgStore, capErr = target.requireConfigStore("Switch")
				if capErr != nil {
					return out, &PhaseFailureError{
						Operation: "Switch",
						Phase:     "set-tracking-config",
						Steps:     slices.Clone(out.Steps),
						Notices:   slices.Clone(out.Notices),
						Cause:     capErr,
					}
				}
			}
			if cErr := cfgStore.SetBranchTracking(ctx, settings.SetBranchTrackingRequest{
				Branch:     targetBranchShort,
				RemoteName: trackPlan.RemoteName,
				MergeRefs:  slices.Clone(trackPlan.MergeRefs),
				SetRebase:  trackPlan.SetRebase,
				WaitBound:  opts.LockWaitBound,
			}); cErr != nil {
				return out, &PhaseFailureError{
					Operation: "Switch",
					Phase:     "set-tracking-config",
					Steps:     slices.Clone(out.Steps),
					Notices:   slices.Clone(out.Notices),
					Cause:     cErr,
				}
			}
			prop.Applied = true
			mergeStrs := make([]string, len(trackPlan.MergeRefs))
			for i, mr := range trackPlan.MergeRefs {
				mergeStrs[i] = mr.String()
			}
			out.Tracking = porcrefs.TrackingSetupReport{
				Configured: true,
				Remote:     trackPlan.RemoteName,
				MergeRefs:  mergeStrs,
				Rebase:     trackPlan.SetRebase,
			}
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Switch", "set-tracking-config", targetBranchShort)
		}
	}

	if effRecurseSub && target.submodules != nil {
		uOpts := porcsub.DefaultUpdateOptions()
		uOpts.Recursive = true
		uOpts.Committer = committer
		subRes, sErr := porcsub.Update(ctx, *target.submodules, uOpts)
		if sErr != nil {
			return out, &PhaseFailureError{
				Operation: "Switch",
				Phase:     "recurse-submodules",
				Steps:     slices.Clone(out.Steps),
				Notices:   slices.Clone(out.Notices),
				Cause:     sErr,
			}
		}
		out.SubmoduleResult = &subRes
		recordCompletedStep(ctx, opts.Events, &out.Steps, "Switch", "recurse-submodules", destSpelling)
	}

	return out, nil
}
