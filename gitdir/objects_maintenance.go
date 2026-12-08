package gitdir

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	objcommitgraph "github.com/greatliontech/git-go/stores/object/commitgraph"
	objmidx "github.com/greatliontech/git-go/stores/object/midx"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
)

type fsMaintenanceHold struct {
	inner           gc.MaintenanceHold
	store           *ObjectStore
	mode            gc.MaintenanceLockMode
	storeFenceEpoch uint64
	gcPidPath       string
	pidLock         *lockfile.PIDLock
}

func (h *fsMaintenanceHold) Mode() gc.MaintenanceLockMode {
	if h == nil {
		return gc.LockModeUnset
	}
	return h.mode
}

func (h *fsMaintenanceHold) Active() bool {
	if h == nil || h.store == nil {
		return false
	}
	return h.ValidateForStore(h.store.StoreID()) == nil
}

func (h *fsMaintenanceHold) ValidateForStore(owner object.StoreID) error {
	if h == nil || h.store == nil || !h.store.storeID.IsSet() || owner != h.store.storeID {
		return &object.CapabilityUnavailableError{Capability: "maintenance-hold-store-match", Subject: "maintenance-hold"}
	}
	if err := gc.ValidateMaintenanceHold(h.inner, h.store.storeID); err != nil {
		return err
	}
	if h.store.fenceEpoch.Load() != h.storeFenceEpoch || (h.mode == gc.LockExclusive && (h.pidLock == nil || !h.pidLock.Valid())) {
		return &object.LockHeldError{Lock: h.gcPidPath}
	}
	return nil
}

// HoldMaintenanceLock acquires both the in-process maintenance lock and the
// cross-process `gc.pid` fence for mode within waitBound using explicit pidOpts,
// invokes action with the held context and [gc.MaintenanceHold], and releases all
// acquired locks before returning.
//
// Exclusive holds ([gc.LockExclusive]) require pidOpts.PID > 0 to publish `gc.pid`;
// shared holds ([gc.LockShared]) wait until `gc.pid` is absent or stale according to
// pidOpts. Invalid mode, negative waitBound, or invalid pidOpts fail up front
// with [gc.ErrInvalidOptions] before acquiring the in-process locker.
func (s *ObjectStore) HoldMaintenanceLock(
	ctx context.Context,
	mode gc.MaintenanceLockMode,
	waitBound time.Duration,
	pidOpts lockfile.PIDLockOptions,
	action func(ctx context.Context, hold gc.MaintenanceHold) error,
) error {
	if action == nil {
		panic("gitdir: nil maintenance action is misuse")
	}
	if ctx == nil {
		panic("gitdir: nil context.Context is misuse")
	}
	if !mode.Valid() || waitBound < 0 {
		return &gc.InvalidOptionsError{Option: "maintenance-lock", Reason: "invalid lock mode or negative wait bound"}
	}
	pidOpts.WaitBound = waitBound
	pidOpts.Perm = s.sharedPerm
	pidOpts.CreateParents = true
	if pidOpts.Now == nil {
		pidOpts.Now = s.clock.Now
	}
	if err := lockfile.ValidatePIDLockOptions(mode == gc.LockExclusive, pidOpts); err != nil {
		return &gc.InvalidOptionsError{Option: "HoldMaintenanceLock.pidOpts", Reason: err.Error()}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return err
	}
	start := time.Now()
	innerHold, heldCtx, releaseInner, err := s.locker.Acquire(ctx, mode, waitBound)
	if err != nil {
		return err
	}
	releasedInner := false
	defer func() {
		if !releasedInner {
			releaseInner()
		}
	}()

	gcPidPath := s.gcPidPath()
	pidWait := waitBound
	if waitBound > 0 && waitBound != time.Duration(math.MaxInt64) {
		pidWait = max(time.Duration(0), waitBound-time.Since(start))
	}
	pidOpts.WaitBound = pidWait
	var pidLock *lockfile.PIDLock
	if mode == gc.LockExclusive {
		pl, lErr := lockfile.AcquirePIDLock(heldCtx, gcPidPath, pidOpts)
		if lErr != nil {
			return mapGitdirLockfileErr(objectMaintenanceLockName, gcPidPath, lErr)
		}
		pidLock = pl
		defer func() {
			_ = pidLock.Release()
			releasedInner = true
			releaseInner()
		}()
	} else if wErr := lockfile.WaitPIDLockAbsent(heldCtx, gcPidPath, pidOpts); wErr != nil {
		return mapGitdirLockfileErr(objectMaintenanceLockName, gcPidPath, wErr)
	}
	if err := checkContext(heldCtx); err != nil {
		return err
	}
	return action(heldCtx, &fsMaintenanceHold{
		inner:           innerHold,
		store:           s,
		mode:            mode,
		storeFenceEpoch: s.fenceEpoch.Load(),
		gcPidPath:       gcPidPath,
		pidLock:         pidLock,
	})
}

