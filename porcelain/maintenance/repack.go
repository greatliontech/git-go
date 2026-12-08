package maintenance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/pack/island"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/worktree"
)

const minClampedPackSize uint64 = 1 << 20 // 1 MiB

// RewriteMode selects the pack rewrite scheme for [Repack].
type RewriteMode uint8

const (
	// RewriteModeLooseIntoOne packs loose objects into a single new pack.
	RewriteModeLooseIntoOne RewriteMode = iota
	// RewriteModeAllIntoOne repacks all eligible objects into a single pack.
	RewriteModeAllIntoOne
	// RewriteModeGeometric merges packs violating the geometric progression factor.
	RewriteModeGeometric
	// RewriteModeMIDXBatch repacks a bounded batch of multi-pack-index packs.
	RewriteModeMIDXBatch
)

// Valid reports whether m is a defined [RewriteMode].
func (m RewriteMode) Valid() bool {
	return m <= RewriteModeMIDXBatch
}

// String returns the canonical name of m.
func (m RewriteMode) String() string {
	switch m {
	case RewriteModeLooseIntoOne:
		return "loose-into-one"
	case RewriteModeAllIntoOne:
		return "all-into-one"
	case RewriteModeGeometric:
		return "geometric"
	case RewriteModeMIDXBatch:
		return "midx-batch"
	default:
		return fmt.Sprintf("RewriteMode(%d)", uint8(m))
	}
}

// WriteMIDXMode selects whether and how a repack writes a multi-pack-index.
type WriteMIDXMode uint8

const (
	// WriteMIDXNone disables writing a multi-pack-index during repack.
	WriteMIDXNone WriteMIDXMode = iota
	// WriteMIDXSingle writes a single consolidated multi-pack-index.
	WriteMIDXSingle
	// WriteMIDXIncremental appends or compacts an incremental multi-pack-index chain.
	WriteMIDXIncremental
)

// Valid reports whether m is a defined [WriteMIDXMode].
func (m WriteMIDXMode) Valid() bool {
	return m <= WriteMIDXIncremental
}

// KeepPackMode selects per-round pack-size / largest-pack exclusion behavior on
// [Repack] and [GC].
type KeepPackMode uint8

const (
	// KeepPackDefault applies the configured pack-size exclusion threshold.
	KeepPackDefault KeepPackMode = iota
	// KeepPackLargest excludes the single largest non-cruft pack when auto pack limits allow.
	KeepPackLargest
	// KeepPackDisableThreshold disables size-threshold pack exclusions.
	KeepPackDisableThreshold
)

// Valid reports whether m is a defined [KeepPackMode].
func (m KeepPackMode) Valid() bool {
	return m <= KeepPackDisableThreshold
}

// RecentObjectsSource enumerates extra object IDs treated as keep roots during
// object-removal or loosen-unreachable rounds.
type RecentObjectsSource interface {
	RecentObjects(ctx context.Context) ([]object.ID, error)
}

// RecentObjectsSourceFunc adapts a function to [RecentObjectsSource].
type RecentObjectsSourceFunc func(ctx context.Context) ([]object.ID, error)

// RecentObjects invokes f(ctx), failing with [*object.CapabilityUnavailableError]
// when f is nil.
func (f RecentObjectsSourceFunc) RecentObjects(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in RecentObjectsSourceFunc.RecentObjects is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "maintenance.RecentObjectsSource",
			Subject:    "RecentObjectsSourceFunc.RecentObjects",
		}
	}
	return f(ctx)
}

// TaskRecord captures the structured outcome of one executed maintenance task
// or constituent substep.
type TaskRecord struct {
	Task        TaskName
	Phase       Phase
	Unchanged   bool
	Skipped     bool
	HookRefusal *HookRefusedError
	Reason      string
	Notices     []string

	CreatedObjects  []object.ID
	RemovedObjects  []object.ID
	RetainedObjects []object.ID
	Protected       []object.ID
	LoosenedObjects []object.ID

	WrittenPacks  []string
	RetiredPacks  []string
	RetainedPacks []string
	ExportedPacks []string
	ExcludedPacks []string

	WrittenFiles    []string
	RewrittenFiles  []string
	SupersededFiles []string
	RemovedFiles    []string
	RetainedFiles   []string

	Substeps []TaskRecord

	RoundResult         *repack.RemovalRoundResult
	MIDXResult          *midx.CandidateWriteResult
	MIDXExpireResult    *repack.MIDXExpireResult
	MIDXRepackResult    *repack.MIDXRepackResult
	MIDXVerifyReport    *object.VerifyReport
	CommitGraphResult   *CommitGraphWriteResult
	CommitGraphExpire   *CommitGraphExpireSummary
	PackBitmapResult    *PackBitmapWriteResult
	MIDXBitmapResult    *MIDXBitmapWriteResult
	PackRefsResult      *FilesPackResult
	ReftableCompact     *reftable.CompactResult
	ReftableCleanup     *reftable.CleanupResult
	HistoryResults      map[reference.Name]reflog.Result
	WorktreePruneResult *worktree.PruneResult
	RefreshResult       *worktree.RefreshReport
	RerereExpireResult  *rerere.ExpireResult
	PrefetchResult      *remote.PrefetchResult
	ServerInfoResult    *ServerInfoReport
	PromisorDryRunIDs   []object.ID
}

// PackWriterSettings groups typed pack-writer and cruft-pack-writer controls.
type PackWriterSettings struct {
	Window              int
	Depth               int
	Threads             int
	CompressionLevel    int
	NameHashVersion     int
	SearchSize          int64
	WindowMemory        int64
	MaxPackSize         uint64
	DisableReuseDeltas  bool
	DisableReuseObjects bool
	DisableOFSDelta     bool
	PathWalk            bool
	UseDeltaIslands     bool
	IslandRules         []island.Rule
	IslandMarks         map[object.ID][]string
	CoreIsland          opt.Val[string]
	RegexCompiler       regex.Compiler
	WriteReverseIndex   bool

	CruftWindow       int
	CruftDepth        int
	CruftThreads      int
	CruftWindowMemory int64
}

// DefaultPackWriterSettings returns standard [PackWriterSettings] (`Window: 10`,
// `Depth: 50`, `Threads: 1`, `NameHashVersion: 1`, `WriteReverseIndex: true`).
func DefaultPackWriterSettings() PackWriterSettings {
	dw := pack.DefaultWriteOptions()
	return PackWriterSettings{
		Window:            dw.Window,
		Depth:             dw.Depth,
		Threads:           dw.Threads,
		CompressionLevel:  dw.CompressionLevel,
		NameHashVersion:   1,
		SearchSize:        dw.SearchSize,
		WriteReverseIndex: true,
	}
}

// RepackConfig holds `repack`-specific controls shared by standalone
// [RepackOptions] and [RunOptions].
type RepackConfig struct {
	Mode                   RewriteMode
	GeometricFactor        int
	MIDXBudgetBytes        uint64
	RetireRedundant        bool
	CruftPacks             bool
	CruftExpire            gitdate.ExpiryCutoff
	MaxCruftSize           uint64
	CombineCruftBelowBytes uint64
	ExpireToPrefix         string
	LoosenUnreachable      bool
	LoosenExpire           gitdate.ExpiryCutoff
	KeepUnreachable        bool
	PackLooseUnreachable   bool
	LocalOnly              bool

	ExcludedPacks    []string
	KeepPackMode     KeepPackMode
	BigPackThreshold uint64

	CopyKeptObjects       bool
	WriteMIDX             WriteMIDXMode
	MIDXIncludeCruft      bool
	MIDXSplitFactor       int
	MIDXNewLayerThreshold int

	WriteBitmaps  bool
	BitmapOptions bitmap.WriteOptions

	Filter              revision.ObjectFilter
	SparsePatternParser pattern.PathPatternParser
	FilterToPrefix      string
	DropFiltered        bool
	DryRun              bool
}

// DefaultRepackConfig returns standard [RepackConfig] (`RewriteModeLooseIntoOne`
// with `RetireRedundant: false`).
func DefaultRepackConfig() RepackConfig {
	return RepackConfig{
		Mode:                  RewriteModeLooseIntoOne,
		GeometricFactor:       DefaultGeometricSplitFactor,
		MIDXIncludeCruft:      true,
		MIDXSplitFactor:       2,
		MIDXNewLayerThreshold: 8,
		BitmapOptions:         bitmap.DefaultWriteOptions(),
	}
}

// RepackOptions configures explicit [Repack] and [EvictPromisor] execution.
type RepackOptions struct {
	RepackConfig
	RecentObjects RecentObjectsSource
	Writer        PackWriterSettings
	ExecutionOptions
}

// DefaultRepackOptions returns standard [RepackOptions] (`RewriteModeLooseIntoOne`
// with `RetireRedundant: false` and [DefaultPackWriterSettings]).
func DefaultRepackOptions() RepackOptions {
	return RepackOptions{
		RepackConfig: DefaultRepackConfig(),
		Writer:       DefaultPackWriterSettings(),
	}
}

// PruneConfig holds `prune`-specific controls shared by standalone
// [PruneOptions] and [RunOptions].
type PruneConfig struct {
	Expire          gitdate.ExpiryCutoff
	ExpireToPrefix  string
	AdditionalRoots []object.ID
	ExcludePromisor bool
}

// DefaultPruneConfig returns standard [PruneConfig] (`Expire: ExpiryAll`).
func DefaultPruneConfig() PruneConfig {
	return PruneConfig{
		Expire: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll},
	}
}

// PruneOptions configures standalone unreachable-object [Prune].
type PruneOptions struct {
	PruneConfig
	RecentObjects RecentObjectsSource
	ExecutionOptions
}

// DefaultPruneOptions returns standard [PruneOptions] (immediate expiry of
// unreferenced unpinned objects when `Expire` is unset).
func DefaultPruneOptions(now time.Time) PruneOptions {
	return PruneOptions{
		PruneConfig:      DefaultPruneConfig(),
		ExecutionOptions: ExecutionOptions{EvaluationTime: now},
	}
}

// PackRefsSelect chooses when [GC] runs `pack-refs` (`gc.packRefs` boolean or
// `notbare`).
type PackRefsSelect uint8

const (
	// PackRefsDisabled skips packing references during GC.
	PackRefsDisabled PackRefsSelect = iota
	// PackRefsEnabled packs references unconditionally during GC.
	PackRefsEnabled
	// PackRefsNotBare packs references during GC only on non-bare repositories.
	PackRefsNotBare
)

// GCConfig holds `gc`-specific controls shared by standalone [GCOptions] and
// [RunOptions].
type GCConfig struct {
	Aggressive             bool
	AggressiveWindow       int
	AggressiveDepth        int
	PackRefs               PackRefsSelect
	PruneReflogs           bool
	PruneWorktrees         bool
	ExpireRerere           bool
	CruftPacks             bool
	MaxCruftSize           uint64
	CombineCruftBelowBytes uint64
	PruneExpire            gitdate.ExpiryCutoff
	ExpireToPrefix         string
	ExcludedPacks          []string
	KeepPackMode           KeepPackMode
	BigPackThreshold       uint64
	Filter                 revision.ObjectFilter
	SparsePatternParser    pattern.PathPatternParser
	FilterToPrefix         string
	WriteCommitGraph       bool
	CommitGraphWrite       CommitGraphWriteOptions
}

// DefaultGCConfig returns standard Git-compatible [GCConfig] evaluated at now.
func DefaultGCConfig(now time.Time) GCConfig {
	now = normalizeEvalTime(now)
	cgWrite := DefaultCommitGraphConfig().Write
	cgWrite.Split = commitgraph.SplitNone
	return GCConfig{
		AggressiveWindow: DefaultAggressiveWindow,
		AggressiveDepth:  DefaultAggressiveDepth,
		PackRefs:         PackRefsEnabled,
		PruneReflogs:     true,
		PruneWorktrees:   true,
		ExpireRerere:     true,
		CruftPacks:       true,
		PruneExpire:      gitdate.DaysAgoCutoff(now, DefaultPruneExpireDays),
		WriteCommitGraph: true,
		CommitGraphWrite: cgWrite,
	}
}

// GCOptions configures the compound [GC] task.
type GCOptions struct {
	GCConfig
	Auto                bool
	History             HistoryPolicy
	WorktreePruneCutoff time.Time
	RerereCutoffs       rerere.Cutoffs
	GCAuto              int
	GCAutoPackLimit     int
	CommitGraphEnabled  bool
	RecentObjects       RecentObjectsSource
	PreAutoGC           PreAutoGCHook
	Writer              PackWriterSettings
	ExecutionOptions
}

// DefaultGCOptions returns standard Git-compatible [GCOptions] evaluated at now.
func DefaultGCOptions(now time.Time) GCOptions {
	now = normalizeEvalTime(now)
	th := DefaultThresholds(now)
	return GCOptions{
		GCConfig:            DefaultGCConfig(now),
		History:             DefaultHistoryPolicy(now),
		WorktreePruneCutoff: th.WorktreePruneCutoff,
		RerereCutoffs:       th.RerereCutoffs,
		GCAuto:              DefaultGCAuto,
		GCAutoPackLimit:     DefaultGCAutoPackLimit,
		CommitGraphEnabled:  true,
		Writer:              DefaultPackWriterSettings(),
		ExecutionOptions:    DefaultExecutionOptions(now),
	}
}

// LooseObjectsConfig holds `loose-objects`-specific controls shared by
// standalone [LooseObjectsOptions] and [RunOptions].
type LooseObjectsConfig struct {
	BatchSize int
}

// DefaultLooseObjectsConfig returns standard [LooseObjectsConfig] (`BatchSize: 50000`).
func DefaultLooseObjectsConfig() LooseObjectsConfig {
	return LooseObjectsConfig{
		BatchSize: DefaultLooseBatchSize,
	}
}

// LooseObjectsOptions configures [LooseObjects].
//
// Zero-value `BatchSize == 0` packs an unlimited loose batch; call
// [DefaultLooseObjectsOptions] for Git's default 50,000 batch limit.
type LooseObjectsOptions struct {
	LooseObjectsConfig
	Writer PackWriterSettings
	ExecutionOptions
}

// DefaultLooseObjectsOptions returns standard [LooseObjectsOptions] (`BatchSize: 50000`).
func DefaultLooseObjectsOptions() LooseObjectsOptions {
	return LooseObjectsOptions{
		LooseObjectsConfig: DefaultLooseObjectsConfig(),
		Writer:             DefaultPackWriterSettings(),
	}
}

// IncrementalRepackConfig holds `incremental-repack`-specific controls shared
// by standalone [IncrementalRepackOptions] and [RunOptions].
type IncrementalRepackConfig struct {
	// MaxBudgetBytes optionally caps the auto-computed MIDX batch repack byte
	// budget when positive; zero applies no cap beyond uint64 saturation.
	MaxBudgetBytes uint64
}

