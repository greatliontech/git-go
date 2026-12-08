// Package blame annotates lines of a live worktree file or supplied content
// stream against commit history, composing inbound clean filtering, HEAD and
// active-merge parent resolution, and uncommitted-origin attribution over
// revision/blame. Operations take an explicit [Target] and [WorktreeRequest]
// without reading ambient configuration or OS globals.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], and [ForStores]: build a [Target] from
//     a worktree, repository, or narrow stores.
//   - [Worktree]: compute complete line-by-line blame attribution for a
//     worktree path or explicit content reader.
//   - [OpenWorktree]: stream blame entries incrementally for large files or
//     progressive UIs.
//   - [WorktreeRequest] and [DefaultWorktreeOptions]: configure the target
//     path, optional override contents, parent overrides, and blame options.
package blame

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	revblame "github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/git-go/worktree"
)

// Target holds the capability-typed object, reference, index, workspace, and
// operation-state dependencies for [OpenWorktree] and [Worktree] with a single
// source of truth.
type Target struct {
	format object.Format
	objs   object.Reader
	refs   reference.Reader
	idx    index.Reader
	ws     worktree.Workspace
	state  worktree.StateSource
	wt     *worktree.Worktree
	head   reference.Name
	flt    worktree.Filter
}

// Valid reports whether t holds a non-nil [object.Reader].
func (t Target) Valid() bool {
	return t.objs != nil
}

// Format returns the configured or inferred hash format of t, or
// [object.FormatUnset] when none of t's parts declare a valid consistent format
// upfront.
func (t Target) Format() object.Format {
	if t.wt != nil && t.wt.Format().Valid() {
		return t.wt.Format()
	}
	fmtOut, err := inferBlameFormat(t.format, t.objs, t.refs, t.idx, t.ws)
	if err != nil {
		return object.FormatUnset
	}
	return fmtOut
}

// Objects returns the [object.Reader] of t.
func (t Target) Objects() object.Reader {
	return t.objs
}

// References returns the optional [reference.Reader] of t.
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

// StateSource returns the optional [worktree.StateSource] of t.
func (t Target) StateSource() worktree.StateSource {
	return t.state
}

// HeadRef returns the symbolic `HEAD` reference name consulted when
// `WorktreeRequest.Start` is nil (defaulting to `"HEAD"`).
func (t Target) HeadRef() reference.Name {
	if t.head.IsZero() {
		return reference.MustNewName("HEAD")
	}
	return t.head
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

func checkBlamePartFormat(option, reason string, partFmt object.Format, expectedFmt *object.Format) error {
	if partFmt == object.FormatUnset {
		return nil
	}
	if !partFmt.Valid() {
		return &revblame.InvalidOptionsError{
			Option: option,
			Value:  partFmt.String(),
			Reason: reason,
			Cause:  &object.InvalidIDError{Format: partFmt},
		}
	}
	if expectedFmt.Valid() && *expectedFmt != partFmt {
		return &object.FormatMismatchError{Expected: *expectedFmt, Actual: partFmt}
	}
	if !expectedFmt.Valid() {
		*expectedFmt = partFmt
	}
	return nil
}

func inferBlameFormat(explicitFmt object.Format, objs object.Reader, refs reference.Reader, idx index.Reader, ws worktree.Workspace) (object.Format, error) {
	var fmtOut object.Format
	if err := checkBlamePartFormat("Format", "invalid explicit hash format", explicitFmt, &fmtOut); err != nil {
		return 0, err
	}
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f != nil {
			if err := checkBlamePartFormat("Objects", "invalid object store hash format", f.Format(), &fmtOut); err != nil {
				return 0, err
			}
		}
	}
	if refs != nil {
		if f, ok := reference.UnwrapAs[object.Formatter](refs); ok && f != nil {
			if err := checkBlamePartFormat("References", "invalid reference store hash format", f.Format(), &fmtOut); err != nil {
				return 0, err
			}
		}
	}
	if idx != nil {
		if err := checkBlamePartFormat("Index", "invalid index hash format", idx.Format(), &fmtOut); err != nil {
			return 0, err
		}
	}
	if ws != nil {
		if f, ok := worktree.UnwrapWorkspaceAs[object.Formatter](ws); ok && f != nil {
			if err := checkBlamePartFormat("Workspace", "invalid workspace hash format", f.Format(), &fmtOut); err != nil {
				return 0, err
			}
		}
	}
	return fmtOut, nil
}

