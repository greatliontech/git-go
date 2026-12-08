package reftable

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestLogKeyAndTimezoneInternal(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reftable-log-key")

	// Log key round-trip and malformed rejections.
	k1 := encodeLogKey("refs/heads/main", 1)
	k2 := encodeLogKey("refs/heads/main", 2)
	if bytes.Compare(k2, k1) >= 0 {
		t.Fatal("newer updateIndex must sort before older updateIndex")
	}
	name, uIdx, ok := decodeLogKey(k2)
	if !ok || name != "refs/heads/main" || uIdx != 2 {
		t.Fatalf("decodeLogKey = (%q, %d, %v)", name, uIdx, ok)
	}
	for _, badKey := range [][]byte{
		nil,
		[]byte("short"),
		append([]byte("bad\x00name\x00"), make([]byte, 8)...),
		[]byte("nonul123456789"),
	} {
		if _, _, ok := decodeLogKey(badKey); ok {
			t.Fatalf("decodeLogKey(%q) succeeded", badKey)
		}
	}

	// Timezone ±HHMM encoding/decoding.
	tzCases := []struct {
		mins int16
		hhmm int16
	}{
		{0, 0},
		{150, 230},
		{-450, -730},
		{5999, 9959},
		{-5999, -9959},
	}
	for _, tc := range tzCases {
		raw := encodeTZOffset(tc.mins)
		if raw != tc.hhmm {
			t.Fatalf("encodeTZOffset(%d) = %d, want %d", tc.mins, raw, tc.hhmm)
		}
		gotMins, ok := decodeTZOffset(raw)
		if !ok || gotMins != tc.mins {
			t.Fatalf("decodeTZOffset(%d) = (%d, %v), want (%d, true)", raw, gotMins, ok, tc.mins)
		}
	}
	for _, badTZ := range []int16{60, -60, 160, -160, 10000, -10000, math.MinInt16} {
		if _, ok := decodeTZOffset(badTZ); ok {
			t.Fatalf("decodeTZOffset(%d) succeeded", badTZ)
		}
	}
}

