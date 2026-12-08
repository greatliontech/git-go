package refs

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/worktree"
)

// TransferBranchOptions configures [RenameBranch] or [CopyBranch].
type TransferBranchOptions struct {
	Source                 string
	SourceRef              reference.Name
	Destination            string
	DestinationRef         reference.Name
	Force                  bool
	Committer              *merge.Actor
	IdentityResolver       merge.IdentityResolver
	Clock                  object.Clock
	HistoryMessageOverride string
	LockWaitBound          time.Duration
	Events                 EventSink
}

// DefaultTransferBranchOptions returns default [TransferBranchOptions].
func DefaultTransferBranchOptions() TransferBranchOptions {
	return TransferBranchOptions{}
}

// TransferBranchResult reports the outcome of [RenameBranch] or [CopyBranch].
type TransferBranchResult struct {
	SourceRef             reference.Name
	DestinationRef        reference.Name
	Source                string
	Destination           string
	Copy                  bool
	Unborn                bool
	Unchanged             bool
	CommitID              object.ID
	HeadRetargeted        bool
	ConfigSectionUpdated  bool
	CapturedRemote        string
	CapturedMerges        []string
	CapturedRebase        string
	TransferHistoryResult *reflog.Result
	UnbornHeadBatchResult *reference.BatchResult
	Notices               []string
	Steps                 []StepRecord
}

// RenameBranch renames a local branch (or retargets an unborn attached `HEAD`
// branch) and renames any `[branch "<Source>"]` configuration section.
func RenameBranch(ctx context.Context, target Target, opts TransferBranchOptions) (TransferBranchResult, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in RenameBranch is misuse")
	}
	return transferBranch(ctx, target, opts, false)
}

// CopyBranch copies an existing local branch together with its reflog history
// and copies any `[branch "<Source>"]` configuration section.
func CopyBranch(ctx context.Context, target Target, opts TransferBranchOptions) (TransferBranchResult, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in CopyBranch is misuse")
	}
	return transferBranch(ctx, target, opts, true)
}