// ForRepository constructs a read-only [Target] from repo. Because no workspace
// is attached by default, [Worktree] and [OpenWorktree] attribute the committed
// file at `Start` or `HEAD` unless a workspace or `Contents` reader is
// explicitly attached.
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &revblame.InvalidOptionsError{
			Option: "Repository",
			Reason: "nil *repository.Repository",
		}
	}
	objs := repo.Objects()
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "blame.ForRepository",
		}
	}
	refs := repo.References()
	fmtOut, err := inferBlameFormat(repo.Format(), objs, refs, nil, nil)
	if err != nil {
		return Target{}, err
	}
	head := repo.ImplicitHead()
	if head.IsZero() {
		head = reference.MustNewName("HEAD")
	}
	return Target{
		format: fmtOut,
		objs:   objs,
		refs:   refs,
		head:   head,
	}, nil
}

// ForWorktree constructs a [Target] deriving objects, per-worktree references,
// index, workspace, operation state, `HEAD` slot, and clean filter from wt.
func ForWorktree(wt *worktree.Worktree) (Target, error) {
	if wt == nil {
		return Target{}, &revblame.InvalidOptionsError{
			Option: "Worktree",
			Reason: "nil *worktree.Worktree",
		}
	}
	objs := wt.Objects()
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "blame.ForWorktree",
		}
	}
	refs := wt.References()
	var idxReader index.Reader
	if wt.IndexStore() != nil {
		idxReader = wt.IndexStore()
	}
	fmtOut, err := inferBlameFormat(wt.Format(), objs, refs, idxReader, wt.Workspace())
	if err != nil {
		return Target{}, err
	}
	flt := wt.Filter()
	if fn, ok := flt.(worktree.FilterFunc); ok && fn == nil {
		flt = nil
	}
	head := wt.HeadRef()
	if head.IsZero() {
		head = reference.MustNewName("HEAD")
	}
	return Target{
		format: fmtOut,
		objs:   objs,
		refs:   refs,
		idx:    idxReader,
		ws:     wt.Workspace(),
		state:  wt.StateSource(),
		wt:     wt,
		head:   head,
		flt:    flt,
	}, nil
}

// ForStores constructs a read-only [Target] from narrow [object.Reader],
// optional [reference.Reader], and optional [object.Format] capabilities.
// Callers may attach optional index, workspace, state-source, head-ref, and
// filter parts via the `With*` value builders.
func ForStores(objs object.Reader, refs reference.Reader, format object.Format) (Target, error) {
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "blame.ForStores",
		}
	}
	if _, err := inferBlameFormat(format, objs, refs, nil, nil); err != nil {
		return Target{}, err
	}
	return Target{
		format: format,
		objs:   objs,
		refs:   refs,
		head:   reference.MustNewName("HEAD"),
	}, nil
}

func sameInterface(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
}

// WithIndex returns a copy of t reading staged/conflicted index entries from idx,
// detaching any bound [*worktree.Worktree] when idx differs from that worktree's
// index store.
func (t Target) WithIndex(idx index.Reader) Target {
	if t.wt != nil && !sameInterface(index.Reader(t.wt.IndexStore()), idx) {
		t.wt = nil
	}
	t.idx = idx
	return t
}

// WithWorkspace returns a copy of t reading live working-tree files from ws,
// detaching any bound [*worktree.Worktree] when ws differs from that worktree's
// workspace.
func (t Target) WithWorkspace(ws worktree.Workspace) Target {
	if t.wt != nil && !sameInterface(t.wt.Workspace(), ws) {
		t.wt = nil
	}
	t.ws = ws
	return t
}

// WithStateSource returns a copy of t reading active `MERGE_HEAD` parents from
// state, detaching any bound [*worktree.Worktree] when state differs from that
// worktree's state source.
func (t Target) WithStateSource(state worktree.StateSource) Target {
	if t.wt != nil && !sameInterface(t.wt.StateSource(), state) {
		t.wt = nil
	}
	t.state = state
	return t
}

