// Package pack implements Git pack v2/v3 wire framing, RFC 1950 zlib payload
// streaming, pack indexes and sidecar tables (.idx, .rev, .mtimes), info/packs
// formatting, bounded-memory streaming pack receipt ([Ingest]), native recovery
// ([Recover]), and stored-entry reuse and split-capable pack writing ([Write],
// [WriteSplit]).
//
// [IndexedPack] runs as a random-access reader over [io.ReaderAt] (and optional
// context-aware [ReaderAtContext]) with span-coalesced range reads and a
// bounded LRU delta-base cache, sharing one pack reader across local disk
// stores, bundle archives, and remote object-storage handles. During [Write]
// and [WriteSplit], same-pack delta-search pairs are skipped only when both
// entries report a non-empty, equal [StoredEntry.SourcePackID], preserving
// cross-pack deltification during multi-pack repacks while preventing silent
// delta skips when custom [StoredEntrySource] adapters leave
// [StoredEntry.SourcePackID] empty.
//
// Delta-island partitioning is opt-in and decoupled from regular-expression
// syntax: callers supply explicit root [WriteOptions.IslandMarks] or a narrow
// [IslandClassifier] over [WriteOptions.IslandRefs]. Callers compiling Git
// pack.island rule lists construct a classifier via object/pack/island over an
// explicit submatch regular-expression provider.
//
// Callers loading an explicit .rev table can use [DecodeIndexEntries] to skip
// eager reverse offset-rank construction (computing it on demand via
// [Index.PopulateOffsetOrder]), and [IndexedPack.OpenAnyAtOffsetForID] combines
// header inspection and payload stream opening into a single range read.
package pack

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"

	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
)

// Wire framing constants for Git pack v2 and v3 streams.
const (
	Magic                           = "PACK"
	HeaderSize                      = 12
	Version2                 uint32 = 2
	Version3                 uint32 = 3
	MaxEntryHeaderBytes             = 9
	MaxEntryUncompressedSize uint64 = (uint64(1) << 60) - 1
	MinDeltaPayloadBytes            = delta.MinPayloadBytes
)

// WireEntryType is the 3-bit entry type code in a pack entry header.
type WireEntryType uint8

// Pack entry type codes encoded in the 3-bit header field.
const (
	EntryInvalid WireEntryType = iota
	EntryCommit
	EntryTree
	EntryBlob
	EntryTag
	EntryReserved
	EntryOFSDelta
	EntryRefDelta
)

var entryTypeKinds = [5]object.Kind{0, object.KindCommit, object.KindTree, object.KindBlob, object.KindTag}

// Valid reports whether t is a defined whole-object or delta pack entry type.
func (t WireEntryType) Valid() bool {
	return (t >= EntryCommit && t <= EntryTag) || t == EntryOFSDelta || t == EntryRefDelta
}

// IsDelta reports whether t is [EntryOFSDelta] or [EntryRefDelta].
func (t WireEntryType) IsDelta() bool { return t == EntryOFSDelta || t == EntryRefDelta }

// ObjectKind returns the corresponding [object.Kind] when t is a non-delta entry type.
func (t WireEntryType) ObjectKind() (object.Kind, bool) {
	if t >= EntryCommit && t <= EntryTag {
		return entryTypeKinds[t], true
	}
	return object.KindInvalid, false
}

// WireEntryTypeFromKind maps a valid [object.Kind] to its whole-object [WireEntryType].
func WireEntryTypeFromKind(k object.Kind) (WireEntryType, error) {
	for t := EntryCommit; t <= EntryTag; t++ {
		if entryTypeKinds[t] == k {
			return t, nil
		}
	}
	return EntryInvalid, &object.InvalidKindError{Kind: k}
}

func readWireByte(r io.ByteReader, offset uint64, eofReason string) (byte, error) {
	b, err := r.ReadByte()
	if errors.Is(err, io.EOF) {
		return 0, &InvalidError{Offset: offset, Reason: eofReason}
	}
	return b, err
}

