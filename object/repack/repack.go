// Package repack provides store-agnostic pack, loose, and multi-pack-index
// compaction, removal-round execution, pack-selection policies, promisor
// eviction, and object deletion over narrow PackHost capabilities.
//
// Loose-object access, reader-pin deferral, pack modification-time bumping, and
// filesystem-specific coordination (such as alternates, info/packs, durable
// barriers, and stale temporary artifact cleanup) are expressed through
// optional capability interfaces discovered on PackHost rather than required
// methods, allowing pack-only and non-filesystem hosts to reuse the engine
// without stubbing unsupported operations.
package repack

import (
	"cmp"
	"context"
	"math"
	"strconv"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/pack"
)

// RewriteSelection selects the physical rewrite strategy for a removal round.
type RewriteSelection uint8

// Physical rewrite strategies for [RemovalRoundOptions].
const (
	RewriteNone RewriteSelection = iota
	RewriteLooseIntoOne
	RewriteAllIntoOne
	RewriteGeometric
	RewriteRetireCovered
	RewriteLoosenUnreachable
	RewriteKeepUnreachable
	RewritePackLooseUnreachable
	RewriteFilterOut
	RewritePromisorEviction
	RewriteLooseBatch
	RewriteMIDXBatch
)

var rewriteNames = [...]string{
	"none", "loose-into-one", "all-into-one", "geometric", "retire-covered",
	"loosen-unreachable", "keep-unreachable", "pack-loose-unreachable",
	"filter-out", "promisor-eviction", "loose-batch", "midx-batch",
}

// Valid reports whether s is a defined [RewriteSelection].
func (s RewriteSelection) Valid() bool { return int(s) < len(rewriteNames) }

// String returns the canonical name of s.
func (s RewriteSelection) String() string {
	if s.Valid() {
		return rewriteNames[s]
	}
	return "unknown"
}

// RemovalRoundOptions configures a store-agnostic object removal and repack round.
//
// When Pack is left at its zero value, [DefaultRemovalRoundOptions]'s pack
// writer defaults ([pack.DefaultWriteOptions]) are applied automatically so
// zero-value options do not silently emit uncompressed zero-delta packs.
type RemovalRoundOptions struct {
	RootSources              []gc.RootSource
	GracePeriod              time.Duration
	ExpiryCutoff             time.Time
	ExpireAll                bool
	HoldBound                time.Duration
	LayoutLockWaitBound      time.Duration
	Retention                gc.RetentionMode
	Rewrite                  RewriteSelection
	UnderlyingRewrite        RewriteSelection
	Selector                 PackSelector
	GeometricFactor          int
	BatchBound               int
	Filter                   func(id object.ID, kind object.Kind, size uint64) bool
	RequireFilterDestination bool
	SeparateCruft            bool
	KeepRedundant            bool
	CopyKeptObjects          bool
	WriteMIDX                bool
	WriteBitmap              bool
	PackWriteReverseIndex    bool
	FilterToPrefix           string
	ExtraFilterExportIDs     []object.ID
	ExpireToPrefix           string
	LoosenCutoff             time.Time
	MaxCruftPackSize         uint64
	CruftCombineBelowBytes   uint64
	ExcludedPacks            []string
	RetirementCandidates     []string
	PromisorIdentities       []string
	EvictedRefName           string
	CoverageMap              map[object.ID]string
	BlobSizeLimit            int64
	BitmapGenerator          func(ctx context.Context, revOrder []uint32) ([]byte, error)
	Pack                     pack.WriteOptions
	CruftWindow              int
	CruftDepth               int
	CruftThreads             int
	CruftWindowMemory        int64
	LocalOnly                bool
	Boundaries               []object.ID
	PinnedIDs                []object.ID
	// Alternates supplies optional per-round extra alternate object readers,
	// merged without duplication after any host-configured [AlternatesSource].
	Alternates       []object.Reader
	Observer         func(id object.ID) error
	excludeAllPacks  bool
	requireLooseHost bool
	hasMIDXBudget    bool
	midxBudgetBytes  uint64
}

func isUnsetPackWriteOptions(w pack.WriteOptions) bool {
	nameHasher := w.NameHasher
	if fn, ok := nameHasher.(pack.NameHasherFunc); ok && fn == nil {
		nameHasher = nil
	}
	islandClassifier := w.IslandClassifier
	if fn, ok := islandClassifier.(pack.IslandClassifierFunc); ok && fn == nil {
		islandClassifier = nil
	}
	return w.Version == 0 &&
		!w.ReuseObjects && !w.ReuseDeltas &&
		!w.AllowThin && !w.AllowOFSDelta && !w.PathWalk &&
		w.Depth == 0 && w.Window == 0 && w.Threads == 0 &&
		w.CompressionLevel == 0 && nameHasher == nil &&
		w.SearchSize == 0 && w.WindowMemory == 0 && w.MaxPackSize == 0 &&
		len(w.ReceiverHasIDs) == 0 && len(w.PathHints) == 0 &&
		len(w.IslandMarks) == 0 && len(w.IslandRefs) == 0 &&
		islandClassifier == nil && !w.CoreIsland.IsSet()
}

