package reftable

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"strings"
	"testing"
)

func TestStackReaderOverlayHistoryAndObjectIndex(t *testing.T) {
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, strings.Repeat("1", 40))
	id2 := mustID(t, object.SHA1, strings.Repeat("2", 40))
	id3 := mustID(t, object.SHA1, strings.Repeat("3", 40))
	// Prefix-colliding ID sharing leading bytes with id2 (REQ-reftable-obj-match).
	id2Collision := mustID(t, object.SHA1, strings.Repeat("2", 38)+"ff")

	// Table 1 (updateIndex 1..2): main=id1, oldbranch=id2, foo=id1 (native 1-level operand),
	// logs for foo@1, FOO@1, main@2, main@1, stash@1 (existence marker).
	t1Bytes, err := WriteTable(object.SHA1, 1, 2, []RefRecord{
		{Name: "HEAD", UpdateIndex: 1, Type: RefTypeSymbolic, Target: "refs/heads/main"},
		{Name: "foo", UpdateIndex: 1, Type: RefTypeDirect, ID: id1},
		{Name: "refs/heads/main", UpdateIndex: 2, Type: RefTypeDirect, ID: id1},
		{Name: "refs/heads/old", UpdateIndex: 1, Type: RefTypeDirect, ID: id2},
	}, []LogRecord{
		{
			Name: "FOO", UpdateIndex: 1, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: mustNullID(t, object.SHA1), NewID: id1, Committer: testIdent(90, 0), Message: "scratch-upper"},
		},
		{
			Name: "foo", UpdateIndex: 1, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: mustNullID(t, object.SHA1), NewID: id1, Committer: testIdent(95, 0), Message: "scratch-lower"},
		},
		{
			Name: "refs/heads/main", UpdateIndex: 2, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: id1, NewID: id1, Committer: testIdent(100, 0), Message: "second-by-idx"},
		},
		{
			// Newer timestamp at older updateIndex 1: History MUST return index 2 before index 1 (REQ-reftable-log-order).
			Name: "refs/heads/main", UpdateIndex: 1, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: mustNullID(t, object.SHA1), NewID: id1, Committer: testIdent(9999, 0), Message: "first-by-idx"},
		},
		{
			Name: "refs/stash", UpdateIndex: 1, Type: LogTypeEntry, IsExistenceMarker: true,
		},
	}, DefaultWriterOptions())
	if err != nil {
		t.Fatalf("WriteTable t1: %v", err)
	}

	// Table 2 (empty table at updateIndex 2..2, allowed between non-empty tables).
	tEmptyBytes, err := WriteTable(object.SHA1, 2, 2, nil, nil, WriterOptions{})
	if err != nil {
		t.Fatalf("WriteTable empty: %v", err)
	}

	// Table 3 (updateIndex 3..3): main updated to id3, old deleted, log main@2 tombstoned.
	t3Bytes, err := WriteTable(object.SHA1, 3, 3, []RefRecord{
		{Name: "refs/heads/collision", UpdateIndex: 3, Type: RefTypeDirect, ID: id2Collision},
		{Name: "refs/heads/main", UpdateIndex: 3, Type: RefTypeDirect, ID: id3},
		{Name: "refs/heads/old", UpdateIndex: 3, Type: RefTypeDelete},
	}, []LogRecord{
		{
			Name: "refs/heads/main", UpdateIndex: 3, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: id1, NewID: id3, Committer: testIdent(200, 0), Message: "third-by-idx"},
		},
		{
			Name: "refs/heads/main", UpdateIndex: 2, Type: LogTypeDelete,
		},
	}, DefaultWriterOptions())
	if err != nil {
		t.Fatalf("WriteTable t3: %v", err)
	}

	tr1, _ := OpenTable(bytes.NewReader(t1Bytes), int64(len(t1Bytes)), object.SHA1)
	trEmpty, _ := OpenTable(bytes.NewReader(tEmptyBytes), int64(len(tEmptyBytes)), object.SHA1)
	tr3, _ := OpenTable(bytes.NewReader(t3Bytes), int64(len(t3Bytes)), object.SHA1)

	// Overlapping non-empty tables must fail REQ-reftable-stack-order.
	if _, err := NewStackReader(object.SHA1, []StackTable{
		{Name: "t3.ref", Reader: tr3},
		{Name: "t1.ref", Reader: tr1},
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("NewStackReader out-of-order err = %v, want ErrCorrupt", err)
	}

	sr, err := NewStackReader(object.SHA1, []StackTable{
		{Name: "t1.ref", Reader: tr1},
		{Name: "empty.ref", Reader: trEmpty},
		{Name: "t3.ref", Reader: tr3},
	})
	if err != nil {
		t.Fatalf("NewStackReader: %v", err)
	}
	if sr.MaxUpdateIndex() != 3 || len(sr.Tables()) != 3 {
		t.Fatalf("unexpected stack reader metadata: max=%d tables=%d", sr.MaxUpdateIndex(), len(sr.Tables()))
	}

	// Tombstoned reference returns ErrNotExist rather than falling through to t1 (REQ-reftable-stack-overlay).
	if _, err := sr.Lookup(ctx, reference.MustNewName("refs/heads/old")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Lookup(deleted old) = %v, want ErrNotExist", err)
	}
	// Updated reference returns t3 value.
	mainVal, err := sr.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || mainVal.TargetID() != id3 {
		t.Fatalf("Lookup(main) = (%v, %v), want %v", mainVal, err, id3)
	}

	// Zero-validator StackReader enforces wire framing only: wire-invalid names fail
	// BEFORE cancellation (REQ-reference-invalid-first), while custom names ("foo", "FOO")
	// are admitted in Lookup, Snapshot, Each, HistoryNames, and RefsForObject.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := sr.Lookup(cancelCtx, reference.RawName("bad\nwire")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("wire-invalid Lookup on cancelled ctx = %v, want ErrInvalidName", err)
	}
	if _, err := sr.History(cancelCtx, reference.RawName("bad\nwire")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("wire-invalid History on cancelled ctx = %v, want ErrInvalidName", err)
	}
	if _, err := sr.HasHistory(cancelCtx, reference.RawName("bad\nwire")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("wire-invalid HasHistory on cancelled ctx = %v, want ErrInvalidName", err)
	}
	if sr.Validator() != nil {
		t.Fatalf("expected nil Validator() by default, got %v", sr.Validator())
	}
	if fooRawVal, err := sr.Lookup(ctx, reference.MustNewName("foo")); err != nil || fooRawVal.TargetID() != id1 {
		t.Fatalf("zero-validator Lookup(foo) = (%v, %v), want %v", fooRawVal, err, id1)
	}
	var zeroListed []string
	if err := sr.Each(ctx, "", func(r reference.Ref) error {
		zeroListed = append(zeroListed, r.Name)
		return nil
	}); err != nil {
		t.Fatalf("zero-validator Each: %v", err)
	}
	if strings.Join(zeroListed, ",") != "HEAD,foo,refs/heads/collision,refs/heads/main" {
		t.Fatalf("zero-validator Each listed = %v", zeroListed)
	}
	if zeroHNames, err := sr.HistoryNames(ctx); err != nil || len(zeroHNames) != 4 {
		t.Fatalf("zero-validator HistoryNames = (%v, %v), want 4 entries including FOO and foo", zeroHNames, err)
	}
	if zeroRefsForID1, err := sr.RefsForObject(ctx, id1); err != nil || len(zeroRefsForID1) != 1 || zeroRefsForID1[0].String() != "foo" {
		t.Fatalf("zero-validator RefsForObject(id1) = (%v, %v), want [foo]", zeroRefsForID1, err)
	}

	// Opt-in policy validator rejects "foo" BEFORE cancellation, marks "foo" Broken+ExcludedFromEach
	// in Snapshot, and filters non-member operands from Each, HistoryNames, and RefsForObject,
	// while native-like validator admits "foo" in Lookup/History while still filtering scans via IncludeInScan.
	srPolicy := sr.WithValidator(mockGitPolicyValidator{allowOneLevel: false})
	srNative := sr.WithValidator(mockGitPolicyValidator{allowOneLevel: true})
	if srPolicy.Validator() == nil || srNative.Validator() == nil {
		t.Fatalf("unexpected Validator() state: policy=%v native=%v", srPolicy.Validator(), srNative.Validator())
	}
	if _, err := srPolicy.Lookup(cancelCtx, reference.RawName("foo")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("policy Lookup(foo) on cancelled ctx = %v, want ErrInvalidName", err)
	}
	if _, err := srPolicy.History(cancelCtx, reference.RawName("foo")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("policy History(foo) on cancelled ctx = %v, want ErrInvalidName", err)
	}
	if _, err := srPolicy.HasHistory(cancelCtx, reference.RawName("foo")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("policy HasHistory(foo) on cancelled ctx = %v, want ErrInvalidName", err)
	}
	fooVal, err := srNative.Lookup(ctx, reference.RawName("foo"))
	if err != nil || fooVal.TargetID() != id1 {
		t.Fatalf("native Lookup(foo) = (%v, %v), want %v", fooVal, err, id1)
	}
	fooHist, err := srNative.History(ctx, reference.RawName("foo"))
	if err != nil || len(fooHist) != 1 || fooHist[0].Message != "scratch-lower" {
		t.Fatalf("native History(foo) = (%v, %v)", fooHist, err)
	}
	// Broken native operand ("FOO" with null ID) projects value-level RawBytes (20B) under ToRef with native validator.
	brokenFOO, toRefErr := (RefRecord{
		Name: "FOO", UpdateIndex: 3, Type: RefTypeDirect, ID: mustNullID(t, object.SHA1),
	}).ToRef(ctx, srNative.Validator())
	if toRefErr != nil || !brokenFOO.Broken || brokenFOO.ValidName.String() != "FOO" || len(brokenFOO.RawBytes) != 20 {
		t.Fatalf("ToRef(FOO, native) = (%+v, %v), want Broken with ValidName=FOO and 20B RawBytes", brokenFOO, toRefErr)
	}
	opBoom := errors.New("stored target validator failure")
	srBoom := sr.WithValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpStoredTarget {
			return opBoom
		}
		return nil
	}))
	if _, err := srBoom.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(err, opBoom) || errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("srBoom.Lookup(HEAD) = %v, want %v without ErrCorrupt", err, opBoom)
	}
	if err := srBoom.Each(ctx, "", func(reference.Ref) error { return nil }); !errors.Is(err, opBoom) || errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("srBoom.Each = %v, want %v without ErrCorrupt", err, opBoom)
	}
	if _, err := srBoom.Snapshot(ctx); !errors.Is(err, opBoom) || errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("srBoom.Snapshot = %v, want %v without ErrCorrupt", err, opBoom)
	}

	snapPolicy, err := srPolicy.Snapshot(ctx)
	if err != nil || len(snapPolicy) != 4 || !snapPolicy["foo"].Broken || !snapPolicy["foo"].ExcludedFromEach {
		t.Fatalf("policy Snapshot = (%v, %v), want 4 entries with foo marked Broken+ExcludedFromEach", snapPolicy, err)
	}
	snapNative, err := srNative.Snapshot(ctx)
	if err != nil || len(snapNative) != 4 || snapNative["foo"].Broken || !snapNative["foo"].ExcludedFromEach || snapNative["foo"].Value.TargetID() != id1 {
		t.Fatalf("native Snapshot = (%v, %v), want 4 entries with valid ExcludedFromEach foo=%v", snapNative, err, id1)
	}

	var listed []string
	if err := srPolicy.Each(ctx, "", func(r reference.Ref) error {
		listed = append(listed, r.Name)
		return nil
	}); err != nil {
		t.Fatalf("Each: %v", err)
	}
	if strings.Join(listed, ",") != "HEAD,refs/heads/collision,refs/heads/main" {
		t.Fatalf("Each listed = %v", listed)
	}

	// History overlay & ordering: main@2 was deleted in t3, leaving [main@3, main@1] in descending UpdateIndex order.
	hist, err := srPolicy.History(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || len(hist) != 2 || hist[0].Message != "third-by-idx" || hist[1].Message != "first-by-idx" {
		t.Fatalf("History(main) = (%v, %v)", hist, err)
	}

	// Existence marker on refs/stash: HasHistory == true, History == empty, HistoryNames includes refs/stash
	// while excluding non-member native operands ("FOO", "foo") under opt-in EnumerationFilter.
	hasStash, err := srPolicy.HasHistory(ctx, reference.MustNewName("refs/stash"))
	if err != nil || !hasStash {
		t.Fatalf("HasHistory(refs/stash) = (%v, %v), want true", hasStash, err)
	}
	stashHist, err := srPolicy.History(ctx, reference.MustNewName("refs/stash"))
	if err != nil || len(stashHist) != 0 {
		t.Fatalf("History(refs/stash) = (%v, %v), want empty", stashHist, err)
	}
	hNames, err := srPolicy.HistoryNames(ctx)
	if err != nil || len(hNames) != 2 || hNames[0].String() != "refs/heads/main" || hNames[1].String() != "refs/stash" {
		t.Fatalf("HistoryNames = (%v, %v), want [refs/heads/main refs/stash]", hNames, err)
	}
	for _, hn := range hNames {
		if _, err := srPolicy.History(ctx, hn); err != nil {
			t.Fatalf("History(%q) from HistoryNames failed: %v", hn, err)
		}
	}

	// Wire-corrupt stored log key (containing LF) fails HistoryNames with ErrCorrupt,
	// whereas a policy-rejected wire-valid log key ("refs/heads/bad..name") is returned
	// when Validator == nil and skipped cleanly when the bound validator rejects it.
	wireBadLogTbl, err := WriteTable(object.SHA1, 1, 1, nil, []LogRecord{
		{Name: "refs/heads/bad\nname", UpdateIndex: 1, Type: LogTypeEntry, IsExistenceMarker: true},
	}, WriterOptions{})
	if err != nil {
		t.Fatalf("WriteTable wireBadLogTbl: %v", err)
	}
	trWireBadLog, _ := OpenTable(bytes.NewReader(wireBadLogTbl), int64(len(wireBadLogTbl)), object.SHA1)
	srWireBadLog, _ := NewStackReader(object.SHA1, []StackTable{{Name: "wirebad.ref", Reader: trWireBadLog}})
	if _, err := srWireBadLog.HistoryNames(ctx); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("HistoryNames on wire-corrupt log key = %v, want ErrCorrupt", err)
	}

	badLogTbl, err := WriteTable(object.SHA1, 1, 1, nil, []LogRecord{
		{Name: "refs/heads/bad..name", UpdateIndex: 1, Type: LogTypeEntry, IsExistenceMarker: true},
	}, WriterOptions{})
	if err != nil {
		t.Fatalf("WriteTable badLogTbl: %v", err)
	}
	trBadLog, _ := OpenTable(bytes.NewReader(badLogTbl), int64(len(badLogTbl)), object.SHA1)
	srBadLog, _ := NewStackReader(object.SHA1, []StackTable{{Name: "badlog.ref", Reader: trBadLog}})
	if gotZeroBad, err := srBadLog.HistoryNames(ctx); err != nil || len(gotZeroBad) != 1 || gotZeroBad[0].String() != "refs/heads/bad..name" {
		t.Fatalf("zero-validator HistoryNames on refs/heads/bad..name = (%v, %v), want [refs/heads/bad..name]", gotZeroBad, err)
	}
	if gotPolicyBad, err := srBadLog.WithValidator(mockGitPolicyValidator{}).HistoryNames(ctx); err != nil || len(gotPolicyBad) != 0 {
		t.Fatalf("policy HistoryNames on refs/heads/bad..name = (%v, %v), want empty nil", gotPolicyBad, err)
	}

	// RefsForObject excludes shadowed id1 (main moved to id3, foo excluded by IncludeInScan) and deleted id2.
	if got, err := srPolicy.RefsForObject(ctx, id1); err != nil || len(got) != 0 {
		t.Fatalf("RefsForObject(shadowed id1) = (%v, %v), want empty", got, err)
	}
	if got, err := srPolicy.RefsForObject(ctx, id2); err != nil || len(got) != 0 {
		t.Fatalf("RefsForObject(deleted/colliding id2) = (%v, %v), want empty", got, err)
	}
	if got, err := sr.RefsForObject(ctx, id3); err != nil || len(got) != 1 || got[0].String() != "refs/heads/main" {
		t.Fatalf("RefsForObject(id3) = (%v, %v), want [refs/heads/main]", got, err)
	}
	// Invalid/null/mismatched ID precedence before cancelled ctx on both TableReader and StackReader.
	nullSHA1 := mustNullID(t, object.SHA1)
	sha256ID := mustID(t, object.SHA256, strings.Repeat("a", 64))
	for _, badID := range []object.ID{{}, nullSHA1} {
		if _, err := sr.RefsForObject(cancelCtx, badID); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("StackReader.RefsForObject(%v) on cancelled ctx = %v, want ErrInvalidLookupArgument", badID, err)
		}
		if _, err := tr1.RefsForObject(cancelCtx, badID); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("TableReader.RefsForObject(%v) on cancelled ctx = %v, want ErrInvalidLookupArgument", badID, err)
		}
	}
	if _, err := sr.RefsForObject(cancelCtx, sha256ID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("StackReader.RefsForObject(sha256 on sha1) on cancelled ctx = %v, want ErrFormatMismatch", err)
	}
	if _, err := tr1.RefsForObject(cancelCtx, sha256ID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("TableReader.RefsForObject(sha256 on sha1) on cancelled ctx = %v, want ErrFormatMismatch", err)
	}
}

