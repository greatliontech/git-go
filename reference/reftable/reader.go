package reftable

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"hash/crc32"
	"io"
)

const maxIndexDepth = 64

// TableMeta describes the validated header and footer layout of an open .ref table.
type TableMeta struct {
	Version        uint8
	Format         object.Format
	BlockSize      uint32
	MinUpdateIndex uint64
	MaxUpdateIndex uint64
	ByteSize       int64

	HasRefs        bool
	RefSectionEnd  uint64
	RefIndexOffset uint64
	RefIndexEnd    uint64

	HasObjs        bool
	ObjOffset      uint64
	ObjSectionEnd  uint64
	ObjIDLen       int
	ObjIndexOffset uint64
	ObjIndexEnd    uint64

	HasLogs        bool
	LogOffset      uint64
	LogSectionEnd  uint64
	LogIndexOffset uint64
	LogIndexEnd    uint64

	FooterOffset uint64
}

// IsEmpty reports whether the table contains neither reference nor log blocks.
func (m TableMeta) IsEmpty() bool {
	return !m.HasRefs && !m.HasLogs
}

// ReaderAtContext is optionally implemented by an [io.ReaderAt] that honors
// context cancellation and deadlines during random-access reads.
type ReaderAtContext interface {
	ReadAtContext(ctx context.Context, p []byte, off int64) (int, error)
}

// TableReader reads an immutable .ref binary image via an [io.ReaderAt] (or
// [ReaderAtContext] when implemented).
type TableReader struct {
	r         io.ReaderAt
	headerLen int
	footerLen int
	meta      TableMeta
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("reftable: nil context.Context is misuse")
	}
	return ctx.Err()
}

// OpenTable validates the header, repeated footer header, IEEE CRC-32 checksum,
// and section layout of a .ref table of size bytes using [context.Background].
func OpenTable(r io.ReaderAt, size int64, format object.Format) (*TableReader, error) {
	return OpenTableContext(context.Background(), r, size, format)
}

