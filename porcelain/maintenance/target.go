package maintenance

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/stores/object/commitgraph"
	"github.com/greatliontech/git-go/stores/object/midx"
	"github.com/greatliontech/git-go/stores/object/pack"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/worktree"
)

// EventKind classifies structured events emitted during maintenance operations.
type EventKind uint8

const (
	// EventTaskStart reports that a maintenance task step is starting.
	EventTaskStart EventKind = iota + 1
	// EventTaskSkip reports that a maintenance task was skipped.
	EventTaskSkip
	// EventTaskDone reports that a maintenance task step completed.
	EventTaskDone
	// EventStep reports an intermediate sub-step within a maintenance task.
	EventStep
	// EventNotice reports an actionable non-fatal maintenance notice.
	EventNotice
)

// String returns the canonical name of k.
func (k EventKind) String() string {
	switch k {
	case EventTaskStart:
		return "task-start"
	case EventTaskSkip:
		return "task-skip"
	case EventTaskDone:
		return "task-done"
	case EventStep:
		return "step"
	case EventNotice:
		return "notice"
	default:
		return "unknown"
	}
}

// Event carries task, phase, and progress/notice details delivered to an
// [EventSink].
type Event struct {
	Kind    EventKind
	Task    TaskName
	Phase   Phase
	Step    string
	Message string
}

// EventSink receives structured maintenance events in execution order.
type EventSink interface {
	OnEvent(ctx context.Context, event Event)
}

// EventSinkFunc adapts a function to [EventSink].
type EventSinkFunc func(ctx context.Context, event Event)

// OnEvent invokes f(ctx, event) when f is non-nil; panics on nil ctx.
func (f EventSinkFunc) OnEvent(ctx context.Context, event Event) {
	if ctx == nil {
		panic("maintenance: nil context.Context in EventSinkFunc.OnEvent is misuse")
	}
	if f == nil {
		return
	}
	f(ctx, event)
}

func emitEvent(ctx context.Context, sink EventSink, quiet bool, ev Event) {
	if sink == nil {
		return
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return
	}
	if quiet && ev.Kind != EventNotice {
		return
	}
	sink.OnEvent(ctx, ev)
}

// ExecutionOptions groups shared evaluation-time, lock/hold bound, quiet, and
// event-delivery controls across maintenance operations.
type ExecutionOptions struct {
	EvaluationTime      time.Time
	HoldBound           time.Duration
	LayoutLockWaitBound time.Duration
	Quiet               bool
	Events              EventSink
}

// DefaultExecutionOptions returns standard [ExecutionOptions] evaluated at now.
func DefaultExecutionOptions(now time.Time) ExecutionOptions {
	return ExecutionOptions{
		EvaluationTime: normalizeEvalTime(now),
	}
}

// LooseCounter counts local loose objects up to an optional positive limit via
// directory listing.
type LooseCounter interface {
	CountLooseUpTo(ctx context.Context, limit int) (count int, stoppedEarly bool, err error)
}

// PackMeasurement records local non-keep packfile count and names.
type PackMeasurement struct {
	Count     int
	PackNames []string
}

// PackMeasurer counts local non-keep packs.
type PackMeasurer interface {
	MeasurePacks(ctx context.Context) (PackMeasurement, error)
}

// UncoveredDirMeasurement summarizes packs not covered by the loaded
// multi-pack-index within one object directory.
type UncoveredDirMeasurement struct {
	Count              int
	UncoveredPackNames []string
	MIDXIdentity       string
	FallbackReason     string
}

// UncoveredSourceMeasurement pairs a local or alternate object source directory
// with its uncovered-pack measurement.
type UncoveredSourceMeasurement struct {
	SourceDir   string
	Local       bool
	Measurement UncoveredDirMeasurement
}

// UncoveredMeasurer measures packs not covered by the loaded multi-pack-index
// across local and alternate object directories.
type UncoveredMeasurer interface {
	MeasureUncoveredSources(ctx context.Context) ([]UncoveredSourceMeasurement, error)
}

// PackInventoryEntry describes one observed local or alternate packfile
// candidate.
type PackInventoryEntry struct {
	SourceDir    string
	Local        bool
	Candidate    repack.PackCandidate
	PromisorRefs []promisor.Ref
}

// PackInspector inspects local (and optionally alternate) packfile candidates.
type PackInspector interface {
	InspectPackInventory(ctx context.Context, includeAlternates bool) ([]PackInventoryEntry, error)
}

// Locker coordinates shared and exclusive maintenance holds.
type Locker interface {
	HoldMaintenance(ctx context.Context, mode gc.MaintenanceLockMode, waitBound time.Duration, action func(ctx context.Context, hold gc.MaintenanceHold) error) error
}

// RemovalRoundRunner executes pack/loose rewrite and removal rounds.
type RemovalRoundRunner interface {
	RunRemovalRound(ctx context.Context, opts repack.RemovalRoundOptions) (repack.RemovalRoundResult, error)
	PromisorConfigured() bool
}

// LoosePruner executes loose-object pruning and covered-loose retirement
// rounds.
type LoosePruner interface {
	PruneLoose(ctx context.Context, opts repack.PruneLooseOptions) (repack.RemovalRoundResult, error)
}

// MIDXHost executes directory MIDX writing, verification, covered-pack expiry,
// and batch repacking.
type MIDXHost interface {
	WriteMIDX(ctx context.Context, opts midx.CandidateWriteOptions) (midx.CandidateWriteResult, error)
	WriteMIDXHeld(ctx context.Context, opts midx.CandidateWriteOptions, hold gc.MaintenanceHold) (midx.CandidateWriteResult, error)
	RetireMIDXHeld(ctx context.Context, waitBound time.Duration, hold gc.MaintenanceHold) ([]string, error)
	VerifyMIDX(ctx context.Context) (object.VerifyReport, error)
	ExpireMIDX(ctx context.Context, opts repack.RemovalRoundOptions) (repack.MIDXExpireResult, error)
	RepackMIDXBatch(ctx context.Context, budgetBytes uint64, opts repack.RemovalRoundOptions) (repack.MIDXRepackResult, error)
}

// PackGarbageCleaner removes unreferenced temporary and orphan pack/loose
// artifacts.
type PackGarbageCleaner interface {
	CleanPackGarbage(ctx context.Context, waitBound time.Duration) (temps []string, orphans []string, err error)
}

// AlternateImporter imports selected alternate-only objects into local packs
// while leaving `objects/info/alternates` read-only.
type AlternateImporter interface {
	ImportAlternateObjects(ctx context.Context, ids []object.ID, wOpts pack.WriteOptions, writeRev bool, waitBound time.Duration) ([]string, error)
}

// CommitGraphWriteOptions configures commit-graph generation.
//
// Zero-value scalar fields carry literal false/0 semantics; call
// [DefaultCommitGraphWriteOptions] for standard commit-graph writer defaults.
type CommitGraphWriteOptions struct {
	Selection             commitgraph.SelectionMode
	Commits               []object.ID
	PackIndexes           []string
	Append                bool
	OrderByInput          bool
	Split                 commitgraph.SplitMode
	SizeMultiple          int
	MaxCommits            int
	ChangedPaths          commitgraph.ChangedPathsMode
	BloomHashVersion      commitgraph.BloomHashVersion
	BloomNumHashes        uint32
	BloomBitsPerEntry     uint32
	MaxNewFilters         int
	DisableGenerationData bool
	IgnoreExisting        bool
}

// DefaultCommitGraphWriteOptions returns standard [CommitGraphWriteOptions]
// (`SelectReachable`, `SplitNone`, `SizeMultiple: 2`, `MaxNewFilters: -1`).
func DefaultCommitGraphWriteOptions() CommitGraphWriteOptions {
	return CommitGraphWriteOptions{
		Selection:     commitgraph.SelectReachable,
		Split:         commitgraph.SplitNone,
		SizeMultiple:  2,
		MaxNewFilters: -1,
	}
}

