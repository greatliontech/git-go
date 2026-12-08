package objpack

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

type (
	visitedBasesKey  struct{}
	storeBaseAdapter struct {
		store       *Store
		currentPack *Packfile
	}
	packObjectContent struct {
		store    *Store
		id       object.ID
		kind     object.Kind
		declSize uint64
	}
	pinnedStreamReader struct {
		rc             io.ReadCloser
		pf             *Packfile
		pin            pack.EntryPin
		releaseOnce    sync.Once
		released       atomic.Bool
		closedByCaller atomic.Bool
		closeErr       error
		termErr        error
	}
)

func (r *pinnedStreamReader) UnwrapEntryStream() io.ReadCloser { return r.rc }

func (r *pinnedStreamReader) releaseResources(readErr error) error {
	r.releaseOnce.Do(func() {
		var err error
		if r.rc != nil {
			err = r.rc.Close()
		}
		r.pf.release()
		if r.pin != nil {
			if pErr := r.pin.Release(); pErr != nil {
				err = errors.Join(err, pErr)
			}
		}
		r.closeErr = err
		switch {
		case readErr == nil:
			r.termErr = err
		case readErr == io.EOF:
			if err != nil {
				r.termErr = err
			} else {
				r.termErr = io.EOF
			}
		default:
			if err != nil {
				r.termErr = errors.Join(readErr, err)
			} else {
				r.termErr = readErr
			}
		}
		r.released.Store(true)
	})
	return r.closeErr
}

func (r *pinnedStreamReader) Read(p []byte) (int, error) {
	if r.closedByCaller.Load() {
		return r.rc.Read(p)
	}
	if r.released.Load() {
		if r.termErr != nil {
			return 0, r.termErr
		}
		return r.rc.Read(p)
	}
	n, err := r.rc.Read(p)
	if err != nil {
		cErr := r.releaseResources(err)
		if err == io.EOF {
			if cErr != nil {
				return n, cErr
			}
			return n, io.EOF
		}
		if cErr != nil {
			return n, errors.Join(err, cErr)
		}
		return n, err
	}
	return n, nil
}

func (r *pinnedStreamReader) Close() error {
	if !r.closedByCaller.CompareAndSwap(false, true) {
		return nil
	}
	return r.releaseResources(nil)
}

// ResolveEntryAt resolves targetID at index position idxPos and byte offset in
// p, returning the decoded header and, when needPayload is true, full payload bytes.
func (p *Packfile) ResolveEntryAt(ctx context.Context, idxPos uint32, offset uint64, targetID object.ID, needPayload bool) (object.Kind, uint64, []byte, error) {
	if err := checkContext(ctx); err != nil {
		return object.KindInvalid, 0, nil, object.AttachSourceErrorID(targetID, err)
	}
	if !p.tryRetain() {
		return object.KindInvalid, 0, nil, &object.StaleError{ID: targetID}
	}
	defer p.release()
	if uint64(idxPos) >= uint64(len(p.nextOffset)) || offset >= p.nextOffset[idxPos] || p.nextOffset[idxPos] > p.packSize {
		return object.KindInvalid, 0, nil, &object.CorruptError{ID: targetID, Location: p.packPath}
	}
	if !needPayload {
		kind, size, err := p.indexed.HeaderAtOffsetForID(ctx, targetID, offset)
		if err != nil {
			return object.KindInvalid, 0, nil, normalizePackResolveError(targetID, p.packPath, err)
		}
		return kind, size, nil, nil
	}
	kind, payload, err := p.indexed.ReadAtOffsetForID(ctx, targetID, offset)
	if err != nil {
		return object.KindInvalid, 0, nil, normalizePackResolveError(targetID, p.packPath, err)
	}
	return kind, uint64(len(payload)), payload, nil
}

// OpenEntryStreamAt opens a retained payload stream for targetID at index
// position idxPos and byte offset in p.
func (p *Packfile) OpenEntryStreamAt(ctx context.Context, idxPos uint32, offset uint64, targetID object.ID, expectedKind object.Kind, expectedSize uint64) (io.ReadCloser, error) {
	if err := checkContext(ctx); err != nil {
		return nil, object.AttachSourceErrorID(targetID, err)
	}
	if !p.tryRetain() {
		return nil, &object.StaleError{ID: targetID}
	}
	committed := false
	defer func() {
		if !committed {
			p.release()
		}
	}()
	if uint64(idxPos) >= uint64(len(p.nextOffset)) || offset >= p.nextOffset[idxPos] || p.nextOffset[idxPos] > p.packSize {
		return nil, &object.CorruptError{ID: targetID, Location: p.packPath}
	}
	rc, err := p.indexed.OpenAtOffsetForID(ctx, targetID, offset, expectedKind, expectedSize)
	if err != nil {
		return nil, normalizePackResolveError(targetID, p.packPath, err)
	}
	committed = true
	return &pinnedStreamReader{rc: rc, pf: p}, nil
}

