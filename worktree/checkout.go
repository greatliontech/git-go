package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// CheckoutMode selects the path-decision rule set of a checkout plan.
type CheckoutMode uint8

const (
	// CheckoutTwoTree is the default two-tree update (`checkout` without
	// `--merge` / two-tree `read-tree -m -u`): paths equal in baseline and
	// target trees keep local staged and unstaged changes.
	CheckoutTwoTree CheckoutMode = 0
	// CheckoutReset is the one-way reset update (`reset --hard` / `read-tree
	// --reset -u`), discarding local changes and obstructing unrecorded files.
	CheckoutReset CheckoutMode = 1
	// CheckoutMergeUpdate is the single-tree merge update (`reset --merge` /
	// single-tree `read-tree -m -u`), keeping entries where `I == T` and
	// updating entries whose workspace files match `I`.
	CheckoutMergeUpdate CheckoutMode = 2
	// CheckoutPathLimited updates only paths matched by a selector from an
	// explicit tree or index stage (`checkout <tree> -- <paths>` / `restore`).
	CheckoutPathLimited CheckoutMode = 3
)

// Valid reports whether m is a defined [CheckoutMode].
func (m CheckoutMode) Valid() bool { return m <= CheckoutPathLimited }

// String returns the canonical name of m.
func (m CheckoutMode) String() string {
	switch m {
	case CheckoutTwoTree:
		return "two-tree"
	case CheckoutReset:
		return "reset"
	case CheckoutMergeUpdate:
		return "merge-update"
	case CheckoutPathLimited:
		return "path-limited"
	default:
		return fmt.Sprintf("CheckoutMode(%d)", uint8(m))
	}
}

// CheckoutActionKind classifies the planned mutation for a single path in a
// [CheckoutPlan].
type CheckoutActionKind uint8

const (
	// ActionKeep leaves both the workspace file and index entry as they are.
	ActionKeep CheckoutActionKind = iota + 1
	// ActionWrite writes the target's content to the workspace and updates the
	// index entry (or sets SkipWorktree without writing when sparse-excluded).
	ActionWrite
	// ActionRemove removes the workspace file (if present) and deletes or
	// marks-skipped the index entry.
	ActionRemove
	// ActionIndexOnly updates only the index entry without touching the
	// workspace file.
	ActionIndexOnly
)

// String returns the canonical name of k.
func (k CheckoutActionKind) String() string {
	switch k {
	case ActionKeep:
		return "keep"
	case ActionWrite:
		return "write"
	case ActionRemove:
		return "remove"
	case ActionIndexOnly:
		return "index-only"
	default:
		return "unknown"
	}
}

// MutationGuarantee describes the atomicity and writer-exclusion scope of a
// [CheckoutPlan] and [CheckoutResult].
type MutationGuarantee uint8

const (
	// GuaranteeAtomic indicates all-at-once workspace and index visibility on an
	// in-memory [TreeWorkspace].
	GuaranteeAtomic MutationGuarantee = 1
	// GuaranteePerFileUnderIndexLock indicates per-file whole-entry replacement
	// and removal serialized under `index.lock` with a single atomic index
	// replacement at completion (carrying the standard OS external-writer window
	// against processes not participating in `index.lock`).
	GuaranteePerFileUnderIndexLock MutationGuarantee = 2
)

// String returns the canonical name of g.
func (g MutationGuarantee) String() string {
	switch g {
	case GuaranteeAtomic:
		return "atomic"
	case GuaranteePerFileUnderIndexLock:
		return "per-file-under-index-lock"
	default:
		return "unknown"
	}
}

// ReadOnlyRule answers whether a materialized workspace file at path should be
// marked read-only (for example Git LFS `lockable` paths).
type ReadOnlyRule interface {
	IsReadOnly(ctx context.Context, path string) (bool, error)
}

// ReadOnlyRuleFunc adapts an ordinary function to [ReadOnlyRule].
type ReadOnlyRuleFunc func(ctx context.Context, path string) (bool, error)

// IsReadOnly invokes f(ctx, path), returning (false, nil) when f is nil.
func (f ReadOnlyRuleFunc) IsReadOnly(ctx context.Context, path string) (bool, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in ReadOnlyRuleFunc.IsReadOnly is misuse")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if f == nil {
		return false, nil
	}
	return f(ctx, path)
}

func normReadOnlyRule(r ReadOnlyRule) ReadOnlyRule {
	if fn, ok := r.(ReadOnlyRuleFunc); ok && fn == nil {
		return nil
	}
	return r
}

// SparseMatcher determines whether a tree path belongs to the active sparse
// checkout set.
type SparseMatcher interface {
	InSparseSet(ctx context.Context, path string) (bool, error)
}

// SparseMatcherFunc adapts an ordinary function to [SparseMatcher].
type SparseMatcherFunc func(ctx context.Context, path string) (bool, error)

// InSparseSet invokes f(ctx, path), returning (true, nil) when f is nil.
func (f SparseMatcherFunc) InSparseSet(ctx context.Context, path string) (bool, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in SparseMatcherFunc.InSparseSet is misuse")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if f == nil {
		return true, nil
	}
	return f(ctx, path)
}

func normSparseMatcher(m SparseMatcher) SparseMatcher {
	if fn, ok := m.(SparseMatcherFunc); ok && fn == nil {
		return nil
	}
	return m
}

// SubmoduleTransition describes a planned `0160000` gitlink transition in
// [CheckoutOptions.SubmoduleHandler].
type SubmoduleTransition struct {
	Path string
	Old  object.ID
	New  object.ID
	Mode CheckoutMode
}

// SubmoduleCheckoutHandler inspects and updates `0160000` gitlink submodules
// in-band during checkout planning and application without Tier 1 `worktree`
// importing `.gitmodules` or `os/exec`.
type SubmoduleCheckoutHandler interface {
	PlanSubmodule(ctx context.Context, tr SubmoduleTransition) error
	ApplySubmodule(ctx context.Context, tr SubmoduleTransition) error
}

// SubmoduleCheckoutFuncs adapts function fields to [SubmoduleCheckoutHandler].
type SubmoduleCheckoutFuncs struct {
	PlanFunc  func(ctx context.Context, tr SubmoduleTransition) error
	ApplyFunc func(ctx context.Context, tr SubmoduleTransition) error
}

// PlanSubmodule invokes PlanFunc if non-nil.
func (f SubmoduleCheckoutFuncs) PlanSubmodule(ctx context.Context, tr SubmoduleTransition) error {
	if ctx == nil {
		panic("worktree: nil context.Context in SubmoduleCheckoutFuncs.PlanSubmodule is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.PlanFunc == nil {
		return nil
	}
	return f.PlanFunc(ctx, tr)
}

// ApplySubmodule invokes ApplyFunc if non-nil.
func (f SubmoduleCheckoutFuncs) ApplySubmodule(ctx context.Context, tr SubmoduleTransition) error {
	if ctx == nil {
		panic("worktree: nil context.Context in SubmoduleCheckoutFuncs.ApplySubmodule is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.ApplyFunc == nil {
		return nil
	}
	return f.ApplyFunc(ctx, tr)
}

// CheckoutOptions configures [Worktree.PlanCheckout] and [Worktree.Checkout]
// using plain scalar values whose zero values mean literal off/unset.
type CheckoutOptions struct {
	Mode                  CheckoutMode
	TargetTree            object.Tree
	TargetEmpty           bool
	Selector              diff.Selector
	SourceStage           index.Stage
	SourceIndex           bool
	NoOverlay             bool
	SkipWorktreeUpdate    bool
	SkipIndexUpdate       bool
	AllowOverwriteLocal   bool
	AllowOverwriteIgnored bool
	AllowOverwriteAll     bool
	AllowUnmerged         bool
	AllowInProgress       bool
	KeepMode              bool
	RequireAtomic         bool
	Sparse                SparseMatcher
	ReadOnly              ReadOnlyRule
	SubmoduleHandler      SubmoduleCheckoutHandler
	Filter                Filter
	Ignore                Ignore
	PathValidator         index.EntryValidator
	UseStatCache          bool
	Stat                  index.StatOptions
	ContextToken          string
	LockWaitBound         time.Duration
}

// DefaultCheckoutOptions returns standard two-tree checkout options with
// stat-cache comparison enabled.
func DefaultCheckoutOptions() CheckoutOptions {
	return CheckoutOptions{
		Mode:         CheckoutTwoTree,
		UseStatCache: true,
		Stat:         index.DefaultStatOptions(),
	}
}

// PlannedPathAction describes the planned action and discard metadata for one
// path in a [CheckoutPlan].
type PlannedPathAction struct {
	Path              string
	Action            CheckoutActionKind
	TargetMode        object.Mode
	TargetID          object.ID
	TargetPresent     bool
	SparseSkipped     bool
	ReadOnly          bool
	DiscardsLocal     bool
	DiscardsStaged    bool
	DiscardsUntracked bool
}

type boundFileObservation struct {
	present bool
	kind    EntryKind
	exec    bool
	size    uint64
	stat    index.ObservedStat
	blobID  object.ID
	hasID   bool
}

// CheckoutPlan is an immutable snapshot-bound plan produced by
// [Worktree.PlanCheckout] before any workspace file or index mutation.
type CheckoutPlan struct {
	Mode       CheckoutMode
	Guarantee  MutationGuarantee
	Actions    []PlannedPathAction
	Conflicts  []CheckoutConflict
	Submodules []SubmoduleTransition

	boundBaselineUsed bool
	boundHeadPresent  bool
	boundHeadVal      reference.Value
	boundHeadUnborn   bool
	boundHeadCommitID object.ID
	boundIdxSnap      index.Snapshot
	boundFiles        map[string]boundFileObservation
	targetTreeID      object.ID
	hasTargetTree     bool
	contextToken      string
	skipIndexUpdate   bool
	skipWSUpdate      bool
	keepCacheTree     bool
	targetTree        object.Tree
	filter            Filter
	subHandler        SubmoduleCheckoutHandler
}

// HasConflicts reports whether p recorded any [CheckoutConflict].
func (p *CheckoutPlan) HasConflicts() bool {
	return p != nil && len(p.Conflicts) > 0
}

// ApplyPlanOptions configures [Worktree.ApplyCheckoutPlan].
type ApplyPlanOptions struct {
	LockWaitBound time.Duration
	ContextToken  string
	SwitchedHead  opt.Val[reference.Value]
	preheldLease  index.Lease
	preflightDone bool
}

// DefaultApplyPlanOptions returns zero-value [ApplyPlanOptions].
func DefaultApplyPlanOptions() ApplyPlanOptions {
	return ApplyPlanOptions{}
}

// CheckoutResult reports the applied mutations and guarantee of a completed or
// interrupted checkout.
type CheckoutResult struct {
	Guarantee      MutationGuarantee
	WrittenPaths   []string
	RemovedPaths   []string
	CompletedPaths []string
	IndexUpdated   bool
}

func foldCaseUnicodeKey(path string, caseInsensitive, unicodePrecomp bool) string {
	out := path
	if unicodePrecomp {
		// Collapse common decomposed combining ASCII sequences (e.g. 'e'+\u0301 -> 'é',
		// 'a'+\u0308 -> 'ä', 'o'+\u0308 -> 'ö', 'u'+\u0308 -> 'ü', 'c'+\u0327 -> 'ç',
		// 'n'+\u0303 -> 'ñ', 'a'+\u030a -> 'å') for HFS+/APFS precomposed folding
		// without external dependencies.
		out = composeCommonMarks(out)
	}
	if caseInsensitive {
		var b strings.Builder
		b.Grow(len(out))
		for _, r := range out {
			b.WriteRune(unicode.ToLower(r))
		}
		out = b.String()
	}
	return out
}

func composeCommonMarks(s string) string {
	var runes []rune
	for _, r := range s {
		if len(runes) > 0 {
			prev := runes[len(runes)-1]
			if composed, ok := combineBaseAndMark(prev, r); ok {
				runes[len(runes)-1] = composed
				continue
			}
		}
		runes = append(runes, r)
	}
	return string(runes)
}

func combineBaseAndMark(base, mark rune) (rune, bool) {
	switch mark {
	case '\u0301': // combining acute
		switch base {
		case 'a':
			return 'á', true
		case 'A':
			return 'Á', true
		case 'e':
			return 'é', true
		case 'E':
			return 'É', true
		case 'i':
			return 'í', true
		case 'I':
			return 'Í', true
		case 'o':
			return 'ó', true
		case 'O':
			return 'Ó', true
		case 'u':
			return 'ú', true
		case 'U':
			return 'Ú', true
		}
	case '\u0300': // combining grave
		switch base {
		case 'a':
			return 'à', true
		case 'e':
			return 'è', true
		case 'i':
			return 'ì', true
		case 'o':
			return 'ò', true
		case 'u':
			return 'ù', true
		}
	case '\u0308': // combining diaeresis
		switch base {
		case 'a':
			return 'ä', true
		case 'A':
			return 'Ä', true
		case 'e':
			return 'ë', true
		case 'o':
			return 'ö', true
		case 'O':
			return 'Ö', true
		case 'u':
			return 'ü', true
		case 'U':
			return 'Ü', true
		}
	case '\u0327': // combining cedilla
		switch base {
		case 'c':
			return 'ç', true
		case 'C':
			return 'Ç', true
		}
	case '\u0303': // combining tilde
		switch base {
		case 'n':
			return 'ñ', true
		case 'N':
			return 'Ñ', true
		}
	case '\u030a': // combining ring above
		switch base {
		case 'a':
			return 'å', true
		case 'A':
			return 'Å', true
		}
	}
	return 0, false
}

func checkRepresentablePaths(paths []string, props WorkspaceProperties) error {
	if !props.CaseInsensitive && !props.UnicodePrecomposed {
		return nil
	}
	seen := make(map[string]string, len(paths))
	for _, p := range paths {
		// Fold component by component so directory collisions ("Dir/a" vs "dir/b")
		// are caught as well as leaf collisions!
		parts := strings.Split(p, "/")
		var curFold, curOrig string
		for i, seg := range parts {
			fSeg := foldCaseUnicodeKey(seg, props.CaseInsensitive, props.UnicodePrecomposed)
			if i == 0 {
				curFold = fSeg
				curOrig = seg
			} else {
				curFold += "/" + fSeg
				curOrig += "/" + seg
			}
			key := fmt.Sprintf("d:%d:%s", i, curFold)
			if i == len(parts)-1 {
				key = "f:" + curFold
			}
			if prev, exists := seen[key]; exists && prev != curOrig {
				prop := "case-insensitive"
				if props.UnicodePrecomposed && !props.CaseInsensitive {
					prop = "unicode-normalization"
				}
				return &NotRepresentableError{
					Paths:    []string{prev, p},
					Property: prop,
					Reason:   fmt.Sprintf("paths %q and %q collide under workspace %s rules", prev, p, prop),
				}
			}
			seen[key] = curOrig
		}
		// Also check file vs directory collision under folded key:
		for i := 0; i < len(parts)-1; i++ {
			dirFold := foldCaseUnicodeKey(strings.Join(parts[:i+1], "/"), props.CaseInsensitive, props.UnicodePrecomposed)
			if prevFile, clash := seen["f:"+dirFold]; clash {
				return &NotRepresentableError{
					Paths:    []string{prevFile, p},
					Property: "directory-file-fold",
					Reason:   fmt.Sprintf("paths %q and %q collide under workspace folding", prevFile, p),
				}
			}
		}
		leafFold := foldCaseUnicodeKey(p, props.CaseInsensitive, props.UnicodePrecomposed)
		for d := range parts {
			if prevDir, clash := seen[fmt.Sprintf("d:%d:%s", d, leafFold)]; clash && d < len(parts)-1 {
				return &NotRepresentableError{
					Paths:    []string{prevDir, p},
					Property: "directory-file-fold",
					Reason:   fmt.Sprintf("paths %q and %q collide under workspace folding", prevDir, p),
				}
			}
		}
	}
	return nil
}

func (w *Worktree) observeFileForBinding(ctx context.Context, path string, props WorkspaceProperties, fl Filter, expectedMode object.Mode) (boundFileObservation, error) {
	if w.ws == nil {
		return boundFileObservation{}, nil
	}
	ent, err := w.ws.Lstat(ctx, path)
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
	if ent.Kind == KindRegular || ent.Kind == KindSymlink {
		if ent.ContentID.IsSet() && fl == nil {
			obs.blobID = ent.ContentID
			obs.hasID = true
		} else {
			id, _, bErr := w.computeStoredBlobIDNoWrite(ctx, path, ent, props, fl, expectedMode)
			if bErr != nil {
				return boundFileObservation{}, bErr
			}
			obs.blobID = id
			obs.hasID = true
		}
	}
	return obs, nil
}

func fileObservationsMatch(a, b boundFileObservation, props WorkspaceProperties) bool {
	if a.present != b.present {
		return false
	}
	if !a.present {
		return true
	}
	if a.kind != b.kind {
		return false
	}
	if props.SupportsExecutable && a.kind == KindRegular && a.exec != b.exec {
		return false
	}
	if a.hasID && b.hasID {
		return a.blobID == b.blobID
	}
	return a.size == b.size && a.stat.MTimeSec == b.stat.MTimeSec && a.stat.MTimeNsec == b.stat.MTimeNsec
}

func (w *Worktree) workspaceFileMatchesIndexEntry(
	ctx context.Context,
	e index.Entry,
	obs boundFileObservation,
	props WorkspaceProperties,
	useStatCache bool,
	statOpts index.StatOptions,
	ignoreAssumeValid bool,
) (bool, error) {
	if e.Flags.IntentToAdd {
		return false, nil
	}
	if e.Mode == object.ModeGitlink {
		return !obs.present || obs.kind == KindDirectory, nil
	}
	if !obs.present {
		// An absent workspace file may be overwritten or removed by checkout
		// without conflict.
		return true, nil
	}
	if !ignoreAssumeValid && e.Flags.AssumeValid {
		return true, nil
	}
	switch e.Mode {
	case object.ModeSymlink:
		if obs.kind != KindSymlink && (props.SupportsSymlinks || obs.kind != KindRegular) {
			return false, nil
		}
	default:
		if obs.kind != KindRegular {
			return false, nil
		}
		if props.SupportsExecutable && ((e.Mode == object.ModeExecutable) != obs.exec) {
			return false, nil
		}
	}
	if useStatCache && !ignoreAssumeValid {
		cmp, err := index.CompareStat(e, obs.stat, statOpts)
		if err != nil {
			return false, err
		}
		if cmp.Verdict == index.StatMatches {
			return true, nil
		}
	}
	if obs.hasID {
		return obs.blobID == e.ID, nil
	}
	return false, nil
}

func (w *Worktree) hasUnrecordedEntriesInSubtree(ctx context.Context, dir string, trackedSet map[string]struct{}) (string, bool, error) {
	if w.ws == nil {
		return "", false, nil
	}
	entries, err := w.ws.ReadDir(ctx, dir)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return "", false, nil
		}
		if errors.Is(err, ErrOutsideRoot) {
			return "", false, &UnsafePathError{Path: dir, Rule: "symlink-traversal", Cause: err}
		}
		return "", false, err
	}
	for _, ent := range entries {
		rel := joinRelPath(dir, ent.Name)
		if ent.Kind != KindDirectory {
			if _, tracked := trackedSet[rel]; !tracked {
				return rel, true, nil
			}
			continue
		}
		if _, trackedGitlink := trackedSet[rel]; trackedGitlink {
			continue
		}
		uPath, found, dErr := w.hasUnrecordedEntriesInSubtree(ctx, rel, trackedSet)
		if dErr != nil {
			return "", false, dErr
		}
		if found {
			return uPath, true, nil
		}
	}
	return "", false, nil
}

