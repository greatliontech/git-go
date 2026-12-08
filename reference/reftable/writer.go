package reftable

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"hash/crc32"
	"slices"
	"strings"
)

const defaultIndexBlockThreshold = 4

// Writer builds a single immutable reftable (.ref) binary image in memory.
type Writer struct {
	format         object.Format
	minUpdateIndex uint64
	maxUpdateIndex uint64
	opts           ResolvedWriterOptions

	refs        []RefRecord
	prevRefName string
	hasPrevRef  bool

	logs       []LogRecord
	prevLogKey []byte
}

// NewWriter constructs a reftable [Writer] for format and inclusive header bounds
// [minUpdateIndex, maxUpdateIndex].
func NewWriter(
	format object.Format,
	minUpdateIndex, maxUpdateIndex uint64,
	opts WriterOptions,
) (*Writer, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	resolved, err := ResolveWriterOptions(opts)
	if err != nil {
		return nil, err
	}
	if minUpdateIndex > maxUpdateIndex {
		return nil, &InvalidOptionsError{
			Option: "UpdateIndexRange",
			Value:  fmt.Sprintf("[%d %d]", minUpdateIndex, maxUpdateIndex),
			Reason: "minUpdateIndex exceeds maxUpdateIndex",
		}
	}
	return &Writer{
		format:         format,
		minUpdateIndex: minUpdateIndex,
		maxUpdateIndex: maxUpdateIndex,
		opts:           resolved,
	}, nil
}

// WriteTable encodes refs and logs into a complete .ref table image.
func WriteTable(
	format object.Format,
	minUpdateIndex, maxUpdateIndex uint64,
	refs []RefRecord,
	logs []LogRecord,
	opts WriterOptions,
) ([]byte, error) {
	w, err := NewWriter(format, minUpdateIndex, maxUpdateIndex, opts)
	if err != nil {
		return nil, err
	}
	if len(refs) > 0 {
		w.refs = make([]RefRecord, 0, len(refs))
	}
	if len(logs) > 0 {
		w.logs = make([]LogRecord, 0, len(logs))
	}
	for _, r := range refs {
		if err := w.AddRef(r); err != nil {
			return nil, err
		}
	}
	for _, l := range logs {
		if err := w.AddLog(l); err != nil {
			return nil, err
		}
	}
	return w.Finish()
}

// AddRef appends one 'r' record in strictly increasing unsigned-byte Name order.
func (w *Writer) AddRef(rec RefRecord) error {
	if rec.Name == "" || strings.IndexByte(rec.Name, 0) >= 0 {
		return &reference.InvalidNameError{Name: rec.Name, Reason: "empty or NUL-containing reftable key"}
	}
	if w.hasPrevRef && w.prevRefName >= rec.Name {
		return &reference.CorruptError{Location: "reftable", Detail: "reference records must be added in strictly increasing Name order"}
	}
	if rec.UpdateIndex < w.minUpdateIndex || rec.UpdateIndex > w.maxUpdateIndex {
		return &reference.CorruptError{Location: "reftable", Detail: "reference record update index outside header range"}
	}
	switch rec.Type {
	case RefTypeDelete:
	case RefTypeDirect:
		if !rec.ID.IsSet() || rec.ID.Format() != w.format {
			return &reference.InvalidNewValueError{Reason: "direct reftable record requires ID matching table format"}
		}
	case RefTypePeeled:
		if !rec.ID.IsSet() || rec.ID.Format() != w.format || !rec.PeeledID.IsSet() || rec.PeeledID.Format() != w.format {
			return &reference.InvalidNewValueError{Reason: "peeled reftable record requires ID and PeeledID matching table format"}
		}
	case RefTypeSymbolic:
		if rec.Target == "" || strings.IndexByte(rec.Target, 0) >= 0 {
			return &reference.InvalidNewValueError{Reason: "symbolic reftable record requires non-empty NUL-free target"}
		}
	default:
		return &reference.CorruptError{Location: "reftable", Detail: "unsupported reference record type"}
	}

	w.prevRefName = rec.Name
	w.hasPrevRef = true
	w.refs = append(w.refs, rec)
	return nil
}

