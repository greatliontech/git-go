package merge

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/diff"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
)

// ConflictKind classifies an index-free structured [Conflict] descriptor.
type ConflictKind string

const (
	// ConflictBothModified indicates that base, ours, and theirs are present
	// and both sides modified content incompatibly against base.
	ConflictBothModified ConflictKind = "both_modified"
	// ConflictModifyDelete indicates that base is present and one side modified
	// the entry while the other side deleted it (including unresolved
	// rename/delete modifications).
	ConflictModifyDelete ConflictKind = "modify_delete"
	// ConflictAddAdd indicates that base is absent and both ours and theirs
	// added incompatible entries of compatible entry kind at the path.
	ConflictAddAdd ConflictKind = "add_add"
	// ConflictDirectoryFile indicates that one side retains a surviving
	// directory subtree at a path where the other side retains a surviving
	// non-directory entry.
	ConflictDirectoryFile ConflictKind = "directory_file"
	// ConflictMetadata indicates a mode, entry-kind, symbolic-link target, or
	// path-location disagreement without compatible content merge.
	ConflictMetadata ConflictKind = "metadata"
)

// Valid reports whether k is a defined [ConflictKind].
func (k ConflictKind) Valid() bool {
	switch k {
	case ConflictBothModified,
		ConflictModifyDelete,
		ConflictAddAdd,
		ConflictDirectoryFile,
		ConflictMetadata:
		return true
	default:
		return false
	}
}

// String returns the canonical name of k.
func (k ConflictKind) String() string { return string(k) }

// StageEntry holds a present higher-stage tuple (`base`, `ours`, or `theirs`)
// on a [Conflict] descriptor.
//
// Path is the native higher-stage path at which this tuple appears (which may
// differ from [Conflict.Path] on 1-to-2 renames or opted-in `~<branch>`
// relocations); SourcePath records the side's pre-rename path when different.
type StageEntry struct {
	Path            string
	SourcePath      string
	Mode            object.Mode
	ID              object.ID
	omitHigherStage bool
}

// HigherStageEntry represents one `(Path, Stage, Mode, ID)` higher-stage tuple
// in canonical path and stage (`1`, `2`, `3`) order.
type HigherStageEntry struct {
	Path  string
	Stage int
	Mode  object.Mode
	ID    object.ID
}

// Conflict is an index-free structured conflict descriptor recording an
// unresolved relationship at a path alongside its present side entries.
//
// Missing sides are nil pointers rather than StageEntry values with zero IDs.
type Conflict struct {
	Kind                  ConflictKind
	Path                  string
	RelocatedPaths        []string
	RenameSourcePath      string
	Base                  *StageEntry
	Ours                  *StageEntry
	Theirs                *StageEntry
	SubmoduleMergeCommits []object.ID
}

// Clone returns a deep copy of c.
func (c Conflict) Clone() Conflict {
	out := c
	out.RelocatedPaths = slices.Clone(c.RelocatedPaths)
	out.SubmoduleMergeCommits = slices.Clone(c.SubmoduleMergeCommits)
	if c.Base != nil {
		cp := *c.Base
		out.Base = &cp
	}
	if c.Ours != nil {
		cp := *c.Ours
		out.Ours = &cp
	}
	if c.Theirs != nil {
		cp := *c.Theirs
		out.Theirs = &cp
	}
	return out
}

// NoticeType is a canonical machine-readable merge conflict, informational, or
// error classification string.
type NoticeType string