func (w *Worktree) checkWriteObstruction(
	ctx context.Context,
	path string,
	obs boundFileObservation,
	trackedSet map[string]struct{},
	plannedRemovals map[string]struct{},
	ig Ignore,
	allowOverwriteIgnored bool,
	allowOverwriteAll bool,
) (*CheckoutConflict, bool, error) {
	if w.ws == nil {
		return nil, false, nil
	}
	isIgn := func(p string, isDir bool) (bool, error) {
		if ig == nil {
			return false, nil
		}
		return ig.IsIgnored(ctx, p, isDir)
	}

	// 1. Check leading components of path for any non-directory entry (symlink or
	//    unrecorded file standing at an ancestor component).
	parts := strings.Split(path, "/")
	for i := 1; i < len(parts); i++ {
		anc := strings.Join(parts[:i], "/")
		ancEnt, lErr := w.ws.Lstat(ctx, anc)
		if lErr != nil {
			if errors.Is(lErr, ErrNoEntry) {
				break
			}
			if errors.Is(lErr, ErrOutsideRoot) {
				return nil, false, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: lErr}
			}
			return nil, false, lErr
		}
		if ancEnt.Kind == KindSymlink {
			if _, removed := plannedRemovals[anc]; !removed {
				return nil, false, &UnsafePathError{Path: path, Rule: "symlink-traversal"}
			}
		}
		if ancEnt.Kind != KindDirectory {
			if _, removed := plannedRemovals[anc]; removed {
				continue
			}
			if _, tracked := trackedSet[anc]; !tracked {
				if allowOverwriteAll {
					return nil, true, nil
				}
				if allowOverwriteIgnored {
					ign, iErr := isIgn(anc, false)
					if iErr != nil {
						return nil, false, iErr
					}
					if ign {
						return nil, true, nil
					}
				}
				return &CheckoutConflict{
					Path:   anc,
					Cause:  ConflictUntrackedOverwrite,
					Detail: fmt.Sprintf("untracked entry at %q obstructs %q", anc, path),
				}, false, nil
			}
		}
	}

	// 2. Check target path itself when not currently tracked.
	if _, tracked := trackedSet[path]; !tracked && obs.present {
		if obs.kind == KindDirectory {
			uPath, hasU, uErr := w.hasUnrecordedEntriesInSubtree(ctx, path, trackedSet)
			if uErr != nil {
				return nil, false, uErr
			}
			if hasU {
				if allowOverwriteAll {
					return nil, true, nil
				}
				if allowOverwriteIgnored {
					ign, iErr := isIgn(uPath, false)
					if iErr != nil {
						return nil, false, iErr
					}
					if ign {
						return nil, true, nil
					}
				}
				return &CheckoutConflict{
					Path:   uPath,
					Cause:  ConflictUntrackedOverwrite,
					Detail: fmt.Sprintf("untracked entry %q inside directory %q would be overwritten", uPath, path),
				}, false, nil
			}
		} else {
			if allowOverwriteAll {
				return nil, true, nil
			}
			if allowOverwriteIgnored {
				ign, iErr := isIgn(path, false)
				if iErr != nil {
					return nil, false, iErr
				}
				if ign {
					return nil, true, nil
				}
			}
			return &CheckoutConflict{
				Path:   path,
				Cause:  ConflictUntrackedOverwrite,
				Detail: "untracked working tree file would be overwritten by checkout",
			}, false, nil
		}
	}
	return nil, false, nil
}

func (w *Worktree) guaranteeForWorkspace() MutationGuarantee {
	if _, ok := w.ws.(*TreeWorkspace); ok {
		return GuaranteeAtomic
	}
	return GuaranteePerFileUnderIndexLock
}