func FuzzReftableRoundTripStackAndCompaction(f *testing.F) {
	f.Add([]byte("alpha"), "commit: first", "commit: second", uint8(0), true)
	f.Add([]byte{0xab, 0xcd, 0xef, 0x01}, "", "amend\twith-tab", uint8(1), false)
	f.Add([]byte{0x00, 0xff, 0x12}, "line1\rcarriage-return", "update", uint8(2), true)

	msgSanitizer := strings.NewReplacer("\x00", "", "\n", " ")
	ctx := context.Background()
	f.Fuzz(func(t *testing.T, seed []byte, rawMsg1, rawMsg2 string, mode uint8, deleteOld bool) {
		msg1 := msgSanitizer.Replace(rawMsg1)
		msg2 := msgSanitizer.Replace(rawMsg2)
		if len(msg1) > 2048 {
			msg1 = msg1[:2048]
		}
		if len(msg2) > 2048 {
			msg2 = msg2[:2048]
		}

		format := object.SHA1
		if mode&1 != 0 {
			format = object.SHA256
		}
		rawLen := format.RawSize()
		bufA := make([]byte, rawLen)
		bufA[0] = 0x10
		copy(bufA[1:], seed)
		if bufA[rawLen-1] == 0 {
			bufA[rawLen-1] = 0x01
		}
		// Prefix-colliding distinct ID sharing the first rawLen-1 bytes with idA (REQ-reftable-obj-match).
		bufACollide := bytes.Clone(bufA)
		bufACollide[rawLen-1] ^= 0xff
		if bytes.Equal(bufACollide, make([]byte, rawLen)) {
			bufACollide[0] = 0x22
		}
		bufB := bytes.Clone(bufA)
		bufB[0] ^= 0x40

		idA, err := object.IDFromRawBytes(format, bufA)
		if err != nil {
			t.Fatalf("IDFromRawBytes A: %v", err)
		}
		idACollide, err := object.IDFromRawBytes(format, bufACollide)
		if err != nil {
			t.Fatalf("IDFromRawBytes ACollide: %v", err)
		}
		idB, err := object.IDFromRawBytes(format, bufB)
		if err != nil {
			t.Fatalf("IDFromRawBytes B: %v", err)
		}
		nullID := mustNullID(t, format)

		opts := DefaultWriterOptions()
		if mode&4 != 0 {
			opts.WriteObjectIndex = false
		}
		if mode&2 != 0 {
			opts.BlockSize = 220
			opts.RestartInterval = 2
		}

		// Base table (updateIndex 1..2): two distinct log entries on refs/heads/main (REQ-reftable-log-key-identity, REQ-reftable-log-message),
		// plus refs/heads/old -> idA and refs/heads/collider -> idACollide.
		tBaseBytes, err := WriteTable(format, 1, 2, []RefRecord{
			{Name: "refs/heads/collider", UpdateIndex: 1, Type: RefTypeDirect, ID: idACollide},
			{Name: "refs/heads/main", UpdateIndex: 2, Type: RefTypeDirect, ID: idA},
			{Name: "refs/heads/old", UpdateIndex: 1, Type: RefTypeDirect, ID: idB},
		}, []LogRecord{
			{
				Name: "refs/heads/main", UpdateIndex: 2, Type: LogTypeEntry,
				Entry: reflog.Entry{OldID: idA, NewID: idA, Committer: testIdent(200, 0), Message: msg2},
			},
			{
				Name: "refs/heads/main", UpdateIndex: 1, Type: LogTypeEntry,
				Entry: reflog.Entry{OldID: nullID, NewID: idA, Committer: testIdent(100, 0), Message: msg1},
			},
		}, opts)
		if err != nil {
			t.Fatalf("WriteTable base: %v", err)
		}

		var topRefs []RefRecord
		var topLogs []LogRecord
		if deleteOld {
			topRefs = append(topRefs, RefRecord{Name: "refs/heads/old", UpdateIndex: 3, Type: RefTypeDelete})
			topLogs = append(topLogs, LogRecord{Name: "refs/heads/main", UpdateIndex: 1, Type: LogTypeDelete})
		} else {
			topRefs = append(topRefs, RefRecord{Name: "refs/heads/old", UpdateIndex: 3, Type: RefTypeDirect, ID: idA})
		}
		tTopBytes, err := WriteTable(format, 3, 3, topRefs, topLogs, opts)
		if err != nil {
			t.Fatalf("WriteTable top: %v", err)
		}

		trBase, err := OpenTable(bytes.NewReader(tBaseBytes), int64(len(tBaseBytes)), format)
		if err != nil {
			t.Fatalf("OpenTable base: %v", err)
		}
		trTop, err := OpenTable(bytes.NewReader(tTopBytes), int64(len(tTopBytes)), format)
		if err != nil {
			t.Fatalf("OpenTable top: %v", err)
		}
		if err := trBase.ValidateAllSections(ctx); err != nil {
			t.Fatalf("ValidateAllSections base: %v", err)
		}
		if err := trTop.ValidateAllSections(ctx); err != nil {
			t.Fatalf("ValidateAllSections top: %v", err)
		}

		sr, err := NewStackReader(format, []StackTable{
			{Name: "base.ref", Reader: trBase},
			{Name: "top.ref", Reader: trTop},
		})
		if err != nil {
			t.Fatalf("NewStackReader: %v", err)
		}

		// REQ-reftable-obj-match: prefix collider must never match idA, and deleted old must not match idB.
		gotA, err := sr.RefsForObject(ctx, idA)
		if err != nil {
			t.Fatalf("RefsForObject(idA): %v", err)
		}
		wantACount := 1
		if !deleteOld {
			wantACount = 2
		}
		if len(gotA) != wantACount {
			t.Fatalf("RefsForObject(idA) = %v, want %d matches", gotA, wantACount)
		}
		gotCollide, err := sr.RefsForObject(ctx, idACollide)
		if err != nil || len(gotCollide) != 1 || gotCollide[0].String() != "refs/heads/collider" {
			t.Fatalf("RefsForObject(idACollide) = (%v, %v)", gotCollide, err)
		}
		gotB, err := sr.RefsForObject(ctx, idB)
		if err != nil || len(gotB) != 0 {
			t.Fatalf("RefsForObject(idB) = (%v, %v), want empty", gotB, err)
		}

		// REQ-reftable-log-key-identity & REQ-reftable-log-message: exact message preservation and key identity.
		hist, err := sr.History(ctx, reference.MustNewName("refs/heads/main"))
		if err != nil {
			t.Fatalf("History(main): %v", err)
		}
		if deleteOld {
			if len(hist) != 1 || hist[0].Message != msg2 {
				t.Fatalf("History after log@1 tombstone = %+v, want [%q]", hist, msg2)
			}
		} else {
			if len(hist) != 2 || hist[0].Message != msg2 || hist[1].Message != msg1 {
				t.Fatalf("History = %+v, want [%q, %q]", hist, msg2, msg1)
			}
		}

		// REQ-reftable-compact-tombstone: compacting top alone with dropTombstones=false above base must preserve tombstones,
		// while compacting [base, top] with dropTombstones=true at bottom of stack drops all tombstones cleanly.
		midBytes, _, _, midHas, err := MergeTablesForCompaction(ctx, format, []*TableReader{trTop}, false, opts)
		if err != nil || !midHas {
			t.Fatalf("MergeTablesForCompaction(top, drop=false) = (has=%v, err=%v)", midHas, err)
		}
		trMid, err := OpenTable(bytes.NewReader(midBytes), int64(len(midBytes)), format)
		if err != nil {
			t.Fatalf("OpenTable mid: %v", err)
		}
		srMid, err := NewStackReader(format, []StackTable{
			{Name: "base.ref", Reader: trBase},
			{Name: "mid.ref", Reader: trMid},
		})
		if err != nil {
			t.Fatalf("NewStackReader mid: %v", err)
		}
		if deleteOld {
			if _, err := srMid.Lookup(ctx, reference.MustNewName("refs/heads/old")); !errors.Is(err, reference.ErrNotExist) {
				t.Fatalf("srMid Lookup(old) = %v, want ErrNotExist (retained tombstone)", err)
			}
		}

		fullBytes, _, _, fullHas, err := MergeTablesForCompaction(ctx, format, []*TableReader{trBase, trTop}, true, opts)
		if err != nil || !fullHas {
			t.Fatalf("MergeTablesForCompaction(all, drop=true) = (has=%v, err=%v)", fullHas, err)
		}
		trFull, err := OpenTable(bytes.NewReader(fullBytes), int64(len(fullBytes)), format)
		if err != nil {
			t.Fatalf("OpenTable full: %v", err)
		}
		if deleteOld {
			if _, ok, err := trFull.LookupRefRecord(ctx, "refs/heads/old"); err != nil || ok {
				t.Fatalf("trFull LookupRefRecord(old) = (ok=%v, err=%v), want dropped tombstone", ok, err)
			}
		}
	})
}

