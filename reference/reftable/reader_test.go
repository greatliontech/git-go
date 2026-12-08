package reftable

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"hash/crc32"
	"io"
	"strings"
	"testing"
)

func TestNativeGoldenTables(t *testing.T) {
	ctx := context.Background()

	t.Run("sha1-v1-peeled-and-logs", func(t *testing.T) {
		raw := mustHexBytes(t, nativeSHA1V1Hex)
		tr, err := OpenTable(bytes.NewReader(raw), int64(len(raw)), object.SHA1)
		if err != nil {
			t.Fatalf("OpenTable: %v", err)
		}
		meta := tr.Meta()
		if meta.Version != 1 || meta.BlockSize != 4096 || meta.MinUpdateIndex != 1 || meta.MaxUpdateIndex != 3 {
			t.Fatalf("unexpected meta: %+v", meta)
		}
		if err := tr.ValidateAllSections(ctx); err != nil {
			t.Fatalf("ValidateAllSections: %v", err)
		}

		cid := mustID(t, object.SHA1, "9a172ca46a61bb60ca4e8eba3a917c11637f75a7")
		tid := mustID(t, object.SHA1, "8a94c08d8745f7df4dca634c71860565b1e2d80c")

		sr, err := NewStackReader(object.SHA1, []StackTable{
			{Name: "0x000000000001-0x000000000003-866552d6.ref", Reader: tr},
		})
		if err != nil {
			t.Fatalf("NewStackReader: %v", err)
		}

		headVal, err := sr.Lookup(ctx, reference.MustNewName("HEAD"))
		if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/main" {
			t.Fatalf("HEAD = (%v, %v), want symref refs/heads/main", headVal, err)
		}

		var gotRefs []reference.Ref
		if err := sr.Each(ctx, "", func(r reference.Ref) error {
			gotRefs = append(gotRefs, r)
			return nil
		}); err != nil {
			t.Fatalf("Each: %v", err)
		}
		if len(gotRefs) != 3 {
			t.Fatalf("len(gotRefs) = %d, want 3", len(gotRefs))
		}
		tagRef := gotRefs[2]
		if tagRef.Name != "refs/tags/v1.0.0" || tagRef.Value.TargetID() != tid {
			t.Fatalf("unexpected tag ref: %+v", tagRef)
		}
		peeled, hasPeeled := tagRef.Value.PeeledID()
		if !hasPeeled || peeled != cid {
			t.Fatalf("tag peeled = (%v, %v), want (%v, true)", peeled, hasPeeled, cid)
		}

		hist, err := sr.History(ctx, reference.MustNewName("refs/heads/main"))
		if err != nil || len(hist) == 0 {
			t.Fatalf("History(refs/heads/main) = (%v, %v)", hist, err)
		}
		if hist[0].Committer.When.OffsetMinutes != -450 {
			t.Fatalf("timezone offset = %d min, want -450 (-0730)", hist[0].Committer.When.OffsetMinutes)
		}

		byCommit, err := sr.RefsForObject(ctx, cid)
		if err != nil || len(byCommit) != 2 || byCommit[0].String() != "refs/heads/main" || byCommit[1].String() != "refs/tags/v1.0.0" {
			t.Fatalf("RefsForObject(cid) = (%v, %v)", byCommit, err)
		}
	})

	t.Run("sha256-v2-peeled-and-logs", func(t *testing.T) {
		raw := mustHexBytes(t, nativeSHA256V2Hex)
		tr, err := OpenTable(bytes.NewReader(raw), int64(len(raw)), object.SHA256)
		if err != nil {
			t.Fatalf("OpenTable: %v", err)
		}
		if tr.Meta().Version != 2 {
			t.Fatalf("version = %d, want 2", tr.Meta().Version)
		}
		if err := tr.ValidateAllSections(ctx); err != nil {
			t.Fatalf("ValidateAllSections: %v", err)
		}

		cid := mustID(t, object.SHA256, "20d020c382a49ac099a302187021ad6f553896274cd16ce3a5cd2c4155effa92")
		tid := mustID(t, object.SHA256, "f19af59ef00b939554706a4ce2f99e4446ba822dc6f1628ce257ffd284145a4d")

		rec, ok, err := tr.LookupRefRecord(ctx, "refs/tags/v1.0.0")
		if err != nil || !ok || rec.Type != RefTypePeeled || rec.ID != tid || rec.PeeledID != cid {
			t.Fatalf("LookupRefRecord(v1.0.0) = (%+v, %v, %v)", rec, ok, err)
		}
	})

	t.Run("multi-block-with-obj-and-2-sibling-log-index-blocks", func(t *testing.T) {
		raw := mustHexBytes(t, nativeMultiBlockHex)
		tr, err := OpenTable(bytes.NewReader(raw), int64(len(raw)), object.SHA1)
		if err != nil {
			t.Fatalf("OpenTable: %v", err)
		}
		meta := tr.Meta()
		if meta.RefIndexOffset == 0 || !meta.HasObjs || meta.LogIndexOffset == 0 {
			t.Fatalf("expected ref index, obj section, and log index: %+v", meta)
		}
		if err := tr.ValidateAllSections(ctx); err != nil {
			t.Fatalf("ValidateAllSections: %v", err)
		}

		cid1 := mustID(t, object.SHA1, "65620a14fe35b07df7637ae28da1b4184145392c")
		cid2 := mustID(t, object.SHA1, "4b05e69ea673524f457f46b90c4f98683d69fb86")

		sr, err := NewStackReader(object.SHA1, []StackTable{
			{Name: "0x000000000001-0x000000000004-0e9c895b.ref", Reader: tr},
		})
		if err != nil {
			t.Fatalf("NewStackReader: %v", err)
		}

		for i := 0; i < 18; i++ {
			name := reference.MustNewName(fmt.Sprintf("refs/heads/br-%02d", i))
			val, err := sr.Lookup(ctx, name)
			if err != nil {
				t.Fatalf("Lookup(%s): %v", name, err)
			}
			wantID := cid1
			if i%2 == 1 {
				wantID = cid2
			}
			if val.TargetID() != wantID {
				t.Fatalf("Lookup(%s) = %v, want %v", name, val.TargetID(), wantID)
			}
		}

		// Seeking "refs/heads/main" in 'g' traverses the 2nd sibling top-level 'i' block!
		mainHist, err := sr.History(ctx, reference.MustNewName("refs/heads/main"))
		if err != nil || len(mainHist) != 2 {
			t.Fatalf("History(refs/heads/main) = (%v, %v), want 2 entries", mainHist, err)
		}
		if mainHist[0].Committer.When.OffsetMinutes != 150 {
			t.Fatalf("OffsetMinutes = %d, want 150 (+0230)", mainHist[0].Committer.When.OffsetMinutes)
		}
		// Seeking past the final key in the 2nd sibling 'g_idx' block must return empty cleanly.
		noneHist, err := sr.History(ctx, reference.MustNewName("refs/tags/zzz"))
		if err != nil || len(noneHist) != 0 {
			t.Fatalf("History(refs/tags/zzz) = (%v, %v), want empty", noneHist, err)
		}

		gotCID1, err := sr.RefsForObject(ctx, cid1)
		if err != nil || len(gotCID1) != 9 {
			t.Fatalf("RefsForObject(cid1) = %d (%v), want 9", len(gotCID1), err)
		}
		gotCID2, err := sr.RefsForObject(ctx, cid2)
		if err != nil || len(gotCID2) != 10 { // 9 odd branches + main
			t.Fatalf("RefsForObject(cid2) = %d (%v), want 10", len(gotCID2), err)
		}
	})
}

