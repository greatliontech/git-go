package reftable

import (
	"bytes"
	"context"
	"encoding/binary"
	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"math"
	"strings"
)

// EachRefRecord visits 'r' records in tr matching byte prefix in strictly increasing
// Name order (including RefTypeDelete records).
func (tr *TableReader) EachRefRecord(ctx context.Context, prefix string, fn func(RefRecord) error) error {
	if ctx == nil {
		panic("reftable: nil context.Context in EachRefRecord is misuse")
	}
	if fn == nil {
		panic("reftable: nil callback in EachRefRecord is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if !tr.meta.HasRefs || strings.IndexByte(prefix, 0) >= 0 {
		return nil
	}
	c, ok, err := newTableRefCursor(ctx, tr, 0, prefix)
	for ok && err == nil {
		if err = checkContext(ctx); err != nil {
			return err
		}
		if err = fn(c.cur); err != nil {
			return err
		}
		ok, err = c.advance(ctx)
	}
	return err
}

// RefsForObject returns all non-deleted 'r' records in tr whose ID or PeeledID
// equals targetID, using the 'o' section when present or scanning 'r' blocks
// when absent or count-0.
func (tr *TableReader) RefsForObject(ctx context.Context, targetID object.ID) ([]RefRecord, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in RefsForObject is misuse")
	}
	if err := object.AdmitLookup(ctx, tr.meta.Format, targetID); err != nil {
		return nil, err
	}
	if !tr.meta.HasRefs {
		return nil, nil
	}

	scanAll := !tr.meta.HasObjs
	var blockPositions []uint64
	if tr.meta.HasObjs {
		var found bool
		var err error
		var rawBuf [object.SHA256RawSize]byte
		blockPositions, scanAll, found, err = tr.lookupObjectPositions(ctx, targetID.AppendRawBytes(rawBuf[:0])[:tr.meta.ObjIDLen])
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, nil
		}
	}

	var matches []RefRecord
	if scanAll {
		err := tr.EachRefRecord(ctx, "", func(rec RefRecord) error {
			if (rec.Type == RefTypeDirect || rec.Type == RefTypePeeled) && rec.ID == targetID {
				matches = append(matches, rec)
			} else if rec.Type == RefTypePeeled && rec.PeeledID == targetID {
				matches = append(matches, rec)
			}
			return nil
		})
		return matches, err
	}

	for _, pos := range blockPositions {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		pb, _, err := tr.readUncompressedBlock(ctx, pos, tr.meta.RefSectionEnd, 'r')
		if err != nil {
			return nil, err
		}
		_, _, err = pb.walkFrom(pb.headerOff+4, nil, false, nil, func(key []byte, recType uint8, valBuf []byte) (int, bool, error) {
			rec, consumed, dErr := tr.decodeRefValue(key, recType, valBuf)
			if dErr != nil {
				return 0, false, dErr
			}
			if (rec.Type == RefTypeDirect || rec.Type == RefTypePeeled) && rec.ID == targetID {
				matches = append(matches, rec)
			} else if rec.Type == RefTypePeeled && rec.PeeledID == targetID {
				matches = append(matches, rec)
			}
			return consumed, false, nil
		})
		if err != nil {
			return nil, err
		}
	}
	return matches, nil
}

func (tr *TableReader) decodeObjValue(recType uint8, valBuf []byte) (positions []uint64, scanAll bool, consumed int, err error) {
	cnt := uint64(recType)
	pos := 0
	if cnt == 0 {
		var n int
		var vErr error
		cnt, n, vErr = varint.Decode(valBuf)
		if vErr != nil {
			return nil, false, 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt object position count"}
		}
		pos += n
		if cnt == 0 {
			return nil, true, pos, nil
		}
	}
	if cnt > uint64(len(valBuf)-pos) {
		return nil, false, 0, &reference.CorruptError{Location: "reftable", Detail: "truncated object position list"}
	}
	out := make([]uint64, cnt)
	var cur uint64
	for i := uint64(0); i < cnt; i++ {
		v, n, vErr := varint.Decode(valBuf[pos:])
		if vErr != nil {
			return nil, false, 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt object block position varint"}
		}
		pos += n
		if i == 0 {
			cur = v
		} else {
			if v == 0 || v > math.MaxUint64-cur {
				return nil, false, 0, &reference.CorruptError{Location: "reftable", Detail: "non-positive or overflowing object position delta"}
			}
			cur += v
		}
		if cur >= tr.meta.RefSectionEnd {
			return nil, false, 0, &reference.CorruptError{Location: "reftable", Detail: "object position exceeds reference section"}
		}
		out[i] = cur
	}
	return out, false, pos, nil
}