// PlanCheckout computes a snapshot-bound [CheckoutPlan] without modifying any
// workspace file, index entry, or reference.
func (w *Worktree) PlanCheckout(ctx context.Context, opts CheckoutOptions) (*CheckoutPlan, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.PlanCheckout is misuse")
	}
	if !opts.Mode.Valid() {
		return nil, &InvalidOptionsError{
			Option: "Mode",
			Value:  fmt.Sprintf("%d", opts.Mode),
			Reason: "unrecognized CheckoutMode",
		}
	}
	if opts.SourceStage != 0 && !opts.SourceStage.IsConflict() {
		return nil, &InvalidOptionsError{
			Option: "SourceStage",
			Value:  fmt.Sprintf("%d", opts.SourceStage),
			Reason: "SourceStage must be 0 (unset) or conflict stage 1, 2, or 3",
		}
	}
	if opts.UseStatCache {
		if err := index.ValidateStatOptions(opts.Stat); err != nil {
			return nil, &InvalidOptionsError{Option: "Stat", Reason: err.Error(), Cause: err}
		}
	}
	if opts.Selector != nil {
		if sv, ok := diff.UnwrapSelectorAs[selectorValidator](opts.Selector); ok {
			if err := sv.ValidateSelector(); err != nil {
				return nil, err
			}
		}
	}
	guarantee := w.guaranteeForWorkspace()
	if opts.RequireAtomic && guarantee != GuaranteeAtomic {
		return nil, &InvalidOptionsError{
			Option: "RequireAtomic",
			Reason: "atomic workspace checkout requires an atomic workspace such as TreeWorkspace",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	validator := normEntryValidator(opts.PathValidator)
	if validator == nil {
		validator = w.PathValidator()
	}
	fl := opts.Filter
	if fl == nil {
		fl = w.filter
	}
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	ig := opts.Ignore
	if ig == nil {
		ig = w.ignore
	}
	if fn, ok := ig.(IgnoreFunc); ok && fn == nil {
		ig = nil
	}
	sparse := normSparseMatcher(opts.Sparse)
	roRule := normReadOnlyRule(opts.ReadOnly)

	var props WorkspaceProperties
	if w.ws != nil {
		props = w.ws.Properties()
	}
	effStatOpts := opts.Stat
	if opts.UseStatCache {
		effStatOpts.CheckExecutable = effStatOpts.CheckExecutable && props.SupportsExecutable
		effStatOpts.SupportSymlinks = effStatOpts.SupportSymlinks && props.SupportsSymlinks
	}

	var idxSnap index.Snapshot
	if w.indexStore != nil {
		var err error
		idxSnap, err = w.indexStore.ReadIndex(ctx)
		if err != nil {
			return nil, err
		}
		if idxSnap.HasMTime && opts.UseStatCache {
			effStatOpts.IndexMTimeSec = idxSnap.MTimeSec
			effStatOpts.IndexMTimeNsec = idxSnap.MTimeNsec
		}
	}
	var idxEntries []index.Entry
	if idxSnap.Index != nil {
		if idxSnap.Index.Format() != w.format {
			return nil, &object.FormatMismatchError{Expected: w.format, Actual: idxSnap.Index.Format()}
		}
		idxEntries = idxSnap.Index.Entries()
	}

	// Read baseline HEAD only when the checkout mode depends on baseline;
	// path-limited updates do not read HEAD unless explicitly requested.
	needsBaseline := opts.Mode == CheckoutTwoTree
	var boundHeadVal reference.Value
	var boundHeadPresent bool
	var boundHeadUnborn bool
	var boundHeadCommitID object.ID
	var headTree object.Tree
	var initialCheckout bool
	if needsBaseline {
		rawRefs := reference.RawView(w.refs)
		if rawRefs == nil {
			rawRefs = w.refs
		}
		headRef := w.effectiveHeadRef()
		hv, hErr := rawRefs.Lookup(ctx, headRef)
		if hErr == nil {
			boundHeadPresent = true
			boundHeadVal = hv
		} else if !errors.Is(hErr, reference.ErrNotExist) {
			return nil, hErr
		}
		_, _, unborn, hCommitID, ht, rErr := w.resolveHeadState(ctx)
		if rErr != nil {
			return nil, rErr
		}
		boundHeadUnborn = unborn
		boundHeadCommitID = hCommitID
		headTree = ht
		initialCheckout = unborn && !idxSnap.Present && len(idxEntries) == 0
	}

	// Collect target entries.
	var targetByPath map[string]StagedEntryView
	var targetTreeObj object.Tree
	if opts.Mode == CheckoutPathLimited && (opts.SourceStage != 0 || opts.SourceIndex) {
		wantStage := index.StageMerged
		if opts.SourceStage != 0 {
			wantStage = opts.SourceStage
		}
		targetByPath = make(map[string]StagedEntryView, len(idxEntries))
		for _, e := range idxEntries {
			if e.Stage == wantStage && !e.Flags.IntentToAdd && e.Mode != object.ModeDir {
				targetByPath[e.Path] = StagedEntryView{Path: e.Path, Mode: e.Mode, ID: e.ID}
			}
		}
	} else if !opts.TargetEmpty && opts.TargetTree != nil {
		if opts.TargetTree.Format() != w.format {
			return nil, &object.FormatMismatchError{Expected: w.format, Actual: opts.TargetTree.Format(), ID: opts.TargetTree.ID()}
		}
		targetTreeObj = bindTree(opts.TargetTree, w.objs)
		var tFlat []StagedEntryView
		if err := collectFlatTreeEntries(ctx, w.objs, targetTreeObj, "", nil, &tFlat); err != nil {
			return nil, err
		}
		targetByPath = make(map[string]StagedEntryView, len(tFlat))
		for _, te := range tFlat {
			targetByPath[te.Path] = te
		}
	}

	// 1. Upfront unsafe-path and representability checks before conflict
	//    refusal or any mutation.
	targetPathsSorted := make([]string, 0, len(targetByPath))
	for p := range targetByPath {
		targetPathsSorted = append(targetPathsSorted, p)
	}
	slices.Sort(targetPathsSorted)
	for _, p := range targetPathsSorted {
		te := targetByPath[p]
		if opts.Mode == CheckoutPathLimited {
			m, mErr := matchPathSelector(ctx, opts.Selector, p, subjectKindForMode(te.Mode))
			if mErr != nil {
				return nil, mErr
			}
			if !m.Select {
				continue
			}
		}
		if err := CheckWorktreePath(p, te.Mode, validator); err != nil {
			return nil, err
		}
	}

	activeMaterializedPaths := make([]string, 0, len(targetPathsSorted))
	var sparseFlags map[string]bool
	if sparse != nil {
		sparseFlags = make(map[string]bool)
	}
	var readOnlyFlags map[string]bool
	if roRule != nil {
		readOnlyFlags = make(map[string]bool)
	}
	for _, p := range targetPathsSorted {
		te := targetByPath[p]
		if opts.Mode == CheckoutPathLimited {
			m, mErr := matchPathSelector(ctx, opts.Selector, p, subjectKindForMode(te.Mode))
			if mErr != nil {
				return nil, mErr
			}
			if !m.Select {
				continue
			}
		}
		inSparse := true
		if sparse != nil {
			var sErr error
			inSparse, sErr = sparse.InSparseSet(ctx, p)
			if sErr != nil {
				return nil, sErr
			}
			if !inSparse {
				sparseFlags[p] = true
			}
		}
		if inSparse {
			activeMaterializedPaths = append(activeMaterializedPaths, p)
			if roRule != nil && te.Mode != object.ModeSymlink && te.Mode != object.ModeGitlink {
				ro, rErr := roRule.IsReadOnly(ctx, p)
				if rErr != nil {
					return nil, rErr
				}
				if ro {
					readOnlyFlags[p] = true
				}
			}
		}
	}
	if !opts.SkipWorktreeUpdate {
		if err := checkRepresentablePaths(activeMaterializedPaths, props); err != nil {
			return nil, err
		}
	}

	var headByPath map[string]StagedEntryView
	if headTree != nil {
		var hFlat []StagedEntryView
		if err := collectFlatTreeEntries(ctx, w.objs, headTree, "", nil, &hFlat); err != nil {
			return nil, err
		}
		headByPath = make(map[string]StagedEntryView, len(hFlat))
		for _, he := range hFlat {
			headByPath[he.Path] = he
		}
	}

	// Build unified sorted candidate path list across H, I, and T.
	unionCap := max(len(idxEntries), max(len(headByPath), len(targetByPath)))
	pathSet := make(map[string]struct{}, unionCap)
	trackedSet := make(map[string]struct{}, len(idxEntries))
	var conflictedPaths map[string][]index.Entry
	indexStage0 := make(map[string]index.Entry, len(idxEntries))
	for _, e := range idxEntries {
		if e.Mode == object.ModeDir {
			continue
		}
		pathSet[e.Path] = struct{}{}
		trackedSet[e.Path] = struct{}{}
		if e.Stage.IsConflict() {
			if conflictedPaths == nil {
				conflictedPaths = make(map[string][]index.Entry)
			}
			conflictedPaths[e.Path] = append(conflictedPaths[e.Path], e)
		} else {
			indexStage0[e.Path] = e
		}
	}
	for p := range headByPath {
		pathSet[p] = struct{}{}
	}
	for p := range targetByPath {
		pathSet[p] = struct{}{}
	}

	allPaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		allPaths = append(allPaths, p)
	}
	slices.Sort(allPaths)

	plan := &CheckoutPlan{
		Mode:              opts.Mode,
		Guarantee:         guarantee,
		boundBaselineUsed: needsBaseline,
		boundHeadPresent:  boundHeadPresent,
		boundHeadVal:      boundHeadVal,
		boundHeadUnborn:   boundHeadUnborn,
		boundHeadCommitID: boundHeadCommitID,
		boundIdxSnap:      idxSnap,
		boundFiles:        make(map[string]boundFileObservation),
		hasTargetTree:     targetTreeObj != nil,
		contextToken:      opts.ContextToken,
		skipIndexUpdate:   opts.SkipIndexUpdate,
		skipWSUpdate:      opts.SkipWorktreeUpdate,
		keepCacheTree:     opts.Mode == CheckoutReset && sparse == nil && opts.Selector == nil,
		targetTree:        targetTreeObj,
		filter:            fl,
		subHandler:        opts.SubmoduleHandler,
	}
	if targetTreeObj != nil {
		plan.targetTreeID = targetTreeObj.ID()
	}

	// Check operation-state blocks for whole-worktree checkouts.
	if opts.Mode != CheckoutPathLimited && !opts.AllowInProgress && opts.Mode != CheckoutReset {
		opSum, opErr := w.OperationState(ctx)
		if opErr != nil {
			return nil, opErr
		}
		if opSum.BlocksCheckout {
			var opKind OperationKind
			if len(opSum.Kinds) > 0 {
				opKind = opSum.Kinds[0]
			}
			plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
				Cause:  ConflictOperationInProgress,
				Detail: fmt.Sprintf("operation %q is in progress", opKind),
			})
		}
	}

	plannedRemovals := make(map[string]struct{})
	observeCached := func(p string, expMode object.Mode) (boundFileObservation, error) {
		if obs, ok := plan.boundFiles[p]; ok {
			return obs, nil
		}
		obs, oErr := w.observeFileForBinding(ctx, p, props, fl, expMode)
		if oErr != nil {
			return boundFileObservation{}, oErr
		}
		plan.boundFiles[p] = obs
		return obs, nil
	}

	allowAll := opts.AllowOverwriteAll || opts.Mode == CheckoutReset
	allowLocal := opts.AllowOverwriteLocal || allowAll
	allowIgn := opts.AllowOverwriteIgnored || allowAll

	for _, p := range allPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hEnt, hasH := headByPath[p]
		tEnt, hasT := targetByPath[p]
		iEnt, hasI0 := indexStage0[p]
		confEnts, isConf := conflictedPaths[p]

		if err := CheckWorktreePath(p, tEnt.Mode, validator); err != nil {
			return nil, err
		}

		switch opts.Mode {
		case CheckoutPathLimited:
			kind := diff.SubjectRegular
			if hasT {
				kind = subjectKindForMode(tEnt.Mode)
			} else if hasI0 {
				kind = subjectKindForMode(iEnt.Mode)
			}
			m, mErr := matchPathSelector(ctx, opts.Selector, p, kind)
			if mErr != nil {
				return nil, mErr
			}
			if !m.Select {
				continue
			}
			if hasT {
				obs, oErr := observeCached(p, tEnt.Mode)
				if oErr != nil {
					return nil, oErr
				}
				act := ActionWrite
				if opts.SkipWorktreeUpdate {
					act = ActionIndexOnly
				}
				plan.Actions = append(plan.Actions, PlannedPathAction{
					Path:          p,
					Action:        act,
					TargetMode:    tEnt.Mode,
					TargetID:      tEnt.ID,
					TargetPresent: true,
					SparseSkipped: sparseFlags[p],
					ReadOnly:      readOnlyFlags[p],
					DiscardsLocal: obs.present && !opts.SkipWorktreeUpdate,
				})
			} else if opts.NoOverlay && (hasI0 || isConf) {
				obs, oErr := observeCached(p, iEnt.Mode)
				if oErr != nil {
					return nil, oErr
				}
				act := ActionRemove
				if opts.SkipWorktreeUpdate {
					act = ActionIndexOnly
				}
				plannedRemovals[p] = struct{}{}
				plan.Actions = append(plan.Actions, PlannedPathAction{
					Path:          p,
					Action:        act,
					TargetPresent: false,
					DiscardsLocal: obs.present && !opts.SkipWorktreeUpdate,
				})
			}

		case CheckoutReset:
			if !hasT {
				if hasI0 || isConf {
					obs, oErr := observeCached(p, iEnt.Mode)
					if oErr != nil {
						return nil, oErr
					}
					plannedRemovals[p] = struct{}{}
					plan.Actions = append(plan.Actions, PlannedPathAction{
						Path:           p,
						Action:         ActionRemove,
						TargetPresent:  false,
						DiscardsLocal:  obs.present,
						DiscardsStaged: hasI0 || isConf,
					})
				}
				continue
			}
			obs, oErr := observeCached(p, tEnt.Mode)
			if oErr != nil {
				return nil, oErr
			}
			skipSp := sparseFlags[p]
			if hasI0 && !isConf && !iEnt.Flags.IntentToAdd && iEnt.Mode == tEnt.Mode && iEnt.ID == tEnt.ID && iEnt.Flags.SkipWorktree == skipSp {
				if skipSp {
					plan.Actions = append(plan.Actions, PlannedPathAction{
						Path:          p,
						Action:        ActionKeep,
						TargetMode:    tEnt.Mode,
						TargetID:      tEnt.ID,
						TargetPresent: true,
						SparseSkipped: true,
					})
					continue
				}
				matches, mErr := w.workspaceFileMatchesIndexEntry(ctx, iEnt, obs, props, opts.UseStatCache, effStatOpts, true)
				if mErr != nil {
					return nil, mErr
				}
				if matches && obs.present {
					plan.Actions = append(plan.Actions, PlannedPathAction{
						Path:          p,
						Action:        ActionKeep,
						TargetMode:    tEnt.Mode,
						TargetID:      tEnt.ID,
						TargetPresent: true,
					})
					continue
				}
			}
			if skipSp && obs.present {
				plannedRemovals[p] = struct{}{}
			}
			plan.Actions = append(plan.Actions, PlannedPathAction{
				Path:              p,
				Action:            ActionWrite,
				TargetMode:        tEnt.Mode,
				TargetID:          tEnt.ID,
				TargetPresent:     true,
				SparseSkipped:     skipSp,
				ReadOnly:          readOnlyFlags[p],
				DiscardsLocal:     hasI0 && obs.present,
				DiscardsStaged:    (hasI0 && (iEnt.Mode != tEnt.Mode || iEnt.ID != tEnt.ID)) || isConf,
				DiscardsUntracked: !hasI0 && !isConf && obs.present,
			})

		case CheckoutMergeUpdate:
			// Single-tree merge update: when I exists and T is absent, unconflicted I must
			// match the workspace file, whereas conflicted I is removed from both index and
			// workspace.
			if !hasT {
				if !hasI0 && !isConf {
					continue
				}
				obsMode := object.ModeRegular
				if hasI0 {
					obsMode = iEnt.Mode
				}
				obs, oErr := observeCached(p, obsMode)
				if oErr != nil {
					return nil, oErr
				}
				matches := true
				if !isConf {
					var mErr error
					matches, mErr = w.workspaceFileMatchesIndexEntry(ctx, iEnt, obs, props, opts.UseStatCache, effStatOpts, true)
					if mErr != nil {
						return nil, mErr
					}
					if !matches && !allowLocal {
						plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
							Path:   p,
							Cause:  ConflictLocalChange,
							Detail: "local modifications would be lost by merge update removal",
						})
						continue
					}
				}
				if obs.present && obs.kind == KindDirectory && (!hasI0 || iEnt.Mode != object.ModeGitlink) {
					uPath, hasU, uErr := w.hasUnrecordedEntriesInSubtree(ctx, p, trackedSet)
					if uErr != nil {
						return nil, uErr
					}
					if hasU && !allowAll {
						plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
							Path:   uPath,
							Cause:  ConflictUntrackedRemoved,
							Detail: "untracked directory contents would be lost",
						})
						continue
					}
				}
				plannedRemovals[p] = struct{}{}
				plan.Actions = append(plan.Actions, PlannedPathAction{
					Path:           p,
					Action:         ActionRemove,
					TargetPresent:  false,
					DiscardsLocal:  (!matches || isConf) && obs.present,
					DiscardsStaged: isConf,
				})
				continue
			}

			// T is present:
			skipSp := sparseFlags[p]
			if hasI0 && !isConf && !iEnt.Flags.IntentToAdd && iEnt.Mode == tEnt.Mode && iEnt.ID == tEnt.ID && iEnt.Flags.SkipWorktree == skipSp {
				plan.Actions = append(plan.Actions, PlannedPathAction{
					Path:          p,
					Action:        ActionKeep,
					TargetMode:    tEnt.Mode,
					TargetID:      tEnt.ID,
					TargetPresent: true,
					SparseSkipped: skipSp,
				})
				continue
			}
			obs, oErr := observeCached(p, tEnt.Mode)
			if oErr != nil {
				return nil, oErr
			}
			if !hasI0 && !isConf {
				conf, discU, cErr := w.checkWriteObstruction(ctx, p, obs, trackedSet, plannedRemovals, ig, allowIgn, allowAll)
				if cErr != nil {
					return nil, cErr
				}
				if conf != nil {
					plan.Conflicts = append(plan.Conflicts, *conf)
					continue
				}
				plan.Actions = append(plan.Actions, PlannedPathAction{
					Path:              p,
					Action:            ActionWrite,
					TargetMode:        tEnt.Mode,
					TargetID:          tEnt.ID,
					TargetPresent:     true,
					SparseSkipped:     skipSp,
					ReadOnly:          readOnlyFlags[p],
					DiscardsUntracked: discU,
				})
				continue
			}
			if isConf {
				if obs.present && obs.kind == KindDirectory && tEnt.Mode != object.ModeGitlink {
					uPath, hasU, uErr := w.hasUnrecordedEntriesInSubtree(ctx, p, trackedSet)
					if uErr != nil {
						return nil, uErr
					}
					if hasU && !allowAll {
						plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
							Path:   uPath,
							Cause:  ConflictUntrackedOverwrite,
							Detail: "untracked files inside directory at conflicted path",
						})
						continue
					}
				}
				plan.Actions = append(plan.Actions, PlannedPathAction{
					Path:           p,
					Action:         ActionWrite,
					TargetMode:     tEnt.Mode,
					TargetID:       tEnt.ID,
					TargetPresent:  true,
					SparseSkipped:  skipSp,
					ReadOnly:       readOnlyFlags[p],
					DiscardsStaged: true,
				})
				continue
			}

			// Unconflicted I != T: verify actual file state EVEN when AssumeValid is set!
			matches, mErr := w.workspaceFileMatchesIndexEntry(ctx, iEnt, obs, props, opts.UseStatCache, effStatOpts, true)
			if mErr != nil {
				return nil, mErr
			}
			if !matches && !allowLocal {
				plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
					Path:   p,
					Cause:  ConflictLocalChange,
					Detail: "local file modifications disagree with index",
				})
				continue
			}
			plan.Actions = append(plan.Actions, PlannedPathAction{
				Path:          p,
				Action:        ActionWrite,
				TargetMode:    tEnt.Mode,
				TargetID:      tEnt.ID,
				TargetPresent: true,
				SparseSkipped: skipSp,
				ReadOnly:      readOnlyFlags[p],
				DiscardsLocal: !matches && obs.present,
			})

		case CheckoutTwoTree:
			// Default two-tree update.
			if isConf {
				if !opts.AllowUnmerged {
					plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
						Path:   p,
						Cause:  ConflictUnmergedIndex,
						Detail: fmt.Sprintf("path %q has %d unmerged stages", p, len(confEnts)),
					})
					continue
				}
				if hasH == hasT && (!hasH || (hEnt.Mode == tEnt.Mode && hEnt.ID == tEnt.ID)) {
					if hasT {
						plan.Actions = append(plan.Actions, PlannedPathAction{
							Path:          p,
							Action:        ActionWrite,
							TargetMode:    tEnt.Mode,
							TargetID:      tEnt.ID,
							TargetPresent: true,
							SparseSkipped: sparseFlags[p],
							ReadOnly:      readOnlyFlags[p],
						})
					} else {
						plannedRemovals[p] = struct{}{}
						plan.Actions = append(plan.Actions, PlannedPathAction{
							Path:   p,
							Action: ActionRemove,
						})
					}
				} else {
					plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
						Path:   p,
						Cause:  ConflictUnmergedIndex,
						Detail: "conflicted path differs between baseline and target trees",
					})
				}
				continue
			}

			sameHT := hasH == hasT && (!hasH || (hEnt.Mode == tEnt.Mode && hEnt.ID == tEnt.ID))

			if hasI0 && !iEnt.Flags.IntentToAdd {
				sameIT := hasT && iEnt.Mode == tEnt.Mode && iEnt.ID == tEnt.ID
				sameIH := hasH && iEnt.Mode == hEnt.Mode && iEnt.ID == hEnt.ID

				// Sparse widening/narrowing on kept entries:
				wantSkip := false
				if hasT {
					wantSkip = sparseFlags[p]
				}
				sparseTransition := sparse != nil && hasT && iEnt.Flags.SkipWorktree != wantSkip

				if (!hasH && !hasT) || (!hasH && hasT && sameIT) || (hasH && hasT && sameHT) || (hasH && hasT && !sameHT && sameIT) {
					if opts.KeepMode && hasH && hasT && !sameHT && sameIT {
						// `reset --keep`: when H != T and I == T, staged differs from H!
						plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
							Path:   p,
							Cause:  ConflictStagedChange,
							Detail: "staged changes on path modified between baseline and target",
						})
						continue
					}
					if !sparseTransition {
						plan.Actions = append(plan.Actions, PlannedPathAction{
							Path:          p,
							Action:        ActionKeep,
							TargetMode:    iEnt.Mode,
							TargetID:      iEnt.ID,
							TargetPresent: true,
							SparseSkipped: iEnt.Flags.SkipWorktree,
						})
						continue
					}
					// Sparse set changed for this path!
					obs, oErr := observeCached(p, iEnt.Mode)
					if oErr != nil {
						return nil, oErr
					}
					if wantSkip {
						// Leaving sparse set -> remove workspace file if clean, keep in index with SkipWorktree!
						matches, mErr := w.workspaceFileMatchesIndexEntry(ctx, iEnt, obs, props, opts.UseStatCache, effStatOpts, false)
						if mErr != nil {
							return nil, mErr
						}
						if !matches && !allowLocal {
							plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
								Path:   p,
								Cause:  ConflictLocalChange,
								Detail: "local modifications on path leaving sparse set",
							})
							continue
						}
						plannedRemovals[p] = struct{}{}
						plan.Actions = append(plan.Actions, PlannedPathAction{
							Path:          p,
							Action:        ActionWrite,
							TargetMode:    iEnt.Mode,
							TargetID:      iEnt.ID,
							TargetPresent: true,
							SparseSkipped: true,
							DiscardsLocal: !matches && obs.present,
						})
					} else {
						// Entering sparse set -> check no untracked file obstructs, then materialize!
						if obs.present && !allowAll {
							plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
								Path:   p,
								Cause:  ConflictUntrackedOverwrite,
								Detail: "workspace file already exists at path entering sparse set",
							})
							continue
						}
						plan.Actions = append(plan.Actions, PlannedPathAction{
							Path:          p,
							Action:        ActionWrite,
							TargetMode:    iEnt.Mode,
							TargetID:      iEnt.ID,
							TargetPresent: true,
							SparseSkipped: false,
							ReadOnly:      readOnlyFlags[p],
						})
					}
					continue
				}

				if hasH && !hasT && sameIH {
					obs, oErr := observeCached(p, iEnt.Mode)
					if oErr != nil {
						return nil, oErr
					}
					matches, mErr := w.workspaceFileMatchesIndexEntry(ctx, iEnt, obs, props, opts.UseStatCache, effStatOpts, opts.KeepMode)
					if mErr != nil {
						return nil, mErr
					}
					if !matches && !allowLocal {
						plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
							Path:   p,
							Cause:  ConflictLocalChange,
							Detail: "local modifications to file removed in target would be overwritten",
						})
						continue
					}
					if obs.present && obs.kind == KindDirectory && iEnt.Mode != object.ModeGitlink {
						uPath, hasU, uErr := w.hasUnrecordedEntriesInSubtree(ctx, p, trackedSet)
						if uErr != nil {
							return nil, uErr
						}
						if hasU && !allowAll {
							plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
								Path:   uPath,
								Cause:  ConflictUntrackedRemoved,
								Detail: "untracked directory contents would be removed",
							})
							continue
						}
					}
					plannedRemovals[p] = struct{}{}
					plan.Actions = append(plan.Actions, PlannedPathAction{
						Path:          p,
						Action:        ActionRemove,
						TargetPresent: false,
						DiscardsLocal: !matches && obs.present,
					})
					continue
				}

				if hasH && hasT && sameIH && !sameIT {
					obs, oErr := observeCached(p, iEnt.Mode)
					if oErr != nil {
						return nil, oErr
					}
					matches, mErr := w.workspaceFileMatchesIndexEntry(ctx, iEnt, obs, props, opts.UseStatCache, effStatOpts, opts.KeepMode)
					if mErr != nil {
						return nil, mErr
					}
					if !matches && !allowLocal {
						plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
							Path:   p,
							Cause:  ConflictLocalChange,
							Detail: "local modifications to file would be overwritten by checkout",
						})
						continue
					}
					conf, discU, cErr := w.checkWriteObstruction(ctx, p, obs, trackedSet, plannedRemovals, ig, allowIgn, allowAll)
					if cErr != nil {
						return nil, cErr
					}
					if conf != nil {
						plan.Conflicts = append(plan.Conflicts, *conf)
						continue
					}
					if sparseFlags[p] && obs.present {
						plannedRemovals[p] = struct{}{}
					}
					plan.Actions = append(plan.Actions, PlannedPathAction{
						Path:              p,
						Action:            ActionWrite,
						TargetMode:        tEnt.Mode,
						TargetID:          tEnt.ID,
						TargetPresent:     true,
						SparseSkipped:     sparseFlags[p],
						ReadOnly:          readOnlyFlags[p],
						DiscardsLocal:     !matches && obs.present,
						DiscardsUntracked: discU,
					})
					continue
				}

				// Any other unconflicted I (e.g. staged change where H != T and I != H and I != T):
				if !allowAll {
					plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
						Path:   p,
						Cause:  ConflictStagedChange,
						Detail: "staged index entry differs from both baseline and target trees",
					})
					continue
				}
				if hasT {
					plan.Actions = append(plan.Actions, PlannedPathAction{
						Path:           p,
						Action:         ActionWrite,
						TargetMode:     tEnt.Mode,
						TargetID:       tEnt.ID,
						TargetPresent:  true,
						SparseSkipped:  sparseFlags[p],
						ReadOnly:       readOnlyFlags[p],
						DiscardsStaged: true,
					})
				} else {
					plannedRemovals[p] = struct{}{}
					plan.Actions = append(plan.Actions, PlannedPathAction{
						Path:           p,
						Action:         ActionRemove,
						DiscardsStaged: true,
					})
				}
				continue
			}

			// I is absent (or IntentToAdd, which carries no committed staged content):
			if hasI0 && iEnt.Flags.IntentToAdd {
				// Intent-to-add entry counts as local/staged addition if T differs!
				if hasT && !allowAll {
					plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
						Path:   p,
						Cause:  ConflictLocalChange,
						Detail: "intent-to-add entry would be overwritten by checkout",
					})
					continue
				}
				if !hasT && sameHT {
					plan.Actions = append(plan.Actions, PlannedPathAction{
						Path:   p,
						Action: ActionKeep,
					})
					continue
				}
			}

			if hasH && hasT && !initialCheckout {
				if sameHT {
					// Staged deletion where H == T: keep absent!
					continue
				}
				if !allowAll {
					plan.Conflicts = append(plan.Conflicts, CheckoutConflict{
						Path:   p,
						Cause:  ConflictStagedChange,
						Detail: "staged deletion conflicts with target modification",
					})
					continue
				}
			}
			if hasT {
				obs, oErr := observeCached(p, tEnt.Mode)
				if oErr != nil {
					return nil, oErr
				}
				conf, discU, cErr := w.checkWriteObstruction(ctx, p, obs, trackedSet, plannedRemovals, ig, allowIgn, allowAll)
				if cErr != nil {
					return nil, cErr
				}
				if conf != nil {
					plan.Conflicts = append(plan.Conflicts, *conf)
					continue
				}
				plan.Actions = append(plan.Actions, PlannedPathAction{
					Path:              p,
					Action:            ActionWrite,
					TargetMode:        tEnt.Mode,
					TargetID:          tEnt.ID,
					TargetPresent:     true,
					SparseSkipped:     sparseFlags[p],
					ReadOnly:          readOnlyFlags[p],
					DiscardsUntracked: discU,
				})
			}
		}
	}

	// Submodule planning callbacks.
	for _, act := range plan.Actions {
		if act.Action == ActionKeep {
			continue
		}
		var oldSubID, newSubID object.ID
		oldEnt, hadOld := indexStage0[act.Path]
		isOldSub := hadOld && oldEnt.Mode == object.ModeGitlink
		isNewSub := act.TargetPresent && act.TargetMode == object.ModeGitlink
		if !isOldSub && !isNewSub {
			continue
		}
		if isOldSub {
			oldSubID = oldEnt.ID
		}
		if isNewSub {
			newSubID = act.TargetID
		}
		if oldSubID == newSubID {
			continue
		}
		tr := SubmoduleTransition{
			Path: act.Path,
			Old:  oldSubID,
			New:  newSubID,
			Mode: opts.Mode,
		}
		plan.Submodules = append(plan.Submodules, tr)
		if opts.SubmoduleHandler != nil {
			if sErr := opts.SubmoduleHandler.PlanSubmodule(ctx, tr); sErr != nil {
				var cce *CheckoutConflictError
				if errors.As(sErr, &cce) && cce != nil {
					plan.Conflicts = append(plan.Conflicts, cce.Conflicts...)
					continue
				}
				return nil, sErr
			}
		}
	}

	return plan, nil
}