// HoldMaintenance acquires s's maintenance lock and `gc.pid` fence using s's
// configured PIDLock options.
func (s *ObjectStore) HoldMaintenance(
	ctx context.Context,
	mode gc.MaintenanceLockMode,
	waitBound time.Duration,
	action func(ctx context.Context, hold gc.MaintenanceHold) error,
) error {
	if s == nil {
		if ctx == nil {
			panic("gitdir: nil context.Context is misuse")
		}
		return &object.CapabilityUnavailableError{
			Capability: "gitdir.ObjectStore",
			Subject:    "gitdir.ObjectStore.HoldMaintenance",
		}
	}
	return s.HoldMaintenanceLock(ctx, mode, waitBound, s.pidLockOpts, action)
}

// PackIndexRebuildResult summarizes rebuilding `<stem>.idx` (and optional
// `<stem>.rev`) from an authoritative `<stem>.pack` file.
type PackIndexRebuildResult struct {
	Stem           string
	Checksum       object.ID
	EntryCount     int
	WrittenPaths   []string
	RewrittenPaths []string
}

// ListPackFileStems returns sorted `pack-<hex>` stems for every `<stem>.pack`
// regular file in s's pack directory, including packs whose `.idx` is absent or
// damaged.
func (s *ObjectStore) ListPackFileStems(ctx context.Context) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.ObjectStore",
			Subject:    "gitdir.ObjectStore.ListPackFileStems",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	pDir := s.packDir()
	entries, err := os.ReadDir(pDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, &object.StorageFailureError{Location: pDir, Cause: err}
	}
	hexLen := s.format.HexSize()
	var stems []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasPrefix(name, "pack-") || !strings.HasSuffix(name, ".pack") {
			continue
		}
		stem := strings.TrimSuffix(name, ".pack")
		hexPart := strings.TrimPrefix(stem, "pack-")
		if len(hexPart) != hexLen {
			continue
		}
		if _, parseErr := object.ParseID(s.format, hexPart); parseErr != nil {
			continue
		}
		stems = append(stems, stem)
	}
	slices.Sort(stems)
	return stems, nil
}

