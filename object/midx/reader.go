package midx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

var (
	_ object.Formatter       = (*MultiPackReader)(nil)
	_ object.Checker         = (*MultiPackReader)(nil)
	_ object.Reader          = (*MultiPackReader)(nil)
	_ object.PrefixResolver  = (*MultiPackReader)(nil)
	_ object.Scanner         = (*MultiPackReader)(nil)
	_ pack.StoredEntrySource = (*MultiPackReader)(nil)
)

// PackHandle exposes the single-pack index lookup and offset-based object reading
// capabilities required by a [MultiPackReader].
type PackHandle interface {
	Name() string
	LookupByOffset(offset uint64) (uint32, pack.IndexEntry, bool)
	HeaderAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, error)
	OpenAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, io.ReadCloser, error)
}

// StoredEntryPackHandle is an optional extension of [PackHandle] implemented by
// pack handles that support direct raw pack-entry reuse at a verified offset.
type StoredEntryPackHandle interface {
	ReadStoredEntryAtOffset(ctx context.Context, offset uint64, id object.ID) (pack.StoredEntry, bool, error)
}

// StoredSizePackHandle is an optional extension of [PackHandle] implemented by
// pack handles that report the stored on-disk byte span of a pack entry at a
// verified offset.
type StoredSizePackHandle interface {
	StoredSizeAtOffset(ctx context.Context, offset uint64, id object.ID) (uint64, error)
}

// PackSource supplies active pack handles and rescan coordination to a
// multi-pack-index store or reader without coupling to a concrete pack brick.
type PackSource interface {
	Rescan(ctx context.Context) error
	MIDXPacks() []PackHandle
}

// CandidatePackSource is an optional extension of [PackSource] implemented by
// pack sources that expose indexed pack candidates for MIDX construction.
type CandidatePackSource interface {
	MIDXPackCandidates() []PackCandidate
}

// ReaderSource supplies active MIDX layers and pack handles to a dynamic [MultiPackReader].
type ReaderSource interface {
	// ActiveMIDXLayers returns the active MIDX layers in oldest-to-newest order
	// (a single non-incremental MIDX is a 1-element slice; nil/empty means no usable MIDX).
	ActiveMIDXLayers(ctx context.Context) ([]*Decoded, error)
	// MIDXPacks returns the currently available pack handles.
	MIDXPacks(ctx context.Context) ([]PackHandle, error)
	// VerifyPackHandle optionally verifies that pf is still backed by readable storage
	// (e.g., stat + rescan on filesystem stores), returning (usable, err).
	// Returning (false, nil) causes lookup to rescan/retry once or treat the MIDX entry as stale.
	VerifyPackHandle(ctx context.Context, id object.ID, pf PackHandle, attempt int) (bool, error)
}

// DynamicCacheRefresher is an optional extension of [ReaderSource] implemented
// by dynamic multi-pack stores that can invalidate cached MIDX snapshots and
// rescan underlying pack handles when pack membership changes or a read against
// a previously verified handle fails with [object.ErrStale] or
// [object.ErrStorageFailure].
type DynamicCacheRefresher interface {
	InvalidateMIDXCache()
	RefreshIfMIDXChanged(ctx context.Context) (bool, error)
	RefreshAfterReadFailure(ctx context.Context) error
}

// PackEpochSource is an optional extension of [PackSource] and [ReaderSource]
// implemented by pack inventories that maintain a monotonically advancing
// non-zero generation counter across pack additions, rescans, and retirements.
// Returning 0 disables epoch short-circuiting so [MultiPackReader] falls back to
// comparing [ReaderSource.MIDXPacks] slices per lookup.
type PackEpochSource interface {
	MIDXPackEpoch() uint64
}

type verifiedLayersSnapshot struct {
	rawLayers   []*Decoded
	rawPacks    []PackHandle
	packEpoch   uint64
	verified    []*Decoded
	activePacks map[string]PackHandle
}

// MultiPackReader is an OS-free multi-pack object reader backed by one or more
// decoded MIDX layers and abstract [PackHandle] providers.
type MultiPackReader struct {
	format          object.Format
	src             ReaderSource
	minPrefixHexLen int
	cacheMu         sync.Mutex
	invalidationGen atomic.Uint64
	cache           atomic.Pointer[verifiedLayersSnapshot]
}

type staticReaderSource struct {
	layers []*Decoded
	packs  []PackHandle
}

func (s *staticReaderSource) ActiveMIDXLayers(context.Context) ([]*Decoded, error) {
	return s.layers, nil
}