// Canonical [NoticeType] classifications emitted on [Conflict] and [Notice]
// records during tree and commit merges.
const (
	NoticeAutoMerging                      NoticeType = "Auto-merging"
	NoticeConflictContents                 NoticeType = "CONFLICT (contents)"
	NoticeConflictBinary                   NoticeType = "CONFLICT (binary)"
	NoticeConflictFileDirectory            NoticeType = "CONFLICT (file/directory)"
	NoticeConflictDistinctModes            NoticeType = "CONFLICT (distinct modes)"
	NoticeConflictModifyDelete             NoticeType = "CONFLICT (modify/delete)"
	NoticeConflictRenameRename             NoticeType = "CONFLICT (rename/rename)"
	NoticeConflictRenameCollides           NoticeType = "CONFLICT (rename involved in collision)"
	NoticeConflictRenameDelete             NoticeType = "CONFLICT (rename/delete)"
	NoticeConflictDirRenameSuggested       NoticeType = "CONFLICT (directory rename suggested)"
	NoticePathUpdatedDirRename             NoticeType = "Path updated due to directory rename"
	NoticeDirRenameSkippedBothSides        NoticeType = "Directory rename skipped since directory was renamed on both sides"
	NoticeConflictDirRenameFileInWay       NoticeType = "CONFLICT (file in way of directory rename)"
	NoticeConflictDirRenameCollision       NoticeType = "CONFLICT(directory rename collision)"
	NoticeConflictDirRenameUnclearSplit    NoticeType = "CONFLICT(directory rename unclear split)"
	NoticeFastForwardingSubmodule          NoticeType = "Fast forwarding submodule"
	NoticeConflictSubmodule                NoticeType = "CONFLICT (submodule)"
	NoticeConflictSubmodulePossibleResolve NoticeType = "CONFLICT (submodule with possible resolution)"
	NoticeConflictSubmoduleNotInitialized  NoticeType = "CONFLICT (submodule not initialized)"
	NoticeConflictSubmoduleNoHistory       NoticeType = "CONFLICT (submodule history not available)"
	NoticeConflictSubmoduleMayHaveRewinds  NoticeType = "CONFLICT (submodule may have rewinds)"
	NoticeConflictSubmoduleLacksMergeBase  NoticeType = "CONFLICT (submodule lacks merge base)"
	NoticeErrorSubmoduleCorrupt            NoticeType = "ERROR (submodule corrupt)"
	NoticeErrorThreeWayContentMergeFailed  NoticeType = "ERROR (three-way content merge failed)"
	NoticeErrorObjectWriteFailed           NoticeType = "ERROR (object write failed)"
	NoticeErrorObjectReadFailed            NoticeType = "ERROR (object read failed)"
	NoticeErrorObjectNotABlob              NoticeType = "ERROR (object is not a blob)"
)

// Valid reports whether t is one of the 27 canonical [NoticeType] strings.
func (t NoticeType) Valid() bool {
	switch t {
	case NoticeAutoMerging,
		NoticeConflictContents,
		NoticeConflictBinary,
		NoticeConflictFileDirectory,
		NoticeConflictDistinctModes,
		NoticeConflictModifyDelete,
		NoticeConflictRenameRename,
		NoticeConflictRenameCollides,
		NoticeConflictRenameDelete,
		NoticeConflictDirRenameSuggested,
		NoticePathUpdatedDirRename,
		NoticeDirRenameSkippedBothSides,
		NoticeConflictDirRenameFileInWay,
		NoticeConflictDirRenameCollision,
		NoticeConflictDirRenameUnclearSplit,
		NoticeFastForwardingSubmodule,
		NoticeConflictSubmodule,
		NoticeConflictSubmodulePossibleResolve,
		NoticeConflictSubmoduleNotInitialized,
		NoticeConflictSubmoduleNoHistory,
		NoticeConflictSubmoduleMayHaveRewinds,
		NoticeConflictSubmoduleLacksMergeBase,
		NoticeErrorSubmoduleCorrupt,
		NoticeErrorThreeWayContentMergeFailed,
		NoticeErrorObjectWriteFailed,
		NoticeErrorObjectReadFailed,
		NoticeErrorObjectNotABlob:
		return true
	default:
		return false
	}
}

// String returns the exact wire string of t.
func (t NoticeType) String() string { return string(t) }

// IsConflict reports whether t is a CONFLICT classification token.
func (t NoticeType) IsConflict() bool {
	switch t {
	case NoticeConflictContents,
		NoticeConflictBinary,
		NoticeConflictFileDirectory,
		NoticeConflictDistinctModes,
		NoticeConflictModifyDelete,
		NoticeConflictRenameRename,
		NoticeConflictRenameCollides,
		NoticeConflictRenameDelete,
		NoticeConflictDirRenameSuggested,
		NoticeConflictDirRenameFileInWay,
		NoticeConflictDirRenameCollision,
		NoticeConflictDirRenameUnclearSplit,
		NoticeConflictSubmodule,
		NoticeConflictSubmodulePossibleResolve,
		NoticeConflictSubmoduleNotInitialized,
		NoticeConflictSubmoduleNoHistory,
		NoticeConflictSubmoduleMayHaveRewinds,
		NoticeConflictSubmoduleLacksMergeBase:
		return true
	default:
		return false
	}
}

