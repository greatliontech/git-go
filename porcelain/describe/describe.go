// Package describe names commits using reachable tags while optionally
// checking live worktree dirty and broken states over revision/describe.
// Dirty checks are strictly read-only and never refresh or mutate index
// entries or stat fingerprints, and all inputs are supplied through an
// explicit [Target] and typed options without reading ambient config or OS
// globals.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], and [ForStores]: build a [Target] from
//     a worktree, repository, or narrow stores.
//   - [Status] and [DefaultWorktreeOptions]: describe HEAD or a specified
//     commit on a [Target] with optional read-only dirty detection.
//   - [Worktree]: convenience entry point to describe a worktree directly.
//   - [NewWorktreeStatusProbe] and [NewIndexStatusProbe]: construct read-only
//     dirty probes for direct composition with revision/describe.
package describe

import (
	"context"
	"errors"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	revdescribe "github.com/greatliontech/git-go/revision/describe"
	"github.com/greatliontech/git-go/worktree"
)

// StatusProbeOptions configures [NewWorktreeStatusProbe] and
// [NewIndexStatusProbe] using plain scalar fields.
type StatusProbeOptions struct {
	UseStatCache     bool
	Stat             index.StatOptions
	HonorEntryFlags  bool
	SubmoduleHandler worktree.SubmoduleStatusHandler
	Filter           worktree.Filter
}

// DefaultStatusProbeOptions returns standard [StatusProbeOptions] matching
// read-only tracked status comparison without untracked or ignored traversal.
func DefaultStatusProbeOptions() StatusProbeOptions {
	return StatusProbeOptions{
		UseStatCache:    true,
		Stat:            index.DefaultStatOptions(),
		HonorEntryFlags: true,
	}
}

// WorktreeStatusProbe implements [revdescribe.StatusProbe] over a
// [*worktree.Worktree] using read-only [worktree.Worktree.Status] without
// refreshing or mutating the index or its stat fingerprints.
type WorktreeStatusProbe struct {
	wt   *worktree.Worktree
	opts StatusProbeOptions
}

var _ revdescribe.StatusProbe = (*WorktreeStatusProbe)(nil)

// NewWorktreeStatusProbe constructs a read-only [WorktreeStatusProbe] for wt.
func NewWorktreeStatusProbe(wt *worktree.Worktree, opts StatusProbeOptions) *WorktreeStatusProbe {
	return &WorktreeStatusProbe{
		wt:   wt,
		opts: opts,
	}
}