func (s *staticReaderSource) MIDXPacks(context.Context) ([]PackHandle, error) {
	return s.packs, nil
}

func (s *staticReaderSource) VerifyPackHandle(context.Context, object.ID, PackHandle, int) (bool, error) {
	return true, nil
}

func validateReaderConfig(format object.Format, minPrefixHexLen int) error {
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if minPrefixHexLen < 0 || minPrefixHexLen > format.HexSize() {
		return &object.InvalidPrefixError{
			Format: format,
			Prefix: fmt.Sprintf("min=%d", minPrefixHexLen),
		}
	}
	return nil
}

// NewMultiPackReader constructs a [MultiPackReader] backed by a dynamic [ReaderSource].
func NewMultiPackReader(format object.Format, src ReaderSource, minPrefixHexLen int) (*MultiPackReader, error) {
	if src == nil {
		panic("midx: nil ReaderSource in NewMultiPackReader is misuse")
	}
	if err := validateReaderConfig(format, minPrefixHexLen); err != nil {
		return nil, err
	}
	return &MultiPackReader{
		format:          format,
		src:             src,
		minPrefixHexLen: minPrefixHexLen,
	}, nil
}

// NewStaticMultiPackReader constructs a [MultiPackReader] over fixed MIDX layers
// (ordered oldest-to-newest) and pack handles without OS filesystem dependencies.
func NewStaticMultiPackReader(format object.Format, layers []*Decoded, packs []PackHandle, minPrefixHexLen int) (*MultiPackReader, error) {
	if err := validateReaderConfig(format, minPrefixHexLen); err != nil {
		return nil, err
	}
	clonedLayers := slices.Clone(layers)
	clonedPacks := slices.Clone(packs)
	r := &MultiPackReader{
		format: format,
		src: &staticReaderSource{
			layers: clonedLayers,
			packs:  clonedPacks,
		},
		minPrefixHexLen: minPrefixHexLen,
	}
	r.cache.Store(buildVerifiedLayersSnapshot(format, clonedLayers, clonedPacks))
	return r, nil
}

func isNilPackHandle[H PackHandle](pf H) bool {
	return any(pf) == nil
}

// BuildPackHandleMap indexes each non-nil pack handle in packs under <stem>,
// <stem>.idx, and <stem>.pack after stripping any directory prefix and .idx or
// .pack suffix from pf.Name().
func BuildPackHandleMap[H PackHandle](packs []H) map[string]H {
	activePacks := make(map[string]H, len(packs)*3)
	for _, pf := range packs {
		if isNilPackHandle(pf) {
			continue
		}
		stem := pack.TrimStem(pf.Name())
		if stem == "" {
			continue
		}
		activePacks[stem] = pf
		activePacks[stem+".idx"] = pf
		activePacks[stem+".pack"] = pf
	}
	return activePacks
}

// VerifiedLayers returns the longest contiguous oldest-first prefix of layers
// in which every non-nil layer has all of its PackNames present in activePacks.
func VerifiedLayers[H PackHandle](layers []*Decoded, activePacks map[string]H) []*Decoded {
	if len(layers) == 0 {
		return nil
	}
	allPresent := func(dec *Decoded) bool {
		if dec == nil {
			return false
		}
		return !slices.ContainsFunc(dec.PackNames, func(pn string) bool {
			pf, ok := activePacks[pn]
			return !ok || isNilPackHandle(pf)
		})
	}
	for i, dec := range layers {
		if !allPresent(dec) {
			if i == 0 {
				return nil
			}
			return layers[:i:i]
		}
	}
	return layers[:len(layers):len(layers)]
}

func lookupInVerifiedLayers[H PackHandle](id object.ID, verified []*Decoded, activePacks map[string]H) (H, uint32, pack.IndexEntry, bool) {
	var zero H
	if !id.IsSet() || id.IsNull() || len(verified) == 0 || len(activePacks) == 0 {
		return zero, 0, pack.IndexEntry{}, false
	}
	for i := len(verified) - 1; i >= 0; i-- {
		dec := verified[i]
		e, _, found := dec.Find(id)
		if !found || int(e.PackIndex) >= len(dec.PackNames) {
			continue
		}
		pf, ok := activePacks[dec.PackNames[e.PackIndex]]
		if !ok || isNilPackHandle(pf) {
			return zero, 0, pack.IndexEntry{}, false
		}
		idxPos, entry, ok := pf.LookupByOffset(e.Offset)
		if !ok || entry.ID != id {
			return zero, 0, pack.IndexEntry{}, false
		}
		return pf, idxPos, entry, true
	}
	return zero, 0, pack.IndexEntry{}, false
}

