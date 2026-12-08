package gitdir

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	objloose "github.com/greatliontech/git-go/stores/object/loose"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
	"github.com/greatliontech/git-go/transport/static"
)

// InfoPacksResult reports the outcome of [ObjectStore.UpdateInfoPacks].
type InfoPacksResult struct {
	Path      string
	Written   bool
	PackNames []string
}

// Persist writes objs to local object storage, persisting single objects as
// loose files (unless configured otherwise) and multi-object batches as packs.
func (s *ObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return err
		}
	}
	s.beginAltOp()
	defer s.endAltOp()
	return s.compStore.Persist(ctx, objs...)
}

func (s *ObjectStore) routePersistBatch(ctx context.Context, batch []object.PersistEntry) error {
	if err := s.checkClosed(s.objectsDir); err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}
	if len(batch) == 1 && !s.persistSingleAsPack {
		e := batch[0]
		return s.looseStore.WriteLooseObject(ctx, e.Object.ID(), e.Kind, e.Data, s.clock.Now())
	}
	tempSrc := newTempObjectSource(s.format, &s.authView)
	ids := make([]object.ID, len(batch))
	for i, e := range batch {
		id := e.Object.ID()
		tempSrc.put(id, e.Kind, e.Data)
		ids[i] = id
	}
	_, err := s.syncObjectsDirAfterPackPublish(s.packStore.WriteAndPublishPackWithOptions(ctx, tempSrc, ids, corepack.DefaultWriteOptions(), objpack.PackPublishOptions{}))
	return err
}

// PersistPromisor persists objs into a promisor-marked local packfile.
func (s *ObjectStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	return s.persistObjectsWithValidation(ctx, objs, true, false, nil)
}

// PersistValidated persists objs after verifying that all referenced object
// links resolve to objects of the expected kind or permitted shallow/promisor
// boundaries.
func (s *ObjectStore) PersistValidated(ctx context.Context, objs ...object.Object) error {
	return s.persistObjectsWithValidation(ctx, objs, false, true, nil)
}

