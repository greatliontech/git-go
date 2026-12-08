package pack

import (
	"bytes"
	"cmp"
	"container/list"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
)

const (
	defaultReadChunkBytes  = 256 * 1024
	headerInspectPeekBytes = 64

	// DefaultDeltaBaseCacheBytes is the default 16 MiB byte budget for
	// [IndexedPack] LRU delta-base caching in [DefaultIndexedPackOptions].
	DefaultDeltaBaseCacheBytes int64 = 16 << 20
)

// ReaderAtContext is implemented by random-access readers that accept a caller
// context per range read (such as network or cloud object-storage handles).
type ReaderAtContext interface {
	ReadAtContext(ctx context.Context, p []byte, off int64) (n int, err error)
}

func readAtContext(ctx context.Context, r io.ReaderAt, p []byte, off int64) (int, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	if rc, ok := r.(ReaderAtContext); ok {
		return rc.ReadAtContext(ctx, p, off)
	}
	return r.ReadAt(p, off)
}

// IndexedPackOptions configures random-access reading, resource bounds, and
// delta-base caching on an [IndexedPack] opened by [OpenIndexedPack].
//
// Zero-value resource limits (WholeObjectLimit, DeltaChainDepthLimit,
// DeltaResultLimit) leave those limits unbounded, non-positive ReadChunkBytes
// defaults to 256 KiB, and non-positive DeltaBaseCacheBytes leaves delta-base
// caching disabled. Use [DefaultIndexedPackOptions] for standard defaults.
type IndexedPackOptions struct {
	ExternalBaseReader   object.Reader
	Closer               io.Closer
	PackName             string
	WholeObjectLimit     uint64
	DeltaChainDepthLimit int
	DeltaResultLimit     uint64
	ReadChunkBytes       int
	DeltaBaseCacheBytes  int64
}

// DefaultIndexedPackOptions returns [IndexedPackOptions] with a 500-link delta
// chain depth limit, a 256 KiB coalesced read chunk size, and a 16 MiB LRU
// delta-base cache.
func DefaultIndexedPackOptions() IndexedPackOptions {
	return IndexedPackOptions{
		DeltaChainDepthLimit: 500,
		ReadChunkBytes:       defaultReadChunkBytes,
		DeltaBaseCacheBytes:  DefaultDeltaBaseCacheBytes,
	}
}

type indexedPackConfig struct {
	externalBase                       object.Reader
	closer                             io.Closer
	packName                           string
	wholeObjectLimit, deltaResultLimit uint64
	deltaDepthLimit, readChunkBytes    int
	deltaBaseCacheBytes                int64
}

type deltaBaseCacheEntry struct {
	offset     uint64
	kind       object.Kind
	data       []byte
	chainDepth int
}

type deltaBaseCache struct {
	mu        sync.Mutex
	maxBytes  int64
	usedBytes int64
	lru       list.List
	byOffset  map[uint64]*list.Element
}

func newDeltaBaseCache(maxBytes int64) *deltaBaseCache {
	return &deltaBaseCache{
		maxBytes: maxBytes,
		byOffset: make(map[uint64]*list.Element),
	}
}

func (c *deltaBaseCache) get(offset uint64) (deltaBaseCacheEntry, bool) {
	if c == nil {
		return deltaBaseCacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.byOffset[offset]
	if !ok {
		return deltaBaseCacheEntry{}, false
	}
	c.lru.MoveToFront(elem)
	return elem.Value.(deltaBaseCacheEntry), true
}

func (c *deltaBaseCache) put(offset uint64, kind object.Kind, data []byte, chainDepth int) {
	if c == nil {
		return
	}
	entryBytes := int64(len(data))
	if entryBytes > c.maxBytes {
		return
	}
	cloned := slices.Clone(data)
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.byOffset[offset]; ok {
		old := elem.Value.(deltaBaseCacheEntry)
		c.usedBytes -= int64(len(old.data))
		c.lru.Remove(elem)
		delete(c.byOffset, offset)
	}
	for c.usedBytes+entryBytes > c.maxBytes && c.lru.Len() > 0 {
		back := c.lru.Back()
		evicted := back.Value.(deltaBaseCacheEntry)
		c.usedBytes -= int64(len(evicted.data))
		c.lru.Remove(back)
		delete(c.byOffset, evicted.offset)
	}
	entry := deltaBaseCacheEntry{
		offset:     offset,
		kind:       kind,
		data:       cloned,
		chainDepth: chainDepth,
	}
	c.byOffset[offset] = c.lru.PushFront(entry)
	c.usedBytes += entryBytes
}

type headerCacheEntry struct {
	kind       object.Kind
	size       uint64
	chainDepth int
}

const maxHeaderCacheEntries = 65536

var offsetByteReaderPool = sync.Pool{
	New: func() any {
		return &offsetByteReader{}
	},
}

func releaseOffsetByteReader(br *offsetByteReader) {
	if br == nil {
		return
	}
	*br = offsetByteReader{}
	offsetByteReaderPool.Put(br)
}

// IndexedPack provides random-access object lookup, prefix resolution,
// iteration, and raw stored-entry reuse over a packfile and its [Index].
type IndexedPack struct {
	r         io.ReaderAt
	packSize  int64
	idx       *Index
	cfg       indexedPackConfig
	baseCache *deltaBaseCache
	hdrMu     sync.RWMutex
	hdrCache  map[uint64]headerCacheEntry
	baseMu    sync.RWMutex
	closed    atomic.Bool
}

func (p *IndexedPack) getCachedHeader(offset uint64) (headerCacheEntry, bool) {
	p.hdrMu.RLock()
	ent, ok := p.hdrCache[offset]
	p.hdrMu.RUnlock()
	return ent, ok
}

func (p *IndexedPack) putCachedHeader(offset uint64, ent headerCacheEntry) {
	p.hdrMu.Lock()
	if p.hdrCache == nil {
		capHint := min(max(p.idx.Count(), 16), maxHeaderCacheEntries)
		p.hdrCache = make(map[uint64]headerCacheEntry, capHint)
	} else if len(p.hdrCache) >= maxHeaderCacheEntries {
		clear(p.hdrCache)
	}
	p.hdrCache[offset] = ent
	p.hdrMu.Unlock()
}

func (p *IndexedPack) readChunkBytes() uint64 {
	if p.cfg.readChunkBytes <= 0 {
		return defaultReadChunkBytes
	}
	return uint64(p.cfg.readChunkBytes)
}

// OpenIndexedPack opens a random-access [IndexedPack] over r of byte length
// packSize paired with idx and configured with opts.
func OpenIndexedPack(r io.ReaderAt, packSize int64, idx *Index, opts IndexedPackOptions) (*IndexedPack, error) {
	if r == nil {
		panic("pack: nil io.ReaderAt in OpenIndexedPack is misuse")
	}
	if idx == nil {
		panic("pack: nil Index in OpenIndexedPack is misuse")
	}
	if !idx.Format.Valid() {
		return nil, &object.InvalidIDError{Format: idx.Format}
	}
	chunkBytes := opts.ReadChunkBytes
	if chunkBytes <= 0 {
		chunkBytes = defaultReadChunkBytes
	}
	cacheBytes := max(int64(0), opts.DeltaBaseCacheBytes)
	cfg := indexedPackConfig{
		externalBase:        opts.ExternalBaseReader,
		closer:              opts.Closer,
		packName:            opts.PackName,
		wholeObjectLimit:    opts.WholeObjectLimit,
		deltaDepthLimit:     max(0, opts.DeltaChainDepthLimit),
		deltaResultLimit:    opts.DeltaResultLimit,
		readChunkBytes:      chunkBytes,
		deltaBaseCacheBytes: cacheBytes,
	}
	minSize := int64(HeaderSize + idx.Format.RawSize())
	if packSize < minSize {
		return nil, &InvalidError{Reason: fmt.Sprintf("pack size %d shorter than header and trailer (%d)", packSize, minSize)}
	}
	var hdr [HeaderSize]byte
	for got := 0; got < HeaderSize; {
		n, err := readAtContext(context.Background(), r, hdr[got:], int64(got))
		if n < 0 || n > HeaderSize-got {
			return nil, &object.StorageFailureError{Cause: &object.InvalidContentReadError{Count: n, BufferSize: HeaderSize - got}}
		}
		if isContextErr(err) {
			return nil, err
		}
		got += n
		if got == HeaderSize {
			break
		}
		if err != nil {
			return nil, &InvalidError{Offset: uint64(got), Reason: fmt.Sprintf("read pack header: %v", err)}
		}
		if n == 0 {
			return nil, &InvalidError{Offset: uint64(got), Reason: "read pack header: unexpected EOF"}
		}
	}
	if _, _, err := DecodeHeader(hdr[:]); err != nil {
		return nil, err
	}
	var baseCache *deltaBaseCache
	if cfg.deltaBaseCacheBytes > 0 {
		baseCache = newDeltaBaseCache(cfg.deltaBaseCacheBytes)
	}
	return &IndexedPack{r: r, packSize: packSize, idx: idx, cfg: cfg, baseCache: baseCache}, nil
}

// SetExternalBaseReader sets or replaces the reader used to resolve external ref-delta bases.
func (p *IndexedPack) SetExternalBaseReader(base object.Reader) {
	p.baseMu.Lock()
	p.cfg.externalBase = base
	p.baseMu.Unlock()
}

func (p *IndexedPack) externalBaseReader() object.Reader {
	p.baseMu.RLock()
	defer p.baseMu.RUnlock()
	return p.cfg.externalBase
}

// Index returns the pack [Index] associated with p.
func (p *IndexedPack) Index() *Index { return p.idx }

// Format returns the hash format of p.
func (p *IndexedPack) Format() object.Format { return p.idx.Format }

// Close marks p closed and closes any underlying closer configured in [IndexedPackOptions].
func (p *IndexedPack) Close() error {
	if !p.closed.CompareAndSwap(false, true) || p.cfg.closer == nil {
		return nil
	}
	return p.cfg.closer.Close()
}

func (p *IndexedPack) checkOpen(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if p.closed.Load() {
		return &object.StaleError{Detail: "indexed pack is closed"}
	}
	return nil
}

// Has reports whether id is listed in p's index while p remains open.
func (p *IndexedPack) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := cmp.Or(object.AdmitLookup(ctx, p.idx.Format, id), p.checkOpen(ctx)); err != nil {
		return false, err
	}
	_, _, ok := p.idx.Lookup(id)
	return ok, nil
}