// OpenPinnedStoredEntry opens a pinned raw [pack.StoredEntry] for id at index
// position idxPos and byte offset in p.
func (p *Packfile) OpenPinnedStoredEntry(ctx context.Context, idxPos uint32, offset uint64, id object.ID, pin pack.EntryPin) (pack.StoredEntry, error) {
	if err := checkContext(ctx); err != nil {
		return pack.StoredEntry{}, object.AttachSourceErrorID(id, err)
	}
	if !p.tryRetain() {
		return pack.StoredEntry{}, &object.StaleError{ID: id}
	}
	committed := false
	defer func() {
		if !committed {
			p.release()
		}
	}()
	if uint64(idxPos) >= uint64(len(p.nextOffset)) || offset >= p.nextOffset[idxPos] || p.nextOffset[idxPos] > p.packSize {
		return pack.StoredEntry{}, &object.CorruptError{ID: id, Location: p.packPath}
	}
	rawSE, err := p.indexed.OpenStoredEntryAtOffset(ctx, id, offset)
	if err != nil {
		return pack.StoredEntry{}, normalizePackResolveError(id, p.packPath, err)
	}
	heldStream := &pinnedStreamReader{rc: rawSE.Stream, pf: p}
	rawSE.SourcePackID = p.name
	rawSE.Pin = pin
	rawSE.Stream = pack.NewCheckedEntryStream(ctx, id, rawSE.CompressedSize, pin, func() error { return nil }, heldStream)
	committed = true
	return rawSE, nil
}
func normalizePackResolveError(targetID object.ID, packPath string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return object.AttachSourceErrorID(targetID, err)
	}
	if errors.Is(err, object.ErrCorrupt) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		var corr *object.CorruptError
		if errors.As(err, &corr) {
			cp := *corr
			cp.ID = targetID
			if cp.Location == "" {
				cp.Location = packPath
			}
			return &cp
		}
		return &object.CorruptError{ID: targetID, Location: packPath, Detail: err.Error()}
	}
	return object.AttachSourceErrorID(targetID, err)
}

func (a *storeBaseAdapter) Object(ctx context.Context, baseID object.ID) (object.Object, error) {
	visited, _ := ctx.Value(visitedBasesKey{}).(map[object.ID]bool)
	if visited[baseID] {
		return nil, &object.CorruptError{BaseID: baseID, Location: a.currentPack.name, Detail: "cross-pack REF_DELTA cycle detected"}
	}
	nextVisited := make(map[object.ID]bool, len(visited)+1)
	for k, v := range visited {
		nextVisited[k] = v
	}
	nextVisited[baseID] = true
	ctx = context.WithValue(ctx, visitedBasesKey{}, nextVisited)
	a.store.mu.RLock()
	otherPf, e, _, ok := a.store.findObjectLocationLocked(baseID)
	retained := ok && otherPf.tryRetain()
	baseReader := a.store.baseRead
	a.store.mu.RUnlock()
	if retained {
		defer otherPf.release()
		kind, declSize, err := otherPf.IndexedPack().HeaderAtOffsetForID(ctx, baseID, e.Offset)
		if err != nil {
			return nil, err
		}
		return object.NewLazyObject(baseID, kind, &packObjectContent{store: a.store, id: baseID, kind: kind, declSize: declSize}, a.store)
	}
	if baseReader != nil {
		return baseReader.Object(ctx, baseID)
	}
	return nil, &object.MissingObjectError{ID: baseID}
}
func (s *Store) wirePackfileBaseReader(pf *Packfile) {
	if pf == nil || pf.indexed == nil || pf.closeState == nil {
		return
	}
	if pf.closeState.wiredStore.Load() == s {
		return
	}
	pf.indexed.SetExternalBaseReader(&storeBaseAdapter{store: s, currentPack: pf})
	pf.closeState.wiredStore.Store(s)
}

func (s *Store) findObjectLocationLocked(id object.ID) (*Packfile, pack.IndexEntry, int, bool) {
	var fallback *Packfile
	var fbEntry pack.IndexEntry
	var fbPos int
	for _, pf := range s.packs {
		if e, pos, ok := pf.idx.Lookup(id); ok {
			if !s.pins.IsDeferred(pf.name) {
				return pf, e, pos, true
			}
			if fallback == nil {
				fallback, fbEntry, fbPos = pf, e, pos
			}
		}
	}
	if fallback != nil {
		return fallback, fbEntry, fbPos, true
	}
	if len(s.retired) > 0 {
		retiredNames := make([]string, 0, len(s.retired))
		for name := range s.retired {
			retiredNames = append(retiredNames, name)
		}
		slices.Sort(retiredNames)
		for _, name := range retiredNames {
			pf := s.retired[name]
			if e, pos, ok := pf.idx.Lookup(id); ok {
				return pf, e, pos, true
			}
		}
	}
	return nil, pack.IndexEntry{}, -1, false
}