// OpenTableContext validates the header, repeated footer header, IEEE CRC-32
// checksum, and section layout of a .ref table of size bytes, checking ctx
// cancellation and dispatching reads through [ReaderAtContext] when r
// implements it.
func OpenTableContext(ctx context.Context, r io.ReaderAt, size int64, format object.Format) (*TableReader, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in OpenTableContext is misuse")
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if r == nil {
		return nil, &reference.StorageFailureError{Path: "reftable", Op: "open-table", Err: errors.New("nil io.ReaderAt")}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if size < HeaderSizeV1+FooterSizeV1 {
		return nil, &reference.CorruptError{Location: "reftable", Detail: "table smaller than minimum header+footer"}
	}

	var ioBuf [HeaderSizeV2 + FooterSizeV2 + 4]byte
	probe := ioBuf[:HeaderSizeV2]
	probeLen := HeaderSizeV2
	if size < int64(probeLen) {
		probeLen = HeaderSizeV1
	}
	if err := readExactAt(ctx, r, probe[:probeLen], 0, size); err != nil {
		return nil, err
	}
	if string(probe[0:4]) != "REFT" {
		return nil, &reference.CorruptError{Location: "reftable", Detail: "invalid REFT magic"}
	}

	ver := probe[4]
	var headerLen, footerLen int
	switch ver {
	case 1:
		if format != object.SHA1 {
			return nil, &reference.CorruptError{Location: "reftable", Detail: "version 1 table requires sha1 repository format"}
		}
		headerLen = HeaderSizeV1
		footerLen = FooterSizeV1
	case 2:
		if size < HeaderSizeV2+FooterSizeV2 {
			return nil, &reference.CorruptError{Location: "reftable", Detail: "truncated version 2 table"}
		}
		hashID := string(probe[24:28])
		switch hashID {
		case "sha1":
			if format != object.SHA1 {
				return nil, &reference.CorruptError{Location: "reftable", Detail: "table hash sha1 disagrees with repository format"}
			}
		case "s256":
			if format != object.SHA256 {
				return nil, &reference.CorruptError{Location: "reftable", Detail: "table hash s256 disagrees with repository format"}
			}
		default:
			return nil, &reference.CorruptError{Location: "reftable", Detail: "unsupported version 2 hash identifier"}
		}
		headerLen = HeaderSizeV2
		footerLen = FooterSizeV2
	default:
		return nil, &reference.CorruptError{Location: "reftable", Detail: "unsupported reftable version"}
	}

	header := probe[:headerLen]
	footer := ioBuf[HeaderSizeV2 : HeaderSizeV2+footerLen]
	footerOff := uint64(size - int64(footerLen))
	if err := readExactAt(ctx, r, footer, int64(footerOff), size); err != nil {
		return nil, err
	}

	// Check repeated header and CRC-32 before reading offsets.
	if !bytes.Equal(header, footer[:headerLen]) {
		return nil, &reference.CorruptError{Location: "reftable", Detail: "footer header does not match file header"}
	}
	wantCRC := binary.BigEndian.Uint32(footer[footerLen-4:])
	gotCRC := crc32.ChecksumIEEE(footer[:footerLen-4])
	if gotCRC != wantCRC {
		return nil, &reference.CorruptError{Location: "reftable", Detail: "footer CRC-32 mismatch"}
	}

	blockSize := getUint24(header[5:8])
	minIdx := binary.BigEndian.Uint64(header[8:16])
	maxIdx := binary.BigEndian.Uint64(header[16:24])
	if minIdx > maxIdx {
		return nil, &reference.CorruptError{Location: "reftable", Detail: "header minUpdateIndex exceeds maxUpdateIndex"}
	}

	fields := footer[headerLen : footerLen-4]
	refIdxOff := binary.BigEndian.Uint64(fields[0:8])
	objEncoded := binary.BigEndian.Uint64(fields[8:16])
	objIdxOff := binary.BigEndian.Uint64(fields[16:24])
	logOff := binary.BigEndian.Uint64(fields[24:32])
	logIdxOff := binary.BigEndian.Uint64(fields[32:40])

	meta := TableMeta{
		Version:        ver,
		Format:         format,
		BlockSize:      blockSize,
		MinUpdateIndex: minIdx,
		MaxUpdateIndex: maxIdx,
		ByteSize:       size,
		FooterOffset:   footerOff,
	}

	if footerOff == uint64(headerLen) {
		if refIdxOff != 0 || objEncoded != 0 || objIdxOff != 0 || logOff != 0 || logIdxOff != 0 {
			return nil, &reference.CorruptError{Location: "reftable", Detail: "empty table has nonzero section offsets"}
		}
		return &TableReader{r: r, headerLen: headerLen, footerLen: footerLen, meta: meta}, nil
	}
	if footerOff < uint64(headerLen+9) {
		return nil, &reference.CorruptError{Location: "reftable", Detail: "truncated first block"}
	}

	firstBlkHdr := ioBuf[HeaderSizeV2+FooterSizeV2 : HeaderSizeV2+FooterSizeV2+4]
	if err := readExactAt(ctx, r, firstBlkHdr, int64(headerLen), size); err != nil {
		return nil, err
	}
	firstType := firstBlkHdr[0]
	switch firstType {
	case 'r':
		meta.HasRefs = true
		meta.HasLogs = logOff > 0
	case 'g':
		if refIdxOff != 0 || objEncoded != 0 || objIdxOff != 0 || logOff != 0 {
			return nil, &reference.CorruptError{Location: "reftable", Detail: "log-only table has unexpected section offsets"}
		}
		meta.HasLogs = true
		meta.LogOffset = 0
	default:
		return nil, &reference.CorruptError{Location: "reftable", Detail: "first block must be 'r' or 'g'"}
	}

	if objEncoded != 0 {
		if !meta.HasRefs {
			return nil, &reference.CorruptError{Location: "reftable", Detail: "object section without reference section"}
		}
		meta.HasObjs = true
		meta.ObjOffset = objEncoded >> 5
		meta.ObjIDLen = int(objEncoded & 0x1f)
		maxIDLen := min(31, format.RawSize())
		if meta.ObjOffset == 0 || meta.ObjIDLen < 2 || meta.ObjIDLen > maxIDLen {
			return nil, &reference.CorruptError{Location: "reftable", Detail: "invalid object section offset or prefix length"}
		}
	} else if objIdxOff != 0 {
		return nil, &reference.CorruptError{Location: "reftable", Detail: "object index without object section"}
	}
	if !meta.HasLogs && logIdxOff != 0 {
		return nil, &reference.CorruptError{Location: "reftable", Detail: "log index without log section"}
	}

	meta.RefIndexOffset = refIdxOff
	meta.ObjIndexOffset = objIdxOff
	if meta.HasRefs && meta.HasLogs {
		meta.LogOffset = logOff
	}
	meta.LogIndexOffset = logIdxOff

	// Validate strictly increasing section intervals ending at footerOff.
	type secSpan struct {
		kind    uint8
		present bool
		start   uint64
		minOff  uint64
	}
	logMinOff := uint64(0)
	if meta.HasRefs {
		logMinOff = uint64(headerLen + 9)
	}
	spans := [6]secSpan{
		{kind: 0, present: meta.HasRefs, start: 0, minOff: 0},
		{kind: 1, present: meta.RefIndexOffset > 0, start: meta.RefIndexOffset, minOff: uint64(headerLen + 9)},
		{kind: 2, present: meta.HasObjs, start: meta.ObjOffset, minOff: uint64(headerLen + 9)},
		{kind: 3, present: meta.ObjIndexOffset > 0, start: meta.ObjIndexOffset, minOff: uint64(headerLen + 9)},
		{kind: 4, present: meta.HasLogs, start: meta.LogOffset, minOff: logMinOff},
		{kind: 5, present: meta.LogIndexOffset > 0, start: meta.LogIndexOffset, minOff: uint64(headerLen + 9)},
	}

	var active [6]secSpan
	nActive := 0
	for i := range spans {
		if spans[i].present {
			active[nActive] = spans[i]
			nActive++
		}
	}
	for i := range nActive {
		s := active[i]
		if s.start < s.minOff || s.start >= footerOff {
			return nil, &reference.CorruptError{Location: "reftable", Detail: "section offset out of table bounds"}
		}
		nextStart := footerOff
		if i+1 < nActive {
			nextStart = active[i+1].start
			if s.start >= nextStart {
				return nil, &reference.CorruptError{Location: "reftable", Detail: "sections out of order"}
			}
		}
		switch s.kind {
		case 0:
			meta.RefSectionEnd = nextStart
		case 1:
			meta.RefIndexEnd = nextStart
		case 2:
			meta.ObjSectionEnd = nextStart
		case 3:
			meta.ObjIndexEnd = nextStart
		case 4:
			meta.LogSectionEnd = nextStart
		case 5:
			meta.LogIndexEnd = nextStart
		}
	}

	// An unaligned multi-block reference section must have a reference index.
	if meta.HasRefs && meta.BlockSize == 0 && meta.RefIndexOffset == 0 {
		firstLen := uint64(getUint24(firstBlkHdr[1:4]))
		if firstLen < meta.RefSectionEnd {
			return nil, &reference.CorruptError{Location: "reftable", Detail: "unaligned multi-block reference section lacks reference index"}
		}
	}

	return &TableReader{
		r:         r,
		headerLen: headerLen,
		footerLen: footerLen,
		meta:      meta,
	}, nil
}

// Meta returns the validated metadata of tr.
func (tr *TableReader) Meta() TableMeta { return tr.meta }

// Format returns the repository hash format of tr.
func (tr *TableReader) Format() object.Format { return tr.meta.Format }

func readExactAt(ctx context.Context, r io.ReaderAt, buf []byte, off int64, tableSize int64) error {
	if off < 0 || int64(len(buf)) > tableSize-off {
		return &reference.CorruptError{Location: "reftable", Detail: "read offset exceeds table size"}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	var err error
	if rc, ok := r.(ReaderAtContext); ok {
		_, err = rc.ReadAtContext(ctx, buf, off)
	} else {
		_, err = r.ReadAt(buf, off)
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &reference.CorruptError{Location: "reftable", Detail: "unexpected EOF reading table"}
	}
	if errors.Is(err, reference.ErrCorrupt) || errors.Is(err, reference.ErrStorageFailure) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, object.ErrCorrupt) || errors.Is(err, object.ErrStorageFailure) {
		err = errors.New(err.Error())
	}
	return &reference.StorageFailureError{Path: "reftable", Op: "read-table", Err: err}
}

func (tr *TableReader) peekBlockType(ctx context.Context, off uint64) (byte, error) {
	pos := off
	if off == 0 {
		pos = uint64(tr.headerLen)
	}
	var b [1]byte
	if err := readExactAt(ctx, tr.r, b[:], int64(pos), tr.meta.ByteSize); err != nil {
		return 0, err
	}
	return b[0], nil
}

func (tr *TableReader) readUncompressedBlock(ctx context.Context, off, sectionEnd uint64, expectedType byte) (parsedBlock, uint64, error) {
	headerOff := 0
	if off == 0 {
		headerOff = tr.headerLen
	}
	if off+uint64(headerOff+9) > sectionEnd {
		return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "block header exceeds section end"}
	}

	const maxSingleReadBlockSize = 64 * 1024
	if tr.meta.BlockSize >= uint32(headerOff+9) && tr.meta.BlockSize <= maxSingleReadBlockSize {
		window := min(uint64(tr.meta.BlockSize), sectionEnd-off)
		raw := make([]byte, window)
		if err := readExactAt(ctx, tr.r, raw, int64(off), tr.meta.ByteSize); err != nil {
			return parsedBlock{}, 0, err
		}
		blockLen := uint64(getUint24(raw[headerOff+1 : headerOff+4]))
		if blockLen < uint64(headerOff+9) || off+blockLen > sectionEnd {
			return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "block length exceeds section end"}
		}
		if blockLen > uint64(tr.meta.BlockSize) {
			return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "block length exceeds header block size"}
		}
		nextOff := off + blockLen
		if blockLen < uint64(tr.meta.BlockSize) && nextOff < sectionEnd {
			padded := uint64(tr.meta.BlockSize)
			if off+padded > sectionEnd {
				return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "padded block overruns section end"}
			}
			nextOff = off + padded
			for _, b := range raw[blockLen:padded] {
				if b != 0 {
					return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "nonzero bytes in block alignment padding"}
				}
			}
		}
		pb, err := parseBlock(raw[:blockLen], expectedType, headerOff)
		if err != nil {
			return parsedBlock{}, 0, err
		}
		return pb, nextOff, nil
	}

	var hdr [4]byte
	if err := readExactAt(ctx, tr.r, hdr[:], int64(off)+int64(headerOff), tr.meta.ByteSize); err != nil {
		return parsedBlock{}, 0, err
	}
	blockLen := uint64(getUint24(hdr[1:4]))
	if blockLen < uint64(headerOff+9) || off+blockLen > sectionEnd {
		return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "block length exceeds section end"}
	}
	if tr.meta.BlockSize > 0 && blockLen > uint64(tr.meta.BlockSize) {
		return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "block length exceeds header block size"}
	}

	nextOff := off + blockLen
	readLen := blockLen
	if tr.meta.BlockSize > 0 && blockLen < uint64(tr.meta.BlockSize) && nextOff < sectionEnd {
		padded := uint64(tr.meta.BlockSize)
		if off+padded > sectionEnd {
			return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "padded block overruns section end"}
		}
		readLen = padded
		nextOff = off + padded
	}

	raw := make([]byte, readLen)
	if err := readExactAt(ctx, tr.r, raw, int64(off), tr.meta.ByteSize); err != nil {
		return parsedBlock{}, 0, err
	}
	// Verify zero-filled padding.
	for _, b := range raw[blockLen:] {
		if b != 0 {
			return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "nonzero bytes in block alignment padding"}
		}
	}

	pb, err := parseBlock(raw[:blockLen], expectedType, headerOff)
	if err != nil {
		return parsedBlock{}, 0, err
	}
	return pb, nextOff, nil
}

