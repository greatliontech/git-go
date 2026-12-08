package gitdir

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
)

func (s *ObjectStore) currentInventoryGen(localOnly bool) uint64 {
	gen := s.inventoryGen.Load()
	if !localOnly {
		for _, alt := range s.alternatesList() {
			if alt != nil {
				gen += alt.inventoryGen.Load()
			}
		}
	}
	return gen
}

func isRetryableInventoryMiss(err error) bool {
	return errors.Is(err, object.ErrNotFound) ||
		errors.Is(err, object.ErrStale) ||
		errors.Is(err, promisor.ErrPromised)
}

func (s *ObjectStore) prepareStoreInventory(ctx context.Context, st *ObjectStore) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := st.checkClosed(st.objectsDir); err != nil {
		return err
	}
	if _, err := os.Stat(st.objectsDir); err != nil {
		return &object.StorageFailureError{Location: st.objectsDir, Cause: err}
	}
	if rErr := st.rescanPacks(ctx); rErr != nil {
		if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
			return rErr
		}
		var sf *object.StorageFailureError
		isMissingPack := errors.As(rErr, &sf) && sf != nil && errors.Is(sf.Cause, os.ErrNotExist) && strings.HasSuffix(sf.Location, ".pack")
		if !isMissingPack && !errors.Is(rErr, object.ErrCorrupt) {
			return rErr
		}
	}
	return nil
}

func (s *ObjectStore) prepareReadInventory(ctx context.Context, localOnly bool) error {
	if err := s.prepareStoreInventory(ctx, s); err != nil {
		return err
	}
	if localOnly {
		return nil
	}
	for _, alt := range s.alternatesList() {
		if alt == nil {
			continue
		}
		if err := s.prepareStoreInventory(ctx, alt); err != nil {
			return err
		}
	}
	return nil
}

func (s *ObjectStore) checkObjectsDirsExist(localOnly bool) error {
	if _, err := os.Stat(s.objectsDir); err != nil {
		return &object.StorageFailureError{Location: s.objectsDir, Cause: err}
	}
	if localOnly {
		return nil
	}
	for _, alt := range s.alternatesList() {
		if alt == nil {
			continue
		}
		if _, err := os.Stat(alt.objectsDir); err != nil {
			return &object.StorageFailureError{Location: alt.objectsDir, Cause: err}
		}
	}
	return nil
}

func (s *ObjectStore) resolveLocalTiers(ctx context.Context) ([]multi.Tier, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	closed := s.closed
	tiers := s.localTiers
	s.mu.RUnlock()
	if closed {
		return nil, &object.StorageFailureError{
			Location: s.objectsDir,
			Cause:    errGitdirObjectStoreClosed,
		}
	}
	return tiers, nil
}

func (s *ObjectStore) resolveReadTiers(ctx context.Context) ([]multi.Tier, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	closed := s.closed
	alts := s.alternates
	tiers := s.readTiers
	s.mu.RUnlock()
	if closed {
		return nil, &object.StorageFailureError{
			Location: s.objectsDir,
			Cause:    errGitdirObjectStoreClosed,
		}
	}
	for _, alt := range alts {
		if alt == nil {
			continue
		}
		if err := alt.checkClosed(alt.objectsDir); err != nil {
			return nil, err
		}
	}
	return tiers, nil
}

// Has reports whether id is present in local object storage or any resolved
// alternate object directory.
func (s *ObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return false, object.AttachSourceErrorID(id, err)
	}
	s.beginAltOp()
	defer s.endAltOp()
	gen0 := s.currentInventoryGen(false)
	ok, err := s.dynUnion.Has(ctx, id)
	if !ok && (err == nil || isRetryableInventoryMiss(err)) && ctx.Err() == nil && s.currentInventoryGen(false) != gen0 {
		ok, err = s.dynUnion.Has(ctx, id)
	}
	if err == nil && !ok {
		if dErr := s.checkObjectsDirsExist(false); dErr != nil {
			return false, object.AttachSourceErrorID(id, dErr)
		}
	}
	return ok, object.AttachSourceErrorID(id, err)
}

// HasLocal reports whether id is present in s's own local object directory
// without consulting alternates.
func (s *ObjectStore) HasLocal(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	return s.hasLocal(ctx, id)
}

func (s *ObjectStore) hasLocal(ctx context.Context, id object.ID) (bool, error) {
	if err := s.checkClosed(s.objectsDir); err != nil {
		return false, object.AttachSourceErrorID(id, err)
	}
	gen0 := s.currentInventoryGen(true)
	ok, err := s.localUnion.Has(ctx, id)
	if !ok && (err == nil || isRetryableInventoryMiss(err)) && ctx.Err() == nil && s.currentInventoryGen(true) != gen0 {
		ok, err = s.localUnion.Has(ctx, id)
	}
	if err == nil && !ok {
		if dErr := s.checkObjectsDirsExist(true); dErr != nil {
			return false, object.AttachSourceErrorID(id, dErr)
		}
	}
	return ok, object.AttachSourceErrorID(id, err)
}

