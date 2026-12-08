package reftable

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"pgregory.net/rapid"
	"strings"
	"testing"
)

func TestWriterSizingEdgeCasesAndValidation(t *testing.T) {
	ctx := context.Background()
	id := mustID(t, object.SHA1, strings.Repeat("d", 40))

	// 1. Two 4,081B log records under default WriterOptions{} (BlockSize: 0) must emit a valid 'g' index root.
	log4k := strings.Repeat("L", 3980)
	defaultLogTbl, err := WriteTable(object.SHA1, 1, 2, nil, []LogRecord{
		{
			Name: "refs/heads/alpha", UpdateIndex: 1, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: mustNullID(t, object.SHA1), NewID: id, Committer: testIdent(10, 0), Message: log4k},
		},
		{
			Name: "refs/heads/beta", UpdateIndex: 2, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: mustNullID(t, object.SHA1), NewID: id, Committer: testIdent(20, 0), Message: log4k},
		},
	}, WriterOptions{})
	if err != nil {
		t.Fatalf("WriteTable two ~4KB logs default opts: %v", err)
	}
	trDefaultLog, err := OpenTable(bytes.NewReader(defaultLogTbl), int64(len(defaultLogTbl)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable defaultLogTbl: %v", err)
	}
	if err := trDefaultLog.ValidateAllSections(ctx); err != nil {
		t.Fatalf("ValidateAllSections defaultLogTbl: %v", err)
	}

	// 2. Explicit small BlockSize (60) with multiple refs and logs widens to fit 2 index records per 'i' block.
	smallBlkTbl, err := WriteTable(object.SHA1, 1, 3, []RefRecord{
		{Name: "refs/heads/branch-alpha-long-key", UpdateIndex: 1, Type: RefTypeDirect, ID: id},
		{Name: "refs/heads/branch-beta-long-key", UpdateIndex: 2, Type: RefTypeDirect, ID: id},
		{Name: "refs/heads/branch-gamma-long-key", UpdateIndex: 3, Type: RefTypeDirect, ID: id},
	}, []LogRecord{
		{
			Name: "refs/heads/branch-alpha-long-key", UpdateIndex: 1, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: mustNullID(t, object.SHA1), NewID: id, Committer: testIdent(10, 0), Message: "a"},
		},
		{
			Name: "refs/heads/branch-beta-long-key", UpdateIndex: 2, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: mustNullID(t, object.SHA1), NewID: id, Committer: testIdent(20, 0), Message: "b"},
		},
		{
			Name: "refs/heads/branch-gamma-long-key", UpdateIndex: 3, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: mustNullID(t, object.SHA1), NewID: id, Committer: testIdent(30, 0), Message: "c"},
		},
	}, WriterOptions{BlockSize: 60, RestartInterval: 1})
	if err != nil {
		t.Fatalf("WriteTable BlockSize=60: %v", err)
	}
	trSmallBlk, err := OpenTable(bytes.NewReader(smallBlkTbl), int64(len(smallBlkTbl)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable smallBlkTbl: %v", err)
	}
	if err := trSmallBlk.ValidateAllSections(ctx); err != nil {
		t.Fatalf("ValidateAllSections smallBlkTbl: %v", err)
	}

	// 3. Unaligned: true forced into aligned mode by a large 'g' window while also carrying >5KB symbolic 'r' records.
	longTarget := "refs/heads/" + strings.Repeat("t", 5000)
	var prng strings.Builder
	st := uint32(0x12345678)
	for i := 0; i < 5500; i++ {
		st ^= st << 13
		st ^= st >> 17
		st ^= st << 5
		prng.WriteByte(byte('!' + (st % 90)))
	}
	mixedUnaligned, err := WriteTable(object.SHA1, 1, 2, []RefRecord{
		{Name: "HEAD", UpdateIndex: 1, Type: RefTypeSymbolic, Target: longTarget},
		{Name: "refs/heads/sym", UpdateIndex: 2, Type: RefTypeSymbolic, Target: longTarget},
	}, []LogRecord{
		{
			Name: "HEAD", UpdateIndex: 2, Type: LogTypeEntry,
			Entry: reflog.Entry{OldID: mustNullID(t, object.SHA1), NewID: id, Committer: testIdent(50, 0), Message: prng.String()},
		},
	}, WriterOptions{Unaligned: true})
	if err != nil {
		t.Fatalf("WriteTable mixed Unaligned+large 'r'+'g': %v", err)
	}
	trMixed, err := OpenTable(bytes.NewReader(mixedUnaligned), int64(len(mixedUnaligned)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable mixedUnaligned: %v", err)
	}
	if err := trMixed.ValidateAllSections(ctx); err != nil {
		t.Fatalf("ValidateAllSections mixedUnaligned: %v", err)
	}
	headRec, ok, err := trMixed.LookupRefRecord(ctx, "HEAD")
	if err != nil || !ok || headRec.Target != longTarget {
		t.Fatalf("LookupRefRecord(HEAD) long target failed: ok=%v err=%v", ok, err)
	}

	// 4. Object index inline count (len(positions) == 7 -> recType 7) vs varint count (len(positions) == 9 -> recType 0).
	for _, blockCount := range []int{7, 9} {
		var posRefs []RefRecord
		for i := 0; i < blockCount; i++ {
			posRefs = append(posRefs, RefRecord{
				Name:        fmt.Sprintf("refs/heads/pos-%02d-%s", i, strings.Repeat("p", 90)),
				UpdateIndex: 1,
				Type:        RefTypeDirect,
				ID:          id,
			})
		}
		posTbl, wErr := WriteTable(object.SHA1, 1, 1, posRefs, nil, WriterOptions{BlockSize: 180, WriteObjectIndex: true})
		if wErr != nil {
			t.Fatalf("WriteTable posCount=%d: %v", blockCount, wErr)
		}
		trPos, oErr := OpenTable(bytes.NewReader(posTbl), int64(len(posTbl)), object.SHA1)
		if oErr != nil {
			t.Fatalf("OpenTable posCount=%d: %v", blockCount, oErr)
		}
		if !trPos.Meta().HasObjs {
			t.Fatalf("expected 'o' section when WriteObjectIndex=true: %+v", trPos.Meta())
		}
		if vErr := trPos.ValidateAllSections(ctx); vErr != nil {
			t.Fatalf("ValidateAllSections posCount=%d: %v", blockCount, vErr)
		}
		gotMatches, mErr := trPos.RefsForObject(ctx, id)
		if mErr != nil || len(gotMatches) != blockCount {
			t.Fatalf("RefsForObject posCount=%d = (%d, %v), want %d", blockCount, len(gotMatches), mErr, blockCount)
		}
	}

	// 5. Direct Writer / error-type validation branches.
	if _, err := NewWriter(object.Format(0), 1, 1, WriterOptions{}); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("NewWriter(unset format) = %v, want ErrInvalidID", err)
	}
	if _, err := NewWriter(object.SHA1, 5, 4, WriterOptions{}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("NewWriter(min > max) = %v, want ErrInvalidOptions", err)
	}
	w, err := NewWriter(object.SHA1, 2, 4, WriterOptions{})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	sha256ID := mustID(t, object.SHA256, strings.Repeat("e", 64))
	for _, badRef := range []RefRecord{
		{Name: "", UpdateIndex: 2, Type: RefTypeDelete},
		{Name: "refs/heads/a\x00b", UpdateIndex: 2, Type: RefTypeDelete},
		{Name: "refs/heads/a", UpdateIndex: 1, Type: RefTypeDelete},
		{Name: "refs/heads/a", UpdateIndex: 5, Type: RefTypeDelete},
		{Name: "refs/heads/a", UpdateIndex: 2, Type: RefTypeDirect, ID: sha256ID},
		{Name: "refs/heads/a", UpdateIndex: 2, Type: RefTypePeeled, ID: id, PeeledID: sha256ID},
		{Name: "refs/heads/a", UpdateIndex: 2, Type: RefTypeSymbolic, Target: "bad\x00target"},
		{Name: "refs/heads/a", UpdateIndex: 2, Type: RefRecordType(99)},
	} {
		if err := w.AddRef(badRef); err == nil {
			t.Fatalf("AddRef(%+v) unexpectedly succeeded", badRef)
		}
	}
	for _, badLog := range []LogRecord{
		{Name: "", UpdateIndex: 2, Type: LogTypeDelete},
		{Name: "refs/heads/a\x00b", UpdateIndex: 2, Type: LogTypeDelete},
		{Name: "refs/heads/a", UpdateIndex: 2, Type: LogRecordType(9)},
		{Name: "refs/heads/a", UpdateIndex: 2, Type: LogTypeEntry, Entry: reflog.Entry{OldID: sha256ID, NewID: id, Committer: testIdent(1, 0)}},
		{Name: "refs/heads/a", UpdateIndex: 2, Type: LogTypeEntry, Entry: reflog.Entry{OldID: id, NewID: id, Committer: testIdent(1, 0), Message: "has\x00nul"}},
	} {
		if err := w.AddLog(badLog); err == nil {
			t.Fatalf("AddLog(%+v) unexpectedly succeeded", badLog)
		}
	}

	optErr := &InvalidOptionsError{Option: "BlockSize", Value: "-1", Reason: "must be >= 0"}
	if !strings.Contains(optErr.Error(), "BlockSize") || !errors.Is(optErr, ErrInvalidOptions) {
		t.Fatalf("InvalidOptionsError = %q", optErr.Error())
	}
	facErr := &InvalidCompactionFactorError{Factor: 300}
	if !strings.Contains(facErr.Error(), "300") || !errors.Is(facErr, ErrInvalidCompactionFactor) {
		t.Fatalf("InvalidCompactionFactorError = %q", facErr.Error())
	}
	if ErrInvalidOptions.Error() == "" || ErrInvalidCompactionFactor.Error() == "" {
		t.Fatalf("empty ErrorKind string")
	}
}

func TestReftableRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(t *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(t, "format")
		nullID := reference.NullID(format)

		branchCount := rapid.IntRange(1, 5).Draw(t, "branchCount")
		var refs []RefRecord
		var logs []LogRecord
		for i := 0; i < branchCount; i++ {
			name := fmt.Sprintf("refs/heads/b%02d", i)
			raw := make([]byte, format.RawSize())
			raw[0] = byte(i + 1)
			raw[1] = rapid.Byte().Draw(t, fmt.Sprintf("b%d", i))
			id, err := object.IDFromRawBytes(format, raw)
			if err != nil {
				t.Fatalf("IDFromRawBytes: %v", err)
			}
			refs = append(refs, RefRecord{
				Name:        name,
				UpdateIndex: 1,
				Type:        RefTypeDirect,
				ID:          id,
			})
			msg := rapid.StringMatching(`[A-Za-z0-9 _.-]{0,24}`).Draw(t, fmt.Sprintf("msg%d", i))
			logs = append(logs, LogRecord{
				Name:        name,
				UpdateIndex: 1,
				Type:        LogTypeEntry,
				Entry: reflog.Entry{
					OldID:     nullID,
					NewID:     id,
					Committer: testIdent(int64(1700000000+i), 0),
					Message:   msg,
				},
			})
		}

		writeObj := rapid.Bool().Draw(t, "writeObj")
		tblBytes, err := WriteTable(format, 1, 1, refs, logs, WriterOptions{WriteObjectIndex: writeObj})
		if err != nil {
			t.Fatalf("WriteTable: %v", err)
		}
		tr, err := OpenTable(bytes.NewReader(tblBytes), int64(len(tblBytes)), format)
		if err != nil {
			t.Fatalf("OpenTable: %v", err)
		}
		if tr.Meta().HasObjs != writeObj {
			t.Fatalf("HasObjs = %v, want %v", tr.Meta().HasObjs, writeObj)
		}
		if err := tr.ValidateAllSections(ctx); err != nil {
			t.Fatalf("ValidateAllSections: %v", err)
		}
		sr, err := NewStackReader(format, []StackTable{{Name: "t.ref", Reader: tr}})
		if err != nil {
			t.Fatalf("NewStackReader: %v", err)
		}
		for i, want := range refs {
			val, err := sr.Lookup(ctx, reference.MustNewName(want.Name))
			if err != nil || val.TargetID() != want.ID {
				t.Fatalf("Lookup(%q) = (%v, %v), want %v", want.Name, val, err, want.ID)
			}
			hist, err := sr.History(ctx, reference.MustNewName(want.Name))
			if err != nil || len(hist) != 1 || hist[0].Message != logs[i].Entry.Message {
				t.Fatalf("History(%q) = (%v, %v), want message %q", want.Name, hist, err, logs[i].Entry.Message)
			}
		}
	})
}