// AddLog appends one 'g' record in strictly increasing (Name, ^UpdateIndex) key order.
func (w *Writer) AddLog(rec LogRecord) error {
	if rec.Name == "" || strings.IndexByte(rec.Name, 0) >= 0 {
		return &reference.InvalidNameError{Name: rec.Name, Reason: "empty or NUL-containing log reference name"}
	}
	key := encodeLogKey(rec.Name, rec.UpdateIndex)
	if w.prevLogKey != nil && bytes.Compare(w.prevLogKey, key) >= 0 {
		return &reference.CorruptError{Location: "reftable", Detail: "log records must be added in strictly increasing log-key order"}
	}
	switch rec.Type {
	case LogTypeDelete:
	case LogTypeEntry:
		if !rec.IsExistenceMarker {
			if err := ValidateHistoryEntry(w.format, reference.RawName(rec.Name), rec.Entry); err != nil {
				return err
			}
		} else if HistoryRecordUncompressedSize(w.format, rec.Name, reflog.Entry{}, true) > MaxHistoryRecordBytes {
			return &reflog.InvalidHistoryEntryError{
				Name:   reference.RawName(rec.Name),
				Reason: "existence marker exceeds maximum reftable record size",
			}
		}
	default:
		return &reference.CorruptError{Location: "reftable", Detail: "unsupported log record type"}
	}

	w.prevLogKey = key
	w.logs = append(w.logs, rec)
	return nil
}

type encodedBlock struct {
	data    []byte // uncompressed for 'r','o','i'; [headerOff+4] + zlibPayload for 'g'
	lastKey []byte
	inflLen int // inflated length for 'g'
}