// Validate checks o for invalid selection, split, changed-paths, Bloom, pack
// index segment, or size bounds before storage work begins.
func (o CommitGraphWriteOptions) Validate() error {
	if !o.Selection.Valid() {
		return &commitgraph.InvalidOptionsError{
			Option: "Selection",
			Value:  fmt.Sprintf("%d", o.Selection),
			Reason: "unknown commit selection mode",
		}
	}
	if !o.Split.Valid() {
		return &commitgraph.InvalidOptionsError{
			Option: "Split",
			Value:  fmt.Sprintf("%d", o.Split),
			Reason: "unknown split mode",
		}
	}
	if !o.ChangedPaths.Valid() {
		return &commitgraph.InvalidOptionsError{
			Option: "ChangedPaths",
			Value:  fmt.Sprintf("%d", o.ChangedPaths),
			Reason: "unknown changed-paths mode",
		}
	}
	if o.SizeMultiple < 0 {
		return &commitgraph.InvalidOptionsError{
			Option: "SizeMultiple",
			Value:  fmt.Sprintf("%d", o.SizeMultiple),
			Reason: "size multiple must be non-negative",
		}
	}
	if o.MaxCommits < 0 {
		return &commitgraph.InvalidOptionsError{
			Option: "MaxCommits",
			Value:  fmt.Sprintf("%d", o.MaxCommits),
			Reason: "max commits must be non-negative",
		}
	}
	if o.BloomHashVersion != 0 && !o.BloomHashVersion.Valid() {
		return &commitgraph.InvalidOptionsError{
			Option: "BloomHashVersion",
			Value:  fmt.Sprintf("%d", o.BloomHashVersion),
			Reason: "Bloom hash version must be inherit (0), 1, or 2",
		}
	}
	for _, idxName := range o.PackIndexes {
		if idxName == "" || idxName == "." || idxName == ".." || strings.ContainsAny(idxName, "/\\\x00") {
			return &filetree.OutsideRootError{
				Path:   "pack/" + idxName,
				Reason: "pack index name must be a single path segment",
			}
		}
	}
	if o.Selection == commitgraph.SelectPackCommits {
		if len(o.Commits) > 0 {
			return &commitgraph.InvalidOptionsError{
				Option: "Commits",
				Reason: "SelectPackCommits uses PackIndexes rather than explicit Commits",
			}
		}
	} else if len(o.PackIndexes) > 0 {
		return &commitgraph.InvalidOptionsError{
			Option: "PackIndexes",
			Reason: "pack index selection cannot be combined with explicit commit selection",
		}
	}
	return nil
}

// CommitGraphUpdateSummary records file-level commit-graph publication and
// retirement outcomes.
type CommitGraphUpdateSummary struct {
	Written       []string
	Touched       []string
	LeftForExpiry []string
	Removed       []string
}

// CommitGraphWriteResult summarizes a single or split commit-graph write round.
type CommitGraphWriteResult struct {
	NoOp           bool
	ShallowNoOp    bool
	EmptyNoOp      bool
	File           *commitgraph.File
	Chain          *commitgraph.Chain
	CoveredCommits []object.ID
	Summary        CommitGraphUpdateSummary
}

// CommitGraphExpireOptions configures unreferenced split commit-graph layer
// expiry.
type CommitGraphExpireOptions struct {
	ExpireBefore time.Time
}

// DefaultCommitGraphExpireOptions returns standard [CommitGraphExpireOptions].
func DefaultCommitGraphExpireOptions() CommitGraphExpireOptions {
	return CommitGraphExpireOptions{}
}

// CommitGraphExpireSummary records expired, uncertain, and unapplied split
// commit-graph layer paths.
type CommitGraphExpireSummary struct {
	Removed   []string
	Uncertain string
	Unapplied []string
}

// CommitGraphWriter coordinates shared/exclusive maintenance holds and builds
// or expires commit-graph files.
type CommitGraphWriter interface {
	Locker
	WriteCommitGraphHeld(ctx context.Context, opts CommitGraphWriteOptions, hold gc.MaintenanceHold) (CommitGraphWriteResult, error)
	ExpireCommitGraph(ctx context.Context, opts CommitGraphExpireOptions) (CommitGraphExpireSummary, error)
}

// BitmapUpdateSummary records `.bitmap` file publication and retirement paths.
type BitmapUpdateSummary struct {
	Written    []string
	Rewritten  []string
	Superseded []string
	Removed    []string
}

// MIDXBitmapWriteOptions configures multi-pack-index `.bitmap` sidecar writing.
type MIDXBitmapWriteOptions struct {
	Build             bitmap.WriteOptions
	ScanTargetCommits bool
}

// DefaultMIDXBitmapWriteOptions returns standard [MIDXBitmapWriteOptions].
func DefaultMIDXBitmapWriteOptions() MIDXBitmapWriteOptions {
	return MIDXBitmapWriteOptions{
		Build:             bitmap.DefaultWriteOptions(),
		ScanTargetCommits: true,
	}
}

// MIDXBitmapWriteResult summarizes a published multi-pack-index `.bitmap`
// sidecar.
type MIDXBitmapWriteResult struct {
	Path             string
	Checksum         object.ID
	TargetChecksum   object.ID
	Incremental      bool
	File             *bitmap.File
	Family           *bitmap.Family
	SelectedCommits  []object.ID
	PseudoMergeCount uint32
	Summary          BitmapUpdateSummary
}

// PackBitmapWriteOptions configures single-pack `.bitmap` sidecar writing.
type PackBitmapWriteOptions struct {
	Build             bitmap.WriteOptions
	ScanTargetCommits bool
	ReadReverseIndex  bool
	IgnoreCorruptRev  bool
}

// DefaultPackBitmapWriteOptions returns standard [PackBitmapWriteOptions].
func DefaultPackBitmapWriteOptions() PackBitmapWriteOptions {
	return PackBitmapWriteOptions{
		Build:             bitmap.DefaultWriteOptions(),
		ScanTargetCommits: true,
		ReadReverseIndex:  true,
		IgnoreCorruptRev:  true,
	}
}

// PackBitmapWriteResult summarizes a published single-pack `.bitmap` sidecar.
type PackBitmapWriteResult struct {
	Path             string
	Checksum         object.ID
	TargetChecksum   object.ID
	File             *bitmap.File
	Family           *bitmap.Family
	SelectedCommits  []object.ID
	PseudoMergeCount uint32
	Summary          BitmapUpdateSummary
}

// BitmapWriter coordinates shared/exclusive maintenance holds and writes MIDX
// or single-pack `.bitmap` sidecars.
type BitmapWriter interface {
	Locker
	WriteMIDXBitmapHeld(ctx context.Context, opts MIDXBitmapWriteOptions, hold gc.MaintenanceHold) (MIDXBitmapWriteResult, error)
	WritePackBitmapHeld(ctx context.Context, stem string, opts PackBitmapWriteOptions, hold gc.MaintenanceHold) (PackBitmapWriteResult, error)
	RetireBitmapsHeld(ctx context.Context, keepPaths []string, keepActiveMIDXLayers bool, hold gc.MaintenanceHold) ([]string, error)
	ListPackFileStems(ctx context.Context) ([]string, error)
}

// PackIndexRebuildResult summarizes one rebuilt `<stem>.idx` (and optional
// `<stem>.rev`) from its authoritative `<stem>.pack`.
type PackIndexRebuildResult struct {
	Stem           string
	Checksum       object.ID
	EntryCount     int
	WrittenPaths   []string
	RewrittenPaths []string
}

// PackIndexRebuilder lists `.pack` stems and rebuilds `<stem>.idx` (and
// optional `<stem>.rev`) from authoritative `.pack` files under an exclusive
// maintenance hold.
type PackIndexRebuilder interface {
	ListPackFileStems(ctx context.Context) ([]string, error)
	RebuildPackIndexHeld(ctx context.Context, stem string, writeRev bool, policy object.Validator, hold gc.MaintenanceHold) (PackIndexRebuildResult, error)
}