func readWireBytes(r io.ByteReader, offset uint64, n int, eofReason string) ([]byte, error) {
	if pr, ok := r.(*packInputReader); ok {
		return pr.readExact(n, offset, eofReason)
	}
	out := make([]byte, n)
	for i := range out {
		b, err := readWireByte(r, offset+uint64(i), eofReason)
		if err != nil {
			return out[:i], err
		}
		out[i] = b
	}
	return out, nil
}

// DecodeHeader decodes a 12-byte pack header.
func DecodeHeader(hdr []byte) (version uint32, entryCount uint32, err error) {
	if len(hdr) < HeaderSize {
		return 0, 0, &InvalidError{Offset: 0, Reason: "truncated 12-byte pack header"}
	}
	if string(hdr[:4]) != Magic {
		return 0, 0, &InvalidError{Offset: 0, Reason: fmt.Sprintf("invalid pack magic %q", string(hdr[:4]))}
	}
	version = binary.BigEndian.Uint32(hdr[4:8])
	if version != Version2 && version != Version3 {
		return 0, 0, &InvalidError{Offset: 4, Reason: fmt.Sprintf("unsupported pack version %d", version)}
	}
	return version, binary.BigEndian.Uint32(hdr[8:12]), nil
}

// EncodeHeader encodes a 12-byte pack header.
func EncodeHeader(version, entryCount uint32) ([HeaderSize]byte, error) {
	var out [HeaderSize]byte
	if version != Version2 && version != Version3 {
		return out, &InvalidError{Offset: 4, Reason: fmt.Sprintf("unsupported pack version %d", version)}
	}
	copy(out[0:4], Magic)
	binary.BigEndian.PutUint32(out[4:8], version)
	binary.BigEndian.PutUint32(out[8:12], entryCount)
	return out, nil
}

// EncodeEntryHeader encodes a pack entry header (1..9 bytes) for typ and uncompressedSize.
func EncodeEntryHeader(typ WireEntryType, uncompressedSize uint64) ([]byte, error) {
	if !typ.Valid() {
		return nil, &InvalidError{Reason: fmt.Sprintf("invalid pack wire entry type %d", typ)}
	}
	if uncompressedSize > MaxEntryUncompressedSize {
		return nil, &InvalidError{Reason: fmt.Sprintf("entry uncompressed size %d exceeds 2^60-1", uncompressedSize)}
	}
	var buf [MaxEntryHeaderBytes]byte
	b, n := (byte(typ)<<4)|byte(uncompressedSize&0x0f), 0
	for rem := uncompressedSize >> 4; rem > 0; rem >>= 7 {
		buf[n], b = b|0x80, byte(rem&0x7f)
		n++
	}
	buf[n] = b
	return bytes.Clone(buf[:n+1]), nil
}

func decodeEntryHeaderInto(r io.ByteReader, entryOffset uint64) (typ WireEntryType, uncompressedSize uint64, buf [MaxEntryHeaderBytes]byte, n int, err error) {
	b, err := readWireByte(r, entryOffset, "unexpected EOF reading pack entry header")
	if err != nil {
		return EntryInvalid, 0, buf, 0, err
	}
	buf[0], typ = b, WireEntryType((b>>4)&0x07)
	n = 1
	if !typ.Valid() {
		return EntryInvalid, 0, buf, n, &InvalidError{Offset: entryOffset, Reason: fmt.Sprintf("invalid pack entry type %d", typ)}
	}
	uncompressedSize = uint64(b & 0x0f)
	for shift := uint(4); (b & 0x80) != 0; shift += 7 {
		if n >= MaxEntryHeaderBytes {
			return EntryInvalid, 0, buf, n, &InvalidError{Offset: entryOffset + uint64(n), Reason: "pack entry header exceeds 9 bytes"}
		}
		b, err = readWireByte(r, entryOffset+uint64(n), "truncated pack entry header continuation")
		if err != nil {
			return EntryInvalid, 0, buf, n, err
		}
		buf[n] = b
		n++
		uncompressedSize |= uint64(b&0x7f) << shift
	}
	return typ, uncompressedSize, buf, n, nil
}