// DefaultIncrementalRepackConfig returns standard [IncrementalRepackConfig]
// (uncapped 64-bit budget).
func DefaultIncrementalRepackConfig() IncrementalRepackConfig {
	return IncrementalRepackConfig{}
}

// IncrementalRepackOptions configures [IncrementalRepack].
type IncrementalRepackOptions struct {
	IncrementalRepackConfig
	MultiPackIndexEnabled bool
	Writer                PackWriterSettings
	ExecutionOptions
}

// DefaultIncrementalRepackOptions returns standard [IncrementalRepackOptions].
func DefaultIncrementalRepackOptions() IncrementalRepackOptions {
	return IncrementalRepackOptions{
		IncrementalRepackConfig: DefaultIncrementalRepackConfig(),
		MultiPackIndexEnabled:   true,
		Writer:                  DefaultPackWriterSettings(),
	}
}

// GeometricRepackConfig holds `geometric-repack`-specific controls shared by
// standalone [GeometricRepackOptions] and [RunOptions].
type GeometricRepackConfig struct {
	CruftPacks       bool
	MaxCruftSize     uint64
	PruneExpire      gitdate.ExpiryCutoff
	ExpireToPrefix   string
	MIDXIncludeCruft bool
}

// DefaultGeometricRepackConfig returns standard [GeometricRepackConfig] evaluated at now.
func DefaultGeometricRepackConfig(now time.Time) GeometricRepackConfig {
	now = normalizeEvalTime(now)
	return GeometricRepackConfig{
		CruftPacks:       true,
		PruneExpire:      gitdate.DaysAgoCutoff(now, DefaultPruneExpireDays),
		MIDXIncludeCruft: true,
	}
}

// GeometricRepackOptions configures [GeometricRepack].
type GeometricRepackOptions struct {
	GeometricRepackConfig
	SplitFactor           int
	MultiPackIndexEnabled bool
	RecentObjects         RecentObjectsSource
	Writer                PackWriterSettings
	ExecutionOptions
}

// DefaultGeometricRepackOptions returns standard [GeometricRepackOptions] evaluated at now.
func DefaultGeometricRepackOptions(now time.Time) GeometricRepackOptions {
	now = normalizeEvalTime(now)
	return GeometricRepackOptions{
		GeometricRepackConfig: DefaultGeometricRepackConfig(now),
		SplitFactor:           DefaultGeometricSplitFactor,
		MultiPackIndexEnabled: true,
		Writer:                DefaultPackWriterSettings(),
		ExecutionOptions:      DefaultExecutionOptions(now),
	}
}

// MIDXAction selects the explicit [RunMIDX] operation.
type MIDXAction uint8

const (
	// MIDXActionWrite writes or updates the multi-pack-index.
	MIDXActionWrite MIDXAction = iota
	// MIDXActionExpire prunes unreferenced packfiles from the multi-pack-index.
	MIDXActionExpire
	// MIDXActionVerify verifies the integrity of the multi-pack-index.
	MIDXActionVerify
)

// Valid reports whether a is a defined [MIDXAction].
func (a MIDXAction) Valid() bool {
	return a <= MIDXActionVerify
}

// MIDXConfig holds `midx`-specific controls shared by standalone
// [MIDXTaskOptions] and [RunOptions].
type MIDXConfig struct {
	Action               MIDXAction
	Incremental          bool
	Compact              bool
	CompactFrom          int
	CompactTo            int
	Geometric            bool
	GeometricSplitFactor int
	NewLayerThreshold    int
	WriteReverseIndex    bool
	WriteBitmap          bool
	BitmapOptions        bitmap.WriteOptions
	PackSubset           []string
	PreferredPack        string
}

// DefaultMIDXConfig returns standard [MIDXConfig].
func DefaultMIDXConfig() MIDXConfig {
	return MIDXConfig{
		Action:               MIDXActionWrite,
		GeometricSplitFactor: 2,
		NewLayerThreshold:    8,
		WriteReverseIndex:    true,
		BitmapOptions:        bitmap.DefaultWriteOptions(),
	}
}

// MIDXTaskOptions configures [RunMIDX].
type MIDXTaskOptions struct {
	MIDXConfig
	ExecutionOptions
}

// DefaultMIDXTaskOptions returns standard [MIDXTaskOptions].
func DefaultMIDXTaskOptions() MIDXTaskOptions {
	return MIDXTaskOptions{
		MIDXConfig: DefaultMIDXConfig(),
	}
}

// CommitGraphConfig holds `commit-graph`-specific controls shared by standalone
// [CommitGraphTaskOptions] and [RunOptions].
type CommitGraphConfig struct {
	Expire       bool
	ExpireCutoff time.Time
	Write        CommitGraphWriteOptions
}

// DefaultCommitGraphConfig returns standard [CommitGraphConfig] (`SelectReachable`,
// `SplitMerge`).
func DefaultCommitGraphConfig() CommitGraphConfig {
	w := DefaultCommitGraphWriteOptions()
	w.Selection = commitgraph.SelectReachable
	w.Split = commitgraph.SplitMerge
	return CommitGraphConfig{
		Write: w,
	}
}

// CommitGraphTaskOptions configures [RunCommitGraph].
type CommitGraphTaskOptions struct {
	CommitGraphConfig
	Enabled           bool
	EnforceEnableGate bool
	ExecutionOptions
}

// DefaultCommitGraphTaskOptions returns standard [CommitGraphTaskOptions]
// (`SelectReachable`, `SplitMerge`, `Enabled: true`).
func DefaultCommitGraphTaskOptions() CommitGraphTaskOptions {
	return CommitGraphTaskOptions{
		CommitGraphConfig: DefaultCommitGraphConfig(),
		Enabled:           true,
	}
}

// BitmapConfig holds `write-bitmaps`-specific controls shared by standalone
// [BitmapTaskOptions] and [RunOptions].
type BitmapConfig struct {
	PackStem          string
	PreferMIDX        bool
	Build             bitmap.WriteOptions
	ScanTargetCommits bool
	ReadReverseIndex  bool
	IgnoreCorruptRev  bool
}

// DefaultBitmapConfig returns standard [BitmapConfig].
func DefaultBitmapConfig() BitmapConfig {
	return BitmapConfig{
		PreferMIDX:        true,
		Build:             bitmap.DefaultWriteOptions(),
		ScanTargetCommits: true,
		ReadReverseIndex:  true,
		IgnoreCorruptRev:  true,
	}
}

// BitmapTaskOptions configures explicit [WriteBitmaps].
type BitmapTaskOptions struct {
	BitmapConfig
	ExecutionOptions
}

// DefaultBitmapTaskOptions returns standard [BitmapTaskOptions].
func DefaultBitmapTaskOptions() BitmapTaskOptions {
	return BitmapTaskOptions{
		BitmapConfig: DefaultBitmapConfig(),
	}
}

func normalizeEvalTime(evalNow time.Time) time.Time {
	if evalNow.IsZero() {
		return time.Unix(0, 0).UTC()
	}
	return evalNow
}

func resolveGraceDuration(cutoff gitdate.ExpiryCutoff, evalNow time.Time) (grace time.Duration, neverExpire bool) {
	switch cutoff.Kind {
	case gitdate.ExpiryNever, gitdate.ExpiryUnset:
		return 0, true
	case gitdate.ExpiryAll:
		return 0, false
	default:
		cutTime := time.Unix(cutoff.Unix, 0).UTC()
		evalNow = normalizeEvalTime(evalNow)
		if evalNow.After(cutTime) {
			return evalNow.Sub(cutTime), false
		}
		return 0, false
	}
}

func collectRecentObjectRoots(
	ctx context.Context,
	target Target,
	src RecentObjectsSource,
) (gc.RootSource, error) {
	if src == nil {
		return nil, nil
	}
	if fn, ok := src.(RecentObjectsSourceFunc); ok && fn == nil {
		return nil, nil
	}
	rawObjs := target.RawObjects()
	return gc.RootSourceFunc(func(rCtx context.Context) ([]object.ID, error) {
		ids, err := src.RecentObjects(rCtx)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 || rawObjs == nil {
			return nil, nil
		}
		var kept []object.ID
		for _, id := range ids {
			if !id.IsSet() || id.IsNull() {
				continue
			}
			ok, hErr := objectHas(rCtx, rawObjs, id)
			if hErr != nil {
				return nil, hErr
			}
			if ok {
				kept = append(kept, id)
			}
		}
		return object.NormalizeIDSet(kept), nil
	}), nil
}

func isConePatternBlob(raw []byte) bool {
	recursive := make(map[string]bool)
	lines := strings.Split(string(raw), "\n")
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == "/*" || line == "!/*/" {
			continue
		}
		neg := strings.HasPrefix(line, "!")
		pat := strings.TrimPrefix(line, "!")
		if len(pat) < 2 || pat[0] != '/' || strings.Contains(pat, "**") || !strings.HasSuffix(pat, "/") {
			return false
		}
		trimmed := strings.TrimSuffix(pat, "/")
		if !isConeBodyClean(trimmed) {
			return false
		}
		if strings.HasSuffix(trimmed, "/*") {
			if !neg {
				return false
			}
			parent := strings.TrimSuffix(trimmed, "/*")
			if !recursive[unescapeConeBackslashes(parent)] {
				return false
			}
		} else if !neg {
			recursive[unescapeConeBackslashes(trimmed)] = true
		} else {
			return false
		}
	}
	return true
}

func isConeBodyClean(pat string) bool {
	isSpecial := func(b byte) bool {
		return b == '*' || b == '?' || b == '[' || b == '\\'
	}
	for i := 1; i < len(pat); i++ {
		c := pat[i]
		if !isSpecial(c) {
			continue
		}
		if pat[i-1] == '\\' {
			continue
		}
		if c == '\\' && i+1 < len(pat) && isSpecial(pat[i+1]) {
			continue
		}
		if pat[i-1] == '/' && c == '*' && i+1 == len(pat) {
			continue
		}
		return false
	}
	return true
}

func unescapeConeBackslashes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func checkPathWalkFilter(
	ctx context.Context,
	objs object.Reader,
	f revision.ObjectFilter,
	seenSparse *bool,
) (bool, string, error) {
	switch f.Kind() {
	case revision.FilterKindNone, revision.FilterKindBlobNone, revision.FilterKindBlobLimit, revision.FilterKindObjectType:
		return true, "", nil
	case revision.FilterKindTreeDepth:
		d, _ := f.TreeDepth()
		if d == 0 {
			return true, "", nil
		}
		return false, fmt.Sprintf("disabling path-walk: tree:%d filter is not supported by path-walk", d), nil
	case revision.FilterKindSparseBlob:
		if *seenSparse {
			return false, "disabling path-walk: multiple sparse:oid filters cannot be combined in path-walk", nil
		}
		*seenSparse = true
		blobID, _ := f.SparseBlobID()
		if objs == nil || !blobID.IsSet() || blobID.IsNull() {
			return false, "disabling path-walk: sparse:oid blob is unavailable", nil
		}
		obj, err := objs.Object(ctx, blobID)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) {
				return false, fmt.Sprintf("disabling path-walk: sparse:oid blob %s not found", blobID), nil
			}
			return false, "", err
		}
		if obj.Kind() != object.KindBlob {
			return false, fmt.Sprintf("disabling path-walk: sparse:oid %s is not a blob", blobID), nil
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			return false, "", err
		}
		if !isConePatternBlob(raw) {
			return false, fmt.Sprintf("disabling path-walk: sparse:oid %s is not cone-mode compatible", blobID), nil
		}
		return true, "", nil
	case revision.FilterKindCombine:
		for _, sub := range f.Subfilters() {
			ok, notice, err := checkPathWalkFilter(ctx, objs, sub, seenSparse)
			if err != nil || !ok {
				return ok, notice, err
			}
		}
		return true, "", nil
	default:
		return false, fmt.Sprintf("disabling path-walk: filter %s is not supported by path-walk", f.Kind()), nil
	}
}

func buildRoundFilterFunc(
	ctx context.Context,
	objs object.Reader,
	f revision.ObjectFilter,
	sparseParser pattern.PathPatternParser,
) (func(id object.ID, kind object.Kind, size uint64) bool, error) {
	if f.IsZero() {
		return nil, nil
	}
	switch f.Kind() {
	case revision.FilterKindBlobNone:
		return func(_ object.ID, kind object.Kind, _ uint64) bool {
			return kind != object.KindBlob
		}, nil
	case revision.FilterKindBlobLimit:
		lim, _ := f.BlobLimit()
		return func(_ object.ID, kind object.Kind, size uint64) bool {
			return kind != object.KindBlob || size < uint64(max(int64(0), lim))
		}, nil
	case revision.FilterKindTreeDepth:
		d, _ := f.TreeDepth()
		if d == 0 {
			return func(_ object.ID, kind object.Kind, _ uint64) bool {
				return kind != object.KindTree && kind != object.KindBlob
			}, nil
		}
	case revision.FilterKindObjectType:
		wantKind, _ := f.ObjectType()
		return func(_ object.ID, kind object.Kind, _ uint64) bool {
			return kind == wantKind
		}, nil
	}

	// General walk-based filter (such as tree:<d> for d>0, sparse:oid, combine):
	// pre-compute the kept object set across all commits/trees/tags in objs.
	if objs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "Repack.Filter",
		}
	}
	sc, ok := object.UnwrapAs[object.Scanner](objs)
	if !ok || sc == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Scanner",
			Subject:    "Repack.Filter",
		}
	}
	var commits []object.Commit
	var roots []revision.ExplicitRoot
	if err := sc.Each(ctx, func(id object.ID) error {
		obj, oErr := objs.Object(ctx, id)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				return nil
			}
			return oErr
		}
		if c, ok := obj.(object.Commit); ok {
			commits = append(commits, c)
		} else {
			roots = append(roots, revision.ExplicitObjectRoot(obj))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	effSparseParser := sparseParser
	if effSparseParser == nil {
		effSparseParser = wildmatch.PathPatternParser(wildmatch.PathPatternOptions{})
	}
	entries, _, err := revision.CollectObjects(ctx, objs, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: commits},
		Roots:   roots,
		Options: revision.ObjectWalkOptions{
			Filter:                f,
			FilterProvidedObjects: true,
			SparsePatternParser:   effSparseParser,
		},
	})
	if err != nil {
		return nil, err
	}
	keptSet := make(map[object.ID]bool, len(entries))
	for _, e := range entries {
		keptSet[e.ID] = true
	}
	return func(id object.ID, _ object.Kind, _ uint64) bool {
		return keptSet[id]
	}, nil
}