func isFatalRescanError(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errPackStoreClosed)
}

// findVerifiedPack locates id in the store and returns a retained *Packfile
// whose caller must pair it with pf.release().
func (s *Store) findVerifiedPack(ctx context.Context, id object.ID) (*Packfile, pack.IndexEntry, bool, error) {
	var rescanErr error
	for attempt := range 2 {
		s.mu.RLock()
		pf, e, _, ok := s.findObjectLocationLocked(id)
		retained := ok && pf.tryRetain()
		canRescan := s.packDir != "" || s.tree != nil
		s.mu.RUnlock()
		if !ok || !retained {
			if attempt == 0 && canRescan {
				if rErr := s.Rescan(ctx); rErr != nil {
					if isFatalRescanError(rErr) {
						return nil, pack.IndexEntry{}, false, object.AttachSourceErrorID(id, rErr)
					}
					rescanErr = rErr
				}
				continue
			}
			if rescanErr != nil {
				return nil, pack.IndexEntry{}, false, object.AttachSourceErrorID(id, rescanErr)
			}
			return nil, pack.IndexEntry{}, false, nil
		}
		s.wirePackfileBaseReader(pf)
		return pf, e, true, nil
	}
	if rescanErr != nil {
		return nil, pack.IndexEntry{}, false, object.AttachSourceErrorID(id, rescanErr)
	}
	return nil, pack.IndexEntry{}, false, nil
}

// withVerifiedPack locates and retains a packfile for id, executes fn, and
// retries once after Rescan if fn fails with ErrStale or ErrStorageFailure.
func (s *Store) withVerifiedPack(ctx context.Context, id object.ID, notFoundErr error, fn func(*Packfile, pack.IndexEntry) error) error {
	canRescan := s.packDir != "" || s.tree != nil
	var rescanErr error
	for attempt := range 2 {
		pf, e, ok, err := s.findVerifiedPack(ctx, id)
		if err != nil {
			return err
		}
		if !ok {
			if rescanErr != nil {
				return object.AttachSourceErrorID(id, rescanErr)
			}
			return notFoundErr
		}
		opErr := func() error {
			defer pf.release()
			return fn(pf, e)
		}()
		if opErr == nil {
			return nil
		}
		if attempt == 0 && canRescan && (errors.Is(opErr, object.ErrStale) || errors.Is(opErr, object.ErrStorageFailure)) {
			if rErr := s.Rescan(ctx); rErr != nil {
				if isFatalRescanError(rErr) {
					return object.AttachSourceErrorID(id, rErr)
				}
				rescanErr = rErr
			}
			continue
		}
		return opErr
	}
	if rescanErr != nil {
		return object.AttachSourceErrorID(id, rescanErr)
	}
	return notFoundErr
}

// ResolveEntryInPack resolves expectedID at offset in pf after wiring s's
// external base reader.
func (s *Store) ResolveEntryInPack(ctx context.Context, pf *Packfile, expectedID object.ID, offset uint64) (object.Kind, []byte, error) {
	if err := checkContext(ctx); err != nil {
		return object.KindInvalid, nil, object.AttachSourceErrorID(expectedID, err)
	}
	if !pf.tryRetain() {
		return object.KindInvalid, nil, &object.StaleError{ID: expectedID}
	}
	defer pf.release()
	s.wirePackfileBaseReader(pf)
	return pf.IndexedPack().ReadAtOffsetForID(ctx, expectedID, offset)
}

// Has reports whether id is present in any active packfile in s.
func (s *Store) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	if err := s.checkClosed(); err != nil {
		return false, object.AttachSourceErrorID(id, err)
	}
	var found bool
	err := s.withVerifiedPack(ctx, id, nil, func(pf *Packfile, e pack.IndexEntry) error {
		if s.requirePack {
			found = true
			return nil
		}
		if _, _, hErr := pf.IndexedPack().HeaderAtOffsetForID(ctx, id, e.Offset); hErr != nil {
			return hErr
		}
		found = true
		return nil
	})
	return found, err
}