// RefPeeler resolves annotated tag object IDs to their peeled non-tag target
// during `packed-refs` generation.
type RefPeeler interface {
	Peel(ctx context.Context, id object.ID) (peeled object.ID, isTag bool, err error)
}

// RefPeelerFunc adapts a function to [RefPeeler].
type RefPeelerFunc func(ctx context.Context, id object.ID) (peeled object.ID, isTag bool, err error)

// Peel invokes f(ctx, id), failing with [*object.CapabilityUnavailableError]
// when f is nil; panics on nil ctx.
func (f RefPeelerFunc) Peel(ctx context.Context, id object.ID) (object.ID, bool, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in RefPeelerFunc.Peel is misuse")
	}
	if err := ctx.Err(); err != nil {
		return object.ID{}, false, err
	}
	if f == nil {
		return object.ID{}, false, &object.CapabilityUnavailableError{
			Capability: "maintenance.RefPeeler",
			Subject:    "RefPeelerFunc.Peel",
		}
	}
	return f(ctx, id)
}

// FilesMeasurePackOptions configures read-only loose-reference measurement for
// `packed-refs` auto inquiry.
type FilesMeasurePackOptions struct {
	Include []pattern.Matcher
	Exclude []pattern.Matcher
	Objects object.Checker
}

// DefaultFilesMeasurePackOptions returns standard [FilesMeasurePackOptions].
func DefaultFilesMeasurePackOptions() FilesMeasurePackOptions {
	return FilesMeasurePackOptions{}
}

// FilesPackMeasurement reports loose-reference count, `packed-refs` byte size,
// computed threshold, and auto-due decision.
type FilesPackMeasurement struct {
	PackedBytes   int64
	EligibleLoose int
	Threshold     int
	AutoDue       bool
}

// FilesPackOptions configures `packed-refs` packing and loose-reference
// pruning.
type FilesPackOptions struct {
	Include           []pattern.Matcher
	Exclude           []pattern.Matcher
	Prune             bool
	Peel              RefPeeler
	PeelTraitMatcher  pattern.Matcher
	LooseLockTimeout  opt.Val[time.Duration]
	PackedLockTimeout opt.Val[time.Duration]
}

// DefaultFilesPackOptions returns standard [FilesPackOptions] (`Prune: true`).
func DefaultFilesPackOptions() FilesPackOptions {
	return FilesPackOptions{
		Prune: true,
	}
}

// FilesPackResult summarizes `packed-refs` replacement and per-reference loose
// pruning outcomes.
type FilesPackResult struct {
	PackedReplaced   bool
	PackedRecords    int
	RemovedLoose     []reference.Name
	RetainedLoose    []reference.Name
	UnattemptedLoose []reference.Name
}

// FilesRefPacker measures and packs loose direct references into `packed-refs`.
type FilesRefPacker interface {
	MeasurePackRefs(ctx context.Context, opts FilesMeasurePackOptions) (FilesPackMeasurement, error)
	PackRefs(ctx context.Context, opts FilesPackOptions) (FilesPackResult, error)
}

// ReftableCompactor measures, compacts, and cleans unlisted files in a reftable
// stack.
type ReftableCompactor interface {
	SelectAutoCompaction(ctx context.Context, factor int) (reftable.CompactionSelection, error)
	Compact(ctx context.Context, opts reftable.CompactOptions) (reftable.CompactResult, error)
	CleanUnlisted(ctx context.Context, opts reftable.CleanupOptions) (reftable.CleanupResult, error)
}

// EligibleWorktree describes an unlocked unreachable linked worktree eligible
// for pruning.
type EligibleWorktree struct {
	ID           string
	RegDir       string
	GitDirLink   string
	WorktreePath string
	HasIndex     bool
	IndexModTime time.Time
}

// RetainedWorktree describes a linked worktree retained during prune inquiry
// along with its retention reason.
type RetainedWorktree struct {
	ID           string
	RegDir       string
	GitDirLink   string
	WorktreePath string
	Reason       worktree.PruneRetainKind
	LockReason   string
	HasIndex     bool
	IndexModTime time.Time
	Err          error
}

// NativePruneCandidate describes a worktree registration entry counted toward
// native `worktree-prune` auto thresholds.
type NativePruneCandidate struct {
	ID     string
	RegDir string
	Reason string
	Err    error
}

// WorktreePruneInquiry holds the read-only classification of linked worktree
// registrations.
type WorktreePruneInquiry struct {
	Eligible         []EligibleWorktree
	Retained         []RetainedWorktree
	NativeCandidates []NativePruneCandidate
}

// WorktreePruneInquirer performs read-only worktree prune inquiry without
// creating locks or removing registrations.
type WorktreePruneInquirer interface {
	InquirePrune(ctx context.Context, cutoff time.Time) (WorktreePruneInquiry, error)
}

// CommonReferenceProvider returns the unpartitioned common-directory
// [reference.Store] view when a repository was opened from a linked worktree of
// a bare repository.
type CommonReferenceProvider interface {
	CommonReferences() reference.Store
}

// Target supplies the single-source-of-truth repository or store capabilities
// for maintenance planning, task execution, lost-found writing, and repair.
//
// Construct a Target with [ForRepository] or [ForStores] and optionally attach
// auxiliary capabilities via the `With*` builders.
type Target struct {
	repo          *repository.Repository
	format        object.Format
	repoFmt       object.Format
	implicitHead  reference.Name
	objs          object.Reader
	rawObjs       object.Reader
	refs          reference.Reader
	rawRefs       reference.Reader
	wt            *worktree.Worktree
	worktrees     repository.WorktreeManager
	pruneInquirer WorktreePruneInquirer
	commonTree    filetree.Tree
	objectsTree   filetree.Tree
	commonOpener  func() (filetree.Tree, error)
	objectsOpener func() (filetree.Tree, error)
	rerere        rerere.Store
}

func sameInterface(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// ForRepository constructs a [Target] backed by repo.
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForRepository",
			Option:    "Repository",
			Reason:    "nil *repository.Repository",
		}
	}
	f := repo.Format()
	if !f.Valid() {
		return Target{}, &InvalidOptionsError{
			Operation: "Target.Format",
			Option:    "Repository",
			Reason:    "repository has unset or invalid object format",
		}
	}
	t := Target{
		repo:         repo,
		repoFmt:      f,
		implicitHead: repo.ImplicitHead(),
		objs:         repo.Objects(),
		rawObjs:      repo.RawObjects(),
		refs:         repo.References(),
		rawRefs:      repo.RawReferences(),
	}
	if mgr, err := repo.RequireWorktreeManager("ForRepository"); err == nil {
		t.worktrees = mgr
	}
	if reg, ok := gitdir.RegistryOf(repo); ok && reg != nil {
		lay := reg.Layout()
		if lay.CommonDir != "" {
			t.commonOpener = func() (filetree.Tree, error) {
				return gitdir.OpenCommonTree(repo)
			}
		}
		if lay.ObjectsDir != "" {
			t.objectsOpener = func() (filetree.Tree, error) {
				return gitdir.OpenObjectsTree(repo)
			}
		}
	}
	if _, err := t.Format(); err != nil {
		return Target{}, err
	}
	return t, nil
}

// ForStores constructs a [Target] backed directly by narrow object and
// reference reader capabilities without requiring a [*repository.Repository]
// wrapper. Attach raw stores, worktrees, confined trees, or rerere stores via
// the `With*` value modifiers.
func ForStores(objs object.Reader, refs reference.Reader, format object.Format) (Target, error) {
	t := Target{
		format: format,
		objs:   objs,
		refs:   refs,
	}
	effFmt, err := t.Format()
	if err != nil {
		return Target{}, err
	}
	t.format = effFmt
	return t, nil
}

// WithFormat returns a copy of t declaring format as the expected [object.Format].
func (t Target) WithFormat(format object.Format) Target {
	t.format = format
	return t
}