// DecodeEntryHeader reads a pack entry header (1..9 bytes) from r at entryOffset.
func DecodeEntryHeader(r io.ByteReader, entryOffset uint64) (typ WireEntryType, uncompressedSize uint64, raw []byte, err error) {
	typ, uncompressedSize, buf, n, err := decodeEntryHeaderInto(r, entryOffset)
	if err != nil {
		if n == 0 {
			return EntryInvalid, 0, nil, err
		}
		return EntryInvalid, 0, bytes.Clone(buf[:n]), err
	}
	return typ, uncompressedSize, bytes.Clone(buf[:n]), nil
}

// EncodeOFSDeltaOffset encodes a positive backward byte distance for an ofs-delta entry.
func EncodeOFSDeltaOffset(distance uint64) ([]byte, error) {
	if distance == 0 {
		return nil, &InvalidError{Reason: "ofs-delta backward distance must be positive"}
	}
	return varint.Encode(distance), nil
}

func decodeOFSDeltaOffsetInto(dst []byte, r io.ByteReader, entryOffset, headerLen uint64) (baseOffset, distance uint64, raw []byte, err error) {
	curOffset := entryOffset + headerLen
	distance, raw, err = varint.AppendRead(dst, r)
	if err != nil {
		var dErr *varint.DecodeError
		if errors.As(err, &dErr) {
			if dErr.Kind == varint.ErrTruncated {
				if dErr.Offset == 0 {
					return 0, 0, nil, &InvalidError{Offset: curOffset, Reason: "unexpected EOF reading ofs-delta backward offset"}
				}
				return 0, 0, raw, &InvalidError{Offset: curOffset + uint64(dErr.Offset), Reason: "truncated ofs-delta backward offset"}
			}
			return 0, 0, raw, &InvalidError{Offset: curOffset, Reason: "ofs-delta backward offset overflows uint64"}
		}
		return 0, 0, raw, err
	}
	if distance == 0 || distance > entryOffset || entryOffset-distance < HeaderSize {
		return 0, distance, raw, &InvalidError{Offset: entryOffset, Reason: fmt.Sprintf("ofs-delta backward distance %d from offset %d out of pack bounds", distance, entryOffset)}
	}
	return entryOffset - distance, distance, raw, nil
}

// DecodeOFSDeltaOffset decodes an ofs-delta backward offset at entryOffset.
func DecodeOFSDeltaOffset(r io.ByteReader, entryOffset, headerLen uint64) (baseOffset, distance uint64, raw []byte, err error) {
	return decodeOFSDeltaOffsetInto(nil, r, entryOffset, headerLen)
}

// DecodeRefDeltaBase reads the raw base object digest of a ref-delta entry in format.
func DecodeRefDeltaBase(r io.ByteReader, format object.Format, offset uint64) (object.ID, []byte, error) {
	raw, err := readWireBytes(r, offset, format.RawSize(), "truncated ref-delta base digest")
	if err != nil {
		return object.ID{}, raw, err
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		err = &InvalidError{Offset: offset, Reason: err.Error()}
	}
	return id, raw, err
}

// InflateZlibEntry decompresses a single RFC 1950 zlib stream from br without reading past its Adler-32 trailer.
func InflateZlibEntry(br io.ByteReader, offset, expectedUncompressedSize, maxUncompressedLimit uint64, limitKind LimitKind, recordCompressed bool) ([]byte, []byte, error) {
	limit := uint64(math.MaxInt)
	if maxUncompressedLimit > 0 && maxUncompressedLimit < limit {
		limit = maxUncompressedLimit
	}
	if expectedUncompressedSize > limit {
		return nil, nil, &LimitExceededError{Kind: limitKind, Limit: limit, Observed: expectedUncompressedSize}
	}
	out, consumed, err := zlibstream.InflateByteReaderExact(br, expectedUncompressedSize, recordCompressed)
	if err != nil {
		return nil, consumed, translatePackZlibError(offset, expectedUncompressedSize, err)
	}
	return out, consumed, nil
}