func resolveRoundPackWriteOptions(in pack.WriteOptions) pack.WriteOptions {
	if isUnsetPackWriteOptions(in) {
		return pack.DefaultWriteOptions()
	}
	w := in
	w.Version = cmp.Or(w.Version, pack.Version2)
	if !w.ReuseObjects {
		w.ReuseDeltas = false
	}
	return w
}

// DefaultRemovalRoundOptions returns sensible explicit defaults for [RemovalRoundOptions].
func DefaultRemovalRoundOptions() RemovalRoundOptions {
	return RemovalRoundOptions{
		Pack: pack.DefaultWriteOptions(),
	}
}

// PackWriteOptions derives [pack.WriteOptions] from opts.Pack.
func (opts RemovalRoundOptions) PackWriteOptions() pack.WriteOptions {
	return resolveRoundPackWriteOptions(opts.Pack)
}

func (opts RemovalRoundOptions) packWriteOptionsWithMax(maxBytes uint64) pack.WriteOptions {
	w := opts.PackWriteOptions()
	if maxBytes > 0 {
		w.MaxPackSize = int64(min(maxBytes, uint64(math.MaxInt64)))
	}
	return w
}

// RemovalRoundResult summarizes the outcome of a removal or repack round.
type RemovalRoundResult struct {
	Retained             []object.ID
	Removed              []object.ID
	Evicted              []object.ID
	Protected            []object.ID
	LoosenedIDs          []object.ID
	AbsentEdges          []gc.AbsentEdge
	WrittenPacks         []string
	RetiredPacks         []string
	DeferredPacks        []string
	ExportedPacks        []string
	ReclaimedTemporaries []string
	ReclaimedOrphans     []string
	MIDXResult           *MIDXWriteOutcome
	Switched             bool
	Generation           uint64
	midxSelectedPacks    []string
}

// Options configures a retain-all pack-compaction round ([Repack]).
type Options struct {
	Selector              PackSelector
	IncludeLoose          bool
	CopyKeptObjects       bool
	KeepRedundant         bool
	ExcludedPacks         []string
	WriteMIDX             bool
	WriteBitmap           bool
	BitmapGenerator       func(ctx context.Context, revOrder []uint32) ([]byte, error)
	PackWriteReverseIndex bool
	Pack                  pack.WriteOptions
	HoldBound             time.Duration
	LayoutLockWaitBound   time.Duration
	// Alternates supplies optional per-round extra alternate object readers,
	// merged without duplication after any host-configured [AlternatesSource].
	Alternates []object.Reader
	Observer   func(id object.ID) error
}

// DefaultOptions returns sensible explicit defaults for [Options].
func DefaultOptions() Options {
	return Options{
		Pack: pack.DefaultWriteOptions(),
	}
}

// PruneLooseOptions configures loose-object pruning and covered-loose retirement.
type PruneLooseOptions struct {
	RootSources         []gc.RootSource
	GracePeriod         time.Duration
	ExpiryCutoff        time.Time
	ExpireAll           bool
	RetireCoveredOnly   bool
	ExpireToPrefix      string
	HoldBound           time.Duration
	LayoutLockWaitBound time.Duration
	// Alternates supplies optional per-round extra alternate object readers,
	// merged without duplication after any host-configured [AlternatesSource].
	Alternates []object.Reader
	Observer   func(id object.ID) error
}

// DefaultPruneLooseOptions returns sensible explicit defaults for [PruneLooseOptions].
func DefaultPruneLooseOptions() PruneLooseOptions {
	return PruneLooseOptions{}
}

// GCOptions configures a garbage-collection and repack round.
type GCOptions struct {
	RootSources            []gc.RootSource
	GracePeriod            time.Duration
	Selector               PackSelector
	SeparateCruft          bool
	LoosenUnreachable      bool
	LoosenCutoff           time.Time
	ExpireToPrefix         string
	WriteMIDX              bool
	WriteBitmap            bool
	BitmapGenerator        func(ctx context.Context, revOrder []uint32) ([]byte, error)
	PackWriteReverseIndex  bool
	MaxCruftPackSize       uint64
	CruftCombineBelowBytes uint64
	Pack                   pack.WriteOptions
	ExcludedPacks          []string
	HoldBound              time.Duration
	LayoutLockWaitBound    time.Duration
	// Alternates supplies optional per-round extra alternate object readers,
	// merged without duplication after any host-configured [AlternatesSource].
	Alternates []object.Reader
	Observer   func(id object.ID) error
}

