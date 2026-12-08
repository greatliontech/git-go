package pack

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// VerifyInput holds the in-memory buffers and display paths for [VerifyPackfile].
//
// Slice presence encodes file presence: a nil PackBytes, IdxBytes, RevBytes, or
// MtimesBytes slice indicates an absent file, whereas a non-nil slice (including
// an empty non-nil []byte{}) indicates a present file.
type VerifyInput struct {
	Stem, PackPath, IdxPath string
	PackBytes, IdxBytes     []byte
	RevBytes, MtimesBytes   []byte
}

// ReaderAtVerifyInput holds a random-access pack reader, byte size, sidecar
// buffers, and display paths for [VerifyPackReaderAt].
//
// A nil Pack indicates an absent .pack file; nil IdxBytes, RevBytes, or
// MtimesBytes slices indicate absent index or sidecar files.
type ReaderAtVerifyInput struct {
	Stem, PackPath, IdxPath string
	Pack                    io.ReaderAt
	PackSize                int64
	IdxBytes                []byte
	RevBytes, MtimesBytes   []byte
}

// VerifyPackfile verifies an in-memory packfile, index, and optional .rev/.mtimes sidecars,
// appending any integrity findings to report.
func VerifyPackfile(ctx context.Context, format object.Format, in VerifyInput, report *object.VerifyReport) error {
	return VerifyPackfileWithOptions(ctx, format, in, report, object.VerifyOptions{})
}

// VerifyPackfileWithOptions verifies an in-memory packfile, index, and optional
// .rev/.mtimes sidecars, invoking opts.OnRawCopy for every reconstructed entry
// whose digest matches its indexed ID.
func VerifyPackfileWithOptions(ctx context.Context, format object.Format, in VerifyInput, report *object.VerifyReport, opts object.VerifyOptions) error {
	var packR io.ReaderAt
	if in.PackBytes != nil {
		packR = bytes.NewReader(in.PackBytes)
	}
	return VerifyPackReaderAtWithOptions(ctx, format, ReaderAtVerifyInput{
		Stem:        in.Stem,
		PackPath:    in.PackPath,
		IdxPath:     in.IdxPath,
		Pack:        packR,
		PackSize:    int64(len(in.PackBytes)),
		IdxBytes:    in.IdxBytes,
		RevBytes:    in.RevBytes,
		MtimesBytes: in.MtimesBytes,
	}, report, opts)
}

// VerifyPackReaderAt streams physical verification over a random-access packfile,
// index, and optional .rev/.mtimes sidecars without loading the pack into memory.
func VerifyPackReaderAt(ctx context.Context, format object.Format, in ReaderAtVerifyInput, report *object.VerifyReport) error {
	return VerifyPackReaderAtWithOptions(ctx, format, in, report, object.VerifyOptions{})
}

func computeRangeCRC32(ctx context.Context, r io.ReaderAt, start, end uint64) (uint32, error) {
	var buf [defaultReadChunkBytes]byte
	crc := uint32(0)
	for off := start; off < end; {
		toRead := int(min(uint64(len(buf)), end-off))
		n, err := readAtContext(ctx, r, buf[:toRead], int64(off))
		if n < 0 || n > toRead {
			return 0, &object.StorageFailureError{Cause: &object.InvalidContentReadError{Count: n, BufferSize: toRead}}
		}
		if isContextErr(err) {
			return 0, err
		}
		if n > 0 {
			crc = crc32.Update(crc, crc32.IEEETable, buf[:n])
			off += uint64(n)
		}
		if err != nil {
			if off == end && errors.Is(err, io.EOF) {
				break
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return 0, &InvalidError{Offset: off, Reason: "unexpected EOF computing pack entry CRC32"}
			}
			return 0, &object.StorageFailureError{Cause: err}
		}
		if n == 0 {
			return 0, &InvalidError{Offset: off, Reason: "unexpected EOF computing pack entry CRC32"}
		}
	}
	return crc, nil
}

type contextSectionReader struct {
	ctx context.Context
	r   io.ReaderAt
	off int64
	end int64
}

func (s *contextSectionReader) Read(p []byte) (int, error) {
	if s.off >= s.end {
		return 0, io.EOF
	}
	if maxRem := s.end - s.off; int64(len(p)) > maxRem {
		p = p[:maxRem]
	}
	n, err := readAtContext(s.ctx, s.r, p, s.off)
	if n > 0 {
		s.off += int64(n)
	}
	if err != nil && !isContextErr(err) && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return n, &object.StorageFailureError{Cause: err}
	}
	if s.off >= s.end && err == nil {
		return n, io.EOF
	}
	return n, err
}