func translatePackZlibError(offset, expectedUncompressedSize uint64, err error) error {
	if errors.Is(err, ErrLimitExceeded) || isContextErr(err) || errors.Is(err, object.ErrStorageFailure) || errors.Is(err, object.ErrCallbackFailed) {
		return err
	}
	var hdrErr *zlibstream.HeaderError
	if errors.As(err, &hdrErr) {
		if hdrErr.Truncated {
			return &InvalidError{Offset: offset + hdrErr.Offset, Reason: "truncated 2-byte zlib header"}
		}
		if hdrErr.Kind == zlibstream.ErrPresetDictionary {
			return &InvalidError{Offset: offset, Reason: "zlib preset dictionary is not allowed in pack entries"}
		}
		return &InvalidError{Offset: offset, Reason: "invalid RFC 1950 zlib header in pack entry"}
	}
	var smErr *zlibstream.SizeMismatchError
	if errors.As(err, &smErr) {
		if smErr.Truncated {
			return &InvalidError{Offset: offset, Reason: fmt.Sprintf("zlib payload ended after %d of %d declared bytes", smErr.Actual, expectedUncompressedSize)}
		}
		return &InvalidError{Offset: offset, Reason: fmt.Sprintf("zlib payload exceeded declared uncompressed size %d", expectedUncompressedSize)}
	}
	return &InvalidError{Offset: offset, Reason: fmt.Sprintf("invalid zlib stream: %v", err)}
}

func validateZlibHeaderBytes(hdr []byte, offset uint64) error {
	if len(hdr) < 2 {
		return &InvalidError{Offset: offset + uint64(len(hdr)), Reason: "truncated 2-byte zlib header"}
	}
	cmf, flg := hdr[0], hdr[1]
	if (cmf&0x0f) != 8 || (cmf>>4) > 7 || (uint16(cmf)<<8|uint16(flg))%31 != 0 {
		return &InvalidError{Offset: offset, Reason: "invalid RFC 1950 zlib header in pack entry"}
	}
	if (flg & 0x20) != 0 {
		return &InvalidError{Offset: offset, Reason: "zlib preset dictionary is not allowed in pack entries"}
	}
	return nil
}

// DeflateZlib compresses data into an RFC 1950 zlib stream at level.
func DeflateZlib(data []byte, level int) ([]byte, error) {
	return zlibstream.Deflate(data, level)
}

// ComputeEntryCRC32 computes the IEEE CRC-32 checksum over an encoded pack entry's parts.
func ComputeEntryCRC32(parts ...[]byte) uint32 {
	h := crc32.NewIEEE()
	for _, p := range parts {
		_, _ = h.Write(p)
	}
	return h.Sum32()
}

// VerifyTrailer verifies the trailing hash digest of packBytes over all preceding bytes.
func VerifyTrailer(format object.Format, packBytes []byte) (object.ID, error) {
	if !format.Valid() {
		return object.ID{}, &object.InvalidIDError{Format: format}
	}
	rawSize := format.RawSize()
	if len(packBytes) < HeaderSize+rawSize {
		return object.ID{}, &InvalidError{Reason: "pack file shorter than header and trailer"}
	}
	trailerStart := len(packBytes) - rawSize
	expectedSum, err := object.IDFromRawBytes(format, packBytes[trailerStart:])
	if err != nil {
		return object.ID{}, &InvalidError{Offset: uint64(trailerStart), Reason: err.Error()}
	}
	if actualSum, err := ComputeRawStreamDigest(format, packBytes[:trailerStart]); err != nil {
		return object.ID{}, err
	} else if actualSum != expectedSum {
		return object.ID{}, &InvalidError{Offset: uint64(trailerStart), Reason: "pack trailer checksum mismatch"}
	}
	return expectedSum, nil
}