func (tr *TableReader) lookupObjectPositions(ctx context.Context, prefixKey []byte) (positions []uint64, scanAll, found bool, err error) {
	checkBlock := func(blockOff uint64) ([]uint64, bool, bool, bool, uint64, error) {
		pb, nextOff, bErr := tr.readUncompressedBlock(ctx, blockOff, tr.meta.ObjSectionEnd, 'o')
		if bErr != nil {
			return nil, false, false, false, 0, bErr
		}
		startRec, sErr := pb.seekOffset(prefixKey)
		if sErr != nil {
			return nil, false, false, false, 0, sErr
		}
		var gotPos []uint64
		gotScanAll := false
		matched := false
		passed := false
		_, _, wErr := pb.walkFrom(startRec, nil, false, nil, func(key []byte, recType uint8, valBuf []byte) (int, bool, error) {
			if len(key) != tr.meta.ObjIDLen {
				return 0, false, &reference.CorruptError{Location: "reftable", Detail: "object record key length disagrees with footer"}
			}
			pList, isZero, consumed, dErr := tr.decodeObjValue(recType, valBuf)
			if dErr != nil {
				return 0, false, dErr
			}
			cmp := bytes.Compare(key, prefixKey)
			if cmp == 0 {
				gotPos = pList
				gotScanAll = isZero
				matched = true
				return consumed, true, nil
			}
			if cmp > 0 {
				passed = true
				return consumed, true, nil
			}
			return consumed, false, nil
		})
		return gotPos, gotScanAll, matched, passed, nextOff, wErr
	}

	if tr.meta.ObjIndexOffset > 0 {
		leafOff, ok, iErr := tr.seekViaIndex(
			ctx,
			tr.meta.ObjIndexOffset,
			tr.meta.ObjIndexEnd,
			tr.meta.ObjOffset,
			'o',
			prefixKey,
		)
		if iErr != nil || !ok {
			return nil, false, false, iErr
		}
		gotPos, gotScanAll, matched, _, _, wErr := checkBlock(leafOff)
		return gotPos, gotScanAll, matched, wErr
	}

	off := tr.meta.ObjOffset
	for off < tr.meta.ObjSectionEnd {
		gotPos, gotScanAll, matched, passed, nextOff, wErr := checkBlock(off)
		if wErr != nil {
			return nil, false, false, wErr
		}
		if matched {
			return gotPos, gotScanAll, true, nil
		}
		if passed {
			return nil, false, false, nil
		}
		off = nextOff
	}
	return nil, false, false, nil
}