func TestStackReaderEachAndRefsForObjectLookupValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, strings.Repeat("4", 40))
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")

	raw, err := WriteTable(object.SHA1, 1, 1,
		[]RefRecord{
			{Name: "HEAD", UpdateIndex: 1, Type: RefTypeDirect, ID: c1},
			{Name: "refs/heads/main", UpdateIndex: 1, Type: RefTypeDirect, ID: c1},
		},
		nil,
		WriterOptions{},
	)
	if err != nil {
		t.Fatalf("WriteTable: %v", err)
	}
	tr, err := OpenTable(bytes.NewReader(raw), int64(len(raw)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable: %v", err)
	}

	denyHead := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if _, err := reference.NewName(req.OriginalName.String()); err != nil {
			return err
		}
		if req.Op == reference.ValidateOpLookup && req.OriginalName == headRef {
			return &reference.InvalidNameError{Name: "HEAD", Reason: "HEAD lookup denied"}
		}
		return nil
	})
	srBase, err := NewStackReader(object.SHA1, []StackTable{{Name: "t.ref", Reader: tr}})
	if err != nil {
		t.Fatalf("NewStackReader: %v", err)
	}
	srDeny := srBase.WithValidator(denyHead)
	got := make(map[string]reference.Ref)
	if err := srDeny.Each(ctx, "", func(r reference.Ref) error {
		got[r.Name] = r
		return nil
	}); err != nil {
		t.Fatalf("srDeny.Each: %v", err)
	}
	if h := got["HEAD"]; !h.Broken || !h.ValidName.IsZero() || !h.Value.IsZero() {
		t.Fatalf("srDeny.Each[HEAD] = %+v, want Broken=true with zero ValidName/Value", h)
	}
	if m := got[mainRef.String()]; m.Broken || m.ValidName != mainRef || m.Value.TargetID() != c1 {
		t.Fatalf("srDeny.Each[main] = %+v, want valid ref", m)
	}
	names, err := srDeny.RefsForObject(ctx, c1)
	if err != nil || len(names) != 1 || names[0] != mainRef {
		t.Fatalf("srDeny.RefsForObject = (%v, %v), want [%s]", names, err, mainRef)
	}

	opErr := &reference.StorageFailureError{Path: "reftable-validator", Err: errors.New("validator unavailable")}
	srFail := srBase.WithValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup {
			return opErr
		}
		return nil
	}))
	if err := srFail.Each(ctx, "", func(reference.Ref) error { return nil }); !errors.Is(err, opErr) {
		t.Fatalf("srFail.Each = %v, want %v", err, opErr)
	}
	if _, err := srFail.RefsForObject(ctx, c1); !errors.Is(err, opErr) {
		t.Fatalf("srFail.RefsForObject = %v, want %v", err, opErr)
	}
}