func (p *IndexedPack) attachErrorID(id object.ID, err error) error {
	if err == nil {
		return nil
	}
	var sizeErr *object.SizeOutOfRangeError
	if isContextErr(err) || errors.As(err, &sizeErr) {
		return object.AttachSourceErrorID(id, err)
	}
	var corrErr *object.CorruptError
	if errors.As(err, &corrErr) {
		cp := *corrErr
		cp.ID, cp.Location = cmp.Or(cp.ID, id), cmp.Or(cp.Location, p.cfg.packName)
		return &cp
	}
	var pInv *InvalidError
	var dInv *delta.InvalidError
	var limErr *LimitExceededError
	if errors.As(err, &pInv) || errors.As(err, &dInv) || errors.As(err, &limErr) {
		return &object.CorruptError{ID: id, Location: p.cfg.packName, Detail: err.Error()}
	}
	return object.AttachSourceErrorID(id, err)
}

type deltaDepthCtxKey struct{}

// WithDeltaDepth returns a derived context carrying the current delta-chain recursion depth.
func WithDeltaDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, deltaDepthCtxKey{}, depth)
}

// DeltaDepthFromContext returns the positive delta-chain recursion depth stored in ctx, or 0.
func DeltaDepthFromContext(ctx context.Context) int {
	if d, ok := ctx.Value(deltaDepthCtxKey{}).(int); ok && d > 0 {
		return d
	}
	return 0
}

// HeaderAtOffset resolves the object kind and uncompressed payload size of the entry at packOffset.
func (p *IndexedPack) HeaderAtOffset(ctx context.Context, packOffset uint64) (object.Kind, uint64, error) {
	if err := p.checkOpen(ctx); err != nil {
		return object.KindInvalid, 0, err
	}
	return p.inspectHeaderAtOffset(ctx, packOffset, DeltaDepthFromContext(ctx), nil)
}

// HeaderAtOffsetForID resolves the object kind and uncompressed size at packOffset, attributing errors to id.
func (p *IndexedPack) HeaderAtOffsetForID(ctx context.Context, id object.ID, packOffset uint64) (object.Kind, uint64, error) {
	kind, sz, err := p.HeaderAtOffset(ctx, packOffset)
	return kind, sz, p.attachErrorID(id, err)
}

// Object resolves id in p and returns a lazy [object.Object] bound to p.
func (p *IndexedPack) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, p.idx.Format, id); err != nil {
		return nil, err
	}
	if err := p.checkOpen(ctx); err != nil {
		return nil, p.attachErrorID(id, err)
	}
	ie, _, ok := p.idx.Lookup(id)
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return p.ObjectAtOffset(ctx, id, ie.Offset)
}

// ResolvePrefix resolves a unique hexadecimal prefix against p's index.
func (p *IndexedPack) ResolvePrefix(ctx context.Context, prefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, p.idx.Format, 0, prefix)
	if err := cmp.Or(err, p.checkOpen(ctx)); err != nil {
		return object.ID{}, err
	}
	matches := p.idx.MatchPrefix(norm)
	switch len(matches) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		return matches[0], nil
	default:
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: prefix, Candidates: matches}
	}
}

// Each invokes fn for each unique object ID in p's index in ascending hash order.
func (p *IndexedPack) Each(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("pack: nil callback in IndexedPack.Each is misuse")
	}
	if err := p.checkOpen(ctx); err != nil {
		return err
	}
	n := p.idx.Count()
	var prevID object.ID
	for i := range n {
		id := p.idx.entryID(i)
		if i > 0 && id == prevID {
			continue
		}
		prevID = id
		if err := cmp.Or(p.checkOpen(ctx), fn(id)); err != nil {
			return err
		}
	}
	return nil
}

