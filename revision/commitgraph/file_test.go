package commitgraph_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestOpenFileFormatsHeaderAndEnvelopeValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-header",
		"REQ-commit-graph-table",
		"REQ-commit-graph-bounds",
		"REQ-commit-graph-required",
		"REQ-commit-graph-unknown",
		"REQ-commit-graph-trailer",
		"REQ-commit-graph-check",
		"REQ-commit-graph-open-format",
		"REQ-commit-graph-open-success",
	)

	ctx := context.Background()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		store := newMemStore(format)
		root := makeCommit(t, store, 1_700_000_000, nil, commitSpecOpts{
			files: map[string]string{"a.txt": "alpha"},
		})
		opts := commitgraph.DefaultWriteOptions()
		opts.ChangedPaths = commitgraph.ChangedPathsEnabled
		built, err := commitgraph.Build(ctx, store, nil, opts)
		if err != nil {
			t.Fatalf("Build(%s): %v", format, err)
		}

		f, err := commitgraph.OpenFileAt(format, built.Bytes, "objects/info/commit-graph")
		if err != nil {
			t.Fatalf("OpenFileAt(%s): %v", format, err)
		}
		if f.Format() != format {
			t.Fatalf("Format() = %s, want %s", f.Format(), format)
		}
		if f.Location() != "objects/info/commit-graph" {
			t.Fatalf("Location() = %q", f.Location())
		}
		if f.NumCommits() != 1 || f.NumBaseGraphs() != 0 {
			t.Fatalf("NumCommits=%d NumBaseGraphs=%d", f.NumCommits(), f.NumBaseGraphs())
		}
		if pos, ok := f.Lookup(root.ID()); !ok || pos != 0 {
			t.Fatalf("Lookup(root) = (%d, %v), want (0, true)", pos, ok)
		}

		// Invalid caller format.
		if _, err := commitgraph.OpenFile(object.Format(99), built.Bytes); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("OpenFile(invalid format) err = %v, want ErrInvalidID", err)
		}

		// Recognized wrong hash format -> FormatMismatchError, NOT CorruptError.
		otherFmt := object.SHA256
		if format == object.SHA256 {
			otherFmt = object.SHA1
		}
		_, err = commitgraph.OpenFileAt(otherFmt, built.Bytes, "graph-path")
		var fmtErr *object.FormatMismatchError
		if !errors.As(err, &fmtErr) || fmtErr.Expected != otherFmt || fmtErr.Actual != format {
			t.Fatalf("OpenFileAt(wrong format) err = %v, want FormatMismatchError(%s vs %s)", err, otherFmt, format)
		}
		if errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("recognized wrong hash format must not match ErrCorrupt: %v", err)
		}

		// Unknown hash byte -> CorruptError naming location.
		badHash := bytes.Clone(built.Bytes)
		badHash[5] = 99
		_, err = commitgraph.OpenFileAt(format, badHash, "bad-hash-loc")
		var corrErr *object.CorruptError
		if !errors.As(err, &corrErr) || corrErr.Location != "bad-hash-loc" {
			t.Fatalf("unknown hash byte err = %v, want CorruptError at bad-hash-loc", err)
		}

		// Bad magic and unsupported version -> CorruptError.
		badMagic := bytes.Clone(built.Bytes)
		badMagic[0] = 'X'
		if _, err := commitgraph.OpenFile(format, badMagic); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("bad magic err = %v, want ErrCorrupt", err)
		}
		badVer := bytes.Clone(built.Bytes)
		badVer[4] = 2
		if _, err := commitgraph.OpenFile(format, badVer); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("bad version err = %v, want ErrCorrupt", err)
		}

		// Truncated buffer -> CorruptError.
		if _, err := commitgraph.OpenFile(format, built.Bytes[:5]); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("truncated header err = %v, want ErrCorrupt", err)
		}
		if _, err := commitgraph.OpenFile(format, built.Bytes[:16]); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("truncated table err = %v, want ErrCorrupt", err)
		}

		// Corrupted trailer checksum -> CorruptError.
		badSum := bytes.Clone(built.Bytes)
		badSum[len(badSum)-1] ^= 0xff
		if _, err := commitgraph.OpenFile(format, badSum); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("corrupt trailer err = %v, want ErrCorrupt", err)
		}
	}
}

