package reftable

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"

	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// RefRecordType encodes a reftable 'r' record's 3-bit value type.
type RefRecordType uint8

const (
	// RefTypeDelete encodes a reference deletion tombstone record.
	RefTypeDelete RefRecordType = 0
	// RefTypeDirect encodes a direct [object.ID] reference record.
	RefTypeDirect RefRecordType = 1
	// RefTypePeeled encodes a direct [object.ID] reference record with a cached peeled target ID.
	RefTypePeeled RefRecordType = 2
	// RefTypeSymbolic encodes a symbolic target reference record.
	RefTypeSymbolic RefRecordType = 3
)

// RefRecord is one decoded or pending reftable 'r' reference record.
type RefRecord struct {
	Name        string
	UpdateIndex uint64
	Type        RefRecordType
	ID          object.ID
	PeeledID    object.ID
	Target      string
}

// ToSnapshotEntry converts a non-deleted RefRecord into a [reference.SnapshotEntry]
// under v (or wire-only framing when v is nil), projecting invalid names,
// null object IDs, or out-of-domain symbolic targets as Broken entries and
// propagating operational validator errors unchanged.
func (r RefRecord) ToSnapshotEntry(ctx context.Context, v reference.Validator) (reference.SnapshotEntry, error) {
	excluded := !reference.IncludeInScan(v, r.Name)
	nameObj, err := reference.NewName(r.Name)
	if err != nil {
		return reference.SnapshotEntry{Broken: true, BrokenDetail: err.Error(), RawBytes: []byte(r.Name)}, nil
	}
	var val reference.Value
	switch r.Type {
	case RefTypeDirect:
		var dErr error
		val, dErr = reference.NewDirect(r.ID)
		if dErr != nil {
			return reference.SnapshotEntry{Broken: true, BrokenDetail: dErr.Error(), RawBytes: r.ID.RawBytes()}, nil
		}
	case RefTypePeeled:
		var pErr error
		val, pErr = reference.NewDirectPeeled(r.ID, r.PeeledID)
		if pErr != nil {
			return reference.SnapshotEntry{Broken: true, BrokenDetail: pErr.Error(), RawBytes: r.ID.RawBytes()}, nil
		}
	case RefTypeSymbolic:
		tName, tErr := reference.NewName(r.Target)
		if tErr != nil {
			return reference.SnapshotEntry{Broken: true, BrokenDetail: tErr.Error(), RawBytes: []byte(r.Target)}, nil
		}
		var sErr error
		val, sErr = reference.NewSymbolic(tName)
		if sErr != nil {
			return reference.SnapshotEntry{Broken: true, BrokenDetail: sErr.Error(), RawBytes: []byte(r.Target)}, nil
		}
	default:
		return reference.SnapshotEntry{Broken: true, BrokenDetail: "unexpected reference record type"}, nil
	}
	if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, nameObj, v); vErr != nil {
		if !errors.Is(vErr, reference.ErrInvalidName) {
			return reference.SnapshotEntry{}, vErr
		}
		return reference.SnapshotEntry{Broken: true, ExcludedFromEach: excluded, BrokenDetail: vErr.Error(), RawBytes: []byte(r.Name)}, nil
	}
	if r.Type == RefTypeSymbolic {
		return reference.EffectiveSnapshotEntry(ctx, r.Name, reference.SnapshotEntry{Value: val, ExcludedFromEach: excluded, RawBytes: []byte(r.Target)}, v)
	}
	return reference.SnapshotEntry{Value: val, ExcludedFromEach: excluded}, nil
}

// ToRef converts a non-deleted RefRecord into an enumerated [reference.Ref] under v.
func (r RefRecord) ToRef(ctx context.Context, v reference.Validator) (reference.Ref, error) {
	var vName reference.Name
	if nameObj, err := reference.NewName(r.Name); err == nil {
		vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, nameObj, v)
		if vErr == nil {
			vName = nameObj
		} else if !errors.Is(vErr, reference.ErrInvalidName) {
			return reference.Ref{}, vErr
		}
	}
	se, err := r.ToSnapshotEntry(ctx, v)
	if err != nil {
		return reference.Ref{}, err
	}
	if se.Broken {
		return reference.Ref{
			Name:         r.Name,
			ValidName:    vName,
			Broken:       true,
			BrokenDetail: se.BrokenDetail,
			RawBytes:     se.RawBytes,
		}, nil
	}
	return reference.Ref{
		Name:      r.Name,
		ValidName: vName,
		Value:     se.Value,
	}, nil
}

// LogRecordType encodes a reftable 'g' record's 3-bit value type.
type LogRecordType uint8

