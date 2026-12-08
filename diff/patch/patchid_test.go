package patch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func rawHashString(t *testing.T, format object.Format, s string) object.ID {
	t.Helper()
	h, err := object.NewRawHasher(format)
	if err != nil {
		t.Fatalf("NewRawHasher: %v", err)
	}
	_, _ = h.Write([]byte(s))
	id, err := h.SumID()
	if err != nil {
		t.Fatalf("SumID: %v", err)
	}
	return id
}

func modularSumIDs(t *testing.T, format object.Format, ids ...object.ID) object.ID {
	t.Helper()
	rawSize := format.RawSize()
	total := make([]byte, rawSize)
	for _, id := range ids {
		raw := id.RawBytes()
		var carry uint16
		for i := range rawSize {
			carry += uint16(total[i]) + uint16(raw[i])
			total[i] = byte(carry)
			carry >>= 8
		}
	}
	sumID, err := object.IDFromRawBytes(format, total)
	if err != nil {
		t.Fatalf("IDFromRawBytes: %v", err)
	}
	return sumID
}

func makeFormatSide(format object.Format, path string, mode object.Mode, data []byte) (diff.Side, *testBlob) {
	b := newTestBlob(format, data)
	e := &testEntry{
		format:    format,
		name:      path,
		mode:      mode,
		targetID:  b.ID(),
		targetObj: b,
	}
	return diff.Side{
		Present: true,
		Path:    path,
		Mode:    mode,
		ID:      b.ID(),
		Entry:   e,
	}, b
}

func testIdentity(name string) object.Identity {
	return object.Identity{
		Name:  name,
		Email: name + "@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
}

func TestPatchIDPanicsAndErrorPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-patch-input",
		"REQ-merge-sequence-patch-failure",
	)

	assertPanics := func(t *testing.T, name string, fn func()) {
		t.Helper()
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("%s: expected panic on nil context", name)
			}
		}()
		fn()
	}

	assertPanics(t, "ComputePatchID", func() {
		_, _ = ComputePatchID(nil, object.SHA1, nil, nil)
	})
	assertPanics(t, "ComputePatchHeaderID", func() {
		_, _ = ComputePatchHeaderID(nil, object.SHA1, nil)
	})
	assertPanics(t, "ComputeCommitPatchID", func() {
		_, _, _ = ComputeCommitPatchID(nil, nil, nil)
	})
	assertPanics(t, "ComputeCommitPatchHeaderID", func() {
		_, _, _ = ComputeCommitPatchHeaderID(nil, nil, nil)
	})

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Invalid format precedes ctx.Err().
	if _, err := ComputePatchID(canceledCtx, object.FormatUnset, nil, nil); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("invalid format error = %v, want ErrInvalidPatchOptions ahead of ctx.Err()", err)
	}
	if _, err := ComputePatchHeaderID(canceledCtx, object.Format(99), nil); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("invalid format header error = %v, want ErrInvalidPatchOptions ahead of ctx.Err()", err)
	}

	// Directory mode row rejected ahead of ctx.Err().
	dirDiff := []diff.TreeDifference{{
		Path:   "sub",
		Status: diff.StatusAdded,
		New: diff.Side{
			Present: true,
			Path:    "sub",
			Mode:    object.ModeDir,
			ID:      computeObjectID(object.SHA1, object.KindTree, nil),
		},
	}}
	if _, err := ComputePatchID(canceledCtx, object.SHA1, dirDiff, nil); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("ModeDir error = %v, want ErrInvalidPatchOptions ahead of ctx.Err()", err)
	}
	if _, err := ComputePatchHeaderID(canceledCtx, object.SHA1, dirDiff); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("ModeDir header error = %v, want ErrInvalidPatchOptions ahead of ctx.Err()", err)
	}

	// Format mismatch rejected ahead of ctx.Err().
	sha256Side, _ := makeFormatSide(object.SHA256, "a.txt", object.ModeRegular, []byte("x\n"))
	mismatchDiff := []diff.TreeDifference{{
		Path:   "a.txt",
		Status: diff.StatusAdded,
		New:    sha256Side,
	}}
	if _, err := ComputePatchID(canceledCtx, object.SHA1, mismatchDiff, nil); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("format mismatch error = %v, want object.ErrFormatMismatch ahead of ctx.Err()", err)
	}

	// Side.Entry.Object() format mismatch (when Side.ID and Entry.Format() match SHA1) rejected ahead of ctx.Err().
	sha1ID := computeObjectID(object.SHA1, object.KindBlob, []byte("x\n"))
	sha256InlineBlob := newTestBlob(object.SHA256, []byte("x\n"))
	entryObjMismatchSide := diff.Side{
		Present: true,
		Path:    "a.txt",
		Mode:    object.ModeRegular,
		ID:      sha1ID,
		Entry: &testEntry{
			format:    object.SHA1,
			name:      "a.txt",
			mode:      object.ModeRegular,
			targetID:  sha1ID,
			targetObj: sha256InlineBlob,
		},
	}
	if _, err := ComputePatchID(canceledCtx, object.SHA1, []diff.TreeDifference{{
		Path:   "a.txt",
		Status: diff.StatusAdded,
		New:    entryObjMismatchSide,
	}}, nil); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Side.Entry.Object() format mismatch error = %v, want object.ErrFormatMismatch ahead of ctx.Err()", err)
	}

	// Invalid mode rejected ahead of ctx.Err().
	badModeSide, _ := makeFormatSide(object.SHA1, "sock", object.Mode(0o140000), []byte("x"))
	badModeDiff := []diff.TreeDifference{{
		Path:   "sock",
		Status: diff.StatusAdded,
		New:    badModeSide,
	}}
	if _, err := ComputePatchID(canceledCtx, object.SHA1, badModeDiff, nil); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("invalid mode error = %v, want ErrInvalidPatchOptions ahead of ctx.Err()", err)
	}

	// Valid inputs with cancelled context fail with context.Canceled.
	if _, err := ComputePatchID(canceledCtx, object.SHA1, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx error = %v, want context.Canceled", err)
	}
	if _, err := ComputePatchHeaderID(canceledCtx, object.SHA1, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx header error = %v, want context.Canceled", err)
	}

	// Commit validation precedes ctx.Err().
	if _, _, err := ComputeCommitPatchID(canceledCtx, nil, nil); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("nil commit error = %v, want ErrInvalidPatchOptions ahead of ctx.Err()", err)
	}
	if _, _, err := ComputeCommitPatchHeaderID(canceledCtx, nil, nil); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("nil commit header error = %v, want ErrInvalidPatchOptions ahead of ctx.Err()", err)
	}
}