// Checkout computes and applies a checkout from w's current HEAD tree to
// opts.TargetTree (or the empty tree when opts.TargetEmpty is true) without
// moving HEAD.
func (w *Worktree) Checkout(ctx context.Context, opts CheckoutOptions) (CheckoutResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Checkout is misuse")
	}
	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return CheckoutResult{}, err
	}
	defer unlockOp()
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return CheckoutResult{}, err
	}
	return w.checkoutLocked(ctx, opts)
}

func (w *Worktree) checkoutLocked(ctx context.Context, opts CheckoutOptions) (CheckoutResult, error) {
	plan, err := w.PlanCheckout(ctx, opts)
	if err != nil {
		return CheckoutResult{}, err
	}
	return w.applyCheckoutPlanLocked(ctx, plan, ApplyPlanOptions{
		LockWaitBound: opts.LockWaitBound,
		ContextToken:  opts.ContextToken,
	})
}

// ApplyCheckoutPlan validates that w's HEAD, index, context token, and touched
// workspace files still match plan's bound observations, batch-prefetches any
// missing promised blobs, executes removals before writes, and replaces the
// index once at completion.
func (w *Worktree) ApplyCheckoutPlan(ctx context.Context, plan *CheckoutPlan, opts ApplyPlanOptions) (CheckoutResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.ApplyCheckoutPlan is misuse")
	}
	if plan == nil {
		return CheckoutResult{}, &InvalidOptionsError{Option: "Plan", Reason: "nil CheckoutPlan"}
	}
	if len(plan.Conflicts) > 0 {
		return CheckoutResult{}, &CheckoutConflictError{
			Conflicts: slices.Clone(plan.Conflicts),
		}
	}
	if err := ctx.Err(); err != nil {
		return CheckoutResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.LockWaitBound)
	if err != nil {
		return CheckoutResult{}, err
	}
	defer unlockOp()

	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return CheckoutResult{}, err
	}
	return w.applyCheckoutPlanLocked(ctx, plan, opts)
}