const (
	// LogTypeDelete encodes a reflog deletion tombstone record.
	LogTypeDelete LogRecordType = 0
	// LogTypeEntry encodes a reflog history entry record.
	LogTypeEntry LogRecordType = 1
)

// LogRecord is one decoded or pending reftable 'g' log record.
type LogRecord struct {
	Name              string
	UpdateIndex       uint64
	Type              LogRecordType
	Entry             reflog.Entry
	IsExistenceMarker bool
}

// HistoryRecordUncompressedSize returns the complete single-block uncompressed byte
// size of a type-1 log record for refName, including the repository format's table
// header, 4-byte block header, key encoding, value fields, one 3-byte restart offset,
// and 2-byte restart count.
func HistoryRecordUncompressedSize(
	format object.Format,
	refName string,
	entry reflog.Entry,
	isExistenceMarker bool,
) int {
	hdrLen := HeaderSizeForFormat(format)
	keyLen := len(refName) + 9
	prefixAndSuffix := 1 + varint.Len((uint64(keyLen)<<3)|uint64(LogTypeEntry)) + keyLen

	rawSize := format.RawSize()
	if isExistenceMarker {
		// old+new raw IDs + 0 name + 0 email + 0 sec + 2B zone + 0 msg
		valLen := 2*rawSize + 1 + 1 + 1 + 2 + 1
		return hdrLen + 4 + prefixAndSuffix + valLen + 5
	}
	cName := entry.Committer.Name
	cEmail := entry.Committer.Email
	msgWireLen := len(entry.Message) + 1 // trailing LF
	var sec uint64
	if entry.Committer.When.Seconds > 0 {
		sec = uint64(entry.Committer.When.Seconds)
	}
	valLen := 2*rawSize +
		varint.Len(uint64(len(cName))) + len(cName) +
		varint.Len(uint64(len(cEmail))) + len(cEmail) +
		varint.Len(sec) + 2 +
		varint.Len(uint64(msgWireLen)) + msgWireLen
	return hdrLen + 4 + prefixAndSuffix + valLen + 5
}

// ValidateHistoryEntry checks [reflog.ValidateEntry] and the reftable
// 16,770,000-byte single-block uncompressed record bound.
func ValidateHistoryEntry(format object.Format, name reference.Name, entry reflog.Entry) error {
	if err := reflog.ValidateEntry(format, name, entry, 0); err != nil {
		return err
	}
	if HistoryRecordUncompressedSize(format, name.String(), entry, false) > MaxHistoryRecordBytes {
		return &reflog.InvalidHistoryEntryError{
			Name:   name,
			Entry:  entry,
			Reason: "uncompressed reftable log record exceeds 16770000 bytes",
		}
	}
	return nil
}

// encodeLogKey constructs "name\x00" + bigEndian(^updateIndex).
func encodeLogKey(name string, updateIndex uint64) []byte {
	out := make([]byte, len(name)+9)
	copy(out, name)
	out[len(name)] = 0
	binary.BigEndian.PutUint64(out[len(name)+1:], ^updateIndex)
	return out
}

// decodeLogKey splits a 'g' record key into its reference name and update index.
func decodeLogKey(key []byte) (name string, updateIndex uint64, ok bool) {
	if len(key) < 9 {
		return "", 0, false
	}
	nulPos := len(key) - 9
	if key[nulPos] != 0 || bytes.IndexByte(key[:nulPos], 0) >= 0 {
		return "", 0, false
	}
	inv := binary.BigEndian.Uint64(key[nulPos+1:])
	return string(key[:nulPos]), ^inv, true
}

// encodeTZOffset converts offsetMinutes in [-5999, 5999] into Git's reftable
// signed decimal ±HHMM int16 representation.
func encodeTZOffset(offsetMinutes int16) int16 {
	neg := offsetMinutes < 0
	abs := int(offsetMinutes)
	if neg {
		abs = -abs
	}
	hhmm := int16((abs/60)*100 + (abs % 60))
	if neg {
		return -hhmm
	}
	return hhmm
}

// decodeTZOffset converts a reftable signed decimal ±HHMM int16 into whole minutes,
// rejecting hours > 99, minutes >= 60, or math.MinInt16.
func decodeTZOffset(raw int16) (int16, bool) {
	v := int(raw)
	neg := v < 0
	if neg {
		v = -v
	}
	hh := v / 100
	mm := v % 100
	if hh > 99 || mm >= 60 {
		return 0, false
	}
	mins := int16(hh*60 + mm)
	if neg {
		return -mins, true
	}
	return mins, true
}