// EachInPackOrder invokes fn for each unique object ID in ascending pack byte-offset order.
func (p *IndexedPack) EachInPackOrder(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("pack: nil callback in IndexedPack.EachInPackOrder is misuse")
	}
	if err := p.checkOpen(ctx); err != nil {
		return err
	}
	n := p.idx.OffsetRankCount()
	var seen map[object.ID]struct{}
	for rank := range n {
		if err := p.checkOpen(ctx); err != nil {
			return err
		}
		eIdx := int(p.idx.EntryIndexAtOffsetRank(rank))
		id := p.idx.entryID(eIdx)
		if (eIdx > 0 && p.idx.entryID(eIdx-1) == id) || (eIdx+1 < n && p.idx.entryID(eIdx+1) == id) {
			if seen == nil {
				seen = make(map[object.ID]struct{})
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

// ReadStoredEntry opens a reusable raw [StoredEntry] for id when p's index
// provides CRC32 verification metadata.
func (p *IndexedPack) ReadStoredEntry(ctx context.Context, id object.ID) (StoredEntry, bool, error) {
	if err := AdmitStoredEntryLookup(ctx, p.idx.Format, id); err != nil {
		return StoredEntry{}, false, err
	}
	if err := p.checkOpen(ctx); err != nil {
		return StoredEntry{}, false, p.attachErrorID(id, err)
	}
	ie, _, ok := p.idx.Lookup(id)
	if !ok {
		return StoredEntry{}, false, &object.MissingObjectError{ID: id}
	}
	if p.idx.Version == 1 || !ie.HasCRC32 {
		_, _, err := p.inspectHeaderAtOffset(ctx, ie.Offset, DeltaDepthFromContext(ctx), nil)
		return StoredEntry{}, false, p.attachErrorID(id, err)
	}
	entry, err := p.OpenStoredEntryAtOffset(ctx, id, ie.Offset)
	return entry, err == nil, p.attachErrorID(id, err)
}

func (p *IndexedPack) beginEntryRead(ctx context.Context, packOffset uint64, depth int, visited []uint64, maxFill uint64) (*offsetByteReader, WireEntryType, uint64, uint64, error) {
	if err := checkContext(ctx); err != nil {
		return nil, 0, 0, 0, err
	}
	if slices.Contains(visited, packOffset) {
		return nil, 0, 0, 0, &InvalidError{Offset: packOffset, Reason: "cyclic delta chain"}
	}
	if p.cfg.deltaDepthLimit > 0 && depth > p.cfg.deltaDepthLimit {
		return nil, 0, 0, 0, &LimitExceededError{Kind: LimitDeltaChainDepth, Limit: uint64(p.cfg.deltaDepthLimit), Observed: uint64(depth)}
	}
	br, ok := p.newOffsetByteReader(ctx, packOffset, maxFill)
	if !ok {
		return nil, 0, 0, 0, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("invalid pack offset %d", packOffset)}
	}
	wType, uncompSize, _, hdrLen, err := decodeEntryHeaderInto(br, packOffset)
	if err != nil {
		releaseOffsetByteReader(br)
		return nil, 0, 0, 0, err
	}
	if wType.IsDelta() && p.cfg.deltaDepthLimit > 0 && depth+1 > p.cfg.deltaDepthLimit {
		releaseOffsetByteReader(br)
		return nil, 0, 0, 0, &LimitExceededError{Kind: LimitDeltaChainDepth, Limit: uint64(p.cfg.deltaDepthLimit), Observed: uint64(depth + 1)}
	}
	return br, wType, uncompSize, uint64(hdrLen), nil
}

func (p *IndexedPack) decodeDeltaBaseRef(br *offsetByteReader, wType WireEntryType, packOffset, hdrLen uint64, wantRaw bool) (baseOff uint64, hasBaseOff bool, baseID object.ID, rawRef []byte, err error) {
	switch wType {
	case EntryOFSDelta:
		if wantRaw {
			baseOff, _, rawRef, err = DecodeOFSDeltaOffset(br, packOffset, hdrLen)
			return baseOff, err == nil, object.ID{}, rawRef, err
		}
		var rawBuf [16]byte
		baseOff, _, _, err = decodeOFSDeltaOffsetInto(rawBuf[:0], br, packOffset, hdrLen)
		return baseOff, err == nil, object.ID{}, nil, err
	case EntryRefDelta:
		if wantRaw {
			baseID, rawRef, err = DecodeRefDeltaBase(br, p.idx.Format, packOffset+hdrLen)
		} else {
			var rawBuf [object.SHA256RawSize]byte
			rawLen := p.idx.Format.RawSize()
			for i := range rawLen {
				b, rErr := readWireByte(br, packOffset+hdrLen+uint64(i), "truncated ref-delta base digest")
				if rErr != nil {
					return 0, false, object.ID{}, nil, rErr
				}
				rawBuf[i] = b
			}
			baseID, err = object.IDFromRawBytes(p.idx.Format, rawBuf[:rawLen])
			if err != nil {
				err = &InvalidError{Offset: packOffset + hdrLen, Reason: err.Error()}
			}
		}
		if err != nil {
			return 0, false, object.ID{}, nil, err
		}
		if baseID.IsNull() {
			return 0, false, object.ID{}, nil, &InvalidError{Offset: packOffset, Reason: "invalid REF_DELTA base ID"}
		}
		if baseIE, _, ok := p.idx.Lookup(baseID); ok {
			return baseIE.Offset, true, baseID, rawRef, nil
		}
		return 0, false, baseID, rawRef, nil
	default:
		return 0, false, object.ID{}, nil, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("unsupported pack entry type %d", wType)}
	}
}

func (p *IndexedPack) inflateEntry(br *offsetByteReader, packOffset, uncompSize uint64, recordComp bool) ([]byte, []byte, error) {
	br.maxFill = p.readChunkBytes()
	payload, compBytes, err := InflateZlibEntry(br, br.offset, uncompSize, p.cfg.wholeObjectLimit, LimitWholeObjectBytes, recordComp)
	if err != nil {
		return nil, nil, err
	}
	if br.hasExactEnd && br.offset != br.limit {
		return nil, nil, &InvalidError{Offset: packOffset, Reason: "trailing bytes after pack entry"}
	}
	return payload, compBytes, nil
}

func (p *IndexedPack) readExternalBase(ctx context.Context, nextDepth int, sourceID, baseID object.ID, wantData bool) (object.Kind, uint64, []byte, error) {
	extBase := p.externalBaseReader()
	if extBase == nil {
		return object.KindInvalid, 0, nil, &object.CorruptError{ID: sourceID, BaseID: baseID, Location: p.cfg.packName, Detail: fmt.Sprintf("missing REF_DELTA base %s", baseID)}
	}
	extCtx := WithDeltaDepth(ctx, nextDepth)
	baseObj, err := extBase.Object(extCtx, baseID)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return object.KindInvalid, 0, nil, &object.CorruptError{ID: sourceID, BaseID: baseID, Location: p.cfg.packName, Detail: fmt.Sprintf("missing REF_DELTA base %s", baseID)}
		}
		return object.KindInvalid, 0, nil, object.AttachBaseErrorID(sourceID, baseID, err)
	}
	if wantData {
		data, rErr := object.ReadAll(extCtx, baseObj)
		return baseObj.Kind(), uint64(len(data)), data, object.AttachBaseErrorID(sourceID, baseID, rErr)
	}
	sz, sErr := baseObj.Size(extCtx)
	return baseObj.Kind(), sz, nil, object.AttachBaseErrorID(sourceID, baseID, sErr)
}

func (p *IndexedPack) inspectDeltaEntrySizes(br *offsetByteReader, packOffset, uncompSize uint64) (uint64, uint64, error) {
	limit := uint64(math.MaxInt)
	if p.cfg.wholeObjectLimit > 0 && p.cfg.wholeObjectLimit < limit {
		limit = p.cfg.wholeObjectLimit
	}
	if uncompSize > limit {
		return 0, 0, &LimitExceededError{Kind: LimitWholeObjectBytes, Limit: limit, Observed: uncompSize}
	}
	if uncompSize <= 64 {
		deltaProg, _, zErr := p.inflateEntry(br, packOffset, uncompSize, false)
		if zErr != nil {
			return 0, 0, zErr
		}
		srcSize, resultSize, _, sErr := delta.InspectSizes(deltaProg, packOffset)
		return srcSize, resultSize, translateDeltaError(sErr)
	}
	streamOffset := br.offset
	zs, err := zlibstream.OpenByteReader(br, false)
	if err != nil {
		return 0, 0, translatePackZlibError(streamOffset, uncompSize, err)
	}
	defer func() { _ = zs.Close() }()
	var prefix [64]byte
	if n, rErr := io.ReadFull(zs, prefix[:]); rErr != nil {
		if zs.SourceErr() != nil {
			return 0, 0, translatePackZlibError(streamOffset, uncompSize, zs.SourceErr())
		}
		if (errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF)) && !errors.Is(rErr, zlibstream.ErrCorruptStream) {
			return 0, 0, &InvalidError{Offset: streamOffset, Reason: fmt.Sprintf("zlib payload ended after %d of %d declared bytes", n, uncompSize)}
		}
		return 0, 0, translatePackZlibError(streamOffset, uncompSize, rErr)
	}
	srcSize, resultSize, _, sErr := delta.InspectSizes(prefix[:], packOffset)
	return srcSize, resultSize, translateDeltaError(sErr)
}

func (p *IndexedPack) inspectHeaderAtOffset(ctx context.Context, packOffset uint64, depth int, visited []uint64) (object.Kind, uint64, error) {
	kind, size, _, _, err := p.inspectHeaderAtOffsetTracked(ctx, packOffset, depth, visited)
	return kind, size, err
}

func (p *IndexedPack) inspectHeaderAtOffsetTracked(ctx context.Context, packOffset uint64, depth int, visited []uint64) (object.Kind, uint64, int, bool, error) {
	if err := checkContext(ctx); err != nil {
		return object.KindInvalid, 0, 0, false, err
	}
	if slices.Contains(visited, packOffset) {
		return object.KindInvalid, 0, 0, false, &InvalidError{Offset: packOffset, Reason: "cyclic delta chain"}
	}
	if p.cfg.deltaDepthLimit > 0 && depth > p.cfg.deltaDepthLimit {
		return object.KindInvalid, 0, 0, false, &LimitExceededError{Kind: LimitDeltaChainDepth, Limit: uint64(p.cfg.deltaDepthLimit), Observed: uint64(depth)}
	}
	isBase := len(visited) > 0
	if isBase {
		if cached, ok := p.getCachedHeader(packOffset); ok {
			if p.cfg.deltaDepthLimit > 0 && depth+cached.chainDepth > p.cfg.deltaDepthLimit {
				return object.KindInvalid, 0, 0, false, &LimitExceededError{
					Kind:     LimitDeltaChainDepth,
					Limit:    uint64(p.cfg.deltaDepthLimit),
					Observed: uint64(depth + cached.chainDepth),
				}
			}
			return cached.kind, cached.size, cached.chainDepth, true, nil
		}
	}
	if cached, ok := p.baseCache.get(packOffset); ok {
		if p.cfg.deltaDepthLimit > 0 && depth+cached.chainDepth > p.cfg.deltaDepthLimit {
			return object.KindInvalid, 0, 0, false, &LimitExceededError{
				Kind:     LimitDeltaChainDepth,
				Limit:    uint64(p.cfg.deltaDepthLimit),
				Observed: uint64(depth + cached.chainDepth),
			}
		}
		return cached.kind, uint64(len(cached.data)), cached.chainDepth, false, nil
	}
	peekBytes := min(uint64(headerInspectPeekBytes), p.readChunkBytes())
	br, wType, uncompSize, hdrLen, err := p.beginEntryRead(ctx, packOffset, depth, visited, peekBytes)
	if err != nil {
		return object.KindInvalid, 0, 0, false, err
	}
	defer releaseOffsetByteReader(br)
	visited = append(visited, packOffset)
	if !wType.IsDelta() {
		if kind, ok := wType.ObjectKind(); ok {
			if isBase {
				p.putCachedHeader(packOffset, headerCacheEntry{kind: kind, size: uncompSize, chainDepth: 0})
			}
			return kind, uncompSize, 0, true, nil
		}
		return object.KindInvalid, 0, 0, false, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("invalid pack entry type %d", wType)}
	}
	baseOff, hasBaseOff, baseID, _, err := p.decodeDeltaBaseRef(br, wType, packOffset, hdrLen, false)
	if err != nil {
		return object.KindInvalid, 0, 0, false, err
	}
	var (
		baseKind       object.Kind
		baseSize       uint64
		baseChainDepth int
		localOnly      bool
	)
	if hasBaseOff {
		baseKind, baseSize, baseChainDepth, localOnly, err = p.inspectHeaderAtOffsetTracked(ctx, baseOff, depth+1, visited)
		if err != nil && baseID.IsSet() {
			err = object.AttachBaseErrorID(object.ID{}, baseID, err)
		}
	} else {
		baseKind, baseSize, _, err = p.readExternalBase(ctx, depth+1, object.ID{}, baseID, false)
	}
	if err != nil {
		return object.KindInvalid, 0, 0, false, err
	}
	srcSize, resultSize, sErr := p.inspectDeltaEntrySizes(br, packOffset, uncompSize)
	if sErr != nil {
		return object.KindInvalid, 0, 0, false, sErr
	}
	if srcSize != baseSize {
		return object.KindInvalid, 0, 0, false, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("delta source size %d does not match base size %d", srcSize, baseSize)}
	}
	if p.cfg.deltaResultLimit > 0 && resultSize > p.cfg.deltaResultLimit {
		return object.KindInvalid, 0, 0, false, &LimitExceededError{Kind: LimitDeltaResultBytes, Limit: p.cfg.deltaResultLimit, Observed: resultSize}
	}
	chainDepth := baseChainDepth + 1
	if isBase && localOnly {
		p.putCachedHeader(packOffset, headerCacheEntry{kind: baseKind, size: resultSize, chainDepth: chainDepth})
	}
	return baseKind, resultSize, chainDepth, localOnly, nil
}

