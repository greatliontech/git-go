package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// UntrackedMode selects how unrecorded non-ignored paths are reported by
// [Worktree.Status].
type UntrackedMode uint8

const (
	// UntrackedNo omits untracked paths (the plain zero value).
	UntrackedNo UntrackedMode = 0
	// UntrackedNormal collapses directories holding only unrecorded paths and at
	// least one untracked path into a single directory entry ("dir/").
	UntrackedNormal UntrackedMode = 1
	// UntrackedAll reports every individual untracked file path.
	UntrackedAll UntrackedMode = 2
)

// Valid reports whether m is a defined [UntrackedMode].
func (m UntrackedMode) Valid() bool { return m <= UntrackedAll }

// String returns the canonical name of m.
func (m UntrackedMode) String() string {
	switch m {
	case UntrackedNo:
		return "no"
	case UntrackedNormal:
		return "normal"
	case UntrackedAll:
		return "all"
	default:
		return fmt.Sprintf("UntrackedMode(%d)", uint8(m))
	}
}

// IgnoredMode selects how ignored unrecorded paths are reported by
// [Worktree.Status].
type IgnoredMode uint8

const (
	// IgnoredNo omits ignored paths (the plain zero value).
	IgnoredNo IgnoredMode = 0
	// IgnoredTraditional collapses ignored directories and unignored directories
	// holding only ignored paths into single directory entries ("dir/").
	IgnoredTraditional IgnoredMode = 1
	// IgnoredMatching reports paths directly matched by ignore rules, expanding
	// unignored directories that hold only ignored descendants.
	IgnoredMatching IgnoredMode = 2
)

// Valid reports whether m is a defined [IgnoredMode].
func (m IgnoredMode) Valid() bool { return m <= IgnoredMatching }

// String returns the canonical name of m.
func (m IgnoredMode) String() string {
	switch m {
	case IgnoredNo:
		return "no"
	case IgnoredTraditional:
		return "traditional"
	case IgnoredMatching:
		return "matching"
	default:
		return fmt.Sprintf("IgnoredMode(%d)", uint8(m))
	}
}

// SubmoduleStatus describes the working-tree relation of a `0160000` gitlink
// entry returned by a [SubmoduleStatusHandler].
type SubmoduleStatus struct {
	ActualCommitID   object.ID
	NewCommits       bool
	ModifiedContent  bool
	UntrackedContent bool
	IgnoreUntracked  bool
	IgnoreAll        bool
}

// Dirty reports whether the submodule has unstaged working-tree changes under
// its own flags.
func (s SubmoduleStatus) Dirty() bool {
	if s.IgnoreAll {
		return false
	}
	return s.NewCommits || s.ModifiedContent || (s.UntrackedContent && !s.IgnoreUntracked)
}

// SubmoduleStatusHandler inspects a `0160000` gitlink entry in-band during
// [Worktree.Status] without Tier 1 `worktree` importing `.gitmodules`,
// submodule configuration, or `os/exec`.
type SubmoduleStatusHandler interface {
	InspectSubmodule(ctx context.Context, path string, recordedCommitID object.ID) (SubmoduleStatus, error)
}

// SubmoduleStatusHandlerFunc adapts an ordinary function to
// [SubmoduleStatusHandler].
type SubmoduleStatusHandlerFunc func(ctx context.Context, path string, recordedCommitID object.ID) (SubmoduleStatus, error)

// InspectSubmodule invokes f(ctx, path, recordedCommitID), returning a zero
// [SubmoduleStatus] when f is nil.
func (f SubmoduleStatusHandlerFunc) InspectSubmodule(ctx context.Context, path string, recordedCommitID object.ID) (SubmoduleStatus, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in SubmoduleStatusHandlerFunc.InspectSubmodule is misuse")
	}
	if err := ctx.Err(); err != nil {
		return SubmoduleStatus{}, err
	}
	if f == nil {
		return SubmoduleStatus{}, nil
	}
	return f(ctx, path, recordedCommitID)
}

func normSubmoduleStatusHandler(h SubmoduleStatusHandler) SubmoduleStatusHandler {
	if fn, ok := h.(SubmoduleStatusHandlerFunc); ok && fn == nil {
		return nil
	}
	return h
}

// DirtyPathSet represents a candidate-dirty path set supplied by a filesystem
// watcher or `FSMonitor` adapter since the index baseline.
type DirtyPathSet struct {
	// Valid reports whether Paths covers all workspace paths modified, created,
	// renamed, or deleted since the index baseline. When false, Status falls
	// back to a full workspace scan.
	Valid bool
	// Token identifies the watcher epoch/clock associated with Valid.
	Token string
	// Paths lists workspace-relative file paths or directory prefixes (with or
	// without trailing '/') observed as potentially dirty.
	Paths []string
}

// DirtyPathHint supplies candidate-dirty paths to [Worktree.Status] without
// coupling Tier 1 `worktree` to `os/exec` or `.gitconfig`.
type DirtyPathHint interface {
	DirtyPaths(ctx context.Context) (DirtyPathSet, error)
}

// DirtyPathHintFunc adapts an ordinary function to [DirtyPathHint].
type DirtyPathHintFunc func(ctx context.Context) (DirtyPathSet, error)

// DirtyPaths invokes f(ctx), returning an invalidated [DirtyPathSet] when f is nil.
func (f DirtyPathHintFunc) DirtyPaths(ctx context.Context) (DirtyPathSet, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in DirtyPathHintFunc.DirtyPaths is misuse")
	}
	if err := ctx.Err(); err != nil {
		return DirtyPathSet{}, err
	}
	if f == nil {
		return DirtyPathSet{Valid: false}, nil
	}
	return f(ctx)
}

func normDirtyPathHint(h DirtyPathHint) DirtyPathHint {
	if fn, ok := h.(DirtyPathHintFunc); ok && fn == nil {
		return nil
	}
	return h
}

// NestedRepoDetector optionally classifies whether an untracked directory in a
// [Workspace] is a nested repository. When nil, nested-repository detection is
// disabled; pass [DotGitNestedRepoDetector] (included in
// [DefaultStatusOptions]) to treat untracked directories containing a `.git`
// file or directory as nested repositories.
type NestedRepoDetector interface {
	IsNestedRepository(ctx context.Context, ws Workspace, dirPath string) (bool, error)
}

// NestedRepoDetectorFunc adapts an ordinary function to [NestedRepoDetector].
type NestedRepoDetectorFunc func(ctx context.Context, ws Workspace, dirPath string) (bool, error)

// IsNestedRepository invokes f(ctx, ws, dirPath), returning (false, nil) when f is nil.
func (f NestedRepoDetectorFunc) IsNestedRepository(ctx context.Context, ws Workspace, dirPath string) (bool, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in NestedRepoDetectorFunc.IsNestedRepository is misuse")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if f == nil {
		return false, nil
	}
	return f(ctx, ws, dirPath)
}

// DotGitNestedRepoDetector returns a [NestedRepoDetector] that classifies any
// directory containing a regular file or subdirectory named `.git` as a nested
// repository.
func DotGitNestedRepoDetector() NestedRepoDetector {
	return NestedRepoDetectorFunc(defaultIsNestedRepository)
}

func normNestedRepoDetector(d NestedRepoDetector) NestedRepoDetector {
	if fn, ok := d.(NestedRepoDetectorFunc); ok && fn == nil {
		return nil
	}
	return d
}

func defaultIsNestedRepository(ctx context.Context, ws Workspace, dirPath string) (bool, error) {
	if ws == nil || dirPath == "" {
		return false, nil
	}
	dotGit := dirPath + "/.git"
	ent, err := ws.Lstat(ctx, dotGit)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return false, nil
		}
		return false, err
	}
	if ent.Kind == KindRegular || ent.Kind == KindDirectory {
		return true, nil
	}
	return false, nil
}

// StatusBaseline records a previously computed read-only status baseline and
// dependency token for incremental [Worktree.Status] reuse.
type StatusBaseline struct {
	ContextToken       string
	HeadTreeID         object.ID
	HasHeadTree        bool
	IndexDigest        object.ID
	Untracked          UntrackedMode
	Ignored            IgnoredMode
	HonorEntryFlags    bool
	CleanTrackedStats  map[string]index.ObservedStat
	CleanUntrackedDirs map[string][]UnrecordedPath
	CleanIgnoredDirs   map[string][]UnrecordedPath
}

// Clone returns a deep copy of b.
func (b *StatusBaseline) Clone() *StatusBaseline {
	if b == nil {
		return nil
	}
	out := *b
	out.CleanTrackedStats = maps.Clone(b.CleanTrackedStats)
	if b.CleanUntrackedDirs != nil {
		out.CleanUntrackedDirs = make(map[string][]UnrecordedPath, len(b.CleanUntrackedDirs))
		for k, v := range b.CleanUntrackedDirs {
			out.CleanUntrackedDirs[k] = slices.Clone(v)
		}
	}
	if b.CleanIgnoredDirs != nil {
		out.CleanIgnoredDirs = make(map[string][]UnrecordedPath, len(b.CleanIgnoredDirs))
		for k, v := range b.CleanIgnoredDirs {
			out.CleanIgnoredDirs[k] = slices.Clone(v)
		}
	}
	return &out
}

// StatusOptions configures [Worktree.Status] and [Worktree.WalkStatus] using
// plain scalar fields whose zero values mean literal off/unset.
type StatusOptions struct {
	Untracked             UntrackedMode
	Ignored               IgnoredMode
	UseStatCache          bool
	Stat                  index.StatOptions
	HonorEntryFlags       bool
	VerifyExcludedEntries bool
	StagedDetection       diff.GitDetectionOptions
	UnstagedDetection     diff.GitDetectionOptions
	Selector              diff.Selector
	SubmoduleHandler      SubmoduleStatusHandler
	DirtyHint             DirtyPathHint
	Baseline              *StatusBaseline
	ContextToken          string
	StopAtFirstDifference bool
	Ignore                Ignore
	Filter                Filter
	NestedRepoDetector    NestedRepoDetector
}

// DefaultStatusOptions returns standard Git status options (`UntrackedNormal`,
// `IgnoredNo`, stat-cache fast path enabled, entry flags honored, rename
// detection off with standard Git 50% similarity presets).
func DefaultStatusOptions() StatusOptions {
	return StatusOptions{
		Untracked:          UntrackedNormal,
		Ignored:            IgnoredNo,
		UseStatCache:       true,
		Stat:               index.DefaultStatOptions(),
		HonorEntryFlags:    true,
		StagedDetection:    diff.DefaultGitDetectionOptions(),
		UnstagedDetection:  diff.DefaultGitDetectionOptions(),
		NestedRepoDetector: DotGitNestedRepoDetector(),
	}
}

// StagedEntryView represents a single leaf entry in a baseline or stage-0 tree
// view for direct staged comparison without encoding tree objects.
type StagedEntryView struct {
	Path string
	Mode object.Mode
	ID   object.ID
}

// StagedChange describes one difference between the baseline (`HEAD`) tree and
// the stage-0 index tree.
type StagedChange struct {
	Status  diff.Status
	Path    string
	OldPath string
	OldMode object.Mode
	NewMode object.Mode
	OldID   object.ID
	NewID   object.ID
	Score   int
}

// UnstagedChange describes one difference between a non-conflicted index entry
// and its workspace file.
type UnstagedChange struct {
	Status       diff.Status
	Path         string
	OldPath      string
	IndexMode    object.Mode
	WorktreeMode object.Mode
	IndexID      object.ID
	WorktreeID   object.ID
	IntentToAdd  bool
	Score        int
	Submodule    *SubmoduleStatus
}