// DefaultGCOptions returns sensible explicit defaults for [GCOptions].
func DefaultGCOptions() GCOptions {
	return GCOptions{
		Pack: pack.DefaultWriteOptions(),
	}
}

func validateEvictedRefName(name string) error {
	if name == "" {
		return nil
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b <= 0x20 || b == 0x7f {
			return &gc.InvalidOptionsError{
				Option: "EvictedRefName",
				Reason: "evicted ref name must not contain ASCII control bytes, spaces, or newlines",
			}
		}
	}
	return nil
}

func validateRoundPackOptions(w pack.WriteOptions) error {
	checkIntRange := func(v, lo, hi int, field, reason string) error {
		if v < lo || v > hi {
			return &pack.InvalidOptionsError{Field: field, Value: strconv.Itoa(v), Reason: reason}
		}
		return nil
	}
	if w.Version != 0 && w.Version != pack.Version2 && w.Version != pack.Version3 {
		return &pack.InvalidOptionsError{Field: "Version", Value: strconv.FormatUint(uint64(w.Version), 10), Reason: "pack version must be 0, 2, or 3"}
	}
	if w.AllowThin {
		return &pack.InvalidOptionsError{Field: "AllowThin", Value: "true", Reason: "stored repository packs must be self-contained"}
	}
	if err := cmp.Or(
		checkIntRange(w.Window, 0, math.MaxInt, "Window", "window must be >= 0"),
		checkIntRange(w.Depth, 0, math.MaxInt, "Depth", "depth must be >= 0"),
		checkIntRange(w.CompressionLevel, -1, 9, "CompressionLevel", "compression level must be in [-1, 9]"),
		checkIntRange(w.Threads, 0, math.MaxInt, "Threads", "threads must be >= 0"),
	); err != nil {
		return err
	}
	if w.SearchSize < 0 {
		return &pack.InvalidOptionsError{Field: "SearchSize", Value: strconv.FormatInt(w.SearchSize, 10), Reason: "search size must be >= 0"}
	}
	if w.WindowMemory < 0 {
		return &pack.InvalidOptionsError{Field: "WindowMemory", Value: strconv.FormatInt(w.WindowMemory, 10), Reason: "window memory must be >= 0"}
	}
	if w.MaxPackSize < 0 {
		return &pack.InvalidOptionsError{Field: "MaxPackSize", Value: strconv.FormatInt(w.MaxPackSize, 10), Reason: "max pack size must be >= 0"}
	}
	for id := range w.IslandMarks {
		if !id.IsSet() || id.IsNull() {
			return &pack.InvalidOptionsError{Field: "IslandMarks", Value: id.String(), Reason: "island marks map contains absent object ID"}
		}
	}
	classifier := w.IslandClassifier
	if fn, ok := classifier.(pack.IslandClassifierFunc); ok && fn == nil {
		classifier = nil
	}
	if len(w.IslandRefs) > 0 && classifier == nil {
		return &object.CapabilityUnavailableError{
			Capability:         "IslandClassifier",
			Subject:            "repack",
			RequestedSemantics: "delta-island reference classifier",
		}
	}
	return nil
}