// Finish encodes all sections, indexes, and the CRC-32 footer into a complete .ref image.
func (w *Writer) Finish() ([]byte, error) {
	hdrLen := HeaderSizeForFormat(w.format)
	effectiveBlockSize := w.opts.BlockSize

	minNeeded := w.minNonLogBlockSize(hdrLen)
	if minNeeded > MaxBlockSize {
		return nil, &reference.StorageFailureError{
			Path: "reftable",
			Op:   "finish-table",
			Err:  errors.New("record or index root exceeds 24-bit maximum block size"),
		}
	}
	if effectiveBlockSize > 0 && minNeeded > effectiveBlockSize {
		effectiveBlockSize = minNeeded
	}

	// 1. Pre-encode 'g' log blocks first so effectiveBlockSize can widen if an
	// incompressible oversized log block expands past max(effectiveBlockSize, inflatedLen)
	// before 'r'/'o'/'i' padding is laid out.
	logFirstHeaderOff := 0
	if len(w.refs) == 0 && len(w.logs) > 0 {
		logFirstHeaderOff = hdrLen
	}
	logBlocks, maxRequiredWindow, err := w.encodeLogBlocks(logFirstHeaderOff, effectiveBlockSize)
	if err != nil {
		return nil, err
	}
	if maxRequiredWindow > effectiveBlockSize {
		if maxRequiredWindow > MaxBlockSize {
			return nil, &reference.StorageFailureError{
				Path: "reftable",
				Op:   "finish-table",
				Err:  errors.New("compressed log block exceeds 24-bit maximum block size"),
			}
		}
		effectiveBlockSize = maxRequiredWindow
	}
	// If log block encoding widened an unaligned table (effectiveBlockSize: 0 -> >0),
	// ensure non-log blocks and index levels also fit within the widened header block size.
	if effectiveBlockSize > 0 && minNeeded > effectiveBlockSize {
		effectiveBlockSize = minNeeded
	}

	headerBytes := encodeHeader(w.format, uint32(effectiveBlockSize), w.minUpdateIndex, w.maxUpdateIndex)

	// Empty table: header + footer only.
	if len(w.refs) == 0 && len(w.logs) == 0 {
		out := make([]byte, 0, len(headerBytes)+FooterSizeV2)
		out = append(out, headerBytes...)
		out = appendFooter(out, headerBytes, 0, 0, 0, 0, 0, 0)
		return out, nil
	}

	var pending []sectionBlock // buffered non-log blocks so padding knows what follows
	type objRefPos struct {
		rawID [32]byte
		pos   uint64
	}
	var objEntries []objRefPos

	var (
		refIndexOffset uint64
		objOffset      uint64
		objIDLen       int
		objIndexOffset uint64
		logOffset      uint64
		logIndexOffset uint64
	)

	// Helper simulating byte offset across pending padded blocks.
	curOffset := uint64(0)
	appendSectionBlocks := func(blocks []encodedBlock, padFinal bool) []uint64 {
		offsets := make([]uint64, len(blocks))
		for i, b := range blocks {
			offsets[i] = curOffset
			mustPad := effectiveBlockSize > 0 && len(b.data) < effectiveBlockSize && (i+1 < len(blocks) || padFinal)
			step := len(b.data)
			if mustPad {
				step = effectiveBlockSize
			}
			pending = append(pending, sectionBlock{data: b.data, paddedLen: step})
			curOffset += uint64(step)
		}
		return offsets
	}

	// 2. Encode 'r' reference blocks and optional 'r' index.
	if len(w.refs) > 0 {
		refBlocks, blockObjIDs, rErr := w.encodeRefBlocks(hdrLen, effectiveBlockSize)
		if rErr != nil {
			return nil, rErr
		}
		totalObjIDs := 0
		for _, ids := range blockObjIDs {
			totalObjIDs += len(ids)
		}
		hasAnyObjID := totalObjIDs > 0
		needRefIndex := (effectiveBlockSize == 0 && len(refBlocks) > 1) || len(refBlocks) >= defaultIndexBlockThreshold
		hasObjSection := w.opts.WriteObjectIndex && hasAnyObjID

		refOffsets := appendSectionBlocks(refBlocks, needRefIndex || hasObjSection)
		copy(refBlocks[0].data[:hdrLen], headerBytes)

		if hasObjSection {
			objEntries = make([]objRefPos, 0, totalObjIDs)
			for blkIdx, ids := range blockObjIDs {
				for _, id := range ids {
					var raw [32]byte
					id.AppendRawBytes(raw[:0])
					objEntries = append(objEntries, objRefPos{rawID: raw, pos: refOffsets[blkIdx]})
				}
			}
		}

		if needRefIndex {
			idxItems := make([]indexEntry, len(refBlocks))
			for i, b := range refBlocks {
				idxItems[i] = indexEntry{lastKey: b.lastKey, blockOffset: refOffsets[i]}
			}
			rootOff, iErr := w.emitIndexTree(idxItems, effectiveBlockSize, hasObjSection, appendSectionBlocks)
			if iErr != nil {
				return nil, iErr
			}
			refIndexOffset = rootOff
		}

		// 3. Encode 'o' object blocks and optional 'o' index.
		if hasObjSection {
			rawLen := w.format.RawSize()
			slices.SortFunc(objEntries, func(a, b objRefPos) int {
				if c := bytes.Compare(a.rawID[:rawLen], b.rawID[:rawLen]); c != 0 {
					return c
				}
				if a.pos < b.pos {
					return -1
				}
				if a.pos > b.pos {
					return 1
				}
				return 0
			})

			// Collect unique full object IDs to compute shortest distinguishing prefix in [2, min(31, rawLen)].
			uniqueIDs := make([][32]byte, 0, len(objEntries))
			for _, e := range objEntries {
				if len(uniqueIDs) == 0 || !bytes.Equal(uniqueIDs[len(uniqueIDs)-1][:rawLen], e.rawID[:rawLen]) {
					uniqueIDs = append(uniqueIDs, e.rawID)
				}
			}
			maxLCP := 0
			for i := 1; i < len(uniqueIDs); i++ {
				lcp := commonPrefixLen(uniqueIDs[i-1][:rawLen], uniqueIDs[i][:rawLen])
				if lcp > maxLCP {
					maxLCP = lcp
				}
			}
			maxAllowedObjLen := min(31, rawLen)
			objIDLen = min(max(2, maxLCP+1), maxAllowedObjLen)

			groups := make([]groupedObj, 0, len(uniqueIDs))
			posArena := make([]uint64, 0, len(objEntries))
			for i := 0; i < len(objEntries); {
				j := i + 1
				pfx := objEntries[i].rawID[:objIDLen]
				for j < len(objEntries) && bytes.Equal(objEntries[j].rawID[:objIDLen], pfx) {
					j++
				}
				posStart := len(posArena)
				for k := i; k < j; k++ {
					posArena = append(posArena, objEntries[k].pos)
				}
				posList := posArena[posStart:len(posArena)]
				if len(posList) > 1 {
					slices.Sort(posList)
					posList = slices.Compact(posList)
				}
				groups = append(groups, groupedObj{
					prefix:    pfx,
					positions: posList,
				})
				i = j
			}

			objBlocks, oErr := w.encodeObjBlocks(groups, effectiveBlockSize)
			if oErr != nil {
				return nil, oErr
			}
			needObjIndex := (effectiveBlockSize == 0 && len(objBlocks) > 1) || len(objBlocks) >= defaultIndexBlockThreshold
			objOffsets := appendSectionBlocks(objBlocks, needObjIndex)
			objOffset = objOffsets[0]

			if needObjIndex {
				idxItems := make([]indexEntry, len(objBlocks))
				for i, b := range objBlocks {
					idxItems[i] = indexEntry{lastKey: b.lastKey, blockOffset: objOffsets[i]}
				}
				// Never pad final block right before 'g' or footer.
				rootOff, iErr := w.emitIndexTree(idxItems, effectiveBlockSize, false, appendSectionBlocks)
				if iErr != nil {
					return nil, iErr
				}
				objIndexOffset = rootOff
			}
		}
	}

	// Materialize pending 'r'/'o'/'i' blocks into out buffer.
	var out bytes.Buffer
	out.Grow(int(curOffset) + 1024)
	for _, sb := range pending {
		out.Write(sb.data)
		if sb.paddedLen > len(sb.data) {
			out.Write(make([]byte, sb.paddedLen-len(sb.data)))
		}
	}

	// 4. Emit 'g' log blocks (contiguous, unpadded) and 'g' index when len(logBlocks) >= 2.
	if len(logBlocks) > 0 {
		logOffsets := make([]uint64, len(logBlocks))
		if len(w.refs) == 0 {
			// Log-only table: block 0 starts at 0, sharing headerBytes.
			copy(logBlocks[0].data[:hdrLen], headerBytes)
			logOffset = 0
		} else {
			logOffset = uint64(out.Len())
		}
		for i, lb := range logBlocks {
			logOffsets[i] = uint64(out.Len())
			out.Write(lb.data)
		}
		curOffset = uint64(out.Len())

		if len(logBlocks) >= 2 {
			var logIdxPending []sectionBlock
			appendLogIdxBlocks := func(blocks []encodedBlock, padFinal bool) []uint64 {
				offsets := make([]uint64, len(blocks))
				for i, b := range blocks {
					offsets[i] = curOffset
					mustPad := effectiveBlockSize > 0 && len(b.data) < effectiveBlockSize && (i+1 < len(blocks) || padFinal)
					step := len(b.data)
					if mustPad {
						step = effectiveBlockSize
					}
					logIdxPending = append(logIdxPending, sectionBlock{data: b.data, paddedLen: step})
					curOffset += uint64(step)
				}
				return offsets
			}
			idxItems := make([]indexEntry, len(logBlocks))
			for i, b := range logBlocks {
				idxItems[i] = indexEntry{lastKey: b.lastKey, blockOffset: logOffsets[i]}
			}
			rootOff, iErr := w.emitIndexTree(idxItems, effectiveBlockSize, false, appendLogIdxBlocks)
			if iErr != nil {
				return nil, iErr
			}
			logIndexOffset = rootOff
			for _, sb := range logIdxPending {
				out.Write(sb.data)
				if sb.paddedLen > len(sb.data) {
					out.Write(make([]byte, sb.paddedLen-len(sb.data)))
				}
			}
		}
	}

	finalBytes := appendFooter(
		out.Bytes(),
		headerBytes,
		refIndexOffset,
		objOffset,
		objIDLen,
		objIndexOffset,
		logOffset,
		logIndexOffset,
	)
	return finalBytes, nil
}