func (s *ObjectStore) persistObjectsWithValidation(ctx context.Context, objs []object.Object, markPromisor, validateLinks bool, shallowOverride []object.ID) error {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return err
		}
	}
	s.beginAltOp()
	defer s.endAltOp()
	rootSet := make(map[object.ID]bool, len(objs))
	for _, o := range objs {
		if o != nil {
			rootSet[o.ID()] = true
		}
	}
	ownsObject := func(obj object.Object) bool {
		return object.HasAuthoritativeReader(obj, func(cur object.Reader) bool {
			return object.SameReader(cur, s) ||
				object.SameReader(cur, s.compStore) ||
				object.SameReader(cur, s.dynUnion) ||
				object.SameReader(cur, s.localUnion) ||
				object.SameReader(cur, s.looseStore) ||
				object.SameReader(cur, s.midxStore) ||
				object.SameReader(cur, s.packStore) ||
				object.SameReader(cur, &s.authView)
		})
	}
	tempSrc := newTempObjectSource(s.format, &s.authView)
	var reliedIDs, allBatchIDs []object.ID
	batch, err := object.CollectPersistBatch(ctx, s.format, &s.authView, func(ctx context.Context, held object.Object) error {
		id := held.ID()
		if !markPromisor && !rootSet[id] && !object.HasInMemoryPayload(held) && ownsObject(held) {
			if local, lErr := s.hasLocal(ctx, id); lErr == nil && local {
				if refErr := s.Refresh(ctx, id); refErr != nil {
					return refErr
				}
				reliedIDs = append(reliedIDs, id)
			}
			return nil
		}
		data, rErr := object.ReadAll(ctx, held)
		if rErr != nil {
			return rErr
		}
		existingObj, oErr := s.readRawObject(ctx, id)
		if oErr != nil {
			return oErr
		}
		existingData, eErr := object.ReadAll(ctx, existingObj)
		if eErr != nil {
			return eErr
		}
		if existingObj.Kind() != held.Kind() || !bytes.Equal(existingData, data) {
			return &object.IDCollisionError{ID: id, ExpectedKind: existingObj.Kind(), ActualKind: held.Kind()}
		}
		actualID, hErr := object.HashObject(ctx, s.format, held.Kind(), int64(len(data)), bytes.NewReader(data))
		if hErr != nil {
			return object.AttachSourceErrorID(id, hErr)
		}
		if actualID != id {
			return &object.CorruptError{ID: id, Detail: "persisted object digest mismatch"}
		}
		if local, lErr := s.hasLocal(ctx, id); lErr == nil && local {
			if refErr := s.Refresh(ctx, id); refErr != nil {
				return refErr
			}
			reliedIDs = append(reliedIDs, id)
		}
		if markPromisor {
			tempSrc.put(id, held.Kind(), data)
			allBatchIDs = append(allBatchIDs, id)
		}
		return nil
	}, objs...)
	if err != nil || len(objs) == 0 {
		return err
	}

	shallowList := shallowOverride
	if shallowList == nil {
		var shErr error
		shallowList, shErr = s.ShallowBoundary(ctx)
		if shErr != nil {
			return shErr
		}
	}
	shallowMap := make(map[object.ID]bool, len(shallowList))
	for _, id := range shallowList {
		shallowMap[id] = true
	}
	promisedMap, err := s.PromisedIDMap(ctx)
	if err != nil {
		return err
	}
	var toWrite []object.ID
	toWriteKind := make(map[object.ID]object.Kind, len(batch))
	for _, entry := range batch {
		id := entry.Object.ID()
		links, lErr := object.ReadLinks(s.format, entry.Kind, entry.Data)
		if lErr != nil && validateLinks {
			return lErr
		}
		if lErr == nil {
			for _, link := range links {
				if markPromisor {
					promisedMap[link.ID] = id
				}
				if validateLinks {
					if err := s.validateLinkTarget(ctx, id, entry.Kind, link, toWriteKind, shallowMap, promisedMap); err != nil {
						return err
					}
				}
				if local, hErr := s.hasLocal(ctx, link.ID); hErr == nil && local {
					if refErr := s.Refresh(ctx, link.ID); refErr != nil {
						return refErr
					}
					reliedIDs = append(reliedIDs, link.ID)
				}
			}
		}
		tempSrc.put(id, entry.Kind, entry.Data)
		toWrite, allBatchIDs = append(toWrite, id), append(allBatchIDs, id)
		toWriteKind[id] = entry.Kind
	}

	if markPromisor {
		if len(allBatchIDs) == 0 {
			return nil
		}
		if err := s.syncCausalDependencies(ctx, reliedIDs); err != nil {
			return err
		}
		_, err := s.syncObjectsDirAfterPackPublish(s.packStore.WriteAndPublishPackWithOptions(ctx, tempSrc, allBatchIDs, corepack.DefaultWriteOptions(), objpack.PackPublishOptions{Promisor: true}))
		return err
	}
	if len(toWrite) == 0 {
		if len(reliedIDs) > 0 {
			return s.syncCausalDependencies(ctx, reliedIDs)
		}
		return nil
	}
	if err := s.syncCausalDependencies(ctx, reliedIDs); err != nil {
		return err
	}
	return s.routePersistBatch(ctx, batch)
}

func (s *ObjectStore) validateLinkTarget(ctx context.Context, sourceID object.ID, sourceKind object.Kind, link object.Link, batchKinds map[object.ID]object.Kind, shallowMap map[object.ID]bool, promisedMap map[object.ID]object.ID) error {
	if bKind, inBatch := batchKinds[link.ID]; inBatch {
		if bKind != link.ExpectedKind {
			return &object.UnexpectedObjectTypeError{ID: link.ID, Expected: link.ExpectedKind, Actual: bKind}
		}
		return nil
	}
	targetObj, err := s.readRawObject(ctx, link.ID)
	if err == nil {
		if targetObj.Kind() != link.ExpectedKind {
			return &object.UnexpectedObjectTypeError{ID: link.ID, Expected: link.ExpectedKind, Actual: targetObj.Kind()}
		}
		return nil
	}
	if !errors.Is(err, object.ErrNotFound) && !errors.Is(err, promisor.ErrPromised) {
		return err
	}
	if (sourceKind == object.KindCommit && link.ExpectedKind == object.KindCommit && shallowMap[sourceID]) || promisedMap[link.ID].IsSet() {
		return nil
	}
	return &object.MissingObjectError{ID: link.ID}
}

