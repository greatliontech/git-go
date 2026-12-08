package stash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

// ApplyOutcome classifies the completed or stopped state of [Apply], [Pop], and
// [Branch].
type ApplyOutcome uint8

const (
	applyOutcomeInvalid ApplyOutcome = iota
	// ApplyOutcomeClean indicates the stash entry applied cleanly without conflicts.
	ApplyOutcomeClean
	// ApplyOutcomeStoppedConflict indicates application stopped with unresolved merge conflicts.
	ApplyOutcomeStoppedConflict
	// ApplyOutcomeStoppedIncomplete indicates application stopped before completion without dropping the stash.
	ApplyOutcomeStoppedIncomplete
)

// Valid reports whether o is a defined [ApplyOutcome].
func (o ApplyOutcome) Valid() bool {
	return o >= ApplyOutcomeClean && o <= ApplyOutcomeStoppedIncomplete
}

// String returns the canonical name of o.
func (o ApplyOutcome) String() string {
	switch o {
	case ApplyOutcomeClean:
		return "clean"
	case ApplyOutcomeStoppedConflict:
		return "stopped-conflict"
	case ApplyOutcomeStoppedIncomplete:
		return "stopped-incomplete"
	default:
		return fmt.Sprintf("ApplyOutcome(%d)", uint8(o))
	}
}

// ApplyOptions configures [Apply] and [Pop].
type ApplyOptions struct {
	Selector         Selector
	RestoreIndex     bool
	OursLabel        string
	TheirsLabel      string
	BaseLabel        string
	Merge            merge.TreeOptions
	Filter           worktree.Filter
	Ignore           worktree.Ignore
	ReadOnly         worktree.ReadOnlyRule
	PathValidator    index.EntryValidator
	UseStatCache     bool
	Stat             index.StatOptions
	ConflictRecorder worktree.ConflictRecorder
	AutoUpdateRerere bool
	DateParser       revparse.DateParser
	LockWaitBound    time.Duration
	Events           EventSink
}

// DefaultApplyOptions returns default [ApplyOptions] initialized with
// [worktree.DefaultApplyStashOptions].
func DefaultApplyOptions() ApplyOptions {
	d := worktree.DefaultApplyStashOptions()
	return ApplyOptions{
		Merge:        d.Merge,
		UseStatCache: d.UseStatCache,
		Stat:         d.Stat,
	}
}

// ApplyResult reports the structured outcome of [Apply] or [Pop].
type ApplyResult struct {
	Outcome    ApplyOutcome
	Stopped    bool
	Selection  ResolvedSelection
	Apply      worktree.ApplyStashResult
	Dropped    bool
	DropResult *DropResult
	Notices    []string
	Steps      []StepRecord
}

// Apply applies the stash entry selected by `opts.Selector` (defaulting to
// `stash@{0}`) onto `target.Worktree` without moving `HEAD` or dropping the
// stack entry.
func Apply(ctx context.Context, target Target, opts ApplyOptions) (ApplyResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Apply is misuse")
	}
	return executeApplyOrPop(ctx, "Apply", target, opts, false)
}

// Pop applies a retained `refs/stash` stack entry and drops that exact captured
// entry ONLY after clean, complete application (retaining the entry on
// conflict, incomplete untracked restoration, or drop failure).
func Pop(ctx context.Context, target Target, opts ApplyOptions) (ApplyResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Pop is misuse")
	}
	return executeApplyOrPop(ctx, "Pop", target, opts, true)
}

