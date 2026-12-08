package worktree

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

// ResetOptions configures whole-repository [Reset].
type ResetOptions struct {
	Mode                   worktree.ResetMode
	Target                 string
	TargetRef              reference.Name
	TargetCommitID         object.ID
	RefreshIndex           bool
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

// DefaultResetOptions returns default [ResetOptions] (`worktree.ResetMixed`).
func DefaultResetOptions() ResetOptions {
	return ResetOptions{
		Mode: worktree.ResetMixed,
	}
}

// ResetResult reports the structured outcome of whole-repository [Reset].
type ResetResult struct {
	Mode              worktree.ResetMode
	OldCommitID       object.ID
	TargetCommitID    object.ID
	UnbornEmptyTarget bool
	OrigHeadDeleted   bool
	OrigHeadSetTo     object.ID
	Checkout          worktree.CheckoutResult
	RefreshReport     *worktree.RefreshReport
	WithdrawnStateOps []worktree.OperationKind
	RetainedStateOps  []worktree.OperationKind
	CleanupError      error
	Notices           []string
	Steps             []StepRecord
}

func activeOperationKinds(summary worktree.OperationSummary) []worktree.OperationKind {
	return slices.Clone(summary.Kinds)
}

func (t Target) requirePersister(op string) (object.Persister, error) {
	objs := t.effectiveObjects()
	if objs == nil {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "target",
			Reason:    "target has no configured object.Reader",
		}
	}
	if p, ok := objs.(object.Persister); ok && p != nil {
		return p, nil
	}
	if p, ok := object.UnwrapAs[object.Persister](objs); ok && p != nil {
		return p, nil
	}
	return nil, &object.CapabilityUnavailableError{
		Capability: "object.Persister",
		Subject:    op,
	}
}