// StoredSize returns the exact byte span (`nextOffset - entryOffset`) of id's
// pack entry in the preferred packfile holding id.
func (s *Store) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return 0, err
	}
	if err := s.checkClosed(); err != nil {
		return 0, object.AttachSourceErrorID(id, err)
	}
	var sz uint64
	err := s.withVerifiedPack(ctx, id, &object.MissingObjectError{ID: id}, func(pf *Packfile, e pack.IndexEntry) error {
		var sErr error
		sz, sErr = pf.StoredSizeAtOffset(ctx, e.Offset, id)
		return sErr
	})
	return sz, err
}

// StoredSizeAtOffset returns the byte span (`nextOffset - offset`) of targetID's
// pack entry at offset in p.
func (p *Packfile) StoredSizeAtOffset(ctx context.Context, offset uint64, targetID object.ID) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, object.AttachSourceErrorID(targetID, err)
	}
	if !p.tryRetain() {
		return 0, &object.StaleError{ID: targetID}
	}
	defer p.release()
	idxPos, entry, ok := p.LookupByOffset(offset)
	if !ok || entry.ID != targetID {
		return 0, &object.MissingObjectError{ID: targetID}
	}
	if uint64(idxPos) >= uint64(len(p.nextOffset)) || offset >= p.nextOffset[idxPos] || p.nextOffset[idxPos] > p.packSize {
		return 0, &object.CorruptError{ID: targetID, Location: p.packPath}
	}
	if _, _, err := p.IndexedPack().HeaderAtOffsetForID(ctx, targetID, offset); err != nil {
		return 0, err
	}
	return p.nextOffset[idxPos] - offset, nil
}

// ReadHeader reads only the resolved [object.Kind] and declared uncompressed
// byte size for id from the preferred active packfile in s.
func (s *Store) ReadHeader(ctx context.Context, id object.ID) (object.Kind, uint64, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return object.KindInvalid, 0, err
	}
	if err := s.checkClosed(); err != nil {
		return object.KindInvalid, 0, object.AttachSourceErrorID(id, err)
	}
	var (
		kind     object.Kind
		declSize uint64
	)
	err := s.withVerifiedPack(ctx, id, &object.MissingObjectError{ID: id}, func(pf *Packfile, e pack.IndexEntry) error {
		var hErr error
		kind, declSize, hErr = pf.IndexedPack().HeaderAtOffsetForID(ctx, id, e.Offset)
		return hErr
	})
	if err != nil {
		return object.KindInvalid, 0, err
	}
	return kind, declSize, nil
}

// Object reads id from the preferred active packfile in s.
func (s *Store) Object(ctx context.Context, id object.ID) (object.Object, error) {
	kind, declSize, err := s.ReadHeader(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(id, kind, &packObjectContent{store: s, id: id, kind: kind, declSize: declSize}, s)
}

// OpenObjectSized opens a pinned payload stream for id from the preferred
// active packfile in s and returns its resolved [object.Kind] and declared byte
// length in a single lookup.
func (s *Store) OpenObjectSized(ctx context.Context, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return object.KindInvalid, 0, nil, err
	}
	if err := s.checkClosed(); err != nil {
		return object.KindInvalid, 0, nil, object.AttachSourceErrorID(id, err)
	}
	return s.openPinnedObjectStream(ctx, id, false, object.KindInvalid, 0, &object.MissingObjectError{ID: id}, false)
}