func (w *Worktree) preflightApplyCheckoutPlanLocked(
	ctx context.Context,
	plan *CheckoutPlan,
	curSnap index.Snapshot,
	opts ApplyPlanOptions,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var staleParts, stalePaths []string
	if opts.ContextToken != plan.contextToken {
		staleParts = append(staleParts, "context")
	}
	if w.indexStore != nil && !index.SnapshotEqualValue(curSnap, plan.boundIdxSnap) {
		staleParts = append(staleParts, "index")
	}
	if plan.boundBaselineUsed {
		rawRefs := reference.RawView(w.refs)
		if rawRefs == nil {
			rawRefs = w.refs
		}
		curHeadVal, hErr := rawRefs.Lookup(ctx, w.effectiveHeadRef())
		curHeadPresent := hErr == nil
		if hErr != nil && !errors.Is(hErr, reference.ErrNotExist) {
			return hErr
		}
		expectedPresent := plan.boundHeadPresent
		expectedVal := plan.boundHeadVal
		switchedHead, headSwitched := opts.SwitchedHead.Get()
		if headSwitched {
			expectedPresent = !switchedHead.IsZero()
			expectedVal = switchedHead
		}
		if curHeadPresent != expectedPresent || (curHeadPresent && curHeadVal != expectedVal) {
			staleParts = append(staleParts, "HEAD")
		} else if !headSwitched {
			_, _, curUnborn, curCommitID, _, rErr := w.resolveHeadState(ctx)
			if rErr != nil {
				return rErr
			}
			if curUnborn != plan.boundHeadUnborn || curCommitID != plan.boundHeadCommitID {
				staleParts = append(staleParts, "HEAD")
			}
		}
	}
	if plan.hasTargetTree && plan.targetTree != nil && plan.targetTree.ID() != plan.targetTreeID {
		staleParts = append(staleParts, "target")
	}

	var props WorkspaceProperties
	if w.ws != nil {
		props = w.ws.Properties()
	}
	if w.ws != nil && !plan.skipWSUpdate {
		boundKeys := make([]string, 0, len(plan.boundFiles))
		for p := range plan.boundFiles {
			boundKeys = append(boundKeys, p)
		}
		slices.Sort(boundKeys)
		for _, p := range boundKeys {
			expObs := plan.boundFiles[p]
			curObs, oErr := w.observeFileForBinding(ctx, p, props, plan.filter, 0)
			if oErr != nil {
				return oErr
			}
			if !fileObservationsMatch(curObs, expObs, props) {
				stalePaths = append(stalePaths, p)
			}
		}
	}
	if len(staleParts) > 0 || len(stalePaths) > 0 {
		return &StalePlanError{
			Parts:     staleParts,
			Paths:     stalePaths,
			HeadMoved: opts.SwitchedHead.IsSet(),
			Reason:    "bound state changed since checkout plan was computed",
		}
	}

	// Batch promisor prefetch of regular-file and symlink blobs planned for
	// workspace materialization BEFORE any file removal or write.
	if w.ws != nil && !plan.skipWSUpdate && w.objs != nil {
		var prefetchIDs []object.ID
		for _, act := range plan.Actions {
			if act.Action != ActionWrite || act.SparseSkipped || !act.TargetPresent || act.TargetMode == object.ModeGitlink {
				continue
			}
			prefetchIDs = append(prefetchIDs, act.TargetID)
		}
		if len(prefetchIDs) > 0 {
			if err := promisor.Prefetch(ctx, w.objs, prefetchIDs...); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *Worktree) applyCheckoutPlanLocked(ctx context.Context, plan *CheckoutPlan, opts ApplyPlanOptions) (CheckoutResult, error) {
	if plan == nil {
		return CheckoutResult{}, &InvalidOptionsError{Option: "Plan", Reason: "nil CheckoutPlan"}
	}
	if len(plan.Conflicts) > 0 {
		return CheckoutResult{}, &CheckoutConflictError{
			Conflicts: slices.Clone(plan.Conflicts),
		}
	}
	if !opts.preflightDone {
		if err := ctx.Err(); err != nil {
			return CheckoutResult{}, err
		}
	}

	var err error

	var lease index.Lease
	var curSnap index.Snapshot
	if w.indexStore != nil && !plan.skipIndexUpdate {
		if opts.preheldLease != nil {
			lease = opts.preheldLease
		} else {
			lease, err = w.indexStore.LockIndex(ctx, opts.LockWaitBound)
			if err != nil {
				return CheckoutResult{}, err
			}
			defer func() {
				if lease != nil {
					_ = lease.Rollback()
				}
			}()
		}
		curSnap = lease.Snapshot()
	} else if w.indexStore != nil {
		curSnap, err = w.indexStore.ReadIndex(ctx)
		if err != nil {
			return CheckoutResult{}, err
		}
	}

	var props WorkspaceProperties
	if w.ws != nil {
		props = w.ws.Properties()
	}
	if !opts.preflightDone {
		if err := w.preflightApplyCheckoutPlanLocked(ctx, plan, curSnap, opts); err != nil {
			return CheckoutResult{}, err
		}
	}

	// Prepare next index candidate.
	nextIdx := index.New(w.format)
	if curSnap.Index != nil {
		nextIdx = curSnap.Index.Clone()
	}
	if plan.keepCacheTree && plan.targetTree != nil {
		if err := nextIdx.LoadTree(ctx, plan.targetTree); err != nil {
			return CheckoutResult{}, err
		}
	}

	// 3. Execute workspace installation (atomically on *TreeWorkspace, or
	//    per-file removals-then-writes on non-atomic Workspace).
	res := CheckoutResult{Guarantee: plan.Guarantee}
	targetWS := w.ws
	var stagedTreeWS *TreeWorkspace
	if tw, isTreeWS := w.ws.(*TreeWorkspace); isTreeWS && !plan.skipWSUpdate {
		stagedTreeWS = tw.Clone()
		targetWS = stagedTreeWS
	}

	freshStats := make(map[string]index.Stat)
	if targetWS != nil && !plan.skipWSUpdate {
		// Removals first (including workspace files of newly sparse-skipped entries),
		// in reverse path order so child files are removed before ancestor paths.
		var removals []PlannedPathAction
		for _, act := range plan.Actions {
			if act.Action == ActionRemove || (act.Action == ActionWrite && act.SparseSkipped) {
				removals = append(removals, act)
			}
		}
		for i := len(removals) - 1; i >= 0; i-- {
			act := removals[i]
			if err := ctx.Err(); err != nil {
				return res, err
			}
			// Re-verify bound file state right before removal on non-atomic workspaces.
			if stagedTreeWS == nil {
				if expObs, hasExp := plan.boundFiles[act.Path]; hasExp {
					curObs, oErr := w.observeFileForBinding(ctx, act.Path, props, plan.filter, 0)
					if oErr != nil {
						return res, oErr
					}
					if !fileObservationsMatch(curObs, expObs, props) {
						return res, &StalePlanError{
							Paths:          []string{act.Path},
							CompletedPaths: slices.Clone(res.CompletedPaths),
							HeadMoved:      opts.SwitchedHead.IsSet(),
							Reason:         "workspace file changed before removal",
						}
					}
				}
			}
			removed, rErr := removeWorkspaceEntryAndEmptyParents(ctx, targetWS, act.Path, plan.Mode == CheckoutReset)
			if rErr != nil {
				return res, rErr
			}
			if removed {
				res.RemovedPaths = append(res.RemovedPaths, act.Path)
				res.CompletedPaths = append(res.CompletedPaths, act.Path)
			}
		}

		// Writes second.
		verifiedDirs := make(map[string]struct{})
		for _, act := range plan.Actions {
			if act.Action != ActionWrite || act.SparseSkipped || !act.TargetPresent {
				continue
			}
			if err := ctx.Err(); err != nil {
				return res, err
			}
			if stagedTreeWS == nil {
				if expObs, hasExp := plan.boundFiles[act.Path]; hasExp {
					curObs, oErr := w.observeFileForBinding(ctx, act.Path, props, plan.filter, 0)
					if oErr != nil {
						return res, oErr
					}
					if !fileObservationsMatch(curObs, expObs, props) {
						return res, &StalePlanError{
							Paths:          []string{act.Path},
							CompletedPaths: slices.Clone(res.CompletedPaths),
							HeadMoved:      opts.SwitchedHead.IsSet(),
							Reason:         "workspace file changed before replacement",
						}
					}
				}
			}
			st, wErr := materializeTargetEntry(ctx, w.objs, targetWS, props, plan.filter, act.Path, act.TargetMode, act.TargetID, act.ReadOnly, true, act.DiscardsUntracked || plan.Mode == CheckoutReset, verifiedDirs)
			if wErr != nil {
				return res, wErr
			}
			freshStats[act.Path] = st
			res.WrittenPaths = append(res.WrittenPaths, act.Path)
			res.CompletedPaths = append(res.CompletedPaths, act.Path)
		}

		// Submodule in-band application.
		if plan.subHandler != nil {
			for _, subTr := range plan.Submodules {
				if sErr := plan.subHandler.ApplySubmodule(ctx, subTr); sErr != nil {
					return res, sErr
				}
			}
		}
	}

	// 4. Update index entries once at the end.
	if !plan.skipIndexUpdate {
		for _, act := range plan.Actions {
			switch act.Action {
			case ActionKeep:
				continue
			case ActionRemove:
				if _, rErr := nextIdx.Remove(act.Path); rErr != nil {
					return res, rErr
				}
			case ActionWrite, ActionIndexOnly:
				if !act.TargetPresent {
					if _, rErr := nextIdx.Remove(act.Path); rErr != nil {
						return res, rErr
					}
					continue
				}
				ent := index.Entry{
					Path:  act.Path,
					Mode:  act.TargetMode,
					ID:    act.TargetID,
					Stage: index.StageMerged,
					Flags: index.Flags{SkipWorktree: act.SparseSkipped},
				}
				keepStat := false
				if st, ok := freshStats[act.Path]; ok && !act.SparseSkipped && act.Action == ActionWrite {
					ent.Stat = st
					keepStat = true
				}
				if _, sErr := nextIdx.SetWithOptions(ent, index.SetOptions{
					ReplaceDirectoryFile: true,
					KeepStat:             keepStat,
				}); sErr != nil {
					return res, sErr
				}
			}
		}
		if lease != nil {
			if _, cErr := lease.Commit(ctx, nextIdx); cErr != nil {
				return res, cErr
			}
			lease = nil
			res.IndexUpdated = true
		}
	}

	// Commit staged TreeWorkspace at the exact moment index replacement succeeds.
	if stagedTreeWS != nil {
		w.ws.(*TreeWorkspace).replaceStateFrom(stagedTreeWS)
	}

	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return res, err
	}
	return res, nil
}

func removeWorkspaceEntryAndEmptyParents(ctx context.Context, ws Workspace, path string, forceSubtree bool) (bool, error) {
	ent, err := ws.Lstat(ctx, path)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return false, nil
		}
		if errors.Is(err, ErrOutsideRoot) {
			return false, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: err}
		}
		return false, err
	}
	if ent.Kind == KindDirectory {
		if forceSubtree {
			if err := removeWorkspaceSubtree(ctx, ws, path); err != nil {
				return false, err
			}
		} else {
			if rErr := ws.Remove(ctx, path); rErr != nil && !errors.Is(rErr, ErrEntryExists) && !errors.Is(rErr, ErrNoEntry) {
				if errors.Is(rErr, ErrOutsideRoot) {
					return false, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: rErr}
				}
				return false, rErr
			}
		}
	} else {
		if rErr := ws.Remove(ctx, path); rErr != nil {
			if errors.Is(rErr, ErrNoEntry) {
				return false, nil
			}
			if errors.Is(rErr, ErrOutsideRoot) {
				return false, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: rErr}
			}
			return false, rErr
		}
	}
	pruneEmptyAncestorDirs(ctx, ws, path)
	return true, nil
}

func removeWorkspaceSubtree(ctx context.Context, ws Workspace, dir string) error {
	entries, err := ws.ReadDir(ctx, dir)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return nil
		}
		if errors.Is(err, ErrOutsideRoot) {
			return &UnsafePathError{Path: dir, Rule: "symlink-traversal", Cause: err}
		}
		return err
	}
	for _, ent := range entries {
		child := joinRelPath(dir, ent.Name)
		if ent.Kind == KindDirectory {
			if err := removeWorkspaceSubtree(ctx, ws, child); err != nil {
				return err
			}
			continue
		}
		if err := ws.Remove(ctx, child); err != nil && !errors.Is(err, ErrNoEntry) {
			if errors.Is(err, ErrOutsideRoot) {
				return &UnsafePathError{Path: child, Rule: "symlink-traversal", Cause: err}
			}
			return err
		}
	}
	if err := ws.Remove(ctx, dir); err != nil && !errors.Is(err, ErrNoEntry) {
		if errors.Is(err, ErrOutsideRoot) {
			return &UnsafePathError{Path: dir, Rule: "symlink-traversal", Cause: err}
		}
		return err
	}
	return nil
}

func pruneEmptyAncestorDirs(ctx context.Context, ws Workspace, path string) {
	for cur := path; ; {
		slash := strings.LastIndexByte(cur, '/')
		if slash <= 0 {
			return
		}
		cur = cur[:slash]
		if err := ws.Remove(ctx, cur); err != nil {
			return
		}
	}
}

func recordVerifiedAncestorDirs(verifiedDirs map[string]struct{}, path string) {
	if verifiedDirs == nil {
		return
	}
	delete(verifiedDirs, path)
	for off := 0; ; {
		idx := strings.IndexByte(path[off:], '/')
		if idx < 0 {
			return
		}
		verifiedDirs[path[:off+idx]] = struct{}{}
		off += idx + 1
	}
}