// CheckWorktreeDirty reports whether tracked staged, unstaged, or conflicted
// differences exist on p's worktree while leaving all index entries and stat
// fingerprints unchanged.
func (p *WorktreeStatusProbe) CheckWorktreeDirty(ctx context.Context) (bool, error) {
	if ctx == nil {
		panic("describe: nil context.Context in WorktreeStatusProbe.CheckWorktreeDirty is misuse")
	}
	if p == nil || p.wt == nil {
		return false, &revdescribe.InvalidOptionsError{
			Option: "Worktree",
			Reason: "nil *worktree.Worktree in WorktreeStatusProbe",
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	flt := p.opts.Filter
	if flt == nil {
		flt = p.wt.Filter()
	}
	st, err := p.wt.Status(ctx, worktree.StatusOptions{
		Untracked:             worktree.UntrackedNo,
		Ignored:               worktree.IgnoredNo,
		UseStatCache:          p.opts.UseStatCache,
		Stat:                  p.opts.Stat,
		HonorEntryFlags:       p.opts.HonorEntryFlags,
		StopAtFirstDifference: true,
		SubmoduleHandler:      p.opts.SubmoduleHandler,
		Filter:                flt,
	})
	if err != nil {
		return false, err
	}
	return len(st.Staged) > 0 || len(st.Unstaged) > 0 || len(st.Conflicts) > 0, nil
}

// IndexStatusProbe implements [revdescribe.StatusProbe] over narrow
// [object.Reader], [index.Reader], and [worktree.Workspace] capabilities via
// [worktree.CompareStatus] without requiring mutating stores.
type IndexStatusProbe struct {
	objs     object.Reader
	idx      index.Reader
	ws       worktree.Workspace
	headTree object.Tree
	opts     StatusProbeOptions
}

var _ revdescribe.StatusProbe = (*IndexStatusProbe)(nil)

// NewIndexStatusProbe constructs a read-only [IndexStatusProbe] comparing idx
// and ws against headTree (treating a nil headTree as an unborn/empty baseline
// tree).
func NewIndexStatusProbe(
	objs object.Reader,
	idx index.Reader,
	ws worktree.Workspace,
	headTree object.Tree,
	opts StatusProbeOptions,
) *IndexStatusProbe {
	return &IndexStatusProbe{
		objs:     objs,
		idx:      idx,
		ws:       ws,
		headTree: headTree,
		opts:     opts,
	}
}

// CheckWorktreeDirty reports whether tracked staged, unstaged, or conflicted
// differences exist between headTree, idx, and ws while leaving all index
// entries and stat fingerprints unchanged.
func (p *IndexStatusProbe) CheckWorktreeDirty(ctx context.Context) (bool, error) {
	if ctx == nil {
		panic("describe: nil context.Context in IndexStatusProbe.CheckWorktreeDirty is misuse")
	}
	if p == nil || p.objs == nil || p.idx == nil || p.ws == nil {
		return false, &revdescribe.InvalidOptionsError{
			Option: "StatusProbe",
			Reason: "IndexStatusProbe requires non-nil object.Reader, index.Reader, and worktree.Workspace",
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var fmtUse object.Format
	if f, ok := object.UnwrapAs[object.Formatter](p.objs); ok && f != nil && f.Format().Valid() {
		fmtUse = f.Format()
	} else if p.idx.Format().Valid() {
		fmtUse = p.idx.Format()
	} else if f, ok := worktree.UnwrapWorkspaceAs[object.Formatter](p.ws); ok && f != nil && f.Format().Valid() {
		fmtUse = f.Format()
	}
	st, err := worktree.CompareStatus(ctx, fmtUse, p.objs, p.idx, p.ws, p.headTree, worktree.StatusOptions{
		Untracked:             worktree.UntrackedNo,
		Ignored:               worktree.IgnoredNo,
		UseStatCache:          p.opts.UseStatCache,
		Stat:                  p.opts.Stat,
		HonorEntryFlags:       p.opts.HonorEntryFlags,
		StopAtFirstDifference: true,
		SubmoduleHandler:      p.opts.SubmoduleHandler,
		Filter:                p.opts.Filter,
	})
	if err != nil {
		return false, err
	}
	return len(st.Staged) > 0 || len(st.Unstaged) > 0 || len(st.Conflicts) > 0, nil
}

// Target holds the capability-typed worktree or read-only store/index/workspace
// parts for [Status].
type Target struct {
	format  object.Format
	wt      *worktree.Worktree
	objs    object.Reader
	refs    reference.Reader
	idx     index.Reader
	ws      worktree.Workspace
	headRef reference.Name
	flt     worktree.Filter
}

// Valid reports whether t holds non-nil object and reference readers.
func (t Target) Valid() bool {
	return t.objs != nil && t.refs != nil
}

// Format returns the configured or inferred hash format of t, or
// [object.FormatUnset] when none of t's parts declare a consistent format
// upfront.
func (t Target) Format() object.Format {
	if t.wt != nil && t.wt.Format().Valid() {
		return t.wt.Format()
	}
	fmtOut, err := inferDescribeFormat(t.format, t.objs, t.refs, t.idx, t.ws)
	if err != nil {
		return object.FormatUnset
	}
	return fmtOut
}

// Objects returns the [object.Reader] of t.
func (t Target) Objects() object.Reader {
	return t.objs
}

// References returns the [reference.Reader] of t.
func (t Target) References() reference.Reader {
	return t.refs
}

// Index returns the optional [index.Reader] of t.
func (t Target) Index() index.Reader {
	return t.idx
}

// Workspace returns the optional [worktree.Workspace] of t.
func (t Target) Workspace() worktree.Workspace {
	return t.ws
}

// HeadRef returns the `HEAD` reference name resolved when `WorktreeOptions.Commit`
// is nil (defaulting to `"HEAD"`).
func (t Target) HeadRef() reference.Name {
	if t.headRef.IsZero() {
		return reference.MustNewName("HEAD")
	}
	return t.headRef
}

// Filter returns the default [worktree.Filter] configured on t, if any.
func (t Target) Filter() worktree.Filter {
	return t.flt
}

// Worktree returns the bound [*worktree.Worktree] when constructed via
// [ForWorktree], or nil otherwise.
func (t Target) Worktree() *worktree.Worktree {
	return t.wt
}

func inferDescribeFormat(explicitFmt object.Format, objs object.Reader, refs reference.Reader, idx index.Reader, ws worktree.Workspace) (object.Format, error) {
	var fmtOut object.Format
	check := func(f object.Format) error {
		if f == object.FormatUnset {
			return nil
		}
		if !f.Valid() {
			return &object.InvalidIDError{Format: f}
		}
		if fmtOut.Valid() && fmtOut != f {
			return &object.FormatMismatchError{Expected: fmtOut, Actual: f}
		}
		fmtOut = f
		return nil
	}
	if err := check(explicitFmt); err != nil {
		return 0, err
	}
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f != nil {
			if err := check(f.Format()); err != nil {
				return 0, err
			}
		}
	}
	if refs != nil {
		if f, ok := reference.UnwrapAs[object.Formatter](refs); ok && f != nil {
			if err := check(f.Format()); err != nil {
				return 0, err
			}
		}
	}
	if idx != nil {
		if err := check(idx.Format()); err != nil {
			return 0, err
		}
	}
	if ws != nil {
		if f, ok := worktree.UnwrapWorkspaceAs[object.Formatter](ws); ok && f != nil {
			if err := check(f.Format()); err != nil {
				return 0, err
			}
		}
	}
	return fmtOut, nil
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
}

// ForRepository constructs a read-only [Target] from repo. Attach optional
// index or workspace capabilities via [Target.WithIndex] and
// [Target.WithWorkspace] when dirty or broken probing is needed without a
// [*worktree.Worktree].
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &revdescribe.InvalidOptionsError{
			Option: "Repository",
			Reason: "nil *repository.Repository",
		}
	}
	objs := repo.Objects()
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "describe.ForRepository",
		}
	}
	refs := repo.References()
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "describe.ForRepository",
		}
	}
	fmtOut, err := inferDescribeFormat(repo.Format(), objs, refs, nil, nil)
	if err != nil {
		return Target{}, err
	}
	head := repo.ImplicitHead()
	if head.IsZero() {
		head = reference.MustNewName("HEAD")
	}
	return Target{
		format:  fmtOut,
		objs:    objs,
		refs:    refs,
		headRef: head,
	}, nil
}