// ConflictCode classifies the two-letter porcelain v2 unmerged status code of a
// conflicted index path (`DD`, `AU`, `UD`, `UA`, `DU`, `AA`, `UU`).
type ConflictCode string

const (
	// ConflictBothDeleted (`DD`) indicates that both sides deleted the base path.
	ConflictBothDeleted ConflictCode = "DD"
	// ConflictAddedByUs (`AU`) indicates that our side added a path absent from base and theirs.
	ConflictAddedByUs ConflictCode = "AU"
	// ConflictDeletedByThem (`UD`) indicates that we modified a path deleted by their side.
	ConflictDeletedByThem ConflictCode = "UD"
	// ConflictAddedByThem (`UA`) indicates that their side added a path absent from base and ours.
	ConflictAddedByThem ConflictCode = "UA"
	// ConflictDeletedByUs (`DU`) indicates that their side modified a path deleted by us.
	ConflictDeletedByUs ConflictCode = "DU"
	// ConflictBothAdded (`AA`) indicates that both sides independently added the path.
	ConflictBothAdded ConflictCode = "AA"
	// ConflictBothModified (`UU`) indicates that both sides modified the base path incompatibly.
	ConflictBothModified ConflictCode = "UU"
)

// ConflictStageSlot holds the mode and object ID at one stage (1..3) of a
// [ConflictedEntry].
type ConflictStageSlot struct {
	Present bool
	Mode    object.Mode
	ID      object.ID
}

// ConflictedEntry describes a path holding unresolved conflict stages (1..3) in
// the index.
type ConflictedEntry struct {
	Path         string
	Code         ConflictCode
	Stages       [3]ConflictStageSlot
	WorktreeMode object.Mode
	Submodule    *SubmoduleStatus
}

// UnrecordedKind classifies an unrecorded workspace path.
type UnrecordedKind uint8

const (
	// UnrecordedUntracked classifies a non-ignored untracked file, directory, or nested repository.
	UnrecordedUntracked UnrecordedKind = 1
	// UnrecordedIgnored classifies an ignored untracked file or directory.
	UnrecordedIgnored UnrecordedKind = 2
)

// UnrecordedPath describes an untracked, nested-repository, or ignored path not
// recorded in the index.
type UnrecordedPath struct {
	Path       string
	Kind       UnrecordedKind
	IsDir      bool
	NestedRepo bool
}

// AssumedPath records provenance for an index entry classified via
// `AssumeValid` or `SkipWorktree` or left unverified when excluded.
type AssumedPath struct {
	Path               string
	AssumeValid        bool
	SkipWorktree       bool
	AssumedUnchanged   bool
	UnverifiedExcluded bool
}

// StatusItemKind tags a streamed [StatusItem] from [Worktree.WalkStatus].
type StatusItemKind uint8

const (
	// StatusItemStaged tags a staged HEAD-to-index change in [StatusItem.Staged].
	StatusItemStaged StatusItemKind = iota + 1
	// StatusItemUnstaged tags an unstaged index-to-workspace change in [StatusItem.Unstaged].
	StatusItemUnstaged
	// StatusItemConflicted tags an unmerged index entry in [StatusItem.Conflicted].
	StatusItemConflicted
	// StatusItemUntracked tags an untracked path in [StatusItem.Unrecorded].
	StatusItemUntracked
	// StatusItemIgnored tags an ignored path in [StatusItem.Unrecorded].
	StatusItemIgnored
)

// StatusItem is a single item yielded by [Worktree.WalkStatus].
type StatusItem struct {
	Kind       StatusItemKind
	Staged     *StagedChange
	Unstaged   *UnstagedChange
	Conflicted *ConflictedEntry
	Unrecorded *UnrecordedPath
}

// StatusReport holds the complete structured result of [Worktree.Status].
type StatusReport struct {
	HeadBranch   reference.Name
	HeadDetached bool
	HeadUnborn   bool
	HeadCommitID object.ID
	Staged       []StagedChange
	Unstaged     []UnstagedChange
	Conflicts    []ConflictedEntry
	Untracked    []UnrecordedPath
	Ignored      []UnrecordedPath
	Submodules   map[string]SubmoduleStatus
	AssumedPaths []AssumedPath
	StoppedEarly bool
	Baseline     *StatusBaseline
}

// IsClean reports whether r contains zero staged changes, zero unstaged
// changes, zero conflicts, and zero reported untracked paths.
func (r StatusReport) IsClean() bool {
	return len(r.Staged) == 0 && len(r.Unstaged) == 0 && len(r.Conflicts) == 0 && len(r.Untracked) == 0
}

type selectorValidator interface {
	ValidateSelector() error
}

func validateStatusOptions(opts StatusOptions) error {
	if !opts.Untracked.Valid() {
		return &InvalidOptionsError{
			Option: "Untracked",
			Value:  fmt.Sprintf("%d", opts.Untracked),
			Reason: "unrecognized UntrackedMode",
		}
	}
	if !opts.Ignored.Valid() {
		return &InvalidOptionsError{
			Option: "Ignored",
			Value:  fmt.Sprintf("%d", opts.Ignored),
			Reason: "unrecognized IgnoredMode",
		}
	}
	if opts.UseStatCache {
		if err := index.ValidateStatOptions(opts.Stat); err != nil {
			return &InvalidOptionsError{
				Option: "Stat",
				Reason: err.Error(),
				Cause:  err,
			}
		}
	}
	if opts.StagedDetection.MinimumScore < 0 || opts.StagedDetection.MinimumScore > 60000 {
		return &diff.InvalidComparisonOptionsError{
			Option: "StagedDetection.MinimumScore",
			Reason: "MinimumScore must be in 0..60000",
		}
	}
	if opts.StagedDetection.RenameLimit < 0 {
		return &diff.InvalidComparisonOptionsError{
			Option: "StagedDetection.RenameLimit",
			Reason: "RenameLimit must be non-negative",
		}
	}
	if opts.UnstagedDetection.MinimumScore < 0 || opts.UnstagedDetection.MinimumScore > 60000 {
		return &diff.InvalidComparisonOptionsError{
			Option: "UnstagedDetection.MinimumScore",
			Reason: "MinimumScore must be in 0..60000",
		}
	}
	if opts.UnstagedDetection.RenameLimit < 0 {
		return &diff.InvalidComparisonOptionsError{
			Option: "UnstagedDetection.RenameLimit",
			Reason: "RenameLimit must be non-negative",
		}
	}
	if opts.Selector != nil {
		if sv, ok := diff.UnwrapSelectorAs[selectorValidator](opts.Selector); ok {
			if err := sv.ValidateSelector(); err != nil {
				return err
			}
		}
	}
	return nil
}

func subjectKindForMode(mode object.Mode) diff.SubjectKind {
	if mode == object.ModeGitlink {
		return diff.SubjectSubmodule
	}
	if mode == object.ModeDir {
		return diff.SubjectDirectory
	}
	return diff.SubjectRegular
}

func matchPathSelector(ctx context.Context, sel diff.Selector, path string, kind diff.SubjectKind) (diff.Selection, error) {
	if sel == nil {
		if kind == diff.SubjectDirectory {
			return diff.Selection{Select: false, Descendants: diff.DescendantsInclude}, nil
		}
		return diff.Selection{Select: true, Descendants: diff.DescendantsExclude}, nil
	}
	return diff.ApplySelector(ctx, sel, diff.SelectInput{
		Path:  path,
		Kind:  kind,
		Shape: diff.ShapeFilesOnly,
	})
}

type readerContentSource struct {
	format  object.Format
	objs    object.Reader
	memData map[object.ID][]byte
}

func (s *readerContentSource) Read(ctx context.Context, side diff.Side) ([]byte, error) {
	if data, ok := s.memData[side.ID]; ok {
		return bytes.Clone(data), nil
	}
	return diff.ReaderContentSource(s.objs).Read(ctx, side)
}

func (s *readerContentSource) Size(ctx context.Context, side diff.Side) (uint64, error) {
	if data, ok := s.memData[side.ID]; ok {
		return uint64(len(data)), nil
	}
	return diff.ReaderContentSource(s.objs).Size(ctx, side)
}

func similarityPercent(sc diff.Score) int {
	pct, err := diff.GitSimilarityPercent(sc, nil)
	if err != nil {
		return 0
	}
	return pct
}

// CompareStagedEntries compares baseline (`HEAD`) leaf entries against
// candidate (`stage-0`) leaf entries directly over [StagedEntryView] slices
// without encoding or persisting either side as an [object.Tree].
func CompareStagedEntries(
	ctx context.Context,
	headEntries []StagedEntryView,
	stage0Entries []StagedEntryView,
	objs object.Reader,
	sel diff.Selector,
	det diff.GitDetectionOptions,
) ([]StagedChange, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in CompareStagedEntries is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cmpEntryView := func(a, b StagedEntryView) int { return strings.Compare(a.Path, b.Path) }
	left := headEntries
	if !slices.IsSortedFunc(left, cmpEntryView) {
		left = slices.Clone(headEntries)
		slices.SortFunc(left, cmpEntryView)
	}
	right := stage0Entries
	if !slices.IsSortedFunc(right, cmpEntryView) {
		right = slices.Clone(stage0Entries)
		slices.SortFunc(right, cmpEntryView)
	}

	var rawDiffs []diff.TreeDifference
	i, j := 0, 0
	for i < len(left) || j < len(right) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var cmp int
		switch {
		case i >= len(left):
			cmp = 1
		case j >= len(right):
			cmp = -1
		default:
			cmp = strings.Compare(left[i].Path, right[j].Path)
		}

		if cmp < 0 {
			h := left[i]
			i++
			m, err := matchPathSelector(ctx, sel, h.Path, subjectKindForMode(h.Mode))
			if err != nil {
				return nil, err
			}
			if !m.Select {
				continue
			}
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: diff.StatusDeleted,
				Old:    diff.Side{Path: h.Path, Mode: h.Mode, ID: h.ID, Present: true},
			})
			continue
		}
		if cmp > 0 {
			s := right[j]
			j++
			m, err := matchPathSelector(ctx, sel, s.Path, subjectKindForMode(s.Mode))
			if err != nil {
				return nil, err
			}
			if !m.Select {
				continue
			}
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: diff.StatusAdded,
				New:    diff.Side{Path: s.Path, Mode: s.Mode, ID: s.ID, Present: true},
			})
			continue
		}

		h := left[i]
		s := right[j]
		i++
		j++
		if h.Mode == s.Mode && h.ID == s.ID {
			continue
		}
		m, err := matchPathSelector(ctx, sel, s.Path, subjectKindForMode(s.Mode))
		if err != nil {
			return nil, err
		}
		if !m.Select {
			continue
		}
		st := diff.StatusModified
		if (h.Mode == object.ModeSymlink) != (s.Mode == object.ModeSymlink) ||
			(h.Mode == object.ModeGitlink) != (s.Mode == object.ModeGitlink) {
			st = diff.StatusTypeChanged
		}
		rawDiffs = append(rawDiffs, diff.TreeDifference{
			Status: st,
			Old:    diff.Side{Path: h.Path, Mode: h.Mode, ID: h.ID, Present: true},
			New:    diff.Side{Path: s.Path, Mode: s.Mode, ID: s.ID, Present: true},
		})
	}

	if det.Mode != diff.DetectNone && len(rawDiffs) > 0 {
		var copySrc []diff.Side
		if det.Mode == diff.DetectCopies && det.FindCopiesHarder {
			for _, h := range left {
				copySrc = append(copySrc, diff.Side{Path: h.Path, Mode: h.Mode, ID: h.ID, Present: true})
			}
		}
		var fmtUse object.Format
		if objs != nil {
			if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
				fmtUse = f.Format()
			}
		}
		res, err := diff.Detect(ctx, rawDiffs, diff.DetectionOptions{
			Policy:      diff.GitDetectionPolicy(det),
			Bounds:      diff.DefaultDetectionBounds(),
			Content:     &readerContentSource{format: fmtUse, objs: objs},
			CopySources: copySrc,
		})
		if err != nil {
			return nil, err
		}
		rawDiffs = res.Differences
	}

	out := make([]StagedChange, 0, len(rawDiffs))
	for _, d := range rawDiffs {
		p := d.New.Path
		if !d.New.Present {
			p = d.Old.Path
		}
		var oldPath string
		if d.Status == diff.StatusRenamed || d.Status == diff.StatusCopied {
			oldPath = d.Old.Path
		}
		out = append(out, StagedChange{
			Status:  d.Status,
			Path:    p,
			OldPath: oldPath,
			OldMode: d.Old.Mode,
			NewMode: d.New.Mode,
			OldID:   d.Old.ID,
			NewID:   d.New.ID,
			Score:   similarityPercent(d.Score),
		})
	}
	return out, nil
}