type sectionByteReader struct {
	ctx       context.Context
	r         io.ReaderAt
	pos       int64
	limit     int64
	tableSize int64
	buf       [4096]byte
	bPos      int
	bEnd      int
	consumed  uint64
}

func (c *sectionByteReader) fill() error {
	if c.pos >= c.limit {
		return io.EOF
	}
	want := min(len(c.buf), int(c.limit-c.pos))
	if err := readExactAt(c.ctx, c.r, c.buf[:want], c.pos, c.tableSize); err != nil {
		return err
	}
	c.pos += int64(want)
	c.bPos = 0
	c.bEnd = want
	return nil
}

func (c *sectionByteReader) ReadByte() (byte, error) {
	if c.bPos >= c.bEnd {
		if err := c.fill(); err != nil {
			return 0, err
		}
	}
	b := c.buf[c.bPos]
	c.bPos++
	c.consumed++
	return b, nil
}

func (tr *TableReader) readLogBlock(ctx context.Context, off, sectionEnd uint64) (parsedBlock, uint64, error) {
	headerOff := 0
	if off == 0 {
		headerOff = tr.headerLen
	}
	if off+uint64(headerOff+6) > sectionEnd {
		return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "log block header exceeds section end"}
	}

	prefix := make([]byte, headerOff+4)
	if err := readExactAt(ctx, tr.r, prefix, int64(off), tr.meta.ByteSize); err != nil {
		return parsedBlock{}, 0, err
	}
	if prefix[headerOff] != 'g' {
		return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "expected 'g' log block"}
	}
	inflatedLen := int(getUint24(prefix[headerOff+1 : headerOff+4]))
	if inflatedLen < headerOff+9 || inflatedLen > MaxBlockSize {
		return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "invalid log block inflated length"}
	}

	sbr := &sectionByteReader{
		ctx:       ctx,
		r:         tr.r,
		pos:       int64(off) + int64(headerOff+4),
		limit:     int64(sectionEnd),
		tableSize: tr.meta.ByteSize,
	}
	payload, _, err := zlibstream.InflateByteReaderExact(sbr, uint64(inflatedLen-(headerOff+4)), false)
	if err != nil {
		if errors.Is(err, reference.ErrStorageFailure) ||
			errors.Is(err, reference.ErrCorrupt) ||
			errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			return parsedBlock{}, 0, err
		}
		return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: err.Error()}
	}

	inflated := make([]byte, inflatedLen)
	copy(inflated[:headerOff+4], prefix)
	copy(inflated[headerOff+4:], payload)

	nextOff := off + uint64(headerOff+4) + sbr.consumed
	if nextOff > sectionEnd {
		return parsedBlock{}, 0, &reference.CorruptError{Location: "reftable", Detail: "compressed log block overruns section"}
	}
	pb, err := parseBlock(inflated, 'g', headerOff)
	if err != nil {
		return parsedBlock{}, 0, err
	}
	return pb, nextOff, nil
}

