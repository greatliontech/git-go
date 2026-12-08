package bitmap_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestWireOpenInspectLookupAndPseudoMerges(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-header",
		"REQ-bitmap-flags",
		"REQ-bitmap-sections",
		"REQ-bitmap-type-order",
		"REQ-bitmap-entry",
		"REQ-bitmap-entry-flags",
		"REQ-bitmap-entry-unknown-flags",
		"REQ-bitmap-trailer",
		"REQ-bitmap-checks",
		"REQ-bitmap-hash-cache",
		"REQ-bitmap-name-hash",
		"REQ-bitmap-lookup",
		"REQ-bitmap-lookup-consistency",
		"REQ-bitmap-pseudo-pairs",
		"REQ-bitmap-pseudo-lookup",
		"REQ-bitmap-pseudo-extended",
		"REQ-bitmap-pseudo-footer",
		"REQ-bitmap-pseudo-read",
		"REQ-bitmap-record-inspection",
		"REQ-bitmap-native-records",
	)

	if bitmap.NameHash("dir/file.txt") != delta.NameHashV1("dir/file.txt") {
		t.Fatal("NameHash disagreed with delta.NameHashV1")
	}

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			ctx := context.Background()
			store := newMemStore(format)

			c1 := makeCommit(t, store, 100, nil, map[string]string{"a.txt": "alpha"}, "c1\n")
			c2 := makeCommit(t, store, 200, []object.Commit{c1}, map[string]string{"a.txt": "alpha", "dir/b.txt": "beta"}, "c2\n")
			c3 := makeCommit(t, store, 300, []object.Commit{c2}, map[string]string{"a.txt": "alpha", "dir/b.txt": "beta", "c.txt": "gamma"}, "c3\n")
			tg := makeTag(t, store, "v1.0", c3, 310)

			_, space := buildPackIndexAndSpace(t, format, store.allIDs(), 0x55)

			// Configure TWO pseudo-merge groups matching the same commit c1 so c1 appears in
			// TWO pseudo-merge pairs -> exercises extended pseudo-merge lookup table!
			compiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
			opts := bitmap.DefaultWriteOptions()
			opts.Selection = bitmap.SelectExplicit
			opts.SelectedCommits = []object.ID{c2.ID(), c3.ID()}
			opts.ReusableCommits = []object.ID{c2.ID()}
			opts.WriteHashCache = true
			opts.WriteLookupTable = true
			opts.RegexCompiler = compiler
			opts.References = []bitmap.ReferenceTip{
				{Name: "refs/heads/m1", TargetID: c1.ID()},
				{Name: "refs/tags/v1.0", TargetID: tg.ID()},
			}
			opts.PseudoMergeGroups = []bitmap.PseudoMergeGroup{
				{
					Name:           "g1",
					Pattern:        "refs/heads/",
					Decay:          1,
					SampleRate:     1,
					StableCutoff:   500,
					UnstableCutoff: 500,
					MaxMerges:      8,
					StableSize:     8,
				},
				{
					Name:           "g2",
					Pattern:        "refs/(heads|tags)/",
					Decay:          1,
					SampleRate:     1,
					StableCutoff:   500,
					UnstableCutoff: 500,
					MaxMerges:      8,
					StableSize:     8,
				},
			}

			res, err := bitmap.Build(ctx, store, space, opts)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if res.PseudoMergeCount < 2 {
				t.Fatalf("PseudoMergeCount = %d, want >= 2", res.PseudoMergeCount)
			}

			f, err := bitmap.OpenFileAt(space, res.Bytes, "test.bitmap")
			if err != nil {
				t.Fatalf("OpenFileAt: %v", err)
			}
			if !f.HasHashCache() || !f.HasLookupTable() || !f.HasPseudoMerges() {
				t.Fatalf("missing expected optional sections: flags=0x%04x", f.Flags())
			}
			if len(f.LookupRows()) != 2 {
				t.Fatalf("LookupRows len = %d, want 2", len(f.LookupRows()))
			}

			// Verify extended pseudo-merge lookup row for c1 (which belongs to multiple pairs).
			foundExtended := false
			for _, pmRow := range f.PseudoMergeLookupRows() {
				if pmRow.CommitID == c1.ID() && pmRow.Extended && len(pmRow.PairIndices) >= 2 {
					foundExtended = true
				}
			}
			if !foundExtended {
				t.Fatalf("expected extended pseudo-merge lookup row for %s, got %+v", c1.ID(), f.PseudoMergeLookupRows())
			}

			// Unknown per-entry flag bits (e.g. 0xfe) MUST be ignored while 0x01 controls Reusable.
			ent0, err := f.Entry(0)
			if err != nil {
				t.Fatal(err)
			}
			withUnknownEntryFlag := bytes.Clone(res.Bytes)
			withUnknownEntryFlag[ent0.Offset+5] |= 0x80
			withUnknownEntryFlag = recomputeBitmapTrailer(t, format, withUnknownEntryFlag)
			fUnknownEnt, err := bitmap.OpenFile(space, withUnknownEntryFlag)
			if err != nil {
				t.Fatalf("OpenFile should ignore unknown per-entry flag bits: %v", err)
			}
			decEnt0, _ := fUnknownEnt.Entry(0)
			if (decEnt0.RawFlags & 0x80) == 0 {
				t.Fatal("expected RawFlags to preserve unknown bit 0x80")
			}

			// Unknown header flag bit MUST be rejected with ErrCorrupt.
			badHdrFlag := bytes.Clone(res.Bytes)
			origFlags := binary.BigEndian.Uint16(badHdrFlag[6:8])
			binary.BigEndian.PutUint16(badHdrFlag[6:8], origFlags|0x0080)
			badHdrFlag = recomputeBitmapTrailer(t, format, badHdrFlag)
			if _, err := bitmap.OpenFile(space, badHdrFlag); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("unknown header flag = %v, want ErrCorrupt", err)
			}

			// Missing FlagFullDAG MUST be rejected with ErrCorrupt.
			noFullDAG := bytes.Clone(res.Bytes)
			binary.BigEndian.PutUint16(noFullDAG[6:8], origFlags&^bitmap.FlagFullDAG)
			noFullDAG = recomputeBitmapTrailer(t, format, noFullDAG)
			if _, err := bitmap.OpenFile(space, noFullDAG); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("missing FULL_DAG = %v, want ErrCorrupt", err)
			}

			// Association checksum mismatch MUST be rejected with ErrCorrupt.
			badAssoc := bytes.Clone(res.Bytes)
			badAssoc[12] ^= 0xff
			badAssoc = recomputeBitmapTrailer(t, format, badAssoc)
			if _, err := bitmap.OpenFile(space, badAssoc); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("association mismatch = %v, want ErrCorrupt", err)
			}

			// Trailer checksum mismatch MUST be rejected with ErrCorrupt.
			badTrailer := bytes.Clone(res.Bytes)
			badTrailer[len(badTrailer)-1] ^= 0x01
			if _, err := bitmap.OpenFile(space, badTrailer); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("trailer mismatch = %v, want ErrCorrupt", err)
			}

			// LOOKUP_TABLE cycle detection: make row 0 point to row 1 and row 1 point to row 0.
			badLookupCycle := bytes.Clone(res.Bytes)
			rawSize := format.RawSize()
			hcBytes := int(space.TotalCount()) * 4
			ltEnd := len(badLookupCycle) - rawSize - hcBytes
			ltStart := ltEnd - 2*16
			binary.BigEndian.PutUint32(badLookupCycle[ltStart+12:ltStart+16], 1)
			binary.BigEndian.PutUint32(badLookupCycle[ltStart+16+12:ltStart+32], 0)
			badLookupCycle = recomputeBitmapTrailer(t, format, badLookupCycle)
			if _, err := bitmap.OpenFile(space, badLookupCycle); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("LOOKUP_TABLE XOR cycle = %v, want ErrCorrupt", err)
			}

			// InspectBytes bounds-safety on valid, corrupt-trailer, and truncated buffers.
			inspValid := bitmap.InspectBytes(format, res.Bytes, space)
			if !inspValid.ClosureUnvalidated || !inspValid.ChecksumValid || !inspValid.AssociationValid || len(inspValid.Diagnostics) != 0 {
				t.Fatalf("unexpected InspectBytes on valid buffer: %+v", inspValid)
			}
			inspBadSum := bitmap.InspectBytes(format, badTrailer, nil)
			if inspBadSum.ChecksumValid || len(inspBadSum.Entries) != 2 {
				t.Fatalf("InspectBytes on bad trailer should decode entries and mark ChecksumValid=false: %+v", inspBadSum)
			}
			inspTrunc := bitmap.InspectBytes(format, res.Bytes[:10], space)
			if len(inspTrunc.UndecodableRegions) == 0 {
				t.Fatal("expected UndecodableRegions on truncated 10-byte buffer")
			}
		})
	}
}