func TestComputePatchIDExactPreimagesModesBinaryGitlinkAndEmpty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-patch-input",
		"REQ-merge-sequence-patch-normalize",
		"REQ-merge-sequence-patch-sum",
		"REQ-merge-sequence-patch-empty",
		"REQ-merge-sequence-patch-failure",
	)

	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			nullID, err := format.NullID()
			if err != nil {
				t.Fatalf("NullID: %v", err)
			}

			// 1. Empty and no-op differences return format.NullID().
			sameSide, _ := makeFormatSide(format, "same.txt", object.ModeRegular, []byte("same\n"))
			noopDiffs := []diff.TreeDifference{
				{Path: "absent.txt"},
				{Path: "unk.txt", Status: diff.StatusUnknown, Old: sameSide, New: sameSide},
				{Path: "unm.txt", Status: diff.StatusUnmerged, Old: sameSide, New: sameSide},
				{Path: "same.txt", Status: diff.StatusModified, Old: sameSide, New: sameSide},
			}
			gotEmpty, err := ComputePatchID(ctx, format, noopDiffs, nil)
			if err != nil {
				t.Fatalf("ComputePatchID(noop): %v", err)
			}
			if gotEmpty != nullID || !gotEmpty.IsSet() || !gotEmpty.IsNull() {
				t.Fatalf("empty patch ID = %v (set=%v null=%v), want %v", gotEmpty, gotEmpty.IsSet(), gotEmpty.IsNull(), nullID)
			}
			gotHdrEmpty, err := ComputePatchHeaderID(ctx, format, noopDiffs)
			if err != nil || gotHdrEmpty != nullID {
				t.Fatalf("empty header ID = (%v, %v), want (%v, nil)", gotHdrEmpty, err, nullID)
			}

			// 2. Pure mode change (100644 -> 100755, identical text blob OID).
			mcOld, mcBlob := makeFormatSide(format, "f.txt", object.ModeRegular, []byte("hello\nworld\n"))
			mcNew := mcOld
			mcNew.Mode = object.ModeExecutable
			mcDiff := []diff.TreeDifference{{
				Path:   "f.txt",
				Status: diff.StatusModified,
				Old:    mcOld,
				New:    mcNew,
			}}
			gotMC, err := ComputePatchID(ctx, format, mcDiff, nil)
			if err != nil {
				t.Fatalf("ComputePatchID(modechange): %v", err)
			}
			wantMC := rawHashString(t, format, "diff--gita/f.txtb/f.txtoldmode100644newmode100755---a/f.txt+++b/f.txt")
			if gotMC != wantMC {
				t.Fatalf("modechange patch ID = %s, want %s", gotMC, wantMC)
			}
			if format == object.SHA1 && gotMC.String() != "79ce8f92a56b7f5dd62b6e15adbd3c0101d3d8e5" {
				t.Fatalf("SHA-1 modechange = %s, want native git 79ce8f92a56b7f5dd62b6e15adbd3c0101d3d8e5", gotMC)
			}
			// Verify same-OID optimization read the blob only once.
			if opens := mcBlob.openCalls.Load(); opens != 1 {
				t.Fatalf("modechange blob openCalls = %d, want 1", opens)
			}

			// 3. Header-only mode never reads blob sizes or streams.
			unreadOld, unreadBlob := makeFormatSide(format, "unread.txt", object.ModeRegular, []byte("old\n"))
			unreadNew, unreadBlob2 := makeFormatSide(format, "unread.txt", object.ModeRegular, []byte("new\n"))
			gotHdr, err := ComputePatchHeaderID(ctx, format, []diff.TreeDifference{{
				Path:   "unread.txt",
				Status: diff.StatusModified,
				Old:    unreadOld,
				New:    unreadNew,
			}})
			if err != nil {
				t.Fatalf("ComputePatchHeaderID: %v", err)
			}
			wantHdr := rawHashString(t, format, "diff--gita/unread.txtb/unread.txt")
			if gotHdr != wantHdr {
				t.Fatalf("header ID = %s, want %s", gotHdr, wantHdr)
			}
			if unreadBlob.sizeCalls.Load() != 0 || unreadBlob.openCalls.Load() != 0 ||
				unreadBlob2.sizeCalls.Load() != 0 || unreadBlob2.openCalls.Load() != 0 {
				t.Fatalf("ComputePatchHeaderID touched blob streams")
			}

			// 4. Type change (100755 regular -> 120000 symlink) without trailing newline on symlink target.
			tcOld, _ := makeFormatSide(format, "f.txt", object.ModeExecutable, []byte("hello\nworld\n"))
			tcNew, _ := makeFormatSide(format, "f.txt", object.ModeSymlink, []byte("target_path"))
			gotTC, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path:   "f.txt",
				Status: diff.StatusTypeChanged,
				Old:    tcOld,
				New:    tcNew,
			}}, nil)
			if err != nil {
				t.Fatalf("ComputePatchID(typechange): %v", err)
			}
			wantTC := rawHashString(t, format, "diff--gita/f.txtb/f.txtoldmode100755newmode120000---a/f.txt+++b/f.txt-hello-world+target_path")
			if gotTC != wantTC {
				t.Fatalf("typechange patch ID = %s, want %s", gotTC, wantTC)
			}
			if format == object.SHA1 && gotTC.String() != "f3f1a6fde7f63fc9a5eaaede8fb3c10e49e5ca50" {
				t.Fatalf("SHA-1 typechange = %s, want native git f3f1a6fde7f63fc9a5eaaede8fb3c10e49e5ca50", gotTC)
			}

			// 5. Binary file (added & modified): hashes hex IDs (nullID on absent side) without ---/+++.
			binSide, _ := makeFormatSide(format, "img/logo.bin", object.ModeRegular, []byte{0x89, 'P', 'N', 'G', 0x00, 0x01})
			gotBinAdd, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path:   "img/logo.bin",
				Status: diff.StatusAdded,
				New:    binSide,
			}}, nil)
			if err != nil {
				t.Fatalf("ComputePatchID(binary add): %v", err)
			}
			wantBinAdd := rawHashString(t, format, "diff--gita/img/logo.binb/img/logo.binnewfilemode100644"+nullID.String()+binSide.ID.String())
			if gotBinAdd != wantBinAdd {
				t.Fatalf("binary add patch ID = %s, want %s", gotBinAdd, wantBinAdd)
			}

			// 6. Oversized > 512 MiB side classified binary via Size WITHOUT calling Read.
			var readCalls atomic.Int64
			hugeID := computeObjectID(format, object.KindBlob, []byte("huge-placeholder"))
			hugeSrc := diff.FuncContentSource{
				SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) {
					return uint64(diff.DefaultBinarySizeThreshold) + 1, nil
				},
				ReadFunc: func(_ context.Context, _ diff.Side) ([]byte, error) {
					readCalls.Add(1)
					return nil, errors.New("unexpected Read on >512MiB side")
				},
			}
			gotHuge, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path:   "huge.bin",
				Status: diff.StatusDeleted,
				Old: diff.Side{
					Present: true,
					Path:    "huge.bin",
					Mode:    object.ModeRegular,
					ID:      hugeID,
				},
			}}, hugeSrc)
			if err != nil {
				t.Fatalf("ComputePatchID(>512MiB): %v", err)
			}
			if readCalls.Load() != 0 {
				t.Fatalf("source.Read called %d times on >512MiB side, want 0", readCalls.Load())
			}
			wantHuge := rawHashString(t, format, "diff--gita/huge.binb/huge.bindeletedfilemode100644"+hugeID.String()+nullID.String())
			if gotHuge != wantHuge {
				t.Fatalf(">512MiB patch ID = %s, want %s", gotHuge, wantHuge)
			}

			// 7. ModeGitlink (0160000) hashed as synthetic "Subproject commit <hex>\n" text, never touching source.
			subOldID := computeObjectID(format, object.KindCommit, []byte("sub1"))
			subNewID := computeObjectID(format, object.KindCommit, []byte("sub2"))
			forbidSrc := diff.FuncContentSource{
				SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) {
					return 0, errors.New("gitlink must not query ContentSource.Size")
				},
				ReadFunc: func(_ context.Context, _ diff.Side) ([]byte, error) {
					return nil, errors.New("gitlink must not query ContentSource.Read")
				},
			}
			gotSub, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path:   "submod",
				Status: diff.StatusModified,
				Old:    diff.Side{Present: true, Path: "submod", Mode: object.ModeGitlink, ID: subOldID},
				New:    diff.Side{Present: true, Path: "submod", Mode: object.ModeGitlink, ID: subNewID},
			}}, forbidSrc)
			if err != nil {
				t.Fatalf("ComputePatchID(gitlink): %v", err)
			}
			wantSub := rawHashString(t, format,
				"diff--gita/submodb/submod---a/submod+++b/submod-Subprojectcommit"+subOldID.String()+"+Subprojectcommit"+subNewID.String())
			if gotSub != wantSub {
				t.Fatalf("gitlink patch ID = %s, want %s", gotSub, wantSub)
			}

			// 8. Raw unquoted path & independent VT ('\v') and FF ('\f') sensitivity vs SP/HT/CR/LF whitespace stripping.
			quotedPath := "dir/\"quoted\"\t name\\file.txt"
			vtOld, _ := makeFormatSide(format, quotedPath, object.ModeDeprecatedGroupWritable, []byte("ctx1\nold \t\rval\v1\nctx2\n"))
			vtNewBase, _ := makeFormatSide(format, quotedPath, object.ModeRegular, []byte("ctx1\nnew\vval\f2\nctx2\n"))
			vtNewChangedWS, _ := makeFormatSide(format, quotedPath, object.ModeRegular, []byte("ctx1\n  new \t\v val \f 2 \r\nctx2\n"))
			vtNewDropVTOnly, _ := makeFormatSide(format, quotedPath, object.ModeRegular, []byte("ctx1\nnew val\f2\nctx2\n"))
			vtNewDropFFOnly, _ := makeFormatSide(format, quotedPath, object.ModeRegular, []byte("ctx1\nnew\vval 2\nctx2\n"))

			idBase, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path: quotedPath, Status: diff.StatusModified, Old: vtOld, New: vtNewBase,
			}}, nil)
			if err != nil {
				t.Fatalf("idBase: %v", err)
			}
			wantQuotedPreimage := "diff--gita/dir/\"quoted\"name\\file.txtb/dir/\"quoted\"name\\file.txt" +
				"---a/dir/\"quoted\"name\\file.txt+++b/dir/\"quoted\"name\\file.txt" +
				"ctx1-oldval\v1+new\vval\f2ctx2"
			if wantQuotedID := rawHashString(t, format, wantQuotedPreimage); idBase != wantQuotedID {
				t.Fatalf("quoted/VT/FF patch ID = %s, want exact preimage hash %s", idBase, wantQuotedID)
			}

			idChangedWS, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path: quotedPath, Status: diff.StatusModified, Old: vtOld, New: vtNewChangedWS,
			}}, nil)
			if err != nil {
				t.Fatalf("idChangedWS: %v", err)
			}
			if idBase != idChangedWS {
				t.Fatalf("SP/HT/CR whitespace in changed line altered patch ID: %s vs %s", idBase, idChangedWS)
			}

			idDropVT, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path: quotedPath, Status: diff.StatusModified, Old: vtOld, New: vtNewDropVTOnly,
			}}, nil)
			if err != nil {
				t.Fatalf("idDropVT: %v", err)
			}
			if idBase == idDropVT {
				t.Fatalf("removing VT ('\\v') alone did not change patch ID (%s)", idBase)
			}

			idDropFF, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path: quotedPath, Status: diff.StatusModified, Old: vtOld, New: vtNewDropFFOnly,
			}}, nil)
			if err != nil {
				t.Fatalf("idDropFF: %v", err)
			}
			if idBase == idDropFF {
				t.Fatalf("removing FF ('\\f') alone did not change patch ID (%s)", idBase)
			}

			// 9. Path normalization: empty present-side path fallback to EffectivePath & absent-side mirroring.
			presentNoPathNew, _ := makeFormatSide(format, "", object.ModeRegular, []byte("added\n"))
			gotFallbackAdd, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path:   "fallback/new.txt",
				Status: diff.StatusAdded,
				Old:    diff.Side{Present: false, Path: "stale/ignored_old.txt"},
				New:    presentNoPathNew,
			}}, nil)
			if err != nil {
				t.Fatalf("gotFallbackAdd: %v", err)
			}
			wantFallbackAdd := rawHashString(t, format, "diff--gita/fallback/new.txtb/fallback/new.txtnewfilemode100644---/dev/null+++b/fallback/new.txt+added")
			if gotFallbackAdd != wantFallbackAdd {
				t.Fatalf("fallback add patch ID = %s, want %s", gotFallbackAdd, wantFallbackAdd)
			}

			presentNoPathOld, _ := makeFormatSide(format, "", object.ModeRegular, []byte("deleted\n"))
			gotFallbackDel, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path:   "fallback/old.txt",
				Status: diff.StatusDeleted,
				Old:    presentNoPathOld,
				New:    diff.Side{Present: false, Path: "stale/ignored_new.txt"},
			}}, nil)
			if err != nil {
				t.Fatalf("gotFallbackDel: %v", err)
			}
			wantFallbackDel := rawHashString(t, format, "diff--gita/fallback/old.txtb/fallback/old.txtdeletedfilemode100644---a/fallback/old.txt+++/dev/null-deleted")
			if gotFallbackDel != wantFallbackDel {
				t.Fatalf("fallback delete patch ID = %s, want %s", gotFallbackDel, wantFallbackDel)
			}

			// 10. Pre-detected rename pairs (identical-OID and content-modified).
			renIdentOld, _ := makeFormatSide(format, "old.txt", object.ModeRegular, []byte("line1\nline2\nline3\nline4\nline5\n"))
			renIdentNew := renIdentOld
			renIdentNew.Path = "new.txt"
			gotRenIdent, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path:   "new.txt",
				Status: diff.StatusRenamed,
				Old:    renIdentOld,
				New:    renIdentNew,
			}}, nil)
			if err != nil {
				t.Fatalf("ComputePatchID(rename identical): %v", err)
			}
			wantRenIdent := rawHashString(t, format, "diff--gita/old.txtb/new.txt---a/old.txt+++b/new.txt")
			if gotRenIdent != wantRenIdent {
				t.Fatalf("rename identical patch ID = %s, want %s", gotRenIdent, wantRenIdent)
			}
			if format == object.SHA1 && gotRenIdent.String() != "909f358699a323465c50ef3dc415570d9c72b0dc" {
				t.Fatalf("SHA-1 rename identical = %s, want native git 909f358699a323465c50ef3dc415570d9c72b0dc", gotRenIdent)
			}

			renModNew, _ := makeFormatSide(format, "new.txt", object.ModeRegular, []byte("line1\nline2-edited\nline3\nline4\nline5\n"))
			gotRenMod, err := ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path:   "new.txt",
				Status: diff.StatusRenamed,
				Old:    renIdentOld,
				New:    renModNew,
			}}, nil)
			if err != nil {
				t.Fatalf("ComputePatchID(rename modified): %v", err)
			}
			wantRenMod := rawHashString(t, format, "diff--gita/old.txtb/new.txt---a/old.txt+++b/new.txtline1-line2+line2-editedline3line4line5")
			if gotRenMod != wantRenMod {
				t.Fatalf("rename modified patch ID = %s, want %s", gotRenMod, wantRenMod)
			}

			// 11. Deterministic carry-ripple direction (byte[i] -> byte[i+1], NOT byte[i-1]),
			// final-byte carry discard, and modular wraparound to format.NullID().
			// Summing 256 copies of a single file diff multiplies its little-index-first
			// integer by 256 mod 2^(8*rawSize): byte[0] becomes 0x00, byte[i] becomes D[i-1]
			// for i=1..rawSize-1, and D[rawSize-1] carries out the top and is discarded!
			singleSide, _ := makeFormatSide(format, "ripple.txt", object.ModeRegular, []byte("carry-ripple\n"))
			singleDiff := diff.TreeDifference{Path: "ripple.txt", Status: diff.StatusAdded, New: singleSide}
			singleDigest, err := ComputePatchID(ctx, format, []diff.TreeDifference{singleDiff}, nil)
			if err != nil {
				t.Fatalf("singleDigest: %v", err)
			}
			dBytes := singleDigest.RawBytes()
			diffs256 := slices.Repeat([]diff.TreeDifference{singleDiff}, 256)
			got256, err := ComputePatchID(ctx, format, diffs256, nil)
			if err != nil {
				t.Fatalf("ComputePatchID(256 copies): %v", err)
			}
			wantShiftedRaw := append([]byte{0x00}, dBytes[:format.RawSize()-1]...)
			if !bytes.Equal(got256.RawBytes(), wantShiftedRaw) {
				t.Fatalf("256-copy carry ripple raw = %x, want %x (D = %x)", got256.RawBytes(), wantShiftedRaw, dBytes)
			}

			// Also verify direct 2-file carry from byte[0] -> byte[1] and final-byte overflow discard without modularSumIDs:
			// Pick 2 copies of singleDiff when dBytes[0] >= 0x80 (or search a small suffix until D[0] >= 0x80 && D[last] >= 0x80).
			var carryDiff diff.TreeDifference
			var carryRaw []byte
			for n := range 512 {
				candSide, _ := makeFormatSide(format, fmt.Sprintf("c_%d.txt", n), object.ModeRegular, []byte("x\n"))
				candDiff := diff.TreeDifference{Path: candSide.Path, Status: diff.StatusAdded, New: candSide}
				cid, cErr := ComputePatchID(ctx, format, []diff.TreeDifference{candDiff}, nil)
				if cErr != nil {
					t.Fatal(cErr)
				}
				cr := cid.RawBytes()
				if cr[0] >= 0x80 && cr[len(cr)-1] >= 0x80 {
					carryDiff = candDiff
					carryRaw = cr
					break
				}
			}
			if carryRaw == nil {
				t.Fatalf("failed to find candidate file with MSB set at byte[0] and byte[last]")
			}
			doubledID, err := ComputePatchID(ctx, format, []diff.TreeDifference{carryDiff, carryDiff}, nil)
			if err != nil {
				t.Fatal(err)
			}
			doubledRaw := doubledID.RawBytes()
			if doubledRaw[0] != byte(uint16(carryRaw[0])*2) {
				t.Fatalf("byte[0] = 0x%02x, want 0x%02x", doubledRaw[0], byte(uint16(carryRaw[0])*2))
			}
			wantByte1 := byte(uint16(carryRaw[1])*2 + 1) // +1 carry from byte[0] overflow!
			if doubledRaw[1] != wantByte1 {
				t.Fatalf("byte[1] = 0x%02x, want 0x%02x (carry from byte[0] must enter byte[1])", doubledRaw[1], wantByte1)
			}

			// Exact wraparound to all-zeros yields format.NullID() (IsSet() && IsNull()).
			allFF := bytes.Repeat([]byte{0xff}, format.RawSize())
			plusOne := make([]byte, format.RawSize())
			plusOne[0] = 0x01
			accumulatePatchDigest(allFF, plusOne)
			wrappedID, err := object.IDFromRawBytes(format, allFF)
			if err != nil {
				t.Fatal(err)
			}
			if wrappedID != nullID || !wrappedID.IsSet() || !wrappedID.IsNull() {
				t.Fatalf("wrapped all-zero ID = %v (set=%v null=%v), want %v", wrappedID, wrappedID.IsSet(), wrappedID.IsNull(), nullID)
			}
		})
	}
}