func (s *ObjectStore) localObject(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	gen0 := s.currentInventoryGen(true)
	obj, err := s.localUnion.Object(ctx, id)
	if err != nil && isRetryableInventoryMiss(err) && ctx.Err() == nil && s.currentInventoryGen(true) != gen0 {
		obj, err = s.localUnion.Object(ctx, id)
	}
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			if dErr := s.checkObjectsDirsExist(true); dErr != nil {
				return nil, object.AttachSourceErrorID(id, dErr)
			}
		}
		return nil, object.AttachSourceErrorID(id, err)
	}
	return object.BindReader(obj, &s.localView), nil
}

// Object reads id from commit-graph (when enabled), local object storage, or
// resolved alternates.
func (s *ObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if s == nil {
		if ctx == nil {
			panic("gitdir: nil context.Context is misuse")
		}
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "gitdir.ObjectStore.Object",
		}
	}
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	s.beginAltOp()
	defer s.endAltOp()
	if s.readCommitGraph {
		cg, err := s.ensureCommitGraphStore(ctx)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		if cg != nil {
			obj, err := cg.ObjectBoundTo(ctx, id, s)
			if err != nil {
				return nil, object.AttachSourceErrorID(id, err)
			}
			return obj, nil
		}
	}
	return s.readRawObject(ctx, id)
}

func (s *ObjectStore) readRawObject(ctx context.Context, id object.ID) (object.Object, error) {
	return s.readRawObjectBoundTo(ctx, id, s)
}

type altOpGuardedContent struct {
	s     *ObjectStore
	inner object.Object
}

func (c *altOpGuardedContent) Size(ctx context.Context) (uint64, error) {
	c.s.beginAltOp()
	defer c.s.endAltOp()
	return c.inner.Size(ctx)
}

func (c *altOpGuardedContent) Open(ctx context.Context) (io.ReadCloser, error) {
	c.s.beginAltOp()
	defer c.s.endAltOp()
	return c.inner.Open(ctx)
}

func (c *altOpGuardedContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	c.s.beginAltOp()
	defer c.s.endAltOp()
	return object.OpenContentSized(ctx, c.inner)
}

func (s *ObjectStore) readRawObjectBoundTo(ctx context.Context, id object.ID, bound object.Reader) (object.Object, error) {
	if s == nil {
		if ctx == nil {
			panic("gitdir: nil context.Context is misuse")
		}
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "gitdir.ObjectStore.Object",
		}
	}
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	s.beginAltOp()
	defer s.endAltOp()
	gen0 := s.currentInventoryGen(false)
	uObj, err := object.ReadObjectBoundTo(ctx, s.classifiedReader, id, bound)
	if err != nil && isRetryableInventoryMiss(err) && ctx.Err() == nil && s.currentInventoryGen(false) != gen0 {
		uObj, err = object.ReadObjectBoundTo(ctx, s.classifiedReader, id, bound)
	}
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			if dErr := s.checkObjectsDirsExist(false); dErr != nil {
				return nil, object.AttachSourceErrorID(id, dErr)
			}
		}
		return nil, object.AttachSourceErrorID(id, err)
	}
	lazyObj, wrapErr := object.NewLazyObject(uObj.ID(), uObj.Kind(), &altOpGuardedContent{s: s, inner: uObj}, bound)
	if wrapErr != nil {
		return nil, object.AttachSourceErrorID(id, wrapErr)
	}
	return lazyObj, nil
}

// ReadStoredEntry opens a raw pack-reusable stored entry for id when backed by
// pack or multi-pack-index storage, satisfying [corepack.StoredEntrySource].
func (s *ObjectStore) ReadStoredEntry(ctx context.Context, id object.ID) (corepack.StoredEntry, bool, error) {
	if err := corepack.AdmitStoredEntryLookup(ctx, s.format, id); err != nil {
		return corepack.StoredEntry{}, false, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return corepack.StoredEntry{}, false, object.AttachSourceErrorID(id, err)
	}
	s.beginAltOp()
	defer s.endAltOp()
	gen0 := s.currentInventoryGen(false)
	entry, available, err := corepack.ReadStoredEntry(ctx, s.classifiedReader, id)
	if !available && (err == nil || isRetryableInventoryMiss(err)) && ctx.Err() == nil && s.currentInventoryGen(false) != gen0 {
		entry, available, err = corepack.ReadStoredEntry(ctx, s.classifiedReader, id)
	}
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			if dErr := s.checkObjectsDirsExist(false); dErr != nil {
				return corepack.StoredEntry{}, false, object.AttachSourceErrorID(id, dErr)
			}
		}
		return corepack.StoredEntry{}, false, object.AttachSourceErrorID(id, err)
	}
	return entry, available, nil
}