func selectPackExclusions(
	inv []PackInventoryEntry,
	explicit []string,
	mode KeepPackMode,
	bigThreshold uint64,
	autoTooManyPacks bool,
	autoPackLimit int,
) []string {
	exclSet := make(map[string]bool, len(explicit))
	for _, raw := range explicit {
		stem := pack.TrimStem(raw)
		if stem != "" {
			exclSet[stem] = true
		}
	}

	var nonCruftLocal []repack.PackCandidate
	for _, item := range inv {
		if item.Local && !item.Candidate.Cruft {
			nonCruftLocal = append(nonCruftLocal, item.Candidate)
		}
	}
	findLargest := func() (string, bool) {
		if len(nonCruftLocal) == 0 {
			return "", false
		}
		best := nonCruftLocal[0]
		for _, c := range nonCruftLocal[1:] {
			if c.PackBytes > best.PackBytes || (c.PackBytes == best.PackBytes && c.Stem < best.Stem) {
				best = c
			}
		}
		return best.Stem, true
	}

	switch mode {
	case KeepPackDisableThreshold:
		// Explicit override disabling pack-size exclusion.
	case KeepPackLargest:
		if stem, ok := findLargest(); ok {
			exclSet[stem] = true
		}
	default:
		if bigThreshold > 0 {
			var byThresh []string
			for _, c := range nonCruftLocal {
				if c.PackBytes >= bigThreshold {
					byThresh = append(byThresh, c.Stem)
				}
			}
			if autoTooManyPacks && autoPackLimit > 0 && len(byThresh) >= autoPackLimit {
				if stem, ok := findLargest(); ok {
					exclSet[stem] = true
				}
			} else {
				for _, s := range byThresh {
					exclSet[s] = true
				}
			}
		}
	}

	if len(exclSet) == 0 {
		return nil
	}
	out := slices.Collect(maps.Keys(exclSet))
	slices.Sort(out)
	return out
}

func applyWriterSettings(
	ctx context.Context,
	op string,
	target Target,
	ws PackWriterSettings,
	parsedFilter revision.ObjectFilter,
	writeBitmaps bool,
	rOpts *repack.RemovalRoundOptions,
	notices *[]string,
) error {
	nh := ws.NameHashVersion
	if nh == 0 {
		nh = 1
	}
	if nh != 1 && nh != 2 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Writer.NameHashVersion",
			Value:     fmt.Sprintf("%d", ws.NameHashVersion),
			Reason:    "name-hash version must be 1 or 2",
		}
	}
	if writeBitmaps && nh == 2 {
		*notices = append(*notices, "forcing name-hash version 1 for bitmap output")
		nh = 1
	}
	if ws.Window < 0 || ws.Depth < 0 || ws.Threads < 0 || ws.SearchSize < 0 || ws.WindowMemory < 0 ||
		ws.CompressionLevel < -1 || ws.CompressionLevel > 9 ||
		ws.CruftWindow < 0 || ws.CruftDepth < 0 || ws.CruftThreads < 0 || ws.CruftWindowMemory < 0 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Writer",
			Reason:    "pack writer bounds must be non-negative and compression level in [-1, 9]",
		}
	}

	maxSize := ws.MaxPackSize
	if maxSize > 0 && maxSize < minClampedPackSize {
		*notices = append(*notices, fmt.Sprintf("clamping max pack size %d below 1 MiB to %d", maxSize, minClampedPackSize))
		maxSize = minClampedPackSize
	}

	pathWalk := ws.PathWalk
	if pathWalk && !parsedFilter.IsZero() {
		var seenSparse bool
		ok, notice, err := checkPathWalkFilter(ctx, target.RawObjects(), parsedFilter, &seenSparse)
		if err != nil {
			return err
		}
		if !ok {
			pathWalk = false
			if notice != "" {
				*notices = append(*notices, notice)
			}
		}
	}

	var islandClassifier pack.IslandClassifier
	var islandRefs map[string]object.ID
	if ws.UseDeltaIslands {
		if len(ws.IslandRules) > 0 {
			reComp := ws.RegexCompiler
			if fn, ok := reComp.(regex.CompilerFunc); ok && fn == nil {
				reComp = nil
			}
			if reComp == nil {
				return &object.CapabilityUnavailableError{
					Capability: "regex.Compiler",
					Subject:    op,
				}
			}
			islOpts := island.DefaultOptions()
			cl, cErr := island.Compile(ctx, reComp, ws.IslandRules, islOpts)
			if cErr != nil {
				return cErr
			}
			islandClassifier = cl
			if rawRefs := target.RawReferences(); rawRefs != nil {
				refScanner, hasSc := reference.UnwrapAs[reference.Scanner](rawRefs)
				if !hasSc || refScanner == nil {
					return &reference.CapabilityUnavailableError{
						Capability: "reference.Scanner",
						Subject:    op,
					}
				}
				islandRefs = make(map[string]object.ID)
				if err := refScanner.Each(ctx, "refs/", func(r reference.Ref) error {
					if !r.Broken && r.Value.IsDirect() && !r.Value.TargetID().IsNull() {
						islandRefs[r.Name] = r.Value.TargetID()
					}
					return nil
				}); err != nil {
					return err
				}
			}
		}
	}

	pOpts := pack.DefaultWriteOptions()
	pOpts.Window = cmp.Or(ws.Window, 10)
	pOpts.Depth = cmp.Or(ws.Depth, 50)
	pOpts.Threads = cmp.Or(ws.Threads, 1)
	pOpts.CompressionLevel = ws.CompressionLevel
	if nh == 2 {
		pOpts.NameHasher = pack.NameHasherFunc(pack.PathNameHash)
	}
	pOpts.SearchSize = ws.SearchSize
	pOpts.WindowMemory = ws.WindowMemory
	if maxSize > 0 {
		pOpts.MaxPackSize = int64(min(maxSize, uint64(math.MaxInt64)))
	}
	pOpts.ReuseObjects = !ws.DisableReuseObjects
	pOpts.ReuseDeltas = !ws.DisableReuseObjects && !ws.DisableReuseDeltas
	pOpts.AllowOFSDelta = !ws.DisableOFSDelta
	pOpts.PathWalk = pathWalk
	if ws.UseDeltaIslands {
		pOpts.IslandMarks = ws.IslandMarks
		pOpts.IslandRefs = islandRefs
		pOpts.IslandClassifier = islandClassifier
		pOpts.CoreIsland = ws.CoreIsland
	}
	rOpts.Pack = pOpts
	rOpts.PackWriteReverseIndex = ws.WriteReverseIndex
	rOpts.CruftWindow = ws.CruftWindow
	rOpts.CruftDepth = ws.CruftDepth
	rOpts.CruftThreads = ws.CruftThreads
	rOpts.CruftWindowMemory = ws.CruftWindowMemory
	return nil
}

func populateRecordFromRound(rec *TaskRecord, rr repack.RemovalRoundResult, excluded []string) {
	rec.RoundResult = &rr
	rec.RemovedObjects = slices.Clone(rr.Removed)
	rec.RetainedObjects = slices.Clone(rr.Retained)
	rec.Protected = slices.Clone(rr.Protected)
	rec.LoosenedObjects = slices.Clone(rr.LoosenedIDs)
	rec.WrittenPacks = append(rec.WrittenPacks, rr.WrittenPacks...)
	rec.RetiredPacks = append(rec.RetiredPacks, rr.RetiredPacks...)
	rec.RetainedPacks = append(rec.RetainedPacks, rr.DeferredPacks...)
	rec.ExportedPacks = append(rec.ExportedPacks, rr.ExportedPacks...)
	rec.ExcludedPacks = slices.Clone(excluded)
	rec.RemovedFiles = append(rec.RemovedFiles, rr.ReclaimedTemporaries...)
	rec.RemovedFiles = append(rec.RemovedFiles, rr.ReclaimedOrphans...)
	rec.Unchanged = !rr.Switched && len(rr.WrittenPacks) == 0 && len(rr.RetiredPacks) == 0 &&
		len(rr.Removed) == 0 && len(rr.LoosenedIDs) == 0 && len(rr.ExportedPacks) == 0
}

func validatePackStemOption(op, optName, raw string) (string, error) {
	clean := pack.TrimStem(raw)
	if clean == "" || strings.ContainsAny(clean, "/\\\x00") || clean == "." || clean == ".." {
		return "", &InvalidOptionsError{
			Operation: op,
			Option:    optName,
			Value:     raw,
			Reason:    "invalid pack stem",
		}
	}
	return clean, nil
}

func validateRepackOptions(op string, opts RepackOptions) (RewriteMode, int, int, error) {
	if !opts.Mode.Valid() || !opts.WriteMIDX.Valid() || !opts.KeepPackMode.Valid() {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "Mode",
			Reason:    "invalid rewrite, MIDX, or keep-pack mode",
		}
	}
	if opts.DryRun && !opts.DropFiltered {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "DryRun",
			Reason:    "DryRun requires DropFiltered",
		}
	}
	if opts.DropFiltered && opts.FilterToPrefix != "" {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "FilterToPrefix",
			Reason:    "DropFiltered cannot be combined with FilterToPrefix",
		}
	}

	incompatibleCount := 0
	if opts.LoosenUnreachable {
		incompatibleCount++
	}
	if opts.KeepUnreachable {
		incompatibleCount++
	}
	if opts.CruftPacks {
		incompatibleCount++
	}
	if incompatibleCount > 1 {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "LoosenUnreachable/KeepUnreachable/CruftPacks",
			Reason:    "LoosenUnreachable, KeepUnreachable, and CruftPacks are mutually exclusive",
		}
	}
	if opts.PackLooseUnreachable && (opts.LoosenUnreachable || opts.CruftPacks) {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "PackLooseUnreachable",
			Reason:    "PackLooseUnreachable cannot be combined with LoosenUnreachable or CruftPacks",
		}
	}
	if !opts.CruftExpire.Valid() {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "CruftExpire",
			Reason:    "invalid CruftExpire cutoff",
		}
	}
	if !opts.LoosenExpire.Valid() {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "LoosenExpire",
			Reason:    "invalid LoosenExpire cutoff",
		}
	}
	if opts.LoosenUnreachable && opts.LoosenExpire.IsSet() && opts.LoosenExpire.Kind != gitdate.ExpiryNever && !opts.RetireRedundant {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "LoosenExpire",
			Reason:    "unreachable expiry deletion with LoosenUnreachable requires RetireRedundant",
		}
	}

	effMode := opts.Mode
	switch opts.Mode {
	case RewriteModeGeometric:
		if opts.LoosenUnreachable || opts.KeepUnreachable || opts.CruftPacks || opts.PackLooseUnreachable {
			return 0, 0, 0, &InvalidOptionsError{
				Operation: op,
				Option:    "Mode",
				Value:     "geometric",
				Reason:    "geometric mode cannot be combined with LoosenUnreachable, KeepUnreachable, PackLooseUnreachable, or CruftPacks",
			}
		}
		if opts.GeometricFactor == 1 || opts.GeometricFactor < 0 {
			return 0, 0, 0, &InvalidOptionsError{
				Operation: op,
				Option:    "GeometricFactor",
				Value:     fmt.Sprintf("%d", opts.GeometricFactor),
				Reason:    "geometric factor must be 0 (default 2) or >= 2",
			}
		}
	case RewriteModeMIDXBatch:
		if opts.LoosenUnreachable || opts.KeepUnreachable || opts.CruftPacks || opts.PackLooseUnreachable || !opts.Filter.IsZero() || opts.DropFiltered {
			return 0, 0, 0, &InvalidOptionsError{
				Operation: op,
				Option:    "Mode",
				Value:     "midx-batch",
				Reason:    "midx-batch mode cannot be combined with unreachable rewrite modes or object filters",
			}
		}
	default:
		if (opts.CruftPacks || opts.LoosenUnreachable || opts.KeepUnreachable) && effMode == RewriteModeLooseIntoOne {
			effMode = RewriteModeAllIntoOne
		}
	}

	if opts.PackLooseUnreachable && !opts.KeepUnreachable && (!opts.Filter.IsZero() || opts.DropFiltered) {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "PackLooseUnreachable",
			Reason:    "standalone PackLooseUnreachable cannot be combined with object filtering or promisor eviction",
		}
	}
	if opts.FilterToPrefix != "" && opts.Filter.IsZero() {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "FilterToPrefix",
			Value:     opts.FilterToPrefix,
			Reason:    "FilterToPrefix requires an object filter",
		}
	}

	midxSplit := cmp.Or(opts.MIDXSplitFactor, 2)
	midxThresh := cmp.Or(opts.MIDXNewLayerThreshold, 8)
	if midxSplit < 2 {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "MIDXSplitFactor",
			Value:     fmt.Sprintf("%d", opts.MIDXSplitFactor),
			Reason:    "MIDX split factor must be >= 2",
		}
	}
	if midxThresh < 1 {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "MIDXNewLayerThreshold",
			Value:     fmt.Sprintf("%d", opts.MIDXNewLayerThreshold),
			Reason:    "MIDX new-layer threshold must be >= 1",
		}
	}

	if opts.DropFiltered {
		if effMode != RewriteModeAllIntoOne {
			return 0, 0, 0, &InvalidOptionsError{
				Operation: op,
				Option:    "DropFiltered",
				Reason:    "promisor eviction requires all-into-one rewrite mode",
			}
		}
		if opts.Filter.Kind() != revision.FilterKindBlobLimit {
			return 0, 0, 0, &InvalidOptionsError{
				Operation: op,
				Option:    "DropFiltered",
				Reason:    "promisor eviction requires a blob:limit=<n> object filter",
			}
		}
		if opts.WriteBitmaps {
			return 0, 0, 0, &InvalidOptionsError{
				Operation: op,
				Option:    "WriteBitmaps",
				Reason:    "promisor eviction cannot be combined with explicit bitmap writing",
			}
		}
	}

	standalonePackLoose := opts.PackLooseUnreachable && !opts.KeepUnreachable
	if opts.WriteBitmaps && (effMode != RewriteModeAllIntoOne || standalonePackLoose) && opts.WriteMIDX == WriteMIDXNone {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "WriteBitmaps",
			Reason:    "incremental or geometric bitmap output requires multi-pack-index",
		}
	}
	if opts.HoldBound < 0 || opts.LayoutLockWaitBound < 0 {
		return 0, 0, 0, &InvalidOptionsError{
			Operation: op,
			Option:    "HoldBound/LayoutLockWaitBound",
			Reason:    "lock wait and hold bounds must be non-negative",
		}
	}
	if err := validateWriterBounds(op, opts.Writer); err != nil {
		return 0, 0, 0, err
	}
	if opts.WriteBitmaps && !opts.DropFiltered {
		if err := bitmap.ValidateWriteOptions(opts.BitmapOptions); err != nil {
			return 0, 0, 0, err
		}
	}
	return effMode, midxSplit, midxThresh, nil
}