type sectionBlock struct {
	data      []byte
	paddedLen int
}

type indexEntry struct {
	lastKey     []byte
	blockOffset uint64
}

func singleIndexRecordBytes(keyLen int) int {
	return 1 + varint.Len(uint64(keyLen)<<3) + keyLen + 10
}

func (w *Writer) minNonLogBlockSize(hdrLen int) int {
	rawSize := w.format.RawSize()
	need := 0
	maxRefIdx1, maxRefIdx2 := 0, 0
	hasNonNullObj := false
	for i, r := range w.refs {
		hOff := 0
		if i == 0 {
			hOff = hdrLen
		}
		valLen := varint.Len(r.UpdateIndex - w.minUpdateIndex)
		switch r.Type {
		case RefTypeDirect:
			valLen += rawSize
			if !r.ID.IsNull() {
				hasNonNullObj = true
			}
		case RefTypePeeled:
			valLen += 2 * rawSize
			if !r.ID.IsNull() || !r.PeeledID.IsNull() {
				hasNonNullObj = true
			}
		case RefTypeSymbolic:
			valLen += varint.Len(uint64(len(r.Target))) + len(r.Target)
		}
		kLen := len(r.Name)
		recBytes := hOff + 4 + 1 + varint.Len((uint64(kLen)<<3)|uint64(r.Type)) + kLen + valLen + 5
		if recBytes > need {
			need = recBytes
		}
		idxRec := singleIndexRecordBytes(kLen)
		if idxRec >= maxRefIdx1 {
			maxRefIdx2 = maxRefIdx1
			maxRefIdx1 = idxRec
		} else if idxRec > maxRefIdx2 {
			maxRefIdx2 = idxRec
		}
	}
	if len(w.refs) >= 2 {
		// Ensure at least two 'i' records fit in one 'i' block so every index level shrinks.
		pairBytes := 4 + maxRefIdx1 + maxRefIdx2 + 8
		if pairBytes > need {
			need = pairBytes
		}
	}
	if w.opts.WriteObjectIndex && hasNonNullObj {
		maxObjKey := min(31, rawSize)
		// Count-0 'o' fallback record + two 'o' index records.
		objPairIdx := 4 + 2*singleIndexRecordBytes(maxObjKey) + 8
		if objPairIdx > need {
			need = objPairIdx
		}
	}

	maxLogIdx1, maxLogIdx2 := 0, 0
	for _, l := range w.logs {
		idxRec := singleIndexRecordBytes(len(l.Name) + 9)
		if idxRec >= maxLogIdx1 {
			maxLogIdx2 = maxLogIdx1
			maxLogIdx1 = idxRec
		} else if idxRec > maxLogIdx2 {
			maxLogIdx2 = idxRec
		}
	}
	if len(w.logs) == 1 {
		singleLogIdx := 4 + maxLogIdx1 + 5
		if singleLogIdx > need {
			need = singleLogIdx
		}
	} else if len(w.logs) >= 2 {
		pairBytes := 4 + maxLogIdx1 + maxLogIdx2 + 8
		if pairBytes > need {
			need = pairBytes
		}
	}
	return need
}