func (c *packObjectContent) Size(ctx context.Context) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, object.AttachSourceErrorID(c.id, err)
	}
	if err := c.store.checkClosed(); err != nil {
		return 0, &object.StaleError{ID: c.id}
	}
	err := c.store.withVerifiedPack(ctx, c.id, &object.StaleError{ID: c.id}, func(pf *Packfile, e pack.IndexEntry) error {
		kind, sz, hErr := pf.IndexedPack().HeaderAtOffsetForID(ctx, c.id, e.Offset)
		if hErr != nil {
			return hErr
		}
		if kind != c.kind || sz != c.declSize {
			return &object.CorruptError{ID: c.id, Location: pf.name, Detail: "pack entry header disagrees with initial header"}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return c.declSize, nil
}
func (c *packObjectContent) Open(ctx context.Context) (io.ReadCloser, error) {
	_, _, rc, err := c.store.openPinnedObjectStream(ctx, c.id, true, c.kind, c.declSize, &object.StaleError{ID: c.id}, true)
	return rc, err
}

func (c *packObjectContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	rc, err := c.Open(ctx)
	if err != nil {
		return nil, 0, err
	}
	return rc, c.declSize, nil
}

func (s *Store) openPinnedObjectStream(
	ctx context.Context,
	id object.ID,
	checkExpected bool,
	expectedKind object.Kind,
	expectedSize uint64,
	notFoundErr error,
	staleOnClosed bool,
) (object.Kind, uint64, io.ReadCloser, error) {
	if err := checkContext(ctx); err != nil {
		return object.KindInvalid, 0, nil, object.AttachSourceErrorID(id, err)
	}
	if err := s.checkClosed(); err != nil {
		if staleOnClosed {
			return object.KindInvalid, 0, nil, &object.StaleError{ID: id}
		}
		return object.KindInvalid, 0, nil, object.AttachSourceErrorID(id, err)
	}
	canRescan := s.packDir != "" || s.tree != nil
	retriedUnpinned := false
	rescanned := false
	var rescanErr error
	for {
		if err := checkContext(ctx); err != nil {
			return object.KindInvalid, 0, nil, object.AttachSourceErrorID(id, err)
		}
		if err := s.checkClosed(); err != nil {
			if staleOnClosed {
				return object.KindInvalid, 0, nil, &object.StaleError{ID: id}
			}
			return object.KindInvalid, 0, nil, object.AttachSourceErrorID(id, err)
		}
		pf, e, ok, err := s.findVerifiedPack(ctx, id)
		if err != nil {
			if rescanErr != nil && errors.Is(err, object.ErrStale) {
				return object.KindInvalid, 0, nil, object.AttachSourceErrorID(id, rescanErr)
			}
			return object.KindInvalid, 0, nil, err
		}
		if !ok {
			if rescanErr != nil {
				return object.KindInvalid, 0, nil, object.AttachSourceErrorID(id, rescanErr)
			}
			return object.KindInvalid, 0, nil, notFoundErr
		}
		var (
			gotKind object.Kind
			gotSize uint64
		)
		rc, retryUnpinned, retryRescan, oErr := func() (io.ReadCloser, bool, bool, error) {
			var (
				pin       pack.EntryPin
				committed bool
			)
			defer func() {
				if !committed {
					pf.release()
					if pin != nil {
						_ = pin.Release()
					}
				}
			}()
			var pinned bool
			if !retriedUnpinned {
				pin, pinned = s.pins.acquireStorePin(pf.name, id, nil, s, pf, false)
				if !pinned {
					// Pack may have been concurrently deferred or retired while a replacement
					// pack is now active; retry lookup once before pinning a deferred pack.
					return nil, true, false, nil
				}
			} else {
				pin, pinned = s.pins.acquireStorePin(pf.name, id, nil, s, pf, true)
				if !pinned {
					if !rescanned && canRescan {
						return nil, false, true, &object.StaleError{ID: id}
					}
					return nil, false, false, &object.StaleError{ID: id}
				}
			}
			var (
				stream io.ReadCloser
				sErr   error
			)
			if checkExpected {
				gotKind, gotSize = expectedKind, expectedSize
				stream, sErr = pf.IndexedPack().OpenAtOffsetForID(ctx, id, e.Offset, expectedKind, expectedSize)
			} else {
				gotKind, gotSize, stream, sErr = pf.IndexedPack().OpenAnyAtOffsetForID(ctx, id, e.Offset)
			}
			if sErr != nil {
				if !rescanned && canRescan && (errors.Is(sErr, object.ErrStale) || errors.Is(sErr, object.ErrStorageFailure)) {
					return nil, false, true, sErr
				}
				return nil, false, false, sErr
			}
			committed = true
			return &pinnedStreamReader{rc: stream, pf: pf, pin: pin}, false, false, nil
		}()
		if retryUnpinned {
			retriedUnpinned = true
			continue
		}
		if retryRescan {
			rescanned = true
			if rErr := s.Rescan(ctx); rErr != nil {
				if isFatalRescanError(rErr) {
					return object.KindInvalid, 0, nil, object.AttachSourceErrorID(id, rErr)
				}
				rescanErr = rErr
			}
			continue
		}
		return gotKind, gotSize, rc, oErr
	}
}

// ReadStoredEntry opens a raw pack-reusable [pack.StoredEntry] for id from an
// eligible non-deferred packfile in s, satisfying [pack.StoredEntrySource].
func (s *Store) ReadStoredEntry(ctx context.Context, id object.ID) (pack.StoredEntry, bool, error) {
	if err := pack.AdmitStoredEntryLookup(ctx, s.format, id); err != nil {
		return pack.StoredEntry{}, false, err
	}
	if err := s.checkClosed(); err != nil {
		return pack.StoredEntry{}, false, object.AttachSourceErrorID(id, err)
	}
	type cand struct {
		pf *Packfile
		e  pack.IndexEntry
	}
	var rescanErr error
	for attempt := range 2 {
		s.mu.RLock()
		var candidates []cand
		canRescan := s.packDir != "" || s.tree != nil
		for _, pf := range s.packs {
			if e, _, ok := pf.idx.Lookup(id); ok && pf.tryRetain() {
				candidates = append(candidates, cand{pf: pf, e: e})
			}
		}
		s.mu.RUnlock()
		if len(candidates) == 0 {
			if attempt == 0 && canRescan {
				if rErr := s.Rescan(ctx); rErr != nil {
					if isFatalRescanError(rErr) {
						return pack.StoredEntry{}, false, object.AttachSourceErrorID(id, rErr)
					}
					rescanErr = rErr
				}
				continue
			}
			if rescanErr != nil {
				return pack.StoredEntry{}, false, object.AttachSourceErrorID(id, rescanErr)
			}
			return pack.StoredEntry{}, false, &object.MissingObjectError{ID: id}
		}
		releaseAll := func() {
			for i := range candidates {
				candidates[i].pf.release()
			}
		}
		var (
			needRescan    bool
			firstFallback *cand
		)
		for i := range candidates {
			c := candidates[i]
			if s.pins.IsDeferred(c.pf.name) || !c.e.HasCRC32 || c.pf.idx.Version < 2 {
				if firstFallback == nil {
					firstFallback = &candidates[i]
				}
				continue
			}
			se, ok, err := s.buildStoredEntry(ctx, c.pf, c.e)
			if err != nil {
				if attempt == 0 && canRescan && (errors.Is(err, object.ErrStale) || errors.Is(err, object.ErrStorageFailure)) {
					needRescan = true
					break
				}
				releaseAll()
				return pack.StoredEntry{}, false, err
			}
			if ok {
				releaseAll()
				return se, true, nil
			}
			if firstFallback == nil {
				firstFallback = &candidates[i]
			}
		}
		if needRescan {
			releaseAll()
			if rErr := s.Rescan(ctx); rErr != nil {
				if isFatalRescanError(rErr) {
					return pack.StoredEntry{}, false, object.AttachSourceErrorID(id, rErr)
				}
				rescanErr = rErr
			}
			continue
		}
		if firstFallback != nil {
			s.wirePackfileBaseReader(firstFallback.pf)
			if _, _, err := firstFallback.pf.IndexedPack().HeaderAtOffsetForID(ctx, id, firstFallback.e.Offset); err != nil {
				releaseAll()
				if attempt == 0 && canRescan && (errors.Is(err, object.ErrStale) || errors.Is(err, object.ErrStorageFailure)) {
					if rErr := s.Rescan(ctx); rErr != nil {
						if isFatalRescanError(rErr) {
							return pack.StoredEntry{}, false, object.AttachSourceErrorID(id, rErr)
						}
						rescanErr = rErr
					}
					continue
				}
				return pack.StoredEntry{}, false, err
			}
		}
		releaseAll()
		return pack.StoredEntry{}, false, nil
	}
	if rescanErr != nil {
		return pack.StoredEntry{}, false, object.AttachSourceErrorID(id, rescanErr)
	}
	return pack.StoredEntry{}, false, &object.MissingObjectError{ID: id}
}

// ReadStoredEntryFromPack opens a raw pack-reusable [pack.StoredEntry] for index
// entry e directly from pf when eligible for verbatim reuse.
func (s *Store) ReadStoredEntryFromPack(ctx context.Context, pf *Packfile, e pack.IndexEntry) (pack.StoredEntry, bool, error) {
	if err := checkContext(ctx); err != nil {
		return pack.StoredEntry{}, false, object.AttachSourceErrorID(e.ID, err)
	}
	if pf == nil {
		return pack.StoredEntry{}, false, nil
	}
	if !e.HasCRC32 || pf.idx.Version < 2 {
		if !pf.tryRetain() {
			return pack.StoredEntry{}, false, &object.StaleError{ID: e.ID}
		}
		defer pf.release()
		s.wirePackfileBaseReader(pf)
		if _, _, err := pf.IndexedPack().HeaderAtOffsetForID(ctx, e.ID, e.Offset); err != nil {
			return pack.StoredEntry{}, false, err
		}
		return pack.StoredEntry{}, false, nil
	}
	return s.buildStoredEntry(ctx, pf, e)
}
func (s *Store) buildStoredEntry(ctx context.Context, pf *Packfile, e pack.IndexEntry) (pack.StoredEntry, bool, error) {
	if !pf.tryRetain() {
		return pack.StoredEntry{}, false, &object.StaleError{ID: e.ID}
	}
	var (
		pin       pack.EntryPin
		committed bool
	)
	defer func() {
		if !committed {
			pf.release()
			if pin != nil {
				_ = pin.Release()
			}
		}
	}()
	var pinned bool
	pin, pinned = s.pins.AcquirePin(pf.name, e.ID, func() bool { return s.isPackInstanceKept(pf) })
	if !pinned {
		if s.pins.isInvalidatedOrRetiring(pf.name) || !s.isPackInstanceKept(pf) {
			return pack.StoredEntry{}, false, &object.StaleError{ID: e.ID}
		}
		s.wirePackfileBaseReader(pf)
		if _, _, err := pf.IndexedPack().HeaderAtOffsetForID(ctx, e.ID, e.Offset); err != nil {
			return pack.StoredEntry{}, false, err
		}
		return pack.StoredEntry{}, false, nil
	}
	s.wirePackfileBaseReader(pf)
	rawSE, err := pf.IndexedPack().OpenStoredEntryAtOffset(ctx, e.ID, e.Offset)
	if err != nil {
		return pack.StoredEntry{}, false, err
	}
	heldStream := &pinnedStreamReader{rc: rawSE.Stream, pf: pf}
	rawSE.SourcePackID = pf.name
	rawSE.Pin, rawSE.Stream = pin, pack.NewCheckedEntryStream(ctx, e.ID, rawSE.CompressedSize, pin, func() error { return nil }, heldStream)
	committed = true
	return rawSE, true, nil
}

func isBetterChunkPack(cand, best *Packfile) bool {
	if cand.Count() != best.Count() {
		return cand.Count() > best.Count()
	}
	if !cand.CreatedAt().Equal(best.CreatedAt()) {
		return cand.CreatedAt().After(best.CreatedAt())
	}
	return cand.Name() < best.Name()
}

func (s *Store) preferredChunkPack() *Packfile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best *Packfile
	for _, pf := range s.packs {
		if pf == nil || pf.idx == nil || pf.idx.Version < 2 || pf.Cruft() || s.pins.IsDeferred(pf.name) || !pf.tryRetain() {
			continue
		}
		if best == nil {
			best = pf
			continue
		}
		if isBetterChunkPack(pf, best) {
			best.release()
			best = pf
		} else {
			pf.release()
		}
	}
	return best
}

// PlanPackChunks selects the preferred non-cruft version-2-indexed packfile in s
// and plans contiguous verbatim pack chunks for wanted, satisfying [pack.ChunkSource].
func (s *Store) PlanPackChunks(ctx context.Context, wanted []object.ID, opts pack.ChunkOptions) ([]pack.ChunkSpan, []object.ID, error) {
	dedup, _, err := pack.ValidateChunkOptions(ctx, s.format, wanted, opts)
	if err != nil {
		return nil, nil, err
	}
	if err := s.checkClosed(); err != nil {
		return nil, nil, err
	}
	best := s.preferredChunkPack()
	if best == nil {
		return nil, dedup, nil
	}
	defer best.release()
	s.wirePackfileBaseReader(best)
	return best.IndexedPack().PlanPackChunks(ctx, dedup, opts)
}

// OpenPackChunk opens a pinned, CRC-verified raw byte stream for span,
// deferring concurrent pack retirement until the returned [pack.Chunk] is closed.
func (s *Store) OpenPackChunk(ctx context.Context, span pack.ChunkSpan) (pack.Chunk, error) {
	if err := checkContext(ctx); err != nil {
		return pack.Chunk{}, err
	}
	if err := s.checkClosed(); err != nil {
		return pack.Chunk{}, err
	}
	if span.PackID == "" {
		return pack.Chunk{}, &pack.InvalidOptionsError{Field: "ChunkSpan.PackID", Reason: "chunk span must name a packfile"}
	}
	s.mu.RLock()
	var pf *Packfile
	for _, cand := range s.packs {
		if cand != nil && cand.name == span.PackID {
			if cand.tryRetain() {
				pf = cand
			}
			break
		}
	}
	s.mu.RUnlock()
	if pf == nil {
		return pack.Chunk{}, &pack.StalePinError{Reason: "chunk source pack is no longer active"}
	}
	var (
		pin       pack.EntryPin
		committed bool
		pinObjID  object.ID
	)
	if len(span.ObjectIDs) > 0 {
		pinObjID = span.ObjectIDs[0]
	}
	defer func() {
		if !committed {
			pf.release()
			if pin != nil {
				_ = pin.Release()
			}
		}
	}()
	var pinned bool
	pin, pinned = s.pins.AcquirePin(pf.name, pinObjID, func() bool { return s.isPackInstanceKept(pf) })
	if !pinned {
		return pack.Chunk{}, &pack.StalePinError{ID: pinObjID, Reason: "chunk source pack is deferred or retiring"}
	}
	s.wirePackfileBaseReader(pf)
	rawChunk, err := pf.IndexedPack().OpenPackChunk(ctx, span)
	if err != nil {
		return pack.Chunk{}, err
	}
	heldStream := &pinnedStreamReader{rc: rawChunk.Stream, pf: pf}
	rawChunk.Pin = pin
	rawChunk.Stream = pack.NewCheckedEntryStream(ctx, pinObjID, span.ByteLen(), pin, func() error { return nil }, heldStream)
	committed = true
	return rawChunk, nil
}

// ResolvePrefix resolves an unambiguous hexadecimal object ID prefix across
// active packfiles in s.
func (s *Store) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, s.minPrefixHexLen, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	if err := s.checkClosed(); err != nil {
		return object.ID{}, err
	}
	if err := s.Rescan(ctx); err != nil {
		return object.ID{}, err
	}
	seen, matches := make(map[object.ID]struct{}), []object.ID(nil)
	for _, pf := range s.Packfiles() {
		for _, id := range pf.idx.MatchPrefix(norm) {
			if _, ok := seen[id]; !ok {
				seen[id], matches = struct{}{}, append(matches, id)
			}
		}
	}
	object.SortIDs(matches)
	switch len(matches) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		return matches[0], nil
	default:
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
}