// Repack executes an explicit pack-rewrite round over target.
func Repack(ctx context.Context, target Target, opts RepackOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in Repack is misuse")
	}
	effFmt, err := target.validateNotEmpty("Repack")
	if err != nil {
		return TaskRecord{}, err
	}
	effMode, midxSplit, midxThresh, err := validateRepackOptions("Repack", opts)
	if err != nil {
		return TaskRecord{}, err
	}

	parsedFilter := opts.Filter
	effWriteMIDX := opts.WriteMIDX
	effWriteBitmaps := opts.WriteBitmaps && !opts.DropFiltered
	effCopyKeep := opts.CopyKeptObjects

	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	roundHost, err := unwrapObjectCap[RemovalRoundRunner](target, "maintenance.RemovalRoundRunner", "repack")
	if err != nil {
		return TaskRecord{}, err
	}
	var midxHost MIDXHost
	if effMode == RewriteModeMIDXBatch {
		midxHost, err = unwrapObjectCap[MIDXHost](target, "maintenance.MIDXHost", "repack")
		if err != nil {
			return TaskRecord{}, err
		}
	}

	if opts.DropFiltered {
		return executePromisorEviction(ctx, target, roundHost, parsedFilter, opts)
	}

	var notices []string
	var inspector PackInspector
	var inv []PackInventoryEntry
	if insp, iErr := unwrapObjectCap[PackInspector](target, "maintenance.PackInspector", "repack"); iErr == nil && insp != nil {
		inspector = insp
		inv, err = inspector.InspectPackInventory(ctx, true)
		if err != nil {
			return TaskRecord{}, err
		}
	}
	hasAlternates := slices.ContainsFunc(inv, func(e PackInventoryEntry) bool { return !e.Local })
	if effWriteBitmaps && opts.LocalOnly && hasAlternates {
		notices = append(notices, "disabling bitmap writing because LocalOnly is set with alternates present")
		effWriteBitmaps = false
	}

	excluded := selectPackExclusions(inv, opts.ExcludedPacks, opts.KeepPackMode, opts.BigPackThreshold, false, 0)

	rOpts := repack.DefaultRemovalRoundOptions()
	rOpts.LocalOnly = opts.LocalOnly
	rOpts.HoldBound = opts.HoldBound
	rOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
	rOpts.KeepRedundant = !opts.RetireRedundant
	rOpts.CopyKeptObjects = effCopyKeep
	rOpts.ExcludedPacks = excluded
	if err := applyWriterSettings(ctx, "Repack", target, opts.Writer, parsedFilter, effWriteBitmaps, &rOpts, &notices); err != nil {
		return TaskRecord{}, err
	}

	rec := TaskRecord{
		Task:          TaskRepack,
		Phase:         PhaseBackground,
		Notices:       notices,
		ExcludedPacks: slices.Clone(excluded),
	}
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskRepack, Phase: PhaseBackground})

	standalonePackLoose := opts.PackLooseUnreachable && !opts.KeepUnreachable
	var preImportedPacks []string

	// Import reachable alternate-only objects before an all-into-one rewrite when
	// !opts.LocalOnly.
	if !opts.LocalOnly && effMode == RewriteModeAllIntoOne && !standalonePackLoose && target.RawObjects() != nil {
		spp, hasSPP := object.UnwrapAs[object.SourcePartitionProvider](target.RawObjects())
		if !hasSPP || len(spp.AlternateObjectSources()) > 0 {
			if altImporter, aErr := unwrapObjectCap[AlternateImporter](target, "maintenance.AlternateImporter", "repack"); aErr == nil && altImporter != nil {
				rootSrc, rErr := target.rootSource()
				if rErr != nil {
					return rec, rErr
				}
				roots, rErr := rootSrc.Roots(ctx)
				if rErr != nil {
					return rec, rErr
				}
				if len(roots) > 0 {
					seedSet := make(map[object.ID]bool, len(roots))
					for _, id := range roots {
						if id.IsSet() && !id.IsNull() {
							seedSet[id] = true
						}
					}
					var bounds map[object.ID]bool
					if bList, bErr := shallow.ResolveBoundary(ctx, effFmt, nil, target.RawObjects()); bErr == nil && len(bList) > 0 {
						bounds = make(map[object.ID]bool, len(bList))
						for _, b := range bList {
							bounds[b] = true
						}
					}
					rawObjs := target.RawObjects()
					_, reach, _, wErr := gc.WalkReachabilityBFS(ctx, gc.ReachabilityBFSConfig{
						RootSeeds:      seedSet,
						ShallowCommits: bounds,
						Resolve: func(id object.ID) (object.Format, object.Kind, uint64, []byte, bool, error) {
							o, oErr := rawObjs.Object(ctx, id)
							if oErr != nil {
								if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
									return effFmt, object.KindInvalid, 0, nil, false, nil
								}
								return effFmt, object.KindInvalid, 0, nil, false, oErr
							}
							if o.Kind() == object.KindBlob {
								sz, sErr := o.Size(ctx)
								return effFmt, object.KindBlob, sz, nil, sErr == nil, sErr
							}
							b, bErr := object.ReadAll(ctx, o)
							return effFmt, o.Kind(), uint64(len(b)), b, bErr == nil, bErr
						},
						HasChild: func(id object.ID) (bool, error) {
							return objectHas(ctx, rawObjs, id)
						},
					})
					if wErr != nil {
						return rec, wErr
					}
					allReach := slices.Collect(maps.Keys(reach))
					object.SortIDs(allReach)

					wOpts := rOpts.PackWriteOptions()
					var importedPacks []string
					if !parsedFilter.IsZero() {
						filterFn, fErr := buildRoundFilterFunc(ctx, rawObjs, parsedFilter, opts.SparsePatternParser)
						if fErr != nil {
							return rec, fErr
						}
						var matchedReach, filteredOutReach []object.ID
						for _, id := range allReach {
							obj, oErr := rawObjs.Object(ctx, id)
							if oErr != nil {
								continue
							}
							sz, sErr := obj.Size(ctx)
							if sErr != nil {
								return rec, sErr
							}
							if filterFn(id, obj.Kind(), sz) {
								matchedReach = append(matchedReach, id)
							} else {
								filteredOutReach = append(filteredOutReach, id)
							}
						}
						imp1, impErr := altImporter.ImportAlternateObjects(ctx, matchedReach, wOpts, rOpts.PackWriteReverseIndex, opts.HoldBound)
						if impErr != nil {
							return rec, impErr
						}
						importedPacks = append(importedPacks, imp1...)
						if len(filteredOutReach) > 0 {
							if opts.FilterToPrefix == "" {
								imp2, impErr2 := altImporter.ImportAlternateObjects(ctx, filteredOutReach, wOpts, rOpts.PackWriteReverseIndex, opts.HoldBound)
								if impErr2 != nil {
									return rec, impErr2
								}
								importedPacks = append(importedPacks, imp2...)
							} else {
								rOpts.ExtraFilterExportIDs = filteredOutReach
							}
						}
					} else {
						var impErr error
						importedPacks, impErr = altImporter.ImportAlternateObjects(ctx, allReach, wOpts, rOpts.PackWriteReverseIndex, opts.HoldBound)
						if impErr != nil {
							return rec, impErr
						}
					}
					if len(importedPacks) > 0 {
						rec.Substeps = append(rec.Substeps, TaskRecord{
							Task:         TaskRepack,
							Phase:        PhaseBackground,
							Reason:       "imported reachable alternate-only objects into local packs",
							WrittenPacks: slices.Clone(importedPacks),
						})
						preImportedPacks = importedPacks
					}
				}
			}
		}
	}

	rootSrc, err := target.rootSource()
	if err != nil {
		return rec, err
	}
	extraRoot, err := collectRecentObjectRoots(ctx, target, opts.RecentObjects)
	if err != nil {
		return rec, err
	}
	rOpts.RootSources = []gc.RootSource{rootSrc}
	if extraRoot != nil {
		rOpts.RootSources = append(rOpts.RootSources, extraRoot)
	}

	// Configure retention & rewrite mode.
	switch effMode {
	case RewriteModeMIDXBatch:
		budget := opts.MIDXBudgetBytes
		rr, mErr := midxHost.RepackMIDXBatch(ctx, budget, rOpts)
		if mErr != nil {
			return rec, mErr
		}
		rec.MIDXRepackResult = &rr
		rec.WrittenPacks = append(rec.WrittenPacks, rr.WrittenPacks...)
		rec.Unchanged = rr.Unchanged

	case RewriteModeGeometric:
		rOpts.Retention = gc.RetentionRetainAll
		rOpts.Rewrite = repack.RewriteGeometric
		rOpts.GeometricFactor = cmp.Or(opts.GeometricFactor, DefaultGeometricSplitFactor)
		if !parsedFilter.IsZero() {
			fn, fErr := buildRoundFilterFunc(ctx, target.RawObjects(), parsedFilter, opts.SparsePatternParser)
			if fErr != nil {
				return rec, fErr
			}
			rOpts.UnderlyingRewrite = repack.RewriteGeometric
			rOpts.Rewrite = repack.RewriteFilterOut
			rOpts.Filter = fn
			rOpts.FilterToPrefix = opts.FilterToPrefix
		}
		rr, rErr := roundHost.RunRemovalRound(ctx, rOpts)
		if rErr != nil {
			return rec, rErr
		}
		populateRecordFromRound(&rec, rr, excluded)

	case RewriteModeLooseIntoOne:
		rOpts.Retention = gc.RetentionRetainAll
		if standalonePackLoose {
			rOpts.Rewrite = repack.RewritePackLooseUnreachable
		} else {
			rOpts.Rewrite = repack.RewriteLooseIntoOne
			if !parsedFilter.IsZero() {
				fn, fErr := buildRoundFilterFunc(ctx, target.RawObjects(), parsedFilter, opts.SparsePatternParser)
				if fErr != nil {
					return rec, fErr
				}
				rOpts.UnderlyingRewrite = repack.RewriteLooseIntoOne
				rOpts.Rewrite = repack.RewriteFilterOut
				rOpts.Filter = fn
				rOpts.FilterToPrefix = opts.FilterToPrefix
			}
		}
		rr, rErr := roundHost.RunRemovalRound(ctx, rOpts)
		if rErr != nil {
			return rec, rErr
		}
		populateRecordFromRound(&rec, rr, excluded)

	case RewriteModeAllIntoOne:
		switch {
		case standalonePackLoose:
			rOpts.Retention = gc.RetentionRetainAll
			rOpts.Rewrite = repack.RewritePackLooseUnreachable
		case opts.CruftPacks:
			rOpts.SeparateCruft = true
			rOpts.MaxCruftPackSize = opts.MaxCruftSize
			rOpts.CruftCombineBelowBytes = opts.CombineCruftBelowBytes
			if opts.CruftExpire.IsSet() {
				grace, never := resolveGraceDuration(opts.CruftExpire, opts.EvaluationTime)
				if never || !opts.RetireRedundant {
					rOpts.Retention = gc.RetentionRetainAll
				} else {
					rOpts.Retention = gc.RetentionRemoveRemovable
					switch opts.CruftExpire.Kind {
					case gitdate.ExpiryAll:
						rOpts.ExpireAll = true
					case gitdate.ExpiryInstant:
						rOpts.ExpiryCutoff = time.Unix(opts.CruftExpire.Unix, 0).UTC()
					default:
						rOpts.GracePeriod = grace
					}
					rOpts.ExpireToPrefix = opts.ExpireToPrefix
				}
			} else {
				rOpts.Retention = gc.RetentionRetainAll
			}
			rOpts.Rewrite = repack.RewriteAllIntoOne
		case opts.LoosenUnreachable:
			if !opts.LoosenExpire.IsSet() || opts.LoosenExpire.Kind == gitdate.ExpiryNever {
				rOpts.Retention = gc.RetentionRetainAll
				rOpts.Rewrite = repack.RewriteLoosenUnreachable
				rOpts.LoosenCutoff = time.Time{}
			} else if opts.LoosenExpire.Kind == gitdate.ExpiryAll {
				rOpts.Retention = gc.RetentionRemoveRemovable
				rOpts.ExpireAll = true
				rOpts.ExpireToPrefix = opts.ExpireToPrefix
				rOpts.Rewrite = repack.RewriteAllIntoOne
			} else {
				cutTime := time.Unix(opts.LoosenExpire.Unix, 0).UTC()
				rOpts.Retention = gc.RetentionRemoveRemovable
				rOpts.Rewrite = repack.RewriteLoosenUnreachable
				rOpts.LoosenCutoff = cutTime
				rOpts.ExpiryCutoff = cutTime
				rOpts.ExpireToPrefix = opts.ExpireToPrefix
			}
		case opts.KeepUnreachable:
			rOpts.Retention = gc.RetentionRetainAll
			if opts.PackLooseUnreachable || opts.RetireRedundant {
				rOpts.Rewrite = repack.RewriteAllIntoOne
			} else {
				rOpts.Rewrite = repack.RewriteKeepUnreachable
			}
		default:
			rOpts.Retention = gc.RetentionRetainAll
			rOpts.Rewrite = repack.RewriteAllIntoOne
		}

		if !parsedFilter.IsZero() {
			fn, fErr := buildRoundFilterFunc(ctx, target.RawObjects(), parsedFilter, opts.SparsePatternParser)
			if fErr != nil {
				return rec, fErr
			}
			baseRewrite := rOpts.Rewrite
			if baseRewrite != repack.RewriteLooseIntoOne && baseRewrite != repack.RewriteGeometric {
				baseRewrite = repack.RewriteAllIntoOne
			}
			rOpts.UnderlyingRewrite = baseRewrite
			rOpts.Rewrite = repack.RewriteFilterOut
			rOpts.Filter = fn
			rOpts.FilterToPrefix = opts.FilterToPrefix
		}

		rr, rErr := roundHost.RunRemovalRound(ctx, rOpts)
		if rErr != nil {
			return rec, rErr
		}
		populateRecordFromRound(&rec, rr, excluded)
		if len(preImportedPacks) > 0 {
			impStems := make(map[string]bool, len(preImportedPacks))
			for _, p := range preImportedPacks {
				impStems[pack.TrimStem(p)] = true
			}
			retStems := make(map[string]bool, len(rr.RetiredPacks))
			for _, p := range rr.RetiredPacks {
				retStems[pack.TrimStem(p)] = true
			}
			rec.RetiredPacks = slices.DeleteFunc(rec.RetiredPacks, func(p string) bool {
				return impStems[pack.TrimStem(p)]
			})
			var survivingImports []string
			for _, p := range preImportedPacks {
				if !retStems[pack.TrimStem(p)] {
					survivingImports = append(survivingImports, p)
				}
			}
			if len(survivingImports) > 0 {
				rec.WrittenPacks = append(survivingImports, rec.WrittenPacks...)
			}
			rec.Unchanged = false
		}
	}

	// Subsequent MIDX write.
	if effWriteMIDX != WriteMIDXNone {
		var packSubset []string
		if !opts.MIDXIncludeCruft && inspector != nil {
			curInv, iErr := inspector.InspectPackInventory(ctx, false)
			if iErr != nil {
				return rec, iErr
			}
			anyInMIDX := slices.ContainsFunc(curInv, func(e PackInventoryEntry) bool { return e.Local && e.Candidate.InMIDX })
			if len(rec.WrittenPacks) > 0 || anyInMIDX {
				for _, e := range curInv {
					if e.Local && (!e.Candidate.Cruft || e.Candidate.InMIDX) {
						packSubset = append(packSubset, e.Candidate.Stem+".idx")
					}
				}
			}
		}
		mRes, mErr := RunMIDX(ctx, target, MIDXTaskOptions{
			MIDXConfig: MIDXConfig{
				Action:               MIDXActionWrite,
				Incremental:          effWriteMIDX == WriteMIDXIncremental,
				Geometric:            effMode == RewriteModeGeometric && effWriteMIDX == WriteMIDXIncremental,
				GeometricSplitFactor: midxSplit,
				NewLayerThreshold:    midxThresh,
				WriteReverseIndex:    opts.Writer.WriteReverseIndex || effWriteBitmaps,
				PackSubset:           packSubset,
			},
			ExecutionOptions: ExecutionOptions{
				HoldBound:           opts.HoldBound,
				LayoutLockWaitBound: opts.LayoutLockWaitBound,
				Quiet:               opts.Quiet,
				Events:              opts.Events,
			},
		})
		if mErr != nil {
			return rec, mErr
		}
		rec.Substeps = append(rec.Substeps, mRes)
		rec.MIDXResult = mRes.MIDXResult
		rec.WrittenFiles = append(rec.WrittenFiles, mRes.WrittenFiles...)
		rec.Unchanged = rec.Unchanged && mRes.Unchanged
	}

	// Explicit bitmap write.
	if effWriteBitmaps {
		bmOpts := DefaultBitmapTaskOptions()
		bmOpts.Build = opts.BitmapOptions
		bmOpts.PreferMIDX = effWriteMIDX != WriteMIDXNone
		if effWriteMIDX == WriteMIDXNone {
			if rec.RoundResult != nil && len(rec.RoundResult.WrittenPacks) == 1 {
				bmOpts.PreferMIDX = false
				bmOpts.PackStem = pack.TrimStem(rec.RoundResult.WrittenPacks[0])
			} else if len(rec.WrittenPacks) == 1 {
				bmOpts.PreferMIDX = false
				bmOpts.PackStem = pack.TrimStem(rec.WrittenPacks[0])
			}
		}
		bmOpts.HoldBound = opts.HoldBound
		bmOpts.Quiet = opts.Quiet
		bmOpts.Events = opts.Events
		bmRec, bErr := WriteBitmaps(ctx, target, bmOpts)
		if bErr != nil {
			return rec, bErr
		}
		rec.Substeps = append(rec.Substeps, bmRec)
		rec.MIDXBitmapResult = bmRec.MIDXBitmapResult
		rec.PackBitmapResult = bmRec.PackBitmapResult
		rec.WrittenFiles = append(rec.WrittenFiles, bmRec.WrittenFiles...)
		rec.RewrittenFiles = append(rec.RewrittenFiles, bmRec.RewrittenFiles...)
		rec.Unchanged = false
	}

	rec.Notices = notices
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskRepack, Phase: PhaseBackground})
	return rec, nil
}