func transferBranch(
	ctx context.Context,
	target Target,
	opts TransferBranchOptions,
	isCopy bool,
) (TransferBranchResult, error) {
	op := "RenameBranch"
	if isCopy {
		op = "CopyBranch"
	}
	refStore, err := target.requireRefStore(op)
	if err != nil {
		return TransferBranchResult{}, err
	}
	cfgStore, err := target.requireConfigStore(op)
	if err != nil {
		return TransferBranchResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return TransferBranchResult{}, &InvalidOptionsError{
			Operation: op,
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	dstShort, dstRef, _, err := validateLocalBranchInput(op, "Destination", "DestinationRef", opts.Destination, opts.DestinationRef, false)
	if err != nil {
		return TransferBranchResult{}, err
	}
	srcShortOpt, srcRefOpt, hasSrc, err := validateLocalBranchInput(op, "Source", "SourceRef", opts.Source, opts.SourceRef, true)
	if err != nil {
		return TransferBranchResult{}, err
	}
	if err := validateRefCommitterInputs(op, opts.Committer, opts.IdentityResolver, opts.Clock); err != nil {
		return TransferBranchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TransferBranchResult{}, err
	}
	committer, err := resolveReflogCommitter(ctx, op, opts.Committer, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return TransferBranchResult{}, err
	}

	// Inspect own HEAD state first so default Source resolution and unborn-HEAD
	// admission use the exact observed HEAD value.
	headName := target.headRefName()
	headVal, headExists, err := inspectDirectOrMissingRef(ctx, refStore, headName)
	if err != nil {
		return TransferBranchResult{}, err
	}
	var currentAttachedBranch reference.Name
	if headExists && headVal.IsSymbolic() && strings.HasPrefix(headVal.Target().String(), "refs/heads/") {
		currentAttachedBranch = headVal.Target()
	}

	var srcShort string
	var srcRef reference.Name
	if hasSrc {
		srcShort = srcShortOpt
		srcRef = srcRefOpt
	} else {
		if currentAttachedBranch.IsZero() {
			return TransferBranchResult{}, &PreconditionFailedError{
				Operation: op,
				Check:     "current-branch",
				Subject:   headName.String(),
				Reason:    fmt.Sprintf("%s is not attached to a local branch; explicit Source is required", headName),
			}
		}
		srcRef = currentAttachedBranch
		srcShort = strings.TrimPrefix(srcRef.String(), "refs/heads/")
	}

	srcVal, srcExists, err := inspectDirectOrMissingRef(ctx, refStore, srcRef)
	if err != nil {
		return TransferBranchResult{}, err
	}
	dstVal, dstExists, err := inspectDirectOrMissingRef(ctx, refStore, dstRef)
	if err != nil {
		return TransferBranchResult{}, err
	}

	out := TransferBranchResult{
		SourceRef:      srcRef,
		DestinationRef: dstRef,
		Source:         srcShort,
		Destination:    dstShort,
		Copy:           isCopy,
	}

	if target.Config() != nil {
		info, cErr := target.Config().LookupBranchTracking(ctx, srcShort, target.Format(), target.References())
		if cErr != nil {
			return out, cErr
		}
		out.CapturedRemote = info.RemoteName
		out.CapturedMerges = mergeRefStrings(info.MergeRefs)
		out.CapturedRebase = formatRebaseInfo(info)
	}

	isOwnHeadBranch := !currentAttachedBranch.IsZero() && currentAttachedBranch == srcRef

	// Same-name rename/copy (`main -> main`): refused unless Force is set, in
	// which case it succeeds unchanged without mutating refs or config.
	if srcRef == dstRef {
		if !srcExists && (isCopy || !isOwnHeadBranch) {
			return out, &PreconditionFailedError{
				Operation: op,
				Check:     "source-exists",
				Subject:   srcRef.String(),
				Reason:    fmt.Sprintf("branch %q does not exist", srcShort),
			}
		}
		if !opts.Force {
			return out, &PreconditionFailedError{
				Operation: op,
				Check:     "destination-absent",
				Subject:   dstRef.String(),
				Reason:    fmt.Sprintf("branch %q already exists", dstShort),
			}
		}
		out.Unchanged = true
		out.Unborn = !srcExists
		if srcExists && srcVal.IsDirect() {
			out.CommitID = srcVal.TargetID()
		}
		return out, nil
	}

	// Check multi-worktree checked-out protection:
	// - Destination cannot be checked out in ANY worktree.
	// - On rename, Source cannot be checked out in another worktree, and an own
	//   worktree rename requires an attached `Target.Worktree`.
	atts, aErr := target.effectiveWorktreeAttachments(ctx)
	if aErr != nil {
		return out, aErr
	}
	ownWTID := ""
	hasOwnWT := target.Worktree() != nil
	if hasOwnWT {
		ownWTID = target.Worktree().ID()
	}
	for _, att := range atts {
		if att.Detached || att.CheckedOutBranch.IsZero() {
			continue
		}
		if att.CheckedOutBranch == dstRef {
			return out, &PreconditionFailedError{
				Operation: op,
				Check:     "destination-not-checked-out",
				Subject:   dstRef.String(),
				Observed:  att.WorktreeID,
				Reason:    fmt.Sprintf("destination branch %q is checked out in worktree %q", dstShort, att.WorktreeID),
			}
		}
		if !isCopy && att.CheckedOutBranch == srcRef {
			if !hasOwnWT || att.WorktreeID != ownWTID {
				return out, &PreconditionFailedError{
					Operation: op,
					Check:     "source-not-checked-out-elsewhere",
					Subject:   srcRef.String(),
					Observed:  att.WorktreeID,
					Reason:    fmt.Sprintf("branch %q is checked out in worktree %q", srcShort, att.WorktreeID),
				}
			}
		}
	}

	// Unborn branch handling.
	if !srcExists {
		if isCopy {
			return out, &PreconditionFailedError{
				Operation: op,
				Check:     "source-exists",
				Subject:   srcRef.String(),
				Reason:    fmt.Sprintf("cannot copy unborn or non-existent branch %q", srcShort),
			}
		}
		if !isOwnHeadBranch {
			return out, &PreconditionFailedError{
				Operation: op,
				Check:     "source-exists",
				Subject:   srcRef.String(),
				Reason:    fmt.Sprintf("branch %q does not exist", srcShort),
			}
		}
		if target.Worktree() == nil {
			return out, &PreconditionFailedError{
				Operation: op,
				Check:     "own-worktree-required",
				Subject:   srcRef.String(),
				Reason:    "renaming an attached branch requires Target.Worktree()",
			}
		}
		if dstExists && !opts.Force {
			return out, &PreconditionFailedError{
				Operation: op,
				Check:     "destination-absent",
				Subject:   dstRef.String(),
				Reason:    fmt.Sprintf("branch %q already exists", dstShort),
				Cause:     &reference.AlreadyExistsError{Name: dstRef, Found: dstVal},
			}
		}
		out.Unborn = true
		if dstExists && dstVal.IsDirect() {
			out.CommitID = dstVal.TargetID()
		}

		updCtx := worktree.WithOwnUpdate(ctx, target.Worktree())
		bRes, uErr := refStore.Update(updCtx, reference.Batch{
			Updates: []reference.Update{{
				Name:    headName,
				Old:     reference.ExpectTarget(srcRef),
				New:     reference.SetSymbolic(dstRef),
				NoDeref: true,
			}},
			LockTimeout: effectiveLockTimeout(opts.LockWaitBound),
		})
		if uErr != nil {
			return out, uErr
		}
		out.UnbornHeadBatchResult = &bRes
		out.HeadRetargeted = true
		recordCompletedStep(ctx, opts.Events, &out.Steps, op, "retarget-unborn-head", dstRef.String())

		if cfgStore != nil {
			renamed, cErr := cfgStore.RenameBranchSection(ctx, srcShort, dstShort, opts.LockWaitBound)
			if cErr != nil {
				return out, &PhaseFailureError{
					Operation: op,
					Phase:     "rename-branch-config",
					Steps:     slices.Clone(out.Steps),
					Notices:   slices.Clone(out.Notices),
					Cause:     cErr,
				}
			}
			out.ConfigSectionUpdated = renamed
			if renamed {
				recordCompletedStep(ctx, opts.Events, &out.Steps, op, "rename-branch-config", dstShort)
			}
		}
		return out, nil
	}

	if dstExists && !opts.Force {
		return out, &PreconditionFailedError{
			Operation: op,
			Check:     "destination-absent",
			Subject:   dstRef.String(),
			Reason:    fmt.Sprintf("branch %q already exists", dstShort),
			Cause:     &reference.AlreadyExistsError{Name: dstRef, Found: dstVal},
		}
	}
	if !isCopy && isOwnHeadBranch && target.Worktree() == nil {
		return out, &PreconditionFailedError{
			Operation: op,
			Check:     "own-worktree-required",
			Subject:   srcRef.String(),
			Reason:    "renaming the checked-out branch requires Target.Worktree()",
		}
	}

	transferrer, ok := reference.UnwrapAs[reflog.Transferrer](refStore)
	if !ok {
		return out, &object.CapabilityUnavailableError{
			Capability: "reflog.Transferrer",
			Subject:    op,
		}
	}

	// Capture source history existence and ordered entries.
	var expHist reflog.Expectation
	rawView := reference.RawView(refStore)
	if rawView == nil {
		rawView = refStore
	}
	if lr, hasLR := reference.UnwrapAs[reflog.Reader](rawView); hasLR {
		var hasLog bool
		var entries []reflog.Entry
		if lc, hasLC := reference.UnwrapAs[reflog.Checker](rawView); hasLC {
			var hErr error
			hasLog, hErr = lc.HasHistory(ctx, srcRef)
			if hErr != nil {
				return out, hErr
			}
			if hasLog {
				var rErr error
				entries, rErr = lr.History(ctx, srcRef)
				if rErr != nil {
					return out, rErr
				}
			}
		} else {
			var rErr error
			entries, rErr = lr.History(ctx, srcRef)
			if rErr != nil {
				return out, rErr
			}
			hasLog = len(entries) > 0
		}
		expHist = reflog.ExpectState(hasLog, entries)
	}

	oldDstExp := reference.ExpectNoRef()
	if dstExists {
		oldDstExp = reference.ExpectValue(dstVal)
	}

	msg := opts.HistoryMessageOverride
	if msg == "" {
		if isCopy {
			msg = fmt.Sprintf("Branch: copied %s to %s", srcRef, dstRef)
		} else {
			msg = fmt.Sprintf("Branch: renamed %s to %s", srcRef, dstRef)
		}
	}

	trReq := reflog.TransferRequest{
		Source:                srcRef,
		Destination:           dstRef,
		Copy:                  isCopy,
		OldSource:             reference.ExpectValue(srcVal),
		OldDestination:        oldDstExp,
		ExpectedSourceHistory: expHist,
		Committer:             committer,
		Message:               msg,
		LockTimeout:           effectiveLockTimeout(opts.LockWaitBound),
	}

	trCtx := ctx
	if !isCopy && isOwnHeadBranch && target.Worktree() != nil {
		trCtx = worktree.WithOwnUpdate(trCtx, target.Worktree())
		trReq.RetargetSymref = opt.Of(headName)
	} else {
		trReq.RetargetSymref = opt.Of(reference.Name{})
	}

	trRes, err := transferrer.TransferHistory(trCtx, trReq)
	if err != nil {
		return out, err
	}
	out.TransferHistoryResult = &trRes
	if srcVal.IsDirect() {
		out.CommitID = srcVal.TargetID()
	}
	if !isCopy && isOwnHeadBranch {
		out.HeadRetargeted = true
	}
	phaseName := "rename-branch"
	if isCopy {
		phaseName = "copy-branch"
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, op, phaseName, dstRef.String())

	if cfgStore != nil {
		if isCopy {
			copied, cErr := cfgStore.CopyBranchSection(ctx, srcShort, dstShort, opts.LockWaitBound)
			if cErr != nil {
				return out, &PhaseFailureError{
					Operation: op,
					Phase:     "copy-branch-config",
					Steps:     slices.Clone(out.Steps),
					Notices:   slices.Clone(out.Notices),
					Cause:     cErr,
				}
			}
			out.ConfigSectionUpdated = copied
			if copied {
				recordCompletedStep(ctx, opts.Events, &out.Steps, op, "copy-branch-config", dstShort)
			}
		} else {
			renamed, cErr := cfgStore.RenameBranchSection(ctx, srcShort, dstShort, opts.LockWaitBound)
			if cErr != nil {
				return out, &PhaseFailureError{
					Operation: op,
					Phase:     "rename-branch-config",
					Steps:     slices.Clone(out.Steps),
					Notices:   slices.Clone(out.Notices),
					Cause:     cErr,
				}
			}
			out.ConfigSectionUpdated = renamed
			if renamed {
				recordCompletedStep(ctx, opts.Events, &out.Steps, op, "rename-branch-config", dstShort)
			}
		}
	}

	return out, nil
}