// LookupInLayers searches VerifiedLayers(layers, activePacks) newest-first for id,
// resolves the selected pack handle in activePacks, and verifies that LookupByOffset
// agrees with id.
func LookupInLayers[H PackHandle](id object.ID, layers []*Decoded, activePacks map[string]H) (H, uint32, pack.IndexEntry, bool) {
	var zero H
	if !id.IsSet() || id.IsNull() || len(layers) == 0 || len(activePacks) == 0 {
		return zero, 0, pack.IndexEntry{}, false
	}
	return lookupInVerifiedLayers(id, VerifiedLayers(layers, activePacks), activePacks)
}

func samePackHandle(a, b PackHandle) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Kind() == reflect.Pointer {
		return a == b
	}
	return va.Comparable() && vb.Comparable() && a == b
}

func packHandlesEqual(a, b []PackHandle) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !samePackHandle(a[i], b[i]) {
			return false
		}
	}
	return true
}

func buildVerifiedLayersSnapshot(format object.Format, layers []*Decoded, packs []PackHandle) *verifiedLayersSnapshot {
	snap := &verifiedLayersSnapshot{
		rawLayers: slices.Clone(layers),
		rawPacks:  slices.Clone(packs),
	}
	if len(layers) == 0 || len(packs) == 0 {
		return snap
	}
	validPrefix := len(layers)
	for i, dec := range layers {
		if dec == nil || dec.Format != format {
			validPrefix = i
			break
		}
	}
	if validPrefix == 0 {
		return snap
	}
	activePacks := BuildPackHandleMap(packs)
	verified := VerifiedLayers(snap.rawLayers[:validPrefix:validPrefix], activePacks)
	snap.activePacks = activePacks
	if len(verified) > 0 {
		snap.verified = verified
	}
	return snap
}

// Format returns the hash format served by r.
func (r *MultiPackReader) Format() object.Format {
	if r == nil {
		return object.FormatUnset
	}
	return r.format
}

// InvalidateCache clears the cached verified-layer and pack-handle snapshot on r
// so the next lookup rebuilds it from r's [ReaderSource] (no-op on nil or static readers).
func (r *MultiPackReader) InvalidateCache() {
	if r == nil {
		return
	}
	if _, ok := r.src.(*staticReaderSource); ok {
		return
	}
	r.cacheMu.Lock()
	r.invalidationGen.Add(1)
	r.cache.Store(nil)
	r.cacheMu.Unlock()
}

func (r *MultiPackReader) storeSnapshotIfCurrent(genBefore uint64, snap *verifiedLayersSnapshot) {
	r.cacheMu.Lock()
	if r.invalidationGen.Load() == genBefore {
		r.cache.Store(snap)
	}
	r.cacheMu.Unlock()
}