func collectFlatTreeEntries(ctx context.Context, r object.Reader, t object.Tree, prefix string, exclude map[string]struct{}, out *[]StagedEntryView) error {
	if t == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	bound := bindTree(t, r)
	entries, err := bound.Entries(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		full := e.Name()
		if prefix != "" {
			full = prefix + "/" + e.Name()
		}
		if e.Mode() == object.ModeDir {
			obj, ok := e.Object()
			var sub object.Tree
			if ok && obj != nil {
				var isTree bool
				sub, isTree = obj.(object.Tree)
				if !isTree {
					return &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree, Actual: obj.Kind()}
				}
			} else {
				if r == nil {
					return &object.CapabilityUnavailableError{Capability: "object.Reader", Subject: full}
				}
				loaded, lErr := r.Object(ctx, e.TargetID())
				if lErr != nil {
					return lErr
				}
				var isTree bool
				sub, isTree = loaded.(object.Tree)
				if !isTree {
					return &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree, Actual: loaded.Kind()}
				}
			}
			if err := collectFlatTreeEntries(ctx, r, sub, full, exclude, out); err != nil {
				return err
			}
			continue
		}
		if _, skip := exclude[full]; skip {
			continue
		}
		*out = append(*out, StagedEntryView{
			Path: full,
			Mode: e.Mode(),
			ID:   e.TargetID(),
		})
	}
	return nil
}

func (w *Worktree) resolveHeadState(ctx context.Context) (branch reference.Name, detached, unborn bool, commitID object.ID, headTree object.Tree, err error) {
	headRef := w.effectiveHeadRef()
	rawRefs := reference.RawView(w.refs)
	if rawRefs == nil {
		rawRefs = w.refs
	}
	val, lErr := rawRefs.Lookup(ctx, headRef)
	if lErr != nil {
		if errors.Is(lErr, reference.ErrNotExist) {
			return reference.Name{}, false, true, object.ID{}, nil, nil
		}
		return reference.Name{}, false, false, object.ID{}, nil, lErr
	}
	if val.IsSymbolic() {
		branch = val.Target()
		res, rErr := reference.Resolve(ctx, w.refs, headRef)
		if rErr != nil {
			if errors.Is(rErr, reference.ErrNotExist) {
				return branch, false, true, object.ID{}, nil, nil
			}
			return branch, false, false, object.ID{}, nil, rErr
		}
		if res.Unborn || !res.ID.IsSet() {
			return branch, false, true, object.ID{}, nil, nil
		}
		commitID = res.ID
	} else {
		detached = true
		commitID = val.TargetID()
	}

	obj, oErr := w.objs.Object(ctx, commitID)
	if oErr != nil {
		return branch, detached, false, commitID, nil, oErr
	}
	commitObj, ok := obj.(object.Commit)
	if !ok {
		return branch, detached, false, commitID, nil, &object.UnexpectedObjectTypeError{
			ID:       commitID,
			Expected: object.KindCommit,
			Actual:   obj.Kind(),
		}
	}
	treeObj, tErr := commitObj.Tree(ctx)
	if tErr != nil {
		return branch, detached, false, commitID, nil, tErr
	}
	return branch, detached, false, commitID, bindTree(treeObj, w.objs), nil
}

func (w *Worktree) computeStoredBlobIDNoWrite(ctx context.Context, path string, ent WorkspaceEntry, props WorkspaceProperties, fl Filter, entryMode object.Mode) (object.ID, []byte, error) {
	return w.computeStoredBlobIDAndRaw(ctx, path, ent, props, fl, entryMode, false)
}

func (w *Worktree) computeStoredBlobIDAndRaw(ctx context.Context, path string, ent WorkspaceEntry, props WorkspaceProperties, fl Filter, entryMode object.Mode, needRawBytes bool) (object.ID, []byte, error) {
	if w.ws == nil {
		return object.ID{}, nil, &WorkspaceError{Kind: ErrNoEntry, Op: "status", Path: path}
	}
	if ent.Kind == KindSymlink {
		target, err := w.ws.Readlink(ctx, path)
		if err != nil {
			return object.ID{}, nil, err
		}
		raw := []byte(target)
		id, err := object.ComputeID(ctx, w.format, object.KindBlob, object.NewBytesContent(raw))
		return id, raw, err
	}
	if ent.Kind != KindRegular {
		return object.ID{}, nil, nil
	}
	// Symbolic link entry on a workspace without symlink support is compared as raw
	// target bytes without running regular-file content filters.
	if entryMode == object.ModeSymlink && !props.SupportsSymlinks {
		if !needRawBytes && ent.Size <= math.MaxInt64 {
			if id, ok, err := w.tryStreamWorkspaceBlobID(ctx, path, int64(ent.Size)); err != nil {
				return object.ID{}, nil, err
			} else if ok {
				return id, nil, nil
			}
		}
		raw, err := w.ws.ReadFile(ctx, path)
		if err != nil {
			return object.ID{}, nil, err
		}
		id, err := object.ComputeID(ctx, w.format, object.KindBlob, object.NewBytesContent(raw))
		return id, raw, err
	}
	if fl == nil && !needRawBytes && ent.Size <= math.MaxInt64 {
		if id, ok, err := w.tryStreamWorkspaceBlobID(ctx, path, int64(ent.Size)); err != nil {
			return object.ID{}, nil, err
		} else if ok {
			return id, nil, nil
		}
	}
	rc, err := w.ws.Open(ctx, path)
	if err != nil {
		return object.ID{}, nil, err
	}
	defer func() { _ = rc.Close() }()

	var reader io.Reader = rc
	var filterCloser io.Closer
	if fl != nil {
		converted, cErr := fl.Convert(ctx, FilterRequest{
			Path:      path,
			Direction: FilterClean,
		}, rc)
		if cErr != nil {
			return object.ID{}, nil, cErr
		}
		reader = converted
		filterCloser = converted
	}
	data, rErr := io.ReadAll(reader)
	if filterCloser != nil {
		rErr = errors.Join(rErr, filterCloser.Close())
	}
	if rErr != nil {
		return object.ID{}, nil, rErr
	}
	id, err := object.ComputeID(ctx, w.format, object.KindBlob, object.NewBytesContent(data))
	if err != nil {
		return object.ID{}, nil, err
	}
	return id, data, nil
}

func (w *Worktree) tryStreamWorkspaceBlobID(ctx context.Context, path string, declaredSize int64) (object.ID, bool, error) {
	rc, err := w.ws.Open(ctx, path)
	if err != nil {
		return object.ID{}, false, err
	}
	id, hErr := object.HashObject(ctx, w.format, object.KindBlob, declaredSize, rc)
	if hErr != nil {
		_ = rc.Close()
		if errors.Is(hErr, object.ErrLengthMismatch) {
			return object.ID{}, false, nil
		}
		return object.ID{}, false, hErr
	}
	var probe [1]byte
	nExtra, pErr := rc.Read(probe[:])
	cErr := rc.Close()
	if pErr != nil && pErr != io.EOF {
		return object.ID{}, false, errors.Join(pErr, cErr)
	}
	if cErr != nil {
		return object.ID{}, false, cErr
	}
	if nExtra > 0 {
		return object.ID{}, false, nil
	}
	return id, true, nil
}

func observedWorktreeMode(ent WorkspaceEntry, props WorkspaceProperties, indexMode object.Mode) object.Mode {
	switch ent.Kind {
	case KindSymlink:
		return object.ModeSymlink
	case KindDirectory:
		return object.ModeGitlink
	case KindRegular:
		if indexMode == object.ModeSymlink && !props.SupportsSymlinks {
			return object.ModeSymlink
		}
		if props.SupportsExecutable {
			if ent.Executable {
				return object.ModeExecutable
			}
			return object.ModeRegular
		}
		if indexMode == object.ModeExecutable {
			return object.ModeExecutable
		}
		return object.ModeRegular
	default:
		return 0
	}
}

type dirtyPathMatcher struct {
	caseInsensitive bool
	hasRoot         bool
	exact           map[string]struct{}
	ancestors       map[string]struct{}
}

func canonicalSimpleFoldRune(r rune) rune {
	minRune := r
	for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
		if next < minRune {
			minRune = next
		}
	}
	return minRune
}

func foldDirtyKey(s string, caseInsensitive bool) string {
	if !caseInsensitive || s == "" {
		return s
	}
	hasLowerASCII := false
	hasNonASCII := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			hasNonASCII = true
			break
		}
		if c >= 'a' && c <= 'z' {
			hasLowerASCII = true
		}
	}
	if !hasNonASCII {
		if !hasLowerASCII {
			return s
		}
		buf := make([]byte, len(s))
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			buf[i] = c
		}
		return string(buf)
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		b.WriteRune(canonicalSimpleFoldRune(r))
	}
	return b.String()
}

func normalizeDirtyHintPath(raw string) (string, bool) {
	if raw == "" || raw == "." {
		return "", true
	}
	parts := strings.Split(raw, "/")
	segs := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			if len(segs) == 0 {
				return "", true
			}
			segs = segs[:len(segs)-1]
			continue
		}
		segs = append(segs, p)
	}
	if len(segs) == 0 {
		return "", true
	}
	return strings.Join(segs, "/"), false
}

func newDirtyPathMatcher(dirtyPaths []string, caseInsensitive bool) dirtyPathMatcher {
	m := dirtyPathMatcher{caseInsensitive: caseInsensitive}
	if len(dirtyPaths) == 0 {
		return m
	}
	for _, cand := range dirtyPaths {
		trimmed, isRoot := normalizeDirtyHintPath(cand)
		if isRoot {
			m.hasRoot = true
			return m
		}
		fk := foldDirtyKey(trimmed, caseInsensitive)
		if m.exact == nil {
			m.exact = make(map[string]struct{}, len(dirtyPaths))
			m.ancestors = make(map[string]struct{}, len(dirtyPaths))
		}
		m.exact[fk] = struct{}{}
		for slash := strings.IndexByte(fk, '/'); slash >= 0; {
			m.ancestors[fk[:slash]] = struct{}{}
			next := strings.IndexByte(fk[slash+1:], '/')
			if next < 0 {
				break
			}
			slash += 1 + next
		}
	}
	return m
}