// Reset performs a whole-repository `soft`, `mixed`, `hard`, `merge`, or `keep`
// reset, planning and enforcing admission checks before moving `HEAD` or
// `ORIG_HEAD`, and withdrawing active merge/sequencer state on every reset
// mode.
func Reset(ctx context.Context, target Target, opts ResetOptions) (ResetResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in Reset is misuse")
	}
	if err := target.validateHeadRef("Reset"); err != nil {
		return ResetResult{}, err
	}
	if !opts.Mode.Valid() {
		return ResetResult{}, &InvalidOptionsError{
			Operation: "Reset",
			Option:    "Mode",
			Value:     fmt.Sprintf("%d", opts.Mode),
			Reason:    "unknown ResetMode",
		}
	}
	if opts.LockWaitBound < 0 {
		return ResetResult{}, &InvalidOptionsError{
			Operation: "Reset",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	targetSources := 0
	if opts.Target != "" {
		targetSources++
	}
	if !opts.TargetRef.IsZero() {
		targetSources++
	}
	if opts.TargetCommitID.IsSet() {
		targetSources++
	}
	if targetSources > 1 {
		return ResetResult{}, &InvalidOptionsError{
			Operation: "Reset",
			Option:    "Target",
			Reason:    "at most one of Target, TargetRef, or TargetCommitID may be set",
		}
	}
	if !opts.TargetRef.IsZero() {
		if _, rErr := reference.NewName(opts.TargetRef.String()); rErr != nil {
			return ResetResult{}, &InvalidOptionsError{
				Operation: "Reset",
				Option:    "TargetRef",
				Value:     opts.TargetRef.String(),
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
	}
	if opts.TargetCommitID.IsSet() && opts.TargetCommitID.IsNull() {
		return ResetResult{}, &InvalidOptionsError{
			Operation: "Reset",
			Option:    "TargetCommitID",
			Value:     opts.TargetCommitID.String(),
			Reason:    "TargetCommitID must not be null",
		}
	}
	if err := validateWorktreeCommitterInputs("Reset", opts.Committer, opts.IdentityResolver, opts.Clock); err != nil {
		return ResetResult{}, err
	}
	if target.wt == nil {
		return resetSoftStores(ctx, target, opts)
	}
	needWS := opts.Mode == worktree.ResetHard || opts.Mode == worktree.ResetMerge || opts.Mode == worktree.ResetKeep || opts.RefreshIndex
	wt, err := target.requireWorktree("Reset", needWS, true)
	if err != nil {
		return ResetResult{}, err
	}
	if opts.TargetCommitID.IsSet() && opts.TargetCommitID.Format() != wt.Format() {
		return ResetResult{}, &object.FormatMismatchError{Expected: wt.Format(), Actual: opts.TargetCommitID.Format()}
	}
	if err := ctx.Err(); err != nil {
		return ResetResult{}, err
	}
	committer, err := resolveReflogCommitter(ctx, "Reset", opts.Committer, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return ResetResult{}, err
	}

	_, _, unborn, curCommitID, _, err := inspectHeadState(ctx, target)
	if err != nil {
		return ResetResult{}, err
	}

	// Inspect index conflicts and active operation state upfront for admission
	// checks and state-withdrawal reporting.
	curIdx, err := wt.Index(ctx)
	if err != nil {
		return ResetResult{}, err
	}
	var conflicted []string
	if curIdx != nil {
		conflicted = curIdx.ConflictedPaths()
	}
	beforeSummary, err := wt.OperationState(ctx)
	if err != nil {
		return ResetResult{}, err
	}
	beforeOps := activeOperationKinds(beforeSummary)
	hasMergeHead := slices.Contains(beforeOps, worktree.OpMerge)

	if opts.Mode == worktree.ResetSoft || opts.Mode == worktree.ResetKeep {
		if len(conflicted) > 0 {
			return ResetResult{}, &PreconditionFailedError{
				Operation: "Reset",
				Check:     "index-merged",
				Paths:     slices.Clone(conflicted),
				Reason:    fmt.Sprintf("cannot do a %s reset with unmerged index entries", resetModeLabel(opts.Mode)),
			}
		}
		if hasMergeHead {
			return ResetResult{}, &PreconditionFailedError{
				Operation: "Reset",
				Check:     "no-merge-head",
				Reason:    fmt.Sprintf("cannot do a %s reset in the middle of a merge", resetModeLabel(opts.Mode)),
			}
		}
	}
	if opts.Mode == worktree.ResetKeep && unborn {
		return ResetResult{}, &PreconditionFailedError{
			Operation: "Reset",
			Check:     "head-born",
			Reason:    "cannot do a keep reset on an unborn HEAD",
		}
	}

	out := ResetResult{
		Mode:        opts.Mode,
		OldCommitID: curCommitID,
	}

	// Unborn HEAD with no explicit commit target resets against the empty tree
	// while leaving HEAD and ORIG_HEAD untouched.
	headName := target.headRefName()
	headNameStr := headName.String()
	explicitTargetGiven := opts.TargetCommitID.IsSet() ||
		(!opts.TargetRef.IsZero() && opts.TargetRef != headName) ||
		(opts.Target != "" && opts.Target != "HEAD" && opts.Target != headNameStr)
	if unborn && !explicitTargetGiven {
		out.UnbornEmptyTarget = true
		if opts.Mode != worktree.ResetSoft {
			coMode := worktree.CheckoutReset
			skipWT := opts.Mode == worktree.ResetMixed
			if opts.Mode == worktree.ResetMerge {
				coMode = worktree.CheckoutMergeUpdate
			}
			coRes, cErr := wt.Checkout(ctx, worktree.CheckoutOptions{
				Mode:               coMode,
				TargetEmpty:        true,
				AllowInProgress:    true,
				SkipWorktreeUpdate: skipWT,
				Sparse:             opts.Sparse,
				Filter:             opts.Filter,
				Ignore:             target.checkoutIgnore(),
				ReadOnly:           opts.ReadOnly,
				PathValidator:      opts.PathValidator,
				LockWaitBound:      opts.LockWaitBound,
			})
			if cErr != nil {
				return out, cErr
			}
			out.Checkout = coRes
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Reset", "reset-empty-tree", resetModeLabel(opts.Mode))
		}
		finalizeResetCleanupAndRefresh(ctx, wt, opts, beforeOps, &out)
		if out.CleanupError != nil {
			return out, &PhaseFailureError{
				Operation: "Reset",
				Phase:     "quit-operation-state",
				Steps:     slices.Clone(out.Steps),
				Notices:   slices.Clone(out.Notices),
				Cause:     out.CleanupError,
			}
		}
		return out, nil
	}

	var targetCommitID object.ID
	var targetLabel string
	switch {
	case opts.TargetCommitID.IsSet():
		if opts.TargetCommitID.Format() != wt.Format() {
			return out, &object.FormatMismatchError{Expected: wt.Format(), Actual: opts.TargetCommitID.Format()}
		}
		cm, pErr := peelObjectIDToCommit(ctx, wt.Objects(), opts.TargetCommitID)
		if pErr != nil {
			return out, &PreconditionFailedError{
				Operation: "Reset",
				Check:     "target-commit",
				Subject:   opts.TargetCommitID.String(),
				Reason:    "target does not peel to a commit",
				Cause:     pErr,
			}
		}
		targetCommitID = cm.ID()
		targetLabel = targetCommitID.String()
	case !opts.TargetRef.IsZero():
		res, rErr := reference.Resolve(ctx, wt.References(), opts.TargetRef)
		if rErr != nil || res.Unborn || !res.ID.IsSet() {
			return out, &PreconditionFailedError{
				Operation: "Reset",
				Check:     "TargetRef",
				Subject:   opts.TargetRef.String(),
				Reason:    fmt.Sprintf("target reference %q does not resolve to a commit", opts.TargetRef),
				Cause:     rErr,
			}
		}
		cm, pErr := peelObjectIDToCommit(ctx, wt.Objects(), res.ID)
		if pErr != nil {
			return out, &PreconditionFailedError{
				Operation: "Reset",
				Check:     "target-commit",
				Subject:   opts.TargetRef.String(),
				Reason:    "target reference does not peel to a commit",
				Cause:     pErr,
			}
		}
		targetCommitID = cm.ID()
		targetLabel = opts.TargetRef.String()
	default:
		targetLabel = cmp.Or(opts.Target, headNameStr)
		spec := opts.Target
		if spec == headNameStr {
			spec = ""
		}
		objRes, rErr := resolveSingleRevision(ctx, target, "Reset", "Target", spec, revision.HintCommittish, opts.DateParser, opts.AllowPromisorFetch)
		if rErr != nil {
			return out, rErr
		}
		cm, pErr := peelObjectIDToCommit(ctx, wt.Objects(), objRes.ID)
		if pErr != nil {
			return out, &PreconditionFailedError{
				Operation: "Reset",
				Check:     "target-commit",
				Subject:   targetLabel,
				Reason:    "target does not peel to a commit",
				Cause:     pErr,
			}
		}
		targetCommitID = cm.ID()
	}
	out.TargetCommitID = targetCommitID

	msg := opts.HistoryMessageOverride
	if msg == "" {
		msg = "reset: moving to " + targetLabel
	}

	coOpts := worktree.DefaultCheckoutOptions()
	coOpts.Sparse = opts.Sparse
	coOpts.Filter = opts.Filter
	coOpts.Ignore = target.checkoutIgnore()
	coOpts.ReadOnly = opts.ReadOnly
	coOpts.PathValidator = opts.PathValidator
	coOpts.LockWaitBound = opts.LockWaitBound

	coRes, err := wt.Reset(ctx, worktree.ResetOptions{
		Mode:           opts.Mode,
		TargetCommit:   targetCommitID,
		Committer:      opt.Of(committer),
		HistoryMessage: msg,
		Checkout:       coOpts,
	})
	if err != nil {
		return out, err
	}
	out.Checkout = coRes
	if curCommitID.IsSet() {
		out.OrigHeadSetTo = curCommitID
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "Reset", "reset-worktree", targetCommitID.String())

	// When previous HEAD was unborn, delete any pre-existing ORIG_HEAD.
	if unborn {
		origName := reference.MustNewName("ORIG_HEAD")
		if _, lErr := wt.References().Lookup(ctx, origName); lErr == nil {
			delCtx := reflog.WithLogMetadata(worktree.WithOwnUpdate(ctx, wt), committer, msg)
			if _, dErr := wt.References().Update(delCtx, reference.Batch{
				Updates: []reference.Update{{
					Name:    origName,
					Old:     reference.ExpectAny(),
					New:     reference.Delete(),
					NoDeref: true,
				}},
			}); dErr != nil {
				return out, &PhaseFailureError{
					Operation: "Reset",
					Phase:     "delete-orig-head",
					Steps:     slices.Clone(out.Steps),
					Cause:     dErr,
				}
			}
			out.OrigHeadDeleted = true
			recordCompletedStep(ctx, opts.Events, &out.Steps, "Reset", "delete-orig-head", "ORIG_HEAD")
		}
	}

	finalizeResetCleanupAndRefresh(ctx, wt, opts, beforeOps, &out)
	if out.CleanupError != nil {
		return out, &PhaseFailureError{
			Operation: "Reset",
			Phase:     "quit-operation-state",
			Steps:     slices.Clone(out.Steps),
			Notices:   slices.Clone(out.Notices),
			Cause:     out.CleanupError,
		}
	}
	return out, nil
}

func resetSoftStores(ctx context.Context, target Target, opts ResetOptions) (ResetResult, error) {
	if !target.format.Valid() || target.objs == nil {
		return ResetResult{}, &InvalidOptionsError{
			Operation: "Reset",
			Option:    "target",
			Reason:    "target must be constructed from ForWorktree or ForStores",
		}
	}
	if err := target.checkWorkspaceFormat(); err != nil {
		return ResetResult{}, err
	}
	if opts.Mode != worktree.ResetSoft || opts.RefreshIndex {
		return ResetResult{}, &InvalidOptionsError{
			Operation: "Reset",
			Option:    "target",
			Reason:    "non-soft or index-refreshing Reset requires ForWorktree",
		}
	}
	if target.refs == nil {
		return ResetResult{}, &InvalidOptionsError{
			Operation: "Reset",
			Option:    "target",
			Reason:    "Reset requires a non-nil reference.Reader",
		}
	}
	var refUpdater reference.Updater
	if u, ok := target.refs.(reference.Updater); ok && u != nil {
		refUpdater = u
	} else if u, ok := reference.UnwrapAs[reference.Updater](target.refs); ok && u != nil {
		refUpdater = u
	}
	if refUpdater == nil {
		return ResetResult{}, &object.CapabilityUnavailableError{
			Capability: "reference.Updater",
			Subject:    "Reset",
		}
	}
	if opts.TargetCommitID.IsSet() && opts.TargetCommitID.Format() != target.Format() {
		return ResetResult{}, &object.FormatMismatchError{Expected: target.Format(), Actual: opts.TargetCommitID.Format()}
	}
	if err := ctx.Err(); err != nil {
		return ResetResult{}, err
	}
	committer, err := resolveReflogCommitter(ctx, "Reset", opts.Committer, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return ResetResult{}, err
	}

	headBranch, detached, unborn, curCommitID, _, err := inspectHeadState(ctx, target)
	if err != nil {
		return ResetResult{}, err
	}

	if target.idx != nil {
		snap, iErr := target.idx.ReadIndex(ctx)
		if iErr != nil {
			return ResetResult{}, iErr
		}
		if snap.Index != nil {
			if conflicted := snap.Index.ConflictedPaths(); len(conflicted) > 0 {
				return ResetResult{}, &PreconditionFailedError{
					Operation: "Reset",
					Check:     "index-merged",
					Paths:     slices.Clone(conflicted),
					Reason:    "cannot do a soft reset with unmerged index entries",
				}
			}
		}
	}

	var beforeOps []worktree.OperationKind
	if target.state != nil {
		beforeSummary, sErr := worktree.ReadStateSource(ctx, target.state, target.refs, target.Format())
		if sErr != nil {
			return ResetResult{}, sErr
		}
		beforeOps = activeOperationKinds(beforeSummary)
	} else if _, mErr := target.refs.Lookup(ctx, reference.MustNewName("MERGE_HEAD")); mErr == nil {
		beforeOps = []worktree.OperationKind{worktree.OpMerge}
	}
	if slices.Contains(beforeOps, worktree.OpMerge) {
		return ResetResult{}, &PreconditionFailedError{
			Operation: "Reset",
			Check:     "no-merge-head",
			Reason:    "cannot do a soft reset in the middle of a merge",
		}
	}

	out := ResetResult{
		Mode:        opts.Mode,
		OldCommitID: curCommitID,
	}

	headName := target.headRefName()
	headNameStr := headName.String()
	explicitTargetGiven := opts.TargetCommitID.IsSet() ||
		(!opts.TargetRef.IsZero() && opts.TargetRef != headName) ||
		(opts.Target != "" && opts.Target != "HEAD" && opts.Target != headNameStr)
	if unborn && !explicitTargetGiven {
		out.UnbornEmptyTarget = true
		finalizeStoreSoftResetCleanup(ctx, target, refUpdater, opts, beforeOps, &out)
		if out.CleanupError != nil {
			return out, &PhaseFailureError{
				Operation: "Reset",
				Phase:     "quit-operation-state",
				Steps:     slices.Clone(out.Steps),
				Notices:   slices.Clone(out.Notices),
				Cause:     out.CleanupError,
			}
		}
		return out, nil
	}

	var targetCommitID object.ID
	var targetLabel string
	switch {
	case opts.TargetCommitID.IsSet():
		if opts.TargetCommitID.Format() != target.Format() {
			return out, &object.FormatMismatchError{Expected: target.Format(), Actual: opts.TargetCommitID.Format()}
		}
		cm, pErr := peelObjectIDToCommit(ctx, target.objs, opts.TargetCommitID)
		if pErr != nil {
			return out, &PreconditionFailedError{
				Operation: "Reset",
				Check:     "target-commit",
				Subject:   opts.TargetCommitID.String(),
				Reason:    "target does not peel to a commit",
				Cause:     pErr,
			}
		}
		targetCommitID = cm.ID()
		targetLabel = targetCommitID.String()
	case !opts.TargetRef.IsZero():
		res, rErr := reference.Resolve(ctx, target.refs, opts.TargetRef)
		if rErr != nil || res.Unborn || !res.ID.IsSet() {
			return out, &PreconditionFailedError{
				Operation: "Reset",
				Check:     "TargetRef",
				Subject:   opts.TargetRef.String(),
				Reason:    fmt.Sprintf("target reference %q does not resolve to a commit", opts.TargetRef),
				Cause:     rErr,
			}
		}
		cm, pErr := peelObjectIDToCommit(ctx, target.objs, res.ID)
		if pErr != nil {
			return out, &PreconditionFailedError{
				Operation: "Reset",
				Check:     "target-commit",
				Subject:   opts.TargetRef.String(),
				Reason:    "target reference does not peel to a commit",
				Cause:     pErr,
			}
		}
		targetCommitID = cm.ID()
		targetLabel = opts.TargetRef.String()
	default:
		targetLabel = cmp.Or(opts.Target, headNameStr)
		spec := opts.Target
		if spec == headNameStr {
			spec = ""
		}
		objRes, rErr := resolveSingleRevision(ctx, target, "Reset", "Target", spec, revision.HintCommittish, opts.DateParser, opts.AllowPromisorFetch)
		if rErr != nil {
			return out, rErr
		}
		cm, pErr := peelObjectIDToCommit(ctx, target.objs, objRes.ID)
		if pErr != nil {
			return out, &PreconditionFailedError{
				Operation: "Reset",
				Check:     "target-commit",
				Subject:   targetLabel,
				Reason:    "target does not peel to a commit",
				Cause:     pErr,
			}
		}
		targetCommitID = cm.ID()
	}
	out.TargetCommitID = targetCommitID

	msg := cmp.Or(opts.HistoryMessageOverride, "reset: moving to "+targetLabel)
	var lockTimeout opt.Val[time.Duration]
	if opts.LockWaitBound > 0 {
		lockTimeout = opt.Of(opts.LockWaitBound)
	}

	headRef := target.headRefName()
	origName := reference.MustNewName("ORIG_HEAD")
	_, origExistsErr := target.refs.Lookup(ctx, origName)
	origExists := origExistsErr == nil

	var headOldExp reference.Expectation
	if !detached && !headBranch.IsZero() {
		if bVal, bErr := target.refs.Lookup(ctx, headBranch); bErr == nil {
			headOldExp = reference.ExpectValue(bVal)
		} else if errors.Is(bErr, reference.ErrNotExist) {
			headOldExp = reference.ExpectNoRef()
		} else {
			return out, bErr
		}
	} else {
		if hVal, hErr := target.refs.Lookup(ctx, headRef); hErr == nil {
			headOldExp = reference.ExpectValue(hVal)
		} else if errors.Is(hErr, reference.ErrNotExist) {
			headOldExp = reference.ExpectNoRef()
		} else {
			return out, hErr
		}
	}

	if bu, hasBU := reference.UnwrapAs[reflog.BatchUpdater](target.refs); hasBU {
		logIn := opt.Of(reflog.Input{Committer: committer, Message: msg})
		var bUpdates []reflog.BatchUpdate
		if !unborn && curCommitID.IsSet() {
			bUpdates = append(bUpdates, reflog.BatchUpdate{
				Name:    origName,
				Old:     reference.ExpectAny(),
				New:     reference.SetDirect(curCommitID),
				NoDeref: true,
				Log:     logIn,
			})
		} else if unborn && origExists {
			bUpdates = append(bUpdates, reflog.BatchUpdate{
				Name:    origName,
				Old:     reference.ExpectAny(),
				New:     reference.Delete(),
				NoDeref: true,
			})
		}
		noDeref := detached || headBranch.IsZero()
		bUpdates = append(bUpdates, reflog.BatchUpdate{
			Name:    headRef,
			Old:     headOldExp,
			New:     reference.SetDirect(targetCommitID),
			NoDeref: noDeref,
			Log:     logIn,
		})
		if _, uErr := bu.UpdateWithLog(reflog.WithLogMetadata(ctx, committer, msg), reflog.Batch{
			Updates:     bUpdates,
			LockTimeout: lockTimeout,
		}); uErr != nil {
			return out, uErr
		}
	} else {
		var rUpdates []reference.Update
		if !unborn && curCommitID.IsSet() {
			rUpdates = append(rUpdates, reference.Update{
				Name:    origName,
				Old:     reference.ExpectAny(),
				New:     reference.SetDirect(curCommitID),
				NoDeref: true,
			})
		} else if unborn && origExists {
			rUpdates = append(rUpdates, reference.Update{
				Name:    origName,
				Old:     reference.ExpectAny(),
				New:     reference.Delete(),
				NoDeref: true,
			})
		}
		updTarget := headRef
		if !detached && !headBranch.IsZero() {
			updTarget = headBranch
		}
		rUpdates = append(rUpdates, reference.Update{
			Name:    updTarget,
			Old:     headOldExp,
			New:     reference.SetDirect(targetCommitID),
			NoDeref: true,
		})
		if _, uErr := refUpdater.Update(reflog.WithLogMetadata(ctx, committer, msg), reference.Batch{
			Updates:     rUpdates,
			LockTimeout: lockTimeout,
		}); uErr != nil {
			return out, uErr
		}
	}

	if !unborn && curCommitID.IsSet() {
		out.OrigHeadSetTo = curCommitID
	} else if unborn && origExists {
		out.OrigHeadDeleted = true
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "Reset", "reset-worktree", targetCommitID.String())

	finalizeStoreSoftResetCleanup(ctx, target, refUpdater, opts, beforeOps, &out)
	if out.CleanupError != nil {
		return out, &PhaseFailureError{
			Operation: "Reset",
			Phase:     "quit-operation-state",
			Steps:     slices.Clone(out.Steps),
			Notices:   slices.Clone(out.Notices),
			Cause:     out.CleanupError,
		}
	}
	return out, nil
}

func finalizeStoreSoftResetCleanup(
	ctx context.Context,
	target Target,
	refUpdater reference.Updater,
	opts ResetOptions,
	beforeOps []worktree.OperationKind,
	out *ResetResult,
) {
	if stStore, ok := target.state.(worktree.StateStore); ok && stStore != nil {
		tree, closer, oErr := stStore.OpenWritableStateTree(ctx)
		if oErr != nil {
			out.CleanupError = oErr
			return
		}
		for _, f := range []string{"MERGE_MSG", "MERGE_MODE", "SQUASH_MSG"} {
			_ = tree.RemoveFile(ctx, f)
		}
		_ = tree.RemoveDirAll(ctx, "sequencer")
		if closer != nil {
			_ = closer.Close()
		}
	}
	var delUpdates []reference.Update
	for _, rootName := range []string{"CHERRY_PICK_HEAD", "REVERT_HEAD", "AUTO_MERGE"} {
		rn := reference.MustNewName(rootName)
		if _, lErr := target.refs.Lookup(ctx, rn); lErr == nil {
			delUpdates = append(delUpdates, reference.Update{
				Name:    rn,
				Old:     reference.ExpectAny(),
				New:     reference.Delete(),
				NoDeref: true,
			})
		}
	}
	if len(delUpdates) > 0 {
		var lockTimeout opt.Val[time.Duration]
		if opts.LockWaitBound > 0 {
			lockTimeout = opt.Of(opts.LockWaitBound)
		}
		if _, dErr := refUpdater.Update(ctx, reference.Batch{
			Updates:     delUpdates,
			LockTimeout: lockTimeout,
		}); dErr != nil {
			out.CleanupError = dErr
			return
		}
	}
	var afterOps []worktree.OperationKind
	if target.state != nil {
		if afterSummary, sErr := worktree.ReadStateSource(ctx, target.state, target.refs, target.Format()); sErr == nil {
			afterOps = activeOperationKinds(afterSummary)
		}
	}
	out.RetainedStateOps = afterOps
	for _, op := range beforeOps {
		if !slices.Contains(afterOps, op) {
			out.WithdrawnStateOps = append(out.WithdrawnStateOps, op)
		}
	}
	if len(out.WithdrawnStateOps) > 0 {
		recordCompletedStep(ctx, opts.Events, &out.Steps, "Reset", "quit-operation-state", fmt.Sprintf("%d withdrawn", len(out.WithdrawnStateOps)))
	}
}

func finalizeResetCleanupAndRefresh(
	ctx context.Context,
	wt *worktree.Worktree,
	opts ResetOptions,
	beforeOps []worktree.OperationKind,
	out *ResetResult,
) {
	// Ensure `QuitAll` runs for EVERY whole reset (including `ResetSoft` and unborn
	// empty-tree reset).
	if qErr := wt.QuitAll(ctx, worktree.QuitOptions{LockWaitBound: opts.LockWaitBound}); qErr != nil {
		out.CleanupError = qErr
		return
	}
	afterSummary, _ := wt.OperationState(ctx)
	afterOps := activeOperationKinds(afterSummary)
	out.RetainedStateOps = afterOps
	for _, op := range beforeOps {
		if !slices.Contains(afterOps, op) {
			out.WithdrawnStateOps = append(out.WithdrawnStateOps, op)
		}
	}
	if len(out.WithdrawnStateOps) > 0 {
		recordCompletedStep(ctx, opts.Events, &out.Steps, "Reset", "quit-operation-state", fmt.Sprintf("%d withdrawn", len(out.WithdrawnStateOps)))
	}
	if opts.RefreshIndex && wt.Workspace() != nil {
		if rep, rErr := wt.RefreshIndexDetail(ctx, worktree.DefaultRefreshOptions()); rErr == nil {
			out.RefreshReport = &rep
			if len(rep.Mutation.Updated) > 0 {
				recordCompletedStep(ctx, opts.Events, &out.Steps, "Reset", "refresh-index", fmt.Sprintf("%d entries", len(rep.Mutation.Updated)))
			}
		}
	}
}

func resetModeLabel(m worktree.ResetMode) string {
	switch m {
	case worktree.ResetSoft:
		return "soft"
	case worktree.ResetMixed:
		return "mixed"
	case worktree.ResetHard:
		return "hard"
	case worktree.ResetMerge:
		return "merge"
	case worktree.ResetKeep:
		return "keep"
	default:
		return "reset"
	}
}

// ResetPathsOptions configures path-scoped index [ResetPaths].
type ResetPathsOptions struct {
	Source             string
	SourceTree         object.Tree
	IntentToAdd        bool
	CommandPrefix      string
	Pathspecs          []string
	Selector           diff.Selector
	GlobCompiler       pattern.GlobCompiler
	Attrs              attr.Reader
	DateParser         revparse.DateParser
	AllowPromisorFetch bool
	LockWaitBound      time.Duration
	Events             EventSink
}

// DefaultResetPathsOptions returns default [ResetPathsOptions].
func DefaultResetPathsOptions() ResetPathsOptions {
	return ResetPathsOptions{}
}

// ResetPathsResult reports the outcome of [ResetPaths].
type ResetPathsResult struct {
	Mutations        index.MutationResult
	IntentToAddPaths []string
	Unchanged        bool
	Notices          []string
	Steps            []StepRecord
}

// ResetPaths resets index entries matched by `Pathspecs` / `Selector` to their
// entries in the resolved source tree (`HEAD` or empty tree by default) without
// moving `HEAD`, `ORIG_HEAD`, or worktree files, optionally retaining removed
// entries as `intent-to-add`.
func ResetPaths(ctx context.Context, target Target, opts ResetPathsOptions) (ResetPathsResult, error) {
	if ctx == nil {
		panic("porcelain/worktree: nil context.Context in ResetPaths is misuse")
	}
	if err := target.validateHeadRef("ResetPaths"); err != nil {
		return ResetPathsResult{}, err
	}
	var wt *worktree.Worktree
	var idxStore index.Store
	if target.wt != nil {
		var err error
		wt, err = target.requireWorktree("ResetPaths", false, true)
		if err != nil {
			return ResetPathsResult{}, err
		}
	} else {
		if !target.format.Valid() || target.objs == nil {
			return ResetPathsResult{}, &InvalidOptionsError{
				Operation: "ResetPaths",
				Option:    "target",
				Reason:    "target must be constructed from ForWorktree or ForStores",
			}
		}
		if err := target.checkWorkspaceFormat(); err != nil {
			return ResetPathsResult{}, err
		}
		if target.idx == nil {
			return ResetPathsResult{}, &InvalidOptionsError{
				Operation: "ResetPaths",
				Option:    "target",
				Reason:    "ResetPaths requires a non-nil index.Reader",
			}
		}
		var ok bool
		idxStore, ok = index.UnwrapAs[index.Store](target.idx)
		if !ok || idxStore == nil {
			return ResetPathsResult{}, &object.CapabilityUnavailableError{
				Capability: "index.Store",
				Subject:    "ResetPaths",
			}
		}
		if opts.SourceTree == nil && target.refs == nil {
			return ResetPathsResult{}, &InvalidOptionsError{
				Operation: "ResetPaths",
				Option:    "target",
				Reason:    "ResetPaths without SourceTree requires a non-nil reference.Reader",
			}
		}
	}
	if opts.LockWaitBound < 0 {
		return ResetPathsResult{}, &InvalidOptionsError{
			Operation: "ResetPaths",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if opts.Source != "" && opts.SourceTree != nil {
		return ResetPathsResult{}, &InvalidOptionsError{
			Operation: "ResetPaths",
			Option:    "Source",
			Reason:    "Source and SourceTree cannot both be set",
		}
	}
	effFmt := target.Format()
	if opts.SourceTree != nil && opts.SourceTree.Format() != effFmt {
		return ResetPathsResult{}, &object.FormatMismatchError{Expected: effFmt, Actual: opts.SourceTree.Format()}
	}
	sel, _, err := compilePathspecs(ctx, "ResetPaths", opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs)
	if err != nil {
		return ResetPathsResult{}, err
	}
	if sel == nil && len(opts.Pathspecs) == 0 {
		return ResetPathsResult{}, &InvalidOptionsError{
			Operation: "ResetPaths",
			Option:    "Pathspecs",
			Reason:    "ResetPaths requires at least one pathspec or a non-nil Selector",
		}
	}
	if err := ctx.Err(); err != nil {
		return ResetPathsResult{}, err
	}

	effObjs := target.effectiveObjects()

	var srcTree object.Tree
	if opts.SourceTree != nil {
		srcTree = object.BindReader(opts.SourceTree, effObjs).(object.Tree)
	} else if opts.Source == "" || opts.Source == "HEAD" || opts.Source == target.headRefName().String() {
		_, _, unborn, _, ht, hErr := inspectHeadState(ctx, target)
		if hErr != nil {
			return ResetPathsResult{}, hErr
		}
		if !unborn {
			srcTree = ht
		}
	} else {
		objRes, rErr := resolveSingleRevision(ctx, target, "ResetPaths", "Source", opts.Source, revision.HintTreeish, opts.DateParser, opts.AllowPromisorFetch)
		if rErr != nil {
			return ResetPathsResult{}, rErr
		}
		tr, tErr := peelObjectIDToTree(ctx, effObjs, objRes.ID)
		if tErr != nil {
			return ResetPathsResult{}, &PreconditionFailedError{
				Operation: "ResetPaths",
				Check:     "source-tree",
				Subject:   opts.Source,
				Reason:    "source does not peel to a tree",
				Cause:     tErr,
			}
		}
		srcTree = tr
	}

	var mut index.MutationResult
	var persister object.Persister
	if wt != nil {
		mut, err = wt.ResetPaths(ctx, srcTree, sel, opts.LockWaitBound)
		if err != nil {
			return ResetPathsResult{}, err
		}
		if opts.IntentToAdd && len(mut.Removed) > 0 {
			persister, err = target.requirePersister("ResetPaths")
			if err != nil {
				return ResetPathsResult{}, err
			}
		}
	} else {
		lease, lErr := idxStore.LockIndex(ctx, opts.LockWaitBound)
		if lErr != nil {
			return ResetPathsResult{}, lErr
		}
		committed := false
		defer func() {
			if !committed {
				_ = lease.Rollback()
			}
		}()
		workIdx := index.New(effFmt)
		if snap := lease.Snapshot(); snap.Index != nil {
			workIdx = snap.Index.Clone()
		}
		var firstSelErr error
		var matchFn func(path string) bool
		if sel != nil {
			matchFn = func(path string) bool {
				if firstSelErr != nil {
					return false
				}
				m, sErr := sel.Select(ctx, diff.SelectInput{
					Path:  path,
					Kind:  diff.SubjectRegular,
					Shape: diff.ShapeFilesOnly,
				})
				if sErr != nil {
					firstSelErr = sErr
					return false
				}
				return m.Select
			}
		}
		mut, err = workIdx.ResetPaths(ctx, srcTree, matchFn)
		if firstSelErr != nil {
			return ResetPathsResult{}, firstSelErr
		}
		if err != nil {
			return ResetPathsResult{}, err
		}
		if opts.IntentToAdd && len(mut.Removed) > 0 {
			persister, err = target.requirePersister("ResetPaths")
			if err != nil {
				return ResetPathsResult{}, err
			}
		}
		if len(mut.Added) > 0 || len(mut.Updated) > 0 || len(mut.Removed) > 0 {
			if _, cErr := lease.Commit(ctx, workIdx); cErr != nil {
				return ResetPathsResult{}, cErr
			}
			committed = true
		}
	}

	out := ResetPathsResult{
		Mutations: mut,
		Unchanged: len(mut.Added) == 0 && len(mut.Updated) == 0 && len(mut.Removed) == 0,
	}
	if !out.Unchanged {
		recordCompletedStep(ctx, opts.Events, &out.Steps, "ResetPaths", "reset-index-paths", fmt.Sprintf("%d changed", len(mut.Added)+len(mut.Updated)+len(mut.Removed)))
	}

	// When IntentToAdd (`-N`) is requested, re-add entries removed because they
	// were absent from the source tree as empty-blob `FlagIntentToAdd` entries.
	if opts.IntentToAdd && len(mut.Removed) > 0 {
		emptyBlob, bErr := object.NewBlob(ctx, effFmt, object.NewBytesContent(nil))
		if bErr != nil {
			return out, bErr
		}
		if pErr := persister.Persist(ctx, emptyBlob); pErr != nil {
			return out, &PhaseFailureError{
				Operation: "ResetPaths",
				Phase:     "persist-empty-blob",
				Steps:     slices.Clone(out.Steps),
				Cause:     pErr,
			}
		}
		itaEntries := make([]index.Entry, 0, len(mut.Removed))
		for _, p := range mut.Removed {
			itaEntries = append(itaEntries, index.Entry{
				Path:  p,
				Mode:  object.ModeRegular,
				ID:    emptyBlob.ID(),
				Stage: index.StageMerged,
				Flags: index.Flags{IntentToAdd: true},
			})
		}
		if wt != nil {
			if _, sErr := wt.SetEntries(ctx, itaEntries, worktree.DirectSetOptions{LockWaitBound: opts.LockWaitBound}); sErr != nil {
				return out, &PhaseFailureError{
					Operation: "ResetPaths",
					Phase:     "retain-intent-to-add",
					Steps:     slices.Clone(out.Steps),
					Cause:     sErr,
				}
			}
		} else {
			lease, lErr := idxStore.LockIndex(ctx, opts.LockWaitBound)
			if lErr != nil {
				return out, &PhaseFailureError{
					Operation: "ResetPaths",
					Phase:     "retain-intent-to-add",
					Steps:     slices.Clone(out.Steps),
					Cause:     lErr,
				}
			}
			workIdx := index.New(effFmt)
			if snap := lease.Snapshot(); snap.Index != nil {
				workIdx = snap.Index.Clone()
			}
			for _, ent := range itaEntries {
				if sErr := workIdx.Set(ent); sErr != nil {
					_ = lease.Rollback()
					return out, &PhaseFailureError{
						Operation: "ResetPaths",
						Phase:     "retain-intent-to-add",
						Steps:     slices.Clone(out.Steps),
						Cause:     sErr,
					}
				}
			}
			if _, cErr := lease.Commit(ctx, workIdx); cErr != nil {
				_ = lease.Rollback()
				return out, &PhaseFailureError{
					Operation: "ResetPaths",
					Phase:     "retain-intent-to-add",
					Steps:     slices.Clone(out.Steps),
					Cause:     cErr,
				}
			}
		}
		out.IntentToAddPaths = slices.Clone(mut.Removed)
		out.Unchanged = false
		recordCompletedStep(ctx, opts.Events, &out.Steps, "ResetPaths", "retain-intent-to-add", fmt.Sprintf("%d paths", len(itaEntries)))
	}

	return out, nil
}