func (r *MultiPackReader) activeVerifiedLayers(ctx context.Context) ([]*Decoded, map[string]PackHandle, error) {
	if r == nil || r.src == nil {
		return nil, nil, nil
	}
	if _, ok := r.src.(*staticReaderSource); ok {
		if snap := r.cache.Load(); snap != nil {
			return snap.verified, snap.activePacks, nil
		}
	}
	genBefore := r.invalidationGen.Load()
	prevSnap := r.cache.Load()
	layers, err := r.src.ActiveMIDXLayers(ctx)
	if err != nil {
		return nil, nil, err
	}
	var packEpoch uint64
	if ep, ok := r.src.(PackEpochSource); ok {
		packEpoch = ep.MIDXPackEpoch()
	}
	if prevSnap != nil && packEpoch != 0 && prevSnap.packEpoch == packEpoch && r.invalidationGen.Load() == genBefore && slices.Equal(prevSnap.rawLayers, layers) {
		if err := checkContext(ctx); err != nil {
			return nil, nil, err
		}
		if len(layers) == 0 || layers[0] == nil || layers[0].Format != r.format || len(prevSnap.rawPacks) == 0 {
			return nil, nil, nil
		}
		return prevSnap.verified, prevSnap.activePacks, nil
	}
	packs, err := r.src.MIDXPacks(ctx)
	if err != nil {
		return nil, nil, err
	}
	packsChanged := prevSnap == nil || !packHandlesEqual(prevSnap.rawPacks, packs)
	if len(layers) == 0 || layers[0] == nil || layers[0].Format != r.format {
		if refresher, ok := r.src.(DynamicCacheRefresher); ok && len(packs) > 0 && prevSnap != nil && packsChanged {
			refresher.InvalidateMIDXCache()
			layers, err = r.src.ActiveMIDXLayers(ctx)
			if err != nil {
				return nil, nil, err
			}
		}
		if len(layers) == 0 || layers[0] == nil || layers[0].Format != r.format {
			if prevSnap != nil && len(prevSnap.rawLayers) == 0 && !packsChanged && r.invalidationGen.Load() == genBefore {
				if prevSnap.packEpoch != packEpoch {
					updated := *prevSnap
					updated.packEpoch = packEpoch
					r.storeSnapshotIfCurrent(genBefore, &updated)
				}
				return nil, nil, nil
			}
			empty := &verifiedLayersSnapshot{rawPacks: slices.Clone(packs), packEpoch: packEpoch}
			r.storeSnapshotIfCurrent(genBefore, empty)
			return nil, nil, nil
		}
	}
	if len(packs) == 0 {
		r.storeSnapshotIfCurrent(genBefore, nil)
		return nil, nil, nil
	}
	if prevSnap != nil && r.invalidationGen.Load() == genBefore && slices.Equal(prevSnap.rawLayers, layers) && !packsChanged {
		if prevSnap.packEpoch != packEpoch {
			updated := *prevSnap
			updated.packEpoch = packEpoch
			r.storeSnapshotIfCurrent(genBefore, &updated)
		}
		return prevSnap.verified, prevSnap.activePacks, nil
	}
	snap := buildVerifiedLayersSnapshot(r.format, layers, packs)
	snap.packEpoch = packEpoch
	if refresher, ok := r.src.(DynamicCacheRefresher); ok && packsChanged {
		needReload := false
		if len(snap.verified) < len(layers) {
			refresher.InvalidateMIDXCache()
			needReload = true
		} else if prevSnap != nil {
			changed, rErr := refresher.RefreshIfMIDXChanged(ctx)
			if rErr != nil {
				return nil, nil, rErr
			}
			needReload = changed
		}
		if needReload {
			layers, err = r.src.ActiveMIDXLayers(ctx)
			if err != nil {
				return nil, nil, err
			}
			if len(layers) == 0 || layers[0] == nil || layers[0].Format != r.format {
				empty := &verifiedLayersSnapshot{rawPacks: slices.Clone(packs), packEpoch: packEpoch}
				r.storeSnapshotIfCurrent(genBefore, empty)
				return nil, nil, nil
			}
			snap = buildVerifiedLayersSnapshot(r.format, layers, packs)
			snap.packEpoch = packEpoch
		}
	}
	r.storeSnapshotIfCurrent(genBefore, snap)
	return snap.verified, snap.activePacks, nil
}

func (r *MultiPackReader) findVerifiedPack(ctx context.Context, id object.ID) (PackHandle, pack.IndexEntry, bool, error) {
	for attempt := range 2 {
		layers, activePacks, err := r.activeVerifiedLayers(ctx)
		if err != nil {
			return nil, pack.IndexEntry{}, false, object.AttachSourceErrorID(id, err)
		}
		pf, _, entry, ok := lookupInVerifiedLayers(id, layers, activePacks)
		if !ok {
			return nil, pack.IndexEntry{}, false, nil
		}
		usable, err := r.src.VerifyPackHandle(ctx, id, pf, attempt)
		if err != nil {
			return nil, pack.IndexEntry{}, false, object.AttachSourceErrorID(id, err)
		}
		if !usable {
			if attempt == 0 {
				continue
			}
			return nil, pack.IndexEntry{}, false, nil
		}
		return pf, entry, true, nil
	}
	return nil, pack.IndexEntry{}, false, nil
}

func (r *MultiPackReader) withVerifiedPack(ctx context.Context, id object.ID, notFoundErr error, fn func(PackHandle, pack.IndexEntry) error) error {
	_, isStatic := r.src.(*staticReaderSource)
	for attempt := range 2 {
		pf, e, ok, err := r.findVerifiedPack(ctx, id)
		if err != nil {
			return err
		}
		if !ok {
			return notFoundErr
		}
		opErr := fn(pf, e)
		if opErr == nil {
			return nil
		}
		if attempt == 0 && !isStatic && (errors.Is(opErr, object.ErrStale) || errors.Is(opErr, object.ErrStorageFailure)) {
			r.InvalidateCache()
			if refresher, ok := r.src.(DynamicCacheRefresher); ok {
				if rErr := refresher.RefreshAfterReadFailure(ctx); rErr != nil && (errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded)) {
					return object.AttachSourceErrorID(id, rErr)
				}
			}
			continue
		}
		return object.AttachSourceErrorID(id, opErr)
	}
	return notFoundErr
}