// RebuildPackIndexHeld rebuilds `<stem>.idx` (and `<stem>.rev` when writeRev is
// true) from the authoritative `<stem>.pack` file while validating hold as an
// active exclusive maintenance hold owned by s.
func (s *ObjectStore) RebuildPackIndexHeld(
	ctx context.Context,
	stem string,
	writeRev bool,
	policy object.Validator,
	hold gc.MaintenanceHold,
) (PackIndexRebuildResult, error) {
	if err := checkContext(ctx); err != nil {
		return PackIndexRebuildResult{}, err
	}
	if s == nil {
		return PackIndexRebuildResult{}, &object.CapabilityUnavailableError{
			Capability: "gitdir.ObjectStore",
			Subject:    "gitdir.ObjectStore.RebuildPackIndexHeld",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return PackIndexRebuildResult{}, err
	}
	if err := gc.ValidateMaintenanceHold(hold, s.storeID); err != nil {
		return PackIndexRebuildResult{}, err
	}
	if hold.Mode() != gc.LockExclusive {
		return PackIndexRebuildResult{}, &object.CapabilityUnavailableError{
			Capability: "exclusive-maintenance-hold",
			Subject:    "gitdir.ObjectStore.RebuildPackIndexHeld",
		}
	}
	cleanStem := corepack.TrimStem(stem)
	if cleanStem == "" || strings.ContainsAny(cleanStem, "/\\") || cleanStem == "." || cleanStem == ".." {
		return PackIndexRebuildResult{}, &corepack.InvalidOptionsError{
			Field:  "Stem",
			Value:  stem,
			Reason: "invalid pack stem",
		}
	}
	pDir := s.packDir()
	packPath := filepath.Join(pDir, cleanStem+".pack")
	idxPath := filepath.Join(pDir, cleanStem+".idx")
	revPath := filepath.Join(pDir, cleanStem+".rev")

	_, idxExistedErr := os.Lstat(idxPath)
	idxExisted := idxExistedErr == nil
	_, revExistedErr := os.Lstat(revPath)
	revExisted := revExistedErr == nil

	checksum, err := objpack.IndexPack(ctx, objpack.StandaloneIndexOptions{
		PackPath:          packPath,
		IndexPath:         idxPath,
		Format:            s.format,
		WriteReverseIndex: writeRev,
		Policy:            policy,
	})
	if err != nil {
		return PackIndexRebuildResult{}, err
	}
	if err := gc.ValidateMaintenanceHold(hold, s.storeID); err != nil {
		return PackIndexRebuildResult{}, err
	}
	_, idxBytes, rErr := fsio.ReadNonDir(idxPath)
	if rErr != nil {
		return PackIndexRebuildResult{}, &object.StorageFailureError{Location: idxPath, Cause: rErr}
	}
	decIdx, dErr := corepack.DecodeIndex(s.format, idxBytes)
	if dErr != nil {
		return PackIndexRebuildResult{}, dErr
	}
	_ = s.packStore.Rescan(context.WithoutCancel(ctx))

	out := PackIndexRebuildResult{
		Stem:       cleanStem,
		Checksum:   checksum,
		EntryCount: decIdx.Count(),
	}
	if idxExisted {
		out.RewrittenPaths = append(out.RewrittenPaths, idxPath)
	} else {
		out.WrittenPaths = append(out.WrittenPaths, idxPath)
	}
	if writeRev {
		if revExisted {
			out.RewrittenPaths = append(out.RewrittenPaths, revPath)
		} else {
			out.WrittenPaths = append(out.WrittenPaths, revPath)
		}
	}
	return out, nil
}

// WriteMIDXHeld writes or updates s's multi-pack-index while validating hold
// without nested maintenance-hold acquisition.
func (s *ObjectStore) WriteMIDXHeld(
	ctx context.Context,
	opts midx.CandidateWriteOptions,
	hold gc.MaintenanceHold,
) (midx.CandidateWriteResult, error) {
	if err := checkContext(ctx); err != nil {
		return midx.CandidateWriteResult{}, err
	}
	if s == nil || s.midxStore == nil {
		return midx.CandidateWriteResult{}, &object.CapabilityUnavailableError{
			Capability: "objmidx.Store",
			Subject:    "gitdir.ObjectStore.WriteMIDXHeld",
		}
	}
	if _, _, err := midx.ValidateCandidateWriteOptions(opts, objectStoreSubjectName); err != nil {
		return midx.CandidateWriteResult{}, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return midx.CandidateWriteResult{}, err
	}
	if err := gc.ValidateMaintenanceHold(hold, s.storeID); err != nil {
		return midx.CandidateWriteResult{}, err
	}
	res, err := s.midxStore.WriteWithSubject(ctx, opts, objectStoreSubjectName)
	if err != nil {
		return res, err
	}
	if hErr := gc.ValidateMaintenanceHold(hold, s.storeID); hErr != nil {
		return res, hErr
	}
	return res, nil
}

// RetireMIDXHeld retires any active single-file or incremental MIDX files and
// sidecars in s while validating an exclusive hold.
func (s *ObjectStore) RetireMIDXHeld(
	ctx context.Context,
	waitBound time.Duration,
	hold gc.MaintenanceHold,
) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s == nil || s.midxStore == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "objmidx.Store",
			Subject:    "gitdir.ObjectStore.RetireMIDXHeld",
		}
	}
	if waitBound < 0 {
		return nil, &gc.InvalidOptionsError{Option: "waitBound", Reason: "negative wait bound"}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	if err := gc.ValidateMaintenanceHold(hold, s.storeID); err != nil {
		return nil, err
	}
	if hold.Mode() != gc.LockExclusive {
		return nil, &object.CapabilityUnavailableError{
			Capability: "exclusive-maintenance-hold",
			Subject:    "gitdir.ObjectStore.RetireMIDXHeld",
		}
	}
	removed, err := s.midxStore.RetireActive(ctx, waitBound)
	if err != nil {
		return removed, err
	}
	if hErr := gc.ValidateMaintenanceHold(hold, s.storeID); hErr != nil {
		return removed, hErr
	}
	return removed, nil
}