// WithHeadRef returns a copy of t resolving `HEAD` via head when
// `WorktreeRequest.Start` is nil (defaulting to `"HEAD"` when zero), detaching
// any bound [*worktree.Worktree] when head differs from that worktree's head.
func (t Target) WithHeadRef(head reference.Name) Target {
	if head.IsZero() {
		head = reference.MustNewName("HEAD")
	}
	if t.wt != nil && head != effectiveWorktreeHead(t.wt) {
		t.wt = nil
	}
	t.head = head
	return t
}

// WithFilter returns a copy of t using flt as the default inbound clean filter,
// detaching any bound [*worktree.Worktree] when flt differs from that worktree's
// filter.
func (t Target) WithFilter(flt worktree.Filter) Target {
	if t.wt != nil && !sameInterface(t.wt.Filter(), flt) {
		t.wt = nil
	}
	t.flt = flt
	return t
}

// WorktreeRequest configures one [OpenWorktree] or [Worktree] invocation.
type WorktreeRequest struct {
	Start        object.Commit
	ExtraParents []object.Commit
	Excludes     []object.Commit
	Path         string
	// Contents supplies explicit in-memory/streamed content (`--contents`) in
	// place of reading Path from Target.Workspace when non-nil, applying inbound
	// FilterClean conversion when the effective ContentsMode is not ModeSymlink.
	Contents     io.Reader
	ContentsMode object.Mode
	Filter       worktree.Filter
	AllowNewPath bool
	Options      revblame.Options
}

// DefaultWorktreeOptions returns standard [revblame.Options] via
// [revblame.DefaultOptions].
func DefaultWorktreeOptions() revblame.Options {
	return revblame.DefaultOptions()
}

func validateContentsMode(m object.Mode) (object.Mode, error) {
	if m == 0 {
		return object.ModeRegular, nil
	}
	switch m {
	case object.ModeRegular, object.ModeExecutable, object.ModeSymlink:
		return m, nil
	default:
		return 0, &revblame.InvalidOptionsError{
			Option: "ContentsMode",
			Value:  m.String(),
			Reason: "ContentsMode must be 0, ModeRegular, ModeExecutable, or ModeSymlink",
		}
	}
}

func validateCommitValue(field string, c object.Commit, expectedFmt *object.Format) error {
	if c == nil {
		return &revblame.InvalidOptionsError{
			Option: field,
			Reason: "nil object.Commit",
		}
	}
	id := c.ID()
	if !id.IsSet() || id.IsNull() {
		return &revblame.InvalidOptionsError{
			Option: field,
			Value:  id.String(),
			Reason: "uninitialized or zero commit ID",
			Cause:  &object.InvalidLookupArgumentError{ID: id},
		}
	}
	if !id.Format().Valid() {
		return &revblame.InvalidOptionsError{
			Option: field,
			Value:  id.Format().String(),
			Reason: "invalid commit ID hash format",
			Cause:  &object.InvalidIDError{Format: id.Format()},
		}
	}
	if expectedFmt.Valid() && id.Format() != *expectedFmt {
		return &revblame.InvalidOptionsError{
			Option: field,
			Value:  id.String(),
			Reason: "commit ID format does not match object store format",
			Cause:  &object.FormatMismatchError{Expected: *expectedFmt, Actual: id.Format(), ID: id},
		}
	}
	if !expectedFmt.Valid() {
		*expectedFmt = id.Format()
	}
	return nil
}