func TestCorruptionAndStorageFailureClassification(t *testing.T) {
	ctx := context.Background()
	raw := mustHexBytes(t, nativeMultiBlockHex)

	// I/O errors become ErrStorageFailure; unexpected EOF becomes ErrCorrupt.
	if _, err := OpenTable(errReaderAt{err: errors.New("disk I/O")}, 200, object.SHA1); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("OpenTable disk error = %v, want ErrStorageFailure", err)
	}
	if _, err := OpenTable(errReaderAt{err: io.ErrUnexpectedEOF}, 200, object.SHA1); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("OpenTable unexpected EOF = %v, want ErrCorrupt", err)
	}
	if _, err := OpenTable(nil, 200, object.SHA1); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("OpenTable nil reader = %v, want ErrStorageFailure", err)
	}

	// Format mismatch on OpenTable.
	if _, err := OpenTable(bytes.NewReader(raw), int64(len(raw)), object.SHA256); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("OpenTable v1 with SHA256 = %v, want ErrCorrupt", err)
	}

	// Footer CRC-32 mismatch.
	badCRC := bytes.Clone(raw)
	badCRC[len(badCRC)-1] ^= 1
	if _, err := OpenTable(bytes.NewReader(badCRC), int64(len(badCRC)), object.SHA1); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("OpenTable bad CRC = %v, want ErrCorrupt", err)
	}

	// Repeated footer header mismatch (even with recomputed valid CRC-32!).
	badFooterHdr := bytes.Clone(raw)
	footerStart := len(badFooterHdr) - FooterSizeV1
	badFooterHdr[footerStart+23] ^= 1
	binary.BigEndian.PutUint32(badFooterHdr[len(badFooterHdr)-4:], crc32.ChecksumIEEE(badFooterHdr[footerStart:len(badFooterHdr)-4]))
	if _, err := OpenTable(bytes.NewReader(badFooterHdr), int64(len(badFooterHdr)), object.SHA1); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("OpenTable mismatched footer header = %v, want ErrCorrupt", err)
	}

	// Non-zero byte inside 'r' block alignment padding (REQ-reftable-block-alignment).
	badPad := bytes.Clone(raw)
	badPad[175] = 0x42 // block 0 length is 0xab = 171, padded to 180
	trPad, err := OpenTable(bytes.NewReader(badPad), int64(len(badPad)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable badPad: %v", err)
	}
	if err := trPad.ValidateAllSections(ctx); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("ValidateAllSections nonzero padding = %v, want ErrCorrupt", err)
	}

	// Unaligned multi-block 'r' section with RefIndexOffset zeroed out in footer (REQ-reftable-index-required).
	id := mustID(t, object.SHA1, strings.Repeat("b", 40))
	unalignedData, err := WriteTable(object.SHA1, 1, 1, []RefRecord{
		{Name: "refs/heads/a", UpdateIndex: 1, Type: RefTypeDirect, ID: id},
		{Name: "refs/heads/b", UpdateIndex: 1, Type: RefTypeDirect, ID: id},
	}, nil, WriterOptions{Unaligned: true})
	if err != nil {
		t.Fatalf("WriteTable unaligned: %v", err)
	}
	// Force first block length smaller than RefSectionEnd while RefIndexOffset == 0.
	noIdx := bytes.Clone(unalignedData)
	fStart := len(noIdx) - FooterSizeV1
	// Ensure RefIndexOffset == 0 and shrink block 0's 24-bit length by 1 byte so firstLen < RefSectionEnd.
	blkLen := uint32(noIdx[25])<<16 | uint32(noIdx[26])<<8 | uint32(noIdx[27])
	blkLen--
	noIdx[25] = byte(blkLen >> 16)
	noIdx[26] = byte(blkLen >> 8)
	noIdx[27] = byte(blkLen)
	binary.BigEndian.PutUint64(noIdx[fStart+24:fStart+32], 0) // refIdxOff = 0
	binary.BigEndian.PutUint32(noIdx[len(noIdx)-4:], crc32.ChecksumIEEE(noIdx[fStart:len(noIdx)-4]))
	if _, err := OpenTable(bytes.NewReader(noIdx), int64(len(noIdx)), object.SHA1); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("OpenTable unaligned multi-block without ref index = %v, want ErrCorrupt", err)
	}

	// Forged interior restart offsets inside an 'r' block:
	// Case A: restarts[1] points to interior bytes encoding "refs/zzz" (> key0), caught by walkFrom boundary verification.
	idHigher := mustID(t, object.SHA1, "11110041726566732f7a7a7a1111111111111111")
	rstHigher, err := WriteTable(object.SHA1, 1, 1, []RefRecord{
		{Name: "refs/heads/a", UpdateIndex: 1, Type: RefTypeDirect, ID: idHigher},
		{Name: "refs/heads/z", UpdateIndex: 1, Type: RefTypeDirect, ID: id},
	}, nil, WriterOptions{RestartInterval: 1})
	if err != nil {
		t.Fatalf("WriteTable rstHigher: %v", err)
	}
	idxInterior := bytes.Index(rstHigher, []byte{0x00, 0x41, 'r', 'e', 'f', 's', '/', 'z', 'z', 'z'})
	if idxInterior < 0 {
		t.Fatalf("failed to locate interior forged restart payload")
	}
	// Block 0 starts at file offset 0 (blk0Len includes the 24B file header); trailer has 2 restarts (6B) + 2B count at blk0Len.
	blk0Len := int(uint32(rstHigher[25])<<16 | uint32(rstHigher[26])<<8 | uint32(rstHigher[27]))
	rst1Pos := blk0Len - 2 - 3 // second 24-bit restart offset (block-0-relative == file-relative)
	forgedOff := uint32(idxInterior)
	rstHigher[rst1Pos] = byte(forgedOff >> 16)
	rstHigher[rst1Pos+1] = byte(forgedOff >> 8)
	rstHigher[rst1Pos+2] = byte(forgedOff)
	trRstHigher, err := OpenTable(bytes.NewReader(rstHigher), int64(len(rstHigher)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable rstHigher: %v", err)
	}
	if _, _, err := trRstHigher.LookupRefRecord(ctx, "refs/heads/m"); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("LookupRefRecord on interior forged restart = %v, want ErrCorrupt", err)
	}
	if err := trRstHigher.ValidateAllSections(ctx); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("ValidateAllSections on interior forged restart = %v, want ErrCorrupt", err)
	}

	// Case B: restarts[1] points to interior bytes encoding "a" (<= key0), caught by seekOffset monotonicity guard.
	idLower := mustID(t, object.SHA1, "1111000961111111111111111111111111111111")
	rstLower, err := WriteTable(object.SHA1, 1, 1, []RefRecord{
		{Name: "refs/heads/a", UpdateIndex: 1, Type: RefTypeDirect, ID: idLower},
		{Name: "refs/heads/z", UpdateIndex: 1, Type: RefTypeDirect, ID: id},
	}, nil, WriterOptions{RestartInterval: 1})
	if err != nil {
		t.Fatalf("WriteTable rstLower: %v", err)
	}
	idxLower := bytes.Index(rstLower, []byte{0x00, 0x09, 'a'})
	if idxLower < 0 {
		t.Fatalf("failed to locate lower interior forged restart payload")
	}
	blk0LenLow := int(uint32(rstLower[25])<<16 | uint32(rstLower[26])<<8 | uint32(rstLower[27]))
	rst1PosLow := blk0LenLow - 2 - 3
	forgedLowOff := uint32(idxLower)
	rstLower[rst1PosLow] = byte(forgedLowOff >> 16)
	rstLower[rst1PosLow+1] = byte(forgedLowOff >> 8)
	rstLower[rst1PosLow+2] = byte(forgedLowOff)
	trRstLower, err := OpenTable(bytes.NewReader(rstLower), int64(len(rstLower)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable rstLower: %v", err)
	}
	if _, _, err := trRstLower.LookupRefRecord(ctx, "refs/heads/z"); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("LookupRefRecord on non-monotonic forged restart = %v, want ErrCorrupt", err)
	}
}

