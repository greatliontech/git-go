package worktree

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge/statefiles"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
)

// ConflictReplayFile describes a conflicted regular file whose remembered
// resolution replayed cleanly during [ConflictRecorder.RecordConflicts] without
// staging into stage 0 (`AutoUpdate == false`), so the owning transition
// installs the already-converted workspace bytes before capturing after-path
// images while leaving index conflict stages intact.
type ConflictReplayFile struct {
	Path    string
	Mode    object.Mode
	Content []byte
}

// ConflictAutoUpdate describes one conflict path resolved automatically by a
// [ConflictRecorder] during the post-installation auto-update phase.
type ConflictAutoUpdate struct {
	Path string
	Mode object.Mode
	// Content holds the resolved workspace bytes; when HasBlobID is false,
	// worktree converts Content via FilterClean (when configured) and persists
	// the resulting blob before updating stage 0 in the candidate index.
	Content   []byte
	BlobID    object.ID
	HasBlobID bool
}

// ConflictRecordRequest supplies read-only post-installation state to a
// [ConflictRecorder] after conflicted files and higher-stage index entries are
// prepared.
type ConflictRecordRequest struct {
	Operation       OperationKind
	ConflictedPaths []string
	Index           *index.Index
	Workspace       Workspace
	Objects         object.Reader
	Filter          Filter
	AutoUpdate      bool
	LockWaitBound   time.Duration
	AcquireMergeRR  func(ctx context.Context) ([]byte, bool, error)
}

// ResolvedRecordRequest supplies resolved paths and read-only views to a
// [ConflictRecorder] at manual commit or sequence continuation.
type ResolvedRecordRequest struct {
	Operation      OperationKind
	ResolvedPaths  []string
	Index          *index.Index
	Workspace      Workspace
	Objects        object.Reader
	Filter         Filter
	LockWaitBound  time.Duration
	AcquireMergeRR func(ctx context.Context) ([]byte, bool, error)
}

// ConflictClearRequest supplies current rerere tracking access and wait bounds
// to [ConflictRecorder.ClearConflicts] during `rebase` skip/abort, `am`
// skip/abort/quit, and their crash recovery.
type ConflictClearRequest struct {
	Operation      OperationKind
	Paths          []string
	LockWaitBound  time.Duration
	AcquireMergeRR func(ctx context.Context) ([]byte, bool, error)
}

// ConflictRecordResult holds the effects produced by a [ConflictRecorder]
// invocation so the owning transition can install replayed files, persist
// blobs, stage auto-updates, and write `MERGE_RR` durably without invoking the
// recorder a second time on recovery.
type ConflictRecordResult struct {
	ReplayedFiles []ConflictReplayFile
	AutoUpdated   []ConflictAutoUpdate
	HasMergeRR    bool
	MergeRRBytes  []byte
}

// ConflictRecorder is the narrow Tier 1 capability seam through which Tier 3
// `porcelain/rerere` records conflicted and resolved paths without `worktree`
// importing `porcelain/*`.
type ConflictRecorder interface {
	RecordConflicts(ctx context.Context, req ConflictRecordRequest) (ConflictRecordResult, error)
	RecordResolved(ctx context.Context, req ResolvedRecordRequest) (ConflictRecordResult, error)
	ClearConflicts(ctx context.Context, req ConflictClearRequest) (ConflictRecordResult, error)
}

// ConflictRecorderFuncs adapts function fields to [ConflictRecorder].
type ConflictRecorderFuncs struct {
	RecordConflictsFunc func(ctx context.Context, req ConflictRecordRequest) (ConflictRecordResult, error)
	RecordResolvedFunc  func(ctx context.Context, req ResolvedRecordRequest) (ConflictRecordResult, error)
	ClearConflictsFunc  func(ctx context.Context, req ConflictClearRequest) (ConflictRecordResult, error)
}

// RecordConflicts invokes RecordConflictsFunc if non-nil.
func (f ConflictRecorderFuncs) RecordConflicts(ctx context.Context, req ConflictRecordRequest) (ConflictRecordResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in ConflictRecorderFuncs.RecordConflicts is misuse")
	}
	if err := ctx.Err(); err != nil {
		return ConflictRecordResult{}, err
	}
	if f.RecordConflictsFunc == nil {
		return ConflictRecordResult{}, nil
	}
	return f.RecordConflictsFunc(ctx, req)
}

// RecordResolved invokes RecordResolvedFunc if non-nil.
func (f ConflictRecorderFuncs) RecordResolved(ctx context.Context, req ResolvedRecordRequest) (ConflictRecordResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in ConflictRecorderFuncs.RecordResolved is misuse")
	}
	if err := ctx.Err(); err != nil {
		return ConflictRecordResult{}, err
	}
	if f.RecordResolvedFunc == nil {
		return ConflictRecordResult{}, nil
	}
	return f.RecordResolvedFunc(ctx, req)
}

// ClearConflicts invokes ClearConflictsFunc if non-nil.
func (f ConflictRecorderFuncs) ClearConflicts(ctx context.Context, req ConflictClearRequest) (ConflictRecordResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in ConflictRecorderFuncs.ClearConflicts is misuse")
	}
	if err := ctx.Err(); err != nil {
		return ConflictRecordResult{}, err
	}
	if f.ClearConflictsFunc == nil {
		return ConflictRecordResult{}, nil
	}
	return f.ClearConflictsFunc(ctx, req)
}

// FilterInboundConverter adapts a worktree [Filter] into a
// [diff.InboundConverter] running [FilterClean] comparison-only conversion for
// regular files during patch application.
func FilterInboundConverter(fl Filter) diff.InboundConverter {
	if fl == nil {
		return nil
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		return nil
	}
	return diff.InboundConverterFunc(func(ctx context.Context, path string, raw []byte) ([]byte, bool, error) {
		rc, err := fl.Convert(ctx, FilterRequest{
			Path:      path,
			Direction: FilterClean,
		}, bytes.NewReader(raw))
		if err != nil {
			return nil, false, err
		}
		converted, rErr := io.ReadAll(rc)
		cErr := rc.Close()
		if jErr := errors.Join(rErr, cErr); jErr != nil {
			return nil, false, jErr
		}
		return converted, !bytes.Equal(converted, raw), nil
	})
}

func fillUnsetMergeTextDefaults(raw mergetext.Options) mergetext.Options {
	def := mergetext.DefaultOptions()
	resolved := raw
	if resolved.Algorithm == nil {
		resolved.Algorithm = def.Algorithm
	}
	if resolved.MarkerSize == 0 {
		resolved.MarkerSize = def.MarkerSize
	}
	if !resolved.MaxInputSize.IsSet() {
		resolved.MaxInputSize = def.MaxInputSize
	}
	if !resolved.MaxResultSize.IsSet() {
		resolved.MaxResultSize = def.MaxResultSize
	}
	return resolved
}

// DefaultPatchThreeWayMerger adapts [mergetext.Merge] to
// [patch.ThreeWayMerger].
func DefaultPatchThreeWayMerger(opts mergetext.Options) patch.ThreeWayMerger {
	return patch.ThreeWayMergerFunc(func(ctx context.Context, req patch.ThreeWayMergeRequest) (patch.ThreeWayMergeResult, error) {
		mOpts := fillUnsetMergeTextDefaults(opts)
		switch req.Favor {
		case patch.ThreeWayFavorOurs:
			mOpts.Favor = mergetext.FavorOurs
		case patch.ThreeWayFavorTheirs:
			mOpts.Favor = mergetext.FavorTheirs
		}
		if req.Union {
			mOpts.Attributes = mergetext.StaticAttributes(mergetext.PathAttributes{
				Merge: mergetext.ValueMergeAttr("union"),
			})
		}
		res, err := mergetext.Merge(ctx, mOpts, mergetext.Request{
			Path:   req.Path,
			Base:   req.Base,
			Ours:   req.Ours,
			Theirs: req.Theirs,
		})
		if err != nil {
			return patch.ThreeWayMergeResult{}, err
		}
		out := patch.ThreeWayMergeResult{
			Clean:          res.Clean,
			BinaryConflict: res.BinaryConflict,
		}
		if res.Clean {
			out.Content = bytes.Clone(res.Content)
		}
		for _, c := range res.Conflicts {
			out.Conflicts = append(out.Conflicts, patch.ThreeWayConflict{
				Base:   c.Base,
				Ours:   c.Ours,
				Theirs: c.Theirs,
				Result: c.Result,
			})
		}
		for _, s := range res.Settlements {
			out.Settlements = append(out.Settlements, patch.ThreeWaySettlement{
				Kind:   s.Kind.String(),
				Base:   s.Base,
				Ours:   s.Ours,
				Theirs: s.Theirs,
				Result: s.Result,
			})
		}
		return out, nil
	})
}

// DefaultPatchThreeWayPresenter adapts [mergetext.Merge] conflict marker
// rendering to [patch.ThreeWayPresenter].
func DefaultPatchThreeWayPresenter(opts mergetext.Options) patch.ThreeWayPresenter {
	return patch.ThreeWayPresenterFunc(func(ctx context.Context, req patch.ThreeWayMergeRequest, _ patch.ThreeWayMergeResult) ([]byte, []patch.ThreeWayConflict, error) {
		mOpts := fillUnsetMergeTextDefaults(opts)
		res, err := mergetext.Merge(ctx, mOpts, mergetext.Request{
			Path:        req.Path,
			Base:        req.Base,
			Ours:        req.Ours,
			Theirs:      req.Theirs,
			BaseLabel:   "base",
			OursLabel:   "ours",
			TheirsLabel: "theirs",
		})
		if err != nil {
			return nil, nil, err
		}
		var conflicts []patch.ThreeWayConflict
		for _, c := range res.Conflicts {
			conflicts = append(conflicts, patch.ThreeWayConflict{
				Base:   c.Base,
				Ours:   c.Ours,
				Theirs: c.Theirs,
				Result: c.Result,
			})
		}
		return bytes.Clone(res.Content), conflicts, nil
	})
}

type indexTargetSource struct {
	idx    *index.Index
	objs   object.Reader
	format object.Format
	dirs   map[string]bool
}

// NewIndexTargetSource adapts an [*index.Index] snapshot and [object.Reader]
// into a [patch.TargetSource] for cached/index patch application.
func NewIndexTargetSource(idx *index.Index, objs object.Reader) patch.TargetSource {
	var fmtUse object.Format
	dirs := make(map[string]bool)
	if idx != nil {
		fmtUse = idx.Format()
		for _, e := range idx.Entries() {
			if e.Mode == object.ModeDir {
				continue
			}
			for cur := e.Path; ; {
				sl := strings.LastIndexByte(cur, '/')
				if sl <= 0 {
					break
				}
				cur = cur[:sl]
				dirs[cur] = true
			}
		}
	} else if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
			fmtUse = f.Format()
		}
	}
	return &indexTargetSource{
		idx:    idx,
		objs:   objs,
		format: fmtUse,
		dirs:   dirs,
	}
}

func (s *indexTargetSource) Format() object.Format {
	if s == nil {
		return object.FormatUnset
	}
	return s.format
}

func (s *indexTargetSource) HasIndexView() bool { return true }