// seekViaIndex walks the top-most 'i' index level in [topIdxOff, idxEnd) and
// descends any lower 'i' levels in (secStart, topIdxOff) to locate the first
// leaf block (of leafType) in [secStart, topIdxOff) whose lastKey >= targetKey.
func (tr *TableReader) seekViaIndex(
	ctx context.Context,
	topIdxOff, idxEnd, secStart uint64,
	leafType byte,
	targetKey []byte,
) (leafOff uint64, found bool, err error) {
	var chosenChild uint64
	var parentOff uint64
	matched := false
	var prevTopKey []byte

	for off := topIdxOff; off < idxEnd; {
		pb, nextOff, err := tr.readUncompressedBlock(ctx, off, idxEnd, 'i')
		if err != nil {
			return 0, false, err
		}
		if len(prevTopKey) > 0 {
			firstKey, ok := pb.restartKeyAt(0)
			if !ok || bytes.Compare(prevTopKey, firstKey) >= 0 {
				return 0, false, &reference.CorruptError{Location: "reftable", Detail: "top-level index block keys not strictly increasing"}
			}
		}
		startRec, err := pb.seekOffset(targetKey)
		if err != nil {
			return 0, false, err
		}
		lastKey, _, err := pb.walkFrom(startRec, nil, true, prevTopKey[:0], func(key []byte, recType uint8, valBuf []byte) (int, bool, error) {
			if recType != 0 {
				return 0, false, &reference.CorruptError{Location: "reftable", Detail: "nonzero record type in index block"}
			}
			pos, n, vErr := varint.Decode(valBuf)
			if vErr != nil {
				return 0, false, &reference.CorruptError{Location: "reftable", Detail: "corrupt block offset in index record"}
			}
			if bytes.Compare(key, targetKey) >= 0 {
				chosenChild = pos
				parentOff = off
				matched = true
				return n, true, nil
			}
			return n, false, nil
		})
		if err != nil {
			return 0, false, err
		}
		if matched {
			break
		}
		prevTopKey = lastKey
		off = nextOff
	}
	if !matched {
		return 0, false, nil
	}

	for depth := 0; depth < maxIndexDepth; depth++ {
		if chosenChild < secStart || chosenChild >= topIdxOff || chosenChild >= parentOff {
			return 0, false, &reference.CorruptError{Location: "reftable", Detail: "index record points outside section bounds"}
		}
		bType, err := tr.peekBlockType(ctx, chosenChild)
		if err != nil {
			return 0, false, err
		}
		if bType == leafType {
			return chosenChild, true, nil
		}
		if bType != 'i' || chosenChild == secStart {
			return 0, false, &reference.CorruptError{Location: "reftable", Detail: "index record points to unexpected block type"}
		}

		curIdxOff := chosenChild
		pb, _, err := tr.readUncompressedBlock(ctx, curIdxOff, topIdxOff, 'i')
		if err != nil {
			return 0, false, err
		}
		startRec, err := pb.seekOffset(targetKey)
		if err != nil {
			return 0, false, err
		}
		childMatched := false
		_, _, err = pb.walkFrom(startRec, nil, false, nil, func(key []byte, recType uint8, valBuf []byte) (int, bool, error) {
			if recType != 0 {
				return 0, false, &reference.CorruptError{Location: "reftable", Detail: "nonzero record type in index block"}
			}
			pos, n, vErr := varint.Decode(valBuf)
			if vErr != nil {
				return 0, false, &reference.CorruptError{Location: "reftable", Detail: "corrupt block offset in index record"}
			}
			if bytes.Compare(key, targetKey) >= 0 {
				chosenChild = pos
				parentOff = curIdxOff
				childMatched = true
				return n, true, nil
			}
			return n, false, nil
		})
		if err != nil {
			return 0, false, err
		}
		if !childMatched {
			return 0, false, &reference.CorruptError{Location: "reftable", Detail: "child index block keys precede parent index key"}
		}
	}
	return 0, false, &reference.CorruptError{Location: "reftable", Detail: "index tree exceeds maximum depth"}
}