// WithObjects returns a copy of t reading objects from objs, detaching any
// bound [*repository.Repository] when objs differs from that repository's
// object reader.
func (t Target) WithObjects(objs object.Reader) Target {
	if t.repo != nil && !sameInterface(t.repo.Objects(), objs) {
		if sameInterface(t.rawObjs, t.repo.RawObjects()) {
			t.rawObjs = nil
		}
		t.repo = nil
	}
	t.objs = objs
	return t
}

// WithRawObjects returns a copy of t reading authoritative unwrapped objects
// from rawObjs, detaching any bound [*repository.Repository] when rawObjs
// differs from that repository's raw object reader.
func (t Target) WithRawObjects(rawObjs object.Reader) Target {
	if t.repo != nil && !sameInterface(t.repo.RawObjects(), rawObjs) {
		t.repo = nil
	}
	t.rawObjs = rawObjs
	return t
}

// WithReferences returns a copy of t reading guarded references from refs,
// detaching any bound [*repository.Repository] when refs differs from that
// repository's reference reader.
func (t Target) WithReferences(refs reference.Reader) Target {
	if t.repo != nil && !sameInterface(t.repo.References(), refs) {
		if sameInterface(t.rawRefs, t.repo.RawReferences()) {
			t.rawRefs = nil
		}
		t.repo = nil
	}
	t.refs = refs
	return t
}

// WithRawReferences returns a copy of t reading underlying unguarded references
// from rawRefs, detaching any bound [*repository.Repository] when rawRefs
// differs from that repository's raw reference reader.
func (t Target) WithRawReferences(rawRefs reference.Reader) Target {
	if t.repo != nil && !sameInterface(t.repo.RawReferences(), rawRefs) {
		t.repo = nil
	}
	t.rawRefs = rawRefs
	return t
}

// WithWorktree returns a copy of t targeting wt for worktree-scoped operations
// (such as [RefreshIndex] or promisor-eviction index/operation-state checks).
func (t Target) WithWorktree(wt *worktree.Worktree) Target {
	t.wt = wt
	return t
}

// WithWorktrees returns a copy of t bound to mgr for worktree enumeration,
// reachability protection, history expiry, and [PruneWorktrees], detaching any
// bound [*repository.Repository] when mgr differs from that repository's
// worktree manager.
func (t Target) WithWorktrees(mgr repository.WorktreeManager) Target {
	if t.repo != nil && !sameInterface(t.worktrees, mgr) {
		t.repo = nil
	}
	t.worktrees = mgr
	return t
}

// WithWorktreePruneInquirer returns a copy of t bound to inq for read-only
// `worktree-prune` planning inquiries.
func (t Target) WithWorktreePruneInquirer(inq WorktreePruneInquirer) Target {
	t.pruneInquirer = inq
	return t
}

// WithCommonTree returns a copy of t using tree as the confined common-directory
// [filetree.Tree] for [WriteLostFound] and [UpdateServerInfo], detaching any
// bound [*repository.Repository].
func (t Target) WithCommonTree(tree filetree.Tree) Target {
	t.repo = nil
	t.commonOpener = nil
	t.commonTree = tree
	return t
}

// WithObjectsTree returns a copy of t using tree as the confined object-directory
// [filetree.Tree] for [UpdateServerInfo] when separate from CommonTree,
// detaching any bound [*repository.Repository].
func (t Target) WithObjectsTree(tree filetree.Tree) Target {
	t.repo = nil
	t.objectsOpener = nil
	t.objectsTree = tree
	return t
}

// WithRerere returns a copy of t bound to store for `rerere-gc` inquiry and
// execution.
func (t Target) WithRerere(store rerere.Store) Target {
	t.rerere = store
	return t
}

// Repository returns the underlying [*repository.Repository], or nil when t was
// constructed via [ForStores] or detached via a constituent `With*` override.
func (t Target) Repository() *repository.Repository {
	return t.repo
}

// Objects returns the decorated [object.Reader] of t.
func (t Target) Objects() object.Reader {
	if t.objs != nil {
		return t.objs
	}
	if t.rawObjs != nil {
		return t.rawObjs
	}
	if t.repo != nil {
		return t.repo.Objects()
	}
	return nil
}

// RawObjects returns the unwrapped authoritative [object.Reader] of t (bypassing
// replacement overlays when backed by a [*repository.Repository] or explicit
// `RawObjects`).
func (t Target) RawObjects() object.Reader {
	if t.rawObjs != nil {
		return t.rawObjs
	}
	if t.objs != nil {
		return t.objs
	}
	if t.repo != nil {
		return t.repo.RawObjects()
	}
	return nil
}

// References returns the guarded [reference.Reader] of t.
func (t Target) References() reference.Reader {
	if t.refs != nil {
		return t.refs
	}
	if t.rawRefs != nil {
		return t.rawRefs
	}
	if t.repo != nil {
		return t.repo.References()
	}
	return nil
}

// RawReferences returns the underlying [reference.Reader] of t.
func (t Target) RawReferences() reference.Reader {
	if t.rawRefs != nil {
		return t.rawRefs
	}
	if t.refs != nil {
		if st, ok := reference.UnwrapAs[reference.Store](t.refs); ok && st != nil && reference.ValidatorOf(st) != nil {
			return reference.RawView(st)
		}
		return t.refs
	}
	if t.repo != nil {
		return t.repo.RawReferences()
	}
	return nil
}

// Worktrees returns the attached [repository.WorktreeManager] (or the
// repository's worktree manager when available), or nil when unset.
func (t Target) Worktrees() repository.WorktreeManager {
	if t.worktrees != nil {
		return t.worktrees
	}
	if t.repo != nil {
		if mgr, err := t.repo.RequireWorktreeManager("Target.Worktrees"); err == nil {
			return mgr
		}
	}
	return nil
}

// RerereStore returns the attached [rerere.Store], or nil when unset.
func (t Target) RerereStore() rerere.Store {
	return t.rerere
}

// Format resolves the shared [object.Format] of t, failing if parts disagree or
// no valid format is available.
func (t Target) Format() (object.Format, error) {
	if t.format != object.FormatUnset && !t.format.Valid() {
		return object.FormatUnset, &InvalidOptionsError{
			Operation: "Target.Format",
			Option:    "Format",
			Reason:    "target has invalid object format",
		}
	}
	var repoFmt object.Format
	if t.repo != nil {
		repoFmt = t.repo.Format()
		if !repoFmt.Valid() {
			return object.FormatUnset, &InvalidOptionsError{
				Operation: "Target.Format",
				Option:    "Repository",
				Reason:    "repository has unset or invalid object format",
			}
		}
	}

	discoverObjFmt := func(r object.Reader) object.Format {
		if r == nil {
			return object.FormatUnset
		}
		if f, ok := object.UnwrapAs[object.Formatter](r); ok && f != nil {
			return f.Format()
		}
		return object.FormatUnset
	}
	discoverRefFmt := func(r reference.Reader) object.Format {
		if r == nil {
			return object.FormatUnset
		}
		if f, ok := reference.UnwrapAs[object.Formatter](r); ok && f != nil {
			return f.Format()
		}
		return object.FormatUnset
	}

	// Put repoFmt first when t.repo != nil so Expected in FormatMismatchError
	// matches the repository format when t.format disagrees.
	candidates := [6]object.Format{
		repoFmt,
		t.format,
		discoverObjFmt(t.objs),
		discoverObjFmt(t.rawObjs),
		discoverRefFmt(t.refs),
		discoverRefFmt(t.rawRefs),
	}
	var eff object.Format
	for _, c := range candidates {
		if !c.Valid() {
			continue
		}
		if !eff.Valid() {
			eff = c
		} else if c != eff {
			return object.FormatUnset, &object.FormatMismatchError{
				Expected: eff,
				Actual:   c,
			}
		}
	}
	if !eff.Valid() && t.repoFmt.Valid() {
		eff = t.repoFmt
	}
	if !eff.Valid() {
		return object.FormatUnset, &InvalidOptionsError{
			Operation: "Target.Format",
			Option:    "Target",
			Reason:    "target requires a valid repository, explicit Format, or formatted store",
		}
	}
	return eff, nil
}