// EvictPromisor runs promisor-eviction repacking (`DropFiltered: true`) over
// target.
func EvictPromisor(ctx context.Context, target Target, opts RepackOptions) (TaskRecord, error) {
	opts.DropFiltered = true
	return Repack(ctx, target, opts)
}

func executePromisorEviction(
	ctx context.Context,
	target Target,
	roundHost RemovalRoundRunner,
	parsedFilter revision.ObjectFilter,
	opts RepackOptions,
) (TaskRecord, error) {
	if !roundHost.PromisorConfigured() {
		return TaskRecord{}, &PreconditionFailedError{
			Operation: "Repack.DropFiltered",
			Check:     "promisor-configured",
			Reason:    "promisor eviction requires a configured promisor remote",
		}
	}

	wt, err := target.resolveWorktree(ctx)
	if err != nil {
		return TaskRecord{}, err
	}
	if wt != nil {
		if stSrc := wt.StateSource(); stSrc != nil {
			st, sErr := stSrc.ReadState(ctx)
			if sErr != nil {
				return TaskRecord{}, sErr
			}
			for _, k := range st.Kinds {
				switch k {
				case worktree.OpMerge, worktree.OpRebase, worktree.OpAM,
					worktree.OpCherryPick, worktree.OpRevert, worktree.OpBisect:
					return TaskRecord{}, &PreconditionFailedError{
						Operation: "Repack.DropFiltered",
						Check:     "operation-in-progress",
						Subject:   string(k),
						Reason:    fmt.Sprintf("cannot evict promisor objects while %s is in progress", k),
					}
				}
			}
		}
	}

	blobLimit, _ := parsedFilter.BlobLimit()
	rawObjs := target.RawObjects()
	var promIDs []object.ID
	if ps, ok := object.UnwrapAs[promisor.Source](rawObjs); ok && ps != nil {
		pObjs, pErr := ps.PromisorObjects(ctx)
		if pErr != nil {
			return TaskRecord{}, pErr
		}
		promIDs = pObjs
	}

	dropSet := make(map[object.ID]bool)
	for _, id := range promIDs {
		if err := ctx.Err(); err != nil {
			return TaskRecord{}, err
		}
		obj, oErr := rawObjs.Object(ctx, id)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) {
				continue
			}
			return TaskRecord{}, oErr
		}
		if obj.Kind() != object.KindBlob {
			continue
		}
		sz, sErr := obj.Size(ctx)
		if sErr != nil {
			return TaskRecord{}, sErr
		}
		if sz >= uint64(max(int64(0), blobLimit)) {
			dropSet[id] = true
		}
	}

	if wt != nil && len(dropSet) > 0 {
		idxVal, iErr := wt.Index(ctx)
		if iErr != nil {
			return TaskRecord{}, iErr
		}
		if idxVal != nil {
			for _, ce := range idxVal.Entries() {
				if dropSet[ce.ID] {
					return TaskRecord{}, &PreconditionFailedError{
						Operation: "Repack.DropFiltered",
						Check:     "index-referenced-blob",
						Subject:   ce.Path,
						Reason:    fmt.Sprintf("cannot evict blob %s referenced by current index path %q", ce.ID, ce.Path),
					}
				}
			}
		}
	}

	sortedDrop := slices.Collect(maps.Keys(dropSet))
	object.SortIDs(sortedDrop)

	if opts.DryRun {
		return TaskRecord{
			Task:              TaskRepack,
			Phase:             PhaseBackground,
			Unchanged:         true,
			Reason:            "dry-run promisor eviction",
			PromisorDryRunIDs: sortedDrop,
		}, nil
	}

	var inv []PackInventoryEntry
	if insp, iErr := unwrapObjectCap[PackInspector](target, "maintenance.PackInspector", "repack"); iErr == nil && insp != nil {
		inv, err = insp.InspectPackInventory(ctx, false)
		if err != nil {
			return TaskRecord{}, err
		}
	}
	excluded := selectPackExclusions(inv, opts.ExcludedPacks, opts.KeepPackMode, opts.BigPackThreshold, false, 0)

	rootSrc, err := target.rootSource()
	if err != nil {
		return TaskRecord{}, err
	}
	extraRoot, err := collectRecentObjectRoots(ctx, target, opts.RecentObjects)
	if err != nil {
		return TaskRecord{}, err
	}
	roots := []gc.RootSource{rootSrc}
	if extraRoot != nil {
		roots = append(roots, extraRoot)
	}

	var notices []string
	rOpts := repack.DefaultRemovalRoundOptions()
	rOpts.Retention = gc.RetentionEvictPromisor
	rOpts.Rewrite = repack.RewritePromisorEviction
	rOpts.BlobSizeLimit = blobLimit
	rOpts.Filter, err = buildRoundFilterFunc(ctx, rawObjs, parsedFilter, opts.SparsePatternParser)
	if err != nil {
		return TaskRecord{}, err
	}
	rOpts.RootSources = roots
	rOpts.ExcludedPacks = excluded
	rOpts.HoldBound = opts.HoldBound
	rOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
	if err := applyWriterSettings(ctx, "EvictPromisor", target, opts.Writer, parsedFilter, false, &rOpts, &notices); err != nil {
		return TaskRecord{}, err
	}

	rr, err := roundHost.RunRemovalRound(ctx, rOpts)
	if err != nil {
		return TaskRecord{}, err
	}
	rec := TaskRecord{
		Task:    TaskRepack,
		Phase:   PhaseBackground,
		Notices: notices,
	}
	populateRecordFromRound(&rec, rr, excluded)
	return rec, nil
}

// Prune executes standalone unreachable-object collection over target.
func Prune(ctx context.Context, target Target, opts PruneOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in Prune is misuse")
	}
	effFmt, err := target.validateNotEmpty("Prune")
	if err != nil {
		return TaskRecord{}, err
	}
	for _, id := range opts.AdditionalRoots {
		if !id.IsSet() || id.IsNull() {
			return TaskRecord{}, &InvalidOptionsError{
				Operation: "Prune",
				Option:    "AdditionalRoots",
				Reason:    "additional prune root must be a non-null set object.ID",
			}
		}
		if id.Format() != effFmt {
			return TaskRecord{}, &object.FormatMismatchError{Expected: effFmt, Actual: id.Format(), ID: id}
		}
	}
	if !opts.Expire.Valid() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "Prune",
			Option:    "Expire",
			Reason:    "invalid Expire cutoff",
		}
	}
	if opts.HoldBound < 0 || opts.LayoutLockWaitBound < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "Prune",
			Option:    "HoldBound/LayoutLockWaitBound",
			Reason:    "lock wait and hold bounds must be non-negative",
		}
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	pruner, err := unwrapObjectCap[LoosePruner](target, "maintenance.LoosePruner", "prune")
	if err != nil {
		return TaskRecord{}, err
	}

	cutoff := gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}
	if opts.Expire.IsSet() {
		cutoff = opts.Expire
	}
	grace, never := resolveGraceDuration(cutoff, opts.EvaluationTime)
	if never {
		return TaskRecord{
			Task:      TaskPrune,
			Phase:     PhaseBackground,
			Unchanged: true,
			Reason:    "prune cutoff is never-expire",
		}, nil
	}

	rootSrc, err := target.rootSource()
	if err != nil {
		return TaskRecord{}, err
	}
	roots := []gc.RootSource{rootSrc}
	if len(opts.AdditionalRoots) > 0 {
		extra := slices.Clone(opts.AdditionalRoots)
		roots = append(roots, gc.RootSourceFunc(func(context.Context) ([]object.ID, error) {
			return extra, nil
		}))
	}
	recentSrc, err := collectRecentObjectRoots(ctx, target, opts.RecentObjects)
	if err != nil {
		return TaskRecord{}, err
	}
	if recentSrc != nil {
		roots = append(roots, recentSrc)
	}

	// Note: `target.RawObjects` already skips promisor fetch-on-miss, and
	// `roundState` treats promised absences as boundaries while keeping held
	// promisor-pack objects.
	pruneOpts := repack.PruneLooseOptions{
		RootSources:         roots,
		ExpireToPrefix:      opts.ExpireToPrefix,
		HoldBound:           opts.HoldBound,
		LayoutLockWaitBound: opts.LayoutLockWaitBound,
	}
	switch cutoff.Kind {
	case gitdate.ExpiryAll:
		pruneOpts.ExpireAll = true
	case gitdate.ExpiryInstant:
		pruneOpts.ExpiryCutoff = time.Unix(cutoff.Unix, 0).UTC()
	default:
		pruneOpts.GracePeriod = grace
	}
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskPrune, Phase: PhaseBackground})
	rr, err := pruner.PruneLoose(ctx, pruneOpts)
	if err != nil {
		return TaskRecord{}, err
	}
	rec := TaskRecord{Task: TaskPrune, Phase: PhaseBackground}
	populateRecordFromRound(&rec, rr, nil)
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskPrune, Phase: PhaseBackground})
	return rec, nil
}

// LooseObjects runs the `loose-objects` maintenance task: first retiring loose
// objects already covered by local packs (`prune-packed`), then packing up to
// `BatchSize` remaining loose objects into a new pack while leaving the newly
// packed loose copies on disk until a subsequent pass.
func LooseObjects(ctx context.Context, target Target, opts LooseObjectsOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in LooseObjects is misuse")
	}
	if _, err := target.validateNotEmpty("LooseObjects"); err != nil {
		return TaskRecord{}, err
	}
	batchSize := opts.BatchSize
	if batchSize < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "LooseObjects",
			Option:    "BatchSize",
			Value:     fmt.Sprintf("%d", batchSize),
			Reason:    "batch size must be >= 0 (0 means unlimited)",
		}
	}
	if opts.HoldBound < 0 || opts.LayoutLockWaitBound < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "LooseObjects",
			Option:    "HoldBound/LayoutLockWaitBound",
			Reason:    "lock wait and hold bounds must be non-negative",
		}
	}
	if err := validateWriterBounds("LooseObjects", opts.Writer); err != nil {
		return TaskRecord{}, err
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	pruner, err := unwrapObjectCap[LoosePruner](target, "maintenance.LoosePruner", "loose-objects")
	if err != nil {
		return TaskRecord{}, err
	}
	roundHost, err := unwrapObjectCap[RemovalRoundRunner](target, "maintenance.RemovalRoundRunner", "loose-objects")
	if err != nil {
		return TaskRecord{}, err
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskLooseObjects, Phase: PhaseBackground})
	rec := TaskRecord{Task: TaskLooseObjects, Phase: PhaseBackground}

	// Step 1: Retire loose objects already covered by local packs (`prune-packed`).
	retireRes, err := pruner.PruneLoose(ctx, repack.PruneLooseOptions{
		RetireCoveredOnly:   true,
		HoldBound:           opts.HoldBound,
		LayoutLockWaitBound: opts.LayoutLockWaitBound,
	})
	if err != nil {
		return rec, err
	}
	step1 := TaskRecord{Task: TaskLooseObjects, Phase: PhaseBackground, Reason: "retire covered loose objects"}
	populateRecordFromRound(&step1, retireRes, nil)
	rec.Substeps = append(rec.Substeps, step1)

	// Step 2: Pack a batch of remaining loose objects while keeping loose copies (`KeepRedundant: true`).
	var notices []string
	rOpts := repack.DefaultRemovalRoundOptions()
	rOpts.Retention = gc.RetentionRetainAll
	rOpts.Rewrite = repack.RewriteLooseBatch
	rOpts.BatchBound = batchSize
	rOpts.KeepRedundant = true
	rOpts.HoldBound = opts.HoldBound
	rOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
	if err := applyWriterSettings(ctx, "LooseObjects", target, opts.Writer, revision.ObjectFilter{}, false, &rOpts, &notices); err != nil {
		return rec, err
	}
	batchRes, err := roundHost.RunRemovalRound(ctx, rOpts)
	if err != nil {
		return rec, err
	}
	step2 := TaskRecord{Task: TaskLooseObjects, Phase: PhaseBackground, Reason: "pack loose batch", Notices: notices}
	populateRecordFromRound(&step2, batchRes, nil)
	rec.Substeps = append(rec.Substeps, step2)

	rec.Notices = notices
	rec.RemovedObjects = slices.Clone(retireRes.Removed)
	rec.WrittenPacks = slices.Clone(batchRes.WrittenPacks)
	rec.Unchanged = step1.Unchanged && step2.Unchanged
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskLooseObjects, Phase: PhaseBackground})
	return rec, nil
}