func (s *indexTargetSource) LookupTarget(ctx context.Context, view patch.TargetView, path string) (patch.TargetEntry, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in IndexTargetSource.LookupTarget is misuse")
	}
	if err := ctx.Err(); err != nil {
		return patch.TargetEntry{}, err
	}
	if s.idx == nil {
		return patch.TargetEntry{}, nil
	}
	e, ok := s.idx.EntryStage(path, index.StageMerged)
	if !ok || e.Mode == object.ModeDir {
		if view == patch.TargetViewWorking && s.dirs[path] {
			return patch.TargetEntry{Present: true, Mode: object.ModeDir}, nil
		}
		return patch.TargetEntry{}, nil
	}
	if e.Flags.IntentToAdd {
		return patch.TargetEntry{
			Present:     true,
			Mode:        e.Mode,
			ID:          e.ID,
			IntentToAdd: true,
		}, nil
	}
	if e.Mode == object.ModeGitlink {
		return patch.TargetEntry{
			Present:        true,
			Mode:           object.ModeGitlink,
			ID:             e.ID,
			HasMatchCheck:  true,
			MatchesWorking: true,
		}, nil
	}
	if s.objs == nil {
		return patch.TargetEntry{}, &object.CapabilityUnavailableError{Capability: "object.Reader", Subject: path}
	}
	data, err := diff.ReaderContentSource(s.objs).Read(ctx, diff.Side{
		Present: true,
		Path:    path,
		Mode:    e.Mode,
		ID:      e.ID,
	})
	if err != nil {
		return patch.TargetEntry{}, err
	}
	return patch.TargetEntry{
		Present:        true,
		Mode:           e.Mode,
		ID:             e.ID,
		Content:        data,
		HasMatchCheck:  true,
		MatchesWorking: true,
	}, nil
}

type workspaceTargetSource struct {
	ws Workspace
}

// NewWorkspaceTargetSource adapts a [Workspace] into a file-only
// [patch.TargetSource] without an index view.
func NewWorkspaceTargetSource(ws Workspace) patch.TargetSource {
	return &workspaceTargetSource{ws: ws}
}

func (s *workspaceTargetSource) HasIndexView() bool { return false }

func (s *workspaceTargetSource) LookupTarget(ctx context.Context, view patch.TargetView, path string) (patch.TargetEntry, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in WorkspaceTargetSource.LookupTarget is misuse")
	}
	if err := ctx.Err(); err != nil {
		return patch.TargetEntry{}, err
	}
	if view == patch.TargetViewIndex || s.ws == nil {
		return patch.TargetEntry{}, nil
	}
	return lookupWorkspaceTargetEntry(ctx, s.ws, path)
}

func lookupWorkspaceTargetEntry(ctx context.Context, ws Workspace, path string) (patch.TargetEntry, error) {
	ent, err := ws.Lstat(ctx, path)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return patch.TargetEntry{}, nil
		}
		if errors.Is(err, ErrOutsideRoot) {
			return patch.TargetEntry{}, &patch.UnsafePathError{
				Path:   path,
				Reason: "symlink traversal or path outside workspace root",
				Cause:  err,
			}
		}
		return patch.TargetEntry{}, err
	}
	switch ent.Kind {
	case KindDirectory:
		return patch.TargetEntry{Present: true, Mode: object.ModeDir}, nil
	case KindSymlink:
		target, lErr := ws.Readlink(ctx, path)
		if lErr != nil {
			return patch.TargetEntry{}, lErr
		}
		return patch.TargetEntry{
			Present: true,
			Mode:    object.ModeSymlink,
			Content: []byte(target),
		}, nil
	case KindRegular:
		data, rErr := ws.ReadFile(ctx, path)
		if rErr != nil {
			return patch.TargetEntry{}, rErr
		}
		mode := object.ModeRegular
		if ent.Executable {
			mode = object.ModeExecutable
		}
		return patch.TargetEntry{
			Present: true,
			Mode:    mode,
			Content: data,
		}, nil
	default:
		return patch.TargetEntry{}, nil
	}
}

type worktreeTargetSource struct {
	idx          *index.Index
	ws           Workspace
	objs         object.Reader
	fl           Filter
	useStatCache bool
	statOpts     index.StatOptions
	format       object.Format
}

// NewWorktreeTargetSource adapts both an [*index.Index] snapshot and a
// [Workspace] into a [patch.TargetSource] supporting `TargetFiles`,
// `TargetCached`, `TargetIndexAndFiles`, and `IntentToAdd` with inbound content
// conversion agreement checks.
func NewWorktreeTargetSource(
	idx *index.Index,
	ws Workspace,
	objs object.Reader,
	fl Filter,
	useStatCache bool,
	statOpts index.StatOptions,
) patch.TargetSource {
	var fmtUse object.Format
	if idx != nil {
		fmtUse = idx.Format()
	} else if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
			fmtUse = f.Format()
		}
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	return &worktreeTargetSource{
		idx:          idx,
		ws:           ws,
		objs:         objs,
		fl:           fl,
		useStatCache: useStatCache,
		statOpts:     statOpts,
		format:       fmtUse,
	}
}

func (s *worktreeTargetSource) Format() object.Format {
	if s == nil {
		return object.FormatUnset
	}
	return s.format
}

func (s *worktreeTargetSource) HasIndexView() bool { return s.idx != nil }

func (s *worktreeTargetSource) LookupTarget(ctx context.Context, view patch.TargetView, path string) (patch.TargetEntry, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in WorktreeTargetSource.LookupTarget is misuse")
	}
	if err := ctx.Err(); err != nil {
		return patch.TargetEntry{}, err
	}
	if view == patch.TargetViewWorking {
		if s.ws == nil {
			return patch.TargetEntry{}, nil
		}
		we, err := lookupWorkspaceTargetEntry(ctx, s.ws, path)
		if err != nil {
			return patch.TargetEntry{}, err
		}
		// Preserve tracked executable/symlink mode when workspace lacks that filesystem
		// capability.
		if we.Present && s.idx != nil {
			props := s.ws.Properties()
			if ie, ok := s.idx.EntryStage(path, index.StageMerged); ok && !ie.Flags.IntentToAdd {
				if ie.Mode == object.ModeSymlink && !props.SupportsSymlinks && we.Mode == object.ModeRegular {
					we.Mode = object.ModeSymlink
				} else if !props.SupportsExecutable && (ie.Mode == object.ModeExecutable || ie.Mode == object.ModeRegular) && we.Mode == object.ModeRegular {
					we.Mode = ie.Mode
				}
			}
		}
		return we, nil
	}

	if s.idx == nil {
		return patch.TargetEntry{}, nil
	}
	e, ok := s.idx.EntryStage(path, index.StageMerged)
	if !ok || e.Mode == object.ModeDir {
		return patch.TargetEntry{}, nil
	}
	if e.Flags.IntentToAdd {
		return patch.TargetEntry{
			Present:     true,
			Mode:        e.Mode,
			ID:          e.ID,
			IntentToAdd: true,
		}, nil
	}
	if e.Mode == object.ModeGitlink {
		matches := false
		if s.ws != nil {
			if ent, lErr := s.ws.Lstat(ctx, path); lErr == nil && ent.Kind == KindDirectory {
				matches = true
			}
		}
		return patch.TargetEntry{
			Present:        true,
			Mode:           object.ModeGitlink,
			ID:             e.ID,
			HasMatchCheck:  true,
			MatchesWorking: matches,
		}, nil
	}

	if s.objs == nil {
		return patch.TargetEntry{}, &object.CapabilityUnavailableError{Capability: "object.Reader", Subject: path}
	}
	idxBytes, err := diff.ReaderContentSource(s.objs).Read(ctx, diff.Side{
		Present: true,
		Path:    path,
		Mode:    e.Mode,
		ID:      e.ID,
	})
	if err != nil {
		return patch.TargetEntry{}, err
	}

	matches := false
	if s.ws != nil {
		props := s.ws.Properties()
		ent, lErr := s.ws.Lstat(ctx, path)
		if lErr == nil {
			modeOK := false
			switch e.Mode {
			case object.ModeSymlink:
				modeOK = ent.Kind == KindSymlink || (!props.SupportsSymlinks && ent.Kind == KindRegular)
			default:
				modeOK = ent.Kind == KindRegular && (!props.SupportsExecutable || ((e.Mode == object.ModeExecutable) == ent.Executable))
			}
			if modeOK {
				effStat := s.statOpts
				effStat.CheckExecutable = effStat.CheckExecutable && props.SupportsExecutable
				effStat.SupportSymlinks = effStat.SupportSymlinks && props.SupportsSymlinks
				if s.useStatCache {
					if cmp, cErr := index.CompareStat(e, ent.Stat, effStat); cErr == nil && cmp.Verdict == index.StatMatches {
						matches = true
					}
				}
				if !matches {
					if e.Mode == object.ModeSymlink {
						var symBytes []byte
						if ent.Kind == KindSymlink {
							t, rErr := s.ws.Readlink(ctx, path)
							if rErr != nil {
								return patch.TargetEntry{}, rErr
							}
							symBytes = []byte(t)
						} else {
							symBytes, err = s.ws.ReadFile(ctx, path)
							if err != nil {
								return patch.TargetEntry{}, err
							}
						}
						matches = bytes.Equal(symBytes, idxBytes)
					} else {
						raw, rErr := s.ws.ReadFile(ctx, path)
						if rErr != nil {
							return patch.TargetEntry{}, rErr
						}
						if s.fl != nil {
							rc, cErr := s.fl.Convert(ctx, FilterRequest{Path: path, Direction: FilterClean}, bytes.NewReader(raw))
							if cErr != nil {
								return patch.TargetEntry{}, cErr
							}
							conv, crErr := io.ReadAll(rc)
							ccErr := rc.Close()
							if jErr := errors.Join(crErr, ccErr); jErr != nil {
								return patch.TargetEntry{}, jErr
							}
							raw = conv
						}
						blobObj, bErr := object.NewBlob(ctx, s.format, object.NewBytesContent(raw))
						if bErr != nil {
							return patch.TargetEntry{}, bErr
						}
						matches = blobObj.ID() == e.ID
					}
				}
			}
		} else if errors.Is(lErr, ErrOutsideRoot) {
			return patch.TargetEntry{}, &patch.UnsafePathError{
				Path:   path,
				Reason: "symlink traversal",
				Cause:  lErr,
			}
		} else if !errors.Is(lErr, ErrNoEntry) {
			return patch.TargetEntry{}, lErr
		}
	}

	return patch.TargetEntry{
		Present:        true,
		Mode:           e.Mode,
		ID:             e.ID,
		Content:        idxBytes,
		HasMatchCheck:  true,
		MatchesWorking: matches,
	}, nil
}

// PatchIndexInstallResult reports the mutations and persisted blob IDs of
// [Worktree.InstallPatchIndex].
type PatchIndexInstallResult struct {
	Mutations    index.MutationResult
	PersistedIDs []object.ID
}

// InstallPatchIndex installs a computed [patch.ApplicationReport] into w's
// index against baseSnap, persisting required blobs first and replacing the
// index once atomically while reporting persisted blob IDs even if replacement
// fails.
func (w *Worktree) InstallPatchIndex(
	ctx context.Context,
	baseSnap index.Snapshot,
	report patch.ApplicationReport,
	lockWait time.Duration,
) (PatchIndexInstallResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.InstallPatchIndex is misuse")
	}
	if report.CheckOnly {
		return PatchIndexInstallResult{}, &patch.InvalidApplyOptionsError{
			Option: "Report.CheckOnly",
			Reason: "check-only ApplicationReport cannot be installed",
		}
	}
	if err := ctx.Err(); err != nil {
		return PatchIndexInstallResult{}, err
	}
	if w.indexStore == nil {
		return PatchIndexInstallResult{}, &InvalidOptionsError{Option: "IndexStore", Reason: "Worktree has no configured index.Store"}
	}
	unlockOp, err := w.acquireOpLock(ctx, lockWait)
	if err != nil {
		return PatchIndexInstallResult{}, err
	}
	defer unlockOp()
	return w.installReportIntoIndex(ctx, baseSnap, report, w.filter, true, lockWait)
}