func (t Target) validateNotEmpty(op string) (object.Format, error) {
	if t.repo == nil && t.objs == nil && t.rawObjs == nil &&
		t.refs == nil && t.rawRefs == nil &&
		t.wt == nil && t.worktrees == nil && t.pruneInquirer == nil &&
		t.commonTree == nil && t.objectsTree == nil &&
		t.commonOpener == nil && t.objectsOpener == nil && t.rerere == nil {
		return object.FormatUnset, &InvalidOptionsError{
			Operation: op,
			Option:    "Target",
			Reason:    "target repository or capabilities must be provided",
		}
	}
	return t.Format()
}

func (t Target) effectiveImplicitHead() reference.Name {
	if !t.implicitHead.IsZero() {
		return t.implicitHead
	}
	if t.repo != nil {
		return t.repo.ImplicitHead()
	}
	return reference.Name{}
}

func (t Target) hasCommonTree() bool {
	return t.commonTree != nil || t.commonOpener != nil || t.repo != nil
}

func (t Target) resolveWorktreeManager(subject string) (repository.WorktreeManager, error) {
	if t.worktrees != nil {
		return t.worktrees, nil
	}
	if t.repo != nil {
		return t.repo.RequireWorktreeManager(subject)
	}
	return nil, &object.CapabilityUnavailableError{
		Capability: "repository.WorktreeManager",
		Subject:    subject,
	}
}

func (t Target) mainWorktree(ctx context.Context) (*worktree.Worktree, error) {
	if t.worktrees != nil {
		return t.worktrees.MainWorktree(ctx)
	}
	if t.repo != nil {
		return t.repo.Worktree(ctx)
	}
	return nil, nil
}

func (t Target) linkedWorktrees(ctx context.Context) ([]*worktree.Worktree, error) {
	if t.worktrees != nil {
		return t.worktrees.LinkedWorktrees(ctx)
	}
	if t.repo != nil {
		return t.repo.Worktrees(ctx)
	}
	return nil, nil
}

func (t Target) resolveWorktree(ctx context.Context) (*worktree.Worktree, error) {
	if t.wt != nil {
		return t.wt, nil
	}
	if t.worktrees != nil || t.repo != nil {
		if refs := t.References(); refs != nil {
			if pvp, ok := reference.UnwrapAs[partition.PhysicalViewProvider](refs); ok && pvp != nil {
				spec := pvp.PhysicalViewSpec()
				if spec.Private != nil && spec.QualifyPrivate != nil {
					headKey := spec.QualifyPrivate("HEAD")
					linked, err := t.linkedWorktrees(ctx)
					if err != nil {
						return nil, err
					}
					for _, lw := range linked {
						if lw != nil && "worktrees/"+lw.ID()+"/HEAD" == headKey {
							return lw, nil
						}
					}
				}
			}
		}
		return t.mainWorktree(ctx)
	}
	return nil, nil
}

func (t Target) allWorktrees(ctx context.Context) ([]*worktree.Worktree, error) {
	var out []*worktree.Worktree
	addUnique := func(wt *worktree.Worktree) {
		if wt == nil || slices.Contains(out, wt) {
			return
		}
		out = append(out, wt)
	}
	addUnique(t.wt)
	if t.worktrees != nil {
		mainWT, err := t.worktrees.MainWorktree(ctx)
		if err != nil {
			return nil, err
		}
		addUnique(mainWT)
		linked, err := t.worktrees.LinkedWorktrees(ctx)
		if err != nil {
			return nil, err
		}
		for _, lw := range linked {
			addUnique(lw)
		}
	} else if t.repo != nil {
		mainWT, err := t.repo.Worktree(ctx)
		if err != nil {
			return nil, err
		}
		addUnique(mainWT)
		linked, err := t.repo.Worktrees(ctx)
		if err != nil {
			return nil, err
		}
		for _, lw := range linked {
			addUnique(lw)
		}
	}
	return out, nil
}

func (t Target) rootSource() (gc.RootSource, error) {
	if t.repo != nil && t.wt == nil {
		return t.repo.RootSource(), nil
	}
	fmtVal, err := t.Format()
	if err != nil {
		return nil, err
	}
	return gc.RootSourceFunc(func(ctx context.Context) ([]object.ID, error) {
		var ids []object.ID
		if t.repo != nil {
			repoIDs, rErr := t.repo.RootSource().Roots(ctx)
			if rErr != nil {
				return nil, rErr
			}
			ids = append(ids, repoIDs...)
		} else {
			rawRefs := t.RawReferences()
			if rawRefs == nil {
				rawRefs = t.References()
			}
			if rawRefs != nil {
				refSrc, rErr := resolveReferenceSource(fmtVal, rawRefs, false, "RootSource")
				if rErr != nil {
					return nil, rErr
				}
				headName := reference.MustNewName("HEAD")
				if t.wt != nil && !t.wt.HeadRef().IsZero() {
					headName = t.wt.HeadRef()
				} else if imp := t.effectiveImplicitHead(); !imp.IsZero() {
					headName = imp
				}
				refIDs, rErr := reflog.CollectViewRoots(ctx, fmtVal, refSrc, headName)
				if rErr != nil {
					return nil, rErr
				}
				ids = append(ids, refIDs...)
			}
		}
		wts, wErr := t.allWorktrees(ctx)
		if wErr != nil {
			return nil, wErr
		}
		for _, wt := range wts {
			wtIDs, rErr := wt.ReachabilityRoots(ctx)
			if rErr != nil {
				return nil, rErr
			}
			ids = append(ids, wtIDs...)
			if t.repo == nil {
				if wtRefs := wt.References(); wtRefs != nil {
					vIDs, vErr := reflog.CollectViewRoots(ctx, fmtVal, wtRefs, wt.HeadRef())
					if vErr != nil {
						return nil, vErr
					}
					ids = append(ids, vIDs...)
				}
			}
		}
		return object.NormalizeIDSet(ids), nil
	}), nil
}

func (t Target) openCommonTree() (filetree.Tree, bool, error) {
	if t.commonTree != nil {
		return t.commonTree, false, nil
	}
	if t.commonOpener != nil {
		opened, err := t.commonOpener()
		if err != nil {
			return nil, false, err
		}
		return opened, true, nil
	}
	if t.repo != nil {
		opened, err := gitdir.OpenCommonTree(t.repo)
		if err != nil {
			return nil, false, err
		}
		return opened, true, nil
	}
	return nil, false, &InvalidOptionsError{
		Operation: "openCommonTree",
		Option:    "CommonTree",
		Reason:    "common directory tree requires Target.WithCommonTree or a Repository with a common directory",
	}
}

func (t Target) updateServerInfo(ctx context.Context, force bool) (ServerInfoReport, error) {
	if t.repo != nil {
		rep, err := gitdir.UpdateRepositoryServerInfo(ctx, t.repo, gitdir.ServerInfoOptions{Force: force})
		return fromGitdirServerInfoReport(rep), err
	}
	effFmt, err := t.Format()
	if err != nil {
		return ServerInfoReport{}, err
	}
	commonTree, closeCommon, err := t.openCommonTree()
	if err != nil {
		return ServerInfoReport{}, err
	}
	if closeCommon {
		defer func() { _ = commonTree.Close() }()
	}
	objTree := t.objectsTree
	if objTree == nil && t.objectsOpener != nil {
		openedObj, oErr := t.objectsOpener()
		if oErr != nil {
			return ServerInfoReport{}, oErr
		}
		defer func() { _ = openedObj.Close() }()
		objTree = openedObj
	}
	if objTree == nil {
		objTree = commonTree
	}
	refSrc, err := resolveReferenceSource(effFmt, t.References(), true, "UpdateServerInfo")
	if err != nil {
		return ServerInfoReport{}, err
	}
	packs := resolveGitdirPackInventory(t)
	rep, err := gitdir.UpdateServerInfo(
		ctx,
		refSrc,
		t.RawObjects(),
		packs,
		commonTree,
		objTree,
		gitdir.ServerInfoOptions{Force: force},
	)
	return fromGitdirServerInfoReport(rep), err
}