// ComputeIncrementalRepackBudget computes `secondLargestPackSize + 1`
// (saturating at [math.MaxUint64]) across all observed packs (including
// alternate, keep-marked, promisor, and cruft packs), treating a missing
// second pack as size zero.
func ComputeIncrementalRepackBudget(inv []PackInventoryEntry) uint64 {
	var largest, secondLargest uint64
	for _, entry := range inv {
		sz := entry.Candidate.PackBytes
		if sz > largest {
			secondLargest = largest
			largest = sz
		} else if sz > secondLargest {
			secondLargest = sz
		}
	}
	if secondLargest == math.MaxUint64 {
		return math.MaxUint64
	}
	return secondLargest + 1
}

// IncrementalRepack runs the `incremental-repack` maintenance task.
func IncrementalRepack(ctx context.Context, target Target, opts IncrementalRepackOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in IncrementalRepack is misuse")
	}
	if _, err := target.validateNotEmpty("IncrementalRepack"); err != nil {
		return TaskRecord{}, err
	}
	if opts.HoldBound < 0 || opts.LayoutLockWaitBound < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "IncrementalRepack",
			Option:    "HoldBound/LayoutLockWaitBound",
			Reason:    "lock wait and hold bounds must be non-negative",
		}
	}
	if err := validateWriterBounds("IncrementalRepack", opts.Writer); err != nil {
		return TaskRecord{}, err
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}
	midxHost, err := unwrapObjectCap[MIDXHost](target, "maintenance.MIDXHost", "incremental-repack")
	if err != nil {
		return TaskRecord{}, err
	}
	inspector, err := unwrapObjectCap[PackInspector](target, "maintenance.PackInspector", "incremental-repack")
	if err != nil {
		return TaskRecord{}, err
	}

	if !opts.MultiPackIndexEnabled {
		notice := "skipping incremental-repack task because core.multiPackIndex is disabled"
		emitEvent(ctx, opts.Events, opts.Quiet, Event{
			Kind:    EventNotice,
			Task:    TaskIncrementalRepack,
			Phase:   PhaseBackground,
			Message: notice,
		})
		return TaskRecord{
			Task:      TaskIncrementalRepack,
			Phase:     PhaseBackground,
			Unchanged: true,
			Skipped:   true,
			Reason:    notice,
			Notices:   []string{notice},
		}, nil
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskIncrementalRepack, Phase: PhaseBackground})
	rec := TaskRecord{Task: TaskIncrementalRepack, Phase: PhaseBackground}

	// 1. Nonincremental MIDX write.
	wRes, err := midxHost.WriteMIDX(ctx, midx.CandidateWriteOptions{
		WriteReverseIndex: opts.Writer.WriteReverseIndex,
		MaintWaitBound:    opts.HoldBound,
		LockWaitBound:     opts.LayoutLockWaitBound,
	})
	if err != nil {
		return rec, err
	}
	rec.MIDXResult = &wRes
	rec.WrittenFiles = append(rec.WrittenFiles, wRes.WrittenPaths...)
	rec.Substeps = append(rec.Substeps, TaskRecord{
		Task:         TaskMIDX,
		Phase:        PhaseBackground,
		Unchanged:    wRes.Unchanged,
		Reason:       "write multi-pack-index",
		WrittenFiles: slices.Clone(wRes.WrittenPaths),
		MIDXResult:   &wRes,
	})

	// 2. Covered-pack expiry.
	expOpts := repack.DefaultRemovalRoundOptions()
	expOpts.HoldBound = opts.HoldBound
	expOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
	expRes, err := midxHost.ExpireMIDX(ctx, expOpts)
	if err != nil {
		return rec, err
	}
	expUnchanged := len(expRes.RemovedPacks) == 0 && !expRes.RoundResult.Switched
	rec.MIDXExpireResult = &expRes
	rec.RetiredPacks = append(rec.RetiredPacks, expRes.RemovedPacks...)
	rec.RetainedPacks = append(rec.RetainedPacks, expRes.RetainedPacks...)
	rec.Substeps = append(rec.Substeps, TaskRecord{
		Task:             TaskMIDX,
		Phase:            PhaseBackground,
		Unchanged:        expUnchanged,
		Reason:           "expire covered MIDX packs",
		RetiredPacks:     slices.Clone(expRes.RemovedPacks),
		RetainedPacks:    slices.Clone(expRes.RetainedPacks),
		MIDXExpireResult: &expRes,
	})

	// 3. MIDX batch repack with auto byte budget across all observed packs.
	inv, err := inspector.InspectPackInventory(ctx, true)
	if err != nil {
		return rec, err
	}
	budget := ComputeIncrementalRepackBudget(inv)
	if opts.MaxBudgetBytes > 0 && budget > opts.MaxBudgetBytes {
		budget = opts.MaxBudgetBytes
	}
	var notices []string
	rOpts := repack.DefaultRemovalRoundOptions()
	rOpts.HoldBound = opts.HoldBound
	rOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
	if err := applyWriterSettings(ctx, "IncrementalRepack", target, opts.Writer, revision.ObjectFilter{}, false, &rOpts, &notices); err != nil {
		return rec, err
	}
	batchRes, err := midxHost.RepackMIDXBatch(ctx, budget, rOpts)
	if err != nil {
		return rec, err
	}
	rec.MIDXRepackResult = &batchRes
	rec.WrittenPacks = append(rec.WrittenPacks, batchRes.WrittenPacks...)
	rec.Notices = notices
	rec.Substeps = append(rec.Substeps, TaskRecord{
		Task:             TaskIncrementalRepack,
		Phase:            PhaseBackground,
		Unchanged:        batchRes.Unchanged,
		Reason:           fmt.Sprintf("repack MIDX batch (budget=%d)", budget),
		MIDXRepackResult: &batchRes,
	})
	rec.Unchanged = wRes.Unchanged && expUnchanged && batchRes.Unchanged
	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskIncrementalRepack, Phase: PhaseBackground})
	return rec, nil
}

// GeometricRepack runs the `geometric-repack` maintenance task.
func GeometricRepack(ctx context.Context, target Target, opts GeometricRepackOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in GeometricRepack is misuse")
	}
	if _, err := target.validateNotEmpty("GeometricRepack"); err != nil {
		return TaskRecord{}, err
	}
	factor := cmp.Or(opts.SplitFactor, DefaultGeometricSplitFactor)
	if factor < 2 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "GeometricRepack",
			Option:    "SplitFactor",
			Value:     fmt.Sprintf("%d", opts.SplitFactor),
			Reason:    "geometric split factor must be >= 2",
		}
	}
	if !opts.PruneExpire.Valid() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "GeometricRepack",
			Option:    "PruneExpire",
			Reason:    "invalid PruneExpire cutoff",
		}
	}
	if opts.HoldBound < 0 || opts.LayoutLockWaitBound < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "GeometricRepack",
			Option:    "HoldBound/LayoutLockWaitBound",
			Reason:    "lock wait and hold bounds must be non-negative",
		}
	}
	if err := validateWriterBounds("GeometricRepack", opts.Writer); err != nil {
		return TaskRecord{}, err
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}
	inspector, err := unwrapObjectCap[PackInspector](target, "maintenance.PackInspector", "geometric-repack")
	if err != nil {
		return TaskRecord{}, err
	}
	if _, err := unwrapObjectCap[RemovalRoundRunner](target, "maintenance.RemovalRoundRunner", "geometric-repack"); err != nil {
		return TaskRecord{}, err
	}

	inv, err := inspector.InspectPackInventory(ctx, false)
	if err != nil {
		return TaskRecord{}, err
	}
	var ordinary []repack.PackCandidate
	for _, item := range inv {
		if item.Local && !item.Candidate.Keep && !item.Candidate.Cruft && !item.Candidate.Promisor {
			ordinary = append(ordinary, item.Candidate)
		}
	}
	splitStems, err := repack.SelectGeometricSplit(ordinary, factor)
	if err != nil {
		return TaskRecord{}, err
	}

	evalNow := normalizeEvalTime(opts.EvaluationTime)
	writeMIDX := WriteMIDXNone
	if opts.MultiPackIndexEnabled {
		writeMIDX = WriteMIDXSingle
	}
	var repOpts RepackOptions
	if len(splitStems) > 0 && len(splitStems) < len(ordinary) {
		// Subset geometric repack.
		repOpts = DefaultRepackOptions()
		repOpts.Mode = RewriteModeGeometric
		repOpts.GeometricFactor = factor
		repOpts.RetireRedundant = true
		repOpts.LocalOnly = true
		repOpts.WriteMIDX = writeMIDX
		repOpts.MIDXIncludeCruft = opts.MIDXIncludeCruft
		repOpts.Writer = opts.Writer
		repOpts.EvaluationTime = evalNow
		repOpts.HoldBound = opts.HoldBound
		repOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
		repOpts.Quiet = opts.Quiet
		repOpts.Events = opts.Events
	} else {
		// All packs merge (or <=1 pack): all-into-one repack with cruft separation and
		// `gc.pruneExpire` cutoff.
		pruneCut := opts.PruneExpire
		if !pruneCut.IsSet() {
			pruneCut = gitdate.DaysAgoCutoff(evalNow, DefaultPruneExpireDays)
		}
		repOpts = DefaultRepackOptions()
		repOpts.Mode = RewriteModeAllIntoOne
		repOpts.RetireRedundant = true
		repOpts.LocalOnly = true
		if opts.CruftPacks {
			repOpts.CruftPacks = true
			repOpts.CruftExpire = pruneCut
			repOpts.MaxCruftSize = opts.MaxCruftSize
			repOpts.ExpireToPrefix = opts.ExpireToPrefix
		} else {
			repOpts.LoosenUnreachable = true
			repOpts.LoosenExpire = pruneCut
		}
		repOpts.WriteMIDX = writeMIDX
		repOpts.MIDXIncludeCruft = opts.MIDXIncludeCruft
		repOpts.RecentObjects = opts.RecentObjects
		repOpts.Writer = opts.Writer
		repOpts.EvaluationTime = evalNow
		repOpts.HoldBound = opts.HoldBound
		repOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
		repOpts.Quiet = opts.Quiet
		repOpts.Events = opts.Events
	}

	rec, err := Repack(ctx, target, repOpts)
	rec.Task = TaskGeometricRepack
	return rec, err
}

// RunMIDX executes an explicit MIDX write, expire, or verify task.
func RunMIDX(ctx context.Context, target Target, opts MIDXTaskOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in RunMIDX is misuse")
	}
	if _, err := target.validateNotEmpty("RunMIDX"); err != nil {
		return TaskRecord{}, err
	}
	if !opts.Action.Valid() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "RunMIDX",
			Option:    "Action",
			Reason:    "unknown MIDX action",
		}
	}
	splitFactor := cmp.Or(opts.GeometricSplitFactor, 2)
	newLayerThresh := cmp.Or(opts.NewLayerThreshold, 8)
	if splitFactor < 2 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "RunMIDX",
			Option:    "GeometricSplitFactor",
			Value:     fmt.Sprintf("%d", opts.GeometricSplitFactor),
			Reason:    "MIDX split factor must be >= 2",
		}
	}
	if newLayerThresh < 1 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "RunMIDX",
			Option:    "NewLayerThreshold",
			Value:     fmt.Sprintf("%d", opts.NewLayerThreshold),
			Reason:    "MIDX new-layer threshold must be >= 1",
		}
	}
	if opts.HoldBound < 0 || opts.LayoutLockWaitBound < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "RunMIDX",
			Option:    "HoldBound/LayoutLockWaitBound",
			Reason:    "lock wait and hold bounds must be non-negative",
		}
	}
	if opts.Action == MIDXActionWrite {
		candOpts := midx.CandidateWriteOptions{
			Incremental:          opts.Incremental,
			Compact:              opts.Compact,
			CompactFrom:          opts.CompactFrom,
			CompactTo:            opts.CompactTo,
			Geometric:            opts.Geometric,
			GeometricSplitFactor: splitFactor,
			NewLayerThreshold:    newLayerThresh,
			WriteReverseIndex:    opts.WriteReverseIndex || opts.WriteBitmap,
			PackSubset:           opts.PackSubset,
			PreferredPack:        opts.PreferredPack,
			MaintWaitBound:       opts.HoldBound,
			LockWaitBound:        opts.LayoutLockWaitBound,
		}
		if _, _, mErr := midx.ValidateCandidateWriteOptions(candOpts, "RunMIDX"); mErr != nil {
			return TaskRecord{}, mErr
		}
		if opts.WriteBitmap {
			if bErr := bitmap.ValidateWriteOptions(opts.BitmapOptions); bErr != nil {
				return TaskRecord{}, bErr
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	midxHost, err := unwrapObjectCap[MIDXHost](target, "maintenance.MIDXHost", "midx")
	if err != nil {
		return TaskRecord{}, err
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskMIDX, Phase: PhaseBackground})
	rec := TaskRecord{Task: TaskMIDX, Phase: PhaseBackground}

	switch opts.Action {
	case MIDXActionVerify:
		rep, vErr := midxHost.VerifyMIDX(ctx)
		if vErr != nil {
			return rec, vErr
		}
		rec.MIDXVerifyReport = &rep
		rec.Unchanged = true

	case MIDXActionExpire:
		rOpts := repack.DefaultRemovalRoundOptions()
		rOpts.HoldBound = opts.HoldBound
		rOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
		expRes, eErr := midxHost.ExpireMIDX(ctx, rOpts)
		if eErr != nil {
			return rec, eErr
		}
		rec.MIDXExpireResult = &expRes
		rec.RetiredPacks = slices.Clone(expRes.RemovedPacks)
		rec.RetainedPacks = slices.Clone(expRes.RetainedPacks)
		rec.Unchanged = len(expRes.RemovedPacks) == 0 && !expRes.RoundResult.Switched

	case MIDXActionWrite:
		wRes, wErr := midxHost.WriteMIDX(ctx, midx.CandidateWriteOptions{
			Incremental:          opts.Incremental,
			Compact:              opts.Compact,
			CompactFrom:          opts.CompactFrom,
			CompactTo:            opts.CompactTo,
			Geometric:            opts.Geometric,
			GeometricSplitFactor: splitFactor,
			NewLayerThreshold:    newLayerThresh,
			WriteReverseIndex:    opts.WriteReverseIndex || opts.WriteBitmap,
			PackSubset:           opts.PackSubset,
			PreferredPack:        opts.PreferredPack,
			MaintWaitBound:       opts.HoldBound,
			LockWaitBound:        opts.LayoutLockWaitBound,
		})
		if wErr != nil {
			return rec, wErr
		}
		rec.MIDXResult = &wRes
		rec.WrittenFiles = append(rec.WrittenFiles, wRes.WrittenPaths...)
		rec.RemovedFiles = append(rec.RemovedFiles, wRes.RemovedPaths...)
		rec.RetainedFiles = append(rec.RetainedFiles, wRes.RetainedPaths...)
		rec.Unchanged = wRes.Unchanged

		if opts.WriteBitmap && (!wRes.Unchanged || wRes.Checksum.IsSet()) {
			bmRec, bErr := WriteBitmaps(ctx, target, BitmapTaskOptions{
				BitmapConfig: BitmapConfig{
					PreferMIDX:        true,
					Build:             opts.BitmapOptions,
					ScanTargetCommits: true,
					ReadReverseIndex:  true,
					IgnoreCorruptRev:  true,
				},
				ExecutionOptions: ExecutionOptions{
					HoldBound: opts.HoldBound,
					Quiet:     opts.Quiet,
					Events:    opts.Events,
				},
			})
			if bErr != nil {
				return rec, bErr
			}
			rec.Substeps = append(rec.Substeps, bmRec)
			rec.MIDXBitmapResult = bmRec.MIDXBitmapResult
			rec.WrittenFiles = append(rec.WrittenFiles, bmRec.WrittenFiles...)
			rec.RewrittenFiles = append(rec.RewrittenFiles, bmRec.RewrittenFiles...)
			rec.Unchanged = false
		}
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskMIDX, Phase: PhaseBackground})
	return rec, nil
}