// PlanPackChunks plans contiguous verbatim pack chunks from s's local pack
// store, satisfying [corepack.ChunkSource].
func (s *ObjectStore) PlanPackChunks(ctx context.Context, wanted []object.ID, opts corepack.ChunkOptions) ([]corepack.ChunkSpan, []object.ID, error) {
	if s == nil || s.packStore == nil {
		if ctx == nil {
			panic("gitdir: nil context.Context is misuse")
		}
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "pack.ChunkSource",
			Subject:    "gitdir.ObjectStore.PlanPackChunks",
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, nil, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, nil, err
	}
	return s.packStore.PlanPackChunks(ctx, wanted, opts)
}

// OpenPackChunk opens a pinned, CRC-verified raw byte stream for span from s's
// local pack store, satisfying [corepack.ChunkSource].
func (s *ObjectStore) OpenPackChunk(ctx context.Context, span corepack.ChunkSpan) (corepack.Chunk, error) {
	if s == nil || s.packStore == nil {
		if ctx == nil {
			panic("gitdir: nil context.Context is misuse")
		}
		return corepack.Chunk{}, &object.CapabilityUnavailableError{
			Capability: "pack.ChunkSource",
			Subject:    "gitdir.ObjectStore.OpenPackChunk",
		}
	}
	if err := checkContext(ctx); err != nil {
		return corepack.Chunk{}, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return corepack.Chunk{}, err
	}
	return s.packStore.OpenPackChunk(ctx, span)
}

// StoredSize returns the exact on-disk byte size of id across local MIDX, pack,
// loose, and alternate storage tiers.
func (s *ObjectStore) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	if s == nil {
		if ctx == nil {
			panic("gitdir: nil context.Context is misuse")
		}
		return 0, &object.CapabilityUnavailableError{
			Capability: "object.StoredSizeReader",
			Subject:    "gitdir.ObjectStore.StoredSize",
		}
	}
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return 0, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return 0, object.AttachSourceErrorID(id, err)
	}
	s.beginAltOp()
	defer s.endAltOp()
	gen0 := s.currentInventoryGen(false)
	sz, err := object.StoredSize(ctx, s.classifiedReader, id)
	if err != nil && isRetryableInventoryMiss(err) && ctx.Err() == nil && s.currentInventoryGen(false) != gen0 {
		sz, err = object.StoredSize(ctx, s.classifiedReader, id)
	}
	if err != nil && errors.Is(err, object.ErrNotFound) {
		if dErr := s.checkObjectsDirsExist(false); dErr != nil {
			return 0, object.AttachSourceErrorID(id, dErr)
		}
	}
	return sz, object.AttachSourceErrorID(id, err)
}

// ResolvePrefix resolves an unambiguous hexadecimal object ID prefix across
// local storage and resolved alternates.
func (s *ObjectStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if _, err := object.AdmitResolvePrefix(ctx, s.format, s.minPrefixHexLen, hexPrefix); err != nil {
		return object.ID{}, err
	}
	s.beginAltOp()
	defer s.endAltOp()
	if err := s.prepareReadInventory(ctx, false); err != nil {
		return object.ID{}, err
	}
	return s.dynUnion.ResolvePrefix(ctx, hexPrefix)
}

// Each invokes fn for each distinct object ID across local storage and resolved
// alternates in sorted order.
func (s *ObjectStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("gitdir: nil Each callback is misuse")
	}
	s.beginAltOp()
	defer s.endAltOp()
	if err := s.prepareReadInventory(ctx, false); err != nil {
		return err
	}
	return s.dynUnion.Each(ctx, fn)
}

// LocalEach invokes fn for each distinct object ID in s's own local object
// directory in sorted order without consulting alternates.
func (s *ObjectStore) LocalEach(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("gitdir: nil LocalEach callback is misuse")
	}
	if err := s.prepareReadInventory(ctx, true); err != nil {
		return err
	}
	return s.localUnion.LocalEach(ctx, fn)
}

func (s *ObjectStore) collectAllIDs(ctx context.Context, includeAlternates bool) ([]object.ID, error) {
	if includeAlternates {
		s.beginAltOp()
		defer s.endAltOp()
	}
	if err := s.prepareReadInventory(ctx, !includeAlternates); err != nil {
		return nil, err
	}
	u := s.localUnion
	if includeAlternates {
		u = s.dynUnion
	}
	var ids []object.ID
	if err := u.Each(ctx, func(id object.ID) error {
		ids = append(ids, id)
		return nil
	}); err != nil {
		return nil, err
	}
	return ids, nil
}

// Age returns the freshest observed modification time of id across local loose
// and pack storage.
func (s *ObjectStore) Age(ctx context.Context, id object.ID) (time.Time, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return time.Time{}, err
	}
	if err := s.prepareReadInventory(ctx, true); err != nil {
		return time.Time{}, object.AttachSourceErrorID(id, err)
	}
	age, err := s.localUnion.Age(ctx, id)
	return age, object.AttachSourceErrorID(id, err)
}