// ObjectAtOffset constructs a lazy [object.Object] for id backed by the pack entry at packOffset.
func (p *IndexedPack) ObjectAtOffset(ctx context.Context, id object.ID, packOffset uint64) (object.Object, error) {
	kind, declSize, err := p.HeaderAtOffsetForID(ctx, id, packOffset)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(id, kind, &indexedPackContent{
		pack:       p,
		id:         id,
		packOffset: packOffset,
		kind:       kind,
		declSize:   declSize,
	}, p)
}

type indexedPackContent struct {
	pack       *IndexedPack
	id         object.ID
	packOffset uint64
	kind       object.Kind
	declSize   uint64
}

func (c *indexedPackContent) Size(ctx context.Context) (uint64, error) {
	if err := c.pack.checkOpen(ctx); err != nil {
		return 0, c.pack.attachErrorID(c.id, err)
	}
	return c.declSize, nil
}

func (c *indexedPackContent) Open(ctx context.Context) (io.ReadCloser, error) {
	return c.pack.OpenAtOffsetForID(ctx, c.id, c.packOffset, c.kind, c.declSize)
}

func (c *indexedPackContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	rc, err := c.pack.OpenAtOffsetForID(ctx, c.id, c.packOffset, c.kind, c.declSize)
	if err != nil {
		return nil, 0, err
	}
	return rc, c.declSize, nil
}

// OpenAtOffsetForID opens a payload stream for the entry at packOffset, verifying
// that its decoded header matches expectedKind and expectedSize. Non-delta entries
// stream directly from RFC 1950 zlib decompression without full-payload heap buffering.
func (p *IndexedPack) OpenAtOffsetForID(ctx context.Context, id object.ID, packOffset uint64, expectedKind object.Kind, expectedSize uint64) (io.ReadCloser, error) {
	_, _, rc, err := p.openAtOffsetForID(ctx, id, packOffset, true, expectedKind, expectedSize)
	return rc, err
}

// OpenAnyAtOffsetForID opens a payload stream for the entry at packOffset and
// returns its resolved [object.Kind] and declared uncompressed byte length in a
// single pass. Non-delta entries stream directly from RFC 1950 zlib
// decompression without full-payload heap buffering.
func (p *IndexedPack) OpenAnyAtOffsetForID(ctx context.Context, id object.ID, packOffset uint64) (object.Kind, uint64, io.ReadCloser, error) {
	return p.openAtOffsetForID(ctx, id, packOffset, false, object.KindInvalid, 0)
}

func (p *IndexedPack) openAtOffsetForID(
	ctx context.Context,
	id object.ID,
	packOffset uint64,
	checkExpected bool,
	expectedKind object.Kind,
	expectedSize uint64,
) (object.Kind, uint64, io.ReadCloser, error) {
	if err := p.checkOpen(ctx); err != nil {
		return object.KindInvalid, 0, nil, p.attachErrorID(id, err)
	}
	br, wType, uncompSize, _, err := p.beginEntryRead(ctx, packOffset, DeltaDepthFromContext(ctx), nil, p.readChunkBytes())
	if err != nil {
		return object.KindInvalid, 0, nil, p.attachErrorID(id, err)
	}
	if !wType.IsDelta() {
		kind, ok := wType.ObjectKind()
		if !ok {
			releaseOffsetByteReader(br)
			return object.KindInvalid, 0, nil, p.attachErrorID(id, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("invalid pack entry type %d", wType)})
		}
		if checkExpected && (kind != expectedKind || uncompSize != expectedSize) {
			releaseOffsetByteReader(br)
			return object.KindInvalid, 0, nil, &object.CorruptError{ID: id, Location: p.cfg.packName, Detail: "reopened pack entry header disagrees with initial header"}
		}
		limit := uint64(math.MaxInt)
		if p.cfg.wholeObjectLimit > 0 && p.cfg.wholeObjectLimit < limit {
			limit = p.cfg.wholeObjectLimit
		}
		if uncompSize > limit {
			releaseOffsetByteReader(br)
			return object.KindInvalid, 0, nil, p.attachErrorID(id, &LimitExceededError{Kind: LimitWholeObjectBytes, Limit: limit, Observed: uncompSize})
		}
		streamOffset := br.offset
		br.maxFill = p.readChunkBytes()
		zs, zErr := zlibstream.OpenByteReader(br, false)
		if zErr != nil {
			releaseOffsetByteReader(br)
			return object.KindInvalid, 0, nil, p.attachErrorID(id, translatePackZlibError(streamOffset, uncompSize, zErr))
		}
		return kind, uncompSize, &zlibEntryStream{
			ctx:          ctx,
			pack:         p,
			id:           id,
			packOffset:   packOffset,
			streamOffset: streamOffset,
			expectedSize: uncompSize,
			br:           br,
			zs:           zs,
		}, nil
	}
	releaseOffsetByteReader(br)
	kind, payload, _, _, rErr := p.readAtOffsetDepth(ctx, packOffset, DeltaDepthFromContext(ctx), nil, false)
	if rErr != nil {
		return object.KindInvalid, 0, nil, p.attachErrorID(id, rErr)
	}
	if checkExpected && (kind != expectedKind || uint64(len(payload)) != expectedSize) {
		return object.KindInvalid, 0, nil, &object.CorruptError{ID: id, Location: p.cfg.packName, Detail: "reopened pack entry header disagrees with initial header"}
	}
	return kind, uint64(len(payload)), &checkedPayloadStream{
		ctx:  ctx,
		pack: p,
		id:   id,
		data: payload,
	}, nil
}

type zlibEntryStream struct {
	ctx          context.Context
	pack         *IndexedPack
	id           object.ID
	packOffset   uint64
	streamOffset uint64
	expectedSize uint64
	readBytes    uint64
	br           *offsetByteReader
	zs           *zlibstream.Stream
	done         bool
	closed       bool
}

func (s *zlibEntryStream) finish() error {
	if s.done {
		return nil
	}
	s.done = true
	var extra [1]byte
	if extraN, extraErr := s.zs.Read(extra[:]); extraN > 0 || extraErr == nil {
		_ = s.zs.Close()
		return s.pack.attachErrorID(s.id, &InvalidError{Offset: s.streamOffset, Reason: fmt.Sprintf("zlib payload exceeded declared uncompressed size %d", s.expectedSize)})
	} else if extraErr != io.EOF {
		_ = s.zs.Close()
		return s.pack.attachErrorID(s.id, translatePackZlibError(s.streamOffset, s.expectedSize, extraErr))
	}
	if cErr := s.zs.Close(); cErr != nil {
		return s.pack.attachErrorID(s.id, translatePackZlibError(s.streamOffset, s.expectedSize, cErr))
	}
	if s.br.hasExactEnd && s.br.offset != s.br.limit {
		return s.pack.attachErrorID(s.id, &InvalidError{Offset: s.packOffset, Reason: "trailing bytes after pack entry"})
	}
	return nil
}