func executeApplyOrPop(ctx context.Context, op string, target Target, opts ApplyOptions, dropOnClean bool) (ApplyResult, error) {
	wt, err := target.requireWorktree(op)
	if err != nil {
		return ApplyResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return ApplyResult{}, &InvalidOptionsError{
			Operation: op,
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if err := validateSelector(op, target.format, opts.Selector); err != nil {
		return ApplyResult{}, err
	}
	if dropOnClean {
		if _, ok := reference.UnwrapAs[reflog.Deleter](target.refs); !ok {
			return ApplyResult{}, &object.CapabilityUnavailableError{
				Capability: "reflog.Deleter",
				Subject:    op,
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return ApplyResult{}, err
	}

	// Capture selection & full stack expectations BEFORE applying so concurrent
	// stack changes fail with `HistorySelectionChangedError` rather than dropping a
	// different ordinal.
	sel, err := resolveSelection(ctx, target, op, opts.Selector, opts.DateParser)
	if err != nil {
		return ApplyResult{}, err
	}
	if dropOnClean && !sel.OnStack {
		return ApplyResult{}, &PreconditionFailedError{
			Operation: op,
			Check:     "stack-position-required",
			Subject:   sel.CommitID.String(),
			Reason:    fmt.Sprintf("%s requires a retained refs/stash stack position, not an arbitrary commit", op),
		}
	}

	apRes, err := wt.ApplyStash(ctx, worktree.ApplyStashOptions{
		StashID:          sel.CommitID,
		RestoreIndex:     opts.RestoreIndex,
		OursLabel:        opts.OursLabel,
		TheirsLabel:      opts.TheirsLabel,
		BaseLabel:        opts.BaseLabel,
		Merge:            opts.Merge,
		Filter:           opts.Filter,
		Ignore:           opts.Ignore,
		ReadOnly:         opts.ReadOnly,
		PathValidator:    opts.PathValidator,
		UseStatCache:     opts.UseStatCache,
		Stat:             opts.Stat,
		ConflictRecorder: opts.ConflictRecorder,
		AutoUpdateRerere: opts.AutoUpdateRerere,
		LockWaitBound:    opts.LockWaitBound,
	})
	if err != nil {
		return ApplyResult{Selection: sel}, translateWorktreeStashErr(op, err)
	}

	out := ApplyResult{
		Selection: sel,
		Apply:     apRes,
	}
	for _, n := range apRes.Notices {
		out.Notices = append(out.Notices, formatMergeNotice(n))
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, op, "apply-stash", sel.CommitID.String())

	switch {
	case !apRes.Clean:
		out.Outcome = ApplyOutcomeStoppedConflict
		out.Stopped = true
		return out, nil
	case apRes.UntrackedIncomplete || apRes.IndexIncomplete:
		out.Outcome = ApplyOutcomeStoppedIncomplete
		out.Stopped = true
		return out, nil
	default:
		out.Outcome = ApplyOutcomeClean
	}

	if !dropOnClean {
		return out, nil
	}

	// Clean complete application -> drop captured stack entry!
	dropRes, dErr := dropResolvedStackSelection(ctx, op, target, sel, opts.LockWaitBound, opts.Events, &out.Steps)
	if dErr != nil {
		return out, &PhaseFailureError{
			Operation:     op,
			Phase:         "drop-stash",
			StashCommitID: sel.CommitID,
			StashApplied:  true,
			AppliedPaths:  slices.Concat(apRes.AppliedTracked, apRes.AppliedUntracked),
			Steps:         slices.Clone(out.Steps),
			Notices:       slices.Clone(out.Notices),
			Cause:         dErr,
		}
	}
	out.Dropped = true
	out.DropResult = &dropRes
	return out, nil
}

// DropOptions configures [Drop].
type DropOptions struct {
	Selector      Selector
	DateParser    revparse.DateParser
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultDropOptions returns default [DropOptions] (`stash@{0}`).
func DefaultDropOptions() DropOptions {
	return DropOptions{}
}

// DropResult reports the removed stack entry and resulting `refs/stash` history
// state of [Drop].
type DropResult struct {
	Selection      ResolvedSelection
	DroppedID      object.ID
	DroppedOrdinal int
	HistoryResult  reflog.Result
	RefDeleted     bool
	Notices        []string
	Steps          []StepRecord
}

func isRefStateMismatchErr(err error) bool {
	return errors.Is(err, reference.ErrWrongOldValue) ||
		errors.Is(err, reference.ErrNotExist) ||
		errors.Is(err, reference.ErrAlreadyExists) ||
		errors.Is(err, reference.ErrExpectedSymbolic)
}

func dropResolvedStackSelection(
	ctx context.Context,
	op string,
	target Target,
	sel ResolvedSelection,
	waitBound time.Duration,
	events EventSink,
	steps *[]StepRecord,
) (DropResult, error) {
	del, ok := reference.UnwrapAs[reflog.Deleter](target.refs)
	if !ok {
		return DropResult{}, &object.CapabilityUnavailableError{
			Capability: "reflog.Deleter",
			Subject:    op,
		}
	}
	updCtx := ctx
	if target.wt != nil {
		updCtx = worktree.WithOwnUpdate(updCtx, target.wt)
	}
	var lockTimeout opt.Val[time.Duration]
	if waitBound > 0 {
		lockTimeout = opt.Of(waitBound)
	}

	// Historyless/empty-log single-reference stack fallback: delete `refs/stash`
	// expecting the captured value AND captured empty history so backends never
	// synthesize a delete reflog entry and any concurrent stack mutation reports
	// `HistorySelectionChangedError`.
	if sel.ExpectedHistory.EntryCount() == 0 {
		expRef := sel.ExpectedRef
		expHist := sel.ExpectedHistory
		hRes, err := del.DeleteHistory(updCtx, reflog.DeleteRequest{
			Name:            stashRefName,
			RemoveAll:       true,
			DeleteRef:       true,
			ExpectedRef:     expRef,
			ExpectedHistory: expHist,
			LockTimeout:     lockTimeout,
		})
		if err != nil {
			if isRefStateMismatchErr(err) {
				hResCp := hRes
				err = &reflog.HistorySelectionChangedError{
					Name:           stashRefName,
					ExpectedExists: expHist.Exists(),
					ObservedExists: hRes.LogExists,
					Observed:       slices.Clone(hRes.Rewritten),
					Result:         &hResCp,
				}
			}
			return DropResult{Selection: sel, HistoryResult: hRes}, err
		}
		recordCompletedStep(ctx, events, steps, op, "drop-stash-entry", fmt.Sprintf("stash@{%d}", sel.StackOrdinal))
		return DropResult{
			Selection:      sel,
			DroppedID:      sel.CommitID,
			DroppedOrdinal: sel.StackOrdinal,
			HistoryResult:  hRes,
			RefDeleted:     !hRes.HasSourceRef,
		}, nil
	}

	expRef := sel.ExpectedRef
	expHist := sel.ExpectedHistory
	hRes, err := del.DeleteHistory(updCtx, reflog.DeleteRequest{
		Name:             stashRefName,
		Ordinals:         []int{sel.StackOrdinal},
		ExpectedRef:      expRef,
		ExpectedHistory:  expHist,
		Rewrite:          true,
		UpdateTip:        true,
		DeleteRefIfEmpty: true,
		LockTimeout:      lockTimeout,
	})
	if err != nil {
		return DropResult{Selection: sel, HistoryResult: hRes}, err
	}
	recordCompletedStep(ctx, events, steps, op, "drop-stash-entry", fmt.Sprintf("stash@{%d}", sel.StackOrdinal))
	return DropResult{
		Selection:      sel,
		DroppedID:      sel.CommitID,
		DroppedOrdinal: sel.StackOrdinal,
		HistoryResult:  hRes,
		RefDeleted:     !hRes.HasSourceRef,
	}, nil
}

// Drop deletes a single retained `refs/stash` stack entry, refusing an
// arbitrary non-stack commit operand as [ErrPreconditionFailed].
func Drop(ctx context.Context, target Target, opts DropOptions) (DropResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Drop is misuse")
	}
	if err := target.requireStores("Drop"); err != nil {
		return DropResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return DropResult{}, &InvalidOptionsError{
			Operation: "Drop",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if err := validateSelector("Drop", target.format, opts.Selector); err != nil {
		return DropResult{}, err
	}
	if _, ok := reference.UnwrapAs[reflog.Deleter](target.refs); !ok {
		return DropResult{}, &object.CapabilityUnavailableError{
			Capability: "reflog.Deleter",
			Subject:    "Drop",
		}
	}
	if err := ctx.Err(); err != nil {
		return DropResult{}, err
	}

	sel, err := resolveSelection(ctx, target, "Drop", opts.Selector, opts.DateParser)
	if err != nil {
		return DropResult{}, err
	}
	if !sel.OnStack {
		return DropResult{}, &PreconditionFailedError{
			Operation: "Drop",
			Check:     "stack-position-required",
			Subject:   sel.CommitID.String(),
			Reason:    "Drop requires a retained refs/stash stack position, not an arbitrary commit",
		}
	}

	var steps []StepRecord
	res, err := dropResolvedStackSelection(ctx, "Drop", target, sel, opts.LockWaitBound, opts.Events, &steps)
	res.Steps = steps
	return res, err
}

// ClearOptions configures [Clear].
type ClearOptions struct {
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultClearOptions returns default [ClearOptions].
func DefaultClearOptions() ClearOptions {
	return ClearOptions{}
}

// ClearResult reports the outcome of [Clear].
type ClearResult struct {
	Unchanged     bool
	RemovedIDs    []object.ID
	HistoryResult reflog.Result
	Notices       []string
	Steps         []StepRecord
}

// Clear removes the entire `refs/stash` history log and `refs/stash` reference
// under captured reference expectations, succeeding unchanged when the stack is
// already absent.
func Clear(ctx context.Context, target Target, opts ClearOptions) (ClearResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Clear is misuse")
	}
	if err := target.requireStores("Clear"); err != nil {
		return ClearResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return ClearResult{}, &InvalidOptionsError{
			Operation: "Clear",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	del, ok := reference.UnwrapAs[reflog.Deleter](target.refs)
	if !ok {
		return ClearResult{}, &object.CapabilityUnavailableError{
			Capability: "reflog.Deleter",
			Subject:    "Clear",
		}
	}
	if err := ctx.Err(); err != nil {
		return ClearResult{}, err
	}

	curVal, refExists, entries, logExists, err := readStashStackSnapshot(ctx, target)
	if err != nil {
		return ClearResult{}, err
	}
	if !refExists && !logExists && len(entries) == 0 {
		return ClearResult{Unchanged: true}, nil
	}

	var expRef reference.Expectation
	if refExists {
		expRef = reference.ExpectValue(curVal)
	} else {
		expRef = reference.ExpectNoRef()
	}
	expHist := reflog.ExpectState(logExists, entries)
	var lockTimeout opt.Val[time.Duration]
	if opts.LockWaitBound > 0 {
		lockTimeout = opt.Of(opts.LockWaitBound)
	}
	updCtx := ctx
	if target.wt != nil {
		updCtx = worktree.WithOwnUpdate(updCtx, target.wt)
	}

	hRes, err := del.DeleteHistory(updCtx, reflog.DeleteRequest{
		Name:            stashRefName,
		RemoveAll:       true,
		DeleteRef:       true,
		ExpectedRef:     expRef,
		ExpectedHistory: expHist,
		LockTimeout:     lockTimeout,
	})
	if err != nil {
		if len(entries) == 0 && isRefStateMismatchErr(err) {
			hResCp := hRes
			err = &reflog.HistorySelectionChangedError{
				Name:           stashRefName,
				ExpectedExists: expHist.Exists(),
				ObservedExists: hRes.LogExists,
				Observed:       slices.Clone(hRes.Rewritten),
				Result:         &hResCp,
			}
		}
		return ClearResult{HistoryResult: hRes}, err
	}

	var removedIDs []object.ID
	for _, e := range hRes.RemovedEntries {
		removedIDs = append(removedIDs, e.NewID)
	}
	if len(removedIDs) == 0 && refExists && curVal.IsDirect() {
		removedIDs = append(removedIDs, curVal.TargetID())
	}

	out := ClearResult{
		Unchanged:     len(removedIDs) == 0 && !refExists && !logExists,
		RemovedIDs:    removedIDs,
		HistoryResult: hRes,
	}
	if !out.Unchanged {
		recordCompletedStep(ctx, opts.Events, &out.Steps, "Clear", "clear-stash-stack", fmt.Sprintf("%d entries", len(removedIDs)))
	}
	return out, nil
}

// BranchOptions configures [Branch].
type BranchOptions struct {
	BranchName       string
	BranchRef        reference.Name
	Selector         Selector
	Committer        *merge.Actor
	IdentityResolver merge.IdentityResolver
	Clock            object.Clock
	Merge            merge.TreeOptions
	Sparse           worktree.SparseMatcher
	Filter           worktree.Filter
	Ignore           worktree.Ignore
	ReadOnly         worktree.ReadOnlyRule
	PathValidator    index.EntryValidator
	UseStatCache     bool
	Stat             index.StatOptions
	ConflictRecorder worktree.ConflictRecorder
	AutoUpdateRerere bool
	DateParser       revparse.DateParser
	LockWaitBound    time.Duration
	Events           EventSink
}

// DefaultBranchOptions returns default [BranchOptions].
func DefaultBranchOptions() BranchOptions {
	d := DefaultApplyOptions()
	return BranchOptions{
		Merge:        d.Merge,
		UseStatCache: d.UseStatCache,
		Stat:         d.Stat,
	}
}

// BranchResult reports the switch, apply, and conditional drop outcomes of
// [Branch].
type BranchResult struct {
	Outcome    ApplyOutcome
	Stopped    bool
	BranchName reference.Name
	Selection  ResolvedSelection
	Switch     porcwt.SwitchResult
	Apply      worktree.ApplyStashResult
	Dropped    bool
	DropResult *DropResult
	Notices    []string
	Steps      []StepRecord
}

// Branch creates and switches to `opts.BranchName` at the selected stash's base
// commit `H`, applies the stash with `RestoreIndex: true`, and drops the stash
// ONLY after a clean, complete application AND ONLY when `opts.Selector` named
// a live stack position.
func Branch(ctx context.Context, target Target, opts BranchOptions) (BranchResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Branch is misuse")
	}
	wt, err := target.requireWorktree("Branch")
	if err != nil {
		return BranchResult{}, err
	}
	if opts.BranchName != "" && !opts.BranchRef.IsZero() {
		return BranchResult{}, &InvalidOptionsError{
			Operation: "Branch",
			Option:    "BranchRef",
			Reason:    "BranchName and BranchRef cannot both be set",
		}
	}
	if opts.BranchName == "" && opts.BranchRef.IsZero() {
		return BranchResult{}, &InvalidOptionsError{
			Operation: "Branch",
			Option:    "BranchName",
			Reason:    "BranchName or BranchRef is required",
		}
	}
	if !opts.BranchRef.IsZero() {
		s := opts.BranchRef.String()
		short, ok := strings.CutPrefix(s, "refs/heads/")
		if !ok {
			return BranchResult{}, &InvalidOptionsError{
				Operation: "Branch",
				Option:    "BranchRef",
				Value:     s,
				Reason:    "must be a valid refs/heads/* branch reference",
			}
		}
		if _, vErr := porcwt.ValidateLocalBranchName("Branch", "BranchRef", short); vErr != nil {
			return BranchResult{}, &InvalidOptionsError{
				Operation: "Branch",
				Option:    "BranchRef",
				Value:     s,
				Reason:    "must be a valid refs/heads/* branch reference",
				Cause:     vErr,
			}
		}
	} else {
		if _, vErr := porcwt.ValidateLocalBranchName("Branch", "BranchName", opts.BranchName); vErr != nil {
			reason := vErr.Error()
			var wtInv *porcwt.InvalidOptionsError
			if errors.As(vErr, &wtInv) && wtInv != nil {
				reason = wtInv.Reason
			}
			return BranchResult{}, &InvalidOptionsError{
				Operation: "Branch",
				Option:    "BranchName",
				Value:     opts.BranchName,
				Reason:    reason,
				Cause:     vErr,
			}
		}
	}
	if err := validateSelector("Branch", target.format, opts.Selector); err != nil {
		return BranchResult{}, err
	}
	if err := validateStashIdentityHooks("Branch", opts.IdentityResolver, opts.Clock); err != nil {
		return BranchResult{}, err
	}
	if opts.Committer != nil && opts.Committer.When != nil && opts.Committer.When.Seconds < 1 {
		return BranchResult{}, &InvalidOptionsError{
			Operation: "Branch",
			Option:    "Committer.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	if opts.LockWaitBound < 0 {
		return BranchResult{}, &InvalidOptionsError{
			Operation: "Branch",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if err := ctx.Err(); err != nil {
		return BranchResult{}, err
	}

	// Capture selection & stack expectations BEFORE switching.
	sel, err := resolveSelection(ctx, target, "Branch", opts.Selector, opts.DateParser)
	if err != nil {
		return BranchResult{}, err
	}
	if sel.OnStack {
		if _, ok := reference.UnwrapAs[reflog.Deleter](target.refs); !ok {
			return BranchResult{}, &object.CapabilityUnavailableError{
				Capability: "reflog.Deleter",
				Subject:    "Branch",
			}
		}
	}
	sc, err := inspectStashCommits(ctx, "Branch", target.objs, target.format, sel.CommitID, false)
	if err != nil {
		return BranchResult{}, err
	}

	wtTarget, err := target.worktreePorcelainTarget()
	if err != nil {
		return BranchResult{}, err
	}
	reflogIdent, err := resolveStashReflogIdentity(ctx, "Branch", opts.Committer, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return BranchResult{}, err
	}

	// Phase 1: Create and switch to `opts.BranchName` / `opts.BranchRef` at `H`.
	swOpts := porcwt.SwitchOptions{
		StartPoint:    porcwt.StartAtCommit(sc.hCommit.ID()),
		Sparse:        opts.Sparse,
		Filter:        opts.Filter,
		ReadOnly:      opts.ReadOnly,
		PathValidator: opts.PathValidator,
		Committer:     merge.ActorFromIdentity(reflogIdent),
		LockWaitBound: opts.LockWaitBound,
		Events:        wtEventSinkAdapter("Branch", opts.Events),
	}
	if !opts.BranchRef.IsZero() {
		swOpts.Target = porcwt.SwitchCreateBranchRef(opts.BranchRef)
	} else {
		swOpts.Target = porcwt.SwitchCreateBranch(opts.BranchName)
	}
	swRes, swErr := porcwt.Switch(ctx, wtTarget, swOpts)
	if swErr != nil {
		var wtInv *porcwt.InvalidOptionsError
		if errors.As(swErr, &wtInv) && wtInv != nil {
			return BranchResult{Selection: sel}, &InvalidOptionsError{
				Operation: "Branch",
				Option:    wtInv.Option,
				Value:     wtInv.Value,
				Reason:    wtInv.Reason,
				Cause:     swErr,
			}
		}
		return BranchResult{Selection: sel}, swErr
	}

	out := BranchResult{
		BranchName: swRes.NewBranch,
		Selection:  sel,
		Switch:     swRes,
		Notices:    slices.Clone(swRes.Notices),
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "Branch", "switch-branch", strings.TrimPrefix(swRes.NewBranch.String(), "refs/heads/"))

	// Phase 2: Apply stash with `RestoreIndex: true`.
	apRes, apErr := wt.ApplyStash(ctx, worktree.ApplyStashOptions{
		StashID:          sel.CommitID,
		RestoreIndex:     true,
		Merge:            opts.Merge,
		Filter:           opts.Filter,
		Ignore:           opts.Ignore,
		ReadOnly:         opts.ReadOnly,
		PathValidator:    opts.PathValidator,
		UseStatCache:     opts.UseStatCache,
		Stat:             opts.Stat,
		ConflictRecorder: opts.ConflictRecorder,
		AutoUpdateRerere: opts.AutoUpdateRerere,
		LockWaitBound:    opts.LockWaitBound,
	})
	if apErr != nil {
		return out, &PhaseFailureError{
			Operation:     "Branch",
			Phase:         "apply-stash",
			StashCommitID: sel.CommitID,
			Steps:         slices.Clone(out.Steps),
			Cause:         translateWorktreeStashErr("Branch", apErr),
		}
	}
	out.Apply = apRes
	for _, n := range apRes.Notices {
		out.Notices = append(out.Notices, formatMergeNotice(n))
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "Branch", "apply-stash", sel.CommitID.String())

	switch {
	case !apRes.Clean:
		out.Outcome = ApplyOutcomeStoppedConflict
		out.Stopped = true
		return out, nil
	case apRes.UntrackedIncomplete || apRes.IndexIncomplete:
		out.Outcome = ApplyOutcomeStoppedIncomplete
		out.Stopped = true
		return out, nil
	default:
		out.Outcome = ApplyOutcomeClean
	}

	// Phase 3: Drop ONLY when `sel.OnStack` is true.
	if !sel.OnStack {
		return out, nil
	}
	dropRes, dErr := dropResolvedStackSelection(ctx, "Branch", target, sel, opts.LockWaitBound, opts.Events, &out.Steps)
	if dErr != nil {
		return out, &PhaseFailureError{
			Operation:     "Branch",
			Phase:         "drop-stash",
			StashCommitID: sel.CommitID,
			StashApplied:  true,
			AppliedPaths:  slices.Concat(apRes.AppliedTracked, apRes.AppliedUntracked),
			Steps:         slices.Clone(out.Steps),
			Cause:         dErr,
		}
	}
	out.Dropped = true
	out.DropResult = &dropRes
	return out, nil
}

func formatMergeNotice(n merge.Notice) string {
	if len(n.Paths) == 0 {
		return n.Type.String()
	}
	return fmt.Sprintf("%s: %s", n.Type, strings.Join(n.Paths, ", "))
}
