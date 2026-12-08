package pack_test

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

func TestVerifyPackfileFindingsAndStatuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	src, ids := buildSampleGraph(t, object.SHA1)

	wr, err := pack.Write(ctx, src, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	idxEntries := make([]pack.IndexEntry, len(wr.Entries))
	for i, we := range wr.Entries {
		idxEntries[i] = pack.IndexEntry{ID: we.ID, Offset: we.Offset, CRC32: we.CRC32, HasCRC32: true}
	}
	idxV2, _ := pack.EncodeIndexV2(object.SHA1, idxEntries, wr.PackChecksum)
	decIdx, _ := pack.DecodeIndex(object.SHA1, idxV2)
	revBytes, _ := pack.EncodeReverseIndex(decIdx)
	mtBytes, _ := pack.EncodeMtimes(decIdx, nil, time.Unix(1700000000, 0))

	// 1. Clean pack + v2 .idx + .rev + .mtimes -> OK() == true, 0 findings.
	var rep object.VerifyReport
	if err := pack.VerifyPackfile(ctx, object.SHA1, pack.VerifyInput{
		Stem: "pack-clean", PackPath: "pack-clean.pack", IdxPath: "pack-clean.idx",
		PackBytes: wr.PackBytes, IdxBytes: idxV2, RevBytes: revBytes, MtimesBytes: mtBytes,
	}, &rep); err != nil || !rep.OK() || len(rep.Findings) != 0 {
		t.Fatalf("clean VerifyPackfile: err=%v findings=%+v", err, rep.Findings)
	}

	// 2. Missing .idx (nil IdxBytes) -> StatusConcurrentlyReplaced (still OK()).
	var missingIdxRep object.VerifyReport
	if err := pack.VerifyPackfile(ctx, object.SHA1, pack.VerifyInput{
		IdxPath: "pack-gone.idx",
	}, &missingIdxRep); err != nil || !missingIdxRep.OK() || len(missingIdxRep.Findings) != 1 || missingIdxRep.Findings[0].Status != object.StatusConcurrentlyReplaced {
		t.Fatalf("missing .idx VerifyPackfile: err=%v findings=%+v", err, missingIdxRep.Findings)
	}

	// 2b. Present empty .idx ([]byte{}) -> StatusDamaged (!OK()).
	var emptyIdxRep object.VerifyReport
	if err := pack.VerifyPackfile(ctx, object.SHA1, pack.VerifyInput{
		Stem: "pack-emptyidx", PackPath: "pack-emptyidx.pack", IdxPath: "pack-emptyidx.idx",
		PackBytes: wr.PackBytes, IdxBytes: []byte{},
	}, &emptyIdxRep); err != nil || emptyIdxRep.OK() {
		t.Fatalf("empty .idx VerifyPackfile: err=%v findings=%+v", err, emptyIdxRep.Findings)
	}

	// 3. Missing .pack (nil PackBytes) for present .idx -> StatusDamaged (!OK()).
	var missingPackRep object.VerifyReport
	if err := pack.VerifyPackfile(ctx, object.SHA1, pack.VerifyInput{
		PackPath: "pack-missing.pack", IdxPath: "pack-missing.idx", IdxBytes: idxV2,
	}, &missingPackRep); err != nil || missingPackRep.OK() {
		t.Fatalf("missing .pack VerifyPackfile: err=%v findings=%+v", err, missingPackRep.Findings)
	}

	// 4. Version-1 index records StatusUnavailable for entry-crc32 while keeping OK() == true.
	idxV1, _ := pack.EncodeIndexV1(object.SHA1, idxEntries, wr.PackChecksum)
	var v1Rep object.VerifyReport
	if err := pack.VerifyPackfile(ctx, object.SHA1, pack.VerifyInput{
		Stem: "pack-v1", PackPath: "pack-v1.pack", IdxPath: "pack-v1.idx",
		PackBytes: wr.PackBytes, IdxBytes: idxV1,
	}, &v1Rep); err != nil || !v1Rep.OK() || len(v1Rep.Findings) == 0 {
		t.Fatalf("v1 VerifyPackfile: err=%v findings=%+v", err, v1Rep.Findings)
	}

	// 5. Corrupt .idx + present .rev/.mtimes -> index-format StatusDamaged + sidecars StatusUnavailable.
	var corruptIdxRep object.VerifyReport
	badIdx := slices.Clone(idxV2)
	badIdx[len(badIdx)-1] ^= 0xff
	if err := pack.VerifyPackfile(ctx, object.SHA1, pack.VerifyInput{
		Stem: "pack-badidx", PackPath: "pack-badidx.pack", IdxPath: "pack-badidx.idx",
		PackBytes: wr.PackBytes, IdxBytes: badIdx, RevBytes: revBytes, MtimesBytes: mtBytes,
	}, &corruptIdxRep); err != nil || corruptIdxRep.OK() {
		t.Fatalf("corrupt .idx VerifyPackfile: err=%v findings=%+v", err, corruptIdxRep.Findings)
	}

	// 6. Corrupt pack byte -> StatusDamaged.
	var corruptPackRep object.VerifyReport
	badPack := slices.Clone(wr.PackBytes)
	badPack[12] ^= 0xff
	if err := pack.VerifyPackfile(ctx, object.SHA1, pack.VerifyInput{
		Stem: "pack-bad", PackPath: "pack-bad.pack", IdxPath: "pack-bad.idx",
		PackBytes: badPack, IdxBytes: idxV2,
	}, &corruptPackRep); err != nil || corruptPackRep.OK() {
		t.Fatalf("corrupt .pack VerifyPackfile: err=%v findings=%+v", err, corruptPackRep.Findings)
	}

	// 7. Upfront format and nil-report validation.
	var invalidFmtRep object.VerifyReport
	if err := pack.VerifyPackfile(ctx, object.FormatUnset, pack.VerifyInput{}, &invalidFmtRep); err == nil {
		t.Fatal("VerifyPackfile(FormatUnset) = nil, want ErrInvalidID")
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected VerifyPackfile(..., nil report) to panic")
			}
		}()
		_ = pack.VerifyPackfile(ctx, object.SHA1, pack.VerifyInput{}, nil)
	}()

	// 8. VerifyPackfileWithOptions and VerifyPackReaderAt(WithOptions) invoke OnRawCopy and stream cleanly.
	seenCopies := make(map[object.ID]uint64)
	var withOptsRep object.VerifyReport
	if err := pack.VerifyPackfileWithOptions(ctx, object.SHA1, pack.VerifyInput{
		Stem: "pack-clean", PackPath: "pack-clean.pack", IdxPath: "pack-clean.idx",
		PackBytes: wr.PackBytes, IdxBytes: idxV2,
	}, &withOptsRep, object.VerifyOptions{
		OnRawCopy: func(_ context.Context, path string, offset uint64, id object.ID, decl []byte, payload []byte) error {
			if path != "pack-clean.pack" || len(decl) == 0 || payload == nil {
				t.Fatalf("unexpected OnRawCopy args: path=%q decl=%q", path, decl)
			}
			seenCopies[id] = offset
			return nil
		},
	}); err != nil || !withOptsRep.OK() || len(seenCopies) != len(ids) {
		t.Fatalf("VerifyPackfileWithOptions = (err=%v, seen=%d, want=%d)", err, len(seenCopies), len(ids))
	}

	var raRep object.VerifyReport
	if err := pack.VerifyPackReaderAt(ctx, object.SHA1, pack.ReaderAtVerifyInput{
		Stem: "pack-ra", PackPath: "pack-ra.pack", IdxPath: "pack-ra.idx",
		Pack:        bytes.NewReader(wr.PackBytes),
		PackSize:    int64(len(wr.PackBytes)),
		IdxBytes:    idxV2,
		RevBytes:    revBytes,
		MtimesBytes: mtBytes,
	}, &raRep); err != nil || !raRep.OK() || len(raRep.Findings) != 0 {
		t.Fatalf("VerifyPackReaderAt(clean): err=%v findings=%+v", err, raRep.Findings)
	}

	cbSentinel := context.DeadlineExceeded
	var cbErrRep object.VerifyReport
	if err := pack.VerifyPackReaderAtWithOptions(ctx, object.SHA1, pack.ReaderAtVerifyInput{
		Stem: "pack-clean", PackPath: "pack-clean.pack", IdxPath: "pack-clean.idx",
		Pack:     bytes.NewReader(wr.PackBytes),
		PackSize: int64(len(wr.PackBytes)),
		IdxBytes: idxV2,
	}, &cbErrRep, object.VerifyOptions{
		OnRawCopy: func(context.Context, string, uint64, object.ID, []byte, []byte) error { return cbSentinel },
	}); err != cbSentinel {
		t.Fatalf("VerifyPackReaderAtWithOptions(cbErr) = %v, want %v", err, cbSentinel)
	}
}