type faultLogReaderAt struct {
	raw        []byte
	armed      bool
	failOffset int64
	err        error
}

func (f *faultLogReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if f.armed && off >= f.failOffset {
		return 0, f.err
	}
	return bytes.NewReader(f.raw).ReadAt(p, off)
}

func TestReadLogBlockPreservesContextAndStorageErrors(t *testing.T) {
	raw := mustHexBytes(t, nativeSHA1V1Hex)
	baseTR, err := OpenTable(bytes.NewReader(raw), int64(len(raw)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable: %v", err)
	}
	meta := baseTR.Meta()
	if !meta.HasLogs {
		t.Fatalf("expected golden table to contain log section: %+v", meta)
	}
	logPayloadOff := int64(meta.LogOffset) + 4

	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{name: "context-canceled", err: context.Canceled, want: context.Canceled},
		{name: "deadline-exceeded", err: context.DeadlineExceeded, want: context.DeadlineExceeded},
		{name: "storage-failure", err: io.ErrClosedPipe, want: reference.ErrStorageFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &faultLogReaderAt{raw: raw, failOffset: logPayloadOff, err: tc.err}
			tr, err := OpenTable(fr, int64(len(raw)), object.SHA1)
			if err != nil {
				t.Fatalf("OpenTable: %v", err)
			}
			fr.armed = true
			gotErr := tr.ValidateAllSections(context.Background())
			if !errors.Is(gotErr, tc.want) {
				t.Fatalf("ValidateAllSections err = %v, want errors.Is(_, %v)", gotErr, tc.want)
			}
			if errors.Is(gotErr, reference.ErrCorrupt) {
				t.Fatalf("ValidateAllSections misclassified %v as ErrCorrupt: %v", tc.err, gotErr)
			}

			iterErr := tr.EachLogRecord(context.Background(), "", false, func(LogRecord) error { return nil })
			if !errors.Is(iterErr, tc.want) {
				t.Fatalf("EachLogRecord err = %v, want errors.Is(_, %v)", iterErr, tc.want)
			}
		})
	}
}