func (w *Writer) emitIndexTree(
	items []indexEntry,
	blockSize int,
	padFinalLevel bool,
	emit func(blocks []encodedBlock, padFinal bool) []uint64,
) (uint64, error) {
	cur := items
	for {
		var levelBlocks []encodedBlock
		bw := newBlockWriter('i', 0, w.opts.RestartInterval, blockSize)
		for _, item := range cur {
			var val [10]byte
			valSlice := varint.Append(val[:0], item.blockOffset)
			added, err := bw.tryAdd(item.lastKey, 0, valSlice, blockSize, blockSize)
			if err != nil {
				return 0, &reference.StorageFailureError{Path: "reftable", Op: "emit-index-tree", Err: err}
			}
			if !added {
				levelBlocks = append(levelBlocks, encodedBlock{
					data:    bw.finish(),
					lastKey: bytes.Clone(bw.lastKey),
				})
				bw = newBlockWriter('i', 0, w.opts.RestartInterval, blockSize)
				added, err = bw.tryAdd(item.lastKey, 0, valSlice, blockSize, blockSize)
				if err != nil || !added {
					return 0, &reference.StorageFailureError{
						Path: "reftable",
						Op:   "emit-index-tree",
						Err:  errors.New("index record exceeds block size"),
					}
				}
			}
		}
		levelBlocks = append(levelBlocks, encodedBlock{
			data:    bw.finish(),
			lastKey: bytes.Clone(bw.lastKey),
		})

		isRootLevel := len(levelBlocks) == 1
		if !isRootLevel && len(levelBlocks) >= len(cur) {
			return 0, &reference.StorageFailureError{
				Path: "reftable",
				Op:   "emit-index-tree",
				Err:  errors.New("index tree cannot reduce to a single root block within maximum block size"),
			}
		}
		offsets := emit(levelBlocks, !isRootLevel || padFinalLevel)
		if isRootLevel {
			return offsets[0], nil
		}
		next := make([]indexEntry, len(levelBlocks))
		for i, b := range levelBlocks {
			next[i] = indexEntry{lastKey: b.lastKey, blockOffset: offsets[i]}
		}
		cur = next
	}
}