func (m dirtyPathMatcher) matches(path string) bool {
	if m.hasRoot {
		return true
	}
	if len(m.exact) == 0 {
		return false
	}
	pk := foldDirtyKey(path, m.caseInsensitive)
	if _, ok := m.exact[pk]; ok {
		return true
	}
	if _, ok := m.ancestors[pk]; ok {
		return true
	}
	for slash := strings.IndexByte(pk, '/'); slash >= 0; {
		if _, ok := m.exact[pk[:slash]]; ok {
			return true
		}
		next := strings.IndexByte(pk[slash+1:], '/')
		if next < 0 {
			break
		}
		slash += 1 + next
	}
	return false
}

func addPathAncestors(dst map[string]struct{}, path string) {
	for slash := strings.IndexByte(path, '/'); slash >= 0; {
		dst[path[:slash]] = struct{}{}
		next := strings.IndexByte(path[slash+1:], '/')
		if next < 0 {
			break
		}
		slash += 1 + next
	}
}

func lookupCacheTreeSubtree(root *index.CacheTree, dir string) *index.CacheTree {
	cur := root
	if cur == nil {
		return nil
	}
	rem := dir
	for rem != "" {
		comp := rem
		if slash := strings.IndexByte(rem, '/'); slash >= 0 {
			comp = rem[:slash]
			rem = rem[slash+1:]
		} else {
			rem = ""
		}
		idxPos, found := slices.BinarySearchFunc(cur.Subtrees, comp, func(sub index.CacheTreeSubtree, target string) int {
			return index.CompareSubtreeName(sub.Name, target)
		})
		if !found || cur.Subtrees[idxPos].Tree == nil {
			return nil
		}
		cur = cur.Subtrees[idxPos].Tree
	}
	return cur
}

func lookupHeadSubtreeID(ctx context.Context, r object.Reader, root object.Tree, dir string) (object.ID, bool, error) {
	if root == nil {
		return object.ID{}, false, nil
	}
	cur := bindTree(root, r)
	rem := dir
	for rem != "" {
		if err := ctx.Err(); err != nil {
			return object.ID{}, false, err
		}
		comp := rem
		if slash := strings.IndexByte(rem, '/'); slash >= 0 {
			comp = rem[:slash]
			rem = rem[slash+1:]
		} else {
			rem = ""
		}
		ent, err := cur.Entry(ctx, comp)
		if err != nil {
			if errors.Is(err, object.ErrMissingField) {
				return object.ID{}, false, nil
			}
			return object.ID{}, false, err
		}
		if ent.Mode() != object.ModeDir {
			return object.ID{}, false, nil
		}
		if rem == "" {
			return ent.TargetID(), true, nil
		}
		obj, ok := ent.Object()
		if ok && obj != nil {
			sub, isTree := obj.(object.Tree)
			if !isTree {
				return object.ID{}, false, &object.UnexpectedObjectTypeError{ID: ent.TargetID(), Expected: object.KindTree, Actual: obj.Kind()}
			}
			cur = bindTree(sub, r)
			continue
		}
		if r == nil {
			return object.ID{}, false, &object.CapabilityUnavailableError{Capability: "object.Reader", Subject: dir}
		}
		loaded, lErr := r.Object(ctx, ent.TargetID())
		if lErr != nil {
			return object.ID{}, false, lErr
		}
		sub, isTree := loaded.(object.Tree)
		if !isTree {
			return object.ID{}, false, &object.UnexpectedObjectTypeError{ID: ent.TargetID(), Expected: object.KindTree, Actual: loaded.Kind()}
		}
		cur = bindTree(sub, r)
	}
	return cur.ID(), true, nil
}

func collectPrunedHeadTreeEntries(
	ctx context.Context,
	r object.Reader,
	t object.Tree,
	prefix string,
	exclude map[string]struct{},
	skippedBoth map[string]struct{},
	noCacheTreeSkip map[string]struct{},
	cacheRoot *index.CacheTree,
	sel diff.Selector,
	canPrune bool,
	skippedStaged map[string]struct{},
	out *[]StagedEntryView,
) error {
	if t == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	bound := bindTree(t, r)
	entries, err := bound.Entries(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		full := e.Name()
		if prefix != "" {
			full = prefix + "/" + e.Name()
		}
		if e.Mode() == object.ModeDir {
			if _, skip := skippedBoth[full]; skip {
				continue
			}
			if canPrune && sel != nil {
				selDir, sErr := diff.ApplySelector(ctx, sel, diff.SelectInput{
					Path:  full,
					Kind:  diff.SubjectDirectory,
					Shape: diff.ShapeFilesOnly,
				})
				if sErr != nil {
					return sErr
				}
				if !selDir.Descendants.PermitsTraversal() {
					skippedStaged[full] = struct{}{}
					continue
				}
			}
			if canPrune {
				if _, blocked := noCacheTreeSkip[full]; !blocked {
					if ct := lookupCacheTreeSubtree(cacheRoot, full); ct.Verified() && ct.ID == e.TargetID() {
						skippedStaged[full] = struct{}{}
						continue
					}
				}
			}
			obj, ok := e.Object()
			var sub object.Tree
			if ok && obj != nil {
				var isTree bool
				sub, isTree = obj.(object.Tree)
				if !isTree {
					return &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree, Actual: obj.Kind()}
				}
			} else {
				if r == nil {
					return &object.CapabilityUnavailableError{Capability: "object.Reader", Subject: full}
				}
				loaded, lErr := r.Object(ctx, e.TargetID())
				if lErr != nil {
					return lErr
				}
				var isTree bool
				sub, isTree = loaded.(object.Tree)
				if !isTree {
					return &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree, Actual: loaded.Kind()}
				}
			}
			if err := collectPrunedHeadTreeEntries(ctx, r, sub, full, exclude, skippedBoth, noCacheTreeSkip, cacheRoot, sel, canPrune, skippedStaged, out); err != nil {
				return err
			}
			continue
		}
		if _, skip := exclude[full]; skip {
			continue
		}
		*out = append(*out, StagedEntryView{
			Path: full,
			Mode: e.Mode(),
			ID:   e.TargetID(),
		})
	}
	return nil
}

func hasAnySkippedAncestor(path string, skipped map[string]struct{}) bool {
	if len(skipped) == 0 {
		return false
	}
	for slash := strings.IndexByte(path, '/'); slash >= 0; {
		if _, ok := skipped[path[:slash]]; ok {
			return true
		}
		next := strings.IndexByte(path[slash+1:], '/')
		if next < 0 {
			break
		}
		slash += 1 + next
	}
	return false
}

func conflictCodeFromMask(mask uint8) ConflictCode {
	switch mask {
	case 1:
		return ConflictBothDeleted
	case 2:
		return ConflictAddedByUs
	case 3:
		return ConflictDeletedByThem
	case 4:
		return ConflictAddedByThem
	case 5:
		return ConflictDeletedByUs
	case 6:
		return ConflictBothAdded
	default:
		return ConflictBothModified
	}
}

// WalkStatus streams the status items of w without mutating any workspace file,
// index entry, stat fingerprint, or operation state.
func (w *Worktree) WalkStatus(ctx context.Context, opts StatusOptions) iter.Seq2[StatusItem, error] {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.WalkStatus is misuse")
	}
	return func(yield func(StatusItem, error) bool) {
		rep, err := w.computeStatus(ctx, opts, yield)
		_ = rep
		if err != nil {
			yield(StatusItem{}, err)
		}
	}
}

// Status computes and returns the complete structured [StatusReport] of w
// without mutating any workspace file, index entry, stat fingerprint, or
// operation state.
func (w *Worktree) Status(ctx context.Context, opts StatusOptions) (StatusReport, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Status is misuse")
	}
	return w.computeStatus(ctx, opts, nil)
}

// CompareStatus evaluates read-only staged, unstaged, conflicted, and
// unrecorded workspace differences against headTree (treating a nil headTree as
// an unborn/empty baseline tree) over narrow [object.Reader], [index.Reader],
// and [Workspace] capabilities without requiring mutating stores.
//
// When format is [object.FormatUnset], CompareStatus infers the hash format
// from objs (via [object.Formatter]) or headTree.
func CompareStatus(
	ctx context.Context,
	format object.Format,
	objs object.Reader,
	idx index.Reader,
	ws Workspace,
	headTree object.Tree,
	opts StatusOptions,
) (StatusReport, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in CompareStatus is misuse")
	}
	if err := validateStatusOptions(opts); err != nil {
		return StatusReport{}, err
	}
	if objs == nil {
		return StatusReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "worktree.CompareStatus",
		}
	}
	var objFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f != nil {
		objFmt = f.Format()
	}
	var idxFmt object.Format
	if idx != nil {
		idxFmt = idx.Format()
	}
	if format == object.FormatUnset {
		if objFmt.Valid() {
			format = objFmt
		} else if headTree != nil {
			format = headTree.Format()
		} else if idxFmt.Valid() {
			format = idxFmt
		} else if ws != nil {
			if f, ok := UnwrapWorkspaceAs[object.Formatter](ws); ok && f != nil && f.Format().Valid() {
				format = f.Format()
			}
		}
	}
	if !format.Valid() {
		return StatusReport{}, &InvalidOptionsError{
			Option: "Format",
			Reason: "unable to determine valid object.Format for CompareStatus",
		}
	}
	if objFmt.Valid() && objFmt != format {
		return StatusReport{}, &object.FormatMismatchError{
			Expected: format,
			Actual:   objFmt,
		}
	}
	if idxFmt.Valid() && idxFmt != format {
		return StatusReport{}, &object.FormatMismatchError{
			Expected: format,
			Actual:   idxFmt,
		}
	}
	if headTree != nil && headTree.Format() != format {
		return StatusReport{}, &object.FormatMismatchError{
			Expected: format,
			Actual:   headTree.Format(),
		}
	}
	return computeStatusCore(
		ctx,
		format,
		objs,
		idx,
		ws,
		nil,
		nil,
		func(context.Context) (reference.Name, bool, bool, object.ID, object.Tree, error) {
			if headTree == nil {
				return reference.Name{}, false, true, object.ID{}, nil, nil
			}
			return reference.Name{}, true, false, object.ID{}, bindTree(headTree, objs), nil
		},
		opts,
		nil,
	)
}

func (w *Worktree) computeStatus(ctx context.Context, opts StatusOptions, streamYield func(StatusItem, error) bool) (StatusReport, error) {
	return computeStatusCore(
		ctx,
		w.format,
		w.objs,
		w.indexStore,
		w.ws,
		w.ignore,
		w.filter,
		w.resolveHeadState,
		opts,
		streamYield,
	)
}