func resolveWorktreeStartAndExtraParents(
	ctx context.Context,
	target Target,
	req WorktreeRequest,
	headName reference.Name,
	expectedFmt object.Format,
) (object.Commit, []object.Commit, error) {
	if req.Start != nil {
		return req.Start, req.ExtraParents, nil
	}
	objs := target.objs
	refs := target.refs
	res, err := reference.Resolve(ctx, refs, headName)
	if err != nil {
		return nil, nil, err
	}
	if res.Unborn || !res.ID.IsSet() || res.ID.IsNull() {
		return nil, nil, &revblame.InvalidOptionsError{
			Option: "Start",
			Value:  headName.String(),
			Reason: "cannot blame uncommitted worktree against unborn HEAD",
		}
	}
	if expectedFmt.Valid() && res.ID.Format() != expectedFmt {
		return nil, nil, &object.FormatMismatchError{
			Expected: expectedFmt,
			Actual:   res.ID.Format(),
			ID:       res.ID,
		}
	}
	co, err := objs.Object(ctx, res.ID)
	if err != nil {
		return nil, nil, object.AttachSourceErrorID(res.ID, err)
	}
	pc, err := revision.PeelToCommit(ctx, object.BindReader(co, objs))
	if err != nil {
		return nil, nil, err
	}
	startCommit := object.BindReader(pc, objs).(object.Commit)

	extra := req.ExtraParents
	if len(extra) == 0 && target.state != nil {
		var (
			sum  worktree.OperationSummary
			sErr error
		)
		if target.wt != nil {
			sum, sErr = target.wt.OperationState(ctx)
		} else {
			fmtUse := cmp.Or(expectedFmt, target.Format(), startCommit.ID().Format())
			sum, sErr = worktree.ReadStateSource(ctx, target.state, refs, fmtUse)
		}
		if sErr != nil {
			return nil, nil, sErr
		}
		if sum.Native != nil && sum.Native.Merge != nil {
			for _, mh := range sum.Native.Merge.Heads {
				mo, oErr := objs.Object(ctx, mh)
				if oErr != nil {
					return nil, nil, object.AttachSourceErrorID(mh, oErr)
				}
				mpc, pErr := revision.PeelToCommit(ctx, object.BindReader(mo, objs))
				if pErr != nil {
					return nil, nil, pErr
				}
				extra = append(extra, object.BindReader(mpc, objs).(object.Commit))
			}
		}
	}
	return startCommit, extra, nil
}

func readConvertedWorkspaceContent(
	ctx context.Context,
	req WorktreeRequest,
	effContentsMode object.Mode,
	ws worktree.Workspace,
	flt worktree.Filter,
	treeBlobID object.ID,
	startID object.ID,
) ([]byte, object.Mode, error) {
	if req.Contents != nil {
		src := req.Contents
		var closer io.Closer
		if flt != nil && effContentsMode != object.ModeSymlink {
			rc, fErr := flt.Convert(ctx, worktree.FilterRequest{
				Path:       req.Path,
				Direction:  worktree.FilterClean,
				TreeBlobID: treeBlobID,
			}, src)
			if fErr != nil {
				return nil, 0, fErr
			}
			src = rc
			closer = rc
		}
		data, rErr := io.ReadAll(src)
		var cErr error
		if closer != nil {
			cErr = closer.Close()
		}
		if jErr := errors.Join(rErr, cErr); jErr != nil {
			return nil, 0, jErr
		}
		return data, effContentsMode, nil
	}

	st, err := ws.Lstat(ctx, req.Path)
	if err != nil {
		if errors.Is(err, worktree.ErrNoEntry) {
			return nil, 0, &revblame.PathUnavailableError{
				CommitID: startID,
				Path:     req.Path,
				Observed: revblame.ObservedAbsent,
				Cause:    err,
			}
		}
		return nil, 0, err
	}
	switch st.Kind {
	case worktree.KindDirectory:
		return nil, 0, &revblame.PathUnavailableError{
			CommitID: startID,
			Path:     req.Path,
			Observed: revblame.ObservedDirectory,
		}
	case worktree.KindSymlink:
		linkTarget, lErr := ws.Readlink(ctx, req.Path)
		if lErr != nil {
			return nil, 0, lErr
		}
		return []byte(linkTarget), object.ModeSymlink, nil
	case worktree.KindRegular:
		mode := object.ModeRegular
		if st.Executable {
			mode = object.ModeExecutable
		}
		rc, oErr := ws.Open(ctx, req.Path)
		if oErr != nil {
			if errors.Is(oErr, worktree.ErrNoEntry) {
				return nil, 0, &revblame.PathUnavailableError{
					CommitID: startID,
					Path:     req.Path,
					Observed: revblame.ObservedAbsent,
					Cause:    oErr,
				}
			}
			return nil, 0, oErr
		}
		if flt == nil {
			rawBytes, rErr := io.ReadAll(rc)
			cErr := rc.Close()
			if jErr := errors.Join(rErr, cErr); jErr != nil {
				return nil, 0, jErr
			}
			return rawBytes, mode, nil
		}
		frc, fErr := flt.Convert(ctx, worktree.FilterRequest{
			Path:       req.Path,
			Direction:  worktree.FilterClean,
			TreeBlobID: treeBlobID,
		}, rc)
		if fErr != nil {
			_ = rc.Close()
			return nil, 0, fErr
		}
		conv, crErr := io.ReadAll(frc)
		fcErr := frc.Close()
		rcErr := rc.Close()
		if jErr := errors.Join(crErr, fcErr, rcErr); jErr != nil {
			return nil, 0, jErr
		}
		return conv, mode, nil
	default:
		return nil, 0, &revblame.PathUnavailableError{
			CommitID: startID,
			Path:     req.Path,
			Observed: revblame.ObservedUnexpectedObject,
		}
	}
}