type ctxTrackingReaderAt struct {
	raw           []byte
	readCtxCalls  int
	plainCalls    int
	cancelOnCalls int
	cancel        context.CancelFunc
}

func (c *ctxTrackingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.plainCalls++
	return bytes.NewReader(c.raw).ReadAt(p, off)
}

func (c *ctxTrackingReaderAt) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	c.readCtxCalls++
	if c.cancelOnCalls > 0 && c.readCtxCalls >= c.cancelOnCalls && c.cancel != nil {
		c.cancel()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return bytes.NewReader(c.raw).ReadAt(p, off)
}

func TestOpenTableContextAndReaderAtContext(t *testing.T) {
	t.Parallel()
	raw := mustHexBytes(t, nativeMultiBlockHex)
	cid1 := mustID(t, object.SHA1, "65620a14fe35b07df7637ae28da1b4184145392c")

	// Nil ctx panics per repository misuse contract.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected OpenTableContext(nil, ...) to panic")
			}
		}()
		var nilCtx context.Context
		_, _ = OpenTableContext(nilCtx, bytes.NewReader(raw), int64(len(raw)), object.SHA1)
	}()

	// Pre-canceled ctx fails before reading.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	trackerPre := &ctxTrackingReaderAt{raw: raw}
	if _, err := OpenTableContext(canceledCtx, trackerPre, int64(len(raw)), object.SHA1); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenTableContext(canceled) = %v, want context.Canceled", err)
	}
	if trackerPre.readCtxCalls != 0 || trackerPre.plainCalls != 0 {
		t.Fatalf("expected 0 reads on pre-canceled OpenTableContext, got ctx=%d plain=%d", trackerPre.readCtxCalls, trackerPre.plainCalls)
	}

	// ReaderAtContext dispatches every read through ReadAtContext without touching ReadAt.
	tracker := &ctxTrackingReaderAt{raw: raw}
	tr, err := OpenTableContext(context.Background(), tracker, int64(len(raw)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTableContext: %v", err)
	}
	if tracker.plainCalls != 0 || tracker.readCtxCalls == 0 {
		t.Fatalf("expected OpenTableContext to use ReadAtContext only, got ctx=%d plain=%d", tracker.readCtxCalls, tracker.plainCalls)
	}

	// Cancellation mid-operation propagates through LookupRefRecord, EachRefRecord, EachLogRecord, RefsForObject, ValidateAllSections.
	for _, opName := range []string{"open", "lookup", "each-ref", "each-log", "refs-for-obj", "validate"} {
		t.Run(opName, func(t *testing.T) {
			opCtx, opCancel := context.WithCancel(context.Background())
			defer opCancel()
			r := &ctxTrackingReaderAt{raw: raw, cancel: opCancel}
			if opName == "open" {
				r.cancelOnCalls = 2
				if _, oErr := OpenTableContext(opCtx, r, int64(len(raw)), object.SHA1); !errors.Is(oErr, context.Canceled) {
					t.Fatalf("OpenTableContext mid-cancel = %v, want context.Canceled", oErr)
				}
				return
			}
			tbl, oErr := OpenTableContext(context.Background(), r, int64(len(raw)), object.SHA1)
			if oErr != nil {
				t.Fatalf("OpenTableContext setup: %v", oErr)
			}
			r.cancelOnCalls = r.readCtxCalls + 1
			var gotErr error
			switch opName {
			case "lookup":
				_, _, gotErr = tbl.LookupRefRecord(opCtx, "refs/heads/main")
			case "each-ref":
				gotErr = tbl.EachRefRecord(opCtx, "", func(RefRecord) error { return nil })
			case "each-log":
				gotErr = tbl.EachLogRecord(opCtx, "", false, func(LogRecord) error { return nil })
			case "refs-for-obj":
				_, gotErr = tbl.RefsForObject(opCtx, cid1)
			case "validate":
				gotErr = tbl.ValidateAllSections(opCtx)
			}
			if !errors.Is(gotErr, context.Canceled) {
				t.Fatalf("%s mid-cancel err = %v, want context.Canceled", opName, gotErr)
			}
			if r.plainCalls != 0 {
				t.Fatalf("%s unexpectedly invoked plain ReadAt %d times", opName, r.plainCalls)
			}
		})
	}
	_ = tr
}

func FuzzReftableDecode(f *testing.F) {
	for _, s := range []string{nativeSHA1V1Hex, nativeSHA256V2Hex, nativeMultiBlockHex} {
		b, err := hex.DecodeString(s)
		if err != nil {
			f.Fatalf("hex.DecodeString: %v", err)
		}
		f.Add(b)
	}

	ctx := context.Background()
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, format := range []object.Format{object.SHA1, object.SHA256} {
			tr, err := OpenTable(bytes.NewReader(data), int64(len(data)), format)
			if err != nil {
				continue
			}
			_ = tr.ValidateAllSections(ctx)
			_, _, _ = tr.LookupRefRecord(ctx, "HEAD")
			_ = tr.EachRefRecord(ctx, "refs/", func(RefRecord) error { return nil })
			_ = tr.EachLogRecord(ctx, "", false, func(LogRecord) error { return nil })
		}
	})
}