func (tr *TableReader) decodeLogValue(key []byte, recType uint8, valBuf []byte) (LogRecord, int, error) {
	name, uIdx, ok := decodeLogKey(key)
	if !ok || name == "" {
		return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt log record key"}
	}
	rec := LogRecord{
		Name:        name,
		UpdateIndex: uIdx,
		Type:        LogRecordType(recType),
	}
	switch LogRecordType(recType) {
	case LogTypeDelete:
		return rec, 0, nil
	case LogTypeEntry:
		rawSize := tr.meta.Format.RawSize()
		if len(valBuf) < 2*rawSize+5 {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "truncated log record value"}
		}
		oldID, err := object.IDFromRawBytes(tr.meta.Format, valBuf[0:rawSize])
		if err != nil {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: err.Error()}
		}
		newID, err := object.IDFromRawBytes(tr.meta.Format, valBuf[rawSize:2*rawSize])
		if err != nil {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: err.Error()}
		}
		pos := 2 * rawSize

		nameLen, n1, vErr := varint.Decode(valBuf[pos:])
		if vErr != nil || nameLen > uint64(len(valBuf)-pos-n1) {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt log committer name length"}
		}
		pos += n1
		cNameBytes := valBuf[pos : pos+int(nameLen)]
		pos += int(nameLen)

		emailLen, n2, vErr := varint.Decode(valBuf[pos:])
		if vErr != nil || emailLen > uint64(len(valBuf)-pos-n2) {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt log committer email length"}
		}
		pos += n2
		cEmailBytes := valBuf[pos : pos+int(emailLen)]
		pos += int(emailLen)

		sec, n3, vErr := varint.Decode(valBuf[pos:])
		if vErr != nil {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt log timestamp varint"}
		}
		pos += n3

		if len(valBuf)-pos < 2 {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "truncated log timezone offset"}
		}
		rawTZ := int16(binary.BigEndian.Uint16(valBuf[pos : pos+2]))
		pos += 2

		msgLen, n4, vErr := varint.Decode(valBuf[pos:])
		if vErr != nil || msgLen > uint64(len(valBuf)-pos-n4) {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "corrupt log message length"}
		}
		pos += n4
		msgBytes := valBuf[pos : pos+int(msgLen)]
		pos += int(msgLen)

		// Classify as existence marker iff both IDs are zero, regardless of
		// identity, timestamp, zone, or message fields.
		if oldID.IsNull() && newID.IsNull() {
			rec.IsExistenceMarker = true
			return rec, pos, nil
		}

		if sec < 1 || sec > math.MaxInt64 {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "invalid log timestamp seconds"}
		}
		offsetMin, tzOK := decodeTZOffset(rawTZ)
		if !tzOK {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "invalid log timezone offset"}
		}
		if hasInvalidLogIdent(cNameBytes) || hasInvalidLogIdent(cEmailBytes) {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "invalid bytes in log committer identity"}
		}
		// Strip at most one trailing LF.
		if len(msgBytes) > 0 && msgBytes[len(msgBytes)-1] == '\n' {
			msgBytes = msgBytes[:len(msgBytes)-1]
		}
		if bytes.IndexByte(msgBytes, 0) >= 0 || bytes.IndexByte(msgBytes, '\n') >= 0 {
			return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "NUL or embedded LF in log message"}
		}

		rec.Entry.OldID = oldID
		rec.Entry.NewID = newID
		rec.Entry.Committer = object.Identity{
			Name:  string(cNameBytes),
			Email: string(cEmailBytes),
			When: object.RecordedTime{
				Seconds:       int64(sec),
				OffsetMinutes: offsetMin,
			},
		}
		rec.Entry.Message = string(msgBytes)
		return rec, pos, nil
	default:
		return LogRecord{}, 0, &reference.CorruptError{Location: "reftable", Detail: "reserved log record type"}
	}
}

func hasInvalidLogIdent(b []byte) bool {
	for _, c := range b {
		switch c {
		case 0, '\n', '<', '>':
			return true
		}
	}
	return false
}

// EachLogRecord visits 'g' log records in tr in stored key order ((Name, ^UpdateIndex),
// descending UpdateIndex per reference). When exactName is true, only records for
// namePrefix are visited; when false, all records whose Name has prefix namePrefix
// are visited.
func (tr *TableReader) EachLogRecord(
	ctx context.Context,
	namePrefix string,
	exactName bool,
	fn func(LogRecord) error,
) error {
	if ctx == nil {
		panic("reftable: nil context.Context in EachLogRecord is misuse")
	}
	if fn == nil {
		panic("reftable: nil callback in EachLogRecord is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if !tr.meta.HasLogs || strings.IndexByte(namePrefix, 0) >= 0 {
		return nil
	}
	if exactName && namePrefix == "" {
		return nil
	}
	c, ok, err := newTableLogCursor(ctx, tr, 0, namePrefix, exactName)
	for ok && err == nil {
		if err = checkContext(ctx); err != nil {
			return err
		}
		if err = fn(c.cur); err != nil {
			return err
		}
		ok, err = c.advance(ctx)
	}
	return err
}