func (w *Worktree) installReportIntoIndex(
	ctx context.Context,
	baseSnap index.Snapshot,
	report patch.ApplicationReport,
	fl Filter,
	opAlreadyLocked bool,
	lockWait time.Duration,
) (PatchIndexInstallResult, error) {
	if !opAlreadyLocked {
		unlockOp, err := w.acquireOpLock(ctx, lockWait)
		if err != nil {
			return PatchIndexInstallResult{}, err
		}
		defer unlockOp()
	}
	if report.HasRejects() {
		return PatchIndexInstallResult{}, &patch.NotApplicableError{
			Condition: patch.ConditionHunkMismatch,
			Reason:    "cannot install ApplicationReport with rejected hunks into index",
		}
	}

	validator := w.PathValidator()
	workIdx := index.New(w.format)
	if baseSnap.Index != nil {
		if baseSnap.Index.Format() != w.format {
			return PatchIndexInstallResult{}, &object.FormatMismatchError{Expected: w.format, Actual: baseSnap.Index.Format()}
		}
		workIdx = baseSnap.Index.Clone()
	}
	if validator != nil && workIdx.Validator() == nil {
		workIdx.SetValidator(validator)
	}

	var blobsToPersist []object.Object
	var persistedIDs []object.ID
	seenPersist := make(map[object.ID]struct{})
	queueBlob := func(b object.Blob) {
		if b == nil {
			return
		}
		if _, ok := seenPersist[b.ID()]; !ok {
			seenPersist[b.ID()] = struct{}{}
			blobsToPersist = append(blobsToPersist, b)
			persistedIDs = append(persistedIDs, b.ID())
		}
	}

	type pendingSet struct {
		entry    index.Entry
		keepStat bool
	}
	var removals []string
	var conflictClears []string
	var conflictStages []index.Entry
	var sets []pendingSet

	var props WorkspaceProperties
	if w.ws != nil {
		props = w.ws.Properties()
	}

	for _, po := range report.Paths {
		if po.OldPresent && (!po.NewPresent || (po.Status != diff.StatusCopied && po.OldPath != po.NewPath)) {
			if err := CheckWorktreePath(po.OldPath, po.OldMode, validator); err != nil {
				return PatchIndexInstallResult{}, err
			}
			removals = append(removals, po.OldPath)
		}
		if !po.NewPresent {
			continue
		}
		if err := CheckWorktreePath(po.NewPath, po.NewMode, validator); err != nil {
			return PatchIndexInstallResult{}, err
		}

		if po.ConflictedThreeWay() {
			conflictClears = append(conflictClears, po.NewPath)
			stageMode := po.NewMode
			if stageMode == 0 {
				stageMode = object.ModeRegular
			}
			if po.ThreeWay.BaseBlob != nil {
				queueBlob(po.ThreeWay.BaseBlob)
				conflictStages = append(conflictStages, index.Entry{
					Path:  po.NewPath,
					Mode:  stageMode,
					ID:    po.ThreeWay.BaseBlob.ID(),
					Stage: index.StageBase,
				})
			}
			if po.ThreeWay.OursBlob != nil {
				queueBlob(po.ThreeWay.OursBlob)
				conflictStages = append(conflictStages, index.Entry{
					Path:  po.NewPath,
					Mode:  stageMode,
					ID:    po.ThreeWay.OursBlob.ID(),
					Stage: index.StageOurs,
				})
			}
			if po.ThreeWay.TheirsBlob != nil {
				queueBlob(po.ThreeWay.TheirsBlob)
				conflictStages = append(conflictStages, index.Entry{
					Path:  po.NewPath,
					Mode:  stageMode,
					ID:    po.ThreeWay.TheirsBlob.ID(),
					Stage: index.StageTheirs,
				})
			}
			continue
		}

		if po.NewMode == object.ModeGitlink {
			sets = append(sets, pendingSet{
				entry: index.Entry{
					Path:  po.NewPath,
					Mode:  object.ModeGitlink,
					ID:    po.ResultGitlinkID,
					Stage: index.StageMerged,
				},
			})
			continue
		}

		bObj, err := object.NewBlob(ctx, w.format, object.NewBytesContent(po.ResultContent))
		if err != nil {
			return PatchIndexInstallResult{}, err
		}
		queueBlob(bObj)

		// Refresh cached stat ONLY when the staged blob still matches the current
		// workspace file!
		var nextStat index.Stat
		keepStat := false
		if w.ws != nil {
			if ent, lErr := w.ws.Lstat(ctx, po.NewPath); lErr == nil && (ent.Kind == KindRegular || ent.Kind == KindSymlink) {
				fileID, _, fErr := w.computeStoredBlobIDNoWrite(ctx, po.NewPath, ent, props, fl, po.NewMode)
				if fErr == nil && fileID == bObj.ID() {
					nextStat = index.StatFromObserved(ent.Stat)
					keepStat = true
				}
			}
		}
		sets = append(sets, pendingSet{
			entry: index.Entry{
				Path:  po.NewPath,
				Mode:  po.NewMode,
				ID:    bObj.ID(),
				Stage: index.StageMerged,
				Stat:  nextStat,
			},
			keepStat: keepStat,
		})
	}

	// Publish all newly created blobs BEFORE replacing the index.
	if len(blobsToPersist) > 0 {
		if err := w.objs.Persist(ctx, blobsToPersist...); err != nil {
			return PatchIndexInstallResult{}, err
		}
	}

	var mut index.MutationResult
	if len(removals) > 0 {
		rmRes, err := workIdx.Remove(removals...)
		if err != nil {
			return PatchIndexInstallResult{PersistedIDs: persistedIDs}, err
		}
		mut.Removed = append(mut.Removed, rmRes.Removed...)
	}
	if len(conflictClears) > 0 {
		rmRes, err := workIdx.Remove(conflictClears...)
		if err != nil {
			return PatchIndexInstallResult{PersistedIDs: persistedIDs}, err
		}
		mut.Removed = append(mut.Removed, rmRes.Removed...)
	}
	for _, ce := range conflictStages {
		sub, err := workIdx.SetWithOptions(ce, index.SetOptions{ReplaceDirectoryFile: true})
		if err != nil {
			return PatchIndexInstallResult{PersistedIDs: persistedIDs}, err
		}
		mut.Added = append(mut.Added, sub.Added...)
		mut.Updated = append(mut.Updated, sub.Updated...)
		mut.Removed = append(mut.Removed, sub.Removed...)
	}
	for _, ps := range sets {
		sub, err := workIdx.SetWithOptions(ps.entry, index.SetOptions{
			ReplaceDirectoryFile: true,
			KeepStat:             ps.keepStat,
		})
		if err != nil {
			return PatchIndexInstallResult{PersistedIDs: persistedIDs}, err
		}
		mut.Added = append(mut.Added, sub.Added...)
		mut.Updated = append(mut.Updated, sub.Updated...)
		mut.Removed = append(mut.Removed, sub.Removed...)
	}

	if _, err := w.indexStore.ReplaceIndex(ctx, baseSnap, workIdx); err != nil {
		return PatchIndexInstallResult{PersistedIDs: persistedIDs}, err
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return PatchIndexInstallResult{Mutations: mut, PersistedIDs: persistedIDs}, err
	}
	return PatchIndexInstallResult{
		Mutations:    mut,
		PersistedIDs: persistedIDs,
	}, nil
}

// BoundFileSet captures per-path workspace observations so
// [Worktree.InstallPatchFiles] and [InstallPatchBareFiles] refuse stale targets
// when any bound path changed after computation.
type BoundFileSet struct {
	obs map[string]boundFileObservation
}

// ObservePatchFiles snapshots workspace file observations for paths so a
// subsequent [Worktree.InstallPatchFiles] or [InstallPatchBareFiles] call can
// verify staleness before mutating files.
func ObservePatchFiles(ctx context.Context, ws Workspace, fl Filter, paths ...string) (BoundFileSet, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in ObservePatchFiles is misuse")
	}
	if err := ctx.Err(); err != nil {
		return BoundFileSet{}, err
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	out := BoundFileSet{obs: make(map[string]boundFileObservation, len(paths))}
	if ws == nil {
		return out, nil
	}
	for _, p := range paths {
		if p == "" {
			continue
		}
		obs, err := observeStandaloneFile(ctx, ws, fl, p)
		if err != nil {
			return BoundFileSet{}, err
		}
		out.obs[p] = obs
	}
	return out, nil
}

func workspaceBlobFormat(ws Workspace) object.Format {
	if fmtProvider, ok := ws.(object.Formatter); ok && fmtProvider != nil && fmtProvider.Format().Valid() {
		return fmtProvider.Format()
	}
	return object.SHA1
}

func observeStandaloneFile(ctx context.Context, ws Workspace, fl Filter, path string) (boundFileObservation, error) {
	ent, err := ws.Lstat(ctx, path)
	if err != nil {
		if errors.Is(err, ErrOutsideRoot) {
			return boundFileObservation{}, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: err}
		}
		if errors.Is(err, ErrNoEntry) {
			return boundFileObservation{present: false}, nil
		}
		return boundFileObservation{}, err
	}
	obs := boundFileObservation{
		present: true,
		kind:    ent.Kind,
		exec:    ent.Executable,
		size:    ent.Size,
		stat:    ent.Stat,
	}
	format := workspaceBlobFormat(ws)
	if ent.Kind == KindRegular {
		raw, rErr := ws.ReadFile(ctx, path)
		if rErr != nil {
			return boundFileObservation{}, rErr
		}
		if fl != nil {
			rc, cErr := fl.Convert(ctx, FilterRequest{Path: path, Direction: FilterClean}, bytes.NewReader(raw))
			if cErr != nil {
				return boundFileObservation{}, cErr
			}
			conv, crErr := io.ReadAll(rc)
			ccErr := rc.Close()
			if jErr := errors.Join(crErr, ccErr); jErr != nil {
				return boundFileObservation{}, jErr
			}
			raw = conv
		}
		bObj, bErr := object.NewBlob(ctx, format, object.NewBytesContent(raw))
		if bErr == nil {
			obs.blobID = bObj.ID()
			obs.hasID = true
		}
	} else if ent.Kind == KindSymlink {
		target, lErr := ws.Readlink(ctx, path)
		if lErr != nil {
			return boundFileObservation{}, lErr
		}
		bObj, bErr := object.NewBlob(ctx, format, object.NewBytesContent([]byte(target)))
		if bErr == nil {
			obs.blobID = bObj.ID()
			obs.hasID = true
		}
	}
	return obs, nil
}

// BarePatchInstallOptions configures standalone non-worktree
// [InstallPatchBareFiles].
type BarePatchInstallOptions struct {
	Bound         BoundFileSet
	Filter        Filter
	ReadOnly      ReadOnlyRule
	PathValidator index.EntryValidator
}

// DefaultBarePatchInstallOptions returns zero-value [BarePatchInstallOptions].
func DefaultBarePatchInstallOptions() BarePatchInstallOptions {
	return BarePatchInstallOptions{}
}

// PatchFileInstallResult reports the removed and written paths, guarantee, and
// any persisted or staged artifacts of [Worktree.InstallPatchFiles] or
// [InstallPatchBareFiles].
type PatchFileInstallResult struct {
	Guarantee      MutationGuarantee
	RemovedPaths   []string
	WrittenPaths   []string
	CompletedPaths []string
	PersistedIDs   []object.ID
	IndexUpdated   bool
}