// VerifyTrailerReaderAt streams [0, packSize - H) from r in bounded chunks and
// verifies the trailing H-byte hash digest without loading the pack into memory.
func VerifyTrailerReaderAt(ctx context.Context, format object.Format, r io.ReaderAt, packSize int64) (object.ID, error) {
	if r == nil {
		panic("pack: nil io.ReaderAt in VerifyTrailerReaderAt is misuse")
	}
	if !format.Valid() {
		return object.ID{}, &object.InvalidIDError{Format: format}
	}
	if err := checkContext(ctx); err != nil {
		return object.ID{}, err
	}
	rawSize := int64(format.RawSize())
	if packSize < HeaderSize+rawSize {
		return object.ID{}, &InvalidError{Reason: "pack file shorter than header and trailer"}
	}
	trailerStart := packSize - rawSize
	hasher, err := object.NewRawHasher(format)
	if err != nil {
		return object.ID{}, err
	}
	buf := make([]byte, min(int64(defaultReadChunkBytes), max(rawSize, trailerStart)))
	for off := int64(0); off < trailerStart; {
		toRead := int(min(int64(len(buf)), trailerStart-off))
		n, rErr := readAtContext(ctx, r, buf[:toRead], off)
		if n < 0 || n > toRead {
			return object.ID{}, &object.StorageFailureError{Cause: &object.InvalidContentReadError{Count: n, BufferSize: toRead}}
		}
		if isContextErr(rErr) {
			return object.ID{}, rErr
		}
		if n > 0 {
			_, _ = hasher.Write(buf[:n])
			off += int64(n)
		}
		if rErr != nil {
			if off == trailerStart && errors.Is(rErr, io.EOF) {
				break
			}
			if errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
				return object.ID{}, &InvalidError{Offset: uint64(off), Reason: "unexpected EOF reading pack body"}
			}
			return object.ID{}, &object.StorageFailureError{Cause: rErr}
		}
		if n == 0 {
			return object.ID{}, &InvalidError{Offset: uint64(off), Reason: "unexpected EOF reading pack body"}
		}
	}
	var trailerBuf [32]byte
	trailerSlice := trailerBuf[:rawSize]
	for got := 0; got < int(rawSize); {
		n, rErr := readAtContext(ctx, r, trailerSlice[got:], trailerStart+int64(got))
		if n < 0 || n > int(rawSize)-got {
			return object.ID{}, &object.StorageFailureError{Cause: &object.InvalidContentReadError{Count: n, BufferSize: int(rawSize) - got}}
		}
		if isContextErr(rErr) {
			return object.ID{}, rErr
		}
		got += n
		if got == int(rawSize) {
			break
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
				return object.ID{}, &InvalidError{Offset: uint64(trailerStart) + uint64(got), Reason: "truncated pack trailer checksum"}
			}
			return object.ID{}, &object.StorageFailureError{Cause: rErr}
		}
		if n == 0 {
			return object.ID{}, &InvalidError{Offset: uint64(trailerStart) + uint64(got), Reason: "truncated pack trailer checksum"}
		}
	}
	expectedSum, err := object.IDFromRawBytes(format, trailerSlice)
	if err != nil {
		return object.ID{}, &InvalidError{Offset: uint64(trailerStart), Reason: err.Error()}
	}
	actualSum, err := hasher.SumID()
	if err != nil {
		return object.ID{}, err
	}
	if actualSum != expectedSum {
		return object.ID{}, &InvalidError{Offset: uint64(trailerStart), Reason: "pack trailer checksum mismatch"}
	}
	return expectedSum, nil
}

// ComputeRawStreamDigest computes the raw hash digest of data in format without a loose object header.
func ComputeRawStreamDigest(format object.Format, data []byte) (object.ID, error) {
	h, err := object.NewRawHasher(format)
	if err != nil {
		return object.ID{}, err
	}
	_, _ = h.Write(data)
	return h.SumID()
}
