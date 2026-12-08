package midx_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
)

func TestVerifyMIDXBytesAndLayer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	mkID := func(b byte) object.ID {
		id, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{b}, 20))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	id1 := mkID(0x11)
	id2 := mkID(0x22)
	packSum := mkID(0xaa)

	idxBytes, err := pack.EncodeIndexV2(object.SHA1, []pack.IndexEntry{
		{ID: id1, Offset: 12, CRC32: 1, HasCRC32: true},
		{ID: id2, Offset: 64, CRC32: 2, HasCRC32: true},
	}, packSum)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := pack.DecodeIndex(object.SHA1, idxBytes)
	if err != nil {
		t.Fatal(err)
	}

	entries := []midx.Entry{
		{ID: id1, PackIndex: 0, Offset: 12},
		{ID: id2, PackIndex: 0, Offset: 64},
	}
	midxBytes, midxSum, err := midx.Encode(object.SHA1, midx.Version1, []string{"pack-aaaa.idx"}, entries)
	if err != nil {
		t.Fatal(err)
	}
	revBytes, err := midx.EncodeReverseIndex(object.SHA1, entries, 0, 0, midxSum)
	if err != nil {
		t.Fatal(err)
	}

	var cleanRep object.VerifyReport
	dec, err := midx.VerifyBytes(object.SHA1, midxBytes, "multi-pack-index", &cleanRep)
	if err != nil || !cleanRep.OK() || len(cleanRep.Findings) != 0 {
		t.Fatalf("VerifyMIDXBytes(clean) = (%+v, %v), findings=%+v", dec, err, cleanRep.Findings)
	}
	seenIDs := make(map[object.ID]string)
	if err := midx.VerifyLayer(ctx, object.SHA1, "multi-pack-index", "multi-pack-index.rev", dec, midxSum, 0, []*pack.Index{idx}, revBytes, seenIDs, false, &cleanRep); err != nil {
		t.Fatalf("VerifyMIDXLayer(clean): %v", err)
	}
	if !cleanRep.OK() || len(cleanRep.Findings) != 0 {
		t.Fatalf("expected clean report, got %+v", cleanRep.Findings)
	}

	viewDec, err := midx.OpenView(object.SHA1, midxBytes)
	if err != nil {
		t.Fatalf("OpenMIDXView(clean): %v", err)
	}
	viewIdx, err := pack.OpenIndexView(object.SHA1, idxBytes)
	if err != nil || viewIdx.Entries != nil {
		t.Fatalf("OpenIndexView(clean) = (%v, %v), want nil Entries slice", viewIdx, err)
	}
	var viewRep object.VerifyReport
	if err := midx.VerifyLayer(ctx, object.SHA1, "multi-pack-index", "multi-pack-index.rev", viewDec, midxSum, 0, []*pack.Index{viewIdx}, revBytes, make(map[object.ID]string), false, &viewRep); err != nil {
		t.Fatalf("VerifyMIDXLayer(view): %v", err)
	}
	if !viewRep.OK() || len(viewRep.Findings) != 0 {
		t.Fatalf("expected clean view report, got %+v", viewRep.Findings)
	}

	// Corrupt MIDX bytes record midx-format damaged finding.
	var badBytesRep object.VerifyReport
	if _, err := midx.VerifyBytes(object.SHA1, []byte("bad"), "multi-pack-index", &badBytesRep); !errors.Is(err, pack.ErrInvalid) {
		t.Fatalf("VerifyMIDXBytes(bad) err = %v, want ErrInvalidPack", err)
	}
	if badBytesRep.OK() || len(badBytesRep.Findings) != 1 || badBytesRep.Findings[0].Check != "midx-format" {
		t.Fatalf("unexpected badBytesRep: %+v", badBytesRep.Findings)
	}

	// Duplicate cross-layer ID, wrong expected checksum, and damaged .rev bytes record findings.
	badRev := slices.Clone(revBytes)
	badRev[len(badRev)-1] ^= 0xff
	var layerRep object.VerifyReport
	if err := midx.VerifyLayer(ctx, object.SHA1, "layer-2.midx", "layer-2.rev", dec, mkID(0xff), 0, []*pack.Index{idx}, badRev, seenIDs, false, &layerRep); err != nil {
		t.Fatalf("VerifyMIDXLayer(damaged): %v", err)
	}
	if layerRep.OK() || len(layerRep.Findings) < 3 {
		t.Fatalf("expected >= 3 findings (checksum, cross-layer duplicates, damaged .rev), got %+v", layerRep.Findings)
	}

	// Upfront format, nil-dec, and revOnly context-cancellation validation.
	if err := midx.VerifyLayer(ctx, object.FormatUnset, "m", "m.rev", dec, midxSum, 0, []*pack.Index{idx}, revBytes, nil, true, &layerRep); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("VerifyMIDXLayer(FormatUnset, revOnly) = %v, want ErrInvalidID", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := midx.VerifyLayer(cctx, object.SHA1, "m", "m.rev", dec, midxSum, 0, []*pack.Index{idx}, revBytes, nil, true, &layerRep); !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyMIDXLayer(canceled, revOnly) = %v, want context.Canceled", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected VerifyMIDXLayer(..., nil dec) to panic")
			}
		}()
		_ = midx.VerifyLayer(ctx, object.SHA1, "m", "m.rev", nil, midxSum, 0, nil, nil, nil, true, &layerRep)
	}()

	// Verify embedded RIDX and BTMP checks in VerifyMIDXLayer.
	revOrder := midx.ComputeReverseOrder(entries, 0)
	spans, err := midx.ComputeBitmappedPacks(1, entries, revOrder, 0)
	if err != nil {
		t.Fatal(err)
	}
	ridxPayload, err := midx.EncodeEmbeddedReverseOrder(revOrder, 0)
	if err != nil {
		t.Fatal(err)
	}
	withOptBytes, withOptSum, err := midx.AppendChunks(
		object.SHA1,
		midxBytes,
		midx.ExtraChunk{ID: midx.ChunkRIDX, Data: ridxPayload},
		midx.ExtraChunk{ID: midx.ChunkBTMP, Data: midx.EncodeBitmappedPacks(spans)},
	)
	if err != nil {
		t.Fatal(err)
	}
	withOptDec, err := midx.Decode(object.SHA1, withOptBytes)
	if err != nil {
		t.Fatal(err)
	}
	var optCleanRep object.VerifyReport
	if err := midx.VerifyLayer(ctx, object.SHA1, "opt.midx", "", withOptDec, withOptSum, 0, []*pack.Index{idx}, nil, make(map[object.ID]string), false, &optCleanRep); err != nil {
		t.Fatalf("VerifyMIDXLayer(embedded RIDX+BTMP): %v", err)
	}
	if !optCleanRep.OK() || len(optCleanRep.Findings) != 0 {
		t.Fatalf("expected clean report for embedded RIDX+BTMP, got %+v", optCleanRep.Findings)
	}

	// Damaged BTMP (wrong start position) records midx-btmp finding.
	badSpans := []midx.BitmappedPackSpan{{BitmapPos: 5, BitmapCount: 2}}
	badBTMPBytes, badBTMPSum, err := midx.AppendChunks(
		object.SHA1,
		midxBytes,
		midx.ExtraChunk{ID: midx.ChunkRIDX, Data: ridxPayload},
		midx.ExtraChunk{ID: midx.ChunkBTMP, Data: midx.EncodeBitmappedPacks(badSpans)},
	)
	if err != nil {
		t.Fatal(err)
	}
	badBTMPDec, err := midx.Decode(object.SHA1, badBTMPBytes)
	if err != nil {
		t.Fatal(err)
	}
	var badBTMPRep object.VerifyReport
	if err := midx.VerifyLayer(ctx, object.SHA1, "bad-btmp.midx", "", badBTMPDec, badBTMPSum, 0, []*pack.Index{idx}, nil, make(map[object.ID]string), false, &badBTMPRep); err != nil {
		t.Fatalf("VerifyMIDXLayer(bad BTMP): %v", err)
	}
	foundBTMPFinding := false
	for _, fd := range badBTMPRep.Findings {
		if fd.Check == "midx-btmp" && fd.Status == object.StatusDamaged {
			foundBTMPFinding = true
		}
	}
	if !foundBTMPFinding {
		t.Fatalf("expected midx-btmp damaged finding, got %+v", badBTMPRep.Findings)
	}

	// Without RIDX or .rev, VerifyMIDXLayer still catches BTMP non-contiguous partition and pseudo-pack order violations.
	noRevBadBTMPBytes, noRevBadSum, err := midx.AppendChunks(
		object.SHA1,
		midxBytes,
		midx.ExtraChunk{ID: midx.ChunkBTMP, Data: midx.EncodeBitmappedPacks([]midx.BitmappedPackSpan{{BitmapPos: 3, BitmapCount: 2}})},
	)
	if err != nil {
		t.Fatal(err)
	}
	noRevBadDec, err := midx.Decode(object.SHA1, noRevBadBTMPBytes)
	if err != nil {
		t.Fatal(err)
	}
	var noRevBadRep object.VerifyReport
	if err := midx.VerifyLayer(ctx, object.SHA1, "no-rev-bad-btmp.midx", "", noRevBadDec, noRevBadSum, 0, []*pack.Index{idx}, nil, make(map[object.ID]string), false, &noRevBadRep); err != nil {
		t.Fatalf("VerifyMIDXLayer(no rev, bad BTMP pos): %v", err)
	}
	foundNoRevBTMP := false
	for _, fd := range noRevBadRep.Findings {
		if fd.Check == "midx-btmp" && fd.Status == object.StatusDamaged {
			foundNoRevBTMP = true
		}
	}
	if !foundNoRevBTMP {
		t.Fatalf("expected midx-btmp finding without RIDX/.rev when BitmapPos != preceding, got %+v", noRevBadRep.Findings)
	}
}
