package gitdir

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/revision/bitmap"
	objcommitgraph "github.com/greatliontech/git-go/stores/object/commitgraph"
	objloose "github.com/greatliontech/git-go/stores/object/loose"
	objmidx "github.com/greatliontech/git-go/stores/object/midx"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
	objshallow "github.com/greatliontech/git-go/stores/object/shallow"
)

const (
	objectStoreSubjectName    = "gitdir"
	objectMaintenanceLockName = "gitdir.gc"
)

var errGitdirObjectStoreClosed = fmt.Errorf("gitdir: object store is closed: %w", fs.ErrClosed)

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("gitdir: nil context.Context is misuse")
	}
	return ctx.Err()
}

// ObjectOptions configures opening an [ObjectStore].
type ObjectOptions struct {
	CreateDirs             bool
	SharedDir              string
	Clock                  object.Clock
	MinPrefixHexLen        int
	Precious               bool
	PromisorConfigured     bool
	SharedPerm             fsio.SharedPerm
	CompanionPID           int
	PIDLock                lockfile.PIDLockOptions
	ShallowLockTimeout     time.Duration
	MaintenanceLockTimeout time.Duration
	ReadReverseIndex       bool
	ReadCommitGraph        bool
	ReadBitmaps            bool
	DisableMultiPackIndex  bool
	CommitGraph            CommitGraphOptions
	Bitmap                 BitmapOptions
	PersistSingleAsPack    bool
}

// DefaultObjectOptions returns standard [ObjectStore] options with
// reverse-index, commit-graph, and reachability-bitmap acceleration enabled
// and 1-minute shallow and maintenance lock wait bounds.
func DefaultObjectOptions() ObjectOptions {
	return ObjectOptions{
		ShallowLockTimeout:     time.Minute,
		MaintenanceLockTimeout: time.Minute,
		ReadReverseIndex:       true,
		ReadCommitGraph:        true,
		ReadBitmaps:            true,
		CommitGraph:            DefaultCommitGraphOptions(),
		Bitmap:                 DefaultBitmapOptions(),
	}
}

// ObjectStore implements the Git object directory store (`.git/objects`).
type ObjectStore struct {
	objectsDir             string
	sharedDir              string
	storeID                object.StoreID
	format                 object.Format
	clock                  object.Clock
	minPrefixHexLen        int
	precious               bool
	promisorConfigured     bool
	sharedPerm             fsio.SharedPerm
	companionPID           int
	pidLockOpts            lockfile.PIDLockOptions
	shallowLockTimeout     time.Duration
	maintenanceLockTimeout time.Duration
	readReverseIndex       bool
	readCommitGraph        bool
	readBitmaps            bool
	disableMultiPackIndex  bool
	commitGraphOpts        CommitGraphOptions
	bitmapOpts             BitmapOptions
	persistSingleAsPack    bool

	locker       *gc.MaintenanceLocker
	fenceEpoch   atomic.Uint64
	inventoryGen atomic.Uint64
	altOps       atomic.Int64
	retiredCount atomic.Int64

	mu                sync.RWMutex
	closed            bool
	alternates        []*ObjectStore
	localTiers        []multi.Tier
	readTiers         []multi.Tier
	alternatePaths    []string
	cgStore           *objcommitgraph.Store
	retiredCGStores   []*objcommitgraph.Store
	retiredAlternates []*ObjectStore
	causalLooseShards map[string]bool
	causalPacksDirty  bool

	authView         authoritativeStoreView
	localView        localStoreView
	cgAdapter        commitGraphStoreAdapter
	bmAdapter        bitmapStoreAdapter
	interceptedCaps  []any
	looseStore       *objloose.Store
	packStore        *objpack.Store
	midxStore        *objmidx.Store
	shallowStore     *objshallow.Store
	bitmapAccel      *bitmap.Accelerator
	localUnion       *multi.Union
	dynUnion         *multi.Union
	classifiedReader object.Reader
	compStore        *multi.Store
	repHost          repack.PackHost
	deleter          object.Deleter
}