func materializeTargetEntry(
	ctx context.Context,
	objs object.Reader,
	ws Workspace,
	props WorkspaceProperties,
	fl Filter,
	path string,
	mode object.Mode,
	id object.ID,
	markReadOnly bool,
	allowOverwrite bool,
	clearObstructing bool,
	verifiedDirs map[string]struct{},
) (index.Stat, error) {
	if clearObstructing {
		// Clear any non-directory ancestor or existing directory standing in the way.
		for off := 0; ; {
			idx := strings.IndexByte(path[off:], '/')
			if idx < 0 {
				break
			}
			anc := path[:off+idx]
			off += idx + 1
			if _, ok := verifiedDirs[anc]; ok {
				continue
			}
			if ancEnt, lErr := ws.Lstat(ctx, anc); lErr == nil {
				if ancEnt.Kind == KindDirectory {
					if verifiedDirs != nil {
						verifiedDirs[anc] = struct{}{}
					}
					continue
				}
				if ancEnt.Kind == KindSymlink {
					return index.Stat{}, &UnsafePathError{Path: path, Rule: "symlink-traversal"}
				}
				if rErr := ws.Remove(ctx, anc); rErr != nil && !errors.Is(rErr, ErrNoEntry) {
					return index.Stat{}, rErr
				}
			}
		}
		if curEnt, lErr := ws.Lstat(ctx, path); lErr == nil && curEnt.Kind == KindDirectory && mode != object.ModeGitlink {
			if rErr := removeWorkspaceSubtree(ctx, ws, path); rErr != nil {
				return index.Stat{}, rErr
			}
			delete(verifiedDirs, path)
		}
	}

	if mode == object.ModeGitlink {
		if curEnt, lErr := ws.Lstat(ctx, path); lErr == nil {
			if curEnt.Kind == KindDirectory {
				return index.Stat{}, nil
			}
			if !allowOverwrite {
				return index.Stat{}, &CheckoutConflictError{
					Conflicts: []CheckoutConflict{{Path: path, Cause: ConflictUntrackedOverwrite}},
				}
			}
			if rErr := ws.Remove(ctx, path); rErr != nil && !errors.Is(rErr, ErrNoEntry) {
				return index.Stat{}, rErr
			}
		}
		if mErr := ws.MkdirAll(ctx, path); mErr != nil {
			if errors.Is(mErr, ErrOutsideRoot) {
				return index.Stat{}, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: mErr}
			}
			return index.Stat{}, mErr
		}
		recordVerifiedAncestorDirs(verifiedDirs, path)
		if verifiedDirs != nil {
			verifiedDirs[path] = struct{}{}
		}
		return index.Stat{}, nil
	}

	if objs == nil {
		return index.Stat{}, &object.CapabilityUnavailableError{Capability: "object.Reader", Subject: path}
	}
	obj, err := objs.Object(ctx, id)
	if err != nil {
		return index.Stat{}, err
	}
	if obj.Kind() != object.KindBlob {
		return index.Stat{}, &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindBlob, Actual: obj.Kind()}
	}

	if mode == object.ModeSymlink {
		rawTarget, rErr := object.ReadAll(ctx, obj)
		if rErr != nil {
			return index.Stat{}, rErr
		}
		if props.SupportsSymlinks {
			if slash := strings.LastIndexByte(path, '/'); slash > 0 {
				if _, ok := verifiedDirs[path[:slash]]; !ok {
					if mErr := ws.MkdirAll(ctx, path[:slash]); mErr != nil {
						if errors.Is(mErr, ErrOutsideRoot) {
							return index.Stat{}, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: mErr}
						}
						return index.Stat{}, mErr
					}
				}
			}
			if sErr := ws.PutSymlink(ctx, path, string(rawTarget), allowOverwrite); sErr != nil {
				if errors.Is(sErr, ErrOutsideRoot) {
					return index.Stat{}, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: sErr}
				}
				return index.Stat{}, sErr
			}
			recordVerifiedAncestorDirs(verifiedDirs, path)
			if ent, lErr := ws.Lstat(ctx, path); lErr == nil {
				return index.StatFromObserved(ent.Stat), nil
			}
			return index.Stat{}, nil
		}
		// Workspace without symlink support writes symlink target as a regular file
		// without running regular-file smudge filters.
		wErr := ws.WriteFile(ctx, path, bytes.NewReader(rawTarget), WriteOptions{
			CreateOnly:    !allowOverwrite,
			Executable:    false,
			ReadOnly:      markReadOnly,
			CreateParents: true,
		})
		if wErr != nil {
			if errors.Is(wErr, ErrOutsideRoot) {
				return index.Stat{}, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: wErr}
			}
			return index.Stat{}, wErr
		}
		recordVerifiedAncestorDirs(verifiedDirs, path)
		if ent, lErr := ws.Lstat(ctx, path); lErr == nil {
			return index.StatFromObserved(ent.Stat), nil
		}
		return index.Stat{}, nil
	}

	// Regular or executable file: run outbound FilterSmudge.
	rc, err := obj.Open(ctx)
	if err != nil {
		return index.Stat{}, object.AttachSourceErrorID(id, err)
	}
	var stream io.Reader = rc
	var filterCloser io.Closer
	eofReader := &eofCloseReader{
		r: stream,
		closeFn: func() error {
			var fErr error
			if filterCloser != nil {
				fErr = filterCloser.Close()
				filterCloser = nil
			}
			rErr := object.AttachSourceErrorID(id, rc.Close())
			return errors.Join(fErr, rErr)
		},
	}
	defer func() { _ = eofReader.closeOnce() }()

	if fl != nil {
		converted, cErr := fl.Convert(ctx, FilterRequest{
			Path:       path,
			Direction:  FilterSmudge,
			TreeBlobID: id,
		}, rc)
		if cErr != nil {
			return index.Stat{}, cErr
		}
		filterCloser = converted
		eofReader.r = converted
	}

	execBit := mode == object.ModeExecutable && props.SupportsExecutable
	wErr := ws.WriteFile(ctx, path, eofReader, WriteOptions{
		CreateOnly:    !allowOverwrite,
		Executable:    execBit,
		ReadOnly:      markReadOnly,
		CreateParents: true,
	})
	closeErr := eofReader.closeOnce()
	if wErr != nil {
		if errors.Is(wErr, ErrOutsideRoot) {
			return index.Stat{}, &UnsafePathError{Path: path, Rule: "symlink-traversal", Cause: wErr}
		}
		if eofReader.streamErr != nil && errors.Is(wErr, eofReader.streamErr) {
			return index.Stat{}, eofReader.streamErr
		}
		return index.Stat{}, errors.Join(wErr, closeErr)
	}
	if closeErr != nil {
		return index.Stat{}, closeErr
	}
	ent, lErr := ws.Lstat(ctx, path)
	if lErr == nil {
		if markReadOnly && !ent.ReadOnly {
			// Workspace could not represent read-only mark.
			_ = ws.Remove(ctx, path)
			return index.Stat{}, &NotRepresentableError{
				Paths:    []string{path},
				Property: "read-only",
				Reason:   "workspace does not support read-only file marks",
			}
		}
		recordVerifiedAncestorDirs(verifiedDirs, path)
		return index.StatFromObserved(ent.Stat), nil
	}
	recordVerifiedAncestorDirs(verifiedDirs, path)
	return index.Stat{}, nil
}

type eofCloseReader struct {
	r         io.Reader
	closeFn   func() error
	closed    bool
	closeErr  error
	streamErr error
}

func (r *eofCloseReader) closeOnce() error {
	if !r.closed {
		r.closed = true
		if r.closeFn != nil {
			r.closeErr = r.closeFn()
		}
	}
	return r.closeErr
}

func (r *eofCloseReader) Read(p []byte) (int, error) {
	if r.streamErr != nil {
		return 0, r.streamErr
	}
	n, err := r.r.Read(p)
	if err == nil {
		return n, nil
	}
	cErr := r.closeOnce()
	if err == io.EOF {
		if cErr != nil {
			r.streamErr = cErr
			return n, cErr
		}
		return n, io.EOF
	}
	r.streamErr = errors.Join(err, cErr)
	return n, r.streamErr
}

// SwitchOptions configures [Worktree.Switch].
type SwitchOptions struct {
	TargetBranch        reference.Name
	TargetCommit        object.ID
	Detach              bool
	CreateBranch        bool
	ForceCreateBranch   bool
	Orphan              bool
	DestinationSpelling string
	Autostash           bool
	Committer           opt.Val[object.Identity]
	HistoryMessage      string
	Checkout            CheckoutOptions
}

// DefaultSwitchOptions returns standard [SwitchOptions] initialized with
// [DefaultCheckoutOptions].
func DefaultSwitchOptions() SwitchOptions {
	return SwitchOptions{
		Checkout: DefaultCheckoutOptions(),
	}
}

// SwitchResult reports the outcome of [Worktree.Switch].
type SwitchResult struct {
	OldHead             reference.Value
	HadOldHead          bool
	NewHead             reference.Value
	Checkout            CheckoutResult
	AutostashID         object.ID
	AutostashConflicted bool
	HeadRemainsAtTarget bool
}

// Switch plans the checkout to the target branch or detached commit first,
// refuses before moving HEAD if planning or safety checks fail, updates HEAD
// (and any newly created branch) under [WithOwnUpdate], and applies the bound
// plan — rolling HEAD back if application fails before its first file change
// or on an atomic workspace other than [ErrOutcomeUnknown].
func (w *Worktree) Switch(ctx context.Context, opts SwitchOptions) (SwitchResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Switch is misuse")
	}
	if opts.CreateBranch && opts.ForceCreateBranch {
		return SwitchResult{}, &InvalidOptionsError{Option: "CreateBranch", Reason: "CreateBranch and ForceCreateBranch are mutually exclusive"}
	}
	if opts.Orphan && opts.Detach {
		return SwitchResult{}, &InvalidOptionsError{Option: "Orphan", Reason: "Orphan cannot be combined with Detach"}
	}
	if opts.Orphan && opts.CreateBranch {
		return SwitchResult{}, &InvalidOptionsError{Option: "Orphan", Reason: "Orphan cannot be combined with CreateBranch"}
	}
	if opts.Orphan && opts.TargetCommit.IsSet() {
		return SwitchResult{}, &InvalidOptionsError{Option: "TargetCommit", Reason: "TargetCommit cannot be set when Orphan is true"}
	}
	if opts.Detach && (!opts.TargetBranch.IsZero() || opts.CreateBranch || opts.ForceCreateBranch) {
		return SwitchResult{}, &InvalidOptionsError{Option: "Detach", Reason: "Detach cannot be combined with TargetBranch, CreateBranch, or ForceCreateBranch"}
	}
	if !opts.Detach && opts.TargetBranch.IsZero() {
		return SwitchResult{}, &InvalidOptionsError{Option: "TargetBranch", Reason: "TargetBranch is required unless Detach is true"}
	}
	if opts.Detach && !opts.TargetCommit.IsSet() {
		return SwitchResult{}, &InvalidOptionsError{Option: "TargetCommit", Reason: "TargetCommit is required when Detach is true"}
	}
	if !opts.Detach && !opts.CreateBranch && !opts.ForceCreateBranch && opts.TargetCommit.IsSet() {
		return SwitchResult{}, &InvalidOptionsError{Option: "TargetCommit", Reason: "TargetCommit requires Detach, CreateBranch, or ForceCreateBranch"}
	}
	if opts.TargetCommit.IsSet() {
		if opts.TargetCommit.IsNull() {
			return SwitchResult{}, &InvalidOptionsError{Option: "TargetCommit", Value: opts.TargetCommit.String(), Reason: "TargetCommit cannot be the zero object ID"}
		}
		if opts.TargetCommit.Format() != w.format {
			return SwitchResult{}, &object.FormatMismatchError{Expected: w.format, Actual: opts.TargetCommit.Format(), ID: opts.TargetCommit}
		}
	}
	if opts.Checkout.Mode != CheckoutTwoTree && opts.Checkout.Mode != CheckoutReset && opts.Checkout.Mode != CheckoutMergeUpdate {
		return SwitchResult{}, &InvalidOptionsError{
			Option: "Checkout.Mode",
			Value:  opts.Checkout.Mode.String(),
			Reason: "Switch requires CheckoutTwoTree, CheckoutReset, or CheckoutMergeUpdate",
		}
	}
	if err := ctx.Err(); err != nil {
		return SwitchResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.Checkout.LockWaitBound)
	if err != nil {
		return SwitchResult{}, err
	}
	defer unlockOp()

	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return SwitchResult{}, err
	}
	return w.switchLocked(ctx, opts)
}