// InstallPatchBareFiles installs a computed [patch.ApplicationReport] into a
// bare [Workspace] that has no index, no HEAD, and no operation state,
// executing removals first and then atomic writes in sorted order while
// checking bound file observations upfront and reporting removed and installed
// paths at every ending.
func InstallPatchBareFiles(
	ctx context.Context,
	ws Workspace,
	report patch.ApplicationReport,
	opts BarePatchInstallOptions,
) (PatchFileInstallResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in InstallPatchBareFiles is misuse")
	}
	if ws == nil {
		return PatchFileInstallResult{}, &InvalidOptionsError{Option: "Workspace", Reason: "nil Workspace"}
	}
	if report.CheckOnly {
		return PatchFileInstallResult{}, &patch.InvalidApplyOptionsError{
			Option: "Report.CheckOnly",
			Reason: "check-only ApplicationReport cannot be installed",
		}
	}
	if err := ctx.Err(); err != nil {
		return PatchFileInstallResult{}, err
	}

	validator := normEntryValidator(opts.PathValidator)
	roRule := normReadOnlyRule(opts.ReadOnly)
	fl := opts.Filter
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	props := ws.Properties()

	type writeOp struct {
		path       string
		mode       object.Mode
		content    []byte
		readOnly   bool
		conflicted bool
	}
	removalSet := make(map[string]struct{})
	writeMap := make(map[string]writeOp)

	for _, po := range report.Paths {
		if po.ConflictedThreeWay() && !po.HasResultContent {
			return PatchFileInstallResult{}, &patch.InvalidApplyOptionsError{
				Path:   po.EffectivePath(),
				Option: "Report.Paths",
				Reason: "conflicted three-way PathOutcome requires materialized ResultContent to install into files",
			}
		}
		if po.OldPresent && (!po.NewPresent || (po.Status != diff.StatusCopied && po.OldPath != po.NewPath)) {
			if err := CheckWorktreePath(po.OldPath, po.OldMode, validator); err != nil {
				return PatchFileInstallResult{}, err
			}
			removalSet[po.OldPath] = struct{}{}
			delete(writeMap, po.OldPath)
		}
		if po.NewPresent {
			if err := CheckWorktreePath(po.NewPath, po.NewMode, validator); err != nil {
				return PatchFileInstallResult{}, err
			}
			if po.NewMode == object.ModeGitlink {
				// Native file-only apply ignores gitlink commit content and leaves directory
				// as-is.
				delete(removalSet, po.NewPath)
				continue
			}
			ro := false
			if roRule != nil && po.NewMode != object.ModeSymlink {
				var rErr error
				ro, rErr = roRule.IsReadOnly(ctx, po.NewPath)
				if rErr != nil {
					return PatchFileInstallResult{}, rErr
				}
			}
			delete(removalSet, po.NewPath)
			writeMap[po.NewPath] = writeOp{
				path:       po.NewPath,
				mode:       po.NewMode,
				content:    bytes.Clone(po.ResultContent),
				readOnly:   ro,
				conflicted: po.ConflictedThreeWay(),
			}
		}
	}

	var writePaths []string
	for p := range writeMap {
		writePaths = append(writePaths, p)
	}
	slices.Sort(writePaths)
	if err := checkRepresentablePaths(writePaths, props); err != nil {
		return PatchFileInstallResult{}, err
	}

	// Verify bound file observations BEFORE first removal or write.
	if len(opts.Bound.obs) > 0 {
		var stalePaths []string
		boundKeys := make([]string, 0, len(opts.Bound.obs))
		for k := range opts.Bound.obs {
			boundKeys = append(boundKeys, k)
		}
		slices.Sort(boundKeys)
		for _, p := range boundKeys {
			curObs, oErr := observeStandaloneFile(ctx, ws, fl, p)
			if oErr != nil {
				return PatchFileInstallResult{}, oErr
			}
			if !fileObservationsMatch(opts.Bound.obs[p], curObs, props) {
				stalePaths = append(stalePaths, p)
			}
		}
		if len(stalePaths) > 0 {
			return PatchFileInstallResult{}, &StalePlanError{
				Parts:  []string{"workspace"},
				Paths:  stalePaths,
				Reason: "bound workspace files changed before bare patch installation",
			}
		}
	}

	var removalPaths []string
	for rp := range removalSet {
		removalPaths = append(removalPaths, rp)
	}
	slices.Sort(removalPaths)

	res := PatchFileInstallResult{Guarantee: GuaranteePerFileUnderIndexLock}
	targetWS := ws
	var stagedTreeWS *TreeWorkspace
	if origTreeWS, isTreeWS := ws.(*TreeWorkspace); isTreeWS {
		res.Guarantee = GuaranteeAtomic
		stagedTreeWS = origTreeWS.Clone()
		targetWS = stagedTreeWS
	}

	// Execute removals FIRST, then writes in sorted order.
	for _, rp := range removalPaths {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if err := targetWS.Remove(ctx, rp); err != nil && !errors.Is(err, ErrNoEntry) {
			if errors.Is(err, ErrOutsideRoot) {
				return res, &UnsafePathError{Path: rp, Rule: "symlink-traversal", Cause: err}
			}
			return res, err
		}
		pruneEmptyAncestorDirs(ctx, targetWS, rp)
		res.RemovedPaths = append(res.RemovedPaths, rp)
		if stagedTreeWS == nil {
			res.CompletedPaths = append(res.CompletedPaths, rp)
		}
	}

	for _, wp := range writePaths {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		op := writeMap[wp]
		applyFl := fl
		if op.conflicted {
			applyFl = nil
		}
		if err := writeRawOrConvertedFile(ctx, targetWS, props, applyFl, op.path, op.mode, op.content, object.ID{}, op.readOnly); err != nil {
			return res, err
		}
		res.WrittenPaths = append(res.WrittenPaths, wp)
		if stagedTreeWS == nil {
			res.CompletedPaths = append(res.CompletedPaths, wp)
		}
	}
	if stagedTreeWS != nil {
		ws.(*TreeWorkspace).replaceStateFrom(stagedTreeWS)
		res.CompletedPaths = append(res.CompletedPaths, res.RemovedPaths...)
		res.CompletedPaths = append(res.CompletedPaths, res.WrittenPaths...)
	}
	return res, nil
}

func writeRawOrConvertedFile(
	ctx context.Context,
	ws Workspace,
	props WorkspaceProperties,
	fl Filter,
	path string,
	mode object.Mode,
	storedBytes []byte,
	treeBlobID object.ID,
	markReadOnly bool,
) error {
	// Check ancestor components for symlink traversal before writing.
	parts := strings.Split(path, "/")
	for i := 1; i < len(parts); i++ {
		anc := strings.Join(parts[:i], "/")
		if ancEnt, lErr := ws.Lstat(ctx, anc); lErr == nil && ancEnt.Kind == KindSymlink {
			return &UnsafePathError{Path: path, Rule: "symlink-traversal"}
		}
	}

	if mode == object.ModeSymlink {
		if props.SupportsSymlinks {
			if slash := strings.LastIndexByte(path, '/'); slash > 0 {
				if mErr := ws.MkdirAll(ctx, path[:slash]); mErr != nil {
					if errors.Is(mErr, ErrOutsideRoot) {
						return &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: mErr}
					}
					return mErr
				}
			}
			if sErr := ws.PutSymlink(ctx, path, string(storedBytes), true); sErr != nil {
				if errors.Is(sErr, ErrOutsideRoot) {
					return &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: sErr}
				}
				return sErr
			}
			return nil
		}
		wErr := ws.WriteFile(ctx, path, bytes.NewReader(storedBytes), WriteOptions{
			Executable:    false,
			ReadOnly:      markReadOnly,
			CreateParents: true,
		})
		if wErr != nil && errors.Is(wErr, ErrOutsideRoot) {
			return &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: wErr}
		}
		return wErr
	}

	var stream io.Reader = bytes.NewReader(storedBytes)
	var fCloser io.Closer
	eofReader := &eofCloseReader{
		r: stream,
		closeFn: func() error {
			if fCloser != nil {
				err := fCloser.Close()
				fCloser = nil
				return err
			}
			return nil
		},
	}
	defer func() { _ = eofReader.closeOnce() }()
	if fl != nil {
		converted, cErr := fl.Convert(ctx, FilterRequest{
			Path:       path,
			Direction:  FilterSmudge,
			TreeBlobID: treeBlobID,
		}, stream)
		if cErr != nil {
			return cErr
		}
		fCloser = converted
		eofReader.r = converted
	}
	wErr := ws.WriteFile(ctx, path, eofReader, WriteOptions{
		Executable:    mode == object.ModeExecutable && props.SupportsExecutable,
		ReadOnly:      markReadOnly,
		CreateParents: true,
	})
	fCloseErr := eofReader.closeOnce()
	if wErr != nil {
		if errors.Is(wErr, ErrOutsideRoot) {
			return &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: wErr}
		}
		if eofReader.streamErr != nil && errors.Is(wErr, eofReader.streamErr) {
			return eofReader.streamErr
		}
		return errors.Join(wErr, fCloseErr)
	}
	if fCloseErr != nil {
		return fCloseErr
	}
	if markReadOnly {
		if ent, lErr := ws.Lstat(ctx, path); lErr == nil && !ent.ReadOnly {
			_ = ws.Remove(ctx, path)
			return &NotRepresentableError{
				Paths:    []string{path},
				Property: "read-only",
				Reason:   "workspace does not support read-only file marks",
			}
		}
	}
	return nil
}

// PatchFileInstallOptions configures [Worktree.InstallPatchFiles].
type PatchFileInstallOptions struct {
	BaseIndex        *index.Snapshot
	BoundFiles       BoundFileSet
	UpdateIndex      bool
	Filter           Filter
	ReadOnly         ReadOnlyRule
	PathValidator    index.EntryValidator
	ConflictRecorder ConflictRecorder
	AutoUpdateRerere bool
	LockWaitBound    time.Duration
}

// DefaultPatchFileInstallOptions returns zero-value [PatchFileInstallOptions].
func DefaultPatchFileInstallOptions() PatchFileInstallOptions {
	return PatchFileInstallOptions{}
}

// InstallPatchFiles installs a computed [patch.ApplicationReport] into w's
// workspace (and w's index when UpdateIndex is true or IntentToAdd entries are
// produced), using atomic all-at-once installation on [*TreeWorkspace] and
// per-file installation under `index.lock` on directory workspaces.
func (w *Worktree) InstallPatchFiles(
	ctx context.Context,
	report patch.ApplicationReport,
	opts PatchFileInstallOptions,
) (PatchFileInstallResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.InstallPatchFiles is misuse")
	}
	if report.CheckOnly {
		return PatchFileInstallResult{}, &patch.InvalidApplyOptionsError{
			Option: "Report.CheckOnly",
			Reason: "check-only ApplicationReport cannot be installed",
		}
	}
	if err := ctx.Err(); err != nil {
		return PatchFileInstallResult{}, err
	}
	if w.ws == nil {
		return PatchFileInstallResult{}, &WorkspaceError{Kind: ErrNoEntry, Op: "install-patch-files"}
	}
	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return PatchFileInstallResult{}, err
	}
	defer unlockOp()
	return w.installPatchFilesLocked(ctx, report, opts)
}