func TestHistoryBoundsAndRefRecordProjection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reftable-history-size")

	ctx := context.Background()
	id1 := mustID(t, object.SHA1, strings.Repeat("1", 40))
	id2 := mustID(t, object.SHA1, strings.Repeat("2", 40))
	nullID := mustNullID(t, object.SHA1)

	// RefRecord.ToSnapshotEntry and ToRef across direct, peeled, symbolic, and broken cases.
	rDir := RefRecord{Name: "refs/heads/main", UpdateIndex: 1, Type: RefTypeDirect, ID: id1}
	if ref, err := rDir.ToRef(ctx, nil); err != nil || ref.Broken || ref.Value.TargetID() != id1 {
		t.Fatalf("ToRef direct = (%+v, %v)", ref, err)
	}
	rPeel := RefRecord{Name: "refs/tags/v1", UpdateIndex: 1, Type: RefTypePeeled, ID: id1, PeeledID: id2}
	if ref, err := rPeel.ToRef(ctx, nil); err != nil || ref.Broken {
		t.Fatalf("ToRef peeled = (%+v, %v)", ref, err)
	}
	rSym := RefRecord{Name: "HEAD", UpdateIndex: 1, Type: RefTypeSymbolic, Target: "refs/heads/main"}
	if ref, err := rSym.ToRef(ctx, nil); err != nil || ref.Broken || !ref.Value.IsSymbolic() {
		t.Fatalf("ToRef symbolic = (%+v, %v)", ref, err)
	}
	rNull := RefRecord{Name: "refs/heads/null", UpdateIndex: 1, Type: RefTypeDirect, ID: nullID}
	if ref, err := rNull.ToRef(ctx, nil); err != nil || !ref.Broken {
		t.Fatalf("ToRef null direct = (%+v, %v), want Broken", ref, err)
	}
	rDel := RefRecord{Name: "refs/heads/del", UpdateIndex: 1, Type: RefTypeDelete}
	if se, err := rDel.ToSnapshotEntry(ctx, nil); err != nil || !se.Broken {
		t.Fatalf("ToSnapshotEntry delete = (%+v, %v), want Broken", se, err)
	}

	// Verify HistoryRecordUncompressedSize matches the exact inflated 'g' block size in both formats,
	// and ValidateHistoryEntry enforces the 16,770,000-byte single-block bound (REQ-reftable-history-size).
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		id := mustID(t, format, strings.Repeat("a", format.HexSize()))
		entry := reflog.Entry{
			OldID:     mustNullID(t, format),
			NewID:     id,
			Committer: testIdent(1_700_000_000, -330),
			Message:   "commit: initial",
		}
		wantSize := HistoryRecordUncompressedSize(format, "refs/heads/main", entry, false)
		tbl, err := WriteTable(format, 1, 1, nil, []LogRecord{
			{Name: "refs/heads/main", UpdateIndex: 1, Type: LogTypeEntry, Entry: entry},
		}, WriterOptions{})
		if err != nil {
			t.Fatalf("WriteTable(%s): %v", format, err)
		}
		hdrOff := HeaderSizeForFormat(format)
		gotInflated := int(uint32(tbl[hdrOff+1])<<16 | uint32(tbl[hdrOff+2])<<8 | uint32(tbl[hdrOff+3]))
		if gotInflated != wantSize {
			t.Fatalf("format %s inflated size = %d, HistoryRecordUncompressedSize = %d", format, gotInflated, wantSize)
		}

		markerSize := HistoryRecordUncompressedSize(format, "refs/heads/main", reflog.Entry{}, true)
		markerTbl, err := WriteTable(format, 1, 1, nil, []LogRecord{
			{Name: "refs/heads/main", UpdateIndex: 1, Type: LogTypeEntry, IsExistenceMarker: true},
		}, WriterOptions{})
		if err != nil {
			t.Fatalf("WriteTable marker(%s): %v", format, err)
		}
		gotMarkerInflated := int(uint32(markerTbl[hdrOff+1])<<16 | uint32(markerTbl[hdrOff+2])<<8 | uint32(markerTbl[hdrOff+3]))
		if gotMarkerInflated != markerSize {
			t.Fatalf("format %s marker inflated = %d, want %d", format, gotMarkerInflated, markerSize)
		}
	}

	// Exact boundary check at MaxHistoryRecordBytes = 16,770,000.
	refName := reference.MustNewName("refs/heads/main")
	baseEntry := reflog.Entry{
		OldID:     nullID,
		NewID:     id1,
		Committer: testIdent(1_700_000_000, 0),
	}
	approxMsgLen := MaxHistoryRecordBytes - HistoryRecordUncompressedSize(object.SHA1, refName.String(), baseEntry, false) - 4
	for HistoryRecordUncompressedSize(object.SHA1, refName.String(), reflog.Entry{
		OldID: baseEntry.OldID, NewID: baseEntry.NewID, Committer: baseEntry.Committer,
		Message: strings.Repeat("x", approxMsgLen),
	}, false) < MaxHistoryRecordBytes {
		approxMsgLen++
	}
	exactEntry := baseEntry
	exactEntry.Message = strings.Repeat("x", approxMsgLen)
	if got := HistoryRecordUncompressedSize(object.SHA1, refName.String(), exactEntry, false); got != MaxHistoryRecordBytes {
		t.Fatalf("boundary size = %d, want %d", got, MaxHistoryRecordBytes)
	}
	if err := ValidateHistoryEntry(object.SHA1, refName, exactEntry); err != nil {
		t.Fatalf("ValidateHistoryEntry at exact MaxHistoryRecordBytes failed: %v", err)
	}
	overEntry := baseEntry
	overEntry.Message = strings.Repeat("x", approxMsgLen+1)
	if err := ValidateHistoryEntry(object.SHA1, refName, overEntry); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("ValidateHistoryEntry at MaxHistoryRecordBytes+1 = %v, want ErrInvalidHistoryEntry", err)
	}
}

func TestLogKeyAndTZRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		name := rapid.StringMatching(`refs/heads/[a-z0-9_-]{1,16}`).Draw(rt, "name")
		u1 := rapid.Uint64().Draw(rt, "u1")
		u2 := rapid.Uint64().Draw(rt, "u2")

		k1 := encodeLogKey(name, u1)
		gotName, gotU1, ok := decodeLogKey(k1)
		if !ok || gotName != name || gotU1 != u1 {
			rt.Fatalf("decodeLogKey round-trip = (%q, %d, %v), want (%q, %d, true)", gotName, gotU1, ok, name, u1)
		}
		k2 := encodeLogKey(name, u2)
		if u1 > u2 && bytes.Compare(k1, k2) >= 0 {
			rt.Fatalf("expected newer updateIndex %d to sort before %d", u1, u2)
		}

		mins := int16(rapid.IntRange(-5999, 5999).Draw(rt, "mins"))
		rawTZ := encodeTZOffset(mins)
		gotMins, ok := decodeTZOffset(rawTZ)
		if !ok || gotMins != mins {
			rt.Fatalf("TZ round-trip(%d -> %d) = (%d, %v)", mins, rawTZ, gotMins, ok)
		}
	})
}