// Notice is a structured merge informational or conflict record carrying its
// ordered associated paths and canonical [NoticeType] without English prose.
type Notice struct {
	Type  NoticeType
	Paths []string
}

// RenameLimitNotice reports that exhaustive rename detection was skipped
// because candidate counts exceeded the configured rename limit.
type RenameLimitNotice struct {
	ObservedSources      int
	ObservedDestinations int
	ConfiguredLimit      int
	SuggestedLimit       int
}

// DirectoryRenamePolicy controls implicit relocation of paths added into
// directories renamed on the opposite side.
type DirectoryRenamePolicy uint8

const (
	// DirectoryRenamesFalse (the plain zero value) disables directory-rename
	// relocation, leaving additions at their original paths.
	DirectoryRenamesFalse DirectoryRenamePolicy = 0
	// DirectoryRenamesTrue relocates unambiguous eligible additions cleanly.
	DirectoryRenamesTrue DirectoryRenamePolicy = 1
	// DirectoryRenamesConflict relocates unambiguous eligible additions while
	// reporting NoticeConflictDirRenameSuggested and marking the moved path
	// conflicted for caller confirmation.
	DirectoryRenamesConflict DirectoryRenamePolicy = 2
)

// Valid reports whether p is a defined [DirectoryRenamePolicy].
func (p DirectoryRenamePolicy) Valid() bool {
	return p <= DirectoryRenamesConflict
}

// String returns the canonical name of p.
func (p DirectoryRenamePolicy) String() string {
	switch p {
	case DirectoryRenamesFalse:
		return "false"
	case DirectoryRenamesTrue:
		return "true"
	case DirectoryRenamesConflict:
		return "conflict"
	default:
		return fmt.Sprintf("DirectoryRenamePolicy(%d)", uint8(p))
	}
}

// DirectoryInferenceRequest supplies per-side directory-rename vote counts to a
// custom [DirectoryInferencePolicy].
type DirectoryInferenceRequest struct {
	Side   int
	Counts map[string]map[string]int
}

// DirectoryInferenceAnswer holds inferred old-to-new directory mappings and any
// source directories whose votes tied across multiple destinations.
type DirectoryInferenceAnswer struct {
	Renames     map[string]string
	SplitSource []string
}

// DirectoryInferencePolicy infers provisional directory renames from
// file-rename vote counts.
type DirectoryInferencePolicy interface {
	InferDirectoryRenames(ctx context.Context, req DirectoryInferenceRequest) (DirectoryInferenceAnswer, error)
}

// DirectoryInferencePolicyFunc adapts an ordinary function to [DirectoryInferencePolicy].
type DirectoryInferencePolicyFunc func(ctx context.Context, req DirectoryInferenceRequest) (DirectoryInferenceAnswer, error)