func (w *Worktree) installPatchFilesLocked(
	ctx context.Context,
	report patch.ApplicationReport,
	opts PatchFileInstallOptions,
) (PatchFileInstallResult, error) {
	fl := opts.Filter
	if fl == nil {
		fl = w.filter
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	validator := normEntryValidator(opts.PathValidator)
	if validator == nil {
		validator = w.PathValidator()
	}
	roRule := normReadOnlyRule(opts.ReadOnly)
	props := w.ws.Properties()
	guarantee := w.guaranteeForWorkspace()

	hasIntentToAdd := false
	for _, po := range report.Paths {
		if po.IntentToAdd && po.NewPresent {
			hasIntentToAdd = true
			break
		}
	}
	needIndex := (opts.UpdateIndex || hasIntentToAdd) && w.indexStore != nil

	var lease index.Lease
	var workIdx *index.Index
	committedLease := false
	if needIndex {
		var lErr error
		lease, lErr = w.indexStore.LockIndex(ctx, opts.LockWaitBound)
		if lErr != nil {
			return PatchFileInstallResult{}, lErr
		}
		defer func() {
			if !committedLease {
				_ = lease.Rollback()
			}
		}()
		curSnap := lease.Snapshot()
		if opts.BaseIndex != nil && !index.SnapshotEqualValue(curSnap, *opts.BaseIndex) {
			return PatchFileInstallResult{}, &index.ReplacedError{
				Reason: "index changed between patch computation and installation",
			}
		}
		workIdx = index.New(w.format)
		if curSnap.Index != nil {
			workIdx = curSnap.Index.Clone()
		}
		if validator != nil && workIdx.Validator() == nil {
			workIdx.SetValidator(validator)
		}
	}

	// Verify bound workspace file observations BEFORE first change.
	if len(opts.BoundFiles.obs) > 0 {
		var stalePaths []string
		bKeys := make([]string, 0, len(opts.BoundFiles.obs))
		for k := range opts.BoundFiles.obs {
			bKeys = append(bKeys, k)
		}
		slices.Sort(bKeys)
		for _, p := range bKeys {
			curObs, oErr := observeStandaloneFile(ctx, w.ws, fl, p)
			if oErr != nil {
				return PatchFileInstallResult{}, oErr
			}
			if !fileObservationsMatch(opts.BoundFiles.obs[p], curObs, props) {
				stalePaths = append(stalePaths, p)
			}
		}
		if len(stalePaths) > 0 {
			return PatchFileInstallResult{}, &StalePlanError{
				Parts:  []string{"workspace"},
				Paths:  stalePaths,
				Reason: "bound workspace files changed between patch computation and installation",
			}
		}
	}

	type fileWrite struct {
		path       string
		mode       object.Mode
		content    []byte
		blobID     object.ID
		readOnly   bool
		conflicted bool
	}
	removalSet := make(map[string]struct{})
	writeMap := make(map[string]fileWrite)
	var blobsToPersist []object.Object
	var persistedIDs []object.ID
	seenPersist := make(map[object.ID]struct{})
	queueBlob := func(b object.Blob) {
		if b == nil {
			return
		}
		if _, ok := seenPersist[b.ID()]; !ok {
			seenPersist[b.ID()] = struct{}{}
			blobsToPersist = append(blobsToPersist, b)
			persistedIDs = append(persistedIDs, b.ID())
		}
	}

	var conflictedPaths []string
	for _, po := range report.Paths {
		if po.ConflictedThreeWay() && !po.HasResultContent {
			return PatchFileInstallResult{}, &patch.InvalidApplyOptionsError{
				Path:   po.EffectivePath(),
				Option: "Report.Paths",
				Reason: "conflicted three-way PathOutcome requires materialized ResultContent to install into workspace",
			}
		}
		if po.OldPresent && (!po.NewPresent || (po.Status != diff.StatusCopied && po.OldPath != po.NewPath)) {
			if err := CheckWorktreePath(po.OldPath, po.OldMode, validator); err != nil {
				return PatchFileInstallResult{}, err
			}
			removalSet[po.OldPath] = struct{}{}
			delete(writeMap, po.OldPath)
		}
		if !po.NewPresent {
			continue
		}
		if err := CheckWorktreePath(po.NewPath, po.NewMode, validator); err != nil {
			return PatchFileInstallResult{}, err
		}
		if po.NewMode == object.ModeGitlink {
			delete(removalSet, po.NewPath)
			continue
		}
		ro := false
		if roRule != nil && po.NewMode != object.ModeSymlink {
			var rErr error
			ro, rErr = roRule.IsReadOnly(ctx, po.NewPath)
			if rErr != nil {
				return PatchFileInstallResult{}, rErr
			}
		}
		var bID object.ID
		if opts.UpdateIndex {
			if po.ConflictedThreeWay() {
				conflictedPaths = append(conflictedPaths, po.NewPath)
				queueBlob(po.ThreeWay.BaseBlob)
				queueBlob(po.ThreeWay.OursBlob)
				queueBlob(po.ThreeWay.TheirsBlob)
			} else {
				bObj, bErr := object.NewBlob(ctx, w.format, object.NewBytesContent(po.ResultContent))
				if bErr != nil {
					return PatchFileInstallResult{}, bErr
				}
				queueBlob(bObj)
				bID = bObj.ID()
			}
		}
		delete(removalSet, po.NewPath)
		writeMap[po.NewPath] = fileWrite{
			path:       po.NewPath,
			mode:       po.NewMode,
			content:    bytes.Clone(po.ResultContent),
			blobID:     bID,
			readOnly:   ro,
			conflicted: po.ConflictedThreeWay(),
		}
	}

	var writePaths []string
	for p := range writeMap {
		writePaths = append(writePaths, p)
	}
	slices.Sort(writePaths)
	if err := checkRepresentablePaths(writePaths, props); err != nil {
		return PatchFileInstallResult{}, err
	}

	if len(blobsToPersist) > 0 {
		if err := w.objs.Persist(ctx, blobsToPersist...); err != nil {
			return PatchFileInstallResult{}, err
		}
	}

	var removalPaths []string
	for rp := range removalSet {
		removalPaths = append(removalPaths, rp)
	}
	slices.Sort(removalPaths)

	res := PatchFileInstallResult{
		Guarantee:    guarantee,
		PersistedIDs: persistedIDs,
	}

	// Atomic workspace branch (`*TreeWorkspace`):
	targetWS := w.ws
	var stagedTreeWS *TreeWorkspace
	if origTreeWS, isTree := w.ws.(*TreeWorkspace); isTree {
		stagedTreeWS = origTreeWS.Clone()
		targetWS = stagedTreeWS
	}

	// Pre-validate index updates and record durable installing transition BEFORE
	// the first removal or file write.
	var beforePaths map[string]SavedPathState
	var beforeIdx *index.Index
	var plannedAfterIdx *index.Index
	if workIdx != nil {
		beforeIdx = workIdx.Clone()
		plannedAfterIdx = workIdx.Clone()
		if err := applyPatchReportToIndex(plannedAfterIdx, w.format, report.Paths, opts.UpdateIndex, func(p string) object.ID {
			return writeMap[p].blobID
		}, nil); err != nil {
			return res, err
		}
	}
	if len(conflictedPaths) > 0 {
		beforePaths = make(map[string]SavedPathState)
		plannedAfterPaths := make(map[string]SavedPathState)
		for _, p := range removalPaths {
			ps, sErr := w.captureSavedPathState(ctx, p, fl)
			if sErr != nil {
				return res, sErr
			}
			beforePaths[p] = ps
			plannedAfterPaths[p] = SavedPathState{Present: false}
		}
		for _, p := range writePaths {
			ps, sErr := w.captureSavedPathState(ctx, p, fl)
			if sErr != nil {
				return res, sErr
			}
			beforePaths[p] = ps
			fw := writeMap[p]
			switch {
			case fw.mode == object.ModeSymlink && props.SupportsSymlinks:
				plannedAfterPaths[p] = SavedPathState{
					Present:       true,
					Kind:          KindSymlink,
					Mode:          object.ModeSymlink,
					BlobID:        fw.blobID,
					SymlinkTarget: string(fw.content),
				}
			case !fw.conflicted && fl != nil && fw.mode != object.ModeSymlink:
				rc, cErr := fl.Convert(ctx, FilterRequest{Path: p, Direction: FilterSmudge, TreeBlobID: fw.blobID}, bytes.NewReader(fw.content))
				if cErr != nil {
					return res, cErr
				}
				smudgedBytes, rdErr := io.ReadAll(rc)
				clErr := rc.Close()
				if jErr := errors.Join(rdErr, clErr); jErr != nil {
					return res, jErr
				}
				plannedAfterPaths[p] = SavedPathState{
					Present:       true,
					Kind:          KindRegular,
					Mode:          fw.mode,
					BlobID:        fw.blobID,
					ReadOnly:      fw.readOnly,
					HasExactBytes: true,
					ExactBytes:    smudgedBytes,
				}
			default:
				plannedAfterPaths[p] = SavedPathState{
					Present:       true,
					Kind:          KindRegular,
					Mode:          fw.mode,
					BlobID:        fw.blobID,
					ReadOnly:      fw.readOnly,
					HasExactBytes: true,
					ExactBytes:    bytes.Clone(fw.content),
				}
			}
		}
		w.coord.frameMu.Lock()
		w.coord.activeTransition = &TransitionRecord{
			Operation:      "patch-apply",
			Phase:          PhaseInstalling,
			BeforeIndex:    beforeIdx.Clone(),
			AfterIndex:     plannedAfterIdx,
			BeforePaths:    beforePaths,
			AfterPaths:     plannedAfterPaths,
			RerereSelected: opts.ConflictRecorder != nil,
		}
		w.coord.frameMu.Unlock()
	}

	for _, rp := range removalPaths {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if err := targetWS.Remove(ctx, rp); err != nil && !errors.Is(err, ErrNoEntry) {
			if errors.Is(err, ErrOutsideRoot) {
				return res, &UnsafePathError{Path: rp, Rule: "symlink-traversal", Cause: err}
			}
			return res, err
		}
		pruneEmptyAncestorDirs(ctx, targetWS, rp)
		res.RemovedPaths = append(res.RemovedPaths, rp)
		if stagedTreeWS == nil {
			res.CompletedPaths = append(res.CompletedPaths, rp)
		}
	}

	writtenStats := make(map[string]index.Stat, len(writePaths))
	for _, wp := range writePaths {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		fw := writeMap[wp]
		// Conflicted marker bytes are already rendered workspace text; clean
		// stored-form bytes run outbound FilterSmudge.
		applyFl := fl
		if fw.conflicted {
			applyFl = nil
		}
		if err := writeRawOrConvertedFile(ctx, targetWS, props, applyFl, fw.path, fw.mode, fw.content, fw.blobID, fw.readOnly); err != nil {
			return res, err
		}
		if ent, lErr := targetWS.Lstat(ctx, wp); lErr == nil {
			writtenStats[wp] = index.StatFromObserved(ent.Stat)
		}
		res.WrittenPaths = append(res.WrittenPaths, wp)
		if stagedTreeWS == nil {
			res.CompletedPaths = append(res.CompletedPaths, wp)
		}
	}

	if workIdx != nil {
		if err := applyPatchReportToIndex(workIdx, w.format, report.Paths, opts.UpdateIndex, func(p string) object.ID {
			return writeMap[p].blobID
		}, writtenStats); err != nil {
			return res, err
		}
	}

	// Post-installation ConflictRecorder phase.
	rrSess := w.newMergeRRSession(opts.LockWaitBound)
	defer rrSess.close()
	var rrRes ConflictRecordResult
	if len(conflictedPaths) > 0 && opts.ConflictRecorder != nil && workIdx != nil {
		slices.Sort(conflictedPaths)
		conflictedPaths = slices.Compact(conflictedPaths)
		var rErr error
		rrRes, rErr = opts.ConflictRecorder.RecordConflicts(ctx, ConflictRecordRequest{
			Operation:       "patch-apply",
			ConflictedPaths: slices.Clone(conflictedPaths),
			Index:           workIdx.Clone(),
			Workspace:       targetWS,
			Objects:         w.objs,
			Filter:          fl,
			AutoUpdate:      opts.AutoUpdateRerere,
			LockWaitBound:   opts.LockWaitBound,
			AcquireMergeRR:  rrSess.acquire,
		})
		if rErr != nil {
			return res, rErr
		}
		if err := w.stageRecorderAutoUpdates(ctx, targetWS, props, fl, workIdx, &rrRes, &res.PersistedIDs); err != nil {
			return res, err
		}
	}

	if len(conflictedPaths) > 0 {
		afterPaths := make(map[string]SavedPathState, len(beforePaths))
		for p := range beforePaths {
			ps, sErr := captureWorkspacePathStateFromWS(ctx, targetWS, w.format, p, fl)
			if sErr != nil {
				return res, sErr
			}
			afterPaths[p] = ps
		}
		w.coord.frameMu.Lock()
		if w.coord.activeTransition != nil {
			w.coord.activeTransition.AfterIndex = workIdx.Clone()
			w.coord.activeTransition.AfterPaths = afterPaths
			w.coord.activeTransition.RerereRan = opts.ConflictRecorder != nil
			w.coord.activeTransition.HasMergeRR = rrRes.HasMergeRR
			w.coord.activeTransition.MergeRRBytes = bytes.Clone(rrRes.MergeRRBytes)
		}
		w.coord.frameMu.Unlock()

		if rrRes.HasMergeRR {
			if err := rrSess.publish(ctx, rrRes.MergeRRBytes); err != nil {
				return res, err
			}
		}
	}

	if stagedTreeWS != nil {
		w.ws.(*TreeWorkspace).replaceStateFrom(stagedTreeWS)
		res.CompletedPaths = append(res.CompletedPaths, res.RemovedPaths...)
		res.CompletedPaths = append(res.CompletedPaths, res.WrittenPaths...)
	}

	if lease != nil {
		if _, err := lease.Commit(ctx, workIdx); err != nil {
			return res, err
		}
		committedLease = true
		res.IndexUpdated = true
	}

	if len(conflictedPaths) > 0 {
		w.coord.frameMu.Lock()
		w.coord.activeTransition = nil
		w.coord.frameMu.Unlock()
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return res, err
	}
	return res, nil
}

type mergeRRSession struct {
	w         *Worktree
	waitBound time.Duration
	stTree    statefiles.WritableStateTree
	closer    io.Closer
	lock      statefiles.StateLock
	acquired  bool
	present   bool
	data      []byte
}

func (w *Worktree) newMergeRRSession(waitBound time.Duration) *mergeRRSession {
	return &mergeRRSession{w: w, waitBound: waitBound}
}

func applyPatchReportToIndex(
	idx *index.Index,
	format object.Format,
	paths []patch.PathOutcome,
	updateIndex bool,
	blobIDOf func(path string) object.ID,
	writtenStats map[string]index.Stat,
) error {
	for _, po := range paths {
		if updateIndex {
			if po.OldPresent && (!po.NewPresent || (po.Status != diff.StatusCopied && po.OldPath != po.NewPath)) {
				if _, err := idx.Remove(po.OldPath); err != nil {
					return err
				}
			}
			if !po.NewPresent {
				continue
			}
			if po.ConflictedThreeWay() {
				if _, err := idx.Remove(po.NewPath); err != nil {
					return err
				}
				stageMode := po.NewMode
				if stageMode == 0 {
					stageMode = object.ModeRegular
				}
				if po.ThreeWay.BaseBlob != nil {
					if _, err := idx.SetWithOptions(index.Entry{
						Path: po.NewPath, Mode: stageMode, ID: po.ThreeWay.BaseBlob.ID(), Stage: index.StageBase,
					}, index.SetOptions{ReplaceDirectoryFile: true}); err != nil {
						return err
					}
				}
				if po.ThreeWay.OursBlob != nil {
					if _, err := idx.SetWithOptions(index.Entry{
						Path: po.NewPath, Mode: stageMode, ID: po.ThreeWay.OursBlob.ID(), Stage: index.StageOurs,
					}, index.SetOptions{ReplaceDirectoryFile: true}); err != nil {
						return err
					}
				}
				if po.ThreeWay.TheirsBlob != nil {
					if _, err := idx.SetWithOptions(index.Entry{
						Path: po.NewPath, Mode: stageMode, ID: po.ThreeWay.TheirsBlob.ID(), Stage: index.StageTheirs,
					}, index.SetOptions{ReplaceDirectoryFile: true}); err != nil {
						return err
					}
				}
				continue
			}
			if po.NewMode == object.ModeGitlink {
				if _, err := idx.SetWithOptions(index.Entry{
					Path: po.NewPath, Mode: object.ModeGitlink, ID: po.ResultGitlinkID, Stage: index.StageMerged,
				}, index.SetOptions{ReplaceDirectoryFile: true}); err != nil {
					return err
				}
				continue
			}
			st, hasSt := writtenStats[po.NewPath]
			if _, err := idx.SetWithOptions(index.Entry{
				Path:  po.NewPath,
				Mode:  po.NewMode,
				ID:    blobIDOf(po.NewPath),
				Stage: index.StageMerged,
				Stat:  st,
			}, index.SetOptions{ReplaceDirectoryFile: true, KeepStat: hasSt}); err != nil {
				return err
			}
		} else if po.IntentToAdd && po.NewPresent && po.NewMode != object.ModeGitlink {
			if _, exists := idx.EntryStage(po.NewPath, index.StageMerged); !exists && !idx.IsPathConflicted(po.NewPath) {
				if _, err := idx.SetWithOptions(index.Entry{
					Path:  po.NewPath,
					Mode:  po.NewMode,
					ID:    format.EmptyBlobID(),
					Stage: index.StageMerged,
					Flags: index.Flags{IntentToAdd: true},
				}, index.SetOptions{ReplaceDirectoryFile: true}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *mergeRRSession) acquire(ctx context.Context) ([]byte, bool, error) {
	if s.acquired {
		return bytes.Clone(s.data), s.present, nil
	}
	stTree, closer, _, err := s.w.openWritableState(ctx)
	if err != nil {
		return nil, false, err
	}
	lock, lErr := stTree.AcquireLock(ctx, "MERGE_RR", s.waitBound)
	if lErr != nil {
		_ = closer.Close()
		return nil, false, lErr
	}
	data, rErr := stTree.ReadFile(ctx, "MERGE_RR")
	if rErr != nil && !errors.Is(rErr, statefiles.ErrNoEntry) {
		_ = lock.Rollback()
		_ = closer.Close()
		return nil, false, rErr
	}
	s.stTree = stTree
	s.closer = closer
	s.lock = lock
	s.acquired = true
	if rErr == nil {
		s.present = true
		s.data = data
	}
	return bytes.Clone(s.data), s.present, nil
}

func (s *mergeRRSession) publish(ctx context.Context, data []byte) error {
	if s.lock == nil {
		stTree, closer, _, err := s.w.openWritableState(ctx)
		if err != nil {
			return err
		}
		lock, lErr := stTree.AcquireLock(ctx, "MERGE_RR", s.waitBound)
		if lErr != nil {
			_ = closer.Close()
			return lErr
		}
		s.stTree = stTree
		s.closer = closer
		s.lock = lock
		s.acquired = true
	}
	if len(data) == 0 {
		rErr := s.stTree.RemoveFile(ctx, "MERGE_RR")
		if errors.Is(rErr, statefiles.ErrNoEntry) {
			rErr = nil
		}
		sErr := s.stTree.SyncDir(ctx, ".")
		if errors.Is(sErr, statefiles.ErrNoEntry) {
			sErr = nil
		}
		rbErr := s.lock.Rollback()
		s.lock = nil
		var clErr error
		if s.closer != nil {
			clErr = s.closer.Close()
			s.closer = nil
		}
		return errors.Join(rErr, sErr, rbErr, clErr)
	}
	if _, wErr := s.lock.Write(data); wErr != nil {
		return wErr
	}
	cErr := s.lock.Commit(ctx)
	s.lock = nil
	if cErr != nil {
		return cErr
	}
	sErr := s.stTree.SyncDir(ctx, ".")
	if errors.Is(sErr, statefiles.ErrNoEntry) {
		sErr = nil
	}
	var clErr error
	if s.closer != nil {
		clErr = s.closer.Close()
		s.closer = nil
	}
	return errors.Join(sErr, clErr)
}

func (s *mergeRRSession) close() {
	if s == nil {
		return
	}
	if s.lock != nil {
		_ = s.lock.Rollback()
		s.lock = nil
	}
	if s.closer != nil {
		_ = s.closer.Close()
		s.closer = nil
	}
}

func (w *Worktree) writeMergeRR(ctx context.Context, data []byte, waitBound ...time.Duration) error {
	var wb time.Duration
	if len(waitBound) > 0 {
		wb = waitBound[0]
	}
	sess := w.newMergeRRSession(wb)
	defer sess.close()
	return sess.publish(ctx, data)
}

// ReadMergeRR reads the raw `MERGE_RR` tracking bytes from w's operation state
// without creating files or locks, returning `(nil, false, nil)` when
// `MERGE_RR` is absent.
func (w *Worktree) ReadMergeRR(ctx context.Context) ([]byte, bool, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.ReadMergeRR is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	stTree, closer, _, err := w.openWritableState(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = closer.Close() }()
	data, rErr := stTree.ReadFile(ctx, "MERGE_RR")
	if rErr != nil {
		if errors.Is(rErr, statefiles.ErrNoEntry) {
			return nil, false, nil
		}
		return nil, false, rErr
	}
	return bytes.Clone(data), true, nil
}

// CheckReady returns [*OperationNotReadyError] when w holds an interrupted or
// in-flight non-ready transition record.
func (w *Worktree) CheckReady(ctx context.Context) error {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.CheckReady is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.coord.frameMu.RLock()
	tr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if tr != nil && tr.Phase != PhaseReady {
		return &OperationNotReadyError{
			Operation: tr.Operation,
			Phase:     tr.Phase,
			Reason:    "pending transition requires recovery",
		}
	}
	return nil
}

// RerereWorktreeOptions configures [Worktree.RunRerere] for standalone
// worktree-backed rerere operations (`Record`, `Clear`, `Forget`).
type RerereWorktreeOptions struct {
	RequireWorkspace bool
	LockIndex        bool
	Filter           Filter
	LockWaitBound    time.Duration
}

// DefaultRerereWorktreeOptions returns zero-value [RerereWorktreeOptions].
func DefaultRerereWorktreeOptions() RerereWorktreeOptions {
	return RerereWorktreeOptions{}
}

// RerereWorktreeContext supplies held worktree snapshots and lazy
// `MERGE_RR.lock` acquisition to a standalone rerere callback inside
// [Worktree.RunRerere].
type RerereWorktreeContext struct {
	Index          *index.Index
	Workspace      Workspace
	Objects        object.Reader
	Filter         Filter
	AcquireMergeRR func(ctx context.Context) ([]byte, bool, error)
}

// RerereWorktreeResult summarizes workspace, index, and blob mutations applied
// by [Worktree.RunRerere].
type RerereWorktreeResult struct {
	PersistedIDs []object.ID
	WrittenPaths []string
	IndexUpdated bool
}

// RunRerere executes a standalone worktree-backed rerere operation under strict
// lock ordering (operation exclusion -> optional index lock -> `MERGE_RR.lock`
// -> common-store identity locks), preserving any stopped `PhaseReady`
// operation frame and its undo images while recording changed
// workspace/index/`MERGE_RR` projections for recovery.
func (w *Worktree) RunRerere(
	ctx context.Context,
	opts RerereWorktreeOptions,
	fn func(ctx context.Context, rctx RerereWorktreeContext) (ConflictRecordResult, error),
) (RerereWorktreeResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.RunRerere is misuse")
	}
	if fn == nil {
		panic("worktree: nil callback in Worktree.RunRerere is misuse")
	}
	if opts.RequireWorkspace && (w.ws == nil || w.unreachable) {
		return RerereWorktreeResult{}, &object.CapabilityUnavailableError{
			Capability: "worktree.Workspace",
			Subject:    "worktree.RunRerere",
		}
	}
	if err := ctx.Err(); err != nil {
		return RerereWorktreeResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return RerereWorktreeResult{}, err
	}
	defer unlockOp()

	w.coord.frameMu.RLock()
	readyTr := w.coord.activeTransition.Clone()
	w.coord.frameMu.RUnlock()
	if readyTr != nil && readyTr.Phase != PhaseReady {
		return RerereWorktreeResult{}, &OperationNotReadyError{
			Operation: readyTr.Operation,
			Phase:     readyTr.Phase,
			Reason:    "pending transition requires recovery before standalone rerere",
		}
	}
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return RerereWorktreeResult{}, err
	}

	var lease index.Lease
	var beforeIdx *index.Index
	var workIdx *index.Index
	committedLease := false
	if opts.LockIndex && w.indexStore != nil {
		var lErr error
		lease, lErr = w.indexStore.LockIndex(ctx, opts.LockWaitBound)
		if lErr != nil {
			return RerereWorktreeResult{}, lErr
		}
		defer func() {
			if !committedLease {
				_ = lease.Rollback()
			}
		}()
		snap := lease.Snapshot()
		if snap.Index != nil {
			beforeIdx = snap.Index.Clone()
			workIdx = snap.Index.Clone()
		} else {
			beforeIdx = index.New(w.format)
			workIdx = index.New(w.format)
		}
	} else {
		curIdx, iErr := w.Index(ctx)
		if iErr != nil {
			return RerereWorktreeResult{}, iErr
		}
		beforeIdx = curIdx.Clone()
		workIdx = curIdx.Clone()
	}

	targetWS := w.ws
	var stagedTreeWS *TreeWorkspace
	var props WorkspaceProperties
	if w.ws != nil {
		props = w.ws.Properties()
		if origTreeWS, isTree := w.ws.(*TreeWorkspace); isTree {
			stagedTreeWS = origTreeWS.Clone()
			targetWS = stagedTreeWS
		}
	}
	effFl := w.effectiveFilter(opts.Filter)

	rrSess := w.newMergeRRSession(opts.LockWaitBound)
	defer rrSess.close()

	var cloneIdx *index.Index
	if workIdx != nil {
		cloneIdx = workIdx.Clone()
	}
	rrRes, rErr := fn(ctx, RerereWorktreeContext{
		Index:          cloneIdx,
		Workspace:      targetWS,
		Objects:        w.objs,
		Filter:         effFl,
		AcquireMergeRR: rrSess.acquire,
	})
	if rErr != nil {
		return RerereWorktreeResult{}, rErr
	}
	if !rrRes.HasMergeRR && len(rrRes.ReplayedFiles) == 0 && len(rrRes.AutoUpdated) == 0 {
		return RerereWorktreeResult{}, nil
	}

	touchedPaths := make([]string, 0, len(rrRes.ReplayedFiles)+len(rrRes.AutoUpdated))
	for _, rf := range rrRes.ReplayedFiles {
		touchedPaths = append(touchedPaths, rf.Path)
	}
	for _, au := range rrRes.AutoUpdated {
		touchedPaths = append(touchedPaths, au.Path)
	}
	slices.Sort(touchedPaths)
	touchedPaths = slices.Compact(touchedPaths)

	beforePaths := make(map[string]SavedPathState, len(touchedPaths))
	for _, p := range touchedPaths {
		ps, sErr := captureWorkspacePathStateFromWS(ctx, w.ws, w.format, p, effFl)
		if sErr != nil {
			return RerereWorktreeResult{}, sErr
		}
		beforePaths[p] = ps
	}

	// Clean and persist auto-update blobs and precompute planned after-index and
	// after-paths in memory BEFORE recording PhaseInstalling and BEFORE writing any
	// file to the workspace.
	var out RerereWorktreeResult
	resolvedIDs, err := w.prepareRecorderAutoUpdateBlobs(ctx, effFl, &rrRes, &out.PersistedIDs)
	if err != nil {
		return out, err
	}

	var plannedAfterIdx *index.Index
	if len(rrRes.AutoUpdated) > 0 && workIdx != nil {
		plannedAfterIdx = workIdx.Clone()
		for i, au := range rrRes.AutoUpdated {
			mode := au.Mode
			if mode == 0 {
				mode = object.ModeRegular
			}
			if _, err := plannedAfterIdx.Resolve(au.Path, mode, resolvedIDs[i]); err != nil {
				return out, err
			}
		}
	} else if beforeIdx != nil {
		plannedAfterIdx = beforeIdx.Clone()
	}

	afterPaths := make(map[string]SavedPathState, len(touchedPaths))
	if w.ws != nil {
		for p, ps := range beforePaths {
			afterPaths[p] = ps.Clone()
		}
		buildPlannedAfterPath := func(mode object.Mode, content []byte, blobID object.ID) SavedPathState {
			if mode == 0 {
				mode = object.ModeRegular
			}
			if mode == object.ModeSymlink && props.SupportsSymlinks {
				return SavedPathState{
					Present:       true,
					Kind:          KindSymlink,
					Mode:          object.ModeSymlink,
					BlobID:        blobID,
					SymlinkTarget: string(content),
				}
			}
			return SavedPathState{
				Present:       true,
				Kind:          KindRegular,
				Mode:          mode,
				BlobID:        blobID,
				HasExactBytes: true,
				ExactBytes:    bytes.Clone(content),
			}
		}
		for _, rf := range rrRes.ReplayedFiles {
			if rf.Content == nil {
				continue
			}
			afterPaths[rf.Path] = buildPlannedAfterPath(rf.Mode, rf.Content, object.ID{})
		}
		for i, au := range rrRes.AutoUpdated {
			if au.Content == nil {
				continue
			}
			afterPaths[au.Path] = buildPlannedAfterPath(au.Mode, au.Content, resolvedIDs[i])
		}
	}

	var priorMergeRR []byte
	hadPriorMergeRR := false
	if rrSess.acquired && rrSess.present {
		hadPriorMergeRR = true
		priorMergeRR = bytes.Clone(rrSess.data)
	}

	_, _, _, curHeadID, _, _ := w.resolveHeadState(ctx)

	w.coord.frameMu.Lock()
	w.coord.activeTransition = &TransitionRecord{
		Operation:      "rerere",
		Phase:          PhaseInstalling,
		ExpectedHeadID: curHeadID,
		BeforeIndex:    beforeIdx.Clone(),
		AfterIndex:     plannedAfterIdx.Clone(),
		BeforePaths:    beforePaths,
		AfterPaths:     afterPaths,
		RerereSelected: true,
		RerereRan:      true,
		HasMergeRR:     rrRes.HasMergeRR,
		MergeRRBytes:   bytes.Clone(rrRes.MergeRRBytes),
		resumeReady:    readyTr.Clone(),
		undoHook: func(uCtx context.Context) error {
			if !rrRes.HasMergeRR {
				return nil
			}
			if hadPriorMergeRR {
				return w.writeMergeRR(uCtx, priorMergeRR, opts.LockWaitBound)
			}
			return w.writeMergeRR(uCtx, nil, opts.LockWaitBound)
		},
		completeHook: func(_ context.Context) error {
			if len(rrRes.AutoUpdated) > 0 && plannedAfterIdx != nil {
				w.coord.frameMu.Lock()
				if w.coord.stashFrame != nil {
					w.coord.stashFrame.AfterIndexDigest = computeIndexLogicalDigest(w.format, plannedAfterIdx)
				}
				w.coord.frameMu.Unlock()
			}
			return nil
		},
	}
	w.coord.frameMu.Unlock()

	if err := w.applyPreparedRecorderAutoUpdates(ctx, targetWS, props, workIdx, &rrRes, resolvedIDs); err != nil {
		return out, err
	}
	out.WrittenPaths = slices.Clone(touchedPaths)

	if stagedTreeWS != nil && len(touchedPaths) > 0 {
		w.ws.(*TreeWorkspace).replaceStateFrom(stagedTreeWS)
	}
	if lease != nil && len(rrRes.AutoUpdated) > 0 {
		if _, err := lease.Commit(ctx, workIdx); err != nil {
			return out, err
		}
		committedLease = true
		out.IndexUpdated = true
	}
	if rrRes.HasMergeRR {
		if err := rrSess.publish(ctx, rrRes.MergeRRBytes); err != nil {
			return out, err
		}
	}

	w.coord.frameMu.Lock()
	if readyTr != nil {
		updated := readyTr.Clone()
		if out.IndexUpdated && plannedAfterIdx != nil {
			updated.AfterIndex = plannedAfterIdx.Clone()
		}
		if len(afterPaths) > 0 {
			if updated.AfterPaths == nil {
				updated.AfterPaths = make(map[string]SavedPathState, len(afterPaths))
			}
			for k, v := range afterPaths {
				updated.AfterPaths[k] = v.Clone()
			}
		}
		updated.RerereRan = true
		if rrRes.HasMergeRR {
			updated.HasMergeRR = true
			updated.MergeRRBytes = bytes.Clone(rrRes.MergeRRBytes)
		}
		updated.Phase = PhaseReady
		w.coord.activeTransition = updated
	} else {
		w.coord.activeTransition = nil
	}
	if w.coord.stashFrame != nil && out.IndexUpdated && workIdx != nil {
		w.coord.stashFrame.AfterIndexDigest = computeIndexLogicalDigest(w.format, workIdx)
	}
	w.coord.frameMu.Unlock()

	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return out, err
	}
	return out, nil
}

func (w *Worktree) prepareRecorderAutoUpdateBlobs(
	ctx context.Context,
	fl Filter,
	rrRes *ConflictRecordResult,
	persistedIDs *[]object.ID,
) ([]object.ID, error) {
	if rrRes == nil || len(rrRes.AutoUpdated) == 0 {
		return nil, nil
	}
	var blobs []object.Object
	resolvedIDs := make([]object.ID, len(rrRes.AutoUpdated))
	for i, au := range rrRes.AutoUpdated {
		if au.HasBlobID && au.BlobID.IsSet() {
			resolvedIDs[i] = au.BlobID
			continue
		}
		stored := au.Content
		if fl != nil && au.Mode != object.ModeSymlink && au.Mode != object.ModeGitlink {
			rc, cErr := fl.Convert(ctx, FilterRequest{Path: au.Path, Direction: FilterClean}, bytes.NewReader(stored))
			if cErr != nil {
				return nil, cErr
			}
			conv, rErr := io.ReadAll(rc)
			clErr := rc.Close()
			if jErr := errors.Join(rErr, clErr); jErr != nil {
				return nil, jErr
			}
			stored = conv
		}
		bObj, bErr := object.NewBlob(ctx, w.format, object.NewBytesContent(stored))
		if bErr != nil {
			return nil, bErr
		}
		resolvedIDs[i] = bObj.ID()
		blobs = append(blobs, bObj)
	}
	if len(blobs) > 0 {
		if err := w.objs.Persist(ctx, blobs...); err != nil {
			return nil, err
		}
		for _, b := range blobs {
			if persistedIDs != nil {
				*persistedIDs = append(*persistedIDs, b.ID())
			}
		}
	}
	return resolvedIDs, nil
}

func (w *Worktree) applyPreparedRecorderAutoUpdates(
	ctx context.Context,
	targetWS Workspace,
	props WorkspaceProperties,
	workIdx *index.Index,
	rrRes *ConflictRecordResult,
	resolvedIDs []object.ID,
) error {
	if rrRes == nil || (len(rrRes.ReplayedFiles) == 0 && len(rrRes.AutoUpdated) == 0) {
		return nil
	}
	for _, rf := range rrRes.ReplayedFiles {
		if rf.Content == nil || targetWS == nil {
			continue
		}
		mode := rf.Mode
		if mode == 0 {
			mode = object.ModeRegular
		}
		if err := writeRawOrConvertedFile(ctx, targetWS, props, nil, rf.Path, mode, rf.Content, object.ID{}, false); err != nil {
			return err
		}
	}
	if len(rrRes.AutoUpdated) == 0 {
		return nil
	}
	for i, au := range rrRes.AutoUpdated {
		mode := au.Mode
		if mode == 0 {
			mode = object.ModeRegular
		}
		if au.Content != nil && targetWS != nil {
			if err := writeRawOrConvertedFile(ctx, targetWS, props, nil, au.Path, mode, au.Content, resolvedIDs[i], false); err != nil {
				return err
			}
		}
		var st index.Stat
		keepSt := false
		if targetWS != nil {
			if ent, lErr := targetWS.Lstat(ctx, au.Path); lErr == nil {
				st = index.StatFromObserved(ent.Stat)
				keepSt = true
			}
		}
		if _, err := workIdx.Resolve(au.Path, mode, resolvedIDs[i]); err != nil {
			return err
		}
		if keepSt {
			_, _ = workIdx.SetWithOptions(index.Entry{
				Path:  au.Path,
				Mode:  mode,
				ID:    resolvedIDs[i],
				Stage: index.StageMerged,
				Stat:  st,
			}, index.SetOptions{KeepStat: true})
		}
	}
	return nil
}

func (w *Worktree) stageRecorderAutoUpdates(
	ctx context.Context,
	targetWS Workspace,
	props WorkspaceProperties,
	fl Filter,
	workIdx *index.Index,
	rrRes *ConflictRecordResult,
	persistedIDs *[]object.ID,
) error {
	if rrRes == nil || (len(rrRes.ReplayedFiles) == 0 && len(rrRes.AutoUpdated) == 0) {
		return nil
	}
	resolvedIDs, err := w.prepareRecorderAutoUpdateBlobs(ctx, fl, rrRes, persistedIDs)
	if err != nil {
		return err
	}
	return w.applyPreparedRecorderAutoUpdates(ctx, targetWS, props, workIdx, rrRes, resolvedIDs)
}

func (w *Worktree) captureSavedPathState(ctx context.Context, path string, fl Filter) (SavedPathState, error) {
	return captureWorkspacePathStateFromWS(ctx, w.ws, w.format, path, fl)
}

func captureWorkspacePathStateFromWS(ctx context.Context, ws Workspace, format object.Format, path string, fl Filter) (SavedPathState, error) {
	if ws == nil {
		return SavedPathState{Present: false}, nil
	}
	ent, err := ws.Lstat(ctx, path)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return SavedPathState{Present: false}, nil
		}
		if errors.Is(err, ErrOutsideRoot) {
			return SavedPathState{}, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: err}
		}
		return SavedPathState{}, err
	}
	ps := SavedPathState{
		Present:  true,
		Kind:     ent.Kind,
		ReadOnly: ent.ReadOnly,
		HasStat:  true,
		Stat:     ent.Stat,
	}
	switch ent.Kind {
	case KindDirectory:
		ps.Mode = object.ModeDir
	case KindSymlink:
		ps.Mode = object.ModeSymlink
		target, lErr := ws.Readlink(ctx, path)
		if lErr != nil {
			return SavedPathState{}, lErr
		}
		ps.SymlinkTarget = target
		if bObj, bErr := object.NewBlob(ctx, format, object.NewBytesContent([]byte(target))); bErr == nil {
			ps.BlobID = bObj.ID()
		}
	case KindRegular:
		if ent.Executable {
			ps.Mode = object.ModeExecutable
		} else {
			ps.Mode = object.ModeRegular
		}
		raw, rErr := ws.ReadFile(ctx, path)
		if rErr != nil {
			return SavedPathState{}, rErr
		}
		// Retain exact bytes when conversions participate or the blob is not guaranteed
		// held in the object store.
		ps.HasExactBytes = true
		ps.ExactBytes = raw
		if fl == nil {
			if bObj, bErr := object.NewBlob(ctx, format, object.NewBytesContent(raw)); bErr == nil {
				ps.BlobID = bObj.ID()
			}
		}
	}
	return ps, nil
}