func (w *Worktree) switchLocked(ctx context.Context, opts SwitchOptions) (SwitchResult, error) {
	if opts.Autostash {
		return w.switchWithAutostashLocked(ctx, opts)
	}

	rawRefs := reference.RawView(w.refs)
	if rawRefs == nil {
		rawRefs = w.refs
	}
	headRef := w.effectiveHeadRef()
	oldHeadVal, hErr := rawRefs.Lookup(ctx, headRef)
	hadOldHead := hErr == nil
	if hErr != nil && !errors.Is(hErr, reference.ErrNotExist) {
		return SwitchResult{}, hErr
	}

	var targetCommitID object.ID
	var targetTree object.Tree
	var newHeadVal reference.Value
	var extraUpdates []reference.Update

	if opts.Orphan {
		// Entering an unborn/orphan branch: target branch must not already exist unless
		// ForceCreateBranch deletes it; target tree is opts.Checkout.TargetTree (or
		// empty when TargetEmpty is set).
		newHeadVal = reference.MustSymbolic(opts.TargetBranch)
		if opts.ForceCreateBranch {
			extraUpdates = append(extraUpdates, reference.Update{
				Name: opts.TargetBranch,
				Old:  reference.ExpectAny(),
				New:  reference.Delete(),
			})
		} else {
			if _, bErr := w.refs.Lookup(ctx, opts.TargetBranch); bErr == nil {
				return SwitchResult{}, &reference.AlreadyExistsError{Name: opts.TargetBranch}
			}
		}
		targetTree = opts.Checkout.TargetTree
	} else if opts.Detach {
		targetCommitID = opts.TargetCommit
		newHeadVal = reference.MustDirect(targetCommitID)
	} else if opts.CreateBranch || opts.ForceCreateBranch {
		if !opts.TargetCommit.IsSet() {
			_, _, unborn, curID, _, rErr := w.resolveHeadState(ctx)
			if rErr != nil {
				return SwitchResult{}, rErr
			}
			if unborn {
				return SwitchResult{}, &OperationPreconditionError{
					Operation:    "switch",
					Precondition: "start-commit",
					Reason:       "cannot create branch from unborn HEAD without explicit TargetCommit",
				}
			}
			targetCommitID = curID
		} else {
			targetCommitID = opts.TargetCommit
		}
		oldExp := reference.ExpectNoRef()
		if opts.ForceCreateBranch {
			oldExp = reference.ExpectAny()
		}
		extraUpdates = append(extraUpdates, reference.Update{
			Name: opts.TargetBranch,
			Old:  oldExp,
			New:  reference.SetDirect(targetCommitID),
		})
		newHeadVal = reference.MustSymbolic(opts.TargetBranch)
	} else {
		res, rErr := reference.Resolve(ctx, w.refs, opts.TargetBranch)
		if rErr != nil {
			return SwitchResult{}, rErr
		}
		targetCommitID = res.ID
		newHeadVal = reference.MustSymbolic(opts.TargetBranch)
	}

	if targetCommitID.IsSet() {
		cObj, oErr := w.objs.Object(ctx, targetCommitID)
		if oErr != nil {
			return SwitchResult{}, oErr
		}
		c, ok := cObj.(object.Commit)
		if !ok {
			return SwitchResult{}, &object.UnexpectedObjectTypeError{ID: targetCommitID, Expected: object.KindCommit, Actual: cObj.Kind()}
		}
		var tErr error
		targetTree, tErr = c.Tree(ctx)
		if tErr != nil {
			return SwitchResult{}, tErr
		}
	}

	coOpts := opts.Checkout
	coOpts.Mode = CheckoutTwoTree
	if opts.Checkout.Mode == CheckoutReset || opts.Checkout.Mode == CheckoutMergeUpdate {
		coOpts.Mode = opts.Checkout.Mode
	}
	coOpts.TargetTree = targetTree
	coOpts.TargetEmpty = opts.Orphan && targetTree == nil

	// Step 1: Plan checkout BEFORE moving HEAD.
	plan, err := w.PlanCheckout(ctx, coOpts)
	if err != nil {
		return SwitchResult{}, err
	}
	if len(plan.Conflicts) > 0 {
		return SwitchResult{}, &CheckoutConflictError{Conflicts: slices.Clone(plan.Conflicts)}
	}

	// Step 2: Move HEAD (and any created branch) under WithOwnUpdate.
	var headOldExp reference.Expectation
	if hadOldHead {
		headOldExp = reference.ExpectValue(oldHeadVal)
	} else {
		headOldExp = reference.ExpectNoRef()
	}
	updates := append(slices.Clone(extraUpdates), reference.Update{
		Name:    headRef,
		Old:     headOldExp,
		New:     reference.SetValue(newHeadVal),
		NoDeref: true,
	})

	updCtx := WithOwnUpdate(ctx, w)
	if committer, ok := opts.Committer.Get(); ok {
		msg := opts.HistoryMessage
		if msg == "" {
			fromDesc := "unborn"
			if hadOldHead {
				if oldHeadVal.IsSymbolic() {
					fromDesc = strings.TrimPrefix(oldHeadVal.Target().String(), "refs/heads/")
				} else {
					fromDesc = oldHeadVal.TargetID().String()
				}
			}
			toDesc := opts.DestinationSpelling
			if toDesc == "" {
				if newHeadVal.IsSymbolic() {
					toDesc = strings.TrimPrefix(newHeadVal.Target().String(), "refs/heads/")
				} else {
					toDesc = newHeadVal.TargetID().String()
				}
			}
			msg = fmt.Sprintf("checkout: moving from %s to %s", fromDesc, toDesc)
		}
		updCtx = reflog.WithLogMetadata(updCtx, committer, msg)
	}
	if _, err := w.refs.Update(updCtx, reference.Batch{Updates: updates}); err != nil {
		return SwitchResult{}, err
	}

	// Step 3: Apply checkout plan accepting the single HEAD move.
	coRes, applyErr := w.applyCheckoutPlanLocked(ctx, plan, ApplyPlanOptions{
		LockWaitBound: coOpts.LockWaitBound,
		ContextToken:  coOpts.ContextToken,
		SwitchedHead:  opt.Of(newHeadVal),
	})
	if applyErr != nil {
		canUndo := (len(coRes.CompletedPaths) == 0 || plan.Guarantee == GuaranteeAtomic) &&
			!errors.Is(applyErr, ErrOutcomeUnknown)
		headAtTarget := true
		if canUndo {
			undoCtx := WithOwnUpdate(context.WithoutCancel(ctx), w)
			var undoNew reference.NewState
			if hadOldHead {
				undoNew = reference.SetValue(oldHeadVal)
			} else {
				undoNew = reference.Delete()
			}
			var undoUpdates []reference.Update
			undoUpdates = append(undoUpdates, reference.Update{
				Name:    headRef,
				Old:     reference.ExpectValue(newHeadVal),
				New:     undoNew,
				NoDeref: true,
			})
			if opts.CreateBranch && !opts.ForceCreateBranch && !opts.Orphan {
				undoUpdates = append(undoUpdates, reference.Update{
					Name: opts.TargetBranch,
					Old:  reference.ExpectID(targetCommitID),
					New:  reference.Delete(),
				})
			}
			if _, uErr := w.refs.Update(undoCtx, reference.Batch{Updates: undoUpdates}); uErr == nil {
				headAtTarget = false
			}
		}
		var spErr *StalePlanError
		if errors.As(applyErr, &spErr) && spErr != nil {
			spErr.HeadMoved = headAtTarget
		}
		return SwitchResult{
			OldHead:             oldHeadVal,
			HadOldHead:          hadOldHead,
			NewHead:             newHeadVal,
			Checkout:            coRes,
			HeadRemainsAtTarget: headAtTarget,
		}, applyErr
	}

	return SwitchResult{
		OldHead:    oldHeadVal,
		HadOldHead: hadOldHead,
		NewHead:    newHeadVal,
		Checkout:   coRes,
	}, nil
}

// ResetMode selects one of Git's five whole-worktree reset modes.
type ResetMode uint8

const (
	// ResetMixed moves HEAD and resets the index to the target tree while leaving workspace files untouched.
	ResetMixed ResetMode = iota
	// ResetSoft moves HEAD only, leaving both the index and workspace files untouched.
	ResetSoft
	// ResetHard moves HEAD and resets both the index and tracked workspace files to the target tree.
	ResetHard
	// ResetMerge moves HEAD and resets the index and clean workspace files while preserving unstaged edits on unchanged paths.
	ResetMerge
	// ResetKeep moves HEAD and updates changed paths only when neither staged nor unstaged local changes would be overwritten.
	ResetKeep
)

// Valid reports whether m is a defined [ResetMode].
func (m ResetMode) Valid() bool { return m <= ResetKeep }

// ResetOptions configures [Worktree.Reset].
type ResetOptions struct {
	Mode           ResetMode
	TargetCommit   object.ID
	Committer      opt.Val[object.Identity]
	HistoryMessage string
	Checkout       CheckoutOptions
}

// DefaultResetOptions returns standard [ResetOptions] initialized with
// [ResetMixed] and [DefaultCheckoutOptions].
func DefaultResetOptions() ResetOptions {
	return ResetOptions{
		Mode:     ResetMixed,
		Checkout: DefaultCheckoutOptions(),
	}
}

// Reset moves HEAD (or the branch HEAD symbolically points to) to
// opts.TargetCommit and updates the index and workspace according to opts.Mode.
func (w *Worktree) Reset(ctx context.Context, opts ResetOptions) (CheckoutResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Reset is misuse")
	}
	if !opts.Mode.Valid() {
		return CheckoutResult{}, &InvalidOptionsError{Option: "Mode", Reason: "unrecognized ResetMode"}
	}
	if !opts.TargetCommit.IsSet() || opts.TargetCommit.IsNull() || opts.TargetCommit.Format() != w.format {
		return CheckoutResult{}, &InvalidOptionsError{Option: "TargetCommit", Reason: "valid non-zero TargetCommit is required"}
	}
	if err := ctx.Err(); err != nil {
		return CheckoutResult{}, err
	}

	unlockOp, err := w.acquireOpLock(ctx, opts.Checkout.LockWaitBound)
	if err != nil {
		return CheckoutResult{}, err
	}
	defer unlockOp()

	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return CheckoutResult{}, err
	}

	cObj, err := w.objs.Object(ctx, opts.TargetCommit)
	if err != nil {
		return CheckoutResult{}, err
	}
	targetCommit, ok := cObj.(object.Commit)
	if !ok {
		return CheckoutResult{}, &object.UnexpectedObjectTypeError{ID: opts.TargetCommit, Expected: object.KindCommit, Actual: cObj.Kind()}
	}
	targetTree, err := targetCommit.Tree(ctx)
	if err != nil {
		return CheckoutResult{}, err
	}

	branch, detached, unborn, curCommitID, _, err := w.resolveHeadState(ctx)
	if err != nil {
		return CheckoutResult{}, err
	}

	var plan *CheckoutPlan
	coOpts := opts.Checkout
	coOpts.TargetTree = targetTree
	coOpts.TargetEmpty = false
	switch opts.Mode {
	case ResetSoft:
		// Soft reset keeps index and workspace untouched, and refuses when unmerged
		// index entries or active MERGE_HEAD exist.
		if w.indexStore != nil {
			if curIdx, iErr := w.Index(ctx); iErr == nil && curIdx != nil {
				if conf := curIdx.ConflictedPaths(); len(conf) > 0 {
					return CheckoutResult{}, &index.UnmergedError{
						Path:   conf[0],
						Reason: "cannot do a soft reset with unmerged index entries",
					}
				}
			}
		}
		if natSt, _, nErr := w.readNativeState(ctx); nErr != nil {
			return CheckoutResult{}, nErr
		} else if natSt.Merge != nil && len(natSt.Merge.Heads) > 0 {
			return CheckoutResult{}, &OperationPreconditionError{
				Operation:    OpMerge,
				Precondition: "no-merge-in-progress",
				Reason:       "cannot do a soft reset in the middle of a merge",
			}
		}
	case ResetMixed:
		coOpts.Mode = CheckoutReset
		coOpts.SkipWorktreeUpdate = true
		plan, err = w.PlanCheckout(ctx, coOpts)
	case ResetHard:
		coOpts.Mode = CheckoutReset
		coOpts.AllowInProgress = true
		plan, err = w.PlanCheckout(ctx, coOpts)
	case ResetMerge:
		coOpts.Mode = CheckoutMergeUpdate
		coOpts.AllowInProgress = true
		plan, err = w.PlanCheckout(ctx, coOpts)
	case ResetKeep:
		coOpts.Mode = CheckoutTwoTree
		coOpts.KeepMode = true
		coOpts.AllowInProgress = true
		plan, err = w.PlanCheckout(ctx, coOpts)
	}
	if err != nil {
		return CheckoutResult{}, err
	}
	if plan != nil && len(plan.Conflicts) > 0 {
		return CheckoutResult{}, &CheckoutConflictError{Conflicts: slices.Clone(plan.Conflicts)}
	}

	// Build HEAD / target-branch reference batch.
	headRef := w.effectiveHeadRef()
	var updates []reference.Update
	if curCommitID.IsSet() {
		updates = append(updates, reference.Update{
			Name:    reference.MustNewName("ORIG_HEAD"),
			Old:     reference.ExpectAny(),
			New:     reference.SetDirect(curCommitID),
			NoDeref: true,
		})
	}
	if detached || branch.IsZero() {
		oldExp := reference.ExpectNoRef()
		if !unborn && curCommitID.IsSet() {
			oldExp = reference.ExpectID(curCommitID)
		}
		updates = append(updates, reference.Update{
			Name:    headRef,
			Old:     oldExp,
			New:     reference.SetDirect(opts.TargetCommit),
			NoDeref: true,
		})
	} else {
		oldExp := reference.ExpectNoRef()
		if !unborn && curCommitID.IsSet() {
			oldExp = reference.ExpectID(curCommitID)
		}
		updates = append(updates,
			reference.Update{
				Name:    headRef,
				Old:     reference.ExpectTarget(branch),
				New:     reference.Unchanged(),
				NoDeref: true,
			},
			reference.Update{
				Name: branch,
				Old:  oldExp,
				New:  reference.SetDirect(opts.TargetCommit),
			},
		)
	}

	updCtx := WithOwnUpdate(ctx, w)
	if committer, ok := opts.Committer.Get(); ok {
		msg := opts.HistoryMessage
		if msg == "" {
			msg = fmt.Sprintf("reset: moving to %s", opts.TargetCommit)
		}
		updCtx = reflog.WithLogMetadata(updCtx, committer, msg)
	}
	if _, err := w.refs.Update(updCtx, reference.Batch{Updates: updates}); err != nil {
		return CheckoutResult{}, err
	}

	var coRes CheckoutResult
	if plan != nil {
		var switchedVal reference.Value
		if detached || branch.IsZero() {
			switchedVal = reference.MustDirect(opts.TargetCommit)
		} else {
			switchedVal = reference.MustSymbolic(branch)
		}
		coRes, err = w.applyCheckoutPlanLocked(ctx, plan, ApplyPlanOptions{
			LockWaitBound: coOpts.LockWaitBound,
			ContextToken:  coOpts.ContextToken,
			SwitchedHead:  opt.Of(switchedVal),
		})
		if err != nil {
			return coRes, err
		}
	}

	if opts.Mode != ResetSoft {
		if err := w.quitAllLocked(ctx, QuitOptions{LockWaitBound: opts.Checkout.LockWaitBound}); err != nil {
			return coRes, err
		}
	}
	return coRes, nil
}

// RestoreOptions configures path-limited workspace and index restoration in
// [Worktree.Restore].
type RestoreOptions struct {
	SourceTree     object.Tree
	FromHEAD       bool
	SourceStage    index.Stage
	UpdateWorktree bool
	UpdateIndex    bool
	Overlay        bool
	Selector       diff.Selector
	Filter         Filter
	ReadOnly       ReadOnlyRule
	PathValidator  index.EntryValidator
	LockWaitBound  time.Duration
}

// DefaultRestoreOptions returns standard `git restore` options (updating
// worktree from the index in no-overlay mode).
func DefaultRestoreOptions() RestoreOptions {
	return RestoreOptions{
		UpdateWorktree: true,
		UpdateIndex:    false,
		Overlay:        false,
	}
}