func computeStatusCore(
	ctx context.Context,
	format object.Format,
	objs object.Reader,
	idxReader index.Reader,
	ws Workspace,
	defaultIgnore Ignore,
	defaultFilter Filter,
	resolveHead func(context.Context) (reference.Name, bool, bool, object.ID, object.Tree, error),
	opts StatusOptions,
	streamYield func(StatusItem, error) bool,
) (StatusReport, error) {
	// 1. Validate options and pathspec before cancellation or any storage read.
	if err := validateStatusOptions(opts); err != nil {
		return StatusReport{}, err
	}
	// 2. Check already-raised cancellation before reading workspace or index.
	if err := ctx.Err(); err != nil {
		return StatusReport{}, err
	}

	var idxSnap index.Snapshot
	if idxReader != nil {
		var err error
		idxSnap, err = idxReader.ReadIndex(ctx)
		if err != nil {
			return StatusReport{}, err
		}
	}
	idx := index.New(format)
	if idxSnap.Index != nil {
		if idxSnap.Index.Format() != format {
			return StatusReport{}, &object.FormatMismatchError{
				Expected: format,
				Actual:   idxSnap.Index.Format(),
			}
		}
		idx = idxSnap.Index
	}

	headBranch, headDetached, headUnborn, headCommitID, headTree, err := resolveHead(ctx)
	if err != nil {
		return StatusReport{}, err
	}

	out := StatusReport{
		HeadBranch:   headBranch,
		HeadDetached: headDetached,
		HeadUnborn:   headUnborn,
		HeadCommitID: headCommitID,
		Submodules:   make(map[string]SubmoduleStatus),
	}

	ig := opts.Ignore
	if ig == nil {
		ig = defaultIgnore
	}
	if fn, ok := ig.(IgnoreFunc); ok && fn == nil {
		ig = nil
	}
	fl := opts.Filter
	if fl == nil {
		fl = defaultFilter
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	subHandler := normSubmoduleStatusHandler(opts.SubmoduleHandler)
	dirtyHint := normDirtyPathHint(opts.DirtyHint)
	nestedDet := normNestedRepoDetector(opts.NestedRepoDetector)

	var props WorkspaceProperties
	if ws != nil {
		props = ws.Properties()
	}
	effStatOpts := opts.Stat
	if opts.UseStatCache {
		effStatOpts.CheckExecutable = effStatOpts.CheckExecutable && props.SupportsExecutable
		effStatOpts.SupportSymlinks = effStatOpts.SupportSymlinks && props.SupportsSymlinks
		if idxSnap.HasMTime {
			effStatOpts.IndexMTimeSec = idxSnap.MTimeSec
			effStatOpts.IndexMTimeNsec = idxSnap.MTimeNsec
		}
	}

	var dirtySet DirtyPathSet
	if dirtyHint != nil {
		dirtySet, err = dirtyHint.DirtyPaths(ctx)
		if err != nil {
			return StatusReport{}, err
		}
	}
	var dirtyMatcher dirtyPathMatcher
	if dirtySet.Valid {
		dirtyMatcher = newDirtyPathMatcher(dirtySet.Paths, props.CaseInsensitive)
	}

	idxDigest := computeIndexLogicalDigest(format, idx)
	wsHelper := &Worktree{format: format, ws: ws}
	var headTreeID object.ID
	if headTree != nil {
		headTreeID = headTree.ID()
	}
	baselineReusable := opts.Baseline != nil &&
		opts.Baseline.ContextToken == opts.ContextToken &&
		opts.Baseline.HasHeadTree == (headTree != nil) &&
		opts.Baseline.HeadTreeID == headTreeID &&
		opts.Baseline.IndexDigest == idxDigest &&
		opts.Baseline.Untracked == opts.Untracked &&
		opts.Baseline.Ignored == opts.Ignored &&
		opts.Baseline.HonorEntryFlags == opts.HonorEntryFlags

	allEntries := idx.Entries()
	nextBaseline := &StatusBaseline{
		ContextToken:       opts.ContextToken,
		HeadTreeID:         headTreeID,
		HasHeadTree:        headTree != nil,
		IndexDigest:        idxDigest,
		Untracked:          opts.Untracked,
		Ignored:            opts.Ignored,
		HonorEntryFlags:    opts.HonorEntryFlags,
		CleanTrackedStats:  make(map[string]index.ObservedStat, len(allEntries)),
		CleanUntrackedDirs: make(map[string][]UnrecordedPath),
		CleanIgnoredDirs:   make(map[string][]UnrecordedPath),
	}

	// Partition index entries into stage-0, conflicted paths, tracked path set,
	// and ancestor directory set of tracked paths.
	conflictedSet := make(map[string]struct{})
	conflictedAncestors := make(map[string]struct{})
	noCacheTreeSkip := make(map[string]struct{})
	skippedBoth := make(map[string]struct{})
	gitlinkPaths := make(map[string]struct{})
	trackedPaths := make(map[string]index.Entry, len(allEntries))
	trackedAncestors := make(map[string]struct{}, max(len(allEntries)/8, 8))
	stage0Views := make([]StagedEntryView, 0, len(allEntries))
	stage0Entries := make([]index.Entry, 0, len(allEntries))
	var sparseAssumed []AssumedPath

	for _, e := range allEntries {
		if e.Stage.IsConflict() {
			conflictedSet[e.Path] = struct{}{}
			addPathAncestors(conflictedAncestors, e.Path)
			addPathAncestors(noCacheTreeSkip, e.Path)
		}
		if e.Flags.IntentToAdd {
			addPathAncestors(noCacheTreeSkip, e.Path)
		}
		if e.Mode == object.ModeGitlink {
			gitlinkPaths[e.Path] = struct{}{}
		}
		if e.Mode == object.ModeDir {
			pfx := strings.TrimSuffix(e.Path, "/")
			noCacheTreeSkip[pfx] = struct{}{}
			addPathAncestors(noCacheTreeSkip, pfx)
		}
		addPathAncestors(trackedAncestors, e.Path)
	}

	canPruneStaged := !(opts.StagedDetection.Mode == diff.DetectCopies && opts.StagedDetection.FindCopiesHarder)
	canPruneUnstaged := !(opts.UnstagedDetection.Mode == diff.DetectCopies && opts.UnstagedDetection.FindCopiesHarder)

	for _, e := range allEntries {
		if _, isConf := conflictedSet[e.Path]; isConf {
			continue
		}
		if e.Mode == object.ModeDir {
			pfx := strings.TrimSuffix(e.Path, "/")
			_, hasConfDesc := conflictedAncestors[pfx]
			_, pfxConf := conflictedSet[pfx]
			if canPruneStaged && canPruneUnstaged && !opts.VerifyExcludedEntries && subHandler == nil && !hasConfDesc && !pfxConf {
				headSubID, hasHeadSub, hErr := lookupHeadSubtreeID(ctx, objs, headTree, pfx)
				if hErr != nil {
					return StatusReport{}, hErr
				}
				if hasHeadSub && headSubID == e.ID {
					wsAbsent := ws == nil
					if !wsAbsent {
						if _, lErr := ws.Lstat(ctx, pfx); errors.Is(lErr, ErrNoEntry) {
							wsAbsent = true
						} else if lErr != nil {
							return StatusReport{}, lErr
						}
					}
					if wsAbsent {
						skippedBoth[pfx] = struct{}{}
						if ws != nil {
							selMatch := true
							if opts.Selector != nil {
								selDir, sErr := diff.ApplySelector(ctx, opts.Selector, diff.SelectInput{
									Path:  pfx,
									Kind:  diff.SubjectDirectory,
									Shape: diff.ShapeFilesOnly,
								})
								if sErr != nil {
									return StatusReport{}, sErr
								}
								selMatch = selDir.Select || selDir.Descendants.PermitsTraversal()
							}
							if selMatch {
								sparseAssumed = append(sparseAssumed, AssumedPath{
									Path:               e.Path,
									SkipWorktree:       true,
									AssumedUnchanged:   opts.HonorEntryFlags,
									UnverifiedExcluded: !opts.HonorEntryFlags,
								})
							}
						}
						continue
					}
				}
			}
			subObj, oErr := objs.Object(ctx, e.ID)
			if oErr != nil {
				return StatusReport{}, oErr
			}
			subTree, ok := subObj.(object.Tree)
			if !ok {
				return StatusReport{}, &object.UnexpectedObjectTypeError{ID: e.ID, Expected: object.KindTree, Actual: subObj.Kind()}
			}
			var expanded []StagedEntryView
			if err := collectFlatTreeEntries(ctx, objs, subTree, pfx, conflictedSet, &expanded); err != nil {
				return StatusReport{}, err
			}
			for _, ex := range expanded {
				if ex.Mode == object.ModeGitlink {
					gitlinkPaths[ex.Path] = struct{}{}
				}
				addPathAncestors(trackedAncestors, ex.Path)
				stage0Views = append(stage0Views, ex)
				syn := index.Entry{
					Path:  ex.Path,
					Mode:  ex.Mode,
					ID:    ex.ID,
					Stage: index.StageMerged,
					Flags: index.Flags{SkipWorktree: true},
				}
				stage0Entries = append(stage0Entries, syn)
				trackedPaths[ex.Path] = syn
			}
			continue
		}
		trackedPaths[e.Path] = e
		stage0Entries = append(stage0Entries, e)
		if !e.Flags.IntentToAdd {
			stage0Views = append(stage0Views, StagedEntryView{
				Path: e.Path,
				Mode: e.Mode,
				ID:   e.ID,
			})
		}
	}

	// Evaluate submodule handler first for non-conflicted gitlink entries so
	// `ignore=all` omits both staged and unstaged reporting.
	ignoredSubmodules := make(map[string]struct{})
	if subHandler != nil {
		for _, e := range stage0Entries {
			if e.Mode != object.ModeGitlink {
				continue
			}
			m, mErr := matchPathSelector(ctx, opts.Selector, e.Path, diff.SubjectSubmodule)
			if mErr != nil {
				return StatusReport{}, mErr
			}
			if !m.Select {
				continue
			}
			subSt, sErr := subHandler.InspectSubmodule(ctx, e.Path, e.ID)
			if sErr != nil {
				return StatusReport{}, sErr
			}
			if subSt.IgnoreAll {
				ignoredSubmodules[e.Path] = struct{}{}
				addPathAncestors(noCacheTreeSkip, e.Path)
				continue
			}
			out.Submodules[e.Path] = subSt
		}
	}

	cacheRoot := idx.CacheTree()
	rootTreeMatches := headTree != nil &&
		canPruneStaged &&
		len(conflictedSet) == 0 &&
		len(noCacheTreeSkip) == 0 &&
		len(ignoredSubmodules) == 0 &&
		cacheRoot.Verified() &&
		cacheRoot.ID == headTree.ID() &&
		cacheRoot.EntryCount == len(stage0Views)

	var headViews []StagedEntryView
	skippedStaged := make(map[string]struct{})
	if !rootTreeMatches {
		if err := collectPrunedHeadTreeEntries(
			ctx,
			objs,
			headTree,
			"",
			conflictedSet,
			skippedBoth,
			noCacheTreeSkip,
			cacheRoot,
			opts.Selector,
			canPruneStaged,
			skippedStaged,
			&headViews,
		); err != nil {
			return StatusReport{}, err
		}
		if len(ignoredSubmodules) > 0 || len(skippedStaged) > 0 {
			if len(ignoredSubmodules) > 0 {
				headViews = slices.DeleteFunc(headViews, func(v StagedEntryView) bool {
					_, skip := ignoredSubmodules[v.Path]
					return skip
				})
			}
			stage0Views = slices.DeleteFunc(stage0Views, func(v StagedEntryView) bool {
				if _, skip := ignoredSubmodules[v.Path]; skip {
					return true
				}
				return hasAnySkippedAncestor(v.Path, skippedStaged)
			})
		}
	}

	emit := func(item StatusItem) (stop bool) {
		if streamYield != nil {
			if !streamYield(item, nil) {
				return true
			}
		}
		if opts.StopAtFirstDifference {
			switch item.Kind {
			case StatusItemStaged, StatusItemUnstaged, StatusItemConflicted:
				out.StoppedEarly = true
				return true
			case StatusItemUntracked:
				if opts.Untracked != UntrackedNo {
					out.StoppedEarly = true
					return true
				}
			}
		}
		return false
	}

	// A. Staged comparison (HEAD minus conflicts vs stage-0 tree).
	var stagedList []StagedChange
	if !rootTreeMatches {
		stagedList, err = CompareStagedEntries(ctx, headViews, stage0Views, objs, opts.Selector, opts.StagedDetection)
		if err != nil {
			return StatusReport{}, err
		}
	}
	for i := range stagedList {
		sc := stagedList[i]
		out.Staged = append(out.Staged, sc)
		cp := sc
		if emit(StatusItem{Kind: StatusItemStaged, Staged: &cp}) {
			return out, nil
		}
	}

	// B. Conflicted paths (stages 1..3).
	if len(conflictedSet) > 0 {
		confPaths := make([]string, 0, len(conflictedSet))
		for p := range conflictedSet {
			confPaths = append(confPaths, p)
		}
		slices.Sort(confPaths)
		for _, p := range confPaths {
			if err := ctx.Err(); err != nil {
				return StatusReport{}, err
			}
			stageEnts := idx.PathEntries(p)
			kind := diff.SubjectRegular
			for _, se := range stageEnts {
				if se.Mode == object.ModeGitlink {
					kind = diff.SubjectSubmodule
					break
				}
			}
			m, mErr := matchPathSelector(ctx, opts.Selector, p, kind)
			if mErr != nil {
				return StatusReport{}, mErr
			}
			if !m.Select {
				continue
			}
			var ce ConflictedEntry
			ce.Path = p
			var mask uint8
			var anyMode object.Mode
			for _, se := range stageEnts {
				if !se.Stage.IsConflict() {
					continue
				}
				slotIdx := int(se.Stage - 1)
				ce.Stages[slotIdx] = ConflictStageSlot{
					Present: true,
					Mode:    se.Mode,
					ID:      se.ID,
				}
				mask |= 1 << slotIdx
				anyMode = se.Mode
			}
			ce.Code = conflictCodeFromMask(mask)
			if ws != nil {
				if wsEnt, lErr := ws.Lstat(ctx, p); lErr == nil {
					ce.WorktreeMode = observedWorktreeMode(wsEnt, props, anyMode)
				} else if !errors.Is(lErr, ErrNoEntry) {
					return StatusReport{}, lErr
				}
			}
			out.Conflicts = append(out.Conflicts, ce)
			cp := ce
			if emit(StatusItem{Kind: StatusItemConflicted, Conflicted: &cp}) {
				return out, nil
			}
		}
	}

	// C. Unstaged comparison (stage-0 non-conflicted entries vs workspace).
	if ws != nil {
		var rawUnstaged []diff.TreeDifference
		memBlobs := make(map[object.ID][]byte)
		unstagedMeta := make(map[string]UnstagedChange)
		needRawBytes := opts.UnstagedDetection.Mode != diff.DetectNone
		if len(sparseAssumed) > 0 {
			out.AssumedPaths = append(out.AssumedPaths, sparseAssumed...)
		}

		for _, e := range stage0Entries {
			if err := ctx.Err(); err != nil {
				return StatusReport{}, err
			}
			if _, skipSub := ignoredSubmodules[e.Path]; skipSub {
				continue
			}
			m, mErr := matchPathSelector(ctx, opts.Selector, e.Path, subjectKindForMode(e.Mode))
			if mErr != nil {
				return StatusReport{}, mErr
			}
			if !m.Select {
				continue
			}

			// Submodule gitlink entries are evaluated exclusively through SubmoduleHandler.
			if e.Mode == object.ModeGitlink {
				if subSt, hasSub := out.Submodules[e.Path]; hasSub && subSt.Dirty() {
					subCopy := subSt
					wtID := e.ID
					if subSt.ActualCommitID.IsSet() {
						wtID = subSt.ActualCommitID
					}
					uc := UnstagedChange{
						Status:       diff.StatusModified,
						Path:         e.Path,
						IndexMode:    object.ModeGitlink,
						WorktreeMode: object.ModeGitlink,
						IndexID:      e.ID,
						WorktreeID:   wtID,
						Submodule:    &subCopy,
					}
					unstagedMeta[e.Path] = uc
					rawUnstaged = append(rawUnstaged, diff.TreeDifference{
						Status: diff.StatusModified,
						Old:    diff.Side{Path: e.Path, Mode: e.Mode, ID: e.ID, Present: true},
						New:    diff.Side{Path: e.Path, Mode: e.Mode, ID: wtID, Present: true},
					})
				}
				continue
			}

			// Entry flags: AssumeValid / SkipWorktree.
			if e.Flags.SkipWorktree || e.Flags.AssumeValid {
				if opts.HonorEntryFlags && !opts.VerifyExcludedEntries {
					out.AssumedPaths = append(out.AssumedPaths, AssumedPath{
						Path:             e.Path,
						AssumeValid:      e.Flags.AssumeValid,
						SkipWorktree:     e.Flags.SkipWorktree,
						AssumedUnchanged: true,
					})
					continue
				}
				if e.Flags.SkipWorktree && !opts.VerifyExcludedEntries {
					out.AssumedPaths = append(out.AssumedPaths, AssumedPath{
						Path:               e.Path,
						SkipWorktree:       true,
						UnverifiedExcluded: true,
					})
					continue
				}
			}

			// FSMonitor / DirtyPathHint fast skip for clean baseline entries outside
			// candidate-dirty paths.
			if dirtySet.Valid && !e.Flags.IntentToAdd && !index.StatIsZero(e.Stat) &&
				!(opts.UseStatCache && index.IsRacyStat(e.Stat, effStatOpts)) &&
				!(e.Stat.Size == 0 && !object.IsEmptyBlob(e.ID)) &&
				!dirtyMatcher.matches(e.Path) {
				continue
			}

			wsEnt, lErr := ws.Lstat(ctx, e.Path)
			if lErr != nil {
				if errors.Is(lErr, ErrNoEntry) {
					if e.Flags.SkipWorktree && opts.VerifyExcludedEntries {
						out.AssumedPaths = append(out.AssumedPaths, AssumedPath{
							Path:               e.Path,
							SkipWorktree:       true,
							UnverifiedExcluded: true,
						})
						continue
					}
					uc := UnstagedChange{
						Status:      diff.StatusDeleted,
						Path:        e.Path,
						IndexMode:   e.Mode,
						IndexID:     e.ID,
						IntentToAdd: e.Flags.IntentToAdd,
					}
					unstagedMeta[e.Path] = uc
					rawUnstaged = append(rawUnstaged, diff.TreeDifference{
						Status: diff.StatusDeleted,
						Old:    diff.Side{Path: e.Path, Mode: e.Mode, ID: e.ID, Present: true},
					})
					continue
				}
				return StatusReport{}, lErr
			}

			// Directory or special entry standing where a file/symlink index entry sits.
			if wsEnt.Kind == KindDirectory || wsEnt.Kind == KindOther {
				st := diff.StatusDeleted
				if e.Flags.IntentToAdd {
					continue
				}
				uc := UnstagedChange{
					Status:    st,
					Path:      e.Path,
					IndexMode: e.Mode,
					IndexID:   e.ID,
				}
				unstagedMeta[e.Path] = uc
				rawUnstaged = append(rawUnstaged, diff.TreeDifference{
					Status: st,
					Old:    diff.Side{Path: e.Path, Mode: e.Mode, ID: e.ID, Present: true},
				})
				continue
			}

			wtMode := observedWorktreeMode(wsEnt, props, e.Mode)
			if e.Flags.IntentToAdd {
				blobID, rawBytes, bErr := wsHelper.computeStoredBlobIDAndRaw(ctx, e.Path, wsEnt, props, fl, e.Mode, needRawBytes)
				if bErr != nil {
					return StatusReport{}, bErr
				}
				if needRawBytes {
					memBlobs[blobID] = rawBytes
				}
				uc := UnstagedChange{
					Status:       diff.StatusAdded,
					Path:         e.Path,
					IndexMode:    e.Mode,
					WorktreeMode: wtMode,
					IndexID:      e.ID,
					WorktreeID:   blobID,
					IntentToAdd:  true,
				}
				unstagedMeta[e.Path] = uc
				rawUnstaged = append(rawUnstaged, diff.TreeDifference{
					Status: diff.StatusAdded,
					New:    diff.Side{Path: e.Path, Mode: wtMode, ID: blobID, Present: true},
				})
				continue
			}

			// Incremental baseline continuity check.
			if baselineReusable && wsEnt.Stat != (index.ObservedStat{}) {
				if prevStat, ok := opts.Baseline.CleanTrackedStats[e.Path]; ok && prevStat == wsEnt.Stat {
					nextBaseline.CleanTrackedStats[e.Path] = wsEnt.Stat
					continue
				}
			}

			// Stat-cache fast path.
			if opts.UseStatCache && !(opts.VerifyExcludedEntries && (e.Flags.AssumeValid || e.Flags.SkipWorktree)) {
				cmpStat, sErr := index.CompareStat(e, wsEnt.Stat, effStatOpts)
				if sErr != nil {
					return StatusReport{}, sErr
				}
				if cmpStat.Verdict == index.StatMatches {
					nextBaseline.CleanTrackedStats[e.Path] = wsEnt.Stat
					continue
				}
			}

			// Check kind / executable mode mismatch.
			kindDiffers := (e.Mode == object.ModeSymlink) != (wtMode == object.ModeSymlink)
			modeDiffers := kindDiffers || (props.SupportsExecutable && (e.Mode == object.ModeExecutable) != (wtMode == object.ModeExecutable))

			blobID, rawBytes, bErr := wsHelper.computeStoredBlobIDAndRaw(ctx, e.Path, wsEnt, props, fl, e.Mode, needRawBytes)
			if bErr != nil {
				return StatusReport{}, bErr
			}
			if !modeDiffers && blobID == e.ID {
				nextBaseline.CleanTrackedStats[e.Path] = wsEnt.Stat
				continue
			}
			if needRawBytes {
				memBlobs[blobID] = rawBytes
			}
			st := diff.StatusModified
			if kindDiffers {
				st = diff.StatusTypeChanged
			}
			uc := UnstagedChange{
				Status:       st,
				Path:         e.Path,
				IndexMode:    e.Mode,
				WorktreeMode: wtMode,
				IndexID:      e.ID,
				WorktreeID:   blobID,
			}
			unstagedMeta[e.Path] = uc
			rawUnstaged = append(rawUnstaged, diff.TreeDifference{
				Status: st,
				Old:    diff.Side{Path: e.Path, Mode: e.Mode, ID: e.ID, Present: true},
				New:    diff.Side{Path: e.Path, Mode: wtMode, ID: blobID, Present: true},
			})
		}

		if opts.UnstagedDetection.Mode != diff.DetectNone && len(rawUnstaged) > 0 {
			var copySrc []diff.Side
			if opts.UnstagedDetection.Mode == diff.DetectCopies && opts.UnstagedDetection.FindCopiesHarder {
				for _, e := range stage0Entries {
					if !e.Flags.IntentToAdd && e.Mode != object.ModeGitlink {
						copySrc = append(copySrc, diff.Side{Path: e.Path, Mode: e.Mode, ID: e.ID, Present: true})
					}
				}
			}
			res, dErr := diff.Detect(ctx, rawUnstaged, diff.DetectionOptions{
				Policy:      diff.GitDetectionPolicy(opts.UnstagedDetection),
				Bounds:      diff.DefaultDetectionBounds(),
				Content:     &readerContentSource{format: format, objs: objs, memData: memBlobs},
				CopySources: copySrc,
			})
			if dErr != nil {
				return StatusReport{}, dErr
			}
			for _, d := range res.Differences {
				p := d.New.Path
				if !d.New.Present {
					p = d.Old.Path
				}
				uc, ok := unstagedMeta[p]
				if !ok {
					uc = UnstagedChange{
						Status:       d.Status,
						Path:         p,
						IndexMode:    d.Old.Mode,
						WorktreeMode: d.New.Mode,
						IndexID:      d.Old.ID,
						WorktreeID:   d.New.ID,
					}
				}
				uc.Status = d.Status
				if d.Status == diff.StatusRenamed || d.Status == diff.StatusCopied {
					uc.OldPath = d.Old.Path
					uc.IndexMode = d.Old.Mode
					uc.IndexID = d.Old.ID
				}
				uc.Score = similarityPercent(d.Score)
				out.Unstaged = append(out.Unstaged, uc)
				cp := uc
				if emit(StatusItem{Kind: StatusItemUnstaged, Unstaged: &cp}) {
					return out, nil
				}
			}
		} else {
			for _, d := range rawUnstaged {
				p := d.New.Path
				if !d.New.Present {
					p = d.Old.Path
				}
				uc := unstagedMeta[p]
				out.Unstaged = append(out.Unstaged, uc)
				cp := uc
				if emit(StatusItem{Kind: StatusItemUnstaged, Unstaged: &cp}) {
					return out, nil
				}
			}
		}
		if len(sparseAssumed) > 0 && len(out.AssumedPaths) > 1 {
			slices.SortFunc(out.AssumedPaths, func(a, b AssumedPath) int {
				return strings.Compare(a.Path, b.Path)
			})
		}
	}

	// D. Unrecorded workspace scan.
	if ws != nil && (opts.Untracked != UntrackedNo || opts.Ignored != IgnoredNo) {
		untrackedOut, ignoredOut, err := wsHelper.scanUnrecordedDir(
			ctx,
			"",
			false,
			opts,
			ig,
			nestedDet,
			trackedPaths,
			conflictedSet,
			gitlinkPaths,
			trackedAncestors,
			dirtySet.Valid,
			dirtyMatcher,
			baselineReusable,
			nextBaseline,
		)
		if err != nil {
			return StatusReport{}, err
		}
		if opts.Untracked != UntrackedNo {
			for _, u := range untrackedOut {
				out.Untracked = append(out.Untracked, u)
				cp := u
				if emit(StatusItem{Kind: StatusItemUntracked, Unrecorded: &cp}) {
					return out, nil
				}
			}
		}
		if opts.Ignored != IgnoredNo {
			for _, igPath := range ignoredOut {
				out.Ignored = append(out.Ignored, igPath)
				cp := igPath
				if emit(StatusItem{Kind: StatusItemIgnored, Unrecorded: &cp}) {
					return out, nil
				}
			}
		}
	}

	out.Baseline = nextBaseline
	return out, nil
}

func (w *Worktree) scanUnrecordedDir(
	ctx context.Context,
	dir string,
	ancestorIgnored bool,
	opts StatusOptions,
	ig Ignore,
	nestedDet NestedRepoDetector,
	trackedPaths map[string]index.Entry,
	conflictedSet map[string]struct{},
	gitlinkPaths map[string]struct{},
	trackedAncestors map[string]struct{},
	dirtyValid bool,
	dirtyMatcher dirtyPathMatcher,
	baselineReusable bool,
	nextBaseline *StatusBaseline,
) (untracked []UnrecordedPath, ignored []UnrecordedPath, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	// FSMonitor + baseline untracked directory reuse when dir has valid clean
	// coverage and no candidate-dirty path touches dir.
	if dir != "" && dirtyValid && baselineReusable && !dirtyMatcher.matches(dir) {
		uCached, hasU := opts.Baseline.CleanUntrackedDirs[dir]
		iCached, hasI := opts.Baseline.CleanIgnoredDirs[dir]
		if hasU && hasI {
			nextBaseline.CleanUntrackedDirs[dir] = slices.Clone(uCached)
			nextBaseline.CleanIgnoredDirs[dir] = slices.Clone(iCached)
			return slices.Clone(uCached), slices.Clone(iCached), nil
		}
	}

	entries, err := w.ws.ReadDir(ctx, dir)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return nil, nil, nil
		}
		return nil, nil, err
	}

	for _, ent := range entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		rel := joinRelPath(dir, ent.Name)

		if ent.Kind != KindDirectory {
			_, inStage0 := trackedPaths[rel]
			_, inConf := conflictedSet[rel]
			if inStage0 || inConf {
				continue
			}
			m, mErr := matchPathSelector(ctx, opts.Selector, rel, diff.SubjectRegular)
			if mErr != nil {
				return nil, nil, mErr
			}
			if !m.Select {
				continue
			}
			isIgn := ancestorIgnored
			if !isIgn && ig != nil {
				isIgn, err = ig.IsIgnored(ctx, rel, false)
				if err != nil {
					return nil, nil, err
				}
			}
			if isIgn {
				ignored = append(ignored, UnrecordedPath{Path: rel, Kind: UnrecordedIgnored})
			} else {
				untracked = append(untracked, UnrecordedPath{Path: rel, Kind: UnrecordedUntracked})
			}
			continue
		}

		// Directory entry: 1. If recorded as a gitlink (0160000) in stage-0 or any
		// conflicted stage (1..3), never report or descend into it as unrecorded paths.
		if _, isGitlink := gitlinkPaths[rel]; isGitlink {
			continue
		}

		if opts.Selector != nil {
			selDir, sErr := diff.ApplySelector(ctx, opts.Selector, diff.SelectInput{
				Path:  rel,
				Kind:  diff.SubjectDirectory,
				Shape: diff.ShapeFilesOnly,
			})
			if sErr != nil {
				return nil, nil, sErr
			}
			if !selDir.Descendants.PermitsTraversal() {
				continue
			}
		}

		_, hasRecordedDescendant := trackedAncestors[rel]

		// 2. Nested repository check when no recorded path lies at or beneath rel.
		if !hasRecordedDescendant {
			isNested := false
			if nestedDet != nil {
				isNested, err = nestedDet.IsNestedRepository(ctx, w.ws, rel)
				if err != nil {
					return nil, nil, err
				}
			}
			if isNested {
				m, mErr := matchPathSelector(ctx, opts.Selector, rel, diff.SubjectSubmodule)
				if mErr != nil {
					return nil, nil, mErr
				}
				if m.Select {
					dirIgnored := ancestorIgnored
					if !dirIgnored && ig != nil {
						dirIgnored, err = ig.IsIgnored(ctx, rel, true)
						if err != nil {
							return nil, nil, err
						}
					}
					if dirIgnored {
						ignored = append(ignored, UnrecordedPath{
							Path:       rel + "/",
							Kind:       UnrecordedIgnored,
							IsDir:      true,
							NestedRepo: true,
						})
					} else {
						untracked = append(untracked, UnrecordedPath{
							Path:       rel + "/",
							Kind:       UnrecordedUntracked,
							IsDir:      true,
							NestedRepo: true,
						})
					}
				}
				continue
			}
		}

		dirSelfIgnored := ancestorIgnored
		if !dirSelfIgnored && ig != nil {
			dirSelfIgnored, err = ig.IsIgnored(ctx, rel, true)
			if err != nil {
				return nil, nil, err
			}
		}

		// Under parent-directory exclusion, once a directory with no recorded
		// descendants is itself ignored, every path beneath it has an ignored ancestor
		// so none can be untracked.
		if dirSelfIgnored && !hasRecordedDescendant {
			if opts.Ignored == IgnoredNo {
				continue
			}
			// Must still verify the directory holds at least one file beneath it
			// because empty directories are never reported.
			hasFile, fErr := w.dirContainsAnyFile(ctx, rel, opts.Selector)
			if fErr != nil {
				return nil, nil, fErr
			}
			if !hasFile {
				continue
			}
			ignored = append(ignored, UnrecordedPath{
				Path:  rel + "/",
				Kind:  UnrecordedIgnored,
				IsDir: true,
			})
			continue
		}

		subUntracked, subIgnored, subErr := w.scanUnrecordedDir(
			ctx,
			rel,
			dirSelfIgnored,
			opts,
			ig,
			nestedDet,
			trackedPaths,
			conflictedSet,
			gitlinkPaths,
			trackedAncestors,
			dirtyValid,
			dirtyMatcher,
			baselineReusable,
			nextBaseline,
		)
		if subErr != nil {
			return nil, nil, subErr
		}

		// Empty directory holding no file directly or beneath is never reported.
		if len(subUntracked) == 0 && len(subIgnored) == 0 {
			continue
		}

		if !hasRecordedDescendant {
			if len(subUntracked) > 0 && opts.Untracked == UntrackedNormal {
				// Directory holds no recorded path and >=1 untracked path -> collapse to one
				// untracked directory entry regardless of ignored siblings inside it!
				untracked = append(untracked, UnrecordedPath{
					Path:  rel + "/",
					Kind:  UnrecordedUntracked,
					IsDir: true,
				})
				continue
			}
			if len(subUntracked) == 0 && len(subIgnored) > 0 && !dirSelfIgnored {
				// Directory is NOT itself ignored and holds ONLY ignored paths:
				if opts.Ignored == IgnoredTraditional {
					ignored = append(ignored, UnrecordedPath{
						Path:  rel + "/",
						Kind:  UnrecordedIgnored,
						IsDir: true,
					})
					continue
				}
				if opts.Ignored == IgnoredMatching {
					ignored = append(ignored, subIgnored...)
					continue
				}
				continue
			}
		}

		untracked = append(untracked, subUntracked...)
		ignored = append(ignored, subIgnored...)
	}

	if dir != "" {
		nextBaseline.CleanUntrackedDirs[dir] = slices.Clone(untracked)
		nextBaseline.CleanIgnoredDirs[dir] = slices.Clone(ignored)
	}
	return untracked, ignored, nil
}