func (tr *TableReader) decodeRefValue(key []byte, recType uint8, valBuf []byte) (RefRecord, int, error) {
	if len(key) == 0 || bytes.IndexByte(key, 0) >= 0 {
		return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "empty or NUL-containing reference record key"}
	}
	delta, n, vErr := varint.Decode(valBuf)
	if vErr != nil {
		return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt reference updateIndex delta"}
	}
	if delta > tr.meta.MaxUpdateIndex-tr.meta.MinUpdateIndex {
		return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "reference updateIndex outside header bounds"}
	}
	uIdx := tr.meta.MinUpdateIndex + delta
	rawSize := tr.meta.Format.RawSize()
	pos := n

	rec := RefRecord{
		Name:        string(key),
		UpdateIndex: uIdx,
		Type:        RefRecordType(recType),
	}
	switch RefRecordType(recType) {
	case RefTypeDelete:
		return rec, pos, nil
	case RefTypeDirect:
		if len(valBuf)-pos < rawSize {
			return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "truncated direct reference ID"}
		}
		id, err := object.IDFromRawBytes(tr.meta.Format, valBuf[pos:pos+rawSize])
		if err != nil {
			return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: err.Error()}
		}
		rec.ID = id
		return rec, pos + rawSize, nil
	case RefTypePeeled:
		if len(valBuf)-pos < 2*rawSize {
			return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "truncated peeled reference IDs"}
		}
		id, err := object.IDFromRawBytes(tr.meta.Format, valBuf[pos:pos+rawSize])
		if err != nil {
			return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: err.Error()}
		}
		peeled, err := object.IDFromRawBytes(tr.meta.Format, valBuf[pos+rawSize:pos+2*rawSize])
		if err != nil {
			return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: err.Error()}
		}
		rec.ID = id
		rec.PeeledID = peeled
		return rec, pos + 2*rawSize, nil
	case RefTypeSymbolic:
		tLen, tn, tErr := varint.Decode(valBuf[pos:])
		if tErr != nil || tLen == 0 || tLen > uint64(len(valBuf)-pos-tn) {
			return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt symbolic target length"}
		}
		pos += tn
		targetBytes := valBuf[pos : pos+int(tLen)]
		if bytes.IndexByte(targetBytes, 0) >= 0 {
			return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "NUL byte in symbolic target"}
		}
		rec.Target = string(targetBytes)
		return rec, pos + int(tLen), nil
	default:
		return RefRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "reserved reference record type"}
	}
}