// ApplyPatchOptions configures end-to-end [Worktree.ApplyPatch].
type ApplyPatchOptions struct {
	Patch            patch.Patch
	WirePatch        []byte
	Apply            patch.ApplyOptions
	Filter           Filter
	ReadOnly         ReadOnlyRule
	PathValidator    index.EntryValidator
	UseStatCache     bool
	Stat             index.StatOptions
	ConflictRecorder ConflictRecorder
	AutoUpdateRerere bool
	LockWaitBound    time.Duration
}

// DefaultApplyPatchOptions returns standard worktree patch-application options
// initialized with [patch.DefaultApplyOptions] and stat-cache checks enabled.
func DefaultApplyPatchOptions() ApplyPatchOptions {
	return ApplyPatchOptions{
		Apply:        patch.DefaultApplyOptions(),
		UseStatCache: true,
		Stat:         index.DefaultStatOptions(),
	}
}

// ApplyPatchResult holds the application report and any installed index/file
// results of [Worktree.ApplyPatch].
type ApplyPatchResult struct {
	Report       patch.ApplicationReport
	IndexInstall PatchIndexInstallResult
	FileInstall  PatchFileInstallResult
}

// ApplyPatch computes a [patch.ApplicationReport] against w's index and/or
// workspace according to `opts.Apply.TargetProfile` (`TargetFiles`,
// `TargetCached`, or `TargetIndexAndFiles`) and — unless
// `opts.Apply.CheckOnly` is true — installs the result atomically or per-file
// under snapshot binding, invoking `opts.ConflictRecorder` only on conflicted
// three-way workspace installations.
func (w *Worktree) ApplyPatch(ctx context.Context, opts ApplyPatchOptions) (ApplyPatchResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.ApplyPatch is misuse")
	}
	return w.applyPatchInternal(ctx, opts, false)
}

