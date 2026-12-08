package pack

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
)

// BackingSlot locates a byte range written into a BackingStorage instance.
type BackingSlot struct{ Offset, Length uint64 }

// BackingStorage is caller-supplied scratch storage outside heap memory.
type BackingStorage interface {
	Put(data []byte) (BackingSlot, error)
	Get(slot BackingSlot) ([]byte, error)
	Reset() error
}

// RandomAccessStorage is a random-access scratch backing medium (satisfied by *os.File).
type RandomAccessStorage interface {
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
}

// FileBackingStorage implements BackingStorage over a caller-supplied RandomAccessStorage.
type FileBackingStorage struct {
	file   RandomAccessStorage
	offset int64
}

// NewFileBackingStorage wraps f as a BackingStorage.
func NewFileBackingStorage(f RandomAccessStorage) *FileBackingStorage {
	if f == nil {
		panic("pack: nil RandomAccessStorage in NewFileBackingStorage is misuse")
	}
	return &FileBackingStorage{file: f}
}

// Put appends data to the backing medium and returns its [BackingSlot].
func (b *FileBackingStorage) Put(data []byte) (BackingSlot, error) {
	n, err := b.file.WriteAt(data, b.offset)
	if err != nil {
		return BackingSlot{}, &object.StorageFailureError{Cause: err}
	}
	if n != len(data) {
		return BackingSlot{}, &object.StorageFailureError{Cause: io.ErrShortWrite}
	}
	b.offset += int64(n)
	return BackingSlot{Offset: uint64(b.offset - int64(n)), Length: uint64(n)}, nil
}

// Get reads the bytes previously stored at slot.
func (b *FileBackingStorage) Get(slot BackingSlot) ([]byte, error) {
	if slot.Length == 0 {
		return nil, nil
	}
	if slot.Length > uint64(math.MaxInt) || slot.Offset > uint64(math.MaxInt64) {
		return nil, &object.StorageFailureError{Cause: io.ErrUnexpectedEOF}
	}
	buf := make([]byte, int(slot.Length))
	n, err := b.file.ReadAt(buf, int64(slot.Offset))
	if n == len(buf) && (err == nil || errors.Is(err, io.EOF)) {
		return buf, nil
	}
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return nil, &object.StorageFailureError{Cause: cmp.Or(err, io.ErrUnexpectedEOF)}
}

// Reset rewinds the write cursor and truncates the backing medium to zero bytes.
func (b *FileBackingStorage) Reset() error {
	b.offset = 0
	if err := b.file.Truncate(0); err != nil {
		return &object.StorageFailureError{Cause: err}
	}
	return nil
}

// BaseAdmitter decides whether an external ref-delta base ID may be read from the base source.
type BaseAdmitter interface {
	AdmitBase(ctx context.Context, baseID object.ID) (bool, error)
}

// BaseAdmitterFunc adapts an ordinary function to BaseAdmitter.
type BaseAdmitterFunc func(ctx context.Context, baseID object.ID) (bool, error)