// Each rescans s and invokes fn for every distinct object ID across active
// packfiles in sorted order.
func (s *Store) Each(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("objpack: nil Each callback is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.checkClosed(); err != nil {
		return err
	}
	rescanErr := s.Rescan(ctx)
	if rescanErr != nil && (errors.Is(rescanErr, context.Canceled) || errors.Is(rescanErr, context.DeadlineExceeded)) {
		return rescanErr
	}
	seen, ids := make(map[object.ID]struct{}), []object.ID(nil)
	for _, pf := range s.Packfiles() {
		n := pf.idx.Count()
		for i := range n {
			id := pf.idx.Entry(i).ID
			if _, ok := seen[id]; !ok {
				seen[id], ids = struct{}{}, append(ids, id)
			}
		}
	}
	object.SortIDs(ids)
	for _, id := range ids {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return rescanErr
}

// EachInPackOrder invokes fn for each unique object ID across the store's active
// packfiles, visiting packfiles in store order and entries within each packfile
// in ascending pack byte-offset order.
func (s *Store) EachInPackOrder(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("objpack: nil EachInPackOrder callback is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.checkClosed(); err != nil {
		return err
	}
	seen := make(map[object.ID]struct{})
	for _, pf := range s.Packfiles() {
		if pf == nil || pf.IndexedPack() == nil || !pf.tryRetain() {
			continue
		}
		if err := checkContext(ctx); err != nil {
			pf.release()
			return err
		}
		err := pf.IndexedPack().EachInPackOrder(ctx, func(id object.ID) error {
			if _, dup := seen[id]; dup {
				return nil
			}
			seen[id] = struct{}{}
			return fn(id)
		})
		pf.release()
		if err != nil {
			return err
		}
	}
	return nil
}

// Age returns the latest modification time (from per-entry .mtimes or the .pack
// file mtime) across active packfiles containing id, or [*object.MissingObjectError]
// when no active packfile holds id.
func (s *Store) Age(ctx context.Context, id object.ID) (time.Time, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return time.Time{}, err
	}
	if err := s.checkClosed(); err != nil {
		return time.Time{}, object.AttachSourceErrorID(id, err)
	}
	canRescan := s.packDir != "" || s.tree != nil
	for attempt := range 2 {
		if err := s.Rescan(ctx); err != nil {
			return time.Time{}, object.AttachSourceErrorID(id, err)
		}
		var (
			latest      time.Time
			found       bool
			packMissing bool
		)
		for _, pf := range s.Packfiles() {
			idxPos, _, ok := pf.Lookup(id)
			if !ok {
				continue
			}
			var entryAge time.Time
			if uint64(idxPos) < uint64(len(pf.mtimes)) {
				entryAge = pf.EntryAge(int(idxPos))
			} else if pf.PackPath() != "" {
				mt, statErr := pf.statPack(ctx)
				if statErr == nil {
					entryAge = mt
				} else if errors.Is(statErr, os.ErrNotExist) && attempt == 0 && canRescan {
					packMissing = true
					break
				} else {
					entryAge = pf.CreatedAt()
				}
			} else {
				entryAge = pf.CreatedAt()
			}
			if !found || entryAge.After(latest) {
				latest, found = entryAge, true
			}
		}
		if packMissing {
			continue
		}
		if !found {
			return time.Time{}, &object.MissingObjectError{ID: id}
		}
		return latest, nil
	}
	return time.Time{}, &object.MissingObjectError{ID: id}
}