func buildCoreRequest(ctx context.Context, target Target, req WorktreeRequest) (object.Reader, revblame.Request, error) {
	// 1. Validate options, capabilities, path, and supplied commits BEFORE
	//    checking `ctx.Err` or performing any I/O.
	if err := revblame.ValidateOptions(req.Options); err != nil {
		return nil, revblame.Request{}, err
	}
	effContentsMode, err := validateContentsMode(req.ContentsMode)
	if err != nil {
		return nil, revblame.Request{}, err
	}
	if fn, ok := req.Filter.(worktree.FilterFunc); ok && fn == nil {
		return nil, revblame.Request{}, &revblame.InvalidOptionsError{
			Option: "Filter",
			Reason: "nil worktree.FilterFunc",
		}
	}
	if fn, ok := target.flt.(worktree.FilterFunc); ok && fn == nil {
		return nil, revblame.Request{}, &revblame.InvalidOptionsError{
			Option: "Filter",
			Reason: "nil worktree.FilterFunc",
		}
	}
	if err := worktree.ValidatePath(req.Path, false); err != nil {
		return nil, revblame.Request{}, &revblame.InvalidOptionsError{
			Option: "Path",
			Value:  req.Path,
			Reason: err.Error(),
			Cause:  err,
		}
	}

	objs := target.objs
	if objs == nil {
		return nil, revblame.Request{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "blame.OpenWorktree",
		}
	}
	ws := target.ws
	uncommitted := req.Contents != nil || ws != nil
	if !uncommitted {
		if req.ContentsMode != 0 {
			return nil, revblame.Request{}, &revblame.InvalidOptionsError{
				Option: "ContentsMode",
				Value:  req.ContentsMode.String(),
				Reason: "ContentsMode requires Contents",
			}
		}
		if len(req.ExtraParents) > 0 {
			return nil, revblame.Request{}, &revblame.InvalidOptionsError{
				Option: "ExtraParents",
				Reason: "ExtraParents requires uncommitted Workspace or Contents",
			}
		}
		if req.AllowNewPath {
			return nil, revblame.Request{}, &revblame.InvalidOptionsError{
				Option: "AllowNewPath",
				Reason: "AllowNewPath requires uncommitted Workspace or Contents",
			}
		}
	}
	if req.Start == nil && target.refs == nil {
		return nil, revblame.Request{}, &revblame.InvalidOptionsError{
			Option: "Start",
			Reason: "Start commit or reference.Reader is required",
		}
	}

	var expectedFmt object.Format
	if err := checkBlamePartFormat("Format", "invalid target hash format", target.format, &expectedFmt); err != nil {
		return nil, revblame.Request{}, err
	}
	if target.wt != nil {
		if err := checkBlamePartFormat("Worktree", "invalid worktree hash format", target.wt.Format(), &expectedFmt); err != nil {
			return nil, revblame.Request{}, err
		}
	}
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f != nil {
		if err := checkBlamePartFormat("Objects", "invalid object store hash format", f.Format(), &expectedFmt); err != nil {
			return nil, revblame.Request{}, err
		}
	}
	if target.refs != nil {
		if f, ok := reference.UnwrapAs[object.Formatter](target.refs); ok && f != nil {
			if err := checkBlamePartFormat("References", "invalid reference store hash format", f.Format(), &expectedFmt); err != nil {
				return nil, revblame.Request{}, err
			}
		}
	}
	if target.idx != nil {
		if err := checkBlamePartFormat("Index", "invalid index hash format", target.idx.Format(), &expectedFmt); err != nil {
			return nil, revblame.Request{}, err
		}
	}
	if ws != nil {
		if f, ok := worktree.UnwrapWorkspaceAs[object.Formatter](ws); ok && f != nil {
			if err := checkBlamePartFormat("Workspace", "invalid workspace hash format", f.Format(), &expectedFmt); err != nil {
				return nil, revblame.Request{}, err
			}
		}
	}
	if req.Start != nil {
		if err := validateCommitValue("Start", req.Start, &expectedFmt); err != nil {
			return nil, revblame.Request{}, err
		}
	}
	for i, ep := range req.ExtraParents {
		if err := validateCommitValue(fmt.Sprintf("ExtraParents[%d]", i), ep, &expectedFmt); err != nil {
			return nil, revblame.Request{}, err
		}
	}
	for i, ex := range req.Excludes {
		if err := validateCommitValue(fmt.Sprintf("Excludes[%d]", i), ex, &expectedFmt); err != nil {
			return nil, revblame.Request{}, err
		}
	}

	headName := target.head
	if headName.IsZero() {
		headName = reference.MustNewName("HEAD")
	}
	flt := req.Filter
	if flt == nil {
		flt = target.flt
	}

	if err := ctx.Err(); err != nil {
		return nil, revblame.Request{}, err
	}

	readCtx := ctx
	if !req.Options.AllowPromisorFetch {
		readCtx = promisor.WithoutFetch(ctx)
	}

	startCommit, extraParents, err := resolveWorktreeStartAndExtraParents(readCtx, target, req, headName, expectedFmt)
	if err != nil {
		return nil, revblame.Request{}, err
	}
	if !uncommitted {
		return objs, revblame.Request{
			Start:    startCommit,
			Excludes: req.Excludes,
			Path:     req.Path,
			Options:  req.Options,
		}, nil
	}

	var treeBlobID object.ID
	hasIndexPath := false
	if target.idx != nil {
		snap, iErr := target.idx.ReadIndex(readCtx)
		if iErr != nil {
			return nil, revblame.Request{}, iErr
		}
		if snap.Index != nil {
			if ent, ok := snap.Index.Entry(req.Path); ok {
				treeBlobID = ent.ID
			}
			if len(snap.Index.PathEntries(req.Path)) > 0 {
				hasIndexPath = true
			}
		}
	}

	data, mode, err := readConvertedWorkspaceContent(readCtx, req, effContentsMode, ws, flt, treeBlobID, startCommit.ID())
	if err != nil {
		return nil, revblame.Request{}, err
	}

	allowNew := req.AllowNewPath || hasIndexPath

	return objs, revblame.Request{
		Start:    startCommit,
		Excludes: req.Excludes,
		Path:     req.Path,
		Uncommitted: &revblame.UncommittedContent{
			Bytes:        data,
			Mode:         mode,
			ExtraParents: extraParents,
			AllowNewPath: allowNew,
		},
		Options: req.Options,
	}, nil
}