func fromGitdirServerInfoReport(r gitdir.ServerInfoReport) ServerInfoReport {
	return ServerInfoReport{
		Written:     slices.Clone(r.Written),
		Unchanged:   slices.Clone(r.Unchanged),
		Removed:     slices.Clone(r.Removed),
		Completed:   slices.Clone(r.Completed),
		Failed:      r.Failed,
		Uncertain:   slices.Clone(r.Uncertain),
		Unattempted: slices.Clone(r.Unattempted),
	}
}

func resolveGitdirPackInventory(t Target) gitdir.PackInventory {
	raw := t.RawObjects()
	objs := t.Objects()
	adaptInspector := func(insp PackInspector) gitdir.PackInventory {
		return gitdir.PackInventoryFunc(func(ctx context.Context) ([]string, error) {
			items, err := insp.InspectPackInventory(ctx, false)
			if err != nil {
				return nil, err
			}
			var names []string
			for _, e := range items {
				if e.Local {
					names = append(names, e.Candidate.Stem+".pack")
				}
			}
			return names, nil
		})
	}
	if insp, err := unwrapObjectCap[PackInspector](t, "maintenance.PackInspector", "UpdateServerInfo"); err == nil && insp != nil {
		return adaptInspector(insp)
	}
	if raw != nil {
		if pi, ok := object.UnwrapAs[gitdir.PackInventory](raw); ok && pi != nil {
			return pi
		}
	}
	if objs != nil {
		if pi, ok := object.UnwrapAs[gitdir.PackInventory](objs); ok && pi != nil {
			return pi
		}
	}
	return nil
}

type readOnlyRefSource struct {
	fmt     object.Format
	reader  reference.Reader
	scanner reference.Scanner
}

func (s readOnlyRefSource) Format() object.Format {
	return s.fmt
}

func (s readOnlyRefSource) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.reader.Lookup(ctx, name)
}

func (s readOnlyRefSource) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.scanner.Each(ctx, prefix, fn)
}

func (s readOnlyRefSource) InterceptedCapabilities() []any {
	return []any{s.reader}
}

func (s readOnlyRefSource) UnwrapDecorator() any {
	return s.reader
}

func resolveReferenceSource(fmtVal object.Format, r reference.Reader, preferDirect bool, subject string) (reference.Source, error) {
	if r == nil {
		return nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Source",
			Subject:    subject,
		}
	}
	if preferDirect {
		if src, ok := r.(reference.Source); ok && src != nil {
			return src, nil
		}
	}
	if src, ok := reference.UnwrapAs[reference.Source](r); ok && src != nil {
		if !preferDirect {
			return src, nil
		}
		// Preserve outer Lookup decorator while delegating Scan/Format when r wraps a Source.
		return readOnlyRefSource{fmt: fmtVal, reader: r, scanner: src}, nil
	}
	sc, ok := reference.UnwrapAs[reference.Scanner](r)
	if !ok || sc == nil {
		return nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Scanner",
			Subject:    subject,
		}
	}
	return readOnlyRefSource{fmt: fmtVal, reader: r, scanner: sc}, nil
}

type readerObjectChecker struct {
	r object.Reader
}

func (c readerObjectChecker) Has(ctx context.Context, id object.ID) (bool, error) {
	return objectHas(ctx, c.r, id)
}

func objectHas(ctx context.Context, r object.Reader, id object.ID) (bool, error) {
	if r == nil {
		return false, nil
	}
	if chk, ok := object.UnwrapAs[object.Checker](r); ok && chk != nil {
		return chk.Has(ctx, id)
	}
	obj, err := r.Object(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return obj != nil, nil
}

func checkerForReader(r object.Reader) object.Checker {
	if r == nil {
		return nil
	}
	if chk, ok := object.UnwrapAs[object.Checker](r); ok && chk != nil {
		return chk
	}
	return readerObjectChecker{r: r}
}

type rawGitdirPackMeasurer interface {
	MeasurePacks(ctx context.Context) (gitdir.PackMeasurement, error)
}

type gitdirPackMeasurerAdapter struct {
	s rawGitdirPackMeasurer
}

func (a gitdirPackMeasurerAdapter) MeasurePacks(ctx context.Context) (PackMeasurement, error) {
	m, err := a.s.MeasurePacks(ctx)
	return PackMeasurement{
		Count:     m.Count,
		PackNames: slices.Clone(m.PackNames),
	}, err
}

type rawGitdirUncoveredMeasurer interface {
	MeasureUncoveredSources(ctx context.Context) ([]gitdir.UncoveredSourceMeasurement, error)
}

type gitdirUncoveredMeasurerAdapter struct {
	s rawGitdirUncoveredMeasurer
}

func (a gitdirUncoveredMeasurerAdapter) MeasureUncoveredSources(ctx context.Context) ([]UncoveredSourceMeasurement, error) {
	raw, err := a.s.MeasureUncoveredSources(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]UncoveredSourceMeasurement, len(raw))
	for i, src := range raw {
		out[i] = UncoveredSourceMeasurement{
			SourceDir: src.SourceDir,
			Local:     src.Local,
			Measurement: UncoveredDirMeasurement{
				Count:              src.Measurement.Count,
				UncoveredPackNames: slices.Clone(src.Measurement.UncoveredPackNames),
				MIDXIdentity:       src.Measurement.MIDXIdentity,
				FallbackReason:     src.Measurement.FallbackReason,
			},
		}
	}
	return out, nil
}

type rawGitdirPackInspector interface {
	InspectPackInventory(ctx context.Context, includeAlternates bool) ([]gitdir.PackInventoryEntry, error)
}

type gitdirPackInspectorAdapter struct {
	s rawGitdirPackInspector
}

func (a gitdirPackInspectorAdapter) InspectPackInventory(ctx context.Context, includeAlternates bool) ([]PackInventoryEntry, error) {
	raw, err := a.s.InspectPackInventory(ctx, includeAlternates)
	if err != nil {
		return nil, err
	}
	out := make([]PackInventoryEntry, len(raw))
	for i, item := range raw {
		out[i] = PackInventoryEntry{
			SourceDir:    item.SourceDir,
			Local:        item.Local,
			Candidate:    item.Candidate,
			PromisorRefs: slices.Clone(item.PromisorRefs),
		}
	}
	return out, nil
}

type rawGitdirCommitGraphWriter interface {
	Locker
	WriteCommitGraphHeld(ctx context.Context, opts objcommitgraph.WriteOptions, hold gc.MaintenanceHold) (objcommitgraph.WriteResult, error)
	ExpireCommitGraph(ctx context.Context, opts objcommitgraph.ExpireOptions) (objcommitgraph.ExpireSummary, error)
}

type gitdirCommitGraphWriterAdapter struct {
	s rawGitdirCommitGraphWriter
}

func toObjCommitGraphWriteOptions(o CommitGraphWriteOptions) objcommitgraph.WriteOptions {
	return objcommitgraph.WriteOptions{
		Selection:             o.Selection,
		Commits:               slices.Clone(o.Commits),
		PackIndexes:           slices.Clone(o.PackIndexes),
		Append:                o.Append,
		OrderByInput:          o.OrderByInput,
		Split:                 o.Split,
		SizeMultiple:          o.SizeMultiple,
		MaxCommits:            o.MaxCommits,
		ChangedPaths:          o.ChangedPaths,
		BloomHashVersion:      o.BloomHashVersion,
		BloomNumHashes:        o.BloomNumHashes,
		BloomBitsPerEntry:     o.BloomBitsPerEntry,
		MaxNewFilters:         o.MaxNewFilters,
		DisableGenerationData: o.DisableGenerationData,
		IgnoreExisting:        o.IgnoreExisting,
	}
}

func (a gitdirCommitGraphWriterAdapter) HoldMaintenance(ctx context.Context, mode gc.MaintenanceLockMode, waitBound time.Duration, action func(ctx context.Context, hold gc.MaintenanceHold) error) error {
	return a.s.HoldMaintenance(ctx, mode, waitBound, action)
}