// Restore updates paths matched by opts.Selector in w's workspace and/or index
// from opts.SourceTree, HEAD, or the index without moving HEAD.
func (w *Worktree) Restore(ctx context.Context, opts RestoreOptions) (CheckoutResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.Restore is misuse")
	}
	if !opts.UpdateWorktree && !opts.UpdateIndex {
		return CheckoutResult{}, &InvalidOptionsError{
			Option: "UpdateWorktree",
			Reason: "at least one of UpdateWorktree or UpdateIndex must be true",
		}
	}
	if opts.SourceStage != 0 && !opts.SourceStage.IsConflict() {
		return CheckoutResult{}, &InvalidOptionsError{
			Option: "SourceStage",
			Value:  fmt.Sprintf("%d", opts.SourceStage),
			Reason: "SourceStage must be 0 (unset) or conflict stage 1, 2, or 3",
		}
	}
	explicitSources := 0
	if opts.SourceTree != nil {
		explicitSources++
	}
	if opts.FromHEAD {
		explicitSources++
	}
	if opts.SourceStage != 0 {
		explicitSources++
	}
	if explicitSources > 1 {
		return CheckoutResult{}, &InvalidOptionsError{
			Option: "SourceTree",
			Reason: "SourceTree, FromHEAD, and SourceStage are mutually exclusive",
		}
	}
	if opts.SourceStage != 0 && opts.UpdateIndex {
		return CheckoutResult{}, &InvalidOptionsError{
			Option: "SourceStage",
			Reason: "SourceStage cannot be combined with UpdateIndex",
		}
	}
	var srcTree object.Tree
	srcIndex := false
	hasStage := opts.SourceStage != 0
	if opts.SourceTree != nil {
		srcTree = opts.SourceTree
	} else if opts.FromHEAD || (opts.UpdateIndex && !hasStage) {
		if err := ctx.Err(); err != nil {
			return CheckoutResult{}, err
		}
		_, _, unborn, _, ht, err := w.resolveHeadState(ctx)
		if err != nil {
			return CheckoutResult{}, err
		}
		if !unborn {
			srcTree = ht
		}
	} else if !hasStage {
		srcIndex = true
	}

	return w.Checkout(ctx, CheckoutOptions{
		Mode:               CheckoutPathLimited,
		TargetTree:         srcTree,
		TargetEmpty:        srcTree == nil && !srcIndex && !hasStage,
		Selector:           opts.Selector,
		SourceStage:        opts.SourceStage,
		SourceIndex:        srcIndex,
		NoOverlay:          !opts.Overlay,
		SkipWorktreeUpdate: !opts.UpdateWorktree,
		SkipIndexUpdate:    !opts.UpdateIndex,
		Filter:             opts.Filter,
		ReadOnly:           opts.ReadOnly,
		PathValidator:      opts.PathValidator,
		LockWaitBound:      opts.LockWaitBound,
	})
}

// RenameCurrentBranch renames w's currently checked-out branch while keeping
// its commit ID and repointing HEAD symbolically to newBranch under
// [WithOwnUpdate].
func (w *Worktree) RenameCurrentBranch(ctx context.Context, newBranch reference.Name, committer opt.Val[object.Identity], historyMessage string) error {
	if ctx == nil {
		panic("worktree: nil context.Context in Worktree.RenameCurrentBranch is misuse")
	}
	if newBranch.IsZero() {
		return &InvalidOptionsError{Option: "NewBranch", Reason: "new branch name is required"}
	}
	if _, err := reference.NewName(newBranch.String()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	unlockOp, err := w.acquireOpLock(ctx, 0)
	if err != nil {
		return err
	}
	defer unlockOp()
	if err := w.withdrawRetiredStashFrameLocked(ctx); err != nil {
		return err
	}
	oldBranch, detached, unborn, curCommitID, _, err := w.resolveHeadState(ctx)
	if err != nil {
		return err
	}
	if detached || oldBranch.IsZero() {
		return &OperationPreconditionError{
			Operation:    "branch-rename",
			Precondition: "attached-head",
			Reason:       "HEAD is not attached to a branch",
		}
	}
	if oldBranch == newBranch {
		return nil
	}
	headRef := w.effectiveHeadRef()
	var updates []reference.Update
	if unborn {
		updates = append(updates, reference.Update{
			Name:    headRef,
			Old:     reference.ExpectTarget(oldBranch),
			New:     reference.SetSymbolic(newBranch),
			NoDeref: true,
		})
	} else {
		updates = append(updates,
			reference.Update{
				Name: newBranch,
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(curCommitID),
			},
			reference.Update{
				Name:    headRef,
				Old:     reference.ExpectTarget(oldBranch),
				New:     reference.SetSymbolic(newBranch),
				NoDeref: true,
			},
			reference.Update{
				Name: oldBranch,
				Old:  reference.ExpectID(curCommitID),
				New:  reference.Delete(),
			},
		)
	}
	updCtx := WithOwnUpdate(ctx, w)
	if idVal, ok := committer.Get(); ok {
		updCtx = reflog.WithLogMetadata(updCtx, idVal, historyMessage)
	}
	_, err = w.refs.Update(updCtx, reference.Batch{Updates: updates})
	return err
}

// ExportOptions configures standalone [ExportTree] using plain scalar fields
// whose zero values mean literal off/unset.
type ExportOptions struct {
	Overwrite     bool
	Selector      diff.Selector
	Filter        Filter
	ReadOnly      ReadOnlyRule
	PathValidator index.EntryValidator
}

// DefaultExportOptions returns default non-overwriting [ExportOptions].
func DefaultExportOptions() ExportOptions {
	return ExportOptions{}
}

// ExportResult reports the directories and entries materialized by [ExportTree]
// at completion or interruption.
type ExportResult struct {
	AddedEntries []string
}

type exportStep struct {
	path     string
	isDir    bool
	mode     object.Mode
	id       object.ID
	readOnly bool
}

// ExportTree writes the entries of tree into ws without a [Worktree] or index,
// enforcing preflight path-safety, representability, and occupation checks,
// batch-prefetching missing promised blobs, creating parent directories in Git
// tree order before their first child, and reporting added entries at every
// ending.
func ExportTree(ctx context.Context, objs object.Reader, tree object.Tree, ws Workspace, opts ExportOptions) (ExportResult, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in ExportTree is misuse")
	}
	if ws == nil {
		return ExportResult{}, &InvalidOptionsError{Option: "Workspace", Reason: "nil Workspace"}
	}
	if opts.Selector != nil {
		if sv, ok := diff.UnwrapSelectorAs[selectorValidator](opts.Selector); ok {
			if err := sv.ValidateSelector(); err != nil {
				return ExportResult{}, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return ExportResult{}, err
	}
	if tree == nil {
		return ExportResult{}, nil
	}

	validator := normEntryValidator(opts.PathValidator)
	fl := opts.Filter
	if fn, ok := fl.(FilterFunc); ok && fn == nil {
		fl = nil
	}
	roRule := normReadOnlyRule(opts.ReadOnly)
	props := ws.Properties()

	var steps []exportStep
	var leafPaths []string
	var prefetchIDs []object.ID
	if err := collectExportSteps(ctx, objs, bindTree(tree, objs), "", opts.Selector, validator, roRule, &steps, &leafPaths, &prefetchIDs); err != nil {
		return ExportResult{}, err
	}

	// Representability check.
	if err := checkRepresentablePaths(leafPaths, props); err != nil {
		return ExportResult{}, err
	}

	// Self-collision check in the export path set (covers write-only trees too).
	seenDirs := make(map[string]struct{})
	seenFiles := make(map[string]struct{})
	var conflicts []CheckoutConflict
	for _, p := range leafPaths {
		if _, dup := seenFiles[p]; dup {
			conflicts = append(conflicts, CheckoutConflict{Path: p, Cause: ConflictDirectoryFile, Detail: "duplicate export path"})
		}
		if _, wasDir := seenDirs[p]; wasDir {
			conflicts = append(conflicts, CheckoutConflict{Path: p, Cause: ConflictDirectoryFile, Detail: "file/directory collision in export"})
		}
		parts := strings.Split(p, "/")
		for i := 1; i < len(parts); i++ {
			anc := strings.Join(parts[:i], "/")
			if _, wasFile := seenFiles[anc]; wasFile {
				conflicts = append(conflicts, CheckoutConflict{Path: p, Cause: ConflictDirectoryFile, Detail: "path beneath exported file"})
			}
			seenDirs[anc] = struct{}{}
		}
		seenFiles[p] = struct{}{}
	}

	// Destination occupation preflight.
	for _, st := range steps {
		ent, lErr := ws.Lstat(ctx, st.path)
		if lErr != nil {
			if errors.Is(lErr, ErrOutsideRoot) {
				return ExportResult{}, &UnsafePathError{Path: st.path, Rule: "symlink-traversal", Cause: lErr}
			}
			if errors.Is(lErr, ErrNoEntry) {
				continue
			}
			// Unreadable workspace (write-only tree): occupation was already checked over
			// our own path set above.
			continue
		}
		if st.isDir {
			if ent.Kind == KindSymlink {
				return ExportResult{}, &UnsafePathError{Path: st.path, Rule: "symlink-traversal"}
			}
			if ent.Kind != KindDirectory && !opts.Overwrite {
				conflicts = append(conflicts, CheckoutConflict{
					Path:   st.path,
					Cause:  ConflictUntrackedOverwrite,
					Detail: "existing non-directory obstructs exported directory",
				})
			}
			continue
		}
		if !opts.Overwrite {
			conflicts = append(conflicts, CheckoutConflict{
				Path:   st.path,
				Cause:  ConflictUntrackedOverwrite,
				Detail: "existing entry would be overwritten by export",
			})
		} else if ent.Kind == KindDirectory && st.mode != object.ModeGitlink {
			conflicts = append(conflicts, CheckoutConflict{
				Path:   st.path,
				Cause:  ConflictDirectoryFile,
				Detail: "existing directory obstructs exported file",
			})
		}
	}
	if len(conflicts) > 0 {
		return ExportResult{}, &CheckoutConflictError{Conflicts: conflicts}
	}

	// Batch promisor prefetch AFTER preflight checks and BEFORE first write.
	if len(prefetchIDs) > 0 && objs != nil {
		if err := promisor.Prefetch(ctx, objs, prefetchIDs...); err != nil {
			return ExportResult{}, err
		}
	}

	var res ExportResult
	for _, st := range steps {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if st.isDir {
			if opts.Overwrite {
				if cur, lErr := ws.Lstat(ctx, st.path); lErr == nil && cur.Kind != KindDirectory {
					if cur.Kind == KindSymlink {
						return res, &UnsafePathError{Path: st.path, Rule: "symlink-traversal"}
					}
					if rErr := ws.Remove(ctx, st.path); rErr != nil && !errors.Is(rErr, ErrNoEntry) {
						return res, rErr
					}
				}
			}
			if mErr := ws.MkdirAll(ctx, st.path); mErr != nil {
				if errors.Is(mErr, ErrOutsideRoot) {
					return res, &UnsafePathError{Path: st.path, Rule: "symlink-traversal", Cause: mErr}
				}
				return res, mErr
			}
			res.AddedEntries = append(res.AddedEntries, st.path+"/")
			continue
		}
		if _, wErr := materializeTargetEntry(ctx, objs, ws, props, fl, st.path, st.mode, st.id, st.readOnly, opts.Overwrite, false, nil); wErr != nil {
			if errors.Is(wErr, ErrEntryExists) && !opts.Overwrite {
				return res, &CheckoutConflictError{
					Conflicts: []CheckoutConflict{{Path: st.path, Cause: ConflictUntrackedOverwrite, Detail: "competing entry created during export"}},
				}
			}
			return res, wErr
		}
		res.AddedEntries = append(res.AddedEntries, st.path)
	}
	return res, nil
}

func collectExportSteps(
	ctx context.Context,
	objs object.Reader,
	t object.Tree,
	prefix string,
	sel diff.Selector,
	validator index.EntryValidator,
	roRule ReadOnlyRule,
	steps *[]exportStep,
	leafPaths *[]string,
	prefetchIDs *[]object.ID,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := t.Entries(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		full := e.Name()
		if prefix != "" {
			full = prefix + "/" + e.Name()
		}
		if e.Mode() == object.ModeDir {
			if err := CheckWorktreePath(full, object.ModeRegular, validator); err != nil {
				return err
			}
			if sel != nil {
				sd, sErr := diff.ApplySelector(ctx, sel, diff.SelectInput{
					Path:  full,
					Kind:  diff.SubjectDirectory,
					Shape: diff.ShapeFilesOnly,
				})
				if sErr != nil {
					return sErr
				}
				if !sd.Descendants.PermitsTraversal() {
					continue
				}
			}
			var subTree object.Tree
			if obj, ok := e.Object(); ok && obj != nil {
				var isTree bool
				subTree, isTree = obj.(object.Tree)
				if !isTree {
					return &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree, Actual: obj.Kind()}
				}
			} else {
				if objs == nil {
					return &object.CapabilityUnavailableError{Capability: "object.Reader", Subject: full}
				}
				loaded, lErr := objs.Object(ctx, e.TargetID())
				if lErr != nil {
					return lErr
				}
				var isTree bool
				subTree, isTree = loaded.(object.Tree)
				if !isTree {
					return &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree, Actual: loaded.Kind()}
				}
			}
			var subSteps []exportStep
			if err := collectExportSteps(ctx, objs, bindTree(subTree, objs), full, sel, validator, roRule, &subSteps, leafPaths, prefetchIDs); err != nil {
				return err
			}
			// Emit the directory BEFORE its first child and BEFORE its next sibling
			// whenever it holds at least one selected entry.
			if len(subSteps) > 0 {
				*steps = append(*steps, exportStep{path: full, isDir: true})
				*steps = append(*steps, subSteps...)
			}
			continue
		}

		if err := CheckWorktreePath(full, e.Mode(), validator); err != nil {
			return err
		}
		m, mErr := matchPathSelector(ctx, sel, full, subjectKindForMode(e.Mode()))
		if mErr != nil {
			return mErr
		}
		if !m.Select {
			continue
		}
		ro := false
		if roRule != nil && e.Mode() != object.ModeSymlink && e.Mode() != object.ModeGitlink {
			var rErr error
			ro, rErr = roRule.IsReadOnly(ctx, full)
			if rErr != nil {
				return rErr
			}
		}
		*steps = append(*steps, exportStep{
			path:     full,
			mode:     e.Mode(),
			id:       e.TargetID(),
			readOnly: ro,
		})
		*leafPaths = append(*leafPaths, full)
		if e.Mode() != object.ModeGitlink {
			*prefetchIDs = append(*prefetchIDs, e.TargetID())
		}
	}
	return nil
}
