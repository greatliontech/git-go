package reftable

import (
	"bytes"
	"encoding/binary"
	"errors"
	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/git-go/reference"
)

func putUint24(dst []byte, v uint32) {
	dst[0] = byte(v >> 16)
	dst[1] = byte(v >> 8)
	dst[2] = byte(v)
}

func getUint24(b []byte) uint32 {
	return (uint32(b[0]) << 16) | (uint32(b[1]) << 8) | uint32(b[2])
}

type blockWriter struct {
	typ             byte
	headerOff       int
	restartInterval int
	buf             []byte
	restarts        []uint32
	lastKey         []byte
	count           int
	restartsBuf     [32]uint32
	lastKeyBuf      [128]byte
}

func newBlockWriter(typ byte, headerOff, restartInterval, capacityHint int) *blockWriter {
	if capacityHint < headerOff+64 {
		capacityHint = headerOff + 64
	}
	buf := make([]byte, headerOff+4, capacityHint)
	bw := &blockWriter{
		typ:             typ,
		headerOff:       headerOff,
		restartInterval: restartInterval,
		buf:             buf,
	}
	bw.restarts = bw.restartsBuf[:0]
	bw.lastKey = bw.lastKeyBuf[:0]
	return bw
}

func commonPrefixLen(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// tryAdd appends (key, recType, val) to the block if it fits within softLimit (when
// softLimit > 0 and count > 0) and within hardLimit (always; <= 0 defaults to MaxBlockSize).
func (bw *blockWriter) tryAdd(key []byte, recType uint8, val []byte, softLimit, hardLimit int) (bool, error) {
	if hardLimit <= 0 || hardLimit > MaxBlockSize {
		hardLimit = MaxBlockSize
	}
	forceRestart := bw.count == 0 || (bw.count%bw.restartInterval == 0)
	prefixLen := 0
	if !forceRestart {
		prefixLen = commonPrefixLen(bw.lastKey, key)
	}
	needRestart := prefixLen == 0
	if needRestart && len(bw.restarts) >= MaxRestartInterval {
		return false, nil
	}

	suffix := key[prefixLen:]
	recLen := varint.Len(uint64(prefixLen)) +
		varint.Len((uint64(len(suffix))<<3)|uint64(recType)) +
		len(suffix) + len(val)
	restartBytes := 3 * len(bw.restarts)
	if needRestart {
		restartBytes += 3
	}
	projected := len(bw.buf) + recLen + restartBytes + 2
	if projected > hardLimit {
		if bw.count == 0 {
			return false, &reference.StorageFailureError{
				Path: "reftable",
				Op:   "add-block-record",
				Err:  errors.New("single record exceeds block size limit"),
			}
		}
		return false, nil
	}
	if bw.count > 0 && softLimit > 0 && projected > softLimit {
		return false, nil
	}

	recOffset := uint32(len(bw.buf))
	if needRestart {
		bw.restarts = append(bw.restarts, recOffset)
	}
	bw.buf = varint.Append(bw.buf, uint64(prefixLen))
	bw.buf = varint.Append(bw.buf, (uint64(len(suffix))<<3)|uint64(recType))
	bw.buf = append(bw.buf, suffix...)
	bw.buf = append(bw.buf, val...)

	bw.lastKey = append(bw.lastKey[:0], key...)
	bw.count++
	return true, nil
}

func (bw *blockWriter) finish() []byte {
	for _, r := range bw.restarts {
		var b [3]byte
		putUint24(b[:], r)
		bw.buf = append(bw.buf, b[:]...)
	}
	var cnt [2]byte
	binary.BigEndian.PutUint16(cnt[:], uint16(len(bw.restarts)))
	bw.buf = append(bw.buf, cnt[:]...)

	bw.buf[bw.headerOff] = bw.typ
	putUint24(bw.buf[bw.headerOff+1:bw.headerOff+4], uint32(len(bw.buf)))
	return bw.buf
}

type parsedBlock struct {
	typ          byte
	headerOff    int
	blockLen     int
	recordEnd    int
	restartCount int
	data         []byte
}

func (pb *parsedBlock) restartOffset(idx int) uint32 {
	off := pb.recordEnd + 3*idx
	return getUint24(pb.data[off : off+3])
}

func parseBlock(raw []byte, expectedType byte, headerOff int) (parsedBlock, error) {
	if len(raw) < headerOff+9 {
		return parsedBlock{}, &reference.CorruptError{Location: "reftable", Detail: "truncated block header"}
	}
	typ := raw[headerOff]
	if expectedType != 0 && typ != expectedType {
		return parsedBlock{}, &reference.CorruptError{Location: "reftable", Detail: "unexpected block type"}
	}
	switch typ {
	case 'r', 'o', 'g', 'i':
	default:
		return parsedBlock{}, &reference.CorruptError{Location: "reftable", Detail: "invalid block type byte"}
	}

	blockLen := int(getUint24(raw[headerOff+1 : headerOff+4]))
	if blockLen > len(raw) || blockLen < headerOff+9 {
		return parsedBlock{}, &reference.CorruptError{Location: "reftable", Detail: "invalid block length"}
	}
	data := raw[:blockLen]
	restartCount := int(binary.BigEndian.Uint16(data[blockLen-2:]))
	if restartCount == 0 {
		return parsedBlock{}, &reference.CorruptError{Location: "reftable", Detail: "block has zero restart offsets"}
	}
	recordEnd := blockLen - 2 - 3*restartCount
	if recordEnd <= headerOff+4 {
		return parsedBlock{}, &reference.CorruptError{Location: "reftable", Detail: "block restart array overlaps header"}
	}

	restartRaw := data[recordEnd : blockLen-2]
	var prevOff uint32
	for i := 0; i < restartCount; i++ {
		off := getUint24(restartRaw[3*i : 3*i+3])
		if i == 0 && int(off) != headerOff+4 {
			return parsedBlock{}, &reference.CorruptError{Location: "reftable", Detail: "first block restart offset does not match first record"}
		}
		if i > 0 && off <= prevOff {
			return parsedBlock{}, &reference.CorruptError{Location: "reftable", Detail: "non-ascending block restart offsets"}
		}
		if int(off) >= recordEnd {
			return parsedBlock{}, &reference.CorruptError{Location: "reftable", Detail: "block restart offset out of record range"}
		}
		// Every restart offset must point to a record with prefixLen == 0 (encoded as 0x00).
		if data[off] != 0x00 {
			return parsedBlock{}, &reference.CorruptError{Location: "reftable", Detail: "block restart points to prefix-compressed record"}
		}
		prevOff = off
	}

	return parsedBlock{
		typ:          typ,
		headerOff:    headerOff,
		blockLen:     blockLen,
		recordEnd:    recordEnd,
		restartCount: restartCount,
		data:         data,
	}, nil
}

func (pb *parsedBlock) restartKeyAt(idx int) ([]byte, bool) {
	off := int(pb.restartOffset(idx))
	// prefixLen at restart is already verified to be 0x00 (1 byte).
	rem := pb.data[off+1 : pb.recordEnd]
	suffixAndType, n, err := varint.Decode(rem)
	if err != nil {
		return nil, false
	}
	suffixLen := suffixAndType >> 3
	if suffixLen == 0 || suffixLen > uint64(len(rem)-n) {
		return nil, false
	}
	return rem[n : n+int(suffixLen)], true
}

// seekOffset finds the restart offset at which scanning for targetKey should begin.
func (pb *parsedBlock) seekOffset(targetKey []byte) (int, error) {
	firstKey, ok := pb.restartKeyAt(0)
	if !ok {
		return 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt restart record key"}
	}
	if bytes.Compare(firstKey, targetKey) > 0 || pb.restartCount == 1 {
		return int(pb.restartOffset(0)), nil
	}

	lo := 1
	hi := pb.restartCount - 1
	best := 0
	lowerKey := firstKey
	var upperKey []byte
	for lo <= hi {
		mid := int(uint(lo+hi) >> 1)
		rk, ok := pb.restartKeyAt(mid)
		if !ok {
			return 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt restart record key"}
		}
		if bytes.Compare(rk, lowerKey) <= 0 || (upperKey != nil && bytes.Compare(rk, upperKey) >= 0) {
			return 0, &reference.CorruptError{Location: "reftable", Detail: "non-monotonic block restart keys"}
		}
		cmp := bytes.Compare(rk, targetKey)
		if cmp <= 0 {
			best = mid
			lowerKey = rk
			lo = mid + 1
		} else {
			upperKey = rk
			hi = mid - 1
		}
	}
	return int(pb.restartOffset(best)), nil
}

type blockRecordIter struct {
	pb           parsedBlock
	pos          int
	firstAtStart bool
	prevKey      []byte
	hasPrev      bool
	keyBuf       []byte
	prevBuf      [64]byte
	keyInline    [64]byte
}

func (it *blockRecordIter) reset(pb parsedBlock, startOff int, initialPrevKey []byte) {
	it.pb = pb
	it.pos = startOff
	it.firstAtStart = true
	if cap(it.prevKey) == 0 {
		it.prevKey = it.prevBuf[:0]
	} else {
		it.prevKey = it.prevKey[:0]
	}
	if cap(it.keyBuf) == 0 {
		it.keyBuf = it.keyInline[:0]
	} else {
		it.keyBuf = it.keyBuf[:0]
	}
	it.hasPrev = false
	if initialPrevKey != nil {
		it.prevKey = append(it.prevKey[:0], initialPrevKey...)
		it.hasPrev = true
	}
}

func (it *blockRecordIter) nextHeader() (key []byte, recType uint8, valBuf []byte, ok bool, err error) {
	if it.pos >= it.pb.recordEnd {
		return nil, 0, nil, false, nil
	}
	prefixLen, n1, vErr := varint.Decode(it.pb.data[it.pos:it.pb.recordEnd])
	if vErr != nil {
		return nil, 0, nil, false, &reference.CorruptError{Location: "reftable", Detail: "corrupt record prefix length"}
	}
	if it.firstAtStart && prefixLen != 0 {
		return nil, 0, nil, false, &reference.CorruptError{Location: "reftable", Detail: "nonzero prefix length at block/restart start"}
	}
	it.firstAtStart = false
	it.pos += n1

	suffixAndType, n2, vErr := varint.Decode(it.pb.data[it.pos:it.pb.recordEnd])
	if vErr != nil {
		return nil, 0, nil, false, &reference.CorruptError{Location: "reftable", Detail: "corrupt record suffix/type varint"}
	}
	it.pos += n2

	recType = uint8(suffixAndType & 7)
	suffixLen := suffixAndType >> 3
	if prefixLen > uint64(len(it.keyBuf)) || suffixLen > uint64(it.pb.recordEnd-it.pos) {
		return nil, 0, nil, false, &reference.CorruptError{Location: "reftable", Detail: "record key length out of bounds"}
	}
	it.keyBuf = append(it.keyBuf[:int(prefixLen)], it.pb.data[it.pos:it.pos+int(suffixLen)]...)
	it.pos += int(suffixLen)

	if it.hasPrev && bytes.Compare(it.prevKey, it.keyBuf) >= 0 {
		return nil, 0, nil, false, &reference.CorruptError{Location: "reftable", Detail: "block keys not strictly increasing"}
	}
	it.prevKey = append(it.prevKey[:0], it.keyBuf...)
	it.hasPrev = true

	return it.keyBuf, recType, it.pb.data[it.pos:it.pb.recordEnd], true, nil
}

func (it *blockRecordIter) consumeValue(consumed int) error {
	if consumed < 0 || consumed > it.pb.recordEnd-it.pos {
		return &reference.CorruptError{Location: "reftable", Detail: "record value overruns block"}
	}
	it.pos += consumed
	return nil
}

// walkFrom decodes records starting at startOff (which must have prefixLen == 0)
// through pb.recordEnd, enforcing strictly increasing keys within the block and,
// when walking from the block's first record through pb.recordEnd, verifying that
// every entry in pb.restarts aligns to an exact uncompressed record start.
// decodeVal returns (bytesConsumed, stop, err).
func (pb *parsedBlock) walkFrom(
	startOff int,
	initialPrevKey []byte,
	wantLastKey bool,
	dstLastKey []byte,
	decodeVal func(key []byte, recType uint8, valBuf []byte) (consumed int, stop bool, err error),
) (lastKey []byte, stopped bool, err error) {
	checkRestarts := startOff == pb.headerOff+4
	restartIdx := 0
	var it blockRecordIter
	it.reset(*pb, startOff, initialPrevKey)
	for {
		recStart := it.pos
		if checkRestarts && restartIdx < pb.restartCount && recStart < pb.recordEnd {
			wantOff := int(pb.restartOffset(restartIdx))
			if recStart > wantOff {
				return nil, false, &reference.CorruptError{Location: "reftable", Detail: "block restart offset does not align to record boundary"}
			}
			if recStart == wantOff {
				it.firstAtStart = true
				restartIdx++
			}
		}
		key, recType, valBuf, ok, err := it.nextHeader()
		if err != nil {
			return nil, false, err
		}
		if !ok {
			if checkRestarts && restartIdx != pb.restartCount {
				return nil, false, &reference.CorruptError{Location: "reftable", Detail: "block restart offset does not align to record boundary"}
			}
			if wantLastKey {
				return append(dstLastKey[:0], it.prevKey...), false, nil
			}
			return nil, false, nil
		}
		if len(key) == 0 {
			return nil, false, &reference.CorruptError{Location: "reftable", Detail: "empty record key"}
		}
		consumed, stop, err := decodeVal(key, recType, valBuf)
		if err != nil {
			return nil, false, err
		}
		if err := it.consumeValue(consumed); err != nil {
			return nil, false, err
		}
		if stop {
			if wantLastKey {
				return append(dstLastKey[:0], it.prevKey...), true, nil
			}
			return nil, true, nil
		}
	}
}