// VerifyPackReaderAtWithOptions streams physical verification over a random-access
// packfile, index, and optional .rev/.mtimes sidecars, invoking opts.OnRawCopy
// for every reconstructed entry whose digest matches its indexed ID.
func VerifyPackReaderAtWithOptions(ctx context.Context, format object.Format, in ReaderAtVerifyInput, report *object.VerifyReport, opts object.VerifyOptions) error {
	if report == nil {
		panic("pack: nil VerifyReport in VerifyPackfile is misuse")
	}
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	addFinding := func(subj object.PhysicalSubjectKind, p string, off uint64, row int, id object.ID, check string, st object.VerificationStatus, exp, obs string) {
		report.Findings = append(report.Findings, object.VerificationFinding{Subject: subj, Path: p, Offset: off, IndexRow: row, ClaimedID: id, Check: check, Status: st, Expected: exp, Observed: obs})
	}
	if in.IdxBytes == nil {
		addFinding(object.PhysicalSubjectPackIndex, in.IdxPath, 0, -1, object.ID{}, "index-presence", object.StatusConcurrentlyReplaced, "present", "absent")
		return nil
	}
	idx, idxErr := OpenIndexView(format, in.IdxBytes)
	if idxErr != nil {
		addFinding(object.PhysicalSubjectPackIndex, in.IdxPath, 0, -1, object.ID{}, "index-format", object.StatusDamaged, "valid .idx v1/v2", idxErr.Error())
	}
	if in.Pack == nil {
		addFinding(object.PhysicalSubjectPackIndex, in.PackPath, 0, -1, object.ID{}, "pack-presence", object.StatusDamaged, "present .pack file for listed .idx", "missing .pack file")
		return nil
	}
	if packChecksum, trailerErr := VerifyTrailerReaderAt(ctx, format, in.Pack, in.PackSize); trailerErr != nil {
		if isContextErr(trailerErr) || errors.Is(trailerErr, object.ErrStorageFailure) {
			return trailerErr
		}
		addFinding(object.PhysicalSubjectPackData, in.PackPath, 0, -1, object.ID{}, "pack-trailer", object.StatusDamaged, "valid pack trailer checksum", trailerErr.Error())
	} else if idx != nil && packChecksum != idx.PackChecksum {
		addFinding(object.PhysicalSubjectPackIndex, in.IdxPath, 0, -1, object.ID{}, "index-pack-association", object.StatusDamaged, packChecksum.String(), idx.PackChecksum.String())
	}
	stemPath := strings.TrimSuffix(in.PackPath, ".pack")
	verifySidecar := func(subj object.PhysicalSubjectKind, b []byte, p, check, unavailExp, damagedExp string, decode func([]byte) error) {
		if b == nil {
			return
		}
		if idx == nil {
			addFinding(subj, p, 0, -1, object.ID{}, check, object.StatusUnavailable, unavailExp, "index damaged")
		} else if dErr := decode(b); dErr != nil {
			addFinding(subj, p, 0, -1, object.ID{}, check, object.StatusDamaged, damagedExp, dErr.Error())
		}
	}
	verifySidecar(object.PhysicalSubjectReverseIndex, in.RevBytes, stemPath+".rev", "reverse-index", "decoded .idx required to verify .rev", "valid RIDX v1 matching pack offsets", func(b []byte) error { _, e := DecodeReverseIndex(idx, b); return e })
	verifySidecar(object.PhysicalSubjectCruftTimes, in.MtimesBytes, stemPath+".mtimes", "mtimes-table", "decoded .idx required to verify .mtimes", "valid MTME v1 matching index count and trailer", func(b []byte) error { _, e := DecodeMtimes(idx, b); return e })

	rawSize := int64(format.RawSize())
	if in.PackSize < HeaderSize+rawSize {
		return nil
	}
	var hdrBuf [HeaderSize]byte
	for got := 0; got < HeaderSize; {
		n, rErr := readAtContext(ctx, in.Pack, hdrBuf[got:], int64(got))
		if n < 0 || n > HeaderSize-got {
			return &object.StorageFailureError{Cause: &object.InvalidContentReadError{Count: n, BufferSize: HeaderSize - got}}
		}
		if isContextErr(rErr) {
			return rErr
		}
		got += n
		if got == HeaderSize {
			break
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
				addFinding(object.PhysicalSubjectPackData, in.PackPath, uint64(got), -1, object.ID{}, "pack-header", object.StatusDamaged, "valid PACK v2/v3 header", "truncated 12-byte pack header")
				return nil
			}
			return &object.StorageFailureError{Cause: rErr}
		}
		if n == 0 {
			return nil
		}
	}
	_, hdrCount, hdrErr := DecodeHeader(hdrBuf[:])
	if hdrErr != nil {
		addFinding(object.PhysicalSubjectPackData, in.PackPath, 0, -1, object.ID{}, "pack-header", object.StatusDamaged, "valid PACK v2/v3 header", hdrErr.Error())
		return nil
	}
	if idx == nil {
		secR := &contextSectionReader{ctx: ctx, r: in.Pack, off: 0, end: in.PackSize}
		if _, ingErr := Ingest(ctx, format, bufio.NewReaderSize(secR, defaultReadChunkBytes), IngestOptions{}); ingErr != nil {
			if isContextErr(ingErr) || errors.Is(ingErr, object.ErrStorageFailure) {
				return ingErr
			}
			addFinding(object.PhysicalSubjectPackData, in.PackPath, 0, -1, object.ID{}, "entry-decode", object.StatusDamaged, "decodable pack entries", ingErr.Error())
		}
		return nil
	}
	n := idx.Count()
	if uint32(n) != hdrCount {
		addFinding(object.PhysicalSubjectPackIndex, in.IdxPath, 0, -1, object.ID{}, "entry-count", object.StatusDamaged, fmt.Sprintf("%d", hdrCount), fmt.Sprintf("%d", n))
	}
	dataEnd := uint64(in.PackSize - rawSize)
	nextOffset, boundsValid := make([]uint64, n), true
	for rank := range n {
		idxPos := idx.EntryIndexAtOffsetRank(rank)
		curEntry := idx.Entry(int(idxPos))
		off := curEntry.Offset
		if off < HeaderSize || off >= dataEnd {
			boundsValid = false
			addFinding(object.PhysicalSubjectPackIndex, in.IdxPath, off, int(idxPos), curEntry.ID, "entry-offset", object.StatusDamaged, fmt.Sprintf("offset in [%d, %d)", HeaderSize, dataEnd), fmt.Sprintf("%d", off))
			continue
		}
		nextOff := dataEnd
		if rank+1 < n {
			nextOff = idx.Entry(int(idx.EntryIndexAtOffsetRank(rank + 1))).Offset
			if nextOff <= off || nextOff > dataEnd {
				boundsValid = false
				addFinding(object.PhysicalSubjectPackIndex, in.IdxPath, off, int(idxPos), curEntry.ID, "entry-offset-order", object.StatusDamaged, "strictly increasing entry offsets", fmt.Sprintf("%d -> %d", off, nextOff))
				continue
			}
		}
		nextOffset[idxPos] = nextOff
	}
	if !boundsValid {
		return nil
	}
	ipOpts := DefaultIndexedPackOptions()
	ipOpts.PackName = in.Stem
	indexedPack, err := OpenIndexedPack(in.Pack, in.PackSize, idx, ipOpts)
	if err != nil {
		if isContextErr(err) || errors.Is(err, object.ErrStorageFailure) {
			return err
		}
		return err
	}
	for idxPos := range n {
		entry := idx.Entry(idxPos)
		if err := checkContext(ctx); err != nil {
			return err
		}
		if idx.Version == 1 || !entry.HasCRC32 {
			addFinding(object.PhysicalSubjectPackIndex, in.IdxPath, entry.Offset, idxPos, entry.ID, "entry-crc32", object.StatusUnavailable, "version-2 crc32 table", "version-1 index has no crc32 table")
		} else {
			actualCRC, cErr := computeRangeCRC32(ctx, in.Pack, entry.Offset, nextOffset[idxPos])
			if cErr != nil {
				if isContextErr(cErr) || errors.Is(cErr, object.ErrStorageFailure) {
					return cErr
				}
				addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-crc32", object.StatusDamaged, fmt.Sprintf("%08x", entry.CRC32), cErr.Error())
			} else if actualCRC != entry.CRC32 {
				addFinding(object.PhysicalSubjectPackIndex, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-crc32", object.StatusDamaged, fmt.Sprintf("%08x", entry.CRC32), fmt.Sprintf("%08x", actualCRC))
			}
		}
		if opts.OnRawCopy != nil {
			kind, payload, rErr := indexedPack.ReadAtOffsetForID(ctx, entry.ID, entry.Offset)
			if rErr != nil {
				if isContextErr(rErr) || errors.Is(rErr, object.ErrStorageFailure) {
					return rErr
				}
				addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-decode", object.StatusDamaged, "decodable pack entry", rErr.Error())
				continue
			}
			actualID, hErr := object.HashObject(ctx, format, kind, int64(len(payload)), bytes.NewReader(payload))
			if hErr != nil {
				if isContextErr(hErr) {
					return hErr
				}
				addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-hash", object.StatusDamaged, entry.ID.String(), hErr.Error())
			} else if actualID != entry.ID {
				addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-identity", object.StatusDamaged, entry.ID.String(), actualID.String())
			} else if cbErr := opts.OnRawCopy(ctx, in.PackPath, entry.Offset, entry.ID, []byte(kind.String()), payload); cbErr != nil {
				return cbErr
			}
			continue
		}
		kind, declSize, hdrErr := indexedPack.HeaderAtOffsetForID(ctx, entry.ID, entry.Offset)
		if hdrErr != nil {
			if isContextErr(hdrErr) || errors.Is(hdrErr, object.ErrStorageFailure) {
				return hdrErr
			}
			addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-decode", object.StatusDamaged, "decodable pack entry", hdrErr.Error())
			continue
		}
		rc, openErr := indexedPack.OpenAtOffsetForID(ctx, entry.ID, entry.Offset, kind, declSize)
		if openErr != nil {
			if isContextErr(openErr) || errors.Is(openErr, object.ErrStorageFailure) {
				return openErr
			}
			addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-decode", object.StatusDamaged, "decodable pack entry", openErr.Error())
			continue
		}
		hasher, hInitErr := object.NewObjectHasher(format, kind, declSize)
		if hInitErr != nil {
			_ = rc.Close()
			addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-hash", object.StatusDamaged, entry.ID.String(), hInitErr.Error())
			continue
		}
		copied, copyErr := io.Copy(hasher, rc)
		_ = rc.Close()
		if copyErr != nil {
			if isContextErr(copyErr) || errors.Is(copyErr, object.ErrStorageFailure) {
				return copyErr
			}
			addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-decode", object.StatusDamaged, "decodable pack entry", copyErr.Error())
			continue
		}
		if uint64(copied) != declSize {
			addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-decode", object.StatusDamaged, fmt.Sprintf("%d bytes", declSize), fmt.Sprintf("%d bytes", copied))
			continue
		}
		actualID, sumErr := hasher.SumID()
		if sumErr != nil {
			addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-hash", object.StatusDamaged, entry.ID.String(), sumErr.Error())
		} else if actualID != entry.ID {
			addFinding(object.PhysicalSubjectPackData, in.PackPath, entry.Offset, idxPos, entry.ID, "entry-identity", object.StatusDamaged, entry.ID.String(), actualID.String())
		}
	}

	secR := &contextSectionReader{ctx: ctx, r: in.Pack, off: HeaderSize, end: int64(dataEnd)}
	streamR := bufio.NewReaderSize(secR, defaultReadChunkBytes)
	currOff := uint64(HeaderSize)
	for range hdrCount {
		entryStart := currOff
		typ, uncompSize, rawHdr, decErr := DecodeEntryHeader(streamR, entryStart)
		if decErr != nil {
			if isContextErr(decErr) || errors.Is(decErr, object.ErrStorageFailure) {
				return decErr
			}
			break
		}
		currOff += uint64(len(rawHdr))
		if typ == EntryOFSDelta {
			_, _, rawDist, oErr := DecodeOFSDeltaOffset(streamR, entryStart, uint64(len(rawHdr)))
			if oErr != nil {
				if isContextErr(oErr) || errors.Is(oErr, object.ErrStorageFailure) {
					return oErr
				}
				break
			}
			currOff += uint64(len(rawDist))
		} else if typ == EntryRefDelta {
			_, rawBase, rErr := DecodeRefDeltaBase(streamR, format, currOff)
			if rErr != nil {
				if isContextErr(rErr) || errors.Is(rErr, object.ErrStorageFailure) {
					return rErr
				}
				break
			}
			currOff += uint64(len(rawBase))
		}
		_, compRaw, zErr := InflateZlibEntry(streamR, currOff, uncompSize, 0, LimitWholeObjectBytes, true)
		if zErr != nil {
			if isContextErr(zErr) || errors.Is(zErr, object.ErrStorageFailure) {
				return zErr
			}
			break
		}
		currOff += uint64(len(compRaw))
	}
	if currOff != dataEnd {
		addFinding(object.PhysicalSubjectPackData, in.PackPath, currOff, -1, object.ID{}, "pack-trailing-bytes", object.StatusDamaged, fmt.Sprintf("pack entries end at trailer offset %d", dataEnd), fmt.Sprintf("stream ended at offset %d", currOff))
	}
	return nil
}