func TestOpenFileChunkTableUnknownChunksAndRecordBounds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-table",
		"REQ-commit-graph-bounds",
		"REQ-commit-graph-required",
		"REQ-commit-graph-unknown",
		"REQ-commit-graph-fanout",
		"REQ-commit-graph-ids",
		"REQ-commit-graph-data",
		"REQ-commit-graph-parents",
		"REQ-commit-graph-edges",
		"REQ-commit-graph-position-domain",
		"REQ-commit-graph-time-bits",
		"REQ-commit-graph-generation-offsets",
		"REQ-commit-graph-generation-overflow",
		"REQ-commit-graph-bloom-index",
		"REQ-commit-graph-bloom-header",
		"REQ-commit-graph-bloom-unusable",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)
	p1 := makeCommit(t, store, 100, nil, commitSpecOpts{files: map[string]string{"f": "1"}})
	p2 := makeCommit(t, store, (1<<33)+500, nil, commitSpecOpts{files: map[string]string{"f": "2"}})
	p3 := makeCommit(t, store, 200, nil, commitSpecOpts{files: map[string]string{"f": "3"}})
	p4 := makeCommit(t, store, 300, nil, commitSpecOpts{files: map[string]string{"f": "4"}})
	// Octopus merge with 4 parents AND parent timestamp > (1<<33) while child timestamp = 50 -> >2^31 GDO2 overflow!
	octo := makeCommit(t, store, 50, []object.Commit{p1, p2, p3, p4}, commitSpecOpts{
		files: map[string]string{"f": "merged"},
	})

	opts := commitgraph.DefaultWriteOptions()
	opts.ChangedPaths = commitgraph.ChangedPathsEnabled
	res, err := commitgraph.Build(ctx, store, nil, opts)
	if err != nil {
		t.Fatalf("Build(octopus+overflow): %v", err)
	}
	f, err := commitgraph.OpenFile(object.SHA1, res.Bytes)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if !f.HasGenerationData() || !f.HasUsableBloom() {
		t.Fatalf("expected generation data and usable Bloom")
	}

	// Verify 34-bit timestamp (bit 33 set on p2) and >2^31 GDO2 corrected-date offset on octo.
	p2Pos, ok := f.Lookup(p2.ID())
	if !ok {
		t.Fatalf("Lookup(p2) failed")
	}
	p2Rec, err := f.Record(p2Pos)
	if err != nil {
		t.Fatalf("Record(p2): %v", err)
	}
	if want := uint64((1 << 33) + 500); p2Rec.RawCommitterTime != want {
		t.Fatalf("p2 RawCommitterTime = %d, want %d", p2Rec.RawCommitterTime, want)
	}

	octoPos, ok := f.Lookup(octo.ID())
	if !ok {
		t.Fatalf("Lookup(octo) failed")
	}
	octoData, err := f.CommitDataAt(octoPos)
	if err != nil {
		t.Fatalf("CommitDataAt(octo): %v", err)
	}
	wantParents := []object.ID{p1.ID(), p2.ID(), p3.ID(), p4.ID()}
	if len(octoData.ParentIDs) != 4 {
		t.Fatalf("octo parents len = %d, want 4", len(octoData.ParentIDs))
	}
	for i, wantID := range wantParents {
		if octoData.ParentIDs[i] != wantID {
			t.Fatalf("octo parent[%d] = %s, want %s", i, octoData.ParentIDs[i], wantID)
		}
	}
	if wantCorr := uint64((1 << 33) + 501); octoData.CorrectedDate != wantCorr {
		t.Fatalf("octo CorrectedDate = %d, want %d", octoData.CorrectedDate, wantCorr)
	}
	if _, _, hasGDO2 := findChunkPayloadRange(f, commitgraph.ChunkGenerationDataOverflow); !hasGDO2 {
		t.Fatalf("expected GDO2 chunk for >2^31 corrected-date offset")
	}

	// Extract valid chunks from f and append unknown chunks (BFXL, GDAT, GDOV, non-ASCII).
	extractChunks := func(skip map[uint32]bool) []customChunk {
		var out []customChunk
		raw := f.Bytes()
		for _, sp := range f.Chunks() {
			if skip[sp.ID] {
				continue
			}
			out = append(out, customChunk{
				id:   sp.ID,
				data: bytes.Clone(raw[sp.Offset : sp.Offset+sp.Length]),
			})
		}
		return out
	}

	withUnknown := append(extractChunks(nil),
		customChunk{id: 0x4246584c, data: []byte{1, 2, 3, 4}},       // BFXL
		customChunk{id: 0x47444154, data: make([]byte, 20)},         // GDAT
		customChunk{id: 0x47444f56, data: make([]byte, 8)},          // GDOV
		customChunk{id: 0x01020304, data: []byte{0xaa, 0xbb, 0xcc}}, // non-printable chunk ID
	)
	unknownBytes := assembleCustomCGPH(t, object.SHA1, 1, 1, 0, withUnknown)
	uf, err := commitgraph.OpenFile(object.SHA1, unknownBytes)
	if err != nil {
		t.Fatalf("OpenFile(unknown chunks): %v", err)
	}
	if uf.NumCommits() != f.NumCommits() {
		t.Fatalf("NumCommits = %d, want %d", uf.NumCommits(), f.NumCommits())
	}
	foundHexName := false
	for _, sp := range uf.Chunks() {
		if sp.ID == 0x01020304 && sp.Name() == "0x01020304" {
			foundHexName = true
		}
	}
	if !foundHexName {
		t.Fatalf("expected non-ASCII ChunkSpan.Name() = 0x01020304")
	}

	// Unpaired BIDX only or BDAT only: OpenFile succeeds with HasUsableBloom() == false.
	bidxOnly := assembleCustomCGPH(t, object.SHA1, 1, 1, 0, extractChunks(map[uint32]bool{
		commitgraph.ChunkBloomData: true,
	}))
	bf1, err := commitgraph.OpenFile(object.SHA1, bidxOnly)
	if err != nil || bf1.HasUsableBloom() {
		t.Fatalf("unpaired BIDX OpenFile err=%v HasUsableBloom=%v", err, bf1 != nil && bf1.HasUsableBloom())
	}
	bdatOnly := assembleCustomCGPH(t, object.SHA1, 1, 1, 0, extractChunks(map[uint32]bool{
		commitgraph.ChunkBloomIndexes: true,
	}))
	bf2, err := commitgraph.OpenFile(object.SHA1, bdatOnly)
	if err != nil || bf2.HasUsableBloom() {
		t.Fatalf("unpaired BDAT OpenFile err=%v HasUsableBloom=%v", err, bf2 != nil && bf2.HasUsableBloom())
	}

	// Unsupported BloomSettings version (99): OpenFile succeeds, HasUsableBloom() == false, RawBloomSettings() == true.
	unsupportedBloomChunks := extractChunks(nil)
	for i := range unsupportedBloomChunks {
		if unsupportedBloomChunks[i].id == commitgraph.ChunkBloomData {
			binary.BigEndian.PutUint32(unsupportedBloomChunks[i].data[0:4], 99)
		}
	}
	ufBloom, err := commitgraph.OpenFile(object.SHA1, assembleCustomCGPH(t, object.SHA1, 1, 1, 0, unsupportedBloomChunks))
	if err != nil {
		t.Fatalf("unsupported Bloom version OpenFile err: %v", err)
	}
	if ufBloom.HasUsableBloom() {
		t.Fatalf("unsupported Bloom version must report HasUsableBloom() == false")
	}
	if rawSettings, ok := ufBloom.RawBloomSettings(); !ok || rawSettings.HashVersion != 99 {
		t.Fatalf("RawBloomSettings() = (%+v, %v), want HashVersion=99", rawSettings, ok)
	}

	// Missing required chunk (CDAT) -> CorruptError.
	missingCDAT := assembleCustomCGPH(t, object.SHA1, 1, 1, 0, extractChunks(map[uint32]bool{
		commitgraph.ChunkCommitData: true,
	}))
	if _, err := commitgraph.OpenFile(object.SHA1, missingCDAT); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("missing CDAT err = %v, want ErrCorrupt", err)
	}

	// Duplicate chunk ID -> CorruptError.
	dupChunks := append(extractChunks(nil), customChunk{id: commitgraph.ChunkOIDFanout, data: make([]byte, 1024)})
	if _, err := commitgraph.OpenFile(object.SHA1, assembleCustomCGPH(t, object.SHA1, 1, 1, 0, dupChunks)); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("duplicate chunk ID err = %v, want ErrCorrupt", err)
	}

	// Unexpected BASE chunk when base count == 0 -> CorruptError.
	extraBase := append(extractChunks(nil), customChunk{id: commitgraph.ChunkBaseGraphs, data: make([]byte, 20)})
	if _, err := commitgraph.OpenFile(object.SHA1, assembleCustomCGPH(t, object.SHA1, 1, 1, 0, extraBase)); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("unexpected BASE err = %v, want ErrCorrupt", err)
	}

	// Out-of-order OIDL -> CorruptError.
	badOIDLChunks := extractChunks(nil)
	for i := range badOIDLChunks {
		if badOIDLChunks[i].id == commitgraph.ChunkOIDLookup {
			copy(badOIDLChunks[i].data[20:40], badOIDLChunks[i].data[0:20])
		}
	}
	if _, err := commitgraph.OpenFile(object.SHA1, assembleCustomCGPH(t, object.SHA1, 1, 1, 0, badOIDLChunks)); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("duplicate OIDL err = %v, want ErrCorrupt", err)
	}

	// Out-of-range standalone parent position -> CorruptError.
	badParentChunks := extractChunks(nil)
	for i := range badParentChunks {
		if badParentChunks[i].id == commitgraph.ChunkCommitData {
			binary.BigEndian.PutUint32(badParentChunks[i].data[20:24], 999)
		}
	}
	if _, err := commitgraph.OpenFile(object.SHA1, assembleCustomCGPH(t, object.SHA1, 1, 1, 0, badParentChunks)); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("out-of-range parent pos err = %v, want ErrCorrupt", err)
	}

	// Unterminated EDGE list -> CorruptError.
	badEdgeChunks := extractChunks(nil)
	for i := range badEdgeChunks {
		if badEdgeChunks[i].id == commitgraph.ChunkExtraEdges {
			for off := 0; off+4 <= len(badEdgeChunks[i].data); off += 4 {
				w := binary.BigEndian.Uint32(badEdgeChunks[i].data[off : off+4])
				binary.BigEndian.PutUint32(badEdgeChunks[i].data[off:off+4], w&commitgraph.EdgePositionMask)
			}
		}
	}
	if _, err := commitgraph.OpenFile(object.SHA1, assembleCustomCGPH(t, object.SHA1, 1, 1, 0, badEdgeChunks)); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("unterminated EDGE err = %v, want ErrCorrupt", err)
	}

	// Corrected-date uint64 overflow in GDO2 -> CorruptError.
	badGDO2Chunks := extractChunks(nil)
	for i := range badGDO2Chunks {
		if badGDO2Chunks[i].id == commitgraph.ChunkGenerationDataOverflow {
			binary.BigEndian.PutUint64(badGDO2Chunks[i].data[0:8], math.MaxUint64)
		}
	}
	if _, err := commitgraph.OpenFile(object.SHA1, assembleCustomCGPH(t, object.SHA1, 1, 1, 0, badGDO2Chunks)); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("GDO2 uint64 overflow err = %v, want ErrCorrupt", err)
	}

	// Out-of-bounds BIDX offset -> CorruptError.
	badBIDXChunks := extractChunks(nil)
	for i := range badBIDXChunks {
		if badBIDXChunks[i].id == commitgraph.ChunkBloomIndexes {
			binary.BigEndian.PutUint32(badBIDXChunks[i].data[0:4], 999999)
		}
	}
	if _, err := commitgraph.OpenFile(object.SHA1, assembleCustomCGPH(t, object.SHA1, 1, 1, 0, badBIDXChunks)); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("out-of-bounds BIDX err = %v, want ErrCorrupt", err)
	}

	// Extreme 31-bit EDGE and GDA2 overflow words (0xfffffffe and 0xffffffff) must
	// evaluate bounds in uint64 without overflowing 32-bit int arithmetic.
	for _, extremeWord := range []uint32{0xfffffffe, 0xffffffff} {
		extremeEdge := extractChunks(nil)
		for i := range extremeEdge {
			if extremeEdge[i].id == commitgraph.ChunkCommitData {
				binary.BigEndian.PutUint32(extremeEdge[i].data[20:24], 0)
				binary.BigEndian.PutUint32(extremeEdge[i].data[24:28], extremeWord)
			}
		}
		rawExtremeEdge := assembleCustomCGPH(t, object.SHA1, 1, 1, 0, extremeEdge)
		if _, err := commitgraph.OpenFile(object.SHA1, rawExtremeEdge); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("extreme EDGE word 0x%x OpenFile err = %v, want ErrCorrupt", extremeWord, err)
		}
		if rep := commitgraph.InspectBytes(rawExtremeEdge); len(rep.Diagnostics) == 0 {
			t.Fatalf("extreme EDGE word 0x%x InspectBytes diagnostics empty", extremeWord)
		}

		extremeGDA2 := extractChunks(nil)
		for i := range extremeGDA2 {
			if extremeGDA2[i].id == commitgraph.ChunkGenerationData {
				binary.BigEndian.PutUint32(extremeGDA2[i].data[0:4], extremeWord)
			}
		}
		rawExtremeGDA2 := assembleCustomCGPH(t, object.SHA1, 1, 1, 0, extremeGDA2)
		if _, err := commitgraph.OpenFile(object.SHA1, rawExtremeGDA2); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("extreme GDA2 word 0x%x OpenFile err = %v, want ErrCorrupt", extremeWord, err)
		}
		if rep := commitgraph.InspectBytes(rawExtremeGDA2); len(rep.Diagnostics) == 0 {
			t.Fatalf("extreme GDA2 word 0x%x InspectBytes diagnostics empty", extremeWord)
		}
	}
}