// ValidateRemovalRoundOptions validates opts before starting a removal round.
func ValidateRemovalRoundOptions(opts RemovalRoundOptions, promisorConfigured bool) error {
	inv := func(c, d string, f int) error {
		return &InvalidRewriteSelectionError{Choice: c, Factor: f, Reason: d}
	}
	ch, rw, ur := opts.Rewrite.String(), opts.Rewrite, opts.UnderlyingRewrite
	if !opts.Retention.Valid() {
		return inv(opts.Retention.String(), "unknown retention mode", 0)
	}
	if !rw.Valid() {
		return inv(ch, "unknown rewrite selection", 0)
	}
	if opts.BatchBound < 0 {
		return inv(ch, "negative batch bound", opts.BatchBound)
	}
	if opts.HoldBound < 0 || opts.LayoutLockWaitBound < 0 || opts.GracePeriod < 0 {
		return inv(ch, "negative lock wait/hold bound or grace period", 0)
	}
	if opts.BlobSizeLimit < 0 {
		return inv(ch, "negative blob size limit", 0)
	}
	if opts.SeparateCruft && rw == RewriteLoosenUnreachable {
		return inv(ch, "SeparateCruft and RewriteLoosenUnreachable are mutually exclusive", 0)
	}
	if opts.ExpireAll && (opts.GracePeriod > 0 || !opts.ExpiryCutoff.IsZero()) {
		return inv(ch, "ExpireAll is mutually exclusive with GracePeriod and ExpiryCutoff", 0)
	}
	if opts.GracePeriod > 0 && !opts.ExpiryCutoff.IsZero() {
		return inv(ch, "GracePeriod and ExpiryCutoff are mutually exclusive", 0)
	}
	if opts.KeepRedundant && opts.Retention != gc.RetentionRetainAll {
		return inv(ch, "keeping redundant source forms requires retain-all retention", 0)
	}
	if opts.Retention == gc.RetentionEvictPromisor && rw != RewritePromisorEviction {
		return inv(ch, "eviction retention requires promisor-eviction rewrite selection", 0)
	}
	if (rw == RewriteGeometric || (rw == RewriteFilterOut && ur == RewriteGeometric)) && opts.GeometricFactor <= 1 {
		return inv(ch, "geometric factor must be an integer greater than 1", opts.GeometricFactor)
	}
	switch rw {
	case RewriteRetireCovered, RewriteKeepUnreachable, RewritePackLooseUnreachable, RewriteLooseBatch, RewriteMIDXBatch:
		if opts.Retention != gc.RetentionRetainAll {
			return inv(ch, "selection requires retain-all retention", 0)
		}
	case RewriteFilterOut:
		if ur != RewriteLooseIntoOne && ur != RewriteAllIntoOne && ur != RewriteGeometric {
			return inv(ch, "filter-out requires loose-into-one, all-into-one, or geometric underlying selection", 0)
		}
		if opts.Filter == nil || (opts.RequireFilterDestination && opts.FilterToPrefix == "") {
			return inv(ch, "missing filter or required destination", 0)
		}
	case RewritePromisorEviction:
		if opts.Retention != gc.RetentionEvictPromisor || (opts.Filter == nil && opts.BlobSizeLimit <= 0) || !promisorConfigured {
			return inv(ch, "promisor eviction requires explicit eviction retention, positive BlobSizeLimit or Filter, and configured promisor", 0)
		}
	}
	if err := validateEvictedRefName(opts.EvictedRefName); err != nil {
		return err
	}
	if err := validateRoundPackOptions(opts.Pack); err != nil {
		return err
	}
	checkIntRange := func(v, lo, hi int, field, reason string) error {
		if v < lo || v > hi {
			return &pack.InvalidOptionsError{Field: field, Value: strconv.Itoa(v), Reason: reason}
		}
		return nil
	}
	if err := cmp.Or(
		checkIntRange(opts.CruftWindow, 0, math.MaxInt, "CruftWindow", "cruft window must be >= 0"),
		checkIntRange(opts.CruftDepth, 0, math.MaxInt, "CruftDepth", "cruft depth must be >= 0"),
		checkIntRange(opts.CruftThreads, 0, math.MaxInt, "CruftThreads", "cruft threads must be >= 0"),
	); err != nil {
		return err
	}
	if opts.CruftWindowMemory < 0 {
		return &pack.InvalidOptionsError{Field: "CruftWindowMemory", Value: strconv.FormatInt(opts.CruftWindowMemory, 10), Reason: "cruft window memory must be >= 0"}
	}
	if opts.WriteBitmap && !opts.WriteMIDX {
		return &pack.InvalidOptionsError{Field: "WriteBitmap", Value: strconv.FormatBool(opts.WriteBitmap), Reason: "pack bitmaps require multi-pack-index"}
	}
	return nil
}

func normPackSelector(s PackSelector) PackSelector {
	if fn, ok := s.(PackSelectorFunc); ok && fn == nil {
		return nil
	}
	return s
}

// Repack executes a retain-all pack-compaction round on host.
func Repack(ctx context.Context, host PackHost, opts Options) (RemovalRoundResult, error) {
	opts.Selector = normPackSelector(opts.Selector)
	rewrite := RewriteAllIntoOne
	if opts.Selector != nil && !opts.IncludeLoose {
		rewrite = RewriteNone
	}
	return RunRemovalRound(ctx, host, RemovalRoundOptions{
		Retention:             gc.RetentionRetainAll,
		Rewrite:               rewrite,
		Selector:              opts.Selector,
		CopyKeptObjects:       opts.CopyKeptObjects,
		KeepRedundant:         opts.KeepRedundant,
		ExcludedPacks:         opts.ExcludedPacks,
		WriteMIDX:             opts.WriteMIDX,
		WriteBitmap:           opts.WriteBitmap,
		BitmapGenerator:       opts.BitmapGenerator,
		PackWriteReverseIndex: opts.PackWriteReverseIndex,
		Pack:                  opts.Pack,
		HoldBound:             opts.HoldBound,
		LayoutLockWaitBound:   opts.LayoutLockWaitBound,
		Alternates:            opts.Alternates,
		Observer:              opts.Observer,
		requireLooseHost:      opts.IncludeLoose,
	})
}