func (tr *TableReader) validateSkippedRefValue(key []byte, recType uint8, valBuf []byte) (int, error) {
	if len(key) == 0 || bytes.IndexByte(key, 0) >= 0 {
		return 0, &reference.CorruptError{Location: "reftable", Detail: "empty or NUL-containing reference record key"}
	}
	delta, n, vErr := varint.Decode(valBuf)
	if vErr != nil {
		return 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt reference updateIndex delta"}
	}
	if delta > tr.meta.MaxUpdateIndex-tr.meta.MinUpdateIndex {
		return 0, &reference.CorruptError{Location: "reftable", Detail: "reference updateIndex outside header bounds"}
	}
	rawSize := tr.meta.Format.RawSize()
	pos := n
	switch RefRecordType(recType) {
	case RefTypeDelete:
		return pos, nil
	case RefTypeDirect:
		if len(valBuf)-pos < rawSize {
			return 0, &reference.CorruptError{Location: "reftable", Detail: "truncated direct reference ID"}
		}
		if !tr.meta.Format.Valid() {
			return 0, &reference.CorruptError{Location: "reftable", Detail: (&object.InvalidIDError{Format: tr.meta.Format}).Error()}
		}
		return pos + rawSize, nil
	case RefTypePeeled:
		if len(valBuf)-pos < 2*rawSize {
			return 0, &reference.CorruptError{Location: "reftable", Detail: "truncated peeled reference IDs"}
		}
		if !tr.meta.Format.Valid() {
			return 0, &reference.CorruptError{Location: "reftable", Detail: (&object.InvalidIDError{Format: tr.meta.Format}).Error()}
		}
		return pos + 2*rawSize, nil
	case RefTypeSymbolic:
		tLen, tn, tErr := varint.Decode(valBuf[pos:])
		if tErr != nil || tLen == 0 || tLen > uint64(len(valBuf)-pos-tn) {
			return 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt symbolic target length"}
		}
		pos += tn
		if bytes.IndexByte(valBuf[pos:pos+int(tLen)], 0) >= 0 {
			return 0, &reference.CorruptError{Location: "reftable", Detail: "NUL byte in symbolic target"}
		}
		return pos + int(tLen), nil
	default:
		return 0, &reference.CorruptError{Location: "reftable", Detail: "reserved reference record type"}
	}
}

// LookupRefRecord looks up exact reference key name in tr, returning (record, true, nil)
// if present (including RefTypeDelete records) or (_, false, nil) if absent.
func (tr *TableReader) LookupRefRecord(ctx context.Context, name string) (RefRecord, bool, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in LookupRefRecord is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return RefRecord{}, false, err
	}
	if !tr.meta.HasRefs || name == "" {
		return RefRecord{}, false, nil
	}
	var targetBuf [128]byte
	targetKey := append(targetBuf[:0], name...)

	if tr.meta.RefIndexOffset > 0 {
		leafOff, ok, err := tr.seekViaIndex(
			ctx,
			tr.meta.RefIndexOffset,
			tr.meta.RefIndexEnd,
			0,
			'r',
			targetKey,
		)
		if err != nil || !ok {
			return RefRecord{}, false, err
		}
		return tr.lookupRefInBlock(ctx, leafOff, targetKey)
	}

	off := uint64(0)
	for off < tr.meta.RefSectionEnd {
		pb, nextOff, err := tr.readUncompressedBlock(ctx, off, tr.meta.RefSectionEnd, 'r')
		if err != nil {
			return RefRecord{}, false, err
		}
		startRec, err := pb.seekOffset(targetKey)
		if err != nil {
			return RefRecord{}, false, err
		}
		var foundRec RefRecord
		found := false
		passed := false
		_, _, err = pb.walkFrom(startRec, nil, false, nil, func(key []byte, recType uint8, valBuf []byte) (int, bool, error) {
			cmp := bytes.Compare(key, targetKey)
			if cmp == 0 {
				rec, consumed, dErr := tr.decodeRefValue(key, recType, valBuf)
				if dErr != nil {
					return 0, false, dErr
				}
				foundRec = rec
				found = true
				return consumed, true, nil
			}
			consumed, dErr := tr.validateSkippedRefValue(key, recType, valBuf)
			if dErr != nil {
				return 0, false, dErr
			}
			if cmp > 0 {
				passed = true
				return consumed, true, nil
			}
			return consumed, false, nil
		})
		if err != nil {
			return RefRecord{}, false, err
		}
		if found {
			return foundRec, true, nil
		}
		if passed {
			return RefRecord{}, false, nil
		}
		off = nextOff
	}
	return RefRecord{}, false, nil
}

func (tr *TableReader) lookupRefInBlock(ctx context.Context, blockOff uint64, targetKey []byte) (RefRecord, bool, error) {
	pb, _, err := tr.readUncompressedBlock(ctx, blockOff, tr.meta.RefSectionEnd, 'r')
	if err != nil {
		return RefRecord{}, false, err
	}
	startRec, err := pb.seekOffset(targetKey)
	if err != nil {
		return RefRecord{}, false, err
	}
	var foundRec RefRecord
	found := false
	_, _, err = pb.walkFrom(startRec, nil, false, nil, func(key []byte, recType uint8, valBuf []byte) (int, bool, error) {
		cmp := bytes.Compare(key, targetKey)
		if cmp == 0 {
			rec, consumed, dErr := tr.decodeRefValue(key, recType, valBuf)
			if dErr != nil {
				return 0, false, dErr
			}
			foundRec = rec
			found = true
			return consumed, true, nil
		}
		consumed, dErr := tr.validateSkippedRefValue(key, recType, valBuf)
		if dErr != nil {
			return 0, false, dErr
		}
		if cmp > 0 {
			return consumed, true, nil
		}
		return consumed, false, nil
	})
	return foundRec, found, err
}