func (w *Writer) encodeRefBlocks(firstHeaderOff, blockSize int) ([]encodedBlock, [][]object.ID, error) {
	var blocks []encodedBlock
	var blockIDs [][]object.ID
	var curIDs []object.ID

	bw := newBlockWriter('r', firstHeaderOff, w.opts.RestartInterval, blockSize)
	var valBuf [128]byte
	var keyBuf [128]byte
	for _, r := range w.refs {
		val := varint.Append(valBuf[:0], r.UpdateIndex-w.minUpdateIndex)
		switch r.Type {
		case RefTypeDelete:
		case RefTypeDirect:
			val = r.ID.AppendRawBytes(val)
		case RefTypePeeled:
			val = r.ID.AppendRawBytes(val)
			val = r.PeeledID.AppendRawBytes(val)
		case RefTypeSymbolic:
			val = varint.Append(val, uint64(len(r.Target)))
			val = append(val, r.Target...)
		}

		key := append(keyBuf[:0], r.Name...)
		added, err := bw.tryAdd(key, uint8(r.Type), val, blockSize, blockSize)
		if err != nil {
			return nil, nil, err
		}
		if !added {
			blocks = append(blocks, encodedBlock{
				data:    bw.finish(),
				lastKey: bytes.Clone(bw.lastKey),
			})
			blockIDs = append(blockIDs, curIDs)
			curIDs = nil
			bw = newBlockWriter('r', 0, w.opts.RestartInterval, blockSize)
			added, err = bw.tryAdd(key, uint8(r.Type), val, blockSize, blockSize)
			if err != nil || !added {
				return nil, nil, &reference.StorageFailureError{
					Path: "reftable",
					Op:   "encode-ref-blocks",
					Err:  errors.New("reference record exceeds block size"),
				}
			}
		}

		if (r.Type == RefTypeDirect || r.Type == RefTypePeeled) && !r.ID.IsNull() {
			curIDs = append(curIDs, r.ID)
		}
		if r.Type == RefTypePeeled && !r.PeeledID.IsNull() {
			curIDs = append(curIDs, r.PeeledID)
		}
	}
	blocks = append(blocks, encodedBlock{
		data:    bw.finish(),
		lastKey: bytes.Clone(bw.lastKey),
	})
	blockIDs = append(blockIDs, curIDs)
	return blocks, blockIDs, nil
}

type groupedObj struct {
	prefix    []byte
	positions []uint64
}