func (w *Worktree) dirContainsAnyFile(ctx context.Context, dir string, sel diff.Selector) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	entries, err := w.ws.ReadDir(ctx, dir)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return false, nil
		}
		return false, err
	}
	for _, ent := range entries {
		rel := joinRelPath(dir, ent.Name)
		if ent.Kind != KindDirectory {
			m, mErr := matchPathSelector(ctx, sel, rel, diff.SubjectRegular)
			if mErr != nil {
				return false, mErr
			}
			if m.Select {
				return true, nil
			}
			continue
		}
		ok, dErr := w.dirContainsAnyFile(ctx, rel, sel)
		if dErr != nil {
			return false, dErr
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

// RefreshOptions configures an explicit [Worktree.RefreshIndex] call.
type RefreshOptions struct {
	Stat             index.StatOptions
	Filter           Filter
	SubmoduleHandler SubmoduleStatusHandler
	LockWaitBound    time.Duration
}

// DefaultRefreshOptions returns standard Unix stat refresh options.
func DefaultRefreshOptions() RefreshOptions {
	return RefreshOptions{
		Stat: index.DefaultStatOptions(),
	}
}

// RefreshReport summarizes the result of [Worktree.RefreshIndexDetail],
// retaining the underlying [index.MutationResult] alongside sorted matching and
// non-matching tracked index paths.
type RefreshReport struct {
	Mutation    index.MutationResult
	Matching    []string
	NonMatching []string
}

// RefreshIndex explicitly updates cached stat fingerprints on stage-0 entries
// in w's index whose workspace files match their recorded blob content,
// smudging racy entries whose stat fields match at the index timestamp while
// content differs.
func (w *Worktree) RefreshIndex(ctx context.Context, opts RefreshOptions) (index.MutationResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.RefreshIndex is misuse")
	}
	rep, err := w.RefreshIndexDetail(ctx, opts)
	return rep.Mutation, err
}

// RefreshIndexDetail performs [Worktree.RefreshIndex] and additionally reports
// sorted matching and non-matching paths across the locked index snapshot.
func (w *Worktree) RefreshIndexDetail(ctx context.Context, opts RefreshOptions) (RefreshReport, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.RefreshIndexDetail is misuse")
	}
	if err := index.ValidateStatOptions(opts.Stat); err != nil {
		return RefreshReport{}, &InvalidOptionsError{
			Option: "Stat",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	if err := ctx.Err(); err != nil {
		return RefreshReport{}, err
	}
	if w.indexStore == nil || w.ws == nil {
		return RefreshReport{}, nil
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return RefreshReport{}, err
	}
	defer unlockOp()

	lease, err := w.indexStore.LockIndex(ctx, opts.LockWaitBound)
	if err != nil {
		return RefreshReport{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	snap := lease.Snapshot()
	if snap.Index == nil {
		return RefreshReport{}, nil
	}
	workIdx := snap.Index.Clone()
	props := w.ws.Properties()
	effStat := opts.Stat
	effStat.CheckExecutable = effStat.CheckExecutable && props.SupportsExecutable
	effStat.SupportSymlinks = effStat.SupportSymlinks && props.SupportsSymlinks
	if snap.HasMTime {
		effStat.IndexMTimeSec = snap.MTimeSec
		effStat.IndexMTimeNsec = snap.MTimeNsec
	}

	fl := opts.Filter
	if fl == nil {
		fl = w.filter
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}

	matchState := make(map[string]bool)
	unmergedPaths := make(map[string]bool)
	for _, e := range workIdx.Entries() {
		if e.Stage != index.StageMerged {
			unmergedPaths[e.Path] = true
			continue
		}
		if e.Mode == object.ModeDir {
			continue
		}
		if e.Flags.IntentToAdd {
			matchState[e.Path] = false
			continue
		}
		if e.Flags.SkipWorktree || e.Flags.AssumeValid {
			matchState[e.Path] = true
			continue
		}
		if e.Mode == object.ModeGitlink {
			subH := opts.SubmoduleHandler
			if fn, ok := subH.(SubmoduleStatusHandlerFunc); ok && fn == nil {
				subH = nil
			}
			if subH != nil {
				subSt, sErr := subH.InspectSubmodule(ctx, e.Path, e.ID)
				if sErr != nil {
					return RefreshReport{}, sErr
				}
				matchState[e.Path] = subSt.IgnoreAll || !subSt.Dirty()
				continue
			}
			wsEnt, lErr := w.ws.Lstat(ctx, e.Path)
			if lErr != nil {
				if errors.Is(lErr, ErrNoEntry) {
					matchState[e.Path] = false
					continue
				}
				return RefreshReport{}, lErr
			}
			if wsEnt.Kind != KindDirectory {
				matchState[e.Path] = false
				continue
			}
			obsStat := wsEnt.Stat
			obsStat.Kind = index.ObservedDirectory
			cmpRes, cErr := index.CompareStat(e, obsStat, effStat)
			if cErr != nil {
				return RefreshReport{}, cErr
			}
			matchState[e.Path] = cmpRes.Verdict != index.StatChanged
			continue
		}
	}

	res, err := index.Refresh(ctx, workIdx, effStat, func(ctx context.Context, e index.Entry) (index.ObservedStat, bool, func(context.Context) (bool, error), error) {
		wsEnt, lErr := w.ws.Lstat(ctx, e.Path)
		if lErr != nil {
			if errors.Is(lErr, ErrNoEntry) {
				matchState[e.Path] = false
				return index.ObservedStat{}, false, nil, nil
			}
			return index.ObservedStat{}, false, nil, lErr
		}
		if wsEnt.Kind != KindRegular && wsEnt.Kind != KindSymlink {
			matchState[e.Path] = false
			return index.ObservedStat{}, false, nil, nil
		}
		cmpRes, cErr := index.CompareStat(e, wsEnt.Stat, effStat)
		if cErr != nil {
			return index.ObservedStat{}, false, nil, cErr
		}
		if cmpRes.Verdict == index.StatMatches || cmpRes.Verdict == index.StatAssumedUnchanged {
			matchState[e.Path] = true
		} else if cmpRes.Verdict == index.StatChanged {
			matchState[e.Path] = false
		}
		return wsEnt.Stat, true, func(ctx context.Context) (bool, error) {
			effProps := props
			effProps.SupportsExecutable = effStat.CheckExecutable
			effProps.SupportsSymlinks = effStat.SupportSymlinks
			if observedWorktreeMode(wsEnt, effProps, e.Mode) != e.Mode {
				matchState[e.Path] = false
				return false, nil
			}
			blobID, _, bErr := w.computeStoredBlobIDNoWrite(ctx, e.Path, wsEnt, effProps, fl, e.Mode)
			if bErr != nil {
				return false, bErr
			}
			eq := blobID == e.ID
			matchState[e.Path] = eq
			return eq, nil
		}, nil
	})
	if err != nil {
		return RefreshReport{}, err
	}

	for p := range unmergedPaths {
		matchState[p] = false
	}
	var matching, nonMatching []string
	for p, ok := range matchState {
		if ok {
			matching = append(matching, p)
		} else {
			nonMatching = append(nonMatching, p)
		}
	}
	slices.Sort(matching)
	slices.Sort(nonMatching)
	report := RefreshReport{
		Mutation:    res,
		Matching:    matching,
		NonMatching: nonMatching,
	}

	if len(res.Updated) == 0 {
		_ = w.withdrawRetiredStashFrameLocked(ctx)
		return report, nil
	}
	if _, err := lease.Commit(ctx, workIdx); err != nil {
		return RefreshReport{}, err
	}
	committed = true
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return report, err
	}
	return report, nil
}

func diffStatusCodeChar(s diff.Status) byte {
	switch s {
	case diff.StatusAdded:
		return 'A'
	case diff.StatusModified:
		return 'M'
	case diff.StatusDeleted:
		return 'D'
	case diff.StatusRenamed:
		return 'R'
	case diff.StatusCopied:
		return 'C'
	case diff.StatusTypeChanged:
		return 'T'
	default:
		return '.'
	}
}

func quotePorcelainPath(p string) string {
	return quote.CStyle(p, true)
}

func formatSubmoduleToken(isSub bool, sub *SubmoduleStatus) string {
	if !isSub {
		return "N..."
	}
	c, m, u := byte('.'), byte('.'), byte('.')
	if sub != nil {
		if sub.NewCommits {
			c = 'C'
		}
		if sub.ModifiedContent {
			m = 'M'
		}
		if sub.UntrackedContent && !sub.IgnoreUntracked {
			u = 'U'
		}
	}
	return string([]byte{'S', c, m, u})
}

// FormatPorcelainV2 renders a [StatusReport] in Git's `status --porcelain=v2`
// wire format for conformance comparison and machine consumption.
func FormatPorcelainV2(format object.Format, r StatusReport) []byte {
	if !format.Valid() {
		format = object.SHA1
	}
	nullID, _ := format.NullID()
	hexOrZero := func(id object.ID) string {
		if !id.IsSet() {
			return nullID.String()
		}
		return id.String()
	}

	type combinedRow struct {
		path   string
		staged *StagedChange
		unstg  *UnstagedChange
	}
	byPath := make(map[string]*combinedRow)
	for i := range r.Staged {
		sc := &r.Staged[i]
		byPath[sc.Path] = &combinedRow{path: sc.Path, staged: sc}
	}
	for i := range r.Unstaged {
		uc := &r.Unstaged[i]
		row, ok := byPath[uc.Path]
		if !ok {
			row = &combinedRow{path: uc.Path}
			byPath[uc.Path] = row
		}
		row.unstg = uc
	}
	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	var buf bytes.Buffer
	for _, p := range paths {
		row := byPath[p]
		x, y := byte('.'), byte('.')
		var modeH, modeI, modeW object.Mode
		var idH, idI object.ID
		var renameChar byte
		var renameScore int
		var origPath string
		var sub *SubmoduleStatus

		if row.staged != nil {
			x = diffStatusCodeChar(row.staged.Status)
			modeH = row.staged.OldMode
			modeI = row.staged.NewMode
			idH = row.staged.OldID
			idI = row.staged.NewID
			if row.staged.Status == diff.StatusRenamed || row.staged.Status == diff.StatusCopied {
				renameChar = x
				renameScore = row.staged.Score
				origPath = row.staged.OldPath
			}
		}
		if row.unstg != nil {
			y = diffStatusCodeChar(row.unstg.Status)
			if row.staged == nil {
				if row.unstg.IntentToAdd {
					modeH = 0
					modeI = 0
				} else {
					modeH = row.unstg.IndexMode
					modeI = row.unstg.IndexMode
					idH = row.unstg.IndexID
					idI = row.unstg.IndexID
				}
			}
			modeW = row.unstg.WorktreeMode
			sub = row.unstg.Submodule
			if origPath == "" && (row.unstg.Status == diff.StatusRenamed || row.unstg.Status == diff.StatusCopied) {
				renameChar = y
				renameScore = row.unstg.Score
				origPath = row.unstg.OldPath
			}
		} else {
			modeW = modeI
		}
		if sub == nil && r.Submodules != nil {
			if st, ok := r.Submodules[p]; ok {
				cp := st
				sub = &cp
			}
		}
		isSub := modeH == object.ModeGitlink || modeI == object.ModeGitlink || modeW == object.ModeGitlink
		subTok := formatSubmoduleToken(isSub, sub)

		if origPath != "" {
			fmt.Fprintf(&buf, "2 %c%c %s %06o %06o %06o %s %s %c%d %s\t%s\n",
				x, y, subTok,
				uint32(modeH), uint32(modeI), uint32(modeW),
				hexOrZero(idH), hexOrZero(idI),
				renameChar, renameScore,
				quotePorcelainPath(p), quotePorcelainPath(origPath))
		} else {
			fmt.Fprintf(&buf, "1 %c%c %s %06o %06o %06o %s %s %s\n",
				x, y, subTok,
				uint32(modeH), uint32(modeI), uint32(modeW),
				hexOrZero(idH), hexOrZero(idI),
				quotePorcelainPath(p))
		}
	}

	for _, ce := range r.Conflicts {
		isSub := ce.Stages[0].Mode == object.ModeGitlink ||
			ce.Stages[1].Mode == object.ModeGitlink ||
			ce.Stages[2].Mode == object.ModeGitlink ||
			ce.WorktreeMode == object.ModeGitlink
		subTok := formatSubmoduleToken(isSub, ce.Submodule)
		fmt.Fprintf(&buf, "u %s %s %06o %06o %06o %06o %s %s %s %s\n",
			ce.Code, subTok,
			uint32(ce.Stages[0].Mode), uint32(ce.Stages[1].Mode), uint32(ce.Stages[2].Mode),
			uint32(ce.WorktreeMode),
			hexOrZero(ce.Stages[0].ID), hexOrZero(ce.Stages[1].ID), hexOrZero(ce.Stages[2].ID),
			quotePorcelainPath(ce.Path))
	}

	for _, u := range r.Untracked {
		fmt.Fprintf(&buf, "? %s\n", quotePorcelainPath(u.Path))
	}
	for _, ig := range r.Ignored {
		fmt.Fprintf(&buf, "! %s\n", quotePorcelainPath(ig.Path))
	}
	return buf.Bytes()
}