// ForWorktree constructs a [Target] deriving objects, per-worktree references,
// index, workspace, `HEAD` slot, and clean filter from wt.
func ForWorktree(wt *worktree.Worktree) (Target, error) {
	if wt == nil {
		return Target{}, &revdescribe.InvalidOptionsError{
			Option: "Worktree",
			Reason: "nil *worktree.Worktree",
		}
	}
	objs := wt.Objects()
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "describe.ForWorktree",
		}
	}
	refs := wt.References()
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "describe.ForWorktree",
		}
	}
	var idxReader index.Reader
	if wt.IndexStore() != nil {
		idxReader = wt.IndexStore()
	}
	fmtOut, err := inferDescribeFormat(wt.Format(), objs, refs, idxReader, wt.Workspace())
	if err != nil {
		return Target{}, err
	}
	return Target{
		format:  fmtOut,
		wt:      wt,
		objs:    objs,
		refs:    refs,
		idx:     idxReader,
		ws:      wt.Workspace(),
		headRef: effectiveWorktreeHead(wt),
		flt:     wt.Filter(),
	}, nil
}

// ForStores constructs a read-only [Target] from narrow [object.Reader],
// [reference.Reader] (implementing [reference.Scanner] for tag/ref
// enumeration), and optional [object.Format] capabilities. Attach optional
// [index.Reader] and [worktree.Workspace] capabilities via [Target.WithIndex]
// and [Target.WithWorkspace].
func ForStores(
	objs object.Reader,
	refs reference.Reader,
	format object.Format,
) (Target, error) {
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "describe.ForStores",
		}
	}
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "describe.ForStores",
		}
	}
	if _, err := inferDescribeFormat(format, objs, refs, nil, nil); err != nil {
		return Target{}, err
	}
	return Target{
		format:  format,
		objs:    objs,
		refs:    refs,
		headRef: reference.MustNewName("HEAD"),
	}, nil
}

// WithIndex returns a copy of t reading cached index entries from idx (detaching
// any bound [*worktree.Worktree] so dirty probes consult idx directly).
func (t Target) WithIndex(idx index.Reader) Target {
	t.wt = nil
	t.idx = idx
	return t
}