var (
	_ object.Store                     = (*ObjectStore)(nil)
	_ object.Deleter                   = (*ObjectStore)(nil)
	_ object.StoreUnwrapper            = (*ObjectStore)(nil)
	_ object.CapabilityInterceptor     = (*ObjectStore)(nil)
	_ promisor.Persister               = (*ObjectStore)(nil)
	_ promisor.Source                  = (*ObjectStore)(nil)
	_ promisor.ConfiguredReporter      = (*ObjectStore)(nil)
	_ promisor.EvidenceProvider        = (*ObjectStore)(nil)
	_ promisor.PromisedIDMapper        = (*ObjectStore)(nil)
	_ objcommitgraph.CommitGraphWriter = (*ObjectStore)(nil)
)

func isZeroPIDLockOptions(opts lockfile.PIDLockOptions) bool {
	return opts.PID == 0 &&
		opts.CompanionPID == 0 &&
		opts.Hostname == "" &&
		opts.WaitBound == 0 &&
		opts.StaleAfter == 0 &&
		!opts.BreakStaleLocalPID &&
		opts.Perm == (fsio.SharedPerm{}) &&
		!opts.CreateParents &&
		opts.IsProcessAlive == nil &&
		opts.Now == nil
}

// OpenObjects opens an [ObjectStore] at objectsDir for format with opts.
// When opts.CreateDirs is true, missing objectsDir, pack, and info directories
// are created with opts.SharedPerm after option and context validation.
func OpenObjects(ctx context.Context, objectsDir string, format object.Format, opts ObjectOptions) (*ObjectStore, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in OpenObjects is misuse")
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if opts.MinPrefixHexLen < 0 || opts.MinPrefixHexLen > format.HexSize() {
		return nil, &object.InvalidPrefixError{Format: format, Prefix: "min=" + strconv.Itoa(opts.MinPrefixHexLen)}
	}
	if opts.ShallowLockTimeout < 0 {
		return nil, &gc.InvalidOptionsError{Option: "ObjectOptions.ShallowLockTimeout", Reason: "ShallowLockTimeout must be >= 0"}
	}
	if opts.MaintenanceLockTimeout < 0 {
		return nil, &gc.InvalidOptionsError{Option: "ObjectOptions.MaintenanceLockTimeout", Reason: "MaintenanceLockTimeout must be >= 0"}
	}
	if err := opts.CommitGraph.Validate(); err != nil {
		return nil, err
	}
	if err := opts.Bitmap.Validate(); err != nil {
		return nil, err
	}
	clk := cmp.Or(opts.Clock, object.SystemClock())
	pidOpts := opts.PIDLock
	if isZeroPIDLockOptions(pidOpts) {
		pidOpts = lockfile.PIDLockOptions{
			PID:      1,
			Hostname: "isolated",
			Now:      clk.Now,
		}
	} else {
		if pidOpts.Now == nil {
			pidOpts.Now = clk.Now
		}
		if err := lockfile.ValidatePIDLockOptions(true, pidOpts); err != nil {
			return nil, &gc.InvalidOptionsError{
				Option: "ObjectOptions.PIDLock",
				Reason: err.Error(),
			}
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(objectsDir) == "" {
		return nil, &object.StorageFailureError{Cause: errors.New("empty objectsDir")}
	}
	if opts.CreateDirs {
		for _, sub := range []string{"", "pack", "info"} {
			target := filepath.Join(objectsDir, sub)
			if err := fsio.EnsureDir(target, opts.SharedPerm); err != nil {
				return nil, &object.StorageFailureError{Cause: err}
			}
		}
	}
	fi, err := os.Stat(objectsDir)
	if err != nil {
		return nil, &object.StorageFailureError{Cause: err}
	}
	if !fi.IsDir() {
		return nil, &object.StorageFailureError{Cause: fmt.Errorf("objects path %q is not a directory", objectsDir)}
	}

	sharedDir := cmp.Or(opts.SharedDir, filepath.Dir(objectsDir))
	s := &ObjectStore{
		objectsDir:             objectsDir,
		sharedDir:              sharedDir,
		storeID:                object.NewStoreID(),
		format:                 format,
		clock:                  clk,
		minPrefixHexLen:        opts.MinPrefixHexLen,
		precious:               opts.Precious,
		promisorConfigured:     opts.PromisorConfigured,
		sharedPerm:             opts.SharedPerm,
		companionPID:           opts.CompanionPID,
		pidLockOpts:            pidOpts,
		shallowLockTimeout:     opts.ShallowLockTimeout,
		maintenanceLockTimeout: opts.MaintenanceLockTimeout,
		readReverseIndex:       opts.ReadReverseIndex,
		readCommitGraph:        opts.ReadCommitGraph,
		readBitmaps:            opts.ReadBitmaps,
		disableMultiPackIndex:  opts.DisableMultiPackIndex,
		commitGraphOpts:        opts.CommitGraph,
		bitmapOpts:             opts.Bitmap,
		persistSingleAsPack:    opts.PersistSingleAsPack,
		causalLooseShards:      make(map[string]bool),
	}
	s.initViews()
	s.locker = gc.NewMaintenanceLocker(s.storeID, objectMaintenanceLockName)
	if s.readBitmaps {
		bmAccel, bmErr := bitmap.NewAccelerator(&s.bmAdapter, s.bitmapOpts.readerOptions(format))
		if bmErr != nil {
			return nil, bmErr
		}
		s.bitmapAccel = bmAccel
	}
	if s.readCommitGraph || (s.readBitmaps && s.bitmapAccel != nil) {
		caps := make([]any, 0, 2)
		if s.readCommitGraph {
			caps = append(caps, &s.cgAdapter)
		}
		if s.readBitmaps && s.bitmapAccel != nil {
			caps = append(caps, &s.bmAdapter)
		}
		s.interceptedCaps = caps[:len(caps):len(caps)]
	}

	looseBrick, err := objloose.Open(ctx, objectsDir, format, objloose.Options{
		Clock:           clk,
		MinPrefixHexLen: opts.MinPrefixHexLen,
		SharedPerm:      opts.SharedPerm,
		OnTouchShard: func(shard string) {
			s.mu.Lock()
			s.causalLooseShards[shard] = true
			s.mu.Unlock()
		},
	})
	if err != nil {
		return nil, err
	}
	packDir := filepath.Join(objectsDir, "pack")
	packBrick, err := objpack.Open(ctx, packDir, format, objpack.Options{
		RequirePackForIdx: true,
		IgnoreCorruptRev:  true,
		LexicalOrder:      true,
		Clock:             clk,
		MinPrefixHexLen:   opts.MinPrefixHexLen,
		ReadReverseIndex:  opts.ReadReverseIndex,
		SharedPerm:        opts.SharedPerm,
		OnChange:          s.notePackWritten,
		OnPackRemoved:     s.notePackRemoved,
	})
	if err != nil {
		return nil, err
	}
	midxBrick, err := objmidx.Open(ctx, packDir, format, packBrick, objmidx.Options{
		SharedPerm:      opts.SharedPerm,
		CompanionPID:    opts.CompanionPID,
		MinPrefixHexLen: opts.MinPrefixHexLen,
	})
	if err != nil {
		_ = packBrick.Close()
		return nil, err
	}

	s.looseStore = looseBrick
	s.packStore = packBrick
	s.midxStore = midxBrick

	if err := s.initCombinators(true); err != nil {
		_ = packBrick.Close()
		return nil, err
	}

	shBrick, err := s.openShallowBrick(ctx)
	if err != nil {
		_ = packBrick.Close()
		return nil, err
	}
	s.shallowStore = shBrick
	s.initRepackHost()

	if err := s.reloadAlternates(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *ObjectStore) initViews() {
	s.authView.s = s
	s.localView.s = s
	s.cgAdapter.s = s
	s.bmAdapter.s = s
}

func appendStoreTiers(dst []multi.Tier, st *ObjectStore, local bool) []multi.Tier {
	wrap := multi.ExternalTier
	if local {
		wrap = multi.LocalTier
	}
	if !st.disableMultiPackIndex && st.midxStore != nil {
		dst = append(dst, wrap(st.midxStore))
	}
	if st.packStore != nil {
		dst = append(dst, wrap(st.packStore))
	}
	if st.looseStore != nil {
		dst = append(dst, wrap(st.looseStore))
	}
	return dst
}

func (s *ObjectStore) rebuildCachedTiersLocked() {
	local := make([]multi.Tier, 0, 3)
	local = appendStoreTiers(local, s, true)
	s.localTiers = local

	read := make([]multi.Tier, 0, (1+len(s.alternates))*3)
	read = append(read, local...)
	for _, alt := range s.alternates {
		if alt != nil {
			read = appendStoreTiers(read, alt, false)
		}
	}
	s.readTiers = read
}

func (s *ObjectStore) initRepackHost() {
	var sh repackHostShallowSource
	if s.shallowStore != nil {
		sh = s.shallowStore
	}
	s.repHost = repack.ComposeHost(repack.HostConfig{
		Subject:                  objectStoreSubjectName,
		Owner:                    s.storeID,
		Clock:                    s.clock,
		Packs:                    s.packStore,
		Reader:                   &s.authView,
		Loose:                    s.looseStore,
		MIDX:                     s.midxStore,
		Shallow:                  sh,
		Alternates:               repack.AlternatesSourceFunc(s.alternateReaders),
		Promisor:                 s,
		Locker:                   s.locker,
		MaintenanceHeldInContext: s.locker.HeldInContext,
		HoldMaintenance: func(ctx context.Context, mode gc.MaintenanceLockMode, waitBound time.Duration, fn func(ctx context.Context, hold gc.MaintenanceHold) error) error {
			return s.HoldMaintenanceLock(ctx, mode, waitBound, s.pidLockOpts, fn)
		},
		Precious:              s.Precious,
		SyncPriorDurable:      s.syncPriorDurableWrites,
		SyncInfoPacks:         s.syncInfoPacksIfPresent,
		ReclaimStaleArtifacts: s.reclaimStaleArtifacts,
	})
	s.deleter = repack.NewDeleter(s.repHost)
}

func (s *ObjectStore) initCombinators(writable bool) error {
	s.rebuildCachedTiersLocked()
	uOpts := multi.UnionOptions{MinPrefixHexLen: s.minPrefixHexLen}
	localU, err := multi.NewDynamicUnion(s.format, multi.TierSourceFunc(s.resolveLocalTiers), uOpts)
	if err != nil {
		return err
	}
	dynU, err := multi.NewDynamicUnion(s.format, multi.TierSourceFunc(s.resolveReadTiers), uOpts)
	if err != nil {
		return err
	}
	s.localUnion = localU
	s.dynUnion = dynU
	s.classifiedReader = promisor.NewClassifierReader(dynU)
	s.initRepackHost()
	if writable {
		comp, err := multi.NewCompositeStore(s.format, multi.TierSourceFunc(s.resolveReadTiers), multi.StoreOptions{
			MinPrefixHexLen:     s.minPrefixHexLen,
			WriteRouter:         multi.WriteRouterFunc(s.routePersistBatch),
			Refresher:           multi.AgeRefresherFunc(s.Refresh),
			BeforePublish:       s.syncCausalDependencies,
			Deleter:             s.deleter,
			PrimaryCapabilities: s,
		})
		if err != nil {
			return err
		}
		s.compStore = comp
	}
	return nil
}

func (s *ObjectStore) isClosed() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	return closed
}

func (s *ObjectStore) checkClosed(location string) error {
	if s.isClosed() {
		return &object.StorageFailureError{
			Location: location,
			Cause:    errGitdirObjectStoreClosed,
		}
	}
	return nil
}

// Close releases cached resources on s and any opened alternate stores.
func (s *ObjectStore) Close() error {
	if s == nil {
		return nil
	}
	if s.midxStore != nil {
		s.midxStore.InvalidateCache()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cg := s.cgStore
	retiredCG := s.retiredCGStores
	s.retiredCGStores = nil
	activeAlts := s.alternates
	s.alternates = nil
	s.readTiers = s.localTiers
	retiredAlts := s.retiredAlternates
	s.retiredAlternates = nil
	s.retiredCount.Store(0)
	s.mu.Unlock()

	var firstErr error
	if cg != nil {
		if err := cg.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, rcg := range retiredCG {
		if rcg != nil {
			if err := rcg.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if s.packStore != nil {
		if err := s.packStore.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.midxStore != nil {
		s.midxStore.InvalidateCache()
	}
	for _, alt := range activeAlts {
		if alt != nil {
			if err := alt.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	for _, ralt := range retiredAlts {
		if ralt != nil {
			if err := ralt.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// InvalidateCache clears cached multi-pack-index and commit-graph snapshots on
// s and any opened alternate stores so subsequent reads rediscover on-disk
// accelerator state.
func (s *ObjectStore) InvalidateCache() {
	if s == nil {
		return
	}
	s.beginAltOp()
	defer s.endAltOp()
	if s.midxStore != nil {
		s.midxStore.InvalidateCache()
	}
	if cg := s.currentCommitGraphStore(); cg != nil {
		cg.InvalidateCache()
	}
	for _, alt := range s.alternatesList() {
		if alt != nil {
			alt.InvalidateCache()
		}
	}
}

// LooseStore returns the underlying local loose object store brick.
func (s *ObjectStore) LooseStore() *objloose.Store { return s.looseStore }

// PackStore returns the underlying local packfile store brick.
func (s *ObjectStore) PackStore() *objpack.Store { return s.packStore }

// MIDXStore returns the underlying local multi-pack-index store brick.
func (s *ObjectStore) MIDXStore() *objmidx.Store { return s.midxStore }

// ShallowStore returns the underlying shallow boundary store brick, or nil when
// unconfigured.
func (s *ObjectStore) ShallowStore() *objshallow.Store { return s.shallowStore }

// ObjectsDir returns the canonical local object directory path.
func (s *ObjectStore) ObjectsDir() string { return s.objectsDir }

// SharedDir returns the shared common directory path used for repository-wide
// coordination files.
func (s *ObjectStore) SharedDir() string { return s.sharedDir }

// StoreID returns the store's unique [object.StoreID], or the zero [object.StoreID]
// when s is nil.
func (s *ObjectStore) StoreID() object.StoreID {
	if s == nil {
		return object.StoreID{}
	}
	return s.storeID
}

// DecodedSizeIndependentMemory reports that reading objects from s does not
// retain memory proportional to decoded object size beyond active stream buffers.
func (s *ObjectStore) DecodedSizeIndependentMemory() bool { return true }

// FixedMemoryOverheadBytes returns the nominal fixed memory overhead budget in
// bytes for s.
func (s *ObjectStore) FixedMemoryOverheadBytes() uint64 { return 1024 * 1024 }

// Format returns the object hash format of s.
func (s *ObjectStore) Format() object.Format { return s.format }

// PackLocksTaken returns the count of `.idx` coordination locks acquired by the
// underlying local pack store.
func (s *ObjectStore) PackLocksTaken() int { return s.packStore.PackLocksTaken() }

// Packs returns the active local [*objpack.Packfile] handles in lookup order.
func (s *ObjectStore) Packs() []*objpack.Packfile { return s.packStore.Packfiles() }
func (s *ObjectStore) packDir() string            { return filepath.Join(s.objectsDir, "pack") }
func (s *ObjectStore) infoDir() string            { return filepath.Join(s.objectsDir, "info") }
func (s *ObjectStore) gcPidPath() string          { return filepath.Join(s.sharedDir, "gc.pid") }

// Precious reports whether `extensions.preciousObjects` protection is enabled on s.
func (s *ObjectStore) Precious() bool { s.mu.RLock(); defer s.mu.RUnlock(); return s.precious }

// SetPrecious updates whether `extensions.preciousObjects` protection is enabled on s.
func (s *ObjectStore) SetPrecious(precious bool) { s.mu.Lock(); s.precious = precious; s.mu.Unlock() }

// PromisorConfigured reports whether partial-clone promisor configuration is enabled on s.
func (s *ObjectStore) PromisorConfigured() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.promisorConfigured
}

// InvalidateMaintenanceFence advances the internal maintenance fence epoch so
// in-flight maintenance writers detect store invalidation.
func (s *ObjectStore) InvalidateMaintenanceFence() { s.fenceEpoch.Add(1) }

// Union returns a [multi.Union] over a snapshot of s and its currently
// resolved alternates. Callers must not use the returned static snapshot
// concurrently with [ObjectStore.EditAlternates] or [ObjectStore.Dissociate],
// which close detached alternate stores once in-flight ObjectStore operations
// drain.
func (s *ObjectStore) Union() (*multi.Union, error) {
	alts := s.alternatesList()
	tiers := make([]multi.Tier, 0, 1+len(alts))
	tiers = append(tiers, multi.LocalTier(s))
	for _, alt := range alts {
		if alt != nil {
			tiers = append(tiers, multi.ExternalTier(alt))
		}
	}
	return multi.NewDynamicUnion(s.format, multi.StaticTiers(tiers...), multi.UnionOptions{MinPrefixHexLen: s.minPrefixHexLen})
}

// MemberReaders implements [object.MemberReaderProvider], returning a snapshot
// of local and currently resolved alternate readers. Callers holding returned
// alternate readers directly must not overlap their use with
// [ObjectStore.EditAlternates] or [ObjectStore.Dissociate].
func (s *ObjectStore) MemberReaders() []object.Reader {
	alts := s.alternatesList()
	out := make([]object.Reader, 0, 3+len(alts))
	if s.looseStore != nil {
		out = append(out, s.looseStore)
	}
	if !s.disableMultiPackIndex && s.midxStore != nil {
		out = append(out, s.midxStore)
	}
	if s.packStore != nil {
		out = append(out, s.packStore)
	}
	for _, alt := range alts {
		if alt != nil {
			out = append(out, alt)
		}
	}
	return out
}

func (s *ObjectStore) beginAltOp() {
	if s == nil {
		return
	}
	s.mu.RLock()
	s.altOps.Add(1)
	s.mu.RUnlock()
}

func (s *ObjectStore) endAltOp() {
	if s == nil {
		return
	}
	if s.altOps.Add(-1) == 0 && s.retiredCount.Load() > 0 {
		s.drainRetired()
	}
}

func (s *ObjectStore) drainRetired() {
	s.mu.Lock()
	retiredCG, retiredAlts := s.takeRetiredIfQuiescentLocked()
	s.mu.Unlock()
	closeRetiredObjectHandles(retiredCG, retiredAlts)
}

func (s *ObjectStore) takeRetiredIfQuiescentLocked() ([]*objcommitgraph.Store, []*ObjectStore) {
	if s.altOps.Load() != 0 || (len(s.retiredCGStores) == 0 && len(s.retiredAlternates) == 0) {
		return nil, nil
	}
	retiredCG := s.retiredCGStores
	s.retiredCGStores = nil
	retiredAlts := s.retiredAlternates
	s.retiredAlternates = nil
	s.retiredCount.Store(0)
	return retiredCG, retiredAlts
}

func closeRetiredObjectHandles(retiredCG []*objcommitgraph.Store, retiredAlts []*ObjectStore) {
	for _, rcg := range retiredCG {
		if rcg != nil {
			_ = rcg.Close()
		}
	}
	for _, ralt := range retiredAlts {
		if ralt != nil {
			_ = ralt.Close()
		}
	}
}

func (s *ObjectStore) alternatesList() []*ObjectStore {
	s.mu.RLock()
	alts := s.alternates
	s.mu.RUnlock()
	return alts
}

func (s *ObjectStore) rescanPacks(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	return s.packStore.Rescan(ctx)
}

func mapGitdirLockfileErr(subject, path string, err error) error {
	c := lockfile.Classify(err)
	switch c.Kind {
	case lockfile.KindNone:
		return nil
	case lockfile.KindCanceled:
		return c.Cause
	case lockfile.KindLockHeld:
		return &object.LockHeldError{Lock: cmp.Or(c.Path, path)}
	case lockfile.KindOutcomeUnknown:
		return &object.OutcomeUnknownError{Subject: subject, Cause: c.CombinedCause()}
	default:
		loc := cmp.Or(c.Path, path)
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{Location: loc, Cause: c.CleanupErr, PriorCause: c.PriorErr}
		}
		return &object.StorageFailureError{Location: loc, Cause: c.CombinedCause()}
	}
}