// InferDirectoryRenames invokes f(ctx, req) or fails with [ErrInvalidMergeOptions]
// when f is nil.
func (f DirectoryInferencePolicyFunc) InferDirectoryRenames(ctx context.Context, req DirectoryInferenceRequest) (DirectoryInferenceAnswer, error) {
	if ctx == nil {
		panic("merge: nil context.Context in DirectoryInferencePolicyFunc.InferDirectoryRenames is misuse")
	}
	if f == nil {
		return DirectoryInferenceAnswer{}, &InvalidMergeOptionsError{
			Option: "DirectoryInferencePolicy",
			Reason: "nil DirectoryInferencePolicyFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return DirectoryInferenceAnswer{}, err
	}
	return f(ctx, req)
}

// PathAssignment assigns a leaf mode and object ID (or absence when Present is
// false) to a single path in a [PathResolver] settlement.
type PathAssignment struct {
	Path    string
	Present bool
	Mode    object.Mode
	ID      object.ID
}

// PathResolveRequest carries one connected conflict group's conflicts, complete
// affected leaf-path set, directory-collision context names, tentative leaf
// entries, and recursion depth to a [PathResolver].
type PathResolveRequest struct {
	Conflicts        []Conflict
	AffectedPaths    []string
	DirectoryContext []string
	Tentative        []PathAssignment
	Inner            bool
	Depth            int
}

// PathResolveAnswer is the decision returned by a [PathResolver].
//
// When Settled is false, the conflict group is declined and retains its native
// tentative state. When Settled is true, Assignments must provide an explicit
// entry or absence assignment for every path in
// [PathResolveRequest.AffectedPaths], with no paths outside AffectedPaths.
type PathResolveAnswer struct {
	Settled     bool
	Resolver    string
	Assignments []PathAssignment
}

// PathResolver settles or declines connected groups of path-level conflicts
// after native tree merging and before result-tree construction.
type PathResolver interface {
	ResolvePaths(ctx context.Context, req PathResolveRequest) (PathResolveAnswer, error)
}

// PathResolverFunc adapts an ordinary function to [PathResolver].
type PathResolverFunc func(ctx context.Context, req PathResolveRequest) (PathResolveAnswer, error)

// ResolvePaths invokes f(ctx, req), or fails with [ErrInvalidMergeOptions] when
// f is nil.
func (f PathResolverFunc) ResolvePaths(ctx context.Context, req PathResolveRequest) (PathResolveAnswer, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PathResolverFunc.ResolvePaths is misuse")
	}
	if f == nil {
		return PathResolveAnswer{}, &InvalidMergeOptionsError{
			Option: "Resolver",
			Reason: "nil PathResolverFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return PathResolveAnswer{}, err
	}
	return f(ctx, req)
}

type favorPathResolver struct {
	favor mergetext.Favor
}

// FavorPathResolver returns a ready-made [PathResolver] that declines all inner
// virtual-base conflicts and, on outer conflicts without directory-context
// obstructions, settles conflicts to ours ([mergetext.FavorOurs]) or theirs
// ([mergetext.FavorTheirs]), declining [mergetext.FavorNone].
func FavorPathResolver(favor mergetext.Favor) PathResolver {
	return favorPathResolver{favor: favor}
}

func (r favorPathResolver) ResolvePaths(ctx context.Context, req PathResolveRequest) (PathResolveAnswer, error) {
	if ctx == nil {
		panic("merge: nil context.Context in FavorPathResolver.ResolvePaths is misuse")
	}
	if !r.favor.Valid() {
		return PathResolveAnswer{}, &InvalidMergeOptionsError{
			Option: "Resolver",
			Value:  r.favor.String(),
			Reason: "favor must be none, ours, or theirs",
		}
	}
	if err := ctx.Err(); err != nil {
		return PathResolveAnswer{}, err
	}
	if req.Inner || r.favor == mergetext.FavorNone || len(req.DirectoryContext) > 0 {
		return PathResolveAnswer{Settled: false}, nil
	}
	chosen := make(map[string]PathAssignment, len(req.AffectedPaths))
	for _, p := range req.AffectedPaths {
		chosen[p] = PathAssignment{Path: p, Present: false}
	}
	for _, c := range req.Conflicts {
		var side *StageEntry
		if r.favor == mergetext.FavorOurs {
			side = c.Ours
		} else {
			side = c.Theirs
		}
		if side != nil {
			targetPath := c.Path
			if side.Path != "" {
				targetPath = side.Path
			}
			if _, ok := chosen[targetPath]; !ok {
				return PathResolveAnswer{Settled: false}, nil
			}
			chosen[targetPath] = PathAssignment{
				Path:    targetPath,
				Present: true,
				Mode:    side.Mode,
				ID:      side.ID,
			}
		}
	}
	assignments := make([]PathAssignment, 0, len(req.AffectedPaths))
	for _, p := range req.AffectedPaths {
		assignments = append(assignments, chosen[p])
	}
	return PathResolveAnswer{
		Settled:     true,
		Resolver:    "favor:" + r.favor.String(),
		Assignments: assignments,
	}, nil
}

// PathSettlement records one accepted conflict-group resolution or automatic
// side-favor settlement.
type PathSettlement struct {
	Resolver    string
	Conflicts   []Conflict
	Assignments []PathAssignment
}

// InnerStepProvenance retains the settlements and notices observed during one
// recursive virtual-base inner merge step without surfacing inner notices as
// outer conflicts.
type InnerStepProvenance struct {
	Depth       int
	BaseLabel   string
	Settlements []PathSettlement
	Notices     []Notice
}

// Renormalizer applies comparison-only virtual checkout/check-in content
// conversion to a blob's bytes during merge renormalization.
type Renormalizer interface {
	Renormalize(ctx context.Context, path string, content []byte) ([]byte, error)
}

// RenormalizerFunc adapts an ordinary function to [Renormalizer].
type RenormalizerFunc func(ctx context.Context, path string, content []byte) ([]byte, error)

// Renormalize invokes f(ctx, path, content), or fails with
// [ErrInvalidMergeOptions] when f is nil.
func (f RenormalizerFunc) Renormalize(ctx context.Context, path string, content []byte) ([]byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in RenormalizerFunc.Renormalize is misuse")
	}
	if f == nil {
		return nil, &InvalidMergeOptionsError{
			Path:   path,
			Option: "Renormalizer",
			Reason: "nil RenormalizerFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, path, content)
}

// RenameCache optionally retains cross-step rename pairings across sequential
// inner/outer or multi-step replay merges when explicitly supplied by the
// caller.
type RenameCache struct {
	format            object.Format
	similarityMinimum int
	basenameFactor    int
	renameLimit       int
	prevBase          object.ID
	prevOurs          object.ID
	prevTheirs        object.ID
	prevResult        object.ID
	active            bool
	// Per-side cached outcomes from the preceding merge step (0 = ours, 1 = theirs):
	// renames maps oldPath -> newPath; confirmedDeletes records deleted sources
	// verified to have no rename target.
	renames          [2]map[string]string
	confirmedDeletes [2]map[string]struct{}
}

// NewRenameCache constructs an empty explicit [RenameCache].
func NewRenameCache() *RenameCache {
	rc := &RenameCache{}
	rc.resetAll()
	return rc
}

func (rc *RenameCache) resetAll() {
	rc.format = 0
	rc.similarityMinimum = 0
	rc.basenameFactor = 0
	rc.renameLimit = 0
	rc.prevBase = object.ID{}
	rc.prevOurs = object.ID{}
	rc.prevTheirs = object.ID{}
	rc.prevResult = object.ID{}
	rc.active = false
	for s := range 2 {
		rc.renames[s] = make(map[string]string)
		rc.confirmedDeletes[s] = make(map[string]struct{})
	}
}

func (rc *RenameCache) commit(
	format object.Format,
	opts TreeOptions,
	baseID, oursID, theirsID, resultID object.ID,
	renames [2]map[string]string,
	confirmedDeletes [2]map[string]struct{},
) {
	rc.format = format
	rc.similarityMinimum = opts.SimilarityMinimum
	rc.basenameFactor = opts.BasenameFactor
	rc.renameLimit = opts.RenameLimit
	rc.prevBase = baseID
	rc.prevOurs = oursID
	rc.prevTheirs = theirsID
	rc.prevResult = resultID
	rc.active = true
	for s := range 2 {
		if renames[s] == nil {
			rc.renames[s] = make(map[string]string)
		} else {
			rc.renames[s] = renames[s]
		}
		if confirmedDeletes[s] == nil {
			rc.confirmedDeletes[s] = make(map[string]struct{})
		} else {
			rc.confirmedDeletes[s] = confirmedDeletes[s]
		}
	}
}

// TreeOptions configures pure in-memory three-way tree merging without
// consulting ambient configuration or `.git` state files.
//
// Plain scalar zero values mean literal off/`false`/`0`: rename detection off,
// similarity minimum `0` (meaning `-M0%` when DetectRenames is true), rename
// limit `0`, directory renames `false`, conflict materialization `false`,
// renormalization `false`, and depth `0`. Use [DefaultTreeOptions] for the
// standard ort defaults (rename detection enabled, similarity `30000`, rename
// limit `7000`, directory renames `conflict`, and tree-profile content
// options).
type TreeOptions struct {
	DetectRenames        bool
	SimilarityMinimum    int
	BasenameFactor       int
	RenameLimit          int
	DirectoryRenames     DirectoryRenamePolicy
	DetectionPolicy      diff.DetectionPolicy
	DirectoryPolicy      DirectoryInferencePolicy
	MaterializeConflicts bool
	Content              mergetext.Options
	Renormalize          bool
	Renormalizer         Renormalizer
	Submodules           SubmoduleResolver
	Resolver             PathResolver
	BaseLabel            string
	OursLabel            string
	TheirsLabel          string
	Inner                bool
	Depth                int
	SubtreeAuto          bool
	SubtreePrefix        string
	RenameCache          *RenameCache
}

// DefaultTreeContentOptions returns [mergetext.DefaultOptions] with
// [mergetext.ProfileTree] selected.
//
// Callers customizing `Content` (such as [lines.WhitespaceIdentity] on
// `Content.Identity`, `Content.Favor`, `Content.Algorithm`, or explicit `0`
// byte bounds on `MaxInputSize`/`MaxResultSize`) should start from
// [DefaultTreeOptions] or [DefaultTreeContentOptions].
func DefaultTreeContentOptions() mergetext.Options {
	opts := mergetext.DefaultOptions()
	opts.Profile = mergetext.ProfileTree
	return opts
}

// DefaultTreeOptions returns standard ort [TreeOptions]: rename detection
// enabled with similarity minimum `30000` (50%), basename factor `50`, rename
// limit `7000`, directory-rename policy `conflict`, outer conflict
// materialization disabled (`false`), and [DefaultTreeContentOptions].
func DefaultTreeOptions() TreeOptions {
	return TreeOptions{
		DetectRenames:     true,
		SimilarityMinimum: diff.DefaultSimilarityMinimum,
		BasenameFactor:    diff.DefaultBasenameFactor,
		RenameLimit:       diff.DefaultMergeRenameLimit,
		DirectoryRenames:  DirectoryRenamesConflict,
		Content:           DefaultTreeContentOptions(),
	}
}

func resolveContentOptions(raw mergetext.Options, forceProfile mergetext.Profile) (mergetext.Options, error) {
	if !raw.Profile.Valid() {
		return mergetext.Options{}, &InvalidMergeOptionsError{
			Option: "Content.Profile",
			Value:  raw.Profile.String(),
			Reason: "content profile must be standalone or tree",
		}
	}
	def := mergetext.DefaultOptions()
	resolved := raw
	resolved.Profile = forceProfile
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
	if err := mergetext.ValidateOptions(resolved, mergetext.Request{}); err != nil {
		return mergetext.Options{}, &InvalidMergeOptionsError{
			Option: "Content",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	return resolved, nil
}

// TreeResult holds the completed result of a three-way tree merge.
type TreeResult struct {
	Tree                object.Tree
	Conflicts           []Conflict
	Settlements         []PathSettlement
	Notices             []Notice
	RenameLimit         *RenameLimitNotice
	DetectionEvidence   []diff.DetectionEvidence
	MaterializedMarkers bool
}

// TreeID returns the object ID of r.Tree, or the zero ID when r.Tree is nil.
func (r TreeResult) TreeID() object.ID {
	if r.Tree == nil {
		return object.ID{}
	}
	return r.Tree.ID()
}

// Clean reports whether all outer conflicts (including directory-rename split,
// blocker, and collision conflicts that produce no higher-stage file tuples)
// have been resolved.
func (r TreeResult) Clean() bool {
	if len(r.Conflicts) > 0 {
		return false
	}
	for _, n := range r.Notices {
		if n.Type == NoticeConflictDirRenameUnclearSplit ||
			n.Type == NoticeConflictDirRenameFileInWay ||
			n.Type == NoticeConflictDirRenameCollision {
			return false
		}
	}
	return true
}

// HigherStages derives the ordered `(Path, Stage, Mode, ID)` higher-stage
// tuples from r.Conflicts without storing duplicate stage tables.
func (r TreeResult) HigherStages() []HigherStageEntry {
	if len(r.Conflicts) == 0 {
		return nil
	}
	var out []HigherStageEntry
	appendStage := func(fallbackPath string, stage int, se *StageEntry) {
		if se == nil || se.omitHigherStage {
			return
		}
		p := se.Path
		if p == "" {
			p = fallbackPath
		}
		out = append(out, HigherStageEntry{
			Path:  p,
			Stage: stage,
			Mode:  se.Mode,
			ID:    se.ID,
		})
	}
	for _, c := range r.Conflicts {
		appendStage(c.Path, 1, c.Base)
		appendStage(c.Path, 2, c.Ours)
		appendStage(c.Path, 3, c.Theirs)
	}
	slices.SortStableFunc(out, func(a, b HigherStageEntry) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(a.Stage, b.Stage)
	})
	return out
}