// OpenWorktree opens an incremental [revblame.Stream]. When a workspace or
// `Contents` reader is present, live content converted inbound via
// [worktree.FilterClean] is placed in front of the starting commit history as a
// synthetic uncommitted origin with `Range.Uncommitted == true`; when both are
// nil, the committed file at `Start` or `HEAD` is attributed directly.
func OpenWorktree(ctx context.Context, target Target, req WorktreeRequest) (*revblame.Stream, error) {
	if ctx == nil {
		panic("blame: nil context.Context in OpenWorktree is misuse")
	}
	objs, coreReq, err := buildCoreRequest(ctx, target, req)
	if err != nil {
		return nil, err
	}
	return revblame.Open(ctx, objs, coreReq)
}

// Worktree runs blame attribution to completion, returning final-line-sorted,
// coalesced [revblame.Range] records where uncommitted lines (when a workspace
// or `Contents` reader is supplied) carry `Uncommitted == true` and a zero
// `CommitID` distinct from stored commit IDs.
func Worktree(ctx context.Context, target Target, req WorktreeRequest) (revblame.Result, error) {
	if ctx == nil {
		panic("blame: nil context.Context in Worktree is misuse")
	}
	objs, coreReq, err := buildCoreRequest(ctx, target, req)
	if err != nil {
		return revblame.Result{}, err
	}
	return revblame.Blame(ctx, objs, coreReq)
}