func TestInspectBytesDiagnosticSafety(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-record-access",
		"REQ-commit-graph-record-input",
		"REQ-commit-graph-record-safety",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, nil, commitSpecOpts{files: map[string]string{"x.txt": "hello"}})
	c2 := makeCommit(t, store, 2000, []object.Commit{c1}, commitSpecOpts{files: map[string]string{"x.txt": "world"}})

	opts := commitgraph.DefaultWriteOptions()
	opts.ChangedPaths = commitgraph.ChangedPathsEnabled
	res, err := commitgraph.Build(ctx, store, nil, opts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	rep := commitgraph.InspectBytes(res.Bytes)
	if !rep.ChecksumValid || len(rep.UndecodableRegions) != 0 || len(rep.Records) != 2 {
		t.Fatalf("InspectBytes(valid): ChecksumValid=%v Undecodable=%v Records=%d",
			rep.ChecksumValid, rep.UndecodableRegions, len(rep.Records))
	}
	if !rep.HasBloomSettings || rep.BloomSettings != commitgraph.DefaultBloomSettings() {
		t.Fatalf("InspectBytes BloomSettings = %+v (ok=%v)", rep.BloomSettings, rep.HasBloomSettings)
	}
	seenC2 := false
	for _, r := range rep.Records {
		if r.CommitID == c2.ID() {
			seenC2 = true
			if !r.ParentsValid || len(r.ParentPositions) != 1 || !r.GenerationValid || !r.HasBloomFilter {
				t.Fatalf("unexpected inspected c2 record: %+v", r)
			}
		}
	}
	if !seenC2 {
		t.Fatalf("c2 missing from InspectBytes records")
	}

	// Damaged trailer checksum: InspectBytes reports ChecksumValid=false yet still decodes safe records.
	corruptTrailer := bytes.Clone(res.Bytes)
	corruptTrailer[len(corruptTrailer)-1] ^= 0x55
	repBadSum := commitgraph.InspectBytes(corruptTrailer)
	if repBadSum.ChecksumValid {
		t.Fatalf("expected ChecksumValid=false on corrupted trailer")
	}
	if len(repBadSum.Records) != 2 {
		t.Fatalf("expected 2 decoded records despite bad trailer, got %d", len(repBadSum.Records))
	}

	// Truncated header and truncated chunk table report UndecodableRegions without panicking.
	repTiny := commitgraph.InspectBytes([]byte("CGP"))
	if len(repTiny.UndecodableRegions) == 0 {
		t.Fatalf("expected undecodable header region on 3-byte input")
	}
	repShort := commitgraph.InspectBytes(res.Bytes[:14])
	if len(repShort.UndecodableRegions) == 0 {
		t.Fatalf("expected undecodable chunk-table region on 14-byte input")
	}
}

func TestOpenFileAndInspectBytesRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-bounds",
		"REQ-commit-graph-fanout",
		"REQ-commit-graph-ids",
		"REQ-commit-graph-record-safety",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)
	var commits []object.Commit
	for i := range 12 {
		var parents []object.Commit
		if i > 0 {
			parents = append(parents, commits[i-1])
		}
		commits = append(commits, makeCommit(t, store, int64(1000+i*10), parents, commitSpecOpts{
			files: map[string]string{"v.txt": string(rune('a' + i))},
		}))
	}
	res, err := commitgraph.Build(ctx, store, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	validGraph, err := commitgraph.OpenFile(object.SHA1, res.Bytes)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		// Property 1: Lookup finds every member commit at its exact OIDL slot and rejects random non-members.
		for pos := uint32(0); pos < validGraph.NumCommits(); pos++ {
			cid, err := validGraph.CommitID(pos)
			if err != nil {
				rt.Fatalf("CommitID(%d): %v", pos, err)
			}
			gotPos, ok := validGraph.Lookup(cid)
			if !ok || gotPos != pos {
				rt.Fatalf("Lookup(%s) = (%d, %v), want (%d, true)", cid, gotPos, ok, pos)
			}
		}
		rawProbe := rapid.SliceOfN(rapid.Byte(), 20, 20).Draw(rt, "probe")
		probeID, err := object.IDFromRawBytes(object.SHA1, rawProbe)
		if err == nil {
			if pos, ok := validGraph.Lookup(probeID); ok {
				gotID, _ := validGraph.CommitID(pos)
				if gotID != probeID {
					rt.Fatalf("Lookup returned wrong slot %d (%s != %s)", pos, gotID, probeID)
				}
			}
		}

		// Property 2: Arbitrary mutated buffers never panic in OpenFile or InspectBytes.
		useMutated := rapid.Bool().Draw(rt, "mutated")
		var buf []byte
		if useMutated {
			buf = bytes.Clone(res.Bytes)
			mutCount := rapid.IntRange(1, 4).Draw(rt, "mutCount")
			for range mutCount {
				idx := rapid.IntRange(0, len(buf)-1).Draw(rt, "idx")
				buf[idx] ^= rapid.Byte().Draw(rt, "xor")
			}
			if rapid.Bool().Draw(rt, "rehash") && len(buf) > 28 {
				buf = recomputeTrailer(t, object.SHA1, buf)
			}
			if rapid.Bool().Draw(rt, "truncate") {
				cut := rapid.IntRange(0, len(buf)).Draw(rt, "cut")
				buf = buf[:cut]
			}
		} else {
			buf = rapid.SliceOfN(rapid.Byte(), 0, 256).Draw(rt, "randomBytes")
		}
		_, _ = commitgraph.OpenFile(object.SHA1, buf)
		_ = commitgraph.InspectBytes(buf)
	})
}