// WriteCommitGraphHeld writes or updates s's commit-graph while validating hold
// via [gc.ValidateGraphWriteHold].
func (s *ObjectStore) WriteCommitGraphHeld(
	ctx context.Context,
	opts objcommitgraph.WriteOptions,
	hold gc.MaintenanceHold,
) (objcommitgraph.WriteResult, error) {
	if s == nil {
		return ((*objcommitgraph.Store)(nil)).Write(ctx, opts)
	}
	if err := objcommitgraph.PreflightWrite(ctx, s.format, opts); err != nil {
		return objcommitgraph.WriteResult{}, err
	}
	if err := s.checkClosed(objcommitgraph.SingleGraphPath); err != nil {
		return objcommitgraph.WriteResult{}, err
	}
	if err := gc.ValidateGraphWriteHold(hold, s.storeID); err != nil {
		return objcommitgraph.WriteResult{}, err
	}
	res, err := s.WriteCommitGraph(ctx, opts)
	if err != nil {
		return res, err
	}
	if hErr := gc.ValidateGraphWriteHold(hold, s.storeID); hErr != nil {
		return res, hErr
	}
	return res, nil
}

// WriteMIDXBitmapHeld builds and publishes a `.bitmap` sidecar beside s's
// active single-file or incremental MIDX while validating hold.
func (s *ObjectStore) WriteMIDXBitmapHeld(
	ctx context.Context,
	opts objmidx.BitmapWriteOptions,
	hold gc.MaintenanceHold,
) (objmidx.BitmapWriteResult, error) {
	if err := checkContext(ctx); err != nil {
		return objmidx.BitmapWriteResult{}, err
	}
	if s == nil || s.midxStore == nil {
		return objmidx.BitmapWriteResult{}, &object.CapabilityUnavailableError{
			Capability: "objmidx.Store",
			Subject:    "gitdir.ObjectStore.WriteMIDXBitmapHeld",
		}
	}
	if err := opts.Validate(); err != nil {
		return objmidx.BitmapWriteResult{}, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return objmidx.BitmapWriteResult{}, err
	}
	if err := gc.ValidateMaintenanceHold(hold, s.storeID); err != nil {
		return objmidx.BitmapWriteResult{}, err
	}
	res, err := s.midxStore.WriteActiveBitmap(ctx, &s.authView, opts)
	if err != nil {
		return res, err
	}
	if hErr := gc.ValidateMaintenanceHold(hold, s.storeID); hErr != nil {
		return res, hErr
	}
	return res, nil
}

// WritePackBitmapHeld builds and publishes `<stem>.bitmap` beside its installed
// pack and pack index while validating hold.
func (s *ObjectStore) WritePackBitmapHeld(
	ctx context.Context,
	stem string,
	opts objpack.BitmapWriteOptions,
	hold gc.MaintenanceHold,
) (objpack.BitmapWriteResult, error) {
	if err := checkContext(ctx); err != nil {
		return objpack.BitmapWriteResult{}, err
	}
	if s == nil || s.packStore == nil {
		return objpack.BitmapWriteResult{}, &object.CapabilityUnavailableError{
			Capability: "objpack.Store",
			Subject:    "gitdir.ObjectStore.WritePackBitmapHeld",
		}
	}
	if err := opts.Validate(); err != nil {
		return objpack.BitmapWriteResult{}, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return objpack.BitmapWriteResult{}, err
	}
	if err := gc.ValidateMaintenanceHold(hold, s.storeID); err != nil {
		return objpack.BitmapWriteResult{}, err
	}
	res, err := s.packStore.WritePackBitmap(ctx, &s.authView, stem, opts)
	if err != nil {
		return res, err
	}
	if hErr := gc.ValidateMaintenanceHold(hold, s.storeID); hErr != nil {
		return res, hErr
	}
	return res, nil
}

