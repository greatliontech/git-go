package delta

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/object"
)

const (
	anchorSize       = 8
	maxBucketDepth   = 32
	goodMatchLen     = 4096
	maxCopyChunk     = 0x10000
	fibHash64        = 0x9e3779b97f4a7c15
	maxPooledAnchors = 65536
)

type anchorEntry struct {
	key uint64
	off uint32
}

type deltaIndex struct {
	src        []byte
	bucketBits uint
	offsets    []uint32
	entries    []anchorEntry
}

type indexBuildScratch struct {
	raw    []anchorEntry
	counts []uint32
	seen   []uint32
	kept   []uint32
}

var indexScratchPool sync.Pool

func acquireIndexScratch(numBuckets, maxSamples int) *indexBuildScratch {
	var sc *indexBuildScratch
	if v := indexScratchPool.Get(); v != nil {
		sc = v.(*indexBuildScratch)
	} else {
		sc = &indexBuildScratch{}
	}
	if cap(sc.raw) < maxSamples {
		sc.raw = make([]anchorEntry, 0, maxSamples)
	} else {
		sc.raw = sc.raw[:0]
	}
	if cap(sc.counts) < numBuckets {
		sc.counts = make([]uint32, numBuckets)
	} else {
		sc.counts = sc.counts[:numBuckets]
		clear(sc.counts)
	}
	if cap(sc.seen) < numBuckets {
		sc.seen = make([]uint32, numBuckets)
	} else {
		sc.seen = sc.seen[:numBuckets]
		clear(sc.seen)
	}
	if cap(sc.kept) < numBuckets {
		sc.kept = make([]uint32, numBuckets)
	} else {
		sc.kept = sc.kept[:numBuckets]
		clear(sc.kept)
	}
	return sc
}

func releaseIndexScratch(sc *indexBuildScratch) {
	if cap(sc.raw) <= maxPooledAnchors && cap(sc.counts) <= maxPooledAnchors {
		indexScratchPool.Put(sc)
	}
}

func copyOffsetLimit(n int) int {
	limit := uint64(math.MaxUint32)
	if uint64(n) > limit {
		return int(limit)
	}
	return n
}

func buildDeltaIndex(src []byte) *deltaIndex {
	indexLimit := copyOffsetLimit(len(src))
	if indexLimit < anchorSize {
		return &deltaIndex{src: src}
	}

	maxSamples := indexLimit / anchorSize
	bucketBits := uint(4)
	for bucketBits < 22 && (1<<bucketBits) < maxSamples/2 {
		bucketBits++
	}
	numBuckets := 1 << bucketBits
	shift := 64 - bucketBits

	sc := acquireIndexScratch(numBuckets, maxSamples)
	defer releaseIndexScratch(sc)

	var prevKey uint64
	for off := 0; off+anchorSize <= indexLimit; off += anchorSize {
		key := binary.LittleEndian.Uint64(src[off:])
		if len(sc.raw) > 0 && key == prevKey {
			continue
		}
		prevKey = key
		sc.raw = append(sc.raw, anchorEntry{key: key, off: uint32(off)})
		sc.counts[(key*fibHash64)>>shift]++
	}

	offsets := make([]uint32, numBuckets+1)
	var total uint32
	for b := range numBuckets {
		offsets[b] = total
		total += min(sc.counts[b], maxBucketDepth)
	}
	offsets[numBuckets] = total

	entries := make([]anchorEntry, total)
	for _, a := range sc.raw {
		h := (a.key * fibHash64) >> shift
		s := sc.seen[h]
		sc.seen[h] = s + 1
		k := sc.kept[h]
		if k >= maxBucketDepth {
			continue
		}
		// Uniformly sample across dense buckets while preserving the earliest offset.
		if sc.counts[h] <= maxBucketDepth || uint64(s)*maxBucketDepth >= uint64(k)*uint64(sc.counts[h]) {
			entries[offsets[h]+k] = a
			sc.kept[h] = k + 1
		}
	}

	return &deltaIndex{
		src:        src,
		bucketBits: bucketBits,
		offsets:    offsets,
		entries:    entries,
	}
}

func commonPrefixLen(a, b []byte) int {
	limit := min(len(a), len(b))
	i := 0
	for i+8 <= limit && binary.LittleEndian.Uint64(a[i:]) == binary.LittleEndian.Uint64(b[i:]) {
		i += 8
	}
	for i < limit && a[i] == b[i] {
		i++
	}
	return i
}