func (w *Worktree) applyPatchInternal(ctx context.Context, opts ApplyPatchOptions, opAlreadyLocked bool) (ApplyPatchResult, error) {
	if len(opts.WirePatch) > 0 && len(opts.Patch.Files) > 0 {
		return ApplyPatchResult{}, &InvalidOptionsError{
			Option: "WirePatch",
			Reason: "Patch and WirePatch are mutually exclusive",
		}
	}
	applyOpts := opts.Apply
	if applyOpts.Format == object.FormatUnset {
		applyOpts.Format = w.format
	}
	// Native `--3way` implies `--index` (`TargetIndexAndFiles`) unless `--cached`
	// was explicitly selected.
	if applyOpts.ThreeWay.Policy != patch.ThreeWayNone && applyOpts.TargetProfile == patch.TargetFiles && w.indexStore != nil {
		applyOpts.TargetProfile = patch.TargetIndexAndFiles
	}
	if applyOpts.ThreeWay.Policy != patch.ThreeWayNone {
		if applyOpts.ThreeWay.Merger == nil {
			applyOpts.ThreeWay.Merger = DefaultPatchThreeWayMerger(mergetext.DefaultOptions())
		}
		if applyOpts.ThreeWay.Presenter == nil && applyOpts.TargetProfile != patch.TargetCached && !applyOpts.CheckOnly {
			applyOpts.ThreeWay.Presenter = DefaultPatchThreeWayPresenter(mergetext.DefaultOptions())
		}
	}

	validator := normEntryValidator(opts.PathValidator)
	if validator == nil {
		validator = w.PathValidator()
	}
	if validator != nil && applyOpts.PathSafety == nil {
		applyOpts.PathSafety = patch.PathSafetyPolicyFunc(func(path string, mode object.Mode) error {
			checkMode := mode
			if checkMode == 0 {
				checkMode = object.ModeRegular
			}
			return validator.ValidateEntry(path, checkMode, index.StageMerged)
		})
	}
	fl := opts.Filter
	if fl == nil {
		fl = w.filter
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	if fl != nil && applyOpts.InboundConverter == nil && applyOpts.TargetProfile != patch.TargetCached {
		applyOpts.InboundConverter = FilterInboundConverter(fl)
	}

	if err := patch.ValidateApplyOptions(applyOpts); err != nil {
		return ApplyPatchResult{}, err
	}
	if opts.UseStatCache {
		if err := index.ValidateStatOptions(opts.Stat); err != nil {
			return ApplyPatchResult{}, &InvalidOptionsError{Option: "Stat", Reason: err.Error(), Cause: err}
		}
	}
	if err := ctx.Err(); err != nil {
		return ApplyPatchResult{}, err
	}

	if !applyOpts.CheckOnly && !opAlreadyLocked {
		unlockOp, lErr := w.acquireOpLock(ctx, opts.LockWaitBound)
		if lErr != nil {
			return ApplyPatchResult{}, lErr
		}
		defer unlockOp()
		if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
			return ApplyPatchResult{}, err
		}
	}

	var baseSnap index.Snapshot
	var baseIdx *index.Index
	effStatOpts := opts.Stat
	if w.indexStore != nil && (applyOpts.TargetProfile != patch.TargetFiles || applyOpts.IntentToAdd) {
		var err error
		baseSnap, err = w.indexStore.ReadIndex(ctx)
		if err != nil {
			return ApplyPatchResult{}, err
		}
		if baseSnap.HasMTime && opts.UseStatCache {
			effStatOpts.IndexMTimeSec = baseSnap.MTimeSec
			effStatOpts.IndexMTimeNsec = baseSnap.MTimeNsec
		}
		baseIdx = index.New(w.format)
		if baseSnap.Index != nil {
			baseIdx = baseSnap.Index.Clone()
		}
	}

	var targetSrc patch.TargetSource
	switch applyOpts.TargetProfile {
	case patch.TargetCached:
		if baseIdx == nil {
			return ApplyPatchResult{}, &patch.InvalidApplyOptionsError{
				Option: "TargetProfile",
				Value:  "cached",
				Reason: "Worktree has no configured index.Store for cached patch application",
			}
		}
		targetSrc = NewIndexTargetSource(baseIdx, w.objs)
	default:
		if baseIdx != nil {
			targetSrc = NewWorktreeTargetSource(baseIdx, w.ws, w.objs, fl, opts.UseStatCache, effStatOpts)
		} else {
			targetSrc = NewWorkspaceTargetSource(w.ws)
		}
	}

	var rep patch.ApplicationReport
	var err error
	if len(opts.WirePatch) > 0 {
		rep, err = patch.ApplyWire(ctx, targetSrc, w.objs, opts.WirePatch, applyOpts)
	} else {
		p := opts.Patch
		if !p.Format.Valid() {
			p.Format = w.format
		}
		rep, err = patch.Apply(ctx, targetSrc, w.objs, p, applyOpts)
	}
	if err != nil {
		return ApplyPatchResult{}, err
	}

	// Check-only mode NEVER publishes objects or mutates files/index/rerere.
	if applyOpts.CheckOnly {
		return ApplyPatchResult{Report: rep}, nil
	}

	if applyOpts.TargetProfile == patch.TargetCached {
		// Cached index-only installation NEVER invokes ConflictRecorder.
		idxRes, iErr := w.installReportIntoIndex(ctx, baseSnap, rep, fl, true, opts.LockWaitBound)
		return ApplyPatchResult{Report: rep, IndexInstall: idxRes}, iErr
	}

	// Observe touched workspace paths for staleness binding before installing.
	var touchedPaths []string
	for _, po := range rep.Paths {
		if po.OldPresent && po.OldPath != "" {
			touchedPaths = append(touchedPaths, po.OldPath)
		}
		if po.NewPresent && po.NewPath != "" {
			touchedPaths = append(touchedPaths, po.NewPath)
		}
	}
	slices.Sort(touchedPaths)
	touchedPaths = slices.Compact(touchedPaths)
	boundFiles, err := ObservePatchFiles(ctx, w.ws, fl, touchedPaths...)
	if err != nil {
		return ApplyPatchResult{Report: rep}, err
	}

	var baseSnapPtr *index.Snapshot
	if baseIdx != nil {
		baseSnapPtr = &baseSnap
	}
	var recorder ConflictRecorder
	if applyOpts.ThreeWay.Policy != patch.ThreeWayNone && rep.HasConflicts() {
		recorder = opts.ConflictRecorder
	}
	fileRes, err := w.installPatchFilesLocked(ctx, rep, PatchFileInstallOptions{
		BaseIndex:        baseSnapPtr,
		BoundFiles:       boundFiles,
		UpdateIndex:      applyOpts.TargetProfile == patch.TargetIndexAndFiles,
		Filter:           fl,
		ReadOnly:         opts.ReadOnly,
		PathValidator:    validator,
		ConflictRecorder: recorder,
		AutoUpdateRerere: opts.AutoUpdateRerere,
		LockWaitBound:    opts.LockWaitBound,
	})
	return ApplyPatchResult{
		Report:      rep,
		FileInstall: fileRes,
	}, err
}