// RunCommitGraph writes (and optionally expires) commit-graph files under a
// shared maintenance hold.
func RunCommitGraph(ctx context.Context, target Target, opts CommitGraphTaskOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in RunCommitGraph is misuse")
	}
	effFmt, err := target.validateNotEmpty("RunCommitGraph")
	if err != nil {
		return TaskRecord{}, err
	}
	if opts.HoldBound < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "RunCommitGraph",
			Option:    "HoldBound",
			Reason:    "hold bound must be non-negative",
		}
	}
	if err := opts.Write.Validate(); err != nil {
		return TaskRecord{}, err
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	if opts.EnforceEnableGate && !opts.Enabled {
		return TaskRecord{
			Task:      TaskCommitGraph,
			Phase:     PhaseBackground,
			Unchanged: true,
			Skipped:   true,
			Reason:    "core.commitGraph=false disables native commit-graph task",
		}, nil
	}

	cgWriter, err := unwrapObjectCap[CommitGraphWriter](target, "maintenance.CommitGraphWriter", "commit-graph")
	if err != nil {
		return TaskRecord{}, err
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskCommitGraph, Phase: PhaseBackground})
	rec := TaskRecord{Task: TaskCommitGraph, Phase: PhaseBackground}

	wOpts := opts.Write
	var wRes CommitGraphWriteResult
	err = cgWriter.HoldMaintenance(ctx, gc.LockShared, opts.HoldBound, func(heldCtx context.Context, hold gc.MaintenanceHold) error {
		if wOpts.Selection == commitgraph.SelectReachable && len(wOpts.Commits) == 0 && len(wOpts.PackIndexes) == 0 {
			if boundary, bErr := shallow.ResolveBoundary(heldCtx, effFmt, nil, target.RawObjects()); bErr != nil {
				return bErr
			} else if len(boundary) == 0 && target.RawReferences() != nil {
				refScanner, hasSc := reference.UnwrapAs[reference.Scanner](target.RawReferences())
				if !hasSc || refScanner == nil {
					return &reference.CapabilityUnavailableError{
						Capability: "reference.Scanner",
						Subject:    "RunCommitGraph",
					}
				}
				tips, tErr := commitgraph.CollectReachableTips(heldCtx, refScanner, target.RawObjects())
				if tErr != nil {
					return tErr
				}
				wOpts.Commits = tips
			}
		}
		var wErr error
		wRes, wErr = cgWriter.WriteCommitGraphHeld(heldCtx, wOpts, hold)
		return wErr
	})
	if err != nil {
		return rec, err
	}
	rec.CommitGraphResult = &wRes
	rec.WrittenFiles = append(rec.WrittenFiles, wRes.Summary.Written...)
	rec.SupersededFiles = append(rec.SupersededFiles, wRes.Summary.LeftForExpiry...)
	rec.RemovedFiles = append(rec.RemovedFiles, wRes.Summary.Removed...)
	rec.Unchanged = wRes.NoOp

	if opts.Expire {
		expSum, eErr := cgWriter.ExpireCommitGraph(ctx, CommitGraphExpireOptions{
			ExpireBefore: opts.ExpireCutoff,
		})
		if eErr != nil {
			return rec, eErr
		}
		rec.CommitGraphExpire = &expSum
		rec.RemovedFiles = append(rec.RemovedFiles, expSum.Removed...)
		if len(expSum.Removed) > 0 {
			rec.Unchanged = false
		}
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskCommitGraph, Phase: PhaseBackground})
	return rec, nil
}

// WriteBitmaps builds and atomically publishes a `.bitmap` sidecar over a
// durably installed MIDX or pack under a shared maintenance hold.
func WriteBitmaps(ctx context.Context, target Target, opts BitmapTaskOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in WriteBitmaps is misuse")
	}
	effFmt, err := target.validateNotEmpty("WriteBitmaps")
	if err != nil {
		return TaskRecord{}, err
	}
	if opts.HoldBound < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "WriteBitmaps",
			Option:    "HoldBound",
			Reason:    "hold bound must be non-negative",
		}
	}
	if opts.PackStem != "" {
		if _, sErr := validatePackStemOption("WriteBitmaps", "PackStem", opts.PackStem); sErr != nil {
			return TaskRecord{}, sErr
		}
	}
	if err := bitmap.ValidateWriteOptions(opts.Build); err != nil {
		return TaskRecord{}, err
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	bmWriter, err := unwrapObjectCap[BitmapWriter](target, "maintenance.BitmapWriter", "write-bitmaps")
	if err != nil {
		return TaskRecord{}, err
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskStart, Task: TaskWriteBitmaps, Phase: PhaseBackground})
	rec := TaskRecord{Task: TaskWriteBitmaps, Phase: PhaseBackground}

	err = bmWriter.HoldMaintenance(ctx, gc.LockShared, opts.HoldBound, func(heldCtx context.Context, hold gc.MaintenanceHold) error {
		boundary, bErr := shallow.ResolveBoundary(heldCtx, effFmt, nil, target.RawObjects())
		if bErr != nil {
			return bErr
		}
		if len(boundary) > 0 {
			return &bitmap.WritingRefusedError{
				Target: cmp.Or(opts.PackStem, "objects/pack"),
				Reason: "shallow repository cannot build full-DAG reachability bitmaps",
			}
		}
		buildOpts := opts.Build
		if len(buildOpts.PseudoMergeGroups) > 0 && len(buildOpts.References) == 0 && target.RawReferences() != nil {
			refScanner, hasSc := reference.UnwrapAs[reference.Scanner](target.RawReferences())
			if !hasSc || refScanner == nil {
				return &reference.CapabilityUnavailableError{
					Capability: "reference.Scanner",
					Subject:    "WriteBitmaps",
				}
			}
			var refTips []bitmap.ReferenceTip
			if rErr := refScanner.Each(heldCtx, "", func(r reference.Ref) error {
				if !r.Broken && r.Value.IsDirect() && !r.Value.TargetID().IsNull() {
					refTips = append(refTips, bitmap.ReferenceTip{Name: r.Name, TargetID: r.Value.TargetID()})
				}
				return nil
			}); rErr != nil {
				return rErr
			}
			buildOpts.References = refTips
		}

		if opts.PackStem != "" {
			pRes, pErr := bmWriter.WritePackBitmapHeld(heldCtx, opts.PackStem, PackBitmapWriteOptions{
				Build:             buildOpts,
				ScanTargetCommits: opts.ScanTargetCommits,
				ReadReverseIndex:  opts.ReadReverseIndex,
				IgnoreCorruptRev:  opts.IgnoreCorruptRev,
			}, hold)
			if pErr != nil {
				return pErr
			}
			rec.PackBitmapResult = &pRes
			rec.WrittenFiles = append(rec.WrittenFiles, pRes.Summary.Written...)
			rec.RewrittenFiles = append(rec.RewrittenFiles, pRes.Summary.Rewritten...)
			rec.SupersededFiles = append(rec.SupersededFiles, pRes.Summary.Superseded...)
			return nil
		}

		if opts.PreferMIDX {
			mRes, mErr := bmWriter.WriteMIDXBitmapHeld(heldCtx, MIDXBitmapWriteOptions{
				Build:             buildOpts,
				ScanTargetCommits: opts.ScanTargetCommits,
			}, hold)
			if mErr == nil {
				rec.MIDXBitmapResult = &mRes
				rec.WrittenFiles = append(rec.WrittenFiles, mRes.Summary.Written...)
				rec.RewrittenFiles = append(rec.RewrittenFiles, mRes.Summary.Rewritten...)
				rec.SupersededFiles = append(rec.SupersededFiles, mRes.Summary.Superseded...)
				return nil
			}
			var wrRefused *bitmap.WritingRefusedError
			if !errors.As(mErr, &wrRefused) || wrRefused.Reason != "no active multi-pack-index present" {
				return mErr
			}
		}

		stems, lErr := bmWriter.ListPackFileStems(heldCtx)
		if lErr != nil {
			return lErr
		}
		if len(stems) != 1 {
			return &bitmap.WritingRefusedError{
				Target: "objects/pack",
				Reason: fmt.Sprintf("single-pack bitmap writing requires active MIDX or exactly 1 local pack (found %d)", len(stems)),
			}
		}
		pRes, pErr := bmWriter.WritePackBitmapHeld(heldCtx, stems[0], PackBitmapWriteOptions{
			Build:             buildOpts,
			ScanTargetCommits: opts.ScanTargetCommits,
			ReadReverseIndex:  opts.ReadReverseIndex,
			IgnoreCorruptRev:  opts.IgnoreCorruptRev,
		}, hold)
		if pErr != nil {
			return pErr
		}
		rec.PackBitmapResult = &pRes
		rec.WrittenFiles = append(rec.WrittenFiles, pRes.Summary.Written...)
		rec.RewrittenFiles = append(rec.RewrittenFiles, pRes.Summary.Rewritten...)
		rec.SupersededFiles = append(rec.SupersededFiles, pRes.Summary.Superseded...)
		return nil
	})
	if err != nil {
		return rec, err
	}

	emitEvent(ctx, opts.Events, opts.Quiet, Event{Kind: EventTaskDone, Task: TaskWriteBitmaps, Phase: PhaseBackground})
	return rec, nil
}