func (s *zlibEntryStream) Read(p []byte) (int, error) {
	if s.closed {
		return 0, fs.ErrClosed
	}
	if err := s.pack.checkOpen(s.ctx); err != nil {
		return 0, s.pack.attachErrorID(s.id, err)
	}
	if s.done {
		return 0, io.EOF
	}
	if s.expectedSize == 0 {
		if err := s.finish(); err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	rem := s.expectedSize - s.readBytes
	if uint64(len(p)) > rem {
		p = p[:rem]
	}
	n, rErr := s.zs.Read(p)
	s.readBytes += uint64(n)
	if rErr != nil && rErr != io.EOF {
		return n, s.pack.attachErrorID(s.id, translatePackZlibError(s.streamOffset, s.expectedSize, rErr))
	}
	if rErr == io.EOF && s.readBytes < s.expectedSize {
		return n, s.pack.attachErrorID(s.id, &InvalidError{Offset: s.streamOffset, Reason: fmt.Sprintf("zlib payload ended after %d of %d declared bytes", s.readBytes, s.expectedSize)})
	}
	if s.readBytes < s.expectedSize {
		return n, nil
	}
	if err := s.finish(); err != nil {
		return n, err
	}
	return n, io.EOF
}

func (s *zlibEntryStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	_ = s.zs.Close()
	return nil
}

type checkedPayloadStream struct {
	ctx    context.Context
	pack   *IndexedPack
	id     object.ID
	data   []byte
	closed bool
}

func (s *checkedPayloadStream) Read(p []byte) (int, error) {
	if s.closed {
		return 0, fs.ErrClosed
	}
	if err := s.pack.checkOpen(s.ctx); err != nil {
		return 0, s.pack.attachErrorID(s.id, err)
	}
	if len(s.data) == 0 {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := copy(p, s.data)
	s.data = s.data[n:]
	if len(s.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}

func (s *checkedPayloadStream) Close() error {
	s.closed = true
	s.data = nil
	return nil
}

// ReadAtOffset decodes and reconstructs the full object kind and payload bytes at packOffset.
func (p *IndexedPack) ReadAtOffset(ctx context.Context, packOffset uint64) (object.Kind, []byte, error) {
	if err := p.checkOpen(ctx); err != nil {
		return object.KindInvalid, nil, err
	}
	kind, data, _, _, err := p.readAtOffsetDepth(ctx, packOffset, DeltaDepthFromContext(ctx), nil, true)
	return kind, data, err
}

// ReadAtOffsetForID decodes and reconstructs the object at packOffset, attributing errors to id.
func (p *IndexedPack) ReadAtOffsetForID(ctx context.Context, id object.ID, packOffset uint64) (object.Kind, []byte, error) {
	kind, data, err := p.ReadAtOffset(ctx, packOffset)
	return kind, data, p.attachErrorID(id, err)
}

func (p *IndexedPack) readAtOffsetDepth(ctx context.Context, packOffset uint64, depth int, visited []uint64, cloneResult bool) (object.Kind, []byte, int, bool, error) {
	if err := checkContext(ctx); err != nil {
		return object.KindInvalid, nil, 0, false, err
	}
	if slices.Contains(visited, packOffset) {
		return object.KindInvalid, nil, 0, false, &InvalidError{Offset: packOffset, Reason: "cyclic delta chain"}
	}
	if p.cfg.deltaDepthLimit > 0 && depth > p.cfg.deltaDepthLimit {
		return object.KindInvalid, nil, 0, false, &LimitExceededError{Kind: LimitDeltaChainDepth, Limit: uint64(p.cfg.deltaDepthLimit), Observed: uint64(depth)}
	}
	if cached, ok := p.baseCache.get(packOffset); ok {
		if p.cfg.deltaDepthLimit > 0 && depth+cached.chainDepth > p.cfg.deltaDepthLimit {
			return object.KindInvalid, nil, 0, false, &LimitExceededError{
				Kind:     LimitDeltaChainDepth,
				Limit:    uint64(p.cfg.deltaDepthLimit),
				Observed: uint64(depth + cached.chainDepth),
			}
		}
		out := cached.data
		if cloneResult {
			out = slices.Clone(out)
		}
		return cached.kind, out, cached.chainDepth, true, nil
	}
	br, wType, uncompSize, hdrLen, err := p.beginEntryRead(ctx, packOffset, depth, visited, p.readChunkBytes())
	if err != nil {
		return object.KindInvalid, nil, 0, false, err
	}
	visited = append(visited, packOffset)
	if !wType.IsDelta() {
		kind, ok := wType.ObjectKind()
		if !ok {
			return object.KindInvalid, nil, 0, false, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("invalid pack entry type %d", wType)}
		}
		payload, _, zErr := p.inflateEntry(br, packOffset, uncompSize, false)
		if zErr == nil {
			p.baseCache.put(packOffset, kind, payload, 0)
		}
		return kind, payload, 0, true, zErr
	}
	baseOff, hasBaseOff, baseID, _, err := p.decodeDeltaBaseRef(br, wType, packOffset, hdrLen, false)
	if err != nil {
		return object.KindInvalid, nil, 0, false, err
	}
	deltaProg, _, err := p.inflateEntry(br, packOffset, uncompSize, false)
	if err != nil {
		return object.KindInvalid, nil, 0, false, err
	}
	var baseKind object.Kind
	var baseData []byte
	var baseChainDepth int
	var inPackOnly bool
	if hasBaseOff {
		baseKind, baseData, baseChainDepth, inPackOnly, err = p.readAtOffsetDepth(ctx, baseOff, depth+1, visited, false)
		if err != nil && baseID.IsSet() {
			err = object.AttachBaseErrorID(object.ID{}, baseID, err)
		}
	} else {
		baseKind, _, baseData, err = p.readExternalBase(ctx, depth+1, object.ID{}, baseID, true)
	}
	if err != nil {
		return object.KindInvalid, nil, 0, false, err
	}
	reconstructed, aErr := delta.Apply(baseData, deltaProg, packOffset, p.cfg.deltaResultLimit)
	if aErr != nil {
		return object.KindInvalid, nil, 0, false, translateDeltaError(aErr)
	}
	chainDepth := baseChainDepth + 1
	if inPackOnly {
		p.baseCache.put(packOffset, baseKind, reconstructed, chainDepth)
	}
	return baseKind, reconstructed, chainDepth, inPackOnly, nil
}

type rawRangeEntryStream struct {
	ctx         context.Context
	pack        *IndexedPack
	id          object.ID
	packOffset  uint64
	br          *offsetByteReader
	remaining   uint64
	crc         uint32
	expectedCRC uint32
	failedErr   error
	done        bool
	closed      bool
}

func (s *rawRangeEntryStream) Read(p []byte) (int, error) {
	if s.closed {
		return 0, fs.ErrClosed
	}
	if err := s.pack.checkOpen(s.ctx); err != nil {
		return 0, s.pack.attachErrorID(s.id, err)
	}
	if s.failedErr != nil {
		return 0, s.failedErr
	}
	if s.done {
		return 0, io.EOF
	}
	if s.remaining == 0 {
		if s.crc != s.expectedCRC {
			s.failedErr = &object.CorruptError{ID: s.id, Location: s.pack.cfg.packName, Detail: fmt.Sprintf("pack entry CRC32 mismatch at offset %d", s.packOffset)}
			return 0, s.failedErr
		}
		s.done = true
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if uint64(len(p)) > s.remaining {
		p = p[:s.remaining]
	}
	n, err := s.br.Read(p)
	if n > 0 {
		s.crc = crc32.Update(s.crc, crc32.IEEETable, p[:n])
		s.remaining -= uint64(n)
	}
	if err != nil && err != io.EOF {
		return n, s.pack.attachErrorID(s.id, err)
	}
	if s.remaining == 0 {
		if s.crc != s.expectedCRC {
			s.failedErr = &object.CorruptError{ID: s.id, Location: s.pack.cfg.packName, Detail: fmt.Sprintf("pack entry CRC32 mismatch at offset %d", s.packOffset)}
			return 0, s.failedErr
		}
		s.done = true
		return n, io.EOF
	}
	if err == io.EOF {
		s.failedErr = s.pack.attachErrorID(s.id, &InvalidError{Offset: s.br.offset, Reason: "unexpected EOF reading raw pack entry span"})
		return n, s.failedErr
	}
	return n, nil
}

func (s *rawRangeEntryStream) Close() error {
	s.closed = true
	return nil
}

func (*rawRangeEntryStream) isCRCVerifiedEntryStream() bool { return true }

// OpenStoredEntryAtOffset opens a reusable raw [StoredEntry] for id at packOffset.
func (p *IndexedPack) OpenStoredEntryAtOffset(ctx context.Context, id object.ID, packOffset uint64) (StoredEntry, error) {
	if err := p.checkOpen(ctx); err != nil {
		return StoredEntry{}, p.attachErrorID(id, err)
	}
	br, ok := p.newOffsetByteReader(ctx, packOffset, p.readChunkBytes())
	if !ok {
		return StoredEntry{}, p.attachErrorID(id, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("invalid pack offset %d", packOffset)})
	}
	wType, uncompSize, hdrBuf, hdrLen, err := decodeEntryHeaderInto(br, packOffset)
	if err != nil {
		return StoredEntry{}, p.attachErrorID(id, err)
	}
	hdrRaw := hdrBuf[:hdrLen]
	ie, _, hasIE := p.idx.LookupByOffset(packOffset)
	if hasIE && id.IsSet() && ie.ID != id {
		return StoredEntry{}, &object.CorruptError{
			ID:       id,
			Location: p.cfg.packName,
			Detail:   fmt.Sprintf("pack index offset %d belongs to %s, not %s", packOffset, ie.ID, id),
		}
	}

	if hasIE && (!id.IsSet() || ie.ID == id) && ie.HasCRC32 && br.hasExactEnd {
		wholeLimit := uint64(math.MaxInt)
		if p.cfg.wholeObjectLimit > 0 && p.cfg.wholeObjectLimit < wholeLimit {
			wholeLimit = p.cfg.wholeObjectLimit
		}
		if uncompSize > wholeLimit {
			return StoredEntry{}, p.attachErrorID(id, &LimitExceededError{Kind: LimitWholeObjectBytes, Limit: wholeLimit, Observed: uncompSize})
		}
		if !wType.IsDelta() {
			kind, ok := wType.ObjectKind()
			if !ok {
				return StoredEntry{}, p.attachErrorID(id, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("invalid pack entry type %d", wType)})
			}
			dataStart := br.offset
			if br.limit < dataStart || br.limit-dataStart < 6 {
				return StoredEntry{}, p.attachErrorID(id, &InvalidError{Offset: dataStart, Reason: "truncated zlib stream in pack entry"})
			}
			compSize := br.limit - dataStart
			hdr2, pErr := br.peek(2)
			if pErr != nil {
				return StoredEntry{}, p.attachErrorID(id, pErr)
			}
			if zErr := validateZlibHeaderBytes(hdr2, dataStart); zErr != nil {
				return StoredEntry{}, p.attachErrorID(id, zErr)
			}
			crcPrefix := crc32.Update(0, crc32.IEEETable, hdrRaw)
			return StoredEntry{
				ID: id, SourcePackID: p.cfg.packName, IsDelta: false, Kind: kind,
				ObjectSize: uncompSize, UncompressedSize: uncompSize,
				CompressedSize: compSize, Checksum: ie.CRC32,
				Stream: &rawRangeEntryStream{
					ctx: ctx, pack: p, id: id, packOffset: packOffset,
					br: br, remaining: compSize, crc: crcPrefix, expectedCRC: ie.CRC32,
				},
			}, nil
		}

		baseOff, hasBaseOff, baseID, baseRefRaw, dErr := p.decodeDeltaBaseRef(br, wType, packOffset, uint64(len(hdrRaw)), true)
		if dErr != nil {
			return StoredEntry{}, p.attachErrorID(id, dErr)
		}
		if wType == EntryOFSDelta {
			baseIE, _, ok := p.idx.LookupByOffset(baseOff)
			if !ok {
				return StoredEntry{}, p.attachErrorID(id, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("ofs-delta base offset %d not found in pack index", baseOff)})
			}
			baseID = baseIE.ID
		}
		dataStart := br.offset
		if br.limit < dataStart || br.limit-dataStart < 6 {
			return StoredEntry{}, p.attachErrorID(id, &InvalidError{Offset: dataStart, Reason: "truncated zlib stream in pack entry"})
		}
		compSize := br.limit - dataStart
		hdr2, pErr := br.peek(2)
		if pErr != nil {
			return StoredEntry{}, p.attachErrorID(id, pErr)
		}
		if zErr := validateZlibHeaderBytes(hdr2, dataStart); zErr != nil {
			return StoredEntry{}, p.attachErrorID(id, zErr)
		}
		peekBR := br.cloneForPeek()
		srcSize, resultSize, sErr := p.inspectDeltaEntrySizes(&peekBR, packOffset, uncompSize)
		if sErr != nil {
			return StoredEntry{}, p.attachErrorID(id, sErr)
		}
		if p.cfg.deltaResultLimit > 0 && resultSize > p.cfg.deltaResultLimit {
			return StoredEntry{}, p.attachErrorID(id, &LimitExceededError{Kind: LimitDeltaResultBytes, Limit: p.cfg.deltaResultLimit, Observed: resultSize})
		}
		var kind object.Kind
		var baseSize uint64
		startDepth := DeltaDepthFromContext(ctx) + 1
		if hasBaseOff {
			kind, baseSize, err = p.inspectHeaderAtOffset(ctx, baseOff, startDepth, []uint64{packOffset})
		} else {
			kind, baseSize, _, err = p.readExternalBase(ctx, startDepth, id, baseID, false)
		}
		if err != nil {
			return StoredEntry{}, p.attachErrorID(id, err)
		}
		if srcSize != baseSize {
			return StoredEntry{}, p.attachErrorID(id, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("delta source size %d does not match base size %d", srcSize, baseSize)})
		}
		crcPrefix := crc32.Update(crc32.Update(0, crc32.IEEETable, hdrRaw), crc32.IEEETable, baseRefRaw)
		return StoredEntry{
			ID: id, SourcePackID: p.cfg.packName, IsDelta: true, Kind: kind,
			ObjectSize: resultSize, UncompressedSize: uncompSize,
			CompressedSize: compSize, BaseID: baseID, Checksum: ie.CRC32,
			Stream: &rawRangeEntryStream{
				ctx: ctx, pack: p, id: id, packOffset: packOffset,
				br: br, remaining: compSize, crc: crcPrefix, expectedCRC: ie.CRC32,
			},
		}, nil
	}

	buildSE := func(isDelta bool, kind object.Kind, objSize uint64, baseID object.ID, compBytes []byte, crc uint32) (StoredEntry, error) {
		if hasIE && ie.HasCRC32 && crc != ie.CRC32 {
			return StoredEntry{}, &object.CorruptError{ID: id, Location: p.cfg.packName, Detail: fmt.Sprintf("pack entry CRC32 mismatch at offset %d", packOffset)}
		}
		return StoredEntry{
			ID: id, SourcePackID: p.cfg.packName, IsDelta: isDelta, Kind: kind,
			ObjectSize: objSize, UncompressedSize: uncompSize,
			CompressedSize: uint64(len(compBytes)), BaseID: baseID, Checksum: crc,
			Stream: io.NopCloser(bytes.NewReader(slices.Clone(compBytes))),
		}, nil
	}
	if !wType.IsDelta() {
		kind, ok := wType.ObjectKind()
		if !ok {
			return StoredEntry{}, p.attachErrorID(id, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("invalid pack entry type %d", wType)})
		}
		_, compBytes, zErr := p.inflateEntry(br, packOffset, uncompSize, true)
		if zErr != nil {
			return StoredEntry{}, p.attachErrorID(id, zErr)
		}
		return buildSE(false, kind, uncompSize, object.ID{}, compBytes, ComputeEntryCRC32(hdrRaw, compBytes))
	}
	baseOff, hasBaseOff, baseID, baseRefRaw, err := p.decodeDeltaBaseRef(br, wType, packOffset, uint64(len(hdrRaw)), true)
	if err != nil {
		return StoredEntry{}, p.attachErrorID(id, err)
	}
	if wType == EntryOFSDelta {
		baseIE, _, ok := p.idx.LookupByOffset(baseOff)
		if !ok {
			return StoredEntry{}, p.attachErrorID(id, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("ofs-delta base offset %d not found in pack index", baseOff)})
		}
		baseID = baseIE.ID
	}
	deltaProg, compBytes, zErr := p.inflateEntry(br, packOffset, uncompSize, true)
	if zErr != nil {
		return StoredEntry{}, p.attachErrorID(id, zErr)
	}
	srcSize, resultSize, _, sErr := delta.InspectSizes(deltaProg, packOffset)
	if sErr != nil {
		return StoredEntry{}, p.attachErrorID(id, translateDeltaError(sErr))
	}
	if p.cfg.deltaResultLimit > 0 && resultSize > p.cfg.deltaResultLimit {
		return StoredEntry{}, p.attachErrorID(id, &LimitExceededError{Kind: LimitDeltaResultBytes, Limit: p.cfg.deltaResultLimit, Observed: resultSize})
	}
	var kind object.Kind
	var baseSize uint64
	startDepth := DeltaDepthFromContext(ctx) + 1
	if hasBaseOff {
		kind, baseSize, err = p.inspectHeaderAtOffset(ctx, baseOff, startDepth, []uint64{packOffset})
	} else {
		kind, baseSize, _, err = p.readExternalBase(ctx, startDepth, id, baseID, false)
	}
	if err != nil {
		return StoredEntry{}, p.attachErrorID(id, err)
	}
	if srcSize != baseSize {
		return StoredEntry{}, p.attachErrorID(id, &InvalidError{Offset: packOffset, Reason: fmt.Sprintf("delta source size %d does not match base size %d", srcSize, baseSize)})
	}
	return buildSE(true, kind, resultSize, baseID, compBytes, ComputeEntryCRC32(hdrRaw, baseRefRaw, compBytes))
}