func TestStackReaderEachPeeled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	commitID := mustID(t, object.SHA1, strings.Repeat("a", 40))
	tagID := mustID(t, object.SHA1, strings.Repeat("b", 40))

	raw, err := WriteTable(object.SHA1, 1, 1, []RefRecord{
		{Name: "HEAD", UpdateIndex: 1, Type: RefTypeSymbolic, Target: "refs/heads/main"},
		{Name: "refs/heads/main", UpdateIndex: 1, Type: RefTypeDirect, ID: commitID},
		{Name: "refs/tags/v1.0.0", UpdateIndex: 1, Type: RefTypePeeled, ID: tagID, PeeledID: commitID},
	}, nil, DefaultWriterOptions())
	if err != nil {
		t.Fatalf("WriteTable: %v", err)
	}
	tr, err := OpenTable(bytes.NewReader(raw), int64(len(raw)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable: %v", err)
	}
	sr, err := NewStackReader(object.SHA1, []StackTable{{Name: "t.ref", Reader: tr}})
	if err != nil {
		t.Fatalf("NewStackReader: %v", err)
	}

	var got []reference.Ref
	if err := sr.EachPeeled(ctx, "", func(r reference.Ref) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("EachPeeled: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3", len(got))
	}
	if _, ok := got[0].Value.PeeledID(); ok {
		t.Fatalf("symbolic HEAD unexpectedly reported PeeledID: %+v", got[0])
	}
	if _, ok := got[1].Value.PeeledID(); ok {
		t.Fatalf("direct branch unexpectedly reported PeeledID: %+v", got[1])
	}
	if pid, ok := got[2].Value.PeeledID(); !ok || pid != commitID || got[2].Value.TargetID() != tagID {
		t.Fatalf("peeled tag = (%v, %v, target=%v), want (%v, true, target=%v)", pid, ok, got[2].Value.TargetID(), commitID, tagID)
	}

	// Nil ctx or fn panics per misuse contract.
	for _, fnNil := range []bool{false, true} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("expected EachPeeled panic (fnNil=%v)", fnNil)
				}
			}()
			if fnNil {
				_ = sr.EachPeeled(ctx, "", nil)
			} else {
				var nilCtx context.Context
				_ = sr.EachPeeled(nilCtx, "", func(reference.Ref) error { return nil })
			}
		}()
	}
}