// Has reports whether id is indexed by an active verified MIDX layer and matches
// its backing pack handle's index entry at the recorded offset.
func (r *MultiPackReader) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, r.Format(), id); err != nil {
		return false, err
	}
	_, _, ok, err := r.findVerifiedPack(ctx, id)
	return ok, err
}

// StoredSize returns the stored on-disk byte span of id's pack entry in r when
// the backing [PackHandle] implements [StoredSizePackHandle].
func (r *MultiPackReader) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	if err := object.AdmitLookup(ctx, r.Format(), id); err != nil {
		return 0, err
	}
	var sz uint64
	err := r.withVerifiedPack(ctx, id, &object.MissingObjectError{ID: id}, func(pf PackHandle, e pack.IndexEntry) error {
		sph, ok := pf.(StoredSizePackHandle)
		if !ok {
			return &object.CapabilityUnavailableError{
				Capability: "midx.StoredSizePackHandle",
				Subject:    "midx.MultiPackReader.StoredSize",
			}
		}
		var sErr error
		sz, sErr = sph.StoredSizeAtOffset(ctx, e.Offset, id)
		return sErr
	})
	return sz, err
}

// ReadHeader reads only the resolved [object.Kind] and declared uncompressed
// byte size for id at its verified MIDX location.
func (r *MultiPackReader) ReadHeader(ctx context.Context, id object.ID) (object.Kind, uint64, error) {
	if err := object.AdmitLookup(ctx, r.Format(), id); err != nil {
		return object.KindInvalid, 0, err
	}
	var (
		kind     object.Kind
		declSize uint64
	)
	if err := r.withVerifiedPack(ctx, id, &object.MissingObjectError{ID: id}, func(pf PackHandle, e pack.IndexEntry) error {
		var hErr error
		kind, declSize, hErr = pf.HeaderAtOffsetForID(ctx, e.Offset, id)
		return hErr
	}); err != nil {
		return object.KindInvalid, 0, err
	}
	return kind, declSize, nil
}

// OpenObjectSized opens id's payload stream and returns its resolved
// [object.Kind] and declared uncompressed byte size in a single verified MIDX
// lookup.
func (r *MultiPackReader) OpenObjectSized(ctx context.Context, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	if err := object.AdmitLookup(ctx, r.Format(), id); err != nil {
		return object.KindInvalid, 0, nil, err
	}
	var (
		kind   object.Kind
		sz     uint64
		opened io.ReadCloser
	)
	if err := r.withVerifiedPack(ctx, id, &object.MissingObjectError{ID: id}, func(pf PackHandle, e pack.IndexEntry) error {
		var oErr error
		kind, sz, opened, oErr = pf.OpenAtOffsetForID(ctx, e.Offset, id)
		return oErr
	}); err != nil {
		return object.KindInvalid, 0, nil, err
	}
	return kind, sz, opened, nil
}