type offsetByteReader struct {
	ctx          context.Context
	r            io.ReaderAt
	limit        uint64
	hasExactEnd  bool
	sharedBuf    bool
	offset       uint64
	maxFill      uint64
	buf          []byte
	inlineBuf    [headerInspectPeekBytes]byte
	bufPos, bLen int
}

func (p *IndexedPack) nextOffsetAfter(offset uint64) (uint64, bool) {
	trailerSize := uint64(p.idx.Format.RawSize())
	if uint64(p.packSize) <= trailerSize {
		return 0, false
	}
	dataEnd := uint64(p.packSize) - trailerSize
	n := p.idx.OffsetRankCount()
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		eIdx := int(p.idx.EntryIndexAtOffsetRank(mid))
		if p.idx.entryOffset(eIdx) < offset {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= n || p.idx.entryOffset(int(p.idx.EntryIndexAtOffsetRank(lo))) != offset {
		return 0, false
	}
	for i := lo + 1; i < n; i++ {
		if nextOff := p.idx.entryOffset(int(p.idx.EntryIndexAtOffsetRank(i))); nextOff > offset {
			return nextOff, nextOff <= dataEnd
		}
	}
	return dataEnd, offset < dataEnd
}

func (p *IndexedPack) newOffsetByteReader(ctx context.Context, startOffset, maxFill uint64) (*offsetByteReader, bool) {
	trailerSize := uint64(p.idx.Format.RawSize())
	if uint64(p.packSize) <= trailerSize {
		return nil, false
	}
	dataEnd := uint64(p.packSize) - trailerSize
	if startOffset < HeaderSize || startOffset >= dataEnd {
		return nil, false
	}
	limit, hasExactEnd := dataEnd, false
	if nextOff, ok := p.nextOffsetAfter(startOffset); ok {
		limit, hasExactEnd = nextOff, true
	}
	br := offsetByteReaderPool.Get().(*offsetByteReader)
	*br = offsetByteReader{
		ctx:         ctx,
		r:           p.r,
		limit:       limit,
		hasExactEnd: hasExactEnd,
		offset:      startOffset,
		maxFill:     maxFill,
	}
	br.buf = br.inlineBuf[:0]
	return br, true
}

func (b *offsetByteReader) cloneForPeek() offsetByteReader {
	cp := *b
	cp.sharedBuf = true
	return cp
}

func (b *offsetByteReader) peek(n int) ([]byte, error) {
	if b.bLen-b.bufPos >= n {
		return b.buf[b.bufPos : b.bufPos+n], nil
	}
	out := make([]byte, 0, n)
	if b.bufPos < b.bLen {
		out = append(out, b.buf[b.bufPos:b.bLen]...)
	}
	for len(out) < n {
		fetchAt := b.offset + uint64(len(out))
		if fetchAt >= b.limit {
			return out, nil
		}
		if err := b.fillAt(fetchAt); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, err
		}
		if len(out) > 0 {
			prefixed := make([]byte, 0, len(out)+b.bLen)
			prefixed = append(prefixed, out...)
			prefixed = append(prefixed, b.buf[:b.bLen]...)
			b.buf, b.bufPos, b.bLen, b.sharedBuf = prefixed, 0, len(prefixed), false
		}
		if b.bLen >= n {
			return b.buf[:n], nil
		}
		out = out[:0]
		out = append(out, b.buf[:b.bLen]...)
	}
	return out, nil
}