func (a gitdirCommitGraphWriterAdapter) WriteCommitGraphHeld(ctx context.Context, opts CommitGraphWriteOptions, hold gc.MaintenanceHold) (CommitGraphWriteResult, error) {
	res, err := a.s.WriteCommitGraphHeld(ctx, toObjCommitGraphWriteOptions(opts), hold)
	return CommitGraphWriteResult{
		NoOp:           res.NoOp,
		ShallowNoOp:    res.ShallowNoOp,
		EmptyNoOp:      res.EmptyNoOp,
		File:           res.File,
		Chain:          res.Chain,
		CoveredCommits: slices.Clone(res.CoveredCommits),
		Summary: CommitGraphUpdateSummary{
			Written:       slices.Clone(res.Summary.Written),
			Touched:       slices.Clone(res.Summary.Touched),
			LeftForExpiry: slices.Clone(res.Summary.LeftForExpiry),
			Removed:       slices.Clone(res.Summary.Removed),
		},
	}, err
}

func (a gitdirCommitGraphWriterAdapter) ExpireCommitGraph(ctx context.Context, opts CommitGraphExpireOptions) (CommitGraphExpireSummary, error) {
	sum, err := a.s.ExpireCommitGraph(ctx, objcommitgraph.ExpireOptions{
		ExpireBefore: opts.ExpireBefore,
	})
	return CommitGraphExpireSummary{
		Removed:   slices.Clone(sum.Removed),
		Uncertain: sum.Uncertain,
		Unapplied: slices.Clone(sum.Unapplied),
	}, err
}

type rawGitdirBitmapWriter interface {
	Locker
	WriteMIDXBitmapHeld(ctx context.Context, opts objmidx.BitmapWriteOptions, hold gc.MaintenanceHold) (objmidx.BitmapWriteResult, error)
	WritePackBitmapHeld(ctx context.Context, stem string, opts objpack.BitmapWriteOptions, hold gc.MaintenanceHold) (objpack.BitmapWriteResult, error)
	RetireBitmapsHeld(ctx context.Context, keepPaths []string, keepActiveMIDXLayers bool, hold gc.MaintenanceHold) ([]string, error)
	ListPackFileStems(ctx context.Context) ([]string, error)
}

type gitdirBitmapWriterAdapter struct {
	s rawGitdirBitmapWriter
}

func (a gitdirBitmapWriterAdapter) HoldMaintenance(ctx context.Context, mode gc.MaintenanceLockMode, waitBound time.Duration, action func(ctx context.Context, hold gc.MaintenanceHold) error) error {
	return a.s.HoldMaintenance(ctx, mode, waitBound, action)
}

func (a gitdirBitmapWriterAdapter) WriteMIDXBitmapHeld(ctx context.Context, opts MIDXBitmapWriteOptions, hold gc.MaintenanceHold) (MIDXBitmapWriteResult, error) {
	res, err := a.s.WriteMIDXBitmapHeld(ctx, objmidx.BitmapWriteOptions{
		Build:             opts.Build,
		ScanTargetCommits: opts.ScanTargetCommits,
	}, hold)
	return MIDXBitmapWriteResult{
		Path:             res.Path,
		Checksum:         res.Checksum,
		TargetChecksum:   res.TargetChecksum,
		Incremental:      res.Incremental,
		File:             res.File,
		Family:           res.Family,
		SelectedCommits:  slices.Clone(res.SelectedCommits),
		PseudoMergeCount: res.PseudoMergeCount,
		Summary: BitmapUpdateSummary{
			Written:    slices.Clone(res.Summary.Written),
			Rewritten:  slices.Clone(res.Summary.Rewritten),
			Superseded: slices.Clone(res.Summary.Superseded),
			Removed:    slices.Clone(res.Summary.Removed),
		},
	}, err
}

func (a gitdirBitmapWriterAdapter) WritePackBitmapHeld(ctx context.Context, stem string, opts PackBitmapWriteOptions, hold gc.MaintenanceHold) (PackBitmapWriteResult, error) {
	res, err := a.s.WritePackBitmapHeld(ctx, stem, objpack.BitmapWriteOptions{
		Build:             opts.Build,
		ScanTargetCommits: opts.ScanTargetCommits,
		ReadReverseIndex:  opts.ReadReverseIndex,
		IgnoreCorruptRev:  opts.IgnoreCorruptRev,
	}, hold)
	return PackBitmapWriteResult{
		Path:             res.Path,
		Checksum:         res.Checksum,
		TargetChecksum:   res.TargetChecksum,
		File:             res.File,
		Family:           res.Family,
		SelectedCommits:  slices.Clone(res.SelectedCommits),
		PseudoMergeCount: res.PseudoMergeCount,
		Summary: BitmapUpdateSummary{
			Written:    slices.Clone(res.Summary.Written),
			Rewritten:  slices.Clone(res.Summary.Rewritten),
			Superseded: slices.Clone(res.Summary.Superseded),
			Removed:    slices.Clone(res.Summary.Removed),
		},
	}, err
}

func (a gitdirBitmapWriterAdapter) RetireBitmapsHeld(ctx context.Context, keepPaths []string, keepActiveMIDXLayers bool, hold gc.MaintenanceHold) ([]string, error) {
	return a.s.RetireBitmapsHeld(ctx, keepPaths, keepActiveMIDXLayers, hold)
}

func (a gitdirBitmapWriterAdapter) ListPackFileStems(ctx context.Context) ([]string, error) {
	return a.s.ListPackFileStems(ctx)
}

type rawGitdirPackIndexRebuilder interface {
	ListPackFileStems(ctx context.Context) ([]string, error)
	RebuildPackIndexHeld(ctx context.Context, stem string, writeRev bool, policy object.Validator, hold gc.MaintenanceHold) (gitdir.PackIndexRebuildResult, error)
}

type gitdirPackIndexRebuilderAdapter struct {
	s rawGitdirPackIndexRebuilder
}

func (a gitdirPackIndexRebuilderAdapter) ListPackFileStems(ctx context.Context) ([]string, error) {
	return a.s.ListPackFileStems(ctx)
}

func (a gitdirPackIndexRebuilderAdapter) RebuildPackIndexHeld(ctx context.Context, stem string, writeRev bool, policy object.Validator, hold gc.MaintenanceHold) (PackIndexRebuildResult, error) {
	res, err := a.s.RebuildPackIndexHeld(ctx, stem, writeRev, policy, hold)
	return PackIndexRebuildResult{
		Stem:           res.Stem,
		Checksum:       res.Checksum,
		EntryCount:     res.EntryCount,
		WrittenPaths:   slices.Clone(res.WrittenPaths),
		RewrittenPaths: slices.Clone(res.RewrittenPaths),
	}, err
}

func adaptRawGitdirObjectCap[C any](r object.Reader) (C, bool) {
	var zero C
	if r == nil {
		return zero, false
	}
	switch any((*C)(nil)).(type) {
	case *PackMeasurer:
		if m, ok := object.UnwrapAs[rawGitdirPackMeasurer](r); ok && m != nil {
			return any(gitdirPackMeasurerAdapter{s: m}).(C), true
		}
	case *UncoveredMeasurer:
		if m, ok := object.UnwrapAs[rawGitdirUncoveredMeasurer](r); ok && m != nil {
			return any(gitdirUncoveredMeasurerAdapter{s: m}).(C), true
		}
	case *PackInspector:
		if insp, ok := object.UnwrapAs[rawGitdirPackInspector](r); ok && insp != nil {
			return any(gitdirPackInspectorAdapter{s: insp}).(C), true
		}
	case *CommitGraphWriter:
		if w, ok := object.UnwrapAs[rawGitdirCommitGraphWriter](r); ok && w != nil {
			return any(gitdirCommitGraphWriterAdapter{s: w}).(C), true
		}
	case *BitmapWriter:
		if w, ok := object.UnwrapAs[rawGitdirBitmapWriter](r); ok && w != nil {
			return any(gitdirBitmapWriterAdapter{s: w}).(C), true
		}
	case *PackIndexRebuilder:
		if rb, ok := object.UnwrapAs[rawGitdirPackIndexRebuilder](r); ok && rb != nil {
			return any(gitdirPackIndexRebuilderAdapter{s: rb}).(C), true
		}
	}
	return zero, false
}