func (s *ObjectStore) syncObjectsDirAfterPackPublish(pf *objpack.Packfile, err error) (*objpack.Packfile, error) {
	if err != nil {
		return nil, err
	}
	if sErr := fsio.SyncDir(s.objectsDir); sErr != nil {
		var subject string
		if pf != nil {
			subject = pf.IndexPath()
		}
		return nil, &object.OutcomeUnknownError{Subject: subject, Cause: sErr}
	}
	return pf, nil
}

// IngestPack streams, indexes, and publishes a packfile from r into local pack
// storage, resolving thin bases against s when opts.AllowThin is set.
func (s *ObjectStore) IngestPack(ctx context.Context, r io.Reader, opts objpack.PackPublishOptions) (*objpack.Packfile, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return nil, err
		}
	}
	if opts.AllowThin {
		opts.BaseSource = &s.authView
	}
	return s.syncObjectsDirAfterPackPublish(s.packStore.IngestPack(ctx, r, opts))
}

// PublishPackBytes indexes and publishes raw packBytes into local pack storage,
// resolving thin bases against s when opts.AllowThin is set.
func (s *ObjectStore) PublishPackBytes(ctx context.Context, packBytes []byte, opts objpack.PackPublishOptions) (*objpack.Packfile, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return nil, err
		}
	}
	if opts.AllowThin {
		opts.BaseSource = &s.authView
	}
	return s.syncObjectsDirAfterPackPublish(s.packStore.PublishPackBytes(ctx, packBytes, opts))
}

func (s *ObjectStore) notePackWritten() {
	s.mu.Lock()
	s.causalPacksDirty = true
	s.mu.Unlock()
	s.inventoryGen.Add(1)
}

func (s *ObjectStore) notePackRemoved() {
	s.beginAltOp()
	defer s.endAltOp()
	if s.midxStore != nil {
		s.midxStore.InvalidateCache()
	}
	if cg := s.currentCommitGraphStore(); cg != nil {
		cg.InvalidateCache()
	}
	s.inventoryGen.Add(1)
}

// DeleteUnlistedPack removes an inactive pack stem's pack and sidecar files from
// local pack storage.
func (s *ObjectStore) DeleteUnlistedPack(ctx context.Context, stem string) error {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return err
		}
	}
	return s.packStore.DeleteUnlistedPack(ctx, stem)
}

// PackNames rescans the local pack directory and returns all local pack
// basenames (`pack-<hex>.pack`) in sorted order, implementing [PackInventory].
func (s *ObjectStore) PackNames(ctx context.Context) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.PackInventory",
			Subject:    "gitdir.ObjectStore.PackNames",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	if err := s.rescanPacks(ctx); err != nil {
		return nil, err
	}
	packs := s.packStore.Packfiles()
	lexicalPacks := make([]string, 0, len(packs))
	for _, pf := range packs {
		lexicalPacks = append(lexicalPacks, pf.Name()+".pack")
	}
	slices.Sort(lexicalPacks)
	return lexicalPacks, nil
}

// UpdateInfoPacks writes or refreshes `<objectsDir>/info/packs` listing the
// store's local packs, preserving existing pack order when valid and leaving an
// unchanged file untouched when force is false.
func (s *ObjectStore) UpdateInfoPacks(ctx context.Context, force bool) (InfoPacksResult, error) {
	lexicalPacks, err := s.PackNames(ctx)
	if err != nil {
		return InfoPacksResult{}, err
	}

	infoPacksPath := filepath.Join(s.infoDir(), "packs")
	_, oldBytes, readErr := fsio.ReadNonDir(infoPacksPath)
	oldExists := readErr == nil
	ordered := static.OrderInfoPacks(oldBytes, oldExists, lexicalPacks)
	newBytes := static.FormatInfoPacks(ordered)
	if !force && oldExists && bytes.Equal(oldBytes, newBytes) {
		return InfoPacksResult{Path: infoPacksPath, Written: false, PackNames: ordered}, nil
	}

	if err := lockfile.WriteAtomic(ctx, infoPacksPath, newBytes, lockfile.TempOptions{
		Perm:          s.sharedPerm,
		BaseMode:      0o644,
		CreateParents: true,
	}); err != nil {
		return InfoPacksResult{}, mapGitdirLockfileErr(infoPacksPath, infoPacksPath, err)
	}
	if err := fsio.SyncDir(s.objectsDir); err != nil {
		return InfoPacksResult{}, &object.OutcomeUnknownError{Subject: infoPacksPath, Cause: err}
	}
	return InfoPacksResult{Path: infoPacksPath, Written: true, PackNames: ordered}, nil
}