// Object opens a lazy [object.Object] backed by r at id's verified MIDX location.
func (r *MultiPackReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	kind, declSize, err := r.ReadHeader(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(id, kind, &midxObjectContent{
		reader:   r,
		id:       id,
		kind:     kind,
		declSize: declSize,
	}, r)
}

type midxObjectContent struct {
	reader   *MultiPackReader
	id       object.ID
	kind     object.Kind
	declSize uint64
}

func (c *midxObjectContent) Size(ctx context.Context) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, object.AttachSourceErrorID(c.id, err)
	}
	if err := c.reader.withVerifiedPack(ctx, c.id, &object.StaleError{ID: c.id}, func(pf PackHandle, e pack.IndexEntry) error {
		kind, sz, err := pf.HeaderAtOffsetForID(ctx, e.Offset, c.id)
		if err != nil {
			return err
		}
		if kind != c.kind || sz != c.declSize {
			return &object.CorruptError{
				ID:       c.id,
				Location: pf.Name(),
				Detail:   "pack entry header disagrees with initial header",
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return c.declSize, nil
}

func (c *midxObjectContent) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := checkContext(ctx); err != nil {
		return nil, object.AttachSourceErrorID(c.id, err)
	}
	var opened io.ReadCloser
	if err := c.reader.withVerifiedPack(ctx, c.id, &object.StaleError{ID: c.id}, func(pf PackHandle, e pack.IndexEntry) error {
		kind, sz, rc, err := pf.OpenAtOffsetForID(ctx, e.Offset, c.id)
		if err != nil {
			return err
		}
		if kind != c.kind || sz != c.declSize {
			if rc != nil {
				_ = rc.Close()
			}
			return &object.CorruptError{
				ID:       c.id,
				Location: pf.Name(),
				Detail:   "reopened pack entry header disagrees with initial header",
			}
		}
		opened = rc
		return nil
	}); err != nil {
		return nil, err
	}
	return opened, nil
}

func (c *midxObjectContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	rc, err := c.Open(ctx)
	if err != nil {
		return nil, 0, err
	}
	return rc, c.declSize, nil
}

// ResolvePrefix resolves an unambiguous hexadecimal object-ID prefix across r's
// verified MIDX layers.
func (r *MultiPackReader) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	var minLen int
	if r != nil {
		minLen = r.minPrefixHexLen
	}
	norm, err := object.AdmitResolvePrefix(ctx, r.Format(), minLen, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	layers, activePacks, err := r.activeVerifiedLayers(ctx)
	if err != nil {
		return object.ID{}, err
	}
	seen, matches := make(map[object.ID]struct{}), []object.ID(nil)
	for i := len(layers) - 1; i >= 0; i-- {
		if err := checkContext(ctx); err != nil {
			return object.ID{}, err
		}
		dec := layers[i]
		for _, id := range dec.MatchPrefix(norm) {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			if e, _, ok := dec.Find(id); ok && int(e.PackIndex) < len(dec.PackNames) {
				if pf, ok := activePacks[dec.PackNames[e.PackIndex]]; ok && !isNilPackHandle(pf) {
					if _, idxEntry, found := pf.LookupByOffset(e.Offset); found && idxEntry.ID == id {
						matches = append(matches, id)
					}
				}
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

// Each invokes fn for each unique verified object ID across r's active MIDX
// layers in canonical sorted order.
func (r *MultiPackReader) Each(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("midx: nil Each callback is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if !r.Format().Valid() {
		return &object.InvalidIDError{Format: r.Format()}
	}
	layers, activePacks, err := r.activeVerifiedLayers(ctx)
	if err != nil {
		return err
	}
	seen, ids := make(map[object.ID]struct{}), []object.ID(nil)
	for i := len(layers) - 1; i >= 0; i-- {
		if err := checkContext(ctx); err != nil {
			return err
		}
		dec := layers[i]
		for j := range dec.Count() {
			e := dec.Entry(j)
			if _, ok := seen[e.ID]; ok {
				continue
			}
			seen[e.ID] = struct{}{}
			if int(e.PackIndex) < len(dec.PackNames) {
				if pf, ok := activePacks[dec.PackNames[e.PackIndex]]; ok && !isNilPackHandle(pf) {
					if _, idxEntry, found := pf.LookupByOffset(e.Offset); found && idxEntry.ID == e.ID {
						ids = append(ids, e.ID)
					}
				}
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
	return nil
}

// ReadStoredEntry implements [pack.StoredEntrySource] by locating id in r's
// verified MIDX layers and delegating raw compressed entry reuse to [StoredEntryPackHandle]
// when supported by the selected pack handle.
func (r *MultiPackReader) ReadStoredEntry(ctx context.Context, id object.ID) (pack.StoredEntry, bool, error) {
	if err := pack.AdmitStoredEntryLookup(ctx, r.Format(), id); err != nil {
		return pack.StoredEntry{}, false, err
	}
	var (
		outEntry  pack.StoredEntry
		available bool
	)
	err := r.withVerifiedPack(ctx, id, &object.MissingObjectError{ID: id}, func(pf PackHandle, e pack.IndexEntry) error {
		if seph, ok := pf.(StoredEntryPackHandle); ok {
			var rErr error
			outEntry, available, rErr = seph.ReadStoredEntryAtOffset(ctx, e.Offset, id)
			return rErr
		}
		if _, _, hErr := pf.HeaderAtOffsetForID(ctx, e.Offset, id); hErr != nil {
			return hErr
		}
		outEntry, available = pack.StoredEntry{}, false
		return nil
	})
	if err != nil {
		return pack.StoredEntry{}, false, err
	}
	return outEntry, available, nil
}