func TestComputeCommitPatchIDRootSingleMergeSelectorAndFailures(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-patch-input",
		"REQ-merge-sequence-patch-empty",
		"REQ-merge-sequence-patch-failure",
	)

	ctx := context.Background()
	ident := testIdentity("alice")

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			nullID, err := format.NullID()
			if err != nil {
				t.Fatalf("NullID: %v", err)
			}

			emptyTree, err := object.NewTree(ctx, format, nil)
			if err != nil {
				t.Fatalf("NewTree(empty): %v", err)
			}
			emptyRoot, err := object.NewCommit(ctx, format, object.CommitSpec{
				Tree:      emptyTree,
				Author:    ident,
				Committer: ident,
				Message:   object.NewStringContent("empty root\n"),
			})
			if err != nil {
				t.Fatalf("NewCommit(emptyRoot): %v", err)
			}

			// Empty root commit -> (nullID, true, nil).
			gotEmptyRoot, defined, err := ComputeCommitPatchID(ctx, emptyRoot, nil)
			if err != nil || !defined || gotEmptyRoot != nullID {
				t.Fatalf("empty root = (%v, %v, %v), want (%v, true, nil)", gotEmptyRoot, defined, err, nullID)
			}

			blobA, err := object.NewBlob(ctx, format, object.NewStringContent("alpha\nbeta\n"))
			if err != nil {
				t.Fatalf("NewBlob(A): %v", err)
			}
			blobB, err := object.NewBlob(ctx, format, object.NewStringContent("gamma\n"))
			if err != nil {
				t.Fatalf("NewBlob(B): %v", err)
			}
			entA, err := object.NewEntry("a.txt", object.ModeRegular, blobA)
			if err != nil {
				t.Fatalf("NewEntry(a): %v", err)
			}
			entB, err := object.NewEntry("b.txt", object.ModeRegular, blobB)
			if err != nil {
				t.Fatalf("NewEntry(b): %v", err)
			}
			tree1, err := object.NewTree(ctx, format, []object.Entry{entA, entB})
			if err != nil {
				t.Fatalf("NewTree(1): %v", err)
			}
			rootCommit, err := object.NewCommit(ctx, format, object.CommitSpec{
				Tree:      tree1,
				Author:    ident,
				Committer: ident,
				Message:   object.NewStringContent("root\n"),
			})
			if err != nil {
				t.Fatalf("NewCommit(root): %v", err)
			}

			gotRoot, defined, err := ComputeCommitPatchID(ctx, rootCommit, nil)
			if err != nil || !defined || gotRoot.IsNull() {
				t.Fatalf("root commit = (%v, %v, %v), want non-null defined ID", gotRoot, defined, err)
			}
			wantRootA := rawHashString(t, format, "diff--gita/a.txtb/a.txtnewfilemode100644---/dev/null+++b/a.txt+alpha+beta")
			wantRootB := rawHashString(t, format, "diff--gita/b.txtb/b.txtnewfilemode100644---/dev/null+++b/b.txt+gamma")
			if gotRoot != modularSumIDs(t, format, wantRootA, wantRootB) {
				t.Fatalf("root commit patch ID = %s, want %s", gotRoot, modularSumIDs(t, format, wantRootA, wantRootB))
			}

			// Selector filtering only a.txt.
			onlyA := diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
				return diff.Selection{
					Select:      in.Path == "a.txt",
					Descendants: diff.DescendantsUnknown,
				}, nil
			})
			gotSelected, defined, err := ComputeCommitPatchID(ctx, rootCommit, onlyA)
			if err != nil || !defined || gotSelected != wantRootA {
				t.Fatalf("selected commit patch ID = (%v, %v, %v), want (%v, true, nil)", gotSelected, defined, err, wantRootA)
			}
			gotSelectedHdr, defined, err := ComputeCommitPatchHeaderID(ctx, rootCommit, onlyA)
			wantHdrA := rawHashString(t, format, "diff--gita/a.txtb/a.txtnewfilemode100644")
			if err != nil || !defined || gotSelectedHdr != wantHdrA {
				t.Fatalf("selected commit header ID = (%v, %v, %v), want (%v, true, nil)", gotSelectedHdr, defined, err, wantHdrA)
			}

			// Empty child commit (same tree as parent) -> (nullID, true, nil).
			emptyChild, err := object.NewCommit(ctx, format, object.CommitSpec{
				Tree:      tree1,
				Parents:   []object.Commit{rootCommit},
				Author:    ident,
				Committer: ident,
				Message:   object.NewStringContent("empty child\n"),
			})
			if err != nil {
				t.Fatalf("NewCommit(emptyChild): %v", err)
			}
			gotEmptyChild, defined, err := ComputeCommitPatchID(ctx, emptyChild, nil)
			if err != nil || !defined || gotEmptyChild != nullID {
				t.Fatalf("empty child = (%v, %v, %v), want (%v, true, nil)", gotEmptyChild, defined, err, nullID)
			}

			// Merge commit (2 parents) -> (object.ID{}, false, nil).
			mergeCommit, err := object.NewCommit(ctx, format, object.CommitSpec{
				Tree:      tree1,
				Parents:   []object.Commit{rootCommit, emptyRoot},
				Author:    ident,
				Committer: ident,
				Message:   object.NewStringContent("merge\n"),
			})
			if err != nil {
				t.Fatalf("NewCommit(merge): %v", err)
			}
			gotMerge, defined, err := ComputeCommitPatchID(ctx, mergeCommit, nil)
			if err != nil || defined || gotMerge.IsSet() {
				t.Fatalf("merge commit = (%v, %v, %v), want (unset, false, nil)", gotMerge, defined, err)
			}
			gotMergeHdr, defined, err := ComputeCommitPatchHeaderID(ctx, mergeCommit, nil)
			if err != nil || defined || gotMergeHdr.IsSet() {
				t.Fatalf("merge commit header = (%v, %v, %v), want (unset, false, nil)", gotMergeHdr, defined, err)
			}

			// Missing blob read failure preserves original MissingObjectError & ID.
			missingBlobID := computeObjectID(format, object.KindBlob, []byte("missing-content"))
			store := newTestObjectReader(format)
			missingSide := diff.Side{
				Present: true,
				Path:    "missing.txt",
				Mode:    object.ModeRegular,
				ID:      missingBlobID,
			}
			_, err = ComputePatchID(ctx, format, []diff.TreeDifference{{
				Path:   "missing.txt",
				Status: diff.StatusAdded,
				New:    missingSide,
			}}, diff.ReaderContentSource(store))
			var missingErr *object.MissingObjectError
			if !errors.As(err, &missingErr) || missingErr.ID != missingBlobID {
				t.Fatalf("missing blob error = %v, want MissingObjectError{ID: %s}", err, missingBlobID)
			}

			// Commit linked against reader where tree is missing preserves MissingObjectError & tree ID.
			commitRaw, err := object.ReadAll(ctx, rootCommit)
			if err != nil {
				t.Fatalf("ReadAll(rootCommit): %v", err)
			}
			partialStore := newTestObjectReader(format, rootCommit)
			lazyCommitObj, err := object.NewLazyObject(rootCommit.ID(), object.KindCommit, object.NewBytesContent(commitRaw), partialStore)
			if err != nil {
				t.Fatalf("NewLazyObject: %v", err)
			}
			_, _, err = ComputeCommitPatchID(ctx, lazyCommitObj.(object.Commit), nil)
			if !errors.As(err, &missingErr) || missingErr.ID != tree1.ID() {
				t.Fatalf("missing commit tree error = %v, want MissingObjectError{ID: %s}", err, tree1.ID())
			}

			// Stubbed Commit capabilities: nil parent or cross-format parent in 2-parent merge
			// MUST fail with CorruptError / FormatMismatchError BEFORE returning (unset, false, nil),
			// and nil / cross-format Tree() capabilities MUST fail cleanly.
			otherFmt := object.SHA256
			if format == object.SHA256 {
				otherFmt = object.SHA1
			}
			otherEmptyTree, err := object.NewTree(ctx, otherFmt, nil)
			if err != nil {
				t.Fatal(err)
			}
			otherRoot, err := object.NewCommit(ctx, otherFmt, object.CommitSpec{
				Tree:      otherEmptyTree,
				Author:    ident,
				Committer: ident,
				Message:   object.NewStringContent("other fmt\n"),
			})
			if err != nil {
				t.Fatal(err)
			}

			nilSecondParentMerge := &stubCommit{
				format:  format,
				id:      mergeCommit.ID(),
				parents: []object.Commit{rootCommit, nil},
				tree:    tree1,
			}
			if _, _, err := ComputeCommitPatchID(ctx, nilSecondParentMerge, nil); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("merge with nil 2nd parent err = %v, want object.ErrCorrupt", err)
			}

			mismatchParentMerge := &stubCommit{
				format:  format,
				id:      mergeCommit.ID(),
				parents: []object.Commit{rootCommit, otherRoot},
				tree:    tree1,
			}
			if _, _, err := ComputeCommitPatchID(ctx, mismatchParentMerge, nil); !errors.Is(err, object.ErrFormatMismatch) {
				t.Fatalf("merge with cross-format parent err = %v, want object.ErrFormatMismatch", err)
			}

			nilCommitTree := &stubCommit{
				format: format,
				id:     rootCommit.ID(),
				tree:   nil,
			}
			if _, _, err := ComputeCommitPatchID(ctx, nilCommitTree, nil); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("commit with nil Tree() err = %v, want object.ErrCorrupt", err)
			}

			mismatchCommitTree := &stubCommit{
				format: format,
				id:     rootCommit.ID(),
				tree:   otherEmptyTree,
			}
			if _, _, err := ComputeCommitPatchID(ctx, mismatchCommitTree, nil); !errors.Is(err, object.ErrFormatMismatch) {
				t.Fatalf("commit with cross-format Tree() err = %v, want object.ErrFormatMismatch", err)
			}

			nilParentTreeParent := &stubCommit{
				format: format,
				id:     rootCommit.ID(),
				tree:   nil,
			}
			childOfNilTreeParent := &stubCommit{
				format:  format,
				id:      emptyChild.ID(),
				parents: []object.Commit{nilParentTreeParent},
				tree:    tree1,
			}
			if _, _, err := ComputeCommitPatchID(ctx, childOfNilTreeParent, nil); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("parent with nil Tree() err = %v, want object.ErrCorrupt", err)
			}

			mismatchParentTreeParent := &stubCommit{
				format: format,
				id:     rootCommit.ID(),
				tree:   otherEmptyTree,
			}
			childOfMismatchTreeParent := &stubCommit{
				format:  format,
				id:      emptyChild.ID(),
				parents: []object.Commit{mismatchParentTreeParent},
				tree:    tree1,
			}
			if _, _, err := ComputeCommitPatchID(ctx, childOfMismatchTreeParent, nil); !errors.Is(err, object.ErrFormatMismatch) {
				t.Fatalf("parent with cross-format Tree() err = %v, want object.ErrFormatMismatch", err)
			}
		})
	}
}