// AdmitBase implements BaseAdmitter.
func (f BaseAdmitterFunc) AdmitBase(ctx context.Context, baseID object.ID) (bool, error) {
	if ctx == nil {
		panic("pack: nil context.Context in AdmitBase is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, nil
	}
	return f(ctx, baseID)
}

// IngestOptions configures streaming pack receipt ([Ingest]).
//
// Zero-value resource limits leave those limits unbounded; use
// [DefaultIngestOptions] for a 500-link delta chain depth limit.
type IngestOptions struct {
	Store                                                                                          object.Persister
	BaseSource                                                                                     object.Reader
	AllowThin, RecordEntries, FixThin                                                              bool
	ExternalBaseAdmission                                                                          BaseAdmitter
	Policy                                                                                         object.Validator
	MaxInputBytes, MaxWholeObjectBytes, MaxDeltaResultBytes, MaxDeltaChainDepth, MaxWorkspaceBytes uint64
	Backing                                                                                        BackingStorage
	FixedThinDest                                                                                  RandomAccessStorage
}

// DefaultIngestOptions returns [IngestOptions] with a 500-link maximum delta chain depth.
func DefaultIngestOptions() IngestOptions {
	return IngestOptions{
		MaxDeltaChainDepth: 500,
	}
}

// ReceivedEntry describes one pack entry decoded and resolved by Ingest.
type ReceivedEntry struct {
	Index, CRC32                               uint32
	Offset, EncodedBytes, Size, BaseOffset     uint64
	WireType                                   WireEntryType
	ID, BaseID                                 object.ID
	Kind                                       object.Kind
	HeaderBytes, BaseRefBytes, CompressedBytes []byte
}

// IngestResult reports the outcome of a successful pack receipt.
type IngestResult struct {
	Version         uint32
	Entries         []ReceivedEntry
	ExternalBaseIDs []object.ID
	ConsumedBytes   uint64
	PackChecksum    object.ID
	FixedThinPack   []byte
	FixedThinSize   uint64
}

const packInputChunkBytes = 32 * 1024

type packInputReader struct {
	ctx           context.Context
	r             io.Reader
	rs            io.ReadSeeker
	br            io.ByteReader
	hasher        *object.RawHasher
	hashActive    bool
	fixedDest     RandomAccessStorage
	inputLimit    uint64
	bytesConsumed uint64
	rawRead       uint64
	buf           []byte
	bufPos        int
	bufLen        int
	pendingErr    error
	destBuf       []byte
	destOff       uint64
	destLen       int
	hashBuf       [4096]byte
	hashLen       int
	one           [1]byte
}

func newPackInputReader(ctx context.Context, r io.Reader, hasher *object.RawHasher, inputLimit uint64, fixedDest RandomAccessStorage) *packInputReader {
	pr := &packInputReader{
		ctx:        ctx,
		r:          r,
		hasher:     hasher,
		hashActive: true,
		fixedDest:  fixedDest,
		inputLimit: inputLimit,
	}
	if rs, ok := r.(io.ReadSeeker); ok {
		if _, err := rs.Seek(0, io.SeekCurrent); err == nil {
			pr.rs = rs
			pr.buf = make([]byte, packInputChunkBytes)
		}
	}
	if pr.rs == nil {
		if br, ok := r.(io.ByteReader); ok {
			pr.br = br
		}
	}
	if fixedDest != nil {
		pr.destBuf = make([]byte, packInputChunkBytes)
	}
	return pr
}

func (pr *packInputReader) maxReadAllowance(alreadyRead uint64) uint64 {
	if pr.inputLimit == 0 || pr.inputLimit == math.MaxUint64 {
		return math.MaxUint64 - alreadyRead
	}
	limitPlusOne := pr.inputLimit + 1
	if alreadyRead >= limitPlusOne {
		return 0
	}
	return limitPlusOne - alreadyRead
}

func writeRandomAccessAt(dst RandomAccessStorage, data []byte, off uint64) error {
	if len(data) == 0 {
		return nil
	}
	if off > uint64(math.MaxInt64) || uint64(len(data)) > uint64(math.MaxInt64)-off {
		return &object.StorageFailureError{Cause: errors.New("random-access write offset overflows int64")}
	}
	n, err := dst.WriteAt(data, int64(off))
	if err != nil {
		return &object.StorageFailureError{Cause: err}
	}
	if n != len(data) {
		return &object.StorageFailureError{Cause: io.ErrShortWrite}
	}
	return nil
}

func (pr *packInputReader) flushHasher() {
	if pr.hashLen > 0 && pr.hasher != nil {
		_, _ = pr.hasher.Write(pr.hashBuf[:pr.hashLen])
		pr.hashLen = 0
	}
}

func (pr *packInputReader) flushDest() error {
	if pr.fixedDest == nil || pr.destLen == 0 {
		return nil
	}
	if err := writeRandomAccessAt(pr.fixedDest, pr.destBuf[:pr.destLen], pr.destOff); err != nil {
		return err
	}
	pr.destOff += uint64(pr.destLen)
	pr.destLen = 0
	return nil
}

func (pr *packInputReader) appendDestByte(b byte) error {
	pr.destBuf[pr.destLen] = b
	pr.destLen++
	if pr.destLen == len(pr.destBuf) {
		return pr.flushDest()
	}
	return nil
}

func (pr *packInputReader) appendDest(p []byte) error {
	for len(p) > 0 {
		space := len(pr.destBuf) - pr.destLen
		n := copy(pr.destBuf[pr.destLen:], p[:min(len(p), space)])
		pr.destLen += n
		p = p[n:]
		if pr.destLen == len(pr.destBuf) {
			if err := pr.flushDest(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (pr *packInputReader) rewind() error {
	if pr.rs == nil {
		return nil
	}
	unread := pr.bufLen - pr.bufPos
	if unread <= 0 {
		return nil
	}
	_, err := pr.rs.Seek(-int64(unread), io.SeekCurrent)
	pr.bufPos = pr.bufLen
	return err
}

func (pr *packInputReader) refill() error {
	if pr.pendingErr != nil {
		err := pr.pendingErr
		pr.pendingErr = nil
		return err
	}
	allowance := pr.maxReadAllowance(pr.rawRead)
	if allowance == 0 {
		return io.EOF
	}
	toRead := int(min(uint64(len(pr.buf)), allowance))
	for zeroReads := 0; ; {
		n, err := pr.r.Read(pr.buf[:toRead])
		if n > 0 {
			pr.rawRead += uint64(n)
			pr.bufPos = 0
			pr.bufLen = n
			if err != nil {
				pr.pendingErr = err
			}
			return nil
		}
		if err != nil {
			return err
		}
		if err := checkContext(pr.ctx); err != nil {
			return err
		}
		if zeroReads++; zeroReads >= 100 {
			return io.ErrNoProgress
		}
	}
}

func (pr *packInputReader) ReadByte() (byte, error) {
	if (pr.bytesConsumed & 0x3ff) == 0 {
		if err := checkContext(pr.ctx); err != nil {
			return 0, err
		}
	}
	var b byte
	switch {
	case pr.rs != nil:
		if pr.bufPos >= pr.bufLen {
			if err := pr.refill(); err != nil {
				return 0, err
			}
		}
		b = pr.buf[pr.bufPos]
		pr.bufPos++
	case pr.br != nil:
		var err error
		b, err = pr.br.ReadByte()
		if err != nil {
			return 0, err
		}
		pr.rawRead++
	default:
		for zeroReads := 0; ; {
			n, err := pr.r.Read(pr.one[:])
			if n > 0 {
				b = pr.one[0]
				pr.rawRead++
				break
			}
			if err != nil {
				return 0, err
			}
			if err := checkContext(pr.ctx); err != nil {
				return 0, err
			}
			if zeroReads++; zeroReads >= 100 {
				return 0, io.ErrNoProgress
			}
		}
	}
	pr.bytesConsumed++
	if pr.inputLimit > 0 && pr.bytesConsumed > pr.inputLimit {
		return 0, &LimitExceededError{Kind: LimitInputBytes, Limit: pr.inputLimit, Observed: pr.bytesConsumed}
	}
	if pr.hashActive && pr.hasher != nil {
		pr.hashBuf[pr.hashLen] = b
		pr.hashLen++
		if pr.hashLen == len(pr.hashBuf) {
			pr.flushHasher()
		}
	}
	if pr.fixedDest != nil {
		if err := pr.appendDestByte(b); err != nil {
			return 0, err
		}
	}
	return b, nil
}

func (pr *packInputReader) readExact(n int, offset uint64, eofReason string) ([]byte, error) {
	if err := checkContext(pr.ctx); err != nil {
		return nil, err
	}
	out := make([]byte, n)
	if n == 0 {
		return out, nil
	}
	if pr.rs != nil {
		got := 0
		for got < n {
			if got > 0 {
				if err := checkContext(pr.ctx); err != nil {
					return out[:got], err
				}
			}
			if pr.bufPos >= pr.bufLen {
				if err := pr.refill(); err != nil {
					if errors.Is(err, io.EOF) {
						return out[:got], &InvalidError{Offset: offset + uint64(got), Reason: eofReason}
					}
					return out[:got], err
				}
			}
			take := min(n-got, pr.bufLen-pr.bufPos)
			if pr.inputLimit > 0 {
				take = int(min(uint64(take), pr.maxReadAllowance(pr.bytesConsumed)))
			}
			chunk := pr.buf[pr.bufPos : pr.bufPos+take]
			copy(out[got:got+take], chunk)
			pr.bufPos += take
			got += take
			pr.bytesConsumed += uint64(take)
			if pr.inputLimit > 0 && pr.bytesConsumed > pr.inputLimit {
				return out[:got], &LimitExceededError{Kind: LimitInputBytes, Limit: pr.inputLimit, Observed: pr.bytesConsumed}
			}
			if pr.hashActive && pr.hasher != nil {
				pr.flushHasher()
				_, _ = pr.hasher.Write(chunk)
			}
			if pr.fixedDest != nil {
				if err := pr.appendDest(chunk); err != nil {
					return out[:got], err
				}
			}
		}
		return out, nil
	}
	got := 0
	zeroReads := 0
	for got < n {
		if got > 0 {
			if err := checkContext(pr.ctx); err != nil {
				return out[:got], err
			}
		}
		step := n - got
		if pr.inputLimit > 0 {
			step = int(min(uint64(step), pr.maxReadAllowance(pr.bytesConsumed)))
		}
		nr, rErr := pr.r.Read(out[got : got+step])
		if nr > 0 {
			zeroReads = 0
			chunk := out[got : got+nr]
			pr.rawRead += uint64(nr)
			pr.bytesConsumed += uint64(nr)
			got += nr
			if pr.inputLimit > 0 && pr.bytesConsumed > pr.inputLimit {
				return out[:got], &LimitExceededError{Kind: LimitInputBytes, Limit: pr.inputLimit, Observed: pr.bytesConsumed}
			}
			if pr.hashActive && pr.hasher != nil {
				pr.flushHasher()
				_, _ = pr.hasher.Write(chunk)
			}
			if pr.fixedDest != nil {
				if err := pr.appendDest(chunk); err != nil {
					return out[:got], err
				}
			}
		}
		if rErr != nil {
			if got == n && errors.Is(rErr, io.EOF) {
				break
			}
			if errors.Is(rErr, io.EOF) {
				return out[:got], &InvalidError{Offset: offset + uint64(got), Reason: eofReason}
			}
			return out[:got], rErr
		}
		if nr == 0 {
			if err := checkContext(pr.ctx); err != nil {
				return out[:got], err
			}
			if zeroReads++; zeroReads >= 100 {
				return out[:got], io.ErrNoProgress
			}
		}
	}
	return out, nil
}

func openPackInput(ctx context.Context, r io.Reader, format object.Format, inputLimit uint64, fixedDest RandomAccessStorage) (*packInputReader, *object.RawHasher, uint32, uint32, error) {
	rawHasher, _ := object.NewRawHasher(format)
	pr := newPackInputReader(ctx, r, rawHasher, inputLimit, fixedDest)
	hdrBytes, err := readWireBytes(pr, 0, HeaderSize, "truncated 12-byte pack header")
	if err != nil {
		return pr, rawHasher, 0, 0, err
	}
	version, entryCount, err := DecodeHeader(hdrBytes)
	return pr, rawHasher, version, entryCount, err
}

type externalBaseRecord struct {
	id   object.ID
	kind object.Kind
	data []byte
}

func fetchExternalBase(ctx context.Context, baseID object.ID, baseSrc object.Reader, disallowExt bool, extAdmission BaseAdmitter) (externalBaseRecord, bool, error) {
	if disallowExt {
		return externalBaseRecord{}, true, &BaseRefusedError{BaseID: baseID, Reason: "external delta bases are disallowed"}
	}
	if fn, ok := extAdmission.(BaseAdmitterFunc); ok && fn == nil {
		extAdmission = nil
	}
	if extAdmission != nil {
		if admitted, admErr := extAdmission.AdmitBase(ctx, baseID); admErr != nil {
			return externalBaseRecord{}, true, classifyBaseAdmissionError(baseID, admErr)
		} else if !admitted {
			return externalBaseRecord{}, true, &BaseRefusedError{BaseID: baseID, Reason: "external delta base denied by admission"}
		}
	}
	if baseID.IsNull() || baseSrc == nil {
		return externalBaseRecord{}, false, &UnresolvedBaseError{BaseID: baseID, Reason: "unresolved external ref-delta base"}
	}
	baseObj, err := object.NewVerifyingReader(baseSrc).Object(ctx, baseID)
	var baseData []byte
	if err == nil {
		baseData, err = object.ReadAll(ctx, baseObj)
	}
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			err = &UnresolvedBaseError{BaseID: baseID, Reason: "external delta base not found in base source"}
		}
		return externalBaseRecord{}, false, err
	}
	return externalBaseRecord{id: baseID, kind: baseObj.Kind(), data: baseData}, false, nil
}

func verifyStreamTrailer(pr *packInputReader, rawHasher *object.RawHasher, format object.Format) (object.ID, error) {
	pr.flushHasher()
	computedSum, sumErr := rawHasher.SumID()
	pr.hashActive = false
	trailerBytes, tErr := readWireBytes(pr, pr.bytesConsumed, format.RawSize(), "truncated pack trailer checksum")
	if err := cmp.Or(sumErr, tErr); err != nil {
		return object.ID{}, err
	}
	if trailerID, idErr := object.IDFromRawBytes(format, trailerBytes); idErr != nil || trailerID != computedSum {
		return object.ID{}, &InvalidError{Offset: pr.bytesConsumed - uint64(format.RawSize()), Reason: "pack trailer checksum mismatch"}
	}
	return computedSum, nil
}

type crcByteReader struct {
	br  io.ByteReader
	crc uint32
	one [1]byte
}

func (c *crcByteReader) ReadByte() (byte, error) {
	b, err := c.br.ReadByte()
	if err == nil {
		c.one[0] = b
		c.crc = crc32.Update(c.crc, crc32.IEEETable, c.one[:])
	}
	return b, err
}

type decodedStreamFrame struct {
	entryOffset, payloadOffset, uncompSize, baseOffset uint64
	crc32                                              uint32
	wType                                              WireEntryType
	baseID                                             object.ID
	hdrRaw, baseRefRaw, inflated, compRaw              []byte
}

func readStreamEntry(pr *packInputReader, format object.Format, wholeLimit, deltaLimit uint64, recordComp, computeCRC bool, offsetToIdx map[uint64]uint32) (decodedStreamFrame, error) {
	f := decodedStreamFrame{entryOffset: pr.bytesConsumed}
	var hErr error
	if f.wType, f.uncompSize, f.hdrRaw, hErr = DecodeEntryHeader(pr, f.entryOffset); hErr != nil {
		return f, hErr
	}
	switch f.wType {
	case EntryOFSDelta:
		f.baseOffset, _, f.baseRefRaw, hErr = DecodeOFSDeltaOffset(pr, f.entryOffset, uint64(len(f.hdrRaw)))
		if hErr == nil && offsetToIdx != nil {
			if _, ok := offsetToIdx[f.baseOffset]; !ok {
				hErr = &InvalidError{Offset: f.entryOffset, Reason: fmt.Sprintf("ofs-delta target offset %d does not match an earlier entry", f.baseOffset)}
			}
		}
	case EntryRefDelta:
		f.baseID, f.baseRefRaw, hErr = DecodeRefDeltaBase(pr, format, f.entryOffset+uint64(len(f.hdrRaw)))
	default:
		if wholeLimit > 0 && f.uncompSize > wholeLimit {
			hErr = &LimitExceededError{Kind: LimitWholeObjectBytes, Limit: wholeLimit, Observed: f.uncompSize}
		}
	}
	if hErr != nil {
		return f, hErr
	}
	f.payloadOffset = pr.bytesConsumed
	if computeCRC && !recordComp {
		crc := crc32.Update(0, crc32.IEEETable, f.hdrRaw)
		crc = crc32.Update(crc, crc32.IEEETable, f.baseRefRaw)
		cbr := &crcByteReader{br: pr, crc: crc}
		if f.inflated, _, hErr = InflateZlibEntry(cbr, f.payloadOffset, f.uncompSize, 0, LimitWholeObjectBytes, false); hErr != nil {
			return f, hErr
		}
		f.crc32 = cbr.crc
	} else {
		if f.inflated, f.compRaw, hErr = InflateZlibEntry(pr, f.payloadOffset, f.uncompSize, 0, LimitWholeObjectBytes, recordComp); hErr != nil {
			return f, hErr
		}
		if computeCRC {
			f.crc32 = ComputeEntryCRC32(f.hdrRaw, f.baseRefRaw, f.compRaw)
		}
	}
	if f.wType.IsDelta() {
		_, resSize, _, dErr := delta.InspectSizes(f.inflated, f.payloadOffset)
		if dErr != nil {
			return f, translateDeltaError(dErr)
		}
		if deltaLimit > 0 && resSize > deltaLimit {
			return f, &LimitExceededError{Kind: LimitDeltaResultBytes, Limit: deltaLimit, Observed: resSize}
		}
	}
	return f, nil
}

func resolvePackFormat(format object.Format, store object.Persister, checkMatch bool) (object.Format, error) {
	formatter, hasFormatter := object.UnwrapAs[object.Formatter](store)
	if format == object.FormatUnset && hasFormatter {
		format = formatter.Format()
	}
	if !format.Valid() {
		return format, &object.InvalidIDError{Format: format}
	}
	if checkMatch && hasFormatter && formatter.Format() != format {
		return format, &object.FormatMismatchError{Expected: formatter.Format(), Actual: format}
	}
	return format, nil
}

func resolveBaseSource(explicit object.Reader, store object.Persister) object.Reader {
	if explicit != nil {
		return explicit
	}
	if r, ok := object.UnwrapAs[object.Reader](store); ok {
		return r
	}
	return nil
}

func hashBytesObject(ctx context.Context, format object.Format, kind object.Kind, data []byte) (object.ID, error) {
	return object.HashObject(ctx, format, kind, int64(len(data)), bytes.NewReader(data))
}

type backingSlotContent struct {
	backing BackingStorage
	slot    BackingSlot
	id      object.ID
}

func (c *backingSlotContent) Size(ctx context.Context) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	return c.slot.Length, nil
}

func (c *backingSlotContent) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	data, err := c.backing.Get(c.slot)
	if err != nil {
		return nil, object.AttachSourceErrorID(c.id, err)
	}
	return object.NewCheckedContentStream(ctx, c.id, c.slot.Length, io.NopCloser(bytes.NewReader(data))), nil
}

func checkObjectCollision(id object.ID, expectedKind, actualKind object.Kind, expectedData, actualData []byte) error {
	if expectedKind != actualKind || !bytes.Equal(expectedData, actualData) {
		return &object.IDCollisionError{ID: id, ExpectedKind: expectedKind, ActualKind: actualKind}
	}
	return nil
}

// Ingest receives a pack stream in format from r, verifies its wire framing,
// decompresses entries, resolves deltas in O(N) via a reverse-adjacency
// worklist, validates objects under opts.Policy, verifies the trailer checksum,
// and atomically persists all represented objects into opts.Store.
func Ingest(ctx context.Context, format object.Format, r io.Reader, opts IngestOptions) (*IngestResult, error) {
	format, err := resolvePackFormat(format, opts.Store, true)
	if err := cmp.Or(err, checkContext(ctx)); err != nil {
		return nil, err
	}
	if r == nil {
		panic("pack: nil io.Reader in Ingest is misuse")
	}
	if opts.Backing != nil {
		defer func() { _ = opts.Backing.Reset() }()
	}

	deltaLimit := cmp.Or(opts.MaxDeltaResultBytes, opts.MaxWholeObjectBytes)
	pr, rawHasher, version, entryCount, err := openPackInput(ctx, r, format, opts.MaxInputBytes, opts.FixedThinDest)
	defer func() { _ = pr.rewind() }()
	if err != nil {
		return nil, err
	}

	var currentCharged uint64
	type rawEntryState struct {
		ReceivedEntry
		uncompSize, depth   uint64
		resolved, inBacking bool
		memPayload          []byte
		backingSlot         BackingSlot
	}
	storePayload := func(st *rawEntryState, data []byte) error {
		if !st.inBacking {
			currentCharged -= min(currentCharged, uint64(len(st.memPayload)))
		}
		payloadBytes := uint64(len(data))
		if (opts.MaxWorkspaceBytes > 0 && currentCharged+payloadBytes > opts.MaxWorkspaceBytes) || (opts.Backing != nil && opts.MaxWorkspaceBytes == 0) {
			if opts.Backing == nil {
				return &LimitExceededError{Kind: LimitWorkspaceBytes, Limit: opts.MaxWorkspaceBytes, Observed: currentCharged + payloadBytes}
			}
			slot, pErr := opts.Backing.Put(data)
			st.backingSlot, st.inBacking, st.memPayload = slot, true, nil
			return pErr
		}
		currentCharged, st.memPayload, st.inBacking = currentCharged+payloadBytes, data, false
		return nil
	}
	loadPayload := func(st *rawEntryState) ([]byte, error) {
		if st.inBacking {
			return opts.Backing.Get(st.backingSlot)
		}
		return st.memPayload, nil
	}
	entryContent := func(st *rawEntryState) object.Content {
		if st.inBacking {
			return &backingSlotContent{backing: opts.Backing, slot: st.backingSlot, id: st.ID}
		}
		return object.NewBytesContent(st.memPayload)
	}

	entries := make([]rawEntryState, entryCount)
	offsetToIdx, resolvedByID := make(map[uint64]uint32, entryCount), make(map[object.ID]uint32, entryCount)
	childrenByEntry := make(map[uint32][]uint32)
	refWaitersByID := make(map[object.ID][]uint32)
	seenRefBase := make(map[object.ID]bool)
	var refBaseCandidates []object.ID
	var readyQueue []uint32

	setResolved := func(st *rawEntryState, idx uint32, kind object.Kind, data []byte, depth uint64) error {
		id, hErr := hashBytesObject(ctx, format, kind, data)
		if hErr != nil {
			return hErr
		}
		st.resolved, st.Kind, st.ID, st.Size, st.depth = true, kind, id, uint64(len(data)), depth
		if _, exists := resolvedByID[id]; !exists {
			resolvedByID[id] = idx
		}
		return storePayload(st, data)
	}

	needRawFrame := opts.RecordEntries || (opts.FixThin && opts.FixedThinDest == nil)
	unresolvedCount := 0
	for i := range entryCount {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		f, fErr := readStreamEntry(pr, format, opts.MaxWholeObjectBytes, deltaLimit, needRawFrame, true, offsetToIdx)
		if fErr != nil {
			return nil, fErr
		}
		st := rawEntryState{
			ReceivedEntry: ReceivedEntry{
				Index: i, Offset: f.entryOffset, EncodedBytes: pr.bytesConsumed - f.entryOffset,
				WireType: f.wType, CRC32: f.crc32,
				BaseOffset: f.baseOffset, BaseID: f.baseID,
			},
			uncompSize: f.uncompSize,
		}
		if needRawFrame {
			st.HeaderBytes, st.BaseRefBytes, st.CompressedBytes = f.hdrRaw, f.baseRefRaw, f.compRaw
		}
		if !f.wType.IsDelta() {
			kind, _ := f.wType.ObjectKind()
			if err := setResolved(&st, i, kind, f.inflated, 0); err != nil {
				return nil, err
			}
			if waiters := refWaitersByID[st.ID]; len(waiters) > 0 {
				readyQueue = append(readyQueue, waiters...)
				delete(refWaitersByID, st.ID)
			}
		} else {
			unresolvedCount++
			if err := storePayload(&st, f.inflated); err != nil {
				return nil, err
			}
			if f.wType == EntryOFSDelta {
				bIdx := offsetToIdx[f.baseOffset]
				if entries[bIdx].resolved {
					readyQueue = append(readyQueue, i)
				} else {
					childrenByEntry[bIdx] = append(childrenByEntry[bIdx], i)
				}
			} else {
				if !seenRefBase[f.baseID] {
					seenRefBase[f.baseID] = true
					refBaseCandidates = append(refBaseCandidates, f.baseID)
				}
				if _, ok := resolvedByID[f.baseID]; ok {
					readyQueue = append(readyQueue, i)
				} else {
					refWaitersByID[f.baseID] = append(refWaitersByID[f.baseID], i)
				}
			}
		}
		entries[i], offsetToIdx[f.entryOffset] = st, i
	}

	computedPackSum, err := verifyStreamTrailer(pr, rawHasher, format)
	if err != nil {
		return nil, err
	}
	if err := pr.flushDest(); err != nil {
		return nil, err
	}
	if err := pr.rewind(); err != nil {
		return nil, &object.StorageFailureError{Cause: err}
	}

	externalBases := make(map[object.ID]externalBaseRecord)
	var externalBaseOrder []object.ID
	baseSrc := resolveBaseSource(opts.BaseSource, opts.Store)

	drainReady := func() error {
		for len(readyQueue) > 0 {
			if (len(readyQueue) & 0xff) == 0 {
				if err := checkContext(ctx); err != nil {
					return err
				}
			}
			idx := readyQueue[0]
			readyQueue = readyQueue[1:]
			st := &entries[idx]
			if st.resolved {
				continue
			}
			var (
				baseKind  object.Kind
				baseData  []byte
				baseDepth uint64
				hasBase   bool
			)
			if st.WireType == EntryOFSDelta {
				b := &entries[offsetToIdx[st.BaseOffset]]
				if b.resolved {
					var lErr error
					if baseData, lErr = loadPayload(b); lErr != nil {
						return lErr
					}
					baseKind, baseDepth, st.BaseID, hasBase = b.Kind, b.depth, b.ID, true
				}
			} else if bIdx, inPack := resolvedByID[st.BaseID]; inPack {
				b := &entries[bIdx]
				var lErr error
				if baseData, lErr = loadPayload(b); lErr != nil {
					return lErr
				}
				baseKind, baseDepth, hasBase = b.Kind, b.depth, true
			} else if ext, ok := externalBases[st.BaseID]; ok {
				baseKind, baseData, hasBase = ext.kind, ext.data, true
			}
			if !hasBase {
				continue
			}
			if opts.MaxDeltaChainDepth > 0 && baseDepth+1 > opts.MaxDeltaChainDepth {
				return &LimitExceededError{Kind: LimitDeltaChainDepth, Limit: opts.MaxDeltaChainDepth, Observed: baseDepth + 1}
			}
			deltaProg, dErr := loadPayload(st)
			var resBytes []byte
			if dErr == nil {
				resBytes, dErr = delta.Apply(baseData, deltaProg, st.Offset, deltaLimit)
				dErr = translateDeltaError(dErr)
			}
			if dErr == nil {
				dErr = setResolved(st, idx, baseKind, resBytes, baseDepth+1)
			}
			if dErr != nil {
				return dErr
			}
			unresolvedCount--
			if kids := childrenByEntry[idx]; len(kids) > 0 {
				readyQueue = append(readyQueue, kids...)
				delete(childrenByEntry, idx)
			}
			if waiters := refWaitersByID[st.ID]; len(waiters) > 0 {
				readyQueue = append(readyQueue, waiters...)
				delete(refWaitersByID, st.ID)
			}
		}
		return nil
	}

	if err := drainReady(); err != nil {
		return nil, err
	}
	if unresolvedCount > 0 {
		var firstExtErr error
		for _, baseID := range refBaseCandidates {
			if unresolvedCount == 0 {
				break
			}
			if err := checkContext(ctx); err != nil {
				return nil, err
			}
			waiters := refWaitersByID[baseID]
			hasPending := false
			for _, wIdx := range waiters {
				if !entries[wIdx].resolved {
					hasPending = true
					break
				}
			}
			if !hasPending {
				continue
			}
			rec, _, fErr := fetchExternalBase(ctx, baseID, baseSrc, !opts.AllowThin, opts.ExternalBaseAdmission)
			if isContextErr(fErr) {
				return nil, fErr
			} else if fErr != nil {
				firstExtErr = cmp.Or(firstExtErr, fErr)
				continue
			}
			externalBases[baseID] = rec
			externalBaseOrder = append(externalBaseOrder, baseID)
			readyQueue = append(readyQueue, waiters...)
			delete(refWaitersByID, baseID)
			if err := drainReady(); err != nil {
				return nil, err
			}
		}
		if unresolvedCount > 0 {
			return nil, cmp.Or[error](firstExtErr, &InvalidError{Reason: "unresolvable delta dependency cycle in pack"})
		}
	}

	seenInPack := make(map[object.ID]uint32, entryCount)
	outEntries := make([]ReceivedEntry, entryCount)
	var leafObjs []object.Object
	storeChecker, hasStoreChecker := object.UnwrapAs[object.Checker](opts.Store)
	storeReader, hasStoreReader := object.UnwrapAs[object.Reader](opts.Store)
	for i := range entries {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		st := &entries[i]
		outEntries[i] = st.ReceivedEntry
		lazyObj, vErr := object.NewLazyObject(st.ID, st.Kind, entryContent(st), nil)
		if vErr == nil && opts.Policy != nil {
			vErr = opts.Policy.ValidateObject(ctx, lazyObj)
		}
		if vErr != nil {
			return nil, vErr
		}
		if prevIdx, dup := seenInPack[st.ID]; dup {
			data, lErr := loadPayload(st)
			prevData, pErr := loadPayload(&entries[prevIdx])
			if err := cmp.Or(lErr, pErr, checkObjectCollision(st.ID, entries[prevIdx].Kind, st.Kind, prevData, data)); err != nil {
				return nil, err
			}
			continue
		}
		seenInPack[st.ID] = uint32(i)
		if opts.Store != nil {
			if hasStoreChecker && hasStoreReader {
				if has, hErr := storeChecker.Has(ctx, st.ID); hErr != nil {
					return nil, hErr
				} else if has {
					data, lErr := loadPayload(st)
					if lErr != nil {
						return nil, lErr
					}
					heldObj, oErr := storeReader.Object(ctx, st.ID)
					var heldData []byte
					if oErr == nil {
						heldData, oErr = object.ReadAll(ctx, heldObj)
					}
					if oErr != nil {
						return nil, oErr
					}
					if err := checkObjectCollision(st.ID, heldObj.Kind(), st.Kind, heldData, data); err != nil {
						return nil, err
					}
				}
			}
			leafObjs = append(leafObjs, lazyObj)
		}
	}
	if opts.Store != nil && len(leafObjs) > 0 {
		if err := opts.Store.Persist(ctx, leafObjs...); err != nil {
			return nil, err
		}
	}

	var fixedThinBytes []byte
	var fixedThinSize uint64
	if opts.FixThin {
		var fErr error
		if opts.FixedThinDest != nil {
			if outEntries, computedPackSum, fixedThinSize, fErr = completeFixedThinDest(
				ctx,
				opts.FixedThinDest,
				format,
				version,
				pr.bytesConsumed,
				outEntries,
				externalBaseOrder,
				externalBases,
				opts.RecordEntries,
				computedPackSum,
			); fErr != nil {
				return nil, fErr
			}
		} else {
			if fixedThinBytes, outEntries, computedPackSum, fErr = buildFixedThinPack(format, version, outEntries, externalBaseOrder, externalBases); fErr != nil {
				return nil, fErr
			}
			fixedThinSize = uint64(len(fixedThinBytes))
		}
	} else if opts.FixedThinDest != nil {
		if pr.bytesConsumed > uint64(math.MaxInt64) {
			return nil, &object.StorageFailureError{Cause: errors.New("ingested pack size overflows int64")}
		}
		if err := opts.FixedThinDest.Truncate(int64(pr.bytesConsumed)); err != nil {
			return nil, &object.StorageFailureError{Cause: err}
		}
	}
	return &IngestResult{
		Version: version, Entries: outEntries, ExternalBaseIDs: externalBaseOrder,
		ConsumedBytes: pr.bytesConsumed, PackChecksum: computedPackSum,
		FixedThinPack: fixedThinBytes, FixedThinSize: fixedThinSize,
	}, nil
}

func completeFixedThinDest(
	ctx context.Context,
	dst RandomAccessStorage,
	format object.Format,
	version uint32,
	consumedBytes uint64,
	entries []ReceivedEntry,
	extOrder []object.ID,
	extMap map[object.ID]externalBaseRecord,
	recordEntries bool,
	origPackSum object.ID,
) ([]ReceivedEntry, object.ID, uint64, error) {
	totalCount64 := uint64(len(entries)) + uint64(len(extOrder))
	if totalCount64 > math.MaxUint32 {
		return nil, object.ID{}, 0, &WritingOverflowError{
			Count:  totalCount64,
			Limit:  math.MaxUint32,
			Reason: "self-contained pack object count exceeds 2^32 - 1",
		}
	}
	if len(extOrder) == 0 {
		if consumedBytes > uint64(math.MaxInt64) {
			return nil, object.ID{}, 0, &object.StorageFailureError{Cause: errors.New("completed pack size overflows int64")}
		}
		if err := dst.Truncate(int64(consumedBytes)); err != nil {
			return nil, object.ID{}, 0, &object.StorageFailureError{Cause: err}
		}
		return entries, origPackSum, consumedBytes, nil
	}
	hdr, err := EncodeHeader(version, uint32(totalCount64))
	if err != nil {
		return nil, object.ID{}, 0, err
	}
	if err := writeRandomAccessAt(dst, hdr[:], 0); err != nil {
		return nil, object.ID{}, 0, err
	}
	rawSize := uint64(format.RawSize())
	appendOff := consumedBytes - rawSize
	outEntries := slices.Grow(slices.Clone(entries), len(extOrder))
	for _, baseID := range extOrder {
		if err := checkContext(ctx); err != nil {
			return nil, object.ID{}, 0, err
		}
		ext, curOff := extMap[baseID], appendOff
		wType, wErr := WireEntryTypeFromKind(ext.kind)
		eHdr, hErr := EncodeEntryHeader(wType, uint64(len(ext.data)))
		comp, cErr := DeflateZlib(ext.data, -1)
		if err := cmp.Or(wErr, hErr, cErr); err != nil {
			return nil, object.ID{}, 0, err
		}
		if err := writeRandomAccessAt(dst, eHdr, appendOff); err != nil {
			return nil, object.ID{}, 0, err
		}
		appendOff += uint64(len(eHdr))
		if err := writeRandomAccessAt(dst, comp, appendOff); err != nil {
			return nil, object.ID{}, 0, err
		}
		appendOff += uint64(len(comp))
		rec := ReceivedEntry{
			Index:        uint32(len(outEntries)),
			Offset:       curOff,
			EncodedBytes: appendOff - curOff,
			WireType:     wType,
			ID:           ext.id,
			Kind:         ext.kind,
			Size:         uint64(len(ext.data)),
			CRC32:        ComputeEntryCRC32(eHdr, comp),
		}
		if recordEntries {
			rec.HeaderBytes = eHdr
			rec.CompressedBytes = comp
		}
		outEntries = append(outEntries, rec)
	}
	hasher, err := object.NewRawHasher(format)
	if err != nil {
		return nil, object.ID{}, 0, err
	}
	var hashBuf [packInputChunkBytes]byte
	for off := uint64(0); off < appendOff; {
		if err := checkContext(ctx); err != nil {
			return nil, object.ID{}, 0, err
		}
		toRead := int(min(uint64(len(hashBuf)), appendOff-off))
		n, rErr := dst.ReadAt(hashBuf[:toRead], int64(off))
		if n < 0 || n > toRead {
			return nil, object.ID{}, 0, &object.StorageFailureError{Cause: &object.InvalidContentReadError{Count: n, BufferSize: toRead}}
		}
		if n > 0 {
			_, _ = hasher.Write(hashBuf[:n])
			off += uint64(n)
		}
		if rErr != nil {
			if off == appendOff && errors.Is(rErr, io.EOF) {
				break
			}
			return nil, object.ID{}, 0, &object.StorageFailureError{Cause: rErr}
		}
		if n == 0 {
			return nil, object.ID{}, 0, &object.StorageFailureError{Cause: io.ErrUnexpectedEOF}
		}
	}
	packSum, err := hasher.SumID()
	if err != nil {
		return nil, object.ID{}, 0, err
	}
	if err := writeRandomAccessAt(dst, packSum.RawBytes(), appendOff); err != nil {
		return nil, object.ID{}, 0, err
	}
	finalSize := appendOff + rawSize
	if finalSize > uint64(math.MaxInt64) {
		return nil, object.ID{}, 0, &object.StorageFailureError{Cause: errors.New("completed pack size overflows int64")}
	}
	if err := dst.Truncate(int64(finalSize)); err != nil {
		return nil, object.ID{}, 0, &object.StorageFailureError{Cause: err}
	}
	return outEntries, packSum, finalSize, nil
}

func buildFixedThinPack(format object.Format, version uint32, entries []ReceivedEntry, extOrder []object.ID, extMap map[object.ID]externalBaseRecord) ([]byte, []ReceivedEntry, object.ID, error) {
	totalCount64 := uint64(len(entries)) + uint64(len(extOrder))
	if totalCount64 > math.MaxUint32 {
		return nil, nil, object.ID{}, &WritingOverflowError{Count: totalCount64, Limit: math.MaxUint32, Reason: "self-contained pack object count exceeds 2^32 - 1"}
	}
	hdr, err := EncodeHeader(version, uint32(totalCount64))
	if err != nil {
		return nil, nil, object.ID{}, err
	}
	buf := bytes.NewBuffer(hdr[:])
	allEntries := make([]ReceivedEntry, 0, totalCount64)
	for _, e := range entries {
		e.Offset = uint64(buf.Len())
		_, _ = buf.Write(e.HeaderBytes)
		_, _ = buf.Write(e.BaseRefBytes)
		_, _ = buf.Write(e.CompressedBytes)
		e.EncodedBytes = uint64(buf.Len()) - e.Offset
		allEntries = append(allEntries, e)
	}
	for _, baseID := range extOrder {
		ext, curOff := extMap[baseID], uint64(buf.Len())
		wType, wErr := WireEntryTypeFromKind(ext.kind)
		eHdr, hErr := EncodeEntryHeader(wType, uint64(len(ext.data)))
		comp, cErr := DeflateZlib(ext.data, -1)
		if err := cmp.Or(wErr, hErr, cErr); err != nil {
			return nil, nil, object.ID{}, err
		}
		_, _ = buf.Write(eHdr)
		_, _ = buf.Write(comp)
		allEntries = append(allEntries, ReceivedEntry{
			Index: uint32(len(allEntries)), Offset: curOff, EncodedBytes: uint64(buf.Len()) - curOff,
			WireType: wType, ID: ext.id, Kind: ext.kind, Size: uint64(len(ext.data)), CRC32: ComputeEntryCRC32(eHdr, comp),
			HeaderBytes: eHdr, CompressedBytes: comp,
		})
	}
	packSum, err := ComputeRawStreamDigest(format, buf.Bytes())
	_, _ = buf.Write(packSum.RawBytes())
	return buf.Bytes(), allEntries, packSum, err
}

func classifyBaseAdmissionError(baseID object.ID, err error) error {
	if isContextErr(err) || errors.Is(err, object.ErrCapabilityUnavailable) ||
		errors.Is(err, object.ErrStorageFailure) || errors.Is(err, object.ErrCallbackFailed) ||
		errors.Is(err, object.ErrOutcomeUnknown) {
		return object.AttachSourceErrorID(baseID, err)
	}
	return &object.CallbackFailedError{Callback: "ExternalBaseAdmission", Subject: baseID.String(), Cause: err}
}

type linkValidator struct{}

func (linkValidator) ValidateObject(ctx context.Context, obj object.Object) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if obj == nil || obj.Kind() == object.KindBlob {
		return nil
	}
	data, err := object.ReadAll(ctx, obj)
	if err != nil {
		return err
	}
	_, err = object.ReadLinks(obj.ID().Format(), obj.Kind(), data)
	return err
}

// LinkValidator returns an object.Validator that parses structural object links
// on non-blob objects via [object.ReadLinks].
func LinkValidator() object.Validator {
	return linkValidator{}
}