func (w *Writer) encodeObjBlocks(groups []groupedObj, blockSize int) ([]encodedBlock, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	var blocks []encodedBlock
	bw := newBlockWriter('o', 0, w.opts.RestartInterval, blockSize)
	var valBuf [64]byte

	for _, g := range groups {
		recType, val := appendObjValue(valBuf[:0], g.positions)
		// If a single object's position list exceeds blockSize (or MaxBlockSize when unaligned)
		// on an empty block, fall back to the count-0 scan-all marker.
		added, err := bw.tryAdd(g.prefix, recType, val, blockSize, blockSize)
		if err != nil {
			recType = 0
			val = valBuf[:1]
			val[0] = 0x00
			added, err = bw.tryAdd(g.prefix, recType, val, blockSize, blockSize)
			if err != nil {
				return nil, err
			}
		}
		if !added {
			blocks = append(blocks, encodedBlock{
				data:    bw.finish(),
				lastKey: bytes.Clone(bw.lastKey),
			})
			bw = newBlockWriter('o', 0, w.opts.RestartInterval, blockSize)
			added, err = bw.tryAdd(g.prefix, recType, val, blockSize, blockSize)
			if err != nil {
				recType = 0
				val = valBuf[:1]
				val[0] = 0x00
				added, err = bw.tryAdd(g.prefix, recType, val, blockSize, blockSize)
				if err != nil || !added {
					return nil, &reference.StorageFailureError{
						Path: "reftable",
						Op:   "encode-obj-blocks",
						Err:  errors.New("object record exceeds block size"),
					}
				}
			}
		}
	}
	blocks = append(blocks, encodedBlock{
		data:    bw.finish(),
		lastKey: bytes.Clone(bw.lastKey),
	})
	return blocks, nil
}

func appendObjValue(val []byte, positions []uint64) (uint8, []byte) {
	var recType uint8
	if len(positions) <= 7 {
		recType = uint8(len(positions))
	} else {
		recType = 0
		val = varint.Append(val, uint64(len(positions)))
	}
	prev := uint64(0)
	for i, pos := range positions {
		if i == 0 {
			val = varint.Append(val, pos)
		} else {
			val = varint.Append(val, pos-prev)
		}
		prev = pos
	}
	return recType, val
}

func (w *Writer) encodeLogBlocks(firstHeaderOff, blockSize int) ([]encodedBlock, int, error) {
	if len(w.logs) == 0 {
		return nil, 0, nil
	}
	var blocks []encodedBlock
	maxWindow := 0

	compressBlock := func(bw *blockWriter) (encodedBlock, error) {
		inflated := bw.finish()
		zbytes, err := zlibstream.Deflate(inflated[bw.headerOff+4:], zlibstream.DefaultCompression)
		if err != nil {
			return encodedBlock{}, err
		}
		onDisk := make([]byte, bw.headerOff+4+len(zbytes))
		copy(onDisk[:bw.headerOff+4], inflated[:bw.headerOff+4])
		copy(onDisk[bw.headerOff+4:], zbytes)

		// Compressed onDisk block must fit in max(headerBlockSize, len(inflated)).
		if len(onDisk) > len(inflated) && len(onDisk) > maxWindow {
			maxWindow = len(onDisk)
		}
		return encodedBlock{
			data:    onDisk,
			lastKey: bytes.Clone(bw.lastKey),
			inflLen: len(inflated),
		}, nil
	}

	rawSize := w.format.RawSize()
	nullBytes := make([]byte, rawSize)

	bw := newBlockWriter('g', firstHeaderOff, w.opts.RestartInterval, blockSize)
	for _, l := range w.logs {
		key := encodeLogKey(l.Name, l.UpdateIndex)
		var val []byte
		if l.Type == LogTypeEntry {
			if l.IsExistenceMarker {
				val = make([]byte, 0, 2*rawSize+6)
				val = append(val, nullBytes...)
				val = append(val, nullBytes...)
				val = append(val, 0, 0, 0, 0, 0, 0) // nameLen=0, emailLen=0, sec=0, tz=0(2B), msgLen=0
			} else {
				var oldBuf, newBuf [object.SHA256RawSize]byte
				oldRaw := nullBytes
				if l.Entry.OldID.IsSet() {
					oldRaw = l.Entry.OldID.AppendRawBytes(oldBuf[:0])
				}
				newRaw := nullBytes
				if l.Entry.NewID.IsSet() {
					newRaw = l.Entry.NewID.AppendRawBytes(newBuf[:0])
				}
				cName := l.Entry.Committer.Name
				cEmail := l.Entry.Committer.Email
				msgLen := len(l.Entry.Message) + 1 // +1 for trailing LF

				val = make([]byte, 0, 2*rawSize+len(cName)+len(cEmail)+msgLen+16)
				val = append(val, oldRaw...)
				val = append(val, newRaw...)
				val = varint.Append(val, uint64(len(cName)))
				val = append(val, cName...)
				val = varint.Append(val, uint64(len(cEmail)))
				val = append(val, cEmail...)
				val = varint.Append(val, uint64(l.Entry.Committer.When.Seconds))
				var tzBuf [2]byte
				binary.BigEndian.PutUint16(tzBuf[:], uint16(encodeTZOffset(l.Entry.Committer.When.OffsetMinutes)))
				val = append(val, tzBuf[:]...)
				val = varint.Append(val, uint64(msgLen))
				val = append(val, l.Entry.Message...)
				val = append(val, '\n')
			}
		}

		// Reserve 16 bytes for zlib header/trailer overhead when targeting a fixed block size.
		softLimit := blockSize
		if softLimit > 32 {
			softLimit -= 16
		}
		added, err := bw.tryAdd(key, uint8(l.Type), val, softLimit, MaxBlockSize)
		if err != nil {
			return nil, 0, err
		}
		if !added {
			eb, cErr := compressBlock(bw)
			if cErr != nil {
				return nil, 0, cErr
			}
			blocks = append(blocks, eb)
			bw = newBlockWriter('g', 0, w.opts.RestartInterval, blockSize)
			added, err = bw.tryAdd(key, uint8(l.Type), val, softLimit, MaxBlockSize)
			if err != nil || !added {
				return nil, 0, &reference.StorageFailureError{
					Path: "reftable",
					Op:   "encode-log-blocks",
					Err:  errors.New("log record exceeds maximum block size"),
				}
			}
		}
	}

	eb, err := compressBlock(bw)
	if err != nil {
		return nil, 0, err
	}
	blocks = append(blocks, eb)
	return blocks, maxWindow, nil
}