func (s *ObjectStore) syncCausalDependencies(ctx context.Context, reliedIDs []object.ID) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.rescanPacks(ctx); err != nil {
		return err
	}
	packs := s.Packs()
	shards, syncedPacks := make(map[string]bool), make(map[string]bool)
	syncPackFiles := func(pf *objpack.Packfile, id object.ID) error {
		if syncedPacks[pf.Name()] {
			return nil
		}
		syncedPacks[pf.Name()] = true
		for _, p := range []string{pf.PackPath(), pf.IndexPath()} {
			if err := fsio.SyncRegular(p); err != nil {
				return &object.StorageFailureError{ID: id, Location: p, Cause: err}
			}
		}
		stemPath := strings.TrimSuffix(pf.PackPath(), ".pack")
		for _, ext := range []string{".mtimes", ".rev", ".promisor", ".keep"} {
			scPath := stemPath + ext
			if _, statErr := os.Stat(scPath); statErr == nil {
				if err := fsio.SyncRegular(scPath); err != nil {
					return &object.StorageFailureError{ID: id, Location: scPath, Cause: err}
				}
			}
		}
		return nil
	}

	if len(reliedIDs) > 0 {
		for _, id := range reliedIDs {
			foundCopy := false
			if loosePath, lErr := objloose.ObjectPath(s.objectsDir, id); lErr == nil {
				if _, statErr := os.Stat(loosePath); statErr == nil {
					foundCopy = true
					if err := fsio.SyncRegular(loosePath); err != nil {
						return &object.StorageFailureError{ID: id, Location: loosePath, Cause: err}
					}
					shards[id.String()[:2]] = true
				} else if !errors.Is(statErr, os.ErrNotExist) {
					return &object.StorageFailureError{ID: id, Location: loosePath, Cause: statErr}
				}
			}
			for _, pf := range packs {
				if _, _, ok := pf.Lookup(id); ok {
					if _, statErr := os.Stat(pf.PackPath()); statErr == nil {
						foundCopy = true
						if err := syncPackFiles(pf, id); err != nil {
							return err
						}
					} else if !errors.Is(statErr, os.ErrNotExist) {
						return &object.StorageFailureError{ID: id, Location: pf.PackPath(), Cause: statErr}
					}
				}
			}
			if !foundCopy {
				return &object.MissingObjectError{ID: id}
			}
		}
	} else {
		if topEntries, err := os.ReadDir(s.objectsDir); err == nil {
			for _, te := range topEntries {
				if te.IsDir() && len(te.Name()) == 2 {
					shards[te.Name()] = true
				}
			}
		}
		for _, pf := range packs {
			if err := syncPackFiles(pf, object.ID{}); err != nil {
				return err
			}
		}
	}
	for shard := range shards {
		shardPath := filepath.Join(s.objectsDir, shard)
		if fi, err := os.Stat(shardPath); err == nil && fi.IsDir() {
			if err := fsio.SyncDir(shardPath); err != nil {
				return &object.StorageFailureError{Location: shardPath, Cause: err}
			}
		}
	}
	pDir := s.packDir()
	if fi, err := os.Stat(pDir); err == nil && fi.IsDir() {
		if err := fsio.SyncDir(pDir); err != nil {
			return &object.StorageFailureError{Location: pDir, Cause: err}
		}
	}
	if err := fsio.SyncDir(s.objectsDir); err != nil {
		return &object.StorageFailureError{Location: s.objectsDir, Cause: err}
	}
	return nil
}

func (s *ObjectStore) syncPriorDurableWrites(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	shards := make([]string, 0, len(s.causalLooseShards))
	for sh := range s.causalLooseShards {
		shards = append(shards, sh)
	}
	s.causalLooseShards = make(map[string]bool)
	s.causalPacksDirty = false
	s.mu.Unlock()

	for _, sh := range shards {
		shDir := filepath.Join(s.objectsDir, sh)
		if entries, err := os.ReadDir(shDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					_ = fsio.SyncRegular(filepath.Join(shDir, e.Name()))
				}
			}
			_ = fsio.SyncDir(shDir)
		}
	}
	pDir := s.packDir()
	if fi, err := os.Stat(pDir); err == nil && fi.IsDir() {
		for _, pf := range s.Packs() {
			_ = fsio.SyncRegular(pf.PackPath())
			_ = fsio.SyncRegular(pf.IndexPath())
		}
		_ = fsio.SyncDir(pDir)
	}
	_ = fsio.SyncDir(s.objectsDir)
	return nil
}