// ValidateAllSections walks and validates every block, padding region, index level,
// object record, reference record, and compressed log record in tr.
func (tr *TableReader) ValidateAllSections(ctx context.Context) error {
	if ctx == nil {
		panic("reftable: nil context.Context in ValidateAllSections is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	var refLeafKeys map[uint64][]byte
	if tr.meta.HasRefs {
		var firstRefIdxOff uint64
		var err error
		refLeafKeys, firstRefIdxOff, err = tr.validateRefLeaves(ctx)
		if err != nil {
			return err
		}
		if tr.meta.RefIndexOffset > 0 {
			if err := tr.validateIndexSection(ctx, firstRefIdxOff, tr.meta.RefIndexOffset, tr.meta.RefIndexEnd, refLeafKeys); err != nil {
				return err
			}
		}
	}

	if tr.meta.HasObjs {
		objLeafKeys, firstObjIdxOff, err := tr.validateObjLeaves(ctx, refLeafKeys)
		if err != nil {
			return err
		}
		if tr.meta.ObjIndexOffset > 0 {
			if err := tr.validateIndexSection(ctx, firstObjIdxOff, tr.meta.ObjIndexOffset, tr.meta.ObjIndexEnd, objLeafKeys); err != nil {
				return err
			}
		}
	}

	if tr.meta.HasLogs {
		logLeafKeys, firstLogIdxOff, err := tr.validateLogLeaves(ctx)
		if err != nil {
			return err
		}
		if tr.meta.LogIndexOffset > 0 {
			if err := tr.validateIndexSection(ctx, firstLogIdxOff, tr.meta.LogIndexOffset, tr.meta.LogIndexEnd, logLeafKeys); err != nil {
				return err
			}
		}
	}
	return nil
}

func (tr *TableReader) validateRefLeaves(ctx context.Context) (map[uint64][]byte, uint64, error) {
	leafKeys := make(map[uint64][]byte)
	off := uint64(0)
	var prevLastKey []byte
	for off < tr.meta.RefSectionEnd {
		if err := checkContext(ctx); err != nil {
			return nil, 0, err
		}
		if tr.meta.RefIndexOffset > 0 && off > 0 {
			bType, err := tr.peekBlockType(ctx, off)
			if err != nil {
				return nil, 0, err
			}
			if bType == 'i' {
				break
			}
		}
		pb, nextOff, err := tr.readUncompressedBlock(ctx, off, tr.meta.RefSectionEnd, 'r')
		if err != nil {
			return nil, 0, err
		}
		lastKey, _, err := pb.walkFrom(pb.headerOff+4, prevLastKey, true, nil, func(key []byte, recType uint8, valBuf []byte) (int, bool, error) {
			_, consumed, dErr := tr.decodeRefValue(key, recType, valBuf)
			return consumed, false, dErr
		})
		if err != nil {
			return nil, 0, err
		}
		leafKeys[off] = lastKey
		prevLastKey = append(prevLastKey[:0], lastKey...)
		off = nextOff
	}
	return leafKeys, off, nil
}

func (tr *TableReader) validateObjLeaves(ctx context.Context, refLeafKeys map[uint64][]byte) (map[uint64][]byte, uint64, error) {
	leafKeys := make(map[uint64][]byte)
	off := tr.meta.ObjOffset
	var prevLastKey []byte
	for off < tr.meta.ObjSectionEnd {
		if err := checkContext(ctx); err != nil {
			return nil, 0, err
		}
		if tr.meta.ObjIndexOffset > 0 && off > tr.meta.ObjOffset {
			bType, err := tr.peekBlockType(ctx, off)
			if err != nil {
				return nil, 0, err
			}
			if bType == 'i' {
				break
			}
		}
		pb, nextOff, err := tr.readUncompressedBlock(ctx, off, tr.meta.ObjSectionEnd, 'o')
		if err != nil {
			return nil, 0, err
		}
		lastKey, _, err := pb.walkFrom(pb.headerOff+4, prevLastKey, true, nil, func(key []byte, recType uint8, valBuf []byte) (int, bool, error) {
			if len(key) != tr.meta.ObjIDLen {
				return 0, false, &reference.CorruptError{Location: "reftable", Detail: "object record key length mismatch"}
			}
			positions, _, consumed, dErr := tr.decodeObjValue(recType, valBuf)
			if dErr != nil {
				return 0, false, dErr
			}
			for _, p := range positions {
				if _, ok := refLeafKeys[p]; !ok {
					return 0, false, &reference.CorruptError{Location: "reftable", Detail: "object record references non-block reference offset"}
				}
			}
			return consumed, false, nil
		})
		if err != nil {
			return nil, 0, err
		}
		leafKeys[off] = lastKey
		prevLastKey = append(prevLastKey[:0], lastKey...)
		off = nextOff
	}
	return leafKeys, off, nil
}

func (tr *TableReader) validateLogLeaves(ctx context.Context) (map[uint64][]byte, uint64, error) {
	leafKeys := make(map[uint64][]byte)
	off := tr.meta.LogOffset
	var prevLastKey []byte
	for off < tr.meta.LogSectionEnd {
		if err := checkContext(ctx); err != nil {
			return nil, 0, err
		}
		if tr.meta.LogIndexOffset > 0 && off > tr.meta.LogOffset {
			bType, err := tr.peekBlockType(ctx, off)
			if err != nil {
				return nil, 0, err
			}
			if bType == 'i' {
				break
			}
		}
		pb, nextOff, err := tr.readLogBlock(ctx, off, tr.meta.LogSectionEnd)
		if err != nil {
			return nil, 0, err
		}
		lastKey, _, err := pb.walkFrom(pb.headerOff+4, prevLastKey, true, nil, func(key []byte, recType uint8, valBuf []byte) (int, bool, error) {
			_, consumed, dErr := tr.decodeLogValue(key, recType, valBuf)
			return consumed, false, dErr
		})
		if err != nil {
			return nil, 0, err
		}
		leafKeys[off] = lastKey
		prevLastKey = append(prevLastKey[:0], lastKey...)
		off = nextOff
	}
	return leafKeys, off, nil
}

// validateIndexSection verifies every 'i' block in [firstIdxOff, idxEnd), enforces
// strictly increasing index keys within each level starting from [topIdxOff, idxEnd),
// and verifies index-record last-key agreement and full child coverage.
func (tr *TableReader) validateIndexSection(
	ctx context.Context,
	firstIdxOff, topIdxOff, idxEnd uint64,
	leafLastKeys map[uint64][]byte,
) error {
	if firstIdxOff > topIdxOff {
		return &reference.CorruptError{Location: "reftable", Detail: "leaf section overruns index offset"}
	}
	lowerBlocks := make(map[uint64]parsedBlock)
	off := firstIdxOff
	for off < topIdxOff {
		if err := checkContext(ctx); err != nil {
			return err
		}
		pb, nextOff, err := tr.readUncompressedBlock(ctx, off, topIdxOff, 'i')
		if err != nil {
			return err
		}
		lowerBlocks[off] = pb
		off = nextOff
	}
	if off != topIdxOff {
		return &reference.CorruptError{Location: "reftable", Detail: "lower index blocks do not align with footer index offset"}
	}

	topBlocks := make(map[uint64]parsedBlock)
	var topOffsets []uint64
	for off < idxEnd {
		if err := checkContext(ctx); err != nil {
			return err
		}
		pb, nextOff, err := tr.readUncompressedBlock(ctx, off, idxEnd, 'i')
		if err != nil {
			return err
		}
		topBlocks[off] = pb
		topOffsets = append(topOffsets, off)
		off = nextOff
	}
	if len(topOffsets) == 0 || topOffsets[0] != topIdxOff || off != idxEnd {
		return &reference.CorruptError{Location: "reftable", Detail: "footer index position does not align to an index block"}
	}

	type idxNode struct {
		off             uint64
		expectedLastKey []byte
	}
	level := make([]idxNode, len(topOffsets))
	for i, tOff := range topOffsets {
		level[i] = idxNode{off: tOff}
	}

	visitedLower := make(map[uint64]bool, len(lowerBlocks))
	visitedLeaves := make(map[uint64]bool, len(leafLastKeys))

	for depth := 0; len(level) > 0; depth++ {
		if depth >= maxIndexDepth {
			return &reference.CorruptError{Location: "reftable", Detail: "index tree exceeds maximum depth"}
		}
		var nextLevel []idxNode
		var levelPrevKey []byte
		childrenAreIdx := false
		childrenAreLeaf := false

		for _, node := range level {
			var pb parsedBlock
			var ok bool
			if depth == 0 {
				pb, ok = topBlocks[node.off]
			} else {
				pb, ok = lowerBlocks[node.off]
			}
			if !ok {
				return &reference.CorruptError{Location: "reftable", Detail: "index record references unknown index block"}
			}
			lastKey, _, err := pb.walkFrom(pb.headerOff+4, levelPrevKey, true, levelPrevKey[:0], func(key []byte, recType uint8, valBuf []byte) (int, bool, error) {
				if recType != 0 {
					return 0, false, &reference.CorruptError{Location: "reftable", Detail: "nonzero record type in index block"}
				}
				pos, n, vErr := varint.Decode(valBuf)
				if vErr != nil {
					return 0, false, &reference.CorruptError{Location: "reftable", Detail: "corrupt offset in index block"}
				}
				if _, isLower := lowerBlocks[pos]; isLower {
					if pos >= node.off || childrenAreLeaf || visitedLower[pos] {
						return 0, false, &reference.CorruptError{Location: "reftable", Detail: "mixed, duplicate, or upward index level pointer"}
					}
					visitedLower[pos] = true
					childrenAreIdx = true
					nextLevel = append(nextLevel, idxNode{off: pos, expectedLastKey: bytes.Clone(key)})
				} else if leafKey, isLeaf := leafLastKeys[pos]; isLeaf {
					if childrenAreIdx || visitedLeaves[pos] {
						return 0, false, &reference.CorruptError{Location: "reftable", Detail: "mixed or duplicate leaf index pointer"}
					}
					if !bytes.Equal(key, leafKey) {
						return 0, false, &reference.CorruptError{Location: "reftable", Detail: "index key does not match indexed leaf block last key"}
					}
					visitedLeaves[pos] = true
					childrenAreLeaf = true
				} else {
					return 0, false, &reference.CorruptError{Location: "reftable", Detail: "index pointer out of section"}
				}
				return n, false, nil
			})
			if err != nil {
				return err
			}
			if depth > 0 && !bytes.Equal(lastKey, node.expectedLastKey) {
				return &reference.CorruptError{Location: "reftable", Detail: "parent index key does not match child index block last key"}
			}
			levelPrevKey = lastKey
		}
		level = nextLevel
	}

	if len(visitedLower) != len(lowerBlocks) {
		return &reference.CorruptError{Location: "reftable", Detail: "unreferenced lower index block in section"}
	}
	if len(visitedLeaves) != len(leafLastKeys) {
		return &reference.CorruptError{Location: "reftable", Detail: "index does not cover all leaf blocks in section"}
	}
	return nil
}