// RetireBitmapsHeld unlinks local `.bitmap` sidecars under `<objectsDir>/pack`
// and `<objectsDir>/pack/multi-pack-index.d` outside keepPaths (and active
// incremental MIDX layers when keepActiveMIDXLayers is true) while validating
// an exclusive maintenance hold.
func (s *ObjectStore) RetireBitmapsHeld(
	ctx context.Context,
	keepPaths []string,
	keepActiveMIDXLayers bool,
	hold gc.MaintenanceHold,
) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.ObjectStore",
			Subject:    "gitdir.ObjectStore.RetireBitmapsHeld",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	if err := gc.ValidateMaintenanceHold(hold, s.storeID); err != nil {
		return nil, err
	}
	if hold.Mode() != gc.LockExclusive {
		return nil, &object.CapabilityUnavailableError{
			Capability: "exclusive-maintenance-hold",
			Subject:    "gitdir.ObjectStore.RetireBitmapsHeld",
		}
	}

	keepSet := make(map[string]bool, len(keepPaths))
	for _, kp := range keepPaths {
		if kp != "" {
			keepSet[filepath.Clean(kp)] = true
		}
	}
	pDir := s.packDir()
	incDir := filepath.Join(pDir, "multi-pack-index.d")
	if keepActiveMIDXLayers && s.midxStore != nil {
		for _, dec := range s.midxStore.ActiveLayers() {
			if dec != nil && dec.Checksum.IsSet() {
				keepSet[filepath.Clean(filepath.Join(incDir, "multi-pack-index-"+dec.Checksum.String()+".bitmap"))] = true
			}
		}
	}

	var removed []string
	for _, dir := range []string{pDir, incDir} {
		entries, dErr := os.ReadDir(dir)
		if dErr != nil {
			if errors.Is(dErr, os.ErrNotExist) {
				continue
			}
			return removed, &object.StorageFailureError{Location: dir, Cause: dErr}
		}
		dirModified := false
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".bitmap") {
				continue
			}
			full := filepath.Clean(filepath.Join(dir, ent.Name()))
			if keepSet[full] {
				continue
			}
			_, id, lErr := fsio.LstatWithIdentity(full)
			if lErr != nil {
				if errors.Is(lErr, os.ErrNotExist) {
					continue
				}
				return removed, &object.StorageFailureError{Location: full, Cause: lErr}
			}
			if rmErr := fsio.UnlinkOwnedOpenFile(full, nil, id); rmErr == nil {
				removed = append(removed, full)
				dirModified = true
			} else if !errors.Is(rmErr, os.ErrNotExist) {
				return removed, &object.StorageFailureError{Location: full, Cause: rmErr}
			}
		}
		if dirModified {
			if syncErr := fsio.SyncDir(dir); syncErr != nil {
				return removed, &object.OutcomeUnknownError{Subject: dir, Cause: syncErr}
			}
		}
	}
	slices.Sort(removed)
	if hErr := gc.ValidateMaintenanceHold(hold, s.storeID); hErr != nil {
		return removed, hErr
	}
	return removed, nil
}

// CleanPackGarbage removes unreferenced temporary and orphan pack/loose
// artifacts under s's exclusive maintenance lock without discarding any
// authoritative `.idx` whose `.pack` is missing.
func (s *ObjectStore) CleanPackGarbage(ctx context.Context, waitBound time.Duration) (temps []string, orphans []string, err error) {
	if err := checkContext(ctx); err != nil {
		return nil, nil, err
	}
	if s == nil {
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.ObjectStore",
			Subject:    "gitdir.ObjectStore.CleanPackGarbage",
		}
	}
	if waitBound < 0 {
		return nil, nil, &gc.InvalidOptionsError{Option: "waitBound", Reason: "negative wait bound"}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, nil, err
	}
	run := func(runCtx context.Context) {
		temps, orphans = s.reclaimStaleArtifacts(runCtx, time.Time{}, false)
	}
	if s.locker.HeldInContext(ctx) {
		run(ctx)
		return temps, orphans, nil
	}
	hErr := s.HoldMaintenanceLock(ctx, gc.LockExclusive, waitBound, s.pidLockOpts, func(lockCtx context.Context, _ gc.MaintenanceHold) error {
		run(lockCtx)
		return nil
	})
	return temps, orphans, hErr
}

