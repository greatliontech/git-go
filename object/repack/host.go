package repack

import (
	"cmp"
	"context"
	"errors"
	"io"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

// HostPack describes a packfile and its sidecar metadata in a [PackHost].
type HostPack struct {
	Name               string
	ID                 string
	IdxID              string
	PackSize           uint64
	ModTime            time.Time
	IdxModTime         time.Time
	Keep               bool
	Promisor           bool
	Cruft              bool
	ReverseIndexLoaded bool
	Index              *pack.Index
	Mtimes             []uint32
	PromisorRefs       []promisor.Ref
}

// PackIdentifier returns the display/report identifier for p, falling back to Name.
func (p HostPack) PackIdentifier() string {
	return cmp.Or(p.ID, p.Name)
}

// IndexIdentifier returns the index identifier for p, falling back to PackIdentifier.
func (p HostPack) IndexIdentifier() string {
	return cmp.Or(p.IdxID, p.ID, p.Name)
}

// EntryAge returns the effective age of the entry at idxPos in p.
func (p HostPack) EntryAge(idxPos int) time.Time {
	if idxPos >= 0 && idxPos < len(p.Mtimes) {
		return time.Unix(int64(p.Mtimes[idxPos]), 0).UTC()
	}
	return p.ModTime
}

// Lookup searches p.Index for id, returning its index position and entry.
func (p HostPack) Lookup(id object.ID) (uint32, pack.IndexEntry, bool) {
	if p.Index == nil {
		return 0, pack.IndexEntry{}, false
	}
	e, pos, ok := p.Index.Lookup(id)
	return uint32(pos), e, ok
}

// PackPublishSpec configures sidecar publication for a written packfile.
type PackPublishSpec struct {
	Keep              bool
	Promisor          bool
	WriteReverseIndex bool
	KeepReason        string
	PromisorRefs      []promisor.Ref
	CruftMtimes       map[object.ID]uint32
	ModTime           time.Time
}

// PackExportSpec configures writing standalone packfiles to an external prefix.
type PackExportSpec struct {
	IDs          []object.ID
	DestPrefix   string
	WriteOptions pack.WriteOptions
	Ages         map[object.ID]time.Time
}

// MIDXWriteSpec configures writing or updating the active multi-pack-index while locked.
type MIDXWriteSpec struct {
	WriteReverseIndex bool
	WriteBitmap       bool
	BitmapGenerator   func(ctx context.Context, revOrder []uint32) ([]byte, error)
	LockWaitBound     time.Duration
}

// MIDXWriteOutcome summarizes a locked multi-pack-index write.
type MIDXWriteOutcome struct {
	Checksum     object.ID
	WrittenPaths []string
	ObjectCount  int
	Unchanged    bool
}

// MIDXHost encapsulates physical multi-pack-index operations for a [PackHost].
type MIDXHost interface {
	AcquireLock(ctx context.Context, waitBound time.Duration) (io.Closer, error)
	ActiveLayers() []*midx.Decoded
	LoadSingleLayer(chainUnsupportedReason string) (*midx.Decoded, string, bool, error)
	WriteLocked(ctx context.Context, spec MIDXWriteSpec) (MIDXWriteOutcome, error)
	NeedsRetireForStems(stems map[string]bool) bool
	RetireActive(ctx context.Context, waitBound time.Duration) ([]string, error)
}

// LooseHost is an optional [PackHost] capability for enumerating, writing,
// refreshing, and unlinking loose object files.
type LooseHost interface {
	ScanLoose(ctx context.Context) (map[object.ID]time.Time, error)
	WriteLooseObject(ctx context.Context, id object.ID, kind object.Kind, payload []byte, modTime time.Time) error
	UpdateLooseAge(ctx context.Context, id object.ID, modTime time.Time) error
	DeleteLoose(ctx context.Context, id object.ID) (string, error)
}

// PinDeferrer is an optional [PackHost] capability for tracking active reader
// pins on pack stems and deferring retirement of pinned packs across rounds.
type PinDeferrer interface {
	DeferredPacks() []HostPack
	HasActivePins(stem string) bool
	DeferPack(stem string)
	ClearDeferredPack(stem string)
}

// ModTimeBumper is an optional [PackHost] capability for advancing an ordinary
// packfile's modification time so it covers an older retiring pack's age.
type ModTimeBumper interface {
	BumpPackModTime(ctx context.Context, stem string, minTime time.Time) error
}

// PackExporter is an optional [PackHost] capability for exporting standalone
// packfiles to an external destination prefix during filter-out or expiry rounds.
type PackExporter interface {
	ExportPacks(ctx context.Context, src object.Reader, spec PackExportSpec) ([]string, error)
}

// AlternatesSource is an optional [PackHost] capability returning configured
// alternate [object.Reader] stores for reachability link resolution,
// existence checks, and alternate-held deletion protection.
type AlternatesSource interface {
	AlternateReaders(ctx context.Context) ([]object.Reader, error)
}

// PromisorHost is an optional [PackHost] capability for querying promisor
// configuration and promised-object provenance.
type PromisorHost interface {
	PromisorConfigured() bool
	PromisedIDMap(ctx context.Context) (map[object.ID]object.ID, error)
}

// DurabilitySyncer is an optional [PackHost] capability for synchronizing
// prior durable writes before switching or retiring packfiles.
type DurabilitySyncer interface {
	SyncPriorDurable(ctx context.Context) error
}

// InfoPacksSyncer is an optional [PackHost] capability for refreshing an
// info/packs listing if present after a round completes.
type InfoPacksSyncer interface {
	SyncInfoPacksIfPresent(ctx context.Context) error
}

// StaleArtifactReclaimer is an optional [PackHost] capability for reclaiming
// stale temporary and orphan pack or loose artifacts at round completion.
type StaleArtifactReclaimer interface {
	ReclaimStaleArtifacts(ctx context.Context, cutoff time.Time, hasGrace bool) (reclaimedTemps, reclaimedOrphans []string)
}

// PackHost is the minimal store-agnostic pack and maintenance-hold contract
// consumed by [RunRemovalRound], [Repack], [PruneLoose], [GC],
// [EvictPromisorOnHost], [ExpireMIDX], [MIDXBatch], and [DeleteObjects].
//
// MIDX may return nil when multi-pack-index maintenance is not supported by the host.
// A PackHost may additionally implement narrow optional capability interfaces:
// [LooseHost], [PinDeferrer], [ModTimeBumper], [PackExporter],
// [AlternatesSource], [shallow.Source], [PromisorHost],
// [DurabilitySyncer], [InfoPacksSyncer], and [StaleArtifactReclaimer].
type PackHost interface {
	Subject() string
	Owner() object.StoreID
	Format() object.Format
	Clock() object.Clock
	Precious() bool
	RoundGen() uint64
	BumpRoundGen()
	MaintenanceHeldInContext(ctx context.Context) bool
	HoldMaintenance(ctx context.Context, mode gc.MaintenanceLockMode, waitBound time.Duration, fn func(ctx context.Context, hold gc.MaintenanceHold) error) error
	MIDX() MIDXHost
	RescanPacks(ctx context.Context) error
	Packs() []HostPack
	RetirePack(ctx context.Context, stem string) (string, error)
	WriteAndPublishPack(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec PackPublishSpec) (HostPack, error)
	WriteSplitPacks(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec PackPublishSpec) ([]HostPack, error)
	Reader() object.Reader
}

// HostCapabilities is an optional interface implemented by composite [PackHost]
// decorators (such as [ComposeHost]) that dynamically expose only the optional
// host capabilities configured at runtime rather than every interface satisfied
// statically by a wrapper struct.
type HostCapabilities interface {
	InterceptedHostCapabilities() []any
}

// UnwrapAs probes host for an optional capability interface T, consulting
// [HostCapabilities] first before falling back to a direct type assertion on host.
func UnwrapAs[T any](host any) (T, bool) {
	var zero T
	if host == nil {
		return zero, false
	}
	if hc, ok := host.(HostCapabilities); ok {
		for _, capVal := range hc.InterceptedHostCapabilities() {
			if capVal != nil {
				if matched, ok := capVal.(T); ok {
					return matched, true
				}
			}
		}
	}
	matched, ok := host.(T)
	return matched, ok
}

func hostScanLoose(ctx context.Context, host PackHost) (map[object.ID]time.Time, error) {
	if lh, ok := UnwrapAs[LooseHost](host); ok {
		return lh.ScanLoose(ctx)
	}
	return nil, nil
}

func hostUpdateLooseAge(ctx context.Context, host PackHost, id object.ID, modTime time.Time) error {
	if lh, ok := UnwrapAs[LooseHost](host); ok {
		return lh.UpdateLooseAge(ctx, id, modTime)
	}
	return &object.CapabilityUnavailableError{Capability: "LooseHost", Subject: host.Subject()}
}

func hostDeleteLoose(ctx context.Context, host PackHost, id object.ID) (string, error) {
	if lh, ok := UnwrapAs[LooseHost](host); ok {
		return lh.DeleteLoose(ctx, id)
	}
	return "", &object.CapabilityUnavailableError{Capability: "LooseHost", Subject: host.Subject()}
}

func hostDeferredPacks(host PackHost) []HostPack {
	if pd, ok := UnwrapAs[PinDeferrer](host); ok {
		return pd.DeferredPacks()
	}
	return nil
}

func hostHasActivePins(host PackHost, stem string) bool {
	if pd, ok := UnwrapAs[PinDeferrer](host); ok {
		return pd.HasActivePins(stem)
	}
	return false
}

func hostDeferPack(host PackHost, stem string) {
	if pd, ok := UnwrapAs[PinDeferrer](host); ok {
		pd.DeferPack(stem)
	}
}

func hostClearDeferredPack(host PackHost, stem string) {
	if pd, ok := UnwrapAs[PinDeferrer](host); ok {
		pd.ClearDeferredPack(stem)
	}
}

func hostCanBumpPackModTime(host PackHost) bool {
	_, ok := UnwrapAs[ModTimeBumper](host)
	return ok
}

func hostBumpPackModTime(ctx context.Context, host PackHost, stem string, minTime time.Time) error {
	if mb, ok := UnwrapAs[ModTimeBumper](host); ok {
		return mb.BumpPackModTime(ctx, stem, minTime)
	}
	return &object.CapabilityUnavailableError{Capability: "ModTimeBumper", Subject: host.Subject()}
}

func hostPromisorConfigured(host PackHost) bool {
	if ph, ok := UnwrapAs[PromisorHost](host); ok {
		return ph.PromisorConfigured()
	}
	return false
}

func hostPromisedIDMap(ctx context.Context, host PackHost) (map[object.ID]object.ID, error) {
	if ph, ok := UnwrapAs[PromisorHost](host); ok {
		return ph.PromisedIDMap(ctx)
	}
	return nil, nil
}

func hostShallowBoundary(ctx context.Context, host PackHost) ([]object.ID, error) {
	if ss, ok := UnwrapAs[shallow.Source](host); ok {
		return ss.ShallowBoundary(ctx)
	}
	return nil, nil
}

func hostAlternateReaders(ctx context.Context, host PackHost) ([]object.Reader, error) {
	if as, ok := UnwrapAs[AlternatesSource](host); ok {
		return as.AlternateReaders(ctx)
	}
	return nil, nil
}

func hasInReaderList(ctx context.Context, alts []object.Reader, id object.ID) (bool, error) {
	for _, alt := range alts {
		if alt == nil {
			continue
		}
		if c, ok := object.UnwrapAs[object.Checker](alt); ok {
			h, cErr := c.Has(ctx, id)
			if cErr != nil && !errors.Is(cErr, object.ErrNotFound) && !errors.Is(cErr, promisor.ErrPromised) {
				return false, cErr
			}
			if h {
				return true, nil
			}
			continue
		}
		if _, oErr := alt.Object(ctx, id); oErr == nil {
			return true, nil
		} else if !errors.Is(oErr, object.ErrNotFound) && !errors.Is(oErr, promisor.ErrPromised) {
			return false, oErr
		}
	}
	return false, nil
}

func hostSyncPriorDurable(ctx context.Context, host PackHost) error {
	if ds, ok := UnwrapAs[DurabilitySyncer](host); ok {
		return ds.SyncPriorDurable(ctx)
	}
	return nil
}

func hostSyncInfoPacks(ctx context.Context, host PackHost) error {
	if ips, ok := UnwrapAs[InfoPacksSyncer](host); ok {
		return ips.SyncInfoPacksIfPresent(ctx)
	}
	return nil
}

func hostReclaimStaleArtifacts(ctx context.Context, host PackHost, cutoff time.Time, hasGrace bool) ([]string, []string) {
	if sar, ok := UnwrapAs[StaleArtifactReclaimer](host); ok {
		return sar.ReclaimStaleArtifacts(ctx, cutoff, hasGrace)
	}
	return nil, nil
}

func parseExcludedStems(raw []string) map[string]bool {
	out := make(map[string]bool, len(raw))
	for _, ex := range raw {
		if stem := pack.TrimStem(ex); stem != "" {
			out[stem] = true
		}
	}
	return out
}

func packContainsEntry(pf HostPack, pred func(pack.IndexEntry) bool) bool {
	n := pf.Index.Count()
	for i := range n {
		if pred(pf.Index.Entry(i)) {
			return true
		}
	}
	return false
}