// WithWorkspace returns a copy of t reading live working-tree files from ws
// (detaching any bound [*worktree.Worktree] so dirty probes consult ws directly).
func (t Target) WithWorkspace(ws worktree.Workspace) Target {
	t.wt = nil
	t.ws = ws
	return t
}

// WithHeadRef returns a copy of t resolving `HEAD` via headRef when
// `WorktreeOptions.Commit` is nil (defaulting to `"HEAD"` when zero),
// detaching any bound [*worktree.Worktree] whose HeadRef differs so dirty
// probes compare against headRef's tree rather than wt.HeadRef().
func (t Target) WithHeadRef(headRef reference.Name) Target {
	if headRef.IsZero() {
		headRef = reference.MustNewName("HEAD")
	}
	if t.wt != nil && headRef != effectiveWorktreeHead(t.wt) {
		t.wt = nil
	}
	t.headRef = headRef
	return t
}

// WithFilter returns a copy of t using flt as the default status clean filter.
func (t Target) WithFilter(flt worktree.Filter) Target {
	t.flt = flt
	return t
}

type lazyTargetIndexProbe struct {
	target Target
	opts   StatusProbeOptions
}

func (p *lazyTargetIndexProbe) CheckWorktreeDirty(ctx context.Context) (bool, error) {
	readCtx := promisor.WithoutFetch(ctx)
	var headTree object.Tree
	headName := p.target.headRef
	if headName.IsZero() {
		headName = reference.MustNewName("HEAD")
	}
	res, err := reference.Resolve(readCtx, p.target.refs, headName)
	if err != nil {
		if !errors.Is(err, reference.ErrNotExist) {
			return false, err
		}
	} else if !res.Unborn && res.ID.IsSet() && !res.ID.IsNull() {
		co, oErr := p.target.objs.Object(readCtx, res.ID)
		if oErr != nil {
			return false, object.AttachSourceErrorID(res.ID, oErr)
		}
		pc, pErr := revision.PeelToCommit(readCtx, object.BindReader(co, p.target.objs))
		if pErr != nil {
			return false, pErr
		}
		tr, tErr := object.BindReader(pc, p.target.objs).(object.Commit).Tree(readCtx)
		if tErr != nil {
			return false, tErr
		}
		headTree = object.BindReader(tr, p.target.objs).(object.Tree)
	}
	return NewIndexStatusProbe(p.target.objs, p.target.idx, p.target.ws, headTree, p.opts).CheckWorktreeDirty(ctx)
}

// WorktreeOptions configures [Status] and [Worktree] using plain scalar fields.
//
// Callers supplying a custom [reference.Scanner] inventory compose
// [revdescribe.Describe] with [NewWorktreeStatusProbe] or [NewIndexStatusProbe]
// directly.
type WorktreeOptions struct {
	Commit      object.Commit
	CheckDirty  bool
	StatusProbe StatusProbeOptions
	Options     revdescribe.Options
}

// DefaultWorktreeOptions returns standard [WorktreeOptions] with default
// [revdescribe.Options] and [DefaultStatusProbeOptions] (leaving `CheckDirty`
// false until explicitly enabled).
func DefaultWorktreeOptions() WorktreeOptions {
	return WorktreeOptions{
		StatusProbe: DefaultStatusProbeOptions(),
		Options:     revdescribe.DefaultOptions(),
	}
}