func unwrapObjectCap[C any](t Target, capName, subject string) (C, error) {
	var zero C
	raw := t.RawObjects()
	objs := t.Objects()
	if raw == nil && objs == nil {
		return zero, &object.CapabilityUnavailableError{
			Capability: capName,
			Subject:    subject,
		}
	}
	if raw != nil {
		if c, ok := object.UnwrapAs[C](raw); ok {
			return c, nil
		}
	}
	if objs != nil {
		if c, ok := object.UnwrapAs[C](objs); ok {
			return c, nil
		}
	}
	if c, ok := adaptRawGitdirObjectCap[C](raw); ok {
		return c, nil
	}
	if c, ok := adaptRawGitdirObjectCap[C](objs); ok {
		return c, nil
	}
	return zero, &object.CapabilityUnavailableError{
		Capability: capName,
		Subject:    subject,
	}
}

type rawGitdirFilesPacker interface {
	MeasurePackRefs(ctx context.Context, opts reffiles.MeasurePackOptions) (reffiles.PackMeasurement, error)
	PackRefs(ctx context.Context, opts reffiles.PackOptions) (reffiles.PackResult, error)
}

type filesRefPackerAdapter struct {
	p rawGitdirFilesPacker
}

func (a filesRefPackerAdapter) MeasurePackRefs(ctx context.Context, opts FilesMeasurePackOptions) (FilesPackMeasurement, error) {
	m, err := a.p.MeasurePackRefs(ctx, reffiles.MeasurePackOptions{
		Include: slices.Clone(opts.Include),
		Exclude: slices.Clone(opts.Exclude),
		Objects: opts.Objects,
	})
	return FilesPackMeasurement{
		PackedBytes:   m.PackedBytes,
		EligibleLoose: m.EligibleLoose,
		Threshold:     m.Threshold,
		AutoDue:       m.AutoDue,
	}, err
}

func (a filesRefPackerAdapter) PackRefs(ctx context.Context, opts FilesPackOptions) (FilesPackResult, error) {
	var peeler reffiles.Peeler
	if opts.Peel != nil {
		if fn, ok := opts.Peel.(RefPeelerFunc); !ok || fn != nil {
			peeler = reffiles.PeelerFunc(func(pCtx context.Context, id object.ID) (object.ID, bool, error) {
				return opts.Peel.Peel(pCtx, id)
			})
		}
	}
	res, err := a.p.PackRefs(ctx, reffiles.PackOptions{
		Include:           slices.Clone(opts.Include),
		Exclude:           slices.Clone(opts.Exclude),
		Prune:             opts.Prune,
		Peel:              peeler,
		PeelTraitMatcher:  opts.PeelTraitMatcher,
		LooseLockTimeout:  opts.LooseLockTimeout,
		PackedLockTimeout: opts.PackedLockTimeout,
	})
	return FilesPackResult{
		PackedReplaced:   res.PackedReplaced,
		PackedRecords:    res.PackedRecords,
		RemovedLoose:     slices.Clone(res.RemovedLoose),
		RetainedLoose:    slices.Clone(res.RetainedLoose),
		UnattemptedLoose: slices.Clone(res.UnattemptedLoose),
	}, err
}

func unwrapFilesRefPacker(t Target) (FilesRefPacker, bool) {
	raw := t.RawReferences()
	refs := t.References()
	if raw != nil {
		if fp, ok := reference.UnwrapAs[FilesRefPacker](raw); ok && fp != nil {
			return fp, true
		}
	}
	if refs != nil {
		if fp, ok := reference.UnwrapAs[FilesRefPacker](refs); ok && fp != nil {
			return fp, true
		}
	}
	if raw != nil {
		if rfp, ok := reference.UnwrapAs[rawGitdirFilesPacker](raw); ok && rfp != nil {
			return filesRefPackerAdapter{p: rfp}, true
		}
	}
	if refs != nil {
		if rfp, ok := reference.UnwrapAs[rawGitdirFilesPacker](refs); ok && rfp != nil {
			return filesRefPackerAdapter{p: rfp}, true
		}
	}
	return nil, false
}

func unwrapReftableCompactor(t Target) (ReftableCompactor, bool) {
	if raw := t.RawReferences(); raw != nil {
		if rc, ok := reference.UnwrapAs[ReftableCompactor](raw); ok && rc != nil {
			return rc, true
		}
	}
	if refs := t.References(); refs != nil {
		if rc, ok := reference.UnwrapAs[ReftableCompactor](refs); ok && rc != nil {
			return rc, true
		}
	}
	return nil, false
}

type rawGitdirPruneInquirer interface {
	InquirePrune(ctx context.Context, cutoff time.Time) (gitdir.PruneInquiry, error)
}

type gitdirPruneInquirerAdapter struct {
	r rawGitdirPruneInquirer
}

func (a gitdirPruneInquirerAdapter) InquirePrune(ctx context.Context, cutoff time.Time) (WorktreePruneInquiry, error) {
	inq, err := a.r.InquirePrune(ctx, cutoff)
	if err != nil {
		return WorktreePruneInquiry{}, err
	}
	eligible := make([]EligibleWorktree, len(inq.Eligible))
	for i, e := range inq.Eligible {
		eligible[i] = EligibleWorktree{
			ID:           e.ID,
			RegDir:       e.RegDir,
			GitDirLink:   e.GitDirLink,
			WorktreePath: e.WorktreePath,
			HasIndex:     e.HasIndex,
			IndexModTime: e.IndexModTime,
		}
	}
	retained := make([]RetainedWorktree, len(inq.Retained))
	for i, r := range inq.Retained {
		retained[i] = RetainedWorktree{
			ID:           r.ID,
			RegDir:       r.RegDir,
			GitDirLink:   r.GitDirLink,
			WorktreePath: r.WorktreePath,
			Reason:       r.Reason,
			LockReason:   r.LockReason,
			HasIndex:     r.HasIndex,
			IndexModTime: r.IndexModTime,
			Err:          r.Err,
		}
	}
	native := make([]NativePruneCandidate, len(inq.NativeCandidates))
	for i, n := range inq.NativeCandidates {
		native[i] = NativePruneCandidate{
			ID:     n.ID,
			RegDir: n.RegDir,
			Reason: n.Reason,
			Err:    n.Err,
		}
	}
	return WorktreePruneInquiry{
		Eligible:         eligible,
		Retained:         retained,
		NativeCandidates: native,
	}, nil
}

func resolveWorktreePruneInquirer(target Target, subject string) (WorktreePruneInquirer, error) {
	if target.pruneInquirer != nil {
		return target.pruneInquirer, nil
	}
	if target.worktrees != nil {
		if inq, ok := object.UnwrapAs[WorktreePruneInquirer](target.worktrees); ok && inq != nil {
			return inq, nil
		}
		if rawInq, ok := object.UnwrapAs[rawGitdirPruneInquirer](target.worktrees); ok && rawInq != nil {
			return gitdirPruneInquirerAdapter{r: rawInq}, nil
		}
	}
	if target.repo != nil {
		reg, err := target.repo.RequireRegistry(subject)
		if err != nil {
			return nil, err
		}
		if inq, ok := object.UnwrapAs[WorktreePruneInquirer](reg); ok && inq != nil {
			return inq, nil
		}
		if rawInq, ok := object.UnwrapAs[rawGitdirPruneInquirer](reg); ok && rawInq != nil {
			return gitdirPruneInquirerAdapter{r: rawInq}, nil
		}
	}
	return nil, &object.CapabilityUnavailableError{
		Capability: "maintenance.WorktreePruneInquirer",
		Subject:    subject,
	}
}