type stubCommit struct {
	format  object.Format
	id      object.ID
	parents []object.Commit
	tree    object.Tree
}

func (c *stubCommit) Format() object.Format                { return c.format }
func (c *stubCommit) Kind() object.Kind                    { return object.KindCommit }
func (c *stubCommit) ID() object.ID                        { return c.id }
func (c *stubCommit) Size(context.Context) (uint64, error) { return 0, nil }
func (c *stubCommit) Open(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}
func (c *stubCommit) Tree(context.Context) (object.Tree, error) { return c.tree, nil }
func (c *stubCommit) Parents(context.Context) ([]object.Commit, error) {
	return c.parents, nil
}
func (c *stubCommit) Author(context.Context) (object.Identity, error) { return object.Identity{}, nil }
func (c *stubCommit) Committer(context.Context) (object.Identity, error) {
	return object.Identity{}, nil
}
func (c *stubCommit) Encoding(context.Context) (string, bool, error)        { return "", false, nil }
func (c *stubCommit) ExtraHeaders(context.Context) ([]object.Header, error) { return nil, nil }
func (c *stubCommit) Message(context.Context) (object.Content, error) {
	return object.NewStringContent(""), nil
}

func TestRapidPatchIDOrderInvarianceAndModularSum(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-patch-normalize",
		"REQ-merge-sequence-patch-sum",
		"REQ-merge-sequence-patch-empty",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		nFiles := rapid.IntRange(0, 8).Draw(rt, "nFiles")

		diffs := make([]diff.TreeDifference, 0, nFiles)
		for i := range nFiles {
			path := fmt.Sprintf("dir_%d/file_%d.dat", i%3, i)
			kind := rapid.IntRange(0, 4).Draw(rt, fmt.Sprintf("kind_%d", i))
			switch kind {
			case 0: // Added text
				body := rapid.SliceOfBytesMatching(`[a-z0-9 \t\v\f\n]{1,48}`).Draw(rt, fmt.Sprintf("add_%d", i))
				s, _ := makeFormatSide(format, path, object.ModeRegular, body)
				diffs = append(diffs, diff.TreeDifference{Path: path, Status: diff.StatusAdded, New: s})
			case 1: // Deleted executable
				body := rapid.SliceOfBytesMatching(`[a-z0-9 \t\n]{1,48}`).Draw(rt, fmt.Sprintf("del_%d", i))
				s, _ := makeFormatSide(format, path, object.ModeExecutable, body)
				diffs = append(diffs, diff.TreeDifference{Path: path, Status: diff.StatusDeleted, Old: s})
			case 2: // Modified text
				oldBody := rapid.SliceOfBytesMatching(`[a-f0-9 \t\n]{1,48}`).Draw(rt, fmt.Sprintf("mod_old_%d", i))
				newBody := rapid.SliceOfBytesMatching(`[a-f0-9 \t\n]{1,48}`).Draw(rt, fmt.Sprintf("mod_new_%d", i))
				sOld, _ := makeFormatSide(format, path, object.ModeRegular, oldBody)
				sNew, _ := makeFormatSide(format, path, object.ModeRegular, newBody)
				diffs = append(diffs, diff.TreeDifference{Path: path, Status: diff.StatusModified, Old: sOld, New: sNew})
			case 3: // Binary modification
				oldBin := append([]byte{0x00, 0x01}, rapid.SliceOfN(rapid.Byte(), 1, 24).Draw(rt, fmt.Sprintf("bin_old_%d", i))...)
				newBin := append([]byte{0x00, 0x02}, rapid.SliceOfN(rapid.Byte(), 1, 24).Draw(rt, fmt.Sprintf("bin_new_%d", i))...)
				sOld, _ := makeFormatSide(format, path, object.ModeRegular, oldBin)
				sNew, _ := makeFormatSide(format, path, object.ModeRegular, newBin)
				diffs = append(diffs, diff.TreeDifference{Path: path, Status: diff.StatusModified, Old: sOld, New: sNew})
			case 4: // Gitlink modification
				id1 := computeObjectID(format, object.KindCommit, []byte(fmt.Sprintf("c1_%d", i)))
				id2 := computeObjectID(format, object.KindCommit, []byte(fmt.Sprintf("c2_%d", i)))
				diffs = append(diffs, diff.TreeDifference{
					Path:   path,
					Status: diff.StatusModified,
					Old:    diff.Side{Present: true, Path: path, Mode: object.ModeGitlink, ID: id1},
					New:    diff.Side{Present: true, Path: path, Mode: object.ModeGitlink, ID: id2},
				})
			}
		}

		baseID, err := ComputePatchID(ctx, format, diffs, nil)
		if err != nil {
			rt.Fatalf("ComputePatchID(base): %v", err)
		}
		baseHdrID, err := ComputePatchHeaderID(ctx, format, diffs)
		if err != nil {
			rt.Fatalf("ComputePatchHeaderID(base): %v", err)
		}

		// Permute file order using rapid.Permutation.
		shuffled := rapid.Permutation(diffs).Draw(rt, "perm")

		permID, err := ComputePatchID(ctx, format, shuffled, nil)
		if err != nil {
			rt.Fatalf("ComputePatchID(shuffled): %v", err)
		}
		if permID != baseID {
			rt.Fatalf("file-order permutation changed ComputePatchID: %s != %s", permID, baseID)
		}

		permHdrID, err := ComputePatchHeaderID(ctx, format, shuffled)
		if err != nil {
			rt.Fatalf("ComputePatchHeaderID(shuffled): %v", err)
		}
		if permHdrID != baseHdrID {
			rt.Fatalf("file-order permutation changed ComputePatchHeaderID: %s != %s", permHdrID, baseHdrID)
		}

		// Partition into two halves and verify additive homomorphism under carry-propagating byte sum.
		splitAt := rapid.IntRange(0, len(diffs)).Draw(rt, "splitAt")
		leftID, err := ComputePatchID(ctx, format, slices.Clone(diffs[:splitAt]), nil)
		if err != nil {
			rt.Fatalf("left ComputePatchID: %v", err)
		}
		rightID, err := ComputePatchID(ctx, format, slices.Clone(diffs[splitAt:]), nil)
		if err != nil {
			rt.Fatalf("right ComputePatchID: %v", err)
		}
		if wantSum := modularSumIDs(t, format, leftID, rightID); baseID != wantSum {
			rt.Fatalf("split modular sum mismatch: got %s, want %s", baseID, wantSum)
		}
	})

	// ComputePatchID attaches SideDirection(ctx) on old vs new sides so same-path NullID overlays hash non-identically.
	nullID, _ := object.SHA1.NullID()
	nullPair := []diff.TreeDifference{{
		Status: diff.StatusModified,
		Old:    diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: nullID},
		New:    diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: nullID},
	}}
	pid, err := ComputePatchID(ctx, object.SHA1, nullPair, diff.FuncContentSource{
		SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) { return 4, nil },
		ReadFunc: func(sCtx context.Context, _ diff.Side) ([]byte, error) {
			if isNew, ok := diff.SideDirection(sCtx); ok && isNew {
				return []byte("new\n"), nil
			}
			return []byte("old\n"), nil
		},
	})
	if err != nil || pid.IsNull() {
		t.Fatalf("ComputePatchID on same-path NullID overlay = (%s, %v), want non-null patch-id", pid, err)
	}
}