func appendDeltaLiteralBounded(dst, lit []byte, maxSize int) ([]byte, bool) {
	if len(lit) == 0 {
		return dst, true
	}
	if maxSize > 0 {
		chunks := (len(lit) + 0x7e) / 0x7f
		if len(dst)+len(lit)+chunks > maxSize {
			return dst, false
		}
	}
	return appendDeltaLiteral(dst, lit), true
}

func appendDeltaCopyBounded(dst []byte, off, length, maxSize int) ([]byte, bool) {
	for length > 0 {
		chunk := min(length, maxCopyChunk)
		var cmd [7]byte
		op := byte(0x80)
		n := 1
		uOff := uint32(off)
		if uOff&0x000000ff != 0 {
			cmd[n] = byte(uOff)
			n++
			op |= 0x01
		}
		if uOff&0x0000ff00 != 0 {
			cmd[n] = byte(uOff >> 8)
			n++
			op |= 0x02
		}
		if uOff&0x00ff0000 != 0 {
			cmd[n] = byte(uOff >> 16)
			n++
			op |= 0x04
		}
		if uOff&0xff000000 != 0 {
			cmd[n] = byte(uOff >> 24)
			n++
			op |= 0x08
		}
		// Copy size 0x10000 is encoded with no size bytes per Git's delta wire format.
		if chunk != maxCopyChunk {
			if chunk&0x00ff != 0 {
				cmd[n] = byte(chunk)
				n++
				op |= 0x10
			}
			if chunk&0xff00 != 0 {
				cmd[n] = byte(chunk >> 8)
				n++
				op |= 0x20
			}
		}
		cmd[0] = op
		if maxSize > 0 && len(dst)+n > maxSize {
			return dst, false
		}
		dst = append(dst, cmd[:n]...)
		off += chunk
		length -= chunk
	}
	return dst, true
}

// Diff computes a binary delta program from src to trg bounded by maxSize
// (0 means unbounded). It returns nil when src or trg is empty, when
// maxSize < 0, or when the resulting delta exceeds maxSize.
func Diff(src, trg []byte, maxSize int) []byte {
	if len(src) == 0 || len(trg) == 0 || maxSize < 0 {
		return nil
	}
	res, _ := encodeDeltaInto(buildDeltaIndex(src), trg, maxSize, nil)
	return res
}

func encodeDeltaInto(idx *deltaIndex, trg []byte, maxSize int, buf []byte) ([]byte, []byte) {
	out := buf[:0]
	out = appendDeltaVarint(out, uint64(len(idx.src)))
	out = appendDeltaVarint(out, uint64(len(trg)))
	if maxSize > 0 && len(out) > maxSize {
		return nil, out
	}

	if len(idx.entries) == 0 || len(trg) < anchorSize {
		var ok bool
		if out, ok = appendDeltaLiteralBounded(out, trg, maxSize); !ok {
			return nil, out
		}
		return out, out
	}

	src := idx.src
	srcLimit := copyOffsetLimit(len(src))
	shift := 64 - idx.bucketBits
	emitPos := 0
	cursor := 0

	for cursor+anchorSize <= len(trg) {
		key := binary.LittleEndian.Uint64(trg[cursor:])
		h := (key * fibHash64) >> shift
		bucket := idx.entries[idx.offsets[h]:idx.offsets[h+1]]

		bestLen := 0
		bestSrcOff := 0
		bestTrgOff := 0
		for _, cand := range bucket {
			if cand.key != key {
				continue
			}
			sStart := int(cand.off)
			tStart := cursor
			for sStart > 0 && tStart > emitPos && src[sStart-1] == trg[tStart-1] {
				sStart--
				tStart--
			}
			sEnd := int(cand.off) + anchorSize
			tEnd := cursor + anchorSize
			ext := commonPrefixLen(src[sEnd:srcLimit], trg[tEnd:])
			matchLen := (tEnd + ext) - tStart
			if matchLen > bestLen {
				bestLen = matchLen
				bestSrcOff = sStart
				bestTrgOff = tStart
				if bestLen >= goodMatchLen || tEnd+ext == len(trg) {
					break
				}
			}
		}

		if bestLen < anchorSize {
			cursor++
			continue
		}

		var ok bool
		if out, ok = appendDeltaLiteralBounded(out, trg[emitPos:bestTrgOff], maxSize); !ok {
			return nil, out
		}
		if out, ok = appendDeltaCopyBounded(out, bestSrcOff, bestLen, maxSize); !ok {
			return nil, out
		}
		emitPos = bestTrgOff + bestLen
		cursor = emitPos
	}

	var ok bool
	if out, ok = appendDeltaLiteralBounded(out, trg[emitPos:], maxSize); !ok {
		return nil, out
	}
	return out, out
}