// Status describes `opts.Commit` (or `HEAD` on target when `opts.Commit` is
// nil), attaching a read-only [WorktreeStatusProbe] or [IndexStatusProbe] when
// `opts.CheckDirty` or `opts.Options.CheckBroken` is enabled.
func Status(
	ctx context.Context,
	target Target,
	opts WorktreeOptions,
) (revdescribe.Result, error) {
	if ctx == nil {
		panic("describe: nil context.Context in Status is misuse")
	}
	if target.objs == nil {
		return revdescribe.Result{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "describe.Status",
		}
	}
	if target.refs == nil {
		return revdescribe.Result{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "describe.Status",
		}
	}
	effFormat, fmtErr := inferDescribeFormat(target.format, target.objs, target.refs, target.idx, target.ws)
	if fmtErr != nil {
		return revdescribe.Result{}, fmtErr
	}
	if target.wt != nil && target.wt.Format().Valid() {
		if effFormat.Valid() && effFormat != target.wt.Format() {
			return revdescribe.Result{}, &object.FormatMismatchError{Expected: target.wt.Format(), Actual: effFormat}
		}
		effFormat = target.wt.Format()
	}
	refScanner, ok := reference.UnwrapAs[reference.Scanner](target.refs)
	if !ok {
		return revdescribe.Result{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Scanner",
			Subject:    "describe.Status",
		}
	}

	coreOpts := opts.Options
	probeOpts := opts.StatusProbe
	if probeOpts.Filter == nil {
		probeOpts.Filter = target.flt
	}
	needAutoProbe := (opts.CheckDirty || coreOpts.CheckBroken) && coreOpts.StatusProbe == nil
	if needAutoProbe {
		if target.wt != nil {
			coreOpts.StatusProbe = NewWorktreeStatusProbe(target.wt, probeOpts)
		} else {
			if target.idx == nil || target.ws == nil {
				return revdescribe.Result{}, &revdescribe.InvalidOptionsError{
					Option: "Target",
					Reason: "CheckDirty or CheckBroken on ForStores target requires non-nil index.Reader and worktree.Workspace",
				}
			}
			coreOpts.StatusProbe = &lazyTargetIndexProbe{
				target: target,
				opts:   probeOpts,
			}
		}
	}
	if err := revdescribe.ValidateOptions(coreOpts); err != nil {
		return revdescribe.Result{}, err
	}

	if opts.Commit != nil {
		if effFormat.Valid() {
			cFmt := opts.Commit.Format()
			cID := opts.Commit.ID()
			if cFmt.Valid() && (!cID.IsSet() || cID.Format() == cFmt) && cFmt != effFormat {
				return revdescribe.Result{}, &revdescribe.InvalidOptionsError{
					Option: "Commit",
					Value:  cID.String(),
					Reason: "commit format does not match store format",
					Cause:  &object.FormatMismatchError{Expected: effFormat, Actual: cFmt, ID: cID},
				}
			}
		}
		// Delegate directly so `revdescribe.Describe` validates `opts.Commit` (format
		// match + initialized ID) before checking `ctx.Err`.
		return revdescribe.Describe(ctx, target.objs, refScanner, opts.Commit, coreOpts)
	}

	if err := ctx.Err(); err != nil {
		return revdescribe.Result{}, err
	}

	readCtx := promisor.WithoutFetch(ctx)
	headName := target.headRef
	if headName.IsZero() {
		headName = reference.MustNewName("HEAD")
	}
	res, err := reference.Resolve(readCtx, target.refs, headName)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return revdescribe.Result{}, &revdescribe.CannotDescribeError{
				Reason: revdescribe.ReasonUnbornHEAD,
			}
		}
		return revdescribe.Result{}, err
	}
	if res.Unborn || !res.ID.IsSet() || res.ID.IsNull() {
		return revdescribe.Result{}, &revdescribe.CannotDescribeError{
			Reason: revdescribe.ReasonUnbornHEAD,
		}
	}
	if effFormat.Valid() && res.ID.Format() != effFormat {
		return revdescribe.Result{}, &object.FormatMismatchError{
			Expected: effFormat,
			Actual:   res.ID.Format(),
			ID:       res.ID,
		}
	}
	co, err := target.objs.Object(readCtx, res.ID)
	if err != nil {
		return revdescribe.Result{}, object.AttachSourceErrorID(res.ID, err)
	}
	pc, err := revision.PeelToCommit(readCtx, object.BindReader(co, target.objs))
	if err != nil {
		return revdescribe.Result{}, err
	}
	targetCommit := object.BindReader(pc, target.objs).(object.Commit)

	if needAutoProbe && target.wt == nil {
		headTree, tErr := targetCommit.Tree(readCtx)
		if tErr != nil {
			return revdescribe.Result{}, tErr
		}
		coreOpts.StatusProbe = NewIndexStatusProbe(
			target.objs,
			target.idx,
			target.ws,
			object.BindReader(headTree, target.objs).(object.Tree),
			probeOpts,
		)
	}

	return revdescribe.Describe(ctx, target.objs, refScanner, targetCommit, coreOpts)
}

// Worktree describes `opts.Commit` (or `HEAD` on wt when `opts.Commit` is nil),
// delegating to [ForWorktree] and [Status].
func Worktree(
	ctx context.Context,
	wt *worktree.Worktree,
	opts WorktreeOptions,
) (revdescribe.Result, error) {
	if ctx == nil {
		panic("describe: nil context.Context in Worktree is misuse")
	}
	target, err := ForWorktree(wt)
	if err != nil {
		return revdescribe.Result{}, err
	}
	return Status(ctx, target, opts)
}