func TestWirePseudoMergeDuplicateExtendedPairOffsets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 100, nil, map[string]string{"a.txt": "alpha"}, "c1\n")
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, map[string]string{"a.txt": "alpha", "b.txt": "beta"}, "c2\n")
	_, space := buildPackIndexAndSpace(t, object.SHA1, store.allIDs(), 0x59)

	compiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	opts := bitmap.DefaultWriteOptions()
	opts.Selection = bitmap.SelectExplicit
	opts.SelectedCommits = []object.ID{c2.ID()}
	opts.WriteHashCache = false
	opts.WriteLookupTable = false
	opts.RegexCompiler = compiler
	opts.References = []bitmap.ReferenceTip{
		{Name: "refs/heads/m1", TargetID: c1.ID()},
	}
	opts.PseudoMergeGroups = []bitmap.PseudoMergeGroup{
		{
			Name:           "heads",
			Pattern:        "refs/heads/",
			Decay:          1,
			SampleRate:     1,
			StableCutoff:   500,
			UnstableCutoff: 500,
			MaxMerges:      8,
			StableSize:     8,
		},
	}

	built, err := bitmap.Build(ctx, store, space, opts)
	if err != nil {
		t.Fatal(err)
	}

	// Splice a 20-byte extended lookup row [count=2, ofs0, ofs0] for c1's single
	// pseudo-merge pair (matching native Git when two refs in a sub-group peel to c1).
	rawSize := object.SHA1.RawSize()
	secEnd := uint64(len(built.Bytes) - rawSize)
	origTableSize := binary.BigEndian.Uint64(built.Bytes[secEnd-8 : secEnd])
	secStart := secEnd - origTableSize
	footerOff := secEnd - 24
	numMerges := binary.BigEndian.Uint32(built.Bytes[footerOff : footerOff+4])
	numCommits := binary.BigEndian.Uint32(built.Bytes[footerOff+4 : footerOff+8])
	lookupRelOff := binary.BigEndian.Uint64(built.Bytes[footerOff+8 : footerOff+16])
	lookupAbsStart := secStart + lookupRelOff
	pair0Off := binary.BigEndian.Uint64(built.Bytes[lookupAbsStart+4 : lookupAbsStart+12])
	extAbs := lookupAbsStart + uint64(numCommits)*12
	pairDirStart := footerOff - uint64(numMerges)*8
	if extAbs != pairDirStart {
		t.Fatalf("expected 0 extended bytes initially, got [%d, %d)", extAbs, pairDirStart)
	}

	var spliced bytes.Buffer
	spliced.Write(built.Bytes[:lookupAbsStart+4])
	var extWord [8]byte
	binary.BigEndian.PutUint64(extWord[:], extAbs|(uint64(1)<<63))
	spliced.Write(extWord[:])

	var extRow [20]byte
	binary.BigEndian.PutUint32(extRow[0:4], 2)
	binary.BigEndian.PutUint64(extRow[4:12], pair0Off)
	binary.BigEndian.PutUint64(extRow[12:20], pair0Off)
	spliced.Write(extRow[:])

	// Pair offset directory + updated 24-byte footer + placeholder trailer.
	spliced.Write(built.Bytes[pairDirStart : secEnd-8])
	var newTableSizeWord [8]byte
	binary.BigEndian.PutUint64(newTableSizeWord[:], origTableSize+20)
	spliced.Write(newTableSizeWord[:])
	spliced.Write(make([]byte, rawSize))

	dupBytes := recomputeBitmapTrailer(t, object.SHA1, spliced.Bytes())

	f, err := bitmap.OpenFileAt(space, dupBytes, "dup-ext.bitmap")
	if err != nil {
		t.Fatalf("OpenFileAt rejected duplicate extended pair offsets: %v", err)
	}
	rep, err := bitmap.VerifyBytes(space, dupBytes, "dup-ext.bitmap")
	if err != nil || !rep.Clean() {
		t.Fatalf("VerifyBytes(dup-ext) = (%+v, %v), want clean", rep, err)
	}
	rows := f.PseudoMergeLookupRows()
	if len(rows) != 1 || !rows[0].Extended || len(rows[0].PairIndices) != 2 || rows[0].PairIndices[0] != 0 || rows[0].PairIndices[1] != 0 {
		t.Fatalf("unexpected PseudoMergeLookupRows: %+v", rows)
	}
}