func appendDeltaVarint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst, v = append(dst, byte(v&0x7f)|0x80), v>>7
	}
	return append(dst, byte(v))
}

func appendDeltaLiteral(dst []byte, lit []byte) []byte {
	for len(lit) > 0 {
		chunk := min(len(lit), 0x7f)
		dst, lit = append(append(dst, byte(chunk)), lit[:chunk]...), lit[chunk:]
	}
	return dst
}

// Encode computes a compact Git pack delta program that reconstructs
// target from base (always returning a valid non-nil payload >= 4 bytes).
func Encode(base, target []byte) []byte {
	if len(base) > 0 && len(target) > 0 {
		if d := Diff(base, target, 0); len(d) >= MinPayloadBytes {
			return d
		}
	}
	baseHdr := appendDeltaVarint(nil, uint64(len(base)))
	var lit []byte
	if len(target) > 0 {
		lit = appendDeltaLiteral(nil, target)
	}
	out := append(appendDeltaVarint(bytes.Clone(baseHdr), uint64(len(target))), lit...)
	if len(out) < MinPayloadBytes {
		remVarintBytes := max(1, MinPayloadBytes-len(baseHdr)-len(lit))
		padded := bytes.Clone(baseHdr)
		val := uint64(len(target))
		for val >= 0x80 || remVarintBytes > 1 {
			padded = append(padded, byte(val&0x7f)|0x80)
			val >>= 7
			remVarintBytes--
		}
		padded = append(padded, byte(val))
		out = append(padded, lit...)
	}
	return out
}

// NameHashV1 computes the version-1 32-bit pathname hash required by the
// packfile bitmap hash-cache wire format and used as the default delta
// candidate grouping hash.
func NameHashV1(pathname string) uint32 {
	var h uint32
	for i := range len(pathname) {
		if c := pathname[i]; c == 0 {
			break
		} else if !isGitNameHashSpace(c) {
			h = (h >> 2) + (uint32(c) << 24)
		}
	}
	return h
}

func isGitNameHashSpace(c byte) bool { return c == 0x09 || c == 0x0a || c == 0x0d || c == 0x20 }

// CandidateFilter reports whether baseID is an admissible delta base for targetID.
type CandidateFilter interface {
	AllowCandidate(targetID, baseID object.ID) bool
}

// CandidateFilterFunc adapts an ordinary function to CandidateFilter.
type CandidateFilterFunc func(targetID, baseID object.ID) bool

// AllowCandidate implements CandidateFilter.
func (f CandidateFilterFunc) AllowCandidate(targetID, baseID object.ID) bool {
	if f == nil {
		return true
	}
	return f(targetID, baseID)
}

// WindowEntry describes a candidate object in a sliding-window deltification search.
type WindowEntry struct {
	ID                        object.ID
	Kind                      object.Kind
	Size                      uint64
	Load                      func(ctx context.Context) ([]byte, error)
	SkipAsTarget, SkipMissing bool
}

// StaticWindowContent adapts an in-memory payload slice to [WindowEntry.Load].
func StaticWindowContent(b []byte) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) {
		return b, nil
	}
}

// SearchOptions configures a sliding-window deltification search.
//
// Zero Window or SearchSize disables delta search; Threads <= 1 executes
// deterministically on a single goroutine without consulting ambient host CPU
// counts. Use [DefaultSearchOptions] for explicit default window bounds.
type SearchOptions struct {
	Window, Threads          int
	SearchSize, WindowMemory int64
	Filter                   CandidateFilter
}

// DefaultSearchOptions returns explicit sliding-window deltification search
// settings (Window: 10, Threads: 1, SearchSize: 512 MiB).
func DefaultSearchOptions() SearchOptions {
	return SearchOptions{
		Window:     10,
		Threads:    1,
		SearchSize: 512 * 1024 * 1024,
	}
}

// SearchResult reports the best base and encoded delta selected for a target object.
type SearchResult struct {
	BaseID object.ID
	Delta  []byte
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("delta: nil context.Context is misuse")
	}
	return ctx.Err()
}