func (b *offsetByteReader) fill() error {
	return b.fillAt(b.offset)
}

func (b *offsetByteReader) fillAt(readOffset uint64) error {
	if readOffset >= b.limit {
		return io.EOF
	}
	chunk := b.limit - readOffset
	if b.maxFill > 0 && b.maxFill < chunk {
		chunk = b.maxFill
	}
	if chunk > uint64(math.MaxInt) {
		chunk = uint64(math.MaxInt)
	}
	toRead := int(chunk)
	if b.sharedBuf || cap(b.buf) < toRead {
		b.buf = make([]byte, toRead)
		b.sharedBuf = false
	} else {
		b.buf = b.buf[:toRead]
	}
	n, err := readAtContext(b.ctx, b.r, b.buf, int64(readOffset))
	if n < 0 || n > toRead {
		return &object.StorageFailureError{Cause: &object.InvalidContentReadError{Count: n, BufferSize: toRead}}
	}
	if isContextErr(err) {
		return err
	}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return &object.StorageFailureError{Cause: err}
	}
	if n == 0 {
		return io.EOF
	}
	b.bufPos, b.bLen = 0, n
	return nil
}

func (b *offsetByteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.bufPos >= b.bLen {
		if err := b.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, b.buf[b.bufPos:b.bLen])
	b.bufPos += n
	b.offset += uint64(n)
	return n, nil
}

func (b *offsetByteReader) ReadByte() (byte, error) {
	if b.bufPos >= b.bLen {
		if err := b.fill(); err != nil {
			return 0, err
		}
	}
	ch := b.buf[b.bufPos]
	b.bufPos++
	b.offset++
	return ch, nil
}