// ImportAlternateObjects imports selected alternate-only object IDs into local
// pack(s) in s before a non-local-only repack rewrite, preserving promisor
// provenance from lender promisor packs and leaving `objects/info/alternates`
// read-only.
func (s *ObjectStore) ImportAlternateObjects(
	ctx context.Context,
	ids []object.ID,
	wOpts corepack.WriteOptions,
	writeRev bool,
	waitBound time.Duration,
) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.ObjectStore",
			Subject:    "gitdir.ObjectStore.ImportAlternateObjects",
		}
	}
	if waitBound < 0 {
		return nil, &gc.InvalidOptionsError{Option: "waitBound", Reason: "negative wait bound"}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	s.beginAltOp()
	defer s.endAltOp()
	alts := s.alternatesList()
	if len(alts) == 0 || len(ids) == 0 {
		return nil, nil
	}

	var written []string
	doImport := func(lockCtx context.Context) error {
		var ordIDs, promIDs []object.ID
		var promRefs []promisor.Ref
		for _, id := range object.NormalizeIDSet(ids) {
			if err := checkContext(lockCtx); err != nil {
				return err
			}
			hasLoc, hErr := s.hasLocal(lockCtx, id)
			if hErr != nil {
				return hErr
			}
			if hasLoc {
				continue
			}
			var found bool
			var isProm bool
			for _, alt := range alts {
				if alt == nil {
					continue
				}
				ok, aErr := alt.Has(lockCtx, id)
				if aErr != nil {
					return aErr
				}
				if !ok {
					continue
				}
				found = true
				pSet, pErr := alt.PromisorObjects(lockCtx)
				if pErr != nil {
					return pErr
				}
				if slices.Contains(pSet, id) {
					isProm = true
					for _, pf := range alt.repHost.Packs() {
						if pf.Promisor && len(pf.PromisorRefs) > 0 {
							if _, _, hasInPack := pf.Lookup(id); hasInPack {
								promRefs = promisor.UnionRefs(promRefs, pf.PromisorRefs)
							}
						}
					}
				}
				break
			}
			if !found {
				continue
			}
			if isProm {
				promIDs = append(promIDs, id)
			} else {
				ordIDs = append(ordIDs, id)
			}
		}

		now := s.clock.Now()
		reader := &s.authView
		if len(promIDs) > 0 {
			pfs, wErr := s.repHost.WriteSplitPacks(lockCtx, reader, promIDs, wOpts, repack.PackPublishSpec{
				Promisor:          true,
				PromisorRefs:      promRefs,
				WriteReverseIndex: writeRev,
				ModTime:           now,
			})
			if wErr != nil {
				return wErr
			}
			for _, pf := range pfs {
				written = append(written, pf.PackIdentifier())
			}
		}
		if len(ordIDs) > 0 {
			pfs, wErr := s.repHost.WriteSplitPacks(lockCtx, reader, ordIDs, wOpts, repack.PackPublishSpec{
				WriteReverseIndex: writeRev,
				ModTime:           now,
			})
			if wErr != nil {
				return wErr
			}
			for _, pf := range pfs {
				written = append(written, pf.PackIdentifier())
			}
		}
		if len(written) > 0 {
			return s.rescanPacks(context.WithoutCancel(lockCtx))
		}
		return nil
	}

	if s.locker.HeldInContext(ctx) {
		if err := doImport(ctx); err != nil {
			return written, err
		}
		return written, nil
	}
	err := s.HoldMaintenanceLock(ctx, gc.LockExclusive, waitBound, s.pidLockOpts, func(lockCtx context.Context, _ gc.MaintenanceHold) error {
		return doImport(lockCtx)
	})
	return written, err
}