func validateSearchOptions(opts SearchOptions) error {
	switch {
	case opts.Window < 0:
		return &InvalidSearchOptionsError{Field: "Window", Value: strconv.Itoa(opts.Window), Reason: "window must be non-negative"}
	case opts.Threads < 0:
		return &InvalidSearchOptionsError{Field: "Threads", Value: strconv.Itoa(opts.Threads), Reason: "threads must be non-negative"}
	case opts.SearchSize < 0:
		return &InvalidSearchOptionsError{Field: "SearchSize", Value: strconv.FormatInt(opts.SearchSize, 10), Reason: "search size must be non-negative"}
	case opts.WindowMemory < 0:
		return &InvalidSearchOptionsError{Field: "WindowMemory", Value: strconv.FormatInt(opts.WindowMemory, 10), Reason: "window memory must be non-negative"}
	default:
		return nil
	}
}

// Search searches a sliding window of preceding same-kind entries for each
// target entry in entries and returns the selected deltas keyed by target ID.
func Search(ctx context.Context, entries []WindowEntry, opts SearchOptions) (map[object.ID]SearchResult, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := validateSearchOptions(opts); err != nil {
		return nil, err
	}
	if opts.Window == 0 || opts.SearchSize == 0 || len(entries) < 2 {
		return nil, nil
	}
	searchSizeLimit := uint64(opts.SearchSize)
	numWorkers := max(1, opts.Threads)
	type windowSlot struct {
		content []byte
		idx     atomic.Pointer[deltaIndex]
	}
	type resolvedWindowEntry struct {
		id   object.ID
		size uint64
		slot *windowSlot
	}
	type job struct {
		target     resolvedWindowEntry
		candidates []resolvedWindowEntry
	}
	var (
		mu      sync.Mutex
		results = make(map[object.ID]SearchResult)
		wg      sync.WaitGroup
		jobCh   chan job
	)
	encodeBest := func(target resolvedWindowEntry, cands []resolvedWindowEntry, scratchBuf, bestBuf []byte) ([]byte, []byte) {
		if target.size < MinPayloadBytes+5 || target.slot == nil || len(target.slot.content) == 0 {
			return scratchBuf, bestBuf
		}
		var bestBase object.ID
		hasBest := false
		bestBuf = bestBuf[:0]
		for _, cand := range cands {
			if cand.slot == nil || len(cand.slot.content) == 0 {
				continue
			}
			maxDeltaSize := int(min(target.size-5, uint64(math.MaxInt)))
			if hasBest {
				maxDeltaSize = min(maxDeltaSize, len(bestBuf)-1)
			}
			if maxDeltaSize < MinPayloadBytes {
				break
			}
			didx := cand.slot.idx.Load()
			if didx == nil {
				didx = buildDeltaIndex(cand.slot.content)
				if !cand.slot.idx.CompareAndSwap(nil, didx) {
					didx = cand.slot.idx.Load()
				}
			}
			var d []byte
			d, scratchBuf = encodeDeltaInto(didx, target.slot.content, maxDeltaSize, scratchBuf)
			if len(d) >= MinPayloadBytes && uint64(len(d))+4 < target.size && (!hasBest || len(d) < len(bestBuf)) {
				bestBase = cand.id
				bestBuf = append(bestBuf[:0], d...)
				hasBest = true
			}
		}
		if hasBest {
			won := bytes.Clone(bestBuf)
			mu.Lock()
			results[target.id] = SearchResult{BaseID: bestBase, Delta: won}
			mu.Unlock()
		}
		return scratchBuf, bestBuf
	}
	stopWorkers := func() {
		if jobCh != nil {
			close(jobCh)
			wg.Wait()
			jobCh = nil
		}
	}
	defer stopWorkers()

	type lruNode struct {
		entryIdx   int
		size       uint64
		slot       *windowSlot
		prev, next *lruNode
	}
	maxSlots := min(len(entries), max(opts.Window*8, 64))
	var maxCacheBytes uint64
	if opts.WindowMemory > 0 {
		maxCacheBytes = uint64(opts.WindowMemory)
	}
	lruRoot := &lruNode{}
	lruRoot.prev = lruRoot
	lruRoot.next = lruRoot
	nodesByIdx := make(map[int]*lruNode, maxSlots)
	var cacheBytes uint64

	unlinkNode := func(n *lruNode) {
		n.prev.next = n.next
		n.next.prev = n.prev
		n.prev = nil
		n.next = nil
	}
	insertMRU := func(n *lruNode) {
		n.next = lruRoot.next
		n.prev = lruRoot
		lruRoot.next.prev = n
		lruRoot.next = n
	}
	touchSlot := func(i int, size uint64, slot *windowSlot, pinnedIdx int) {
		if slot == nil {
			return
		}
		if n := nodesByIdx[i]; n != nil {
			unlinkNode(n)
			insertMRU(n)
			return
		}
		if maxCacheBytes > 0 && size > maxCacheBytes {
			return
		}
		n := &lruNode{entryIdx: i, size: size, slot: slot}
		insertMRU(n)
		nodesByIdx[i] = n
		cacheBytes += size
		for len(nodesByIdx) > maxSlots || (maxCacheBytes > 0 && cacheBytes > maxCacheBytes) {
			tail := lruRoot.prev
			if tail != lruRoot && tail.entryIdx == pinnedIdx {
				tail = tail.prev
			}
			if tail == lruRoot || tail == n {
				break
			}
			unlinkNode(tail)
			delete(nodesByIdx, tail.entryIdx)
			cacheBytes -= tail.size
		}
	}
	resolveSlot := func(i int, pinnedIdx int) (*windowSlot, error) {
		if n := nodesByIdx[i]; n != nil {
			return n.slot, nil
		}
		if entries[i].Load == nil {
			return nil, nil
		}
		b, err := entries[i].Load(ctx)
		if err != nil {
			return nil, err
		}
		slot := &windowSlot{content: b}
		touchSlot(i, entries[i].Size, slot, pinnedIdx)
		return slot, nil
	}

	indicesByKind := make(map[object.Kind][]int, 4)
	skipped := make([]bool, len(entries))
	var singleScratch, singleBest []byte
	processTarget := func(idx int, target WindowEntry) error {
		if target.SkipAsTarget || target.Size == 0 || target.Size > searchSizeLimit || target.Load == nil {
			return nil
		}
		sameKind := indicesByKind[target.Kind]
		if len(sameKind) == 0 {
			return nil
		}
		var (
			cands      []resolvedWindowEntry
			candIdxs   []int
			targetSlot *windowSlot
			memUsed    = target.Size
		)
		for p := len(sameKind) - 1; p >= 0 && len(cands) < opts.Window; p-- {
			prev := sameKind[p]
			cand := entries[prev]
			if skipped[prev] {
				continue
			}
			if opts.Filter != nil && !opts.Filter.AllowCandidate(target.ID, cand.ID) {
				continue
			}
			if opts.WindowMemory > 0 && len(cands) >= 1 && memUsed+cand.Size > uint64(opts.WindowMemory) {
				break
			}
			if targetSlot == nil {
				var err error
				if targetSlot, err = resolveSlot(idx, idx); err != nil {
					return err
				}
				if targetSlot == nil || len(targetSlot.content) == 0 {
					skipped[idx] = true
					break
				}
			}
			candSlot, err := resolveSlot(prev, idx)
			if err != nil {
				if cand.SkipMissing && errors.Is(err, object.ErrNotFound) {
					skipped[prev] = true
					continue
				}
				return object.AttachBaseErrorID(target.ID, cand.ID, err)
			}
			if candSlot == nil || len(candSlot.content) == 0 {
				skipped[prev] = true
				continue
			}
			cands = append(cands, resolvedWindowEntry{id: cand.ID, size: cand.Size, slot: candSlot})
			candIdxs = append(candIdxs, prev)
			memUsed += cand.Size
		}
		for k := len(cands) - 1; k >= 0; k-- {
			prevIdx := candIdxs[k]
			touchSlot(prevIdx, entries[prevIdx].Size, cands[k].slot, idx)
		}
		if targetSlot != nil {
			touchSlot(idx, target.Size, targetSlot, -1)
		}
		if len(cands) == 0 {
			return nil
		}
		resolvedTarget := resolvedWindowEntry{id: target.ID, size: target.Size, slot: targetSlot}
		if numWorkers == 1 {
			if err := checkContext(ctx); err != nil {
				return err
			}
			singleScratch, singleBest = encodeBest(resolvedTarget, cands, singleScratch, singleBest)
			return nil
		}
		if jobCh == nil {
			jobCh = make(chan job, numWorkers)
			for range numWorkers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					var workerScratch, workerBest []byte
					for j := range jobCh {
						if ctx.Err() == nil {
							workerScratch, workerBest = encodeBest(j.target, j.candidates, workerScratch, workerBest)
						}
					}
				}()
			}
		}
		jobCh <- job{target: resolvedTarget, candidates: cands}
		return nil
	}

	for idx, target := range entries {
		if err := processTarget(idx, target); err != nil {
			return nil, err
		}
		if !skipped[idx] && target.Size > 0 && target.Size <= searchSizeLimit && target.Load != nil {
			indicesByKind[target.Kind] = append(indicesByKind[target.Kind], idx)
		}
	}
	stopWorkers()
	if err := checkContext(ctx); err != nil || len(results) == 0 {
		return nil, err
	}
	return results, nil
}