// PlanPackChunks plans maximal contiguous entry byte spans in p whose raw frames
// (including internal OFS_DELTA backward distances and resolved REF_DELTA bases)
// can be streamed verbatim. Any wanted IDs absent from p or excluded due to gap
// delta dependencies are returned in remaining.
func (p *IndexedPack) PlanPackChunks(ctx context.Context, wanted []object.ID, opts ChunkOptions) ([]ChunkSpan, []object.ID, error) {
	dedup, receiverHas, err := ValidateChunkOptions(ctx, p.idx.Format, wanted, opts)
	if err != nil {
		return nil, nil, err
	}
	if err := p.checkOpen(ctx); err != nil {
		return nil, nil, err
	}
	if len(dedup) == 0 || p.idx.Version < 2 {
		return nil, dedup, nil
	}
	trailerSize := uint64(p.idx.Format.RawSize())
	if uint64(p.packSize) <= HeaderSize+trailerSize {
		return nil, dedup, nil
	}
	dataEnd := uint64(p.packSize) - trailerSize
	n := p.idx.OffsetRankCount()
	if n == 0 {
		return nil, dedup, nil
	}

	wantSet := make(map[object.ID]bool, len(dedup))
	for _, id := range dedup {
		wantSet[id] = true
	}

	emittedIDs := make(map[object.ID]bool, len(dedup))
	admittedOffsets := make(map[uint64]bool, len(dedup))
	var (
		spans        []ChunkSpan
		inRun        bool
		runStartRank int
		runStartOff  uint64
		runEndOff    uint64
		runIDs       []object.ID
		winBuf       []byte
		winOff       uint64
		winLen       uint64
	)
	flushRun := func(endRank int) {
		if !inRun || len(runIDs) == 0 {
			inRun = false
			runIDs = nil
			return
		}
		spans = append(spans, ChunkSpan{
			PackID:      p.cfg.packName,
			StartOffset: runStartOff,
			EndOffset:   runEndOff,
			StartRank:   runStartRank,
			EndRank:     endRank,
			ObjectIDs:   runIDs,
		})
		inRun = false
		runIDs = nil
	}
	peekAt := func(off, maxNeed uint64) ([]byte, error) {
		need := min(maxNeed, dataEnd-off)
		if off >= winOff && off+need <= winOff+winLen {
			rel := off - winOff
			return winBuf[rel : rel+need], nil
		}
		fillSize := min(max(p.readChunkBytes(), need), dataEnd-off)
		if uint64(cap(winBuf)) < fillSize {
			winBuf = make([]byte, fillSize)
		} else {
			winBuf = winBuf[:fillSize]
		}
		got := uint64(0)
		for got < need {
			nr, rErr := readAtContext(ctx, p.r, winBuf[got:], int64(off+got))
			if nr < 0 || uint64(nr) > fillSize-got {
				return nil, &object.StorageFailureError{Cause: &object.InvalidContentReadError{Count: nr, BufferSize: int(fillSize - got)}}
			}
			if isContextErr(rErr) {
				return nil, rErr
			}
			got += uint64(nr)
			if rErr != nil {
				if got >= need && (errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF)) {
					break
				}
				if errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
					return nil, &InvalidError{Offset: off + got, Reason: "unexpected EOF reading pack entry header"}
				}
				return nil, &object.StorageFailureError{Cause: rErr}
			}
			if nr == 0 {
				return nil, &InvalidError{Offset: off + got, Reason: "unexpected EOF reading pack entry header"}
			}
		}
		winOff, winLen = off, got
		return winBuf[:need], nil
	}

	rawHashSize := uint64(p.idx.Format.RawSize())
	maxHeaderInspect := uint64(MaxEntryHeaderBytes) + max(uint64(10), rawHashSize)

	for rank := range n {
		if (rank & 0xff) == 0 {
			if err := p.checkOpen(ctx); err != nil {
				return nil, nil, err
			}
		}
		eIdx := int(p.idx.EntryIndexAtOffsetRank(rank))
		entry := p.idx.Entry(eIdx)
		if !entry.HasCRC32 || !wantSet[entry.ID] || emittedIDs[entry.ID] {
			flushRun(rank)
			continue
		}
		off := entry.Offset
		nextOff := dataEnd
		if rank+1 < n {
			nextOff = p.idx.entryOffset(int(p.idx.EntryIndexAtOffsetRank(rank + 1)))
		}
		if off < HeaderSize || off >= dataEnd || nextOff <= off || nextOff > dataEnd {
			return nil, nil, &object.CorruptError{ID: entry.ID, Location: p.cfg.packName, Detail: "pack entry offset out of bounds"}
		}
		if inRun && off != runEndOff {
			flushRun(rank)
		}
		hdrWindow, pErr := peekAt(off, min(maxHeaderInspect, nextOff-off))
		if pErr != nil {
			return nil, nil, p.attachErrorID(entry.ID, pErr)
		}
		hr := bytes.NewReader(hdrWindow)
		wType, _, rawHdr, hErr := DecodeEntryHeader(hr, off)
		if hErr != nil {
			return nil, nil, p.attachErrorID(entry.ID, hErr)
		}
		candStartOff := off
		if inRun {
			candStartOff = runStartOff
		}
		admit := false
		switch {
		case !wType.IsDelta():
			admit = true
		case wType == EntryOFSDelta:
			baseOff, _, _, oErr := DecodeOFSDeltaOffset(hr, off, uint64(len(rawHdr)))
			if oErr != nil {
				return nil, nil, p.attachErrorID(entry.ID, oErr)
			}
			admit = inRun && baseOff >= candStartOff && admittedOffsets[baseOff]
		case wType == EntryRefDelta:
			baseID, _, rErr := DecodeRefDeltaBase(hr, p.idx.Format, off+uint64(len(rawHdr)))
			if rErr != nil {
				return nil, nil, p.attachErrorID(entry.ID, rErr)
			}
			if baseID.IsNull() {
				return nil, nil, p.attachErrorID(entry.ID, &InvalidError{Offset: off, Reason: "invalid REF_DELTA base ID"})
			}
			admit = emittedIDs[baseID] || receiverHas[baseID]
		}
		if !admit {
			flushRun(rank)
			continue
		}
		if !inRun {
			inRun = true
			runStartRank = rank
			runStartOff = off
		}
		runEndOff = nextOff
		runIDs = append(runIDs, entry.ID)
		emittedIDs[entry.ID] = true
		admittedOffsets[off] = true
	}
	flushRun(n)

	var remaining []object.ID
	for _, id := range dedup {
		if !emittedIDs[id] {
			remaining = append(remaining, id)
		}
	}
	return spans, remaining, nil
}

type chunkEntryCheck struct {
	id          object.ID
	startOffset uint64
	endOffset   uint64
	expectedCRC uint32
}

type packChunkStream struct {
	ctx       context.Context
	pack      *IndexedPack
	br        *offsetByteReader
	entries   []chunkEntryCheck
	curIdx    int
	curOff    uint64
	endOff    uint64
	curCRC    uint32
	failedErr error
	done      bool
	closed    bool
}

func (s *packChunkStream) Read(p []byte) (int, error) {
	if s.closed {
		return 0, fs.ErrClosed
	}
	if err := s.pack.checkOpen(s.ctx); err != nil {
		return 0, err
	}
	if s.failedErr != nil {
		return 0, s.failedErr
	}
	if s.done {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	rem := s.endOff - s.curOff
	if uint64(len(p)) > rem {
		p = p[:rem]
	}
	n, rErr := s.br.Read(p)
	processed := 0
	for processed < n && s.curIdx < len(s.entries) {
		ce := s.entries[s.curIdx]
		entryRem := int(min(uint64(n-processed), ce.endOffset-(s.curOff+uint64(processed))))
		s.curCRC = crc32.Update(s.curCRC, crc32.IEEETable, p[processed:processed+entryRem])
		processed += entryRem
		if s.curOff+uint64(processed) == ce.endOffset {
			if s.curCRC != ce.expectedCRC {
				s.curOff += uint64(processed)
				s.failedErr = &object.CorruptError{
					ID:       ce.id,
					Location: s.pack.cfg.packName,
					Detail:   fmt.Sprintf("pack entry CRC32 mismatch at offset %d", ce.startOffset),
				}
				return processed - entryRem, s.failedErr
			}
			s.curCRC = 0
			s.curIdx++
		}
	}
	s.curOff += uint64(n)
	if rErr != nil && rErr != io.EOF {
		var errID object.ID
		if s.curIdx < len(s.entries) {
			errID = s.entries[s.curIdx].id
		}
		return n, s.pack.attachErrorID(errID, rErr)
	}
	if s.curOff == s.endOff {
		s.done = true
		return n, io.EOF
	}
	if rErr == io.EOF {
		s.failedErr = &InvalidError{Offset: s.curOff, Reason: "unexpected EOF reading pack chunk span"}
		return n, s.failedErr
	}
	return n, nil
}

func (s *packChunkStream) Close() error {
	s.closed = true
	return nil
}

// OpenPackChunk opens a CRC-verified raw byte stream for span in p.
func (p *IndexedPack) OpenPackChunk(ctx context.Context, span ChunkSpan) (Chunk, error) {
	if err := p.checkOpen(ctx); err != nil {
		return Chunk{}, err
	}
	if p.idx.Version < 2 {
		return Chunk{}, &InvalidOptionsError{Field: "ChunkSpan", Reason: "pack chunk reuse requires a version-2 pack index"}
	}
	if span.PackID != p.cfg.packName {
		return Chunk{}, &InvalidOptionsError{Field: "ChunkSpan.PackID", Value: span.PackID, Reason: "chunk span pack ID does not match indexed pack"}
	}
	n := p.idx.OffsetRankCount()
	if span.StartRank < 0 || span.EndRank <= span.StartRank || span.EndRank > n {
		return Chunk{}, &InvalidOptionsError{Field: "ChunkSpan", Reason: "chunk span rank range out of bounds"}
	}
	trailerSize := uint64(p.idx.Format.RawSize())
	if uint64(p.packSize) <= HeaderSize+trailerSize {
		return Chunk{}, &InvalidError{Reason: "pack size shorter than header and trailer"}
	}
	dataEnd := uint64(p.packSize) - trailerSize
	checks := make([]chunkEntryCheck, 0, span.EndRank-span.StartRank)
	for rank := span.StartRank; rank < span.EndRank; rank++ {
		eIdx := int(p.idx.EntryIndexAtOffsetRank(rank))
		ie := p.idx.Entry(eIdx)
		if !ie.HasCRC32 {
			return Chunk{}, &InvalidOptionsError{Field: "ChunkSpan", Reason: "chunk entry lacks CRC32"}
		}
		nextOff := dataEnd
		if rank+1 < n {
			nextOff = p.idx.entryOffset(int(p.idx.EntryIndexAtOffsetRank(rank + 1)))
		}
		if ie.Offset < HeaderSize || nextOff <= ie.Offset || nextOff > dataEnd {
			return Chunk{}, &object.CorruptError{ID: ie.ID, Location: p.cfg.packName, Detail: "pack entry offsets not strictly increasing"}
		}
		checks = append(checks, chunkEntryCheck{
			id:          ie.ID,
			startOffset: ie.Offset,
			endOffset:   nextOff,
			expectedCRC: ie.CRC32,
		})
	}
	if checks[0].startOffset != span.StartOffset || checks[len(checks)-1].endOffset != span.EndOffset {
		return Chunk{}, &InvalidOptionsError{Field: "ChunkSpan", Reason: "chunk span byte offsets disagree with pack index"}
	}
	br := &offsetByteReader{
		ctx:         ctx,
		r:           p.r,
		limit:       span.EndOffset,
		hasExactEnd: true,
		offset:      span.StartOffset,
		maxFill:     p.readChunkBytes(),
	}
	return Chunk{
		Span: span,
		Stream: &packChunkStream{
			ctx:     ctx,
			pack:    p,
			br:      br,
			entries: checks,
			curOff:  span.StartOffset,
			endOff:  span.EndOffset,
		},
	}, nil
}