// GC executes the complete `gc` composition (both foreground and background
// phases) synchronously.
func GC(ctx context.Context, target Target, opts GCOptions) (TaskRecord, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in GC is misuse")
	}
	effFmt, err := target.validateNotEmpty("GC")
	if err != nil {
		return TaskRecord{}, err
	}
	if !opts.KeepPackMode.Valid() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "GC",
			Option:    "KeepPackMode",
			Reason:    "invalid keep-pack mode",
		}
	}
	if opts.PackRefs > PackRefsNotBare {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "GC",
			Option:    "PackRefs",
			Reason:    "invalid PackRefsSelect",
		}
	}
	if !opts.PruneExpire.Valid() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "GC",
			Option:    "PruneExpire",
			Reason:    "invalid PruneExpire cutoff",
		}
	}
	if !opts.RerereCutoffs.Resolved.Valid() || !opts.RerereCutoffs.Unresolved.Valid() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "GC",
			Option:    "RerereCutoffs",
			Reason:    "invalid rerere expiry cutoff",
		}
	}
	if opts.FilterToPrefix != "" && opts.Filter.IsZero() {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "GC",
			Option:    "FilterToPrefix",
			Value:     opts.FilterToPrefix,
			Reason:    "FilterToPrefix requires an object filter",
		}
	}
	if opts.HoldBound < 0 || opts.LayoutLockWaitBound < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "GC",
			Option:    "HoldBound/LayoutLockWaitBound",
			Reason:    "lock wait and hold bounds must be non-negative",
		}
	}
	if opts.AggressiveWindow < 0 || opts.AggressiveDepth < 0 {
		return TaskRecord{}, &InvalidOptionsError{
			Operation: "GC",
			Option:    "AggressiveWindow/AggressiveDepth",
			Reason:    "aggressive window and depth must be non-negative",
		}
	}
	if err := validateWriterBounds("GC", opts.Writer); err != nil {
		return TaskRecord{}, err
	}
	if opts.WriteCommitGraph && opts.CommitGraphEnabled {
		if err := opts.CommitGraphWrite.Validate(); err != nil {
			return TaskRecord{}, err
		}
	}
	if opts.PruneReflogs {
		if _, err := compileHistoryPolicy("GC", "History.Rules", opts.History, nil); err != nil {
			return TaskRecord{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return TaskRecord{}, err
	}

	var autoDec *TaskDecision
	if opts.Auto {
		dec, dErr := PlanGCThreshold(ctx, target, opts.GCAuto, opts.GCAutoPackLimit)
		if dErr != nil {
			return TaskRecord{}, dErr
		}
		if !dec.Due {
			return TaskRecord{
				Task:      TaskGC,
				Phase:     PhaseBackground,
				Unchanged: true,
				Skipped:   true,
				Reason:    dec.Reason,
			}, nil
		}
		if !isNilPreAutoGCHook(opts.PreAutoGC) {
			hDec, hErr := opts.PreAutoGC.EvaluatePreAutoGC(ctx, PreAutoGCInput{
				Format:   effFmt,
				Task:     TaskGC,
				Phase:    PhaseForeground,
				Decision: dec,
			})
			if hErr != nil {
				return TaskRecord{}, hErr
			}
			if !hDec.Allowed {
				refusal := &HookRefusedError{
					Task:     TaskGC,
					Phase:    PhaseForeground,
					ExitCode: hDec.ExitCode,
					Stdout:   slices.Clone(hDec.Stdout),
					Stderr:   slices.Clone(hDec.Stderr),
					Reason:   hDec.Reason,
				}
				return TaskRecord{
					Task:        TaskGC,
					Phase:       PhaseForeground,
					Unchanged:   true,
					Skipped:     true,
					HookRefusal: refusal,
					Reason:      refusal.Error(),
				}, nil
			}
		}
		autoDec = &dec
	}

	rec := TaskRecord{Task: TaskGC, Phase: PhaseBackground}
	fgRec, err := runGCForegroundPhase(ctx, target, opts)
	if err != nil {
		rec.Substeps = append(rec.Substeps, fgRec.Substeps...)
		return rec, err
	}
	rec.Substeps = append(rec.Substeps, fgRec.Substeps...)

	bgRec, err := runGCBackgroundPhase(ctx, target, opts, autoDec)
	rec.Substeps = append(rec.Substeps, bgRec.Substeps...)
	rec.WrittenPacks = append(rec.WrittenPacks, bgRec.WrittenPacks...)
	rec.RetiredPacks = append(rec.RetiredPacks, bgRec.RetiredPacks...)
	rec.RemovedObjects = append(rec.RemovedObjects, bgRec.RemovedObjects...)
	rec.RetainedObjects = append(rec.RetainedObjects, bgRec.RetainedObjects...)
	rec.LoosenedObjects = append(rec.LoosenedObjects, bgRec.LoosenedObjects...)
	rec.ExportedPacks = append(rec.ExportedPacks, bgRec.ExportedPacks...)
	rec.ExcludedPacks = slices.Clone(bgRec.ExcludedPacks)
	rec.WrittenFiles = append(rec.WrittenFiles, fgRec.WrittenFiles...)
	rec.WrittenFiles = append(rec.WrittenFiles, bgRec.WrittenFiles...)
	rec.RemovedFiles = append(rec.RemovedFiles, bgRec.RemovedFiles...)
	rec.Notices = append(rec.Notices, bgRec.Notices...)
	rec.RoundResult = bgRec.RoundResult
	rec.CommitGraphResult = bgRec.CommitGraphResult
	rec.Unchanged = fgRec.Unchanged && bgRec.Unchanged
	return rec, err
}

func shouldRunGCPackRefs(ctx context.Context, target Target, mode PackRefsSelect) (bool, error) {
	switch mode {
	case PackRefsDisabled:
		return false, nil
	case PackRefsEnabled:
		return true, nil
	case PackRefsNotBare:
		wt, err := target.resolveWorktree(ctx)
		if err != nil {
			return false, err
		}
		return wt != nil, nil
	default:
		return false, &InvalidOptionsError{
			Operation: "GC",
			Option:    "PackRefs",
			Reason:    "invalid PackRefsSelect",
		}
	}
}

func runGCForegroundPhase(ctx context.Context, target Target, opts GCOptions) (TaskRecord, error) {
	rec := TaskRecord{Task: TaskGC, Phase: PhaseForeground, Unchanged: true}
	doPackRefs, err := shouldRunGCPackRefs(ctx, target, opts.PackRefs)
	if err != nil {
		return rec, err
	}
	if doPackRefs && (target.RawReferences() != nil || target.References() != nil) {
		_, hasFiles := unwrapFilesRefPacker(target)
		_, hasRT := unwrapReftableCompactor(target)
		if hasFiles || hasRT {
			prOpts := DefaultPackRefsTaskOptions()
			prOpts.All = true
			prOpts.Prune = true
			prOpts.Auto = opts.Auto
			if opts.LayoutLockWaitBound > 0 {
				prOpts.LooseLockTimeout = opts.LayoutLockWaitBound
				prOpts.PackedLockTimeout = opts.LayoutLockWaitBound
			}
			prOpts.Quiet = opts.Quiet
			prOpts.Events = opts.Events
			prRec, pErr := PackRefs(ctx, target, prOpts)
			if pErr != nil {
				return rec, pErr
			}
			rec.Substeps = append(rec.Substeps, prRec)
			rec.Unchanged = rec.Unchanged && prRec.Unchanged
		}
	}

	if opts.PruneReflogs && target.RawReferences() != nil {
		if _, hasDeleter := reference.UnwrapAs[reflog.Deleter](target.References()); hasDeleter {
			hOpts := HistoryExpiryOptions{
				HistoryConfig: HistoryConfig{
					All: true,
				},
				Policy: opts.History,
				ExecutionOptions: ExecutionOptions{
					EvaluationTime: opts.EvaluationTime,
					Quiet:          opts.Quiet,
					Events:         opts.Events,
				},
			}
			if opts.LayoutLockWaitBound > 0 {
				hOpts.LockTimeout = opts.LayoutLockWaitBound
			}
			hRec, hErr := ExpireHistory(ctx, target, hOpts)
			if hErr != nil {
				return rec, hErr
			}
			rec.Substeps = append(rec.Substeps, hRec)
			rec.Unchanged = rec.Unchanged && hRec.Unchanged
		}
	}
	return rec, nil
}

func runGCBackgroundPhase(ctx context.Context, target Target, opts GCOptions, preEvaluated *TaskDecision) (TaskRecord, error) {
	rec := TaskRecord{Task: TaskGC, Phase: PhaseBackground, Unchanged: true}

	if opts.PruneWorktrees {
		if mgr, err := target.resolveWorktreeManager("gc-worktree-prune"); err == nil && mgr != nil {
			wtRec, wErr := PruneWorktrees(ctx, target, WorktreePruneOptions{
				Cutoff: opts.WorktreePruneCutoff,
				Quiet:  opts.Quiet,
				Events: opts.Events,
			})
			if wErr != nil {
				return rec, wErr
			}
			rec.Substeps = append(rec.Substeps, wtRec)
			rec.Unchanged = rec.Unchanged && wtRec.Unchanged
		}
	}

	if opts.ExpireRerere && target.RerereStore() != nil {
		rrRec, rErr := ExpireRerere(ctx, target, RerereGCOptions{
			Cutoffs:       opts.RerereCutoffs,
			LockWaitBound: opts.LayoutLockWaitBound,
			Quiet:         opts.Quiet,
			Events:        opts.Events,
		})
		if rErr != nil {
			return rec, rErr
		}
		rec.Substeps = append(rec.Substeps, rrRec)
		rec.Unchanged = rec.Unchanged && rrRec.Unchanged
	}

	// Physical pack rewrite & unreachable-object collection when the object store
	// exposes physical pack capabilities.
	roundHost, hostErr := unwrapObjectCap[RemovalRoundRunner](target, "maintenance.RemovalRoundRunner", "gc")
	if hostErr == nil && roundHost != nil {
		evalNow := normalizeEvalTime(opts.EvaluationTime)
		pruneCut := opts.PruneExpire
		if !pruneCut.IsSet() {
			pruneCut = gitdate.DaysAgoCutoff(evalNow, DefaultPruneExpireDays)
		}

		looseOnly := false
		if opts.Auto {
			dec := preEvaluated
			if dec == nil {
				d, dErr := PlanGCThreshold(ctx, target, opts.GCAuto, opts.GCAutoPackLimit)
				if dErr != nil {
					return rec, dErr
				}
				dec = &d
			}
			looseOnly = dec.LooseOnlyDue
		}

		writerCfg := opts.Writer
		if opts.Aggressive {
			writerCfg.Window = cmp.Or(opts.AggressiveWindow, DefaultAggressiveWindow)
			writerCfg.Depth = cmp.Or(opts.AggressiveDepth, DefaultAggressiveDepth)
			writerCfg.DisableReuseDeltas = true
		}

		var repRec TaskRecord
		var rErr error
		if looseOnly {
			// loose-into-one rewrite, no bitmap writing, followed by expired unreachable
			// loose pruning.
			repOpts := DefaultRepackOptions()
			repOpts.Mode = RewriteModeLooseIntoOne
			repOpts.RetireRedundant = true
			repOpts.LocalOnly = true
			repOpts.WriteBitmaps = false
			repOpts.Writer = writerCfg
			repOpts.EvaluationTime = evalNow
			repOpts.HoldBound = opts.HoldBound
			repOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
			repOpts.Quiet = opts.Quiet
			repOpts.Events = opts.Events
			repRec, rErr = Repack(ctx, target, repOpts)
			if rErr != nil {
				return rec, rErr
			}
			rec.Substeps = append(rec.Substeps, repRec)
			rec.RoundResult = repRec.RoundResult
			rec.WrittenPacks = append(rec.WrittenPacks, repRec.WrittenPacks...)
			rec.RetiredPacks = append(rec.RetiredPacks, repRec.RetiredPacks...)
			rec.RemovedObjects = append(rec.RemovedObjects, repRec.RemovedObjects...)
			rec.RetainedObjects = append(rec.RetainedObjects, repRec.RetainedObjects...)
			rec.LoosenedObjects = append(rec.LoosenedObjects, repRec.LoosenedObjects...)
			rec.ExcludedPacks = slices.Clone(repRec.ExcludedPacks)
			rec.Notices = append(rec.Notices, repRec.Notices...)
			rec.Unchanged = rec.Unchanged && repRec.Unchanged
		} else {
			// Compute pack exclusions from explicit names, keep-pack mode, and auto pack limit.
			var inv []PackInventoryEntry
			if insp, iErr := unwrapObjectCap[PackInspector](target, "maintenance.PackInspector", "gc"); iErr == nil && insp != nil {
				inv, rErr = insp.InspectPackInventory(ctx, false)
				if rErr != nil {
					return rec, rErr
				}
			}
			excluded := selectPackExclusions(
				inv,
				opts.ExcludedPacks,
				opts.KeepPackMode,
				opts.BigPackThreshold,
				opts.Auto,
				opts.GCAutoPackLimit,
			)
			repOpts := DefaultRepackOptions()
			repOpts.Mode = RewriteModeAllIntoOne
			repOpts.RetireRedundant = true
			repOpts.LocalOnly = true
			repOpts.ExcludedPacks = excluded
			repOpts.KeepPackMode = KeepPackDisableThreshold // already resolved in `excluded`
			repOpts.Filter = opts.Filter
			repOpts.SparsePatternParser = opts.SparsePatternParser
			repOpts.FilterToPrefix = opts.FilterToPrefix
			if opts.CruftPacks {
				repOpts.CruftPacks = true
				repOpts.CruftExpire = pruneCut
				repOpts.MaxCruftSize = opts.MaxCruftSize
				repOpts.CombineCruftBelowBytes = opts.CombineCruftBelowBytes
				repOpts.ExpireToPrefix = opts.ExpireToPrefix
			} else {
				repOpts.LoosenUnreachable = true
				repOpts.LoosenExpire = pruneCut
				repOpts.ExpireToPrefix = opts.ExpireToPrefix
			}
			repOpts.RecentObjects = opts.RecentObjects
			repOpts.Writer = writerCfg
			repOpts.EvaluationTime = evalNow
			repOpts.HoldBound = opts.HoldBound
			repOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
			repOpts.Quiet = opts.Quiet
			repOpts.Events = opts.Events
			repRec, rErr = Repack(ctx, target, repOpts)
			if rErr != nil {
				return rec, rErr
			}
			rec.Substeps = append(rec.Substeps, repRec)
			rec.RoundResult = repRec.RoundResult
			rec.WrittenPacks = append(rec.WrittenPacks, repRec.WrittenPacks...)
			rec.RetiredPacks = append(rec.RetiredPacks, repRec.RetiredPacks...)
			rec.RemovedObjects = append(rec.RemovedObjects, repRec.RemovedObjects...)
			rec.RetainedObjects = append(rec.RetainedObjects, repRec.RetainedObjects...)
			rec.LoosenedObjects = append(rec.LoosenedObjects, repRec.LoosenedObjects...)
			rec.ExportedPacks = append(rec.ExportedPacks, repRec.ExportedPacks...)
			rec.ExcludedPacks = slices.Clone(repRec.ExcludedPacks)
			rec.Notices = append(rec.Notices, repRec.Notices...)
			rec.Unchanged = rec.Unchanged && repRec.Unchanged
		}

		// prune expired unreachable loose objects after repacking whenever `pruneCut`
		// is not never-expire.
		if pruneCut.IsSet() && pruneCut.Kind != gitdate.ExpiryNever {
			if _, hasPruner := unwrapObjectCap[LoosePruner](target, "maintenance.LoosePruner", "gc"); hasPruner == nil {
				pRec, pErr := Prune(ctx, target, PruneOptions{
					PruneConfig: PruneConfig{
						Expire:          pruneCut,
						ExpireToPrefix:  opts.ExpireToPrefix,
						ExcludePromisor: roundHost.PromisorConfigured(),
					},
					RecentObjects: opts.RecentObjects,
					ExecutionOptions: ExecutionOptions{
						EvaluationTime:      evalNow,
						HoldBound:           opts.HoldBound,
						LayoutLockWaitBound: opts.LayoutLockWaitBound,
						Quiet:               opts.Quiet,
						Events:              opts.Events,
					},
				})
				if pErr != nil {
					return rec, pErr
				}
				rec.Substeps = append(rec.Substeps, pRec)
				rec.RemovedObjects = object.NormalizeIDSet(append(rec.RemovedObjects, pRec.RemovedObjects...))
				rec.ExportedPacks = append(rec.ExportedPacks, pRec.ExportedPacks...)
				rec.RemovedFiles = append(rec.RemovedFiles, pRec.RemovedFiles...)
				rec.Unchanged = rec.Unchanged && pRec.Unchanged
			}
		}

		// remove unreferenced temporary/staged pack artifacts without discarding an
		// authoritative `.idx` whose `.pack` is missing.
		if cleaner, cErr := unwrapObjectCap[PackGarbageCleaner](target, "maintenance.PackGarbageCleaner", "gc"); cErr == nil && cleaner != nil {
			temps, orphans, gErr := cleaner.CleanPackGarbage(ctx, opts.HoldBound)
			if gErr != nil {
				return rec, gErr
			}
			if len(temps) > 0 || len(orphans) > 0 {
				cleaned := slices.Concat(temps, orphans)
				rec.RemovedFiles = append(rec.RemovedFiles, cleaned...)
				rec.Substeps = append(rec.Substeps, TaskRecord{
					Task:         TaskGC,
					Phase:        PhaseBackground,
					Reason:       "clean pack garbage",
					RemovedFiles: cleaned,
				})
				rec.Unchanged = false
			}
		}

		// reachable commit-graph writing when `gc.writeCommitGraph` and
		// `core.commitGraph` enable it.
		if opts.WriteCommitGraph && opts.CommitGraphEnabled {
			cgOpts := CommitGraphTaskOptions{
				CommitGraphConfig: CommitGraphConfig{
					Write: opts.CommitGraphWrite,
				},
				Enabled:           true,
				EnforceEnableGate: true,
				ExecutionOptions: ExecutionOptions{
					HoldBound: opts.HoldBound,
					Quiet:     opts.Quiet,
					Events:    opts.Events,
				},
			}
			cgRec, cgErr := RunCommitGraph(ctx, target, cgOpts)
			if cgErr != nil {
				return rec, cgErr
			}
			rec.Substeps = append(rec.Substeps, cgRec)
			rec.CommitGraphResult = cgRec.CommitGraphResult
			rec.WrittenFiles = append(rec.WrittenFiles, cgRec.WrittenFiles...)
			rec.Unchanged = rec.Unchanged && cgRec.Unchanged
		}
	}

	return rec, nil
}