// Refresh updates the modification time of id across local loose and non-cruft
// pack storage so concurrent pruning observes recent liveness.
func (s *ObjectStore) Refresh(ctx context.Context, id object.ID) error {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return object.AttachSourceErrorID(id, err)
	}
	doRefresh := func(rCtx context.Context) error {
		prevAge, err := s.localUnion.Age(rCtx, id)
		if err != nil {
			return object.AttachSourceErrorID(id, err)
		}
		newAge := object.RefreshAge(prevAge, s.clock.Now(), s.clock.Step())
		loosePath, err := objloose.ObjectPath(s.objectsDir, id)
		if err != nil {
			return err
		}
		hasLoose := false
		if _, statErr := os.Stat(loosePath); statErr == nil {
			hasLoose = true
			if err := s.looseStore.UpdateAge(rCtx, id, newAge); err != nil {
				return object.AttachSourceErrorID(id, err)
			}
		}
		hasOrdinaryPack, hasCruftPack := false, false
		for _, pf := range s.Packs() {
			if _, _, ok := pf.Lookup(id); !ok {
				continue
			}
			if pf.Cruft() {
				hasCruftPack = true
				continue
			}
			hasOrdinaryPack = true
			if err := s.packStore.BumpPackModTime(rCtx, pf.Name(), newAge); err != nil {
				return object.AttachSourceErrorID(id, err)
			}
		}
		if !hasLoose && !hasOrdinaryPack && hasCruftPack {
			obj, pErr := s.readRawObject(rCtx, id)
			if pErr != nil {
				return object.AttachSourceErrorID(id, pErr)
			}
			payload, pErr := object.ReadAll(rCtx, obj)
			if pErr != nil {
				return object.AttachSourceErrorID(id, pErr)
			}
			if wErr := s.looseStore.WriteLooseObject(rCtx, id, obj.Kind(), payload, newAge); wErr != nil {
				return object.AttachSourceErrorID(id, wErr)
			}
		}
		return nil
	}
	if s.locker.HeldInContext(ctx) {
		return doRefresh(ctx)
	}
	return s.HoldMaintenanceLock(ctx, gc.LockShared, s.maintenanceLockTimeout, s.pidLockOpts, func(lockCtx context.Context, _ gc.MaintenanceHold) error {
		return doRefresh(lockCtx)
	})
}

// ExportPacks writes split packfile artifacts from s according to opts.
func (s *ObjectStore) ExportPacks(ctx context.Context, opts objpack.ExportOptions) (objpack.ExportResult, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return objpack.ExportResult{}, err
		}
	}
	if opts.Clock == nil {
		opts.Clock = s.clock
	}
	return objpack.ExportPacks(ctx, &s.authView, opts)
}

type tempObjectSource struct {
	format   object.Format
	fallback object.Reader
	kinds    map[object.ID]object.Kind
	payloads map[object.ID][]byte
}

func newTempObjectSource(format object.Format, fallback object.Reader) *tempObjectSource {
	return &tempObjectSource{
		format:   format,
		fallback: fallback,
		kinds:    make(map[object.ID]object.Kind),
		payloads: make(map[object.ID][]byte),
	}
}

func (t *tempObjectSource) put(id object.ID, kind object.Kind, data []byte) {
	t.kinds[id], t.payloads[id] = kind, data
}

func (t *tempObjectSource) Format() object.Format { return t.format }

func (t *tempObjectSource) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if data, ok := t.payloads[id]; ok {
		return object.NewLazyObject(id, t.kinds[id], &sliceContent{id: id, data: data}, t)
	}
	return t.fallback.Object(ctx, id)
}

type sliceContent struct {
	id   object.ID
	data []byte
}

func (c *sliceContent) Size(_ context.Context) (uint64, error) { return uint64(len(c.data)), nil }
func (c *sliceContent) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return object.NewCheckedContentStream(ctx, c.id, uint64(len(c.data)), io.NopCloser(bytes.NewReader(c.data))), nil
}