// PruneLoose executes a loose-object pruning or covered-loose retirement round on host.
func PruneLoose(ctx context.Context, host PackHost, opts PruneLooseOptions) (RemovalRoundResult, error) {
	if opts.RetireCoveredOnly && (opts.ExpireAll || opts.GracePeriod > 0 || !opts.ExpiryCutoff.IsZero() || opts.ExpireToPrefix != "" || len(opts.RootSources) > 0) {
		return RemovalRoundResult{}, &InvalidRewriteSelectionError{
			Choice: RewriteRetireCovered.String(),
			Reason: "RetireCoveredOnly is mutually exclusive with unreachable-expiry options",
		}
	}
	retention := gc.RetentionRemoveRemovable
	rewrite := RewriteNone
	if opts.RetireCoveredOnly {
		retention = gc.RetentionRetainAll
		rewrite = RewriteRetireCovered
	}
	rOpts := DefaultRemovalRoundOptions()
	rOpts.RootSources = opts.RootSources
	rOpts.GracePeriod = opts.GracePeriod
	rOpts.ExpiryCutoff = opts.ExpiryCutoff
	rOpts.ExpireAll = opts.ExpireAll
	rOpts.Retention = retention
	rOpts.Rewrite = rewrite
	rOpts.ExpireToPrefix = opts.ExpireToPrefix
	rOpts.HoldBound = opts.HoldBound
	rOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
	rOpts.Alternates = opts.Alternates
	rOpts.Observer = opts.Observer
	rOpts.excludeAllPacks = !opts.RetireCoveredOnly
	rOpts.requireLooseHost = true
	return RunRemovalRound(ctx, host, rOpts)
}

// GC executes a garbage-collection and repack round on host.
func GC(ctx context.Context, host PackHost, opts GCOptions) (RemovalRoundResult, error) {
	if opts.SeparateCruft && opts.LoosenUnreachable {
		return RemovalRoundResult{}, &InvalidRewriteSelectionError{
			Choice: RewriteLoosenUnreachable.String(),
			Reason: "SeparateCruft and LoosenUnreachable are mutually exclusive",
		}
	}
	rewrite := RewriteAllIntoOne
	if opts.LoosenUnreachable {
		rewrite = RewriteLoosenUnreachable
	}
	rOpts := DefaultRemovalRoundOptions()
	rOpts.RootSources = opts.RootSources
	rOpts.GracePeriod = opts.GracePeriod
	rOpts.Retention = gc.RetentionRemoveRemovable
	rOpts.Rewrite = rewrite
	rOpts.Selector = opts.Selector
	rOpts.SeparateCruft = opts.SeparateCruft
	rOpts.LoosenCutoff = opts.LoosenCutoff
	rOpts.ExpireToPrefix = opts.ExpireToPrefix
	rOpts.WriteMIDX = opts.WriteMIDX
	rOpts.WriteBitmap = opts.WriteBitmap
	rOpts.BitmapGenerator = opts.BitmapGenerator
	rOpts.PackWriteReverseIndex = opts.PackWriteReverseIndex
	rOpts.MaxCruftPackSize = opts.MaxCruftPackSize
	rOpts.CruftCombineBelowBytes = opts.CruftCombineBelowBytes
	rOpts.Pack = opts.Pack
	rOpts.ExcludedPacks = opts.ExcludedPacks
	rOpts.HoldBound = opts.HoldBound
	rOpts.LayoutLockWaitBound = opts.LayoutLockWaitBound
	rOpts.Alternates = opts.Alternates
	rOpts.Observer = opts.Observer
	return RunRemovalRound(ctx, host, rOpts)
}

func validID(id object.ID) bool {
	return id.IsSet() && !id.IsNull()
}

func addValidIDs(m map[object.ID]bool, ids ...object.ID) {
	for _, id := range ids {
		if validID(id) {
			m[id] = true
		}
	}
}

func idSet(ids ...object.ID) map[object.ID]bool {
	m := make(map[object.ID]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func sortedIDs[V any](m map[object.ID]V) []object.ID {
	if len(m) == 0 {
		return nil
	}
	out := make([]object.ID, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	object.SortIDs(out)
	return out
}