func encodeHeader(format object.Format, blockSize uint32, minIdx, maxIdx uint64) []byte {
	if format == object.SHA256 {
		var hdr [HeaderSizeV2]byte
		copy(hdr[0:4], "REFT")
		hdr[4] = 2
		putUint24(hdr[5:8], blockSize)
		binary.BigEndian.PutUint64(hdr[8:16], minIdx)
		binary.BigEndian.PutUint64(hdr[16:24], maxIdx)
		copy(hdr[24:28], "s256")
		return hdr[:]
	}
	var hdr [HeaderSizeV1]byte
	copy(hdr[0:4], "REFT")
	hdr[4] = 1
	putUint24(hdr[5:8], blockSize)
	binary.BigEndian.PutUint64(hdr[8:16], minIdx)
	binary.BigEndian.PutUint64(hdr[16:24], maxIdx)
	return hdr[:]
}

func appendFooter(
	dst []byte,
	header []byte,
	refIdxOff uint64,
	objOff uint64,
	objIDLen int,
	objIdxOff uint64,
	logOff uint64,
	logIdxOff uint64,
) []byte {
	start := len(dst)
	dst = append(dst, header...)
	var fields [40]byte
	binary.BigEndian.PutUint64(fields[0:8], refIdxOff)
	var objEncoded uint64
	if objOff != 0 {
		objEncoded = (objOff << 5) | uint64(objIDLen&0x1f)
	}
	binary.BigEndian.PutUint64(fields[8:16], objEncoded)
	binary.BigEndian.PutUint64(fields[16:24], objIdxOff)
	binary.BigEndian.PutUint64(fields[24:32], logOff)
	binary.BigEndian.PutUint64(fields[32:40], logIdxOff)
	dst = append(dst, fields[:]...)

	checksum := crc32.ChecksumIEEE(dst[start:])
	var crcBytes [4]byte
	binary.BigEndian.PutUint32(crcBytes[:], checksum)
	dst = append(dst, crcBytes[:]...)
	return dst
}
