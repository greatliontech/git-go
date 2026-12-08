package dirc

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSplitAndMergeSplit(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")

	full := index.New(object.SHA1)
	_ = full.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	_ = full.Set(index.Entry{Path: "b.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	_ = full.SetResolveUndo([]index.ResolveUndoEntry{
		{
			Path: "conflict.txt",
			Stages: [3]index.ResolveUndoStage{
				{Mode: object.ModeRegular, ID: id1},
				{Mode: object.ModeRegular, ID: id2},
			},
		},
	})
	full.SetCacheTree(&index.CacheTree{
		EntryCount: 2,
		ID:         id3,
	})

	// 1. Fresh Split (REQ-index-file-split-write): shared gets entries with TREE/REUC omitted,
	// local gets empty entries + link + REUC + TREE.
	sharedID, sharedBytes, localBytes, err := Split(full, EncodeOptions{WriteCacheTree: true})
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	if isZeroID(sharedID) {
		t.Fatalf("expected non-zero sharedID from Split")
	}

	shared, err := Decode(sharedBytes, DecodeOptions{Format: object.SHA1, File: "sharedindex." + sharedID.String()})
	if err != nil {
		t.Fatalf("Decode shared: %v", err)
	}
	if shared.EntryCount() != 2 || len(shared.ResolveUndo()) != 0 || shared.CacheTree() != nil {
		t.Fatalf("shared = %d entries, %d REUC, tree=%+v", shared.EntryCount(), len(shared.ResolveUndo()), shared.CacheTree())
	}

	standaloneIdx, freshDelta, err := DecodeSplit(localBytes, DecodeOptions{Format: object.SHA1, File: "index"})
	if err != nil {
		t.Fatalf("DecodeSplit local: %v", err)
	}
	if standaloneIdx != nil || freshDelta == nil {
		t.Fatalf("expected SplitDelta from DecodeSplit, got idx=%v delta=%v", standaloneIdx, freshDelta)
	}
	if len(freshDelta.Replacements) != 0 || len(freshDelta.Added) != 0 || len(freshDelta.ResolveUndo) != 1 || freshDelta.CacheTree == nil {
		t.Fatalf("unexpected freshDelta: %+v", freshDelta)
	}
	if freshDelta.Link.SharedID != sharedID {
		t.Fatalf("freshDelta.Link.SharedID = %s, want %s", freshDelta.Link.SharedID, sharedID)
	}

	merged, err := MergeSplit(shared, freshDelta, nil)
	if err != nil {
		t.Fatalf("MergeSplit fresh: %v", err)
	}
	if !merged.EqualValue(full) {
		t.Fatalf("MergeSplit fresh != full")
	}

	// 2. Differential DiffSplit (delete "a.txt", replace "b.txt" mode/ID, add "c.txt").
	edited := full.Clone()
	_, _ = edited.Remove("a.txt")
	_ = edited.Set(index.Entry{Path: "b.txt", Mode: object.ModeExecutable, ID: id3, Stage: index.StageMerged})
	_ = edited.Set(index.Entry{Path: "c.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})

	delta, err := DiffSplit(shared, edited, sharedID)
	if err != nil {
		t.Fatalf("DiffSplit: %v", err)
	}
	if delta.Link.DeleteBitmap.Popcount() != 1 || !delta.Link.DeleteBitmap.Get(0) {
		t.Fatalf("DeleteBitmap = %v", delta.Link.DeleteBitmap.Positions())
	}
	if delta.Link.ReplaceBitmap.Popcount() != 1 || !delta.Link.ReplaceBitmap.Get(1) {
		t.Fatalf("ReplaceBitmap = %v", delta.Link.ReplaceBitmap.Positions())
	}
	if len(delta.Replacements) != 1 || delta.Replacements[0].Mode != object.ModeExecutable || delta.Replacements[0].ID != id3 {
		t.Fatalf("Replacements = %+v", delta.Replacements)
	}
	if len(delta.Added) != 1 || delta.Added[0].Path != "c.txt" {
		t.Fatalf("Added = %+v", delta.Added)
	}

	// Round-trip delta through DIRC wire format via EncodeSplit and DecodeSplit (both v2 and v4).
	for _, ver := range []uint32{2, 4} {
		wireBytes, err := EncodeSplit(delta, EncodeOptions{Version: ver})
		if err != nil {
			t.Fatalf("EncodeSplit(v%d): %v", ver, err)
		}
		decIdx, decodedDelta, err := DecodeSplit(wireBytes, DecodeOptions{Format: object.SHA1})
		if err != nil {
			t.Fatalf("DecodeSplit(v%d): %v", ver, err)
		}
		if decIdx != nil || decodedDelta == nil {
			t.Fatalf("expected non-nil decodedDelta for v%d", ver)
		}
		reconstructed, err := MergeSplit(shared, decodedDelta, nil)
		if err != nil {
			t.Fatalf("MergeSplit(v%d): %v", ver, err)
		}
		if !reconstructed.EqualValue(edited) {
			t.Fatalf("reconstructed != edited (v%d):\ngot  %+v\nwant %+v", ver, reconstructed.Entries(), edited.Entries())
		}
	}

	// Verify MergeSplit invalidates shared CacheTree paths for deleted/replaced/added entries while keeping untouched subtrees,
	// and does not resurrect shared ResolveUndo when delta carries none.
	shared.SetCacheTree(&index.CacheTree{
		EntryCount: 2,
		ID:         id1,
		Subtrees: []index.CacheTreeSubtree{
			{Name: "sub", Tree: &index.CacheTree{EntryCount: 1, ID: id2}},
			{Name: "addeddir", Tree: &index.CacheTree{EntryCount: 1, ID: id3}},
		},
	})
	_ = shared.SetResolveUndo([]index.ResolveUndoEntry{
		{
			Path: "resolved.txt",
			Stages: [3]index.ResolveUndoStage{
				{Mode: object.ModeRegular, ID: id1},
				{Mode: object.ModeRegular, ID: id2},
			},
		},
	})
	deltaForTree := *delta
	deltaForTree.ResolveUndo = nil
	deltaForTree.CacheTree = nil
	deltaForTree.Added = []index.Entry{
		{Path: "addeddir/new.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged},
		{Path: "c.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged},
	}

	reconstructedWithTree, err := MergeSplit(shared, &deltaForTree, nil)
	if err != nil {
		t.Fatalf("MergeSplit with CacheTree: %v", err)
	}
	ct := reconstructedWithTree.CacheTree()
	if ct == nil || ct.EntryCount != -1 {
		t.Fatalf("expected root CacheTree to be invalidated by split delta, got %+v", ct)
	}
	if len(ct.Subtrees) != 2 {
		t.Fatalf("expected 2 subtrees on CacheTree, got %+v", ct.Subtrees)
	}
	// CompareSubtreeName orders shorter "sub" (len 3) before "addeddir" (len 8).
	if ct.Subtrees[0].Name != "sub" || ct.Subtrees[0].Tree.EntryCount != 1 {
		t.Fatalf("expected untouched 'sub' subtree to remain valid, got %+v", ct.Subtrees[0])
	}
	if ct.Subtrees[1].Name != "addeddir" || ct.Subtrees[1].Tree.EntryCount != -1 {
		t.Fatalf("expected 'addeddir' subtree to be invalidated by added path, got %+v", ct.Subtrees[1])
	}
	// ResolveUndo lives exclusively in delta.ResolveUndo and must NOT resurrect shared.ResolveUndo when cleared!
	if len(reconstructedWithTree.ResolveUndo()) != 0 {
		t.Fatalf("expected empty delta.ResolveUndo not to resurrect shared ResolveUndo, got %+v", reconstructedWithTree.ResolveUndo())
	}

	// Partially invalidated CacheTree (`-1` root + valid `'sub'` subtree) survives Encode/Decode round-trip!
	partialWire, err := Encode(reconstructedWithTree, EncodeOptions{Version: 2, WriteCacheTree: true})
	if err != nil {
		t.Fatalf("Encode partially invalidated CacheTree: %v", err)
	}
	decPartial, err := Decode(partialWire, DecodeOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("Decode partially invalidated CacheTree: %v", err)
	}
	if decPartial.CacheTree() == nil || decPartial.CacheTree().EntryCount != -1 || len(decPartial.CacheTree().Subtrees) != 1 || decPartial.CacheTree().Subtrees[0].Name != "sub" || decPartial.CacheTree().Subtrees[0].Tree.EntryCount != 1 {
		t.Fatalf("expected valid 'sub' subtree under -1 root to survive wire round-trip, got %+v", decPartial.CacheTree())
	}

	// Valid post-delta delta.CacheTree MUST NOT be invalidated by MergeSplit when base entries were deleted or replaced!
	postDeltaFull := shared.Clone()
	postDeltaFull.ClearResolveUndo()
	_, _ = postDeltaFull.Remove("addeddir/old.txt")
	_ = postDeltaFull.Set(index.Entry{Path: "sub/keep.txt", Mode: object.ModeExecutable, ID: id3, Stage: index.StageMerged})
	postDeltaFull.SetCacheTree(&index.CacheTree{
		EntryCount: 1,
		ID:         id3,
		Subtrees: []index.CacheTreeSubtree{
			{Name: "sub", Tree: &index.CacheTree{EntryCount: 1, ID: id2}},
		},
	})
	deltaWithValidCT, err := DiffSplit(shared, postDeltaFull, id1)
	if err != nil {
		t.Fatalf("DiffSplit with valid CacheTree: %v", err)
	}
	splitWireValidCT, err := EncodeSplit(deltaWithValidCT, EncodeOptions{Version: 2, WriteCacheTree: true})
	if err != nil {
		t.Fatalf("EncodeSplit with valid CacheTree: %v", err)
	}
	_, decDeltaValidCT, err := DecodeSplit(splitWireValidCT, DecodeOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("DecodeSplit with valid CacheTree: %v", err)
	}
	sharedNoChecksum := shared.Clone()
	sharedNoChecksum.SetChecksum(object.ID{})
	mergedValidCT, err := MergeSplit(sharedNoChecksum, decDeltaValidCT, nil)
	if err != nil {
		t.Fatalf("MergeSplit with valid CacheTree: %v", err)
	}
	if mergedValidCT.CacheTree() == nil || mergedValidCT.CacheTree().EntryCount != 1 || mergedValidCT.CacheTree().ID != id3 || len(mergedValidCT.CacheTree().Subtrees) != 1 || mergedValidCT.CacheTree().Subtrees[0].Tree.EntryCount != 1 {
		t.Fatalf("MergeSplit clobbered valid post-delta CacheTree: %+v", mergedValidCT.CacheTree())
	}
	if len(mergedValidCT.ResolveUndo()) != 0 {
		t.Fatalf("MergeSplit resurrected cleared ResolveUndo: %+v", mergedValidCT.ResolveUndo())
	}
}

func TestLinkExtensionValidationAndErrors(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")

	// Nil delta in MergeSplit fails with ErrInvalidEntry.
	if _, err := MergeSplit(nil, nil, nil); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry for nil delta, got %v", err)
	}

	// Digest-only link payload must fail with ErrCorrupt (REQ-index-file-split-bitmaps).
	if _, err := DecodeLinkExtension(id1.RawBytes(), object.SHA1, 64); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for digest-only link payload, got %v", err)
	}

	// Out-of-bounds delete/replace bitmaps must fail MergeSplit with ErrCorrupt (REQ-index-file-split-check).
	shared := index.New(object.SHA1)
	_ = shared.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})

	oobDel, _ := ewah.FromPositions(3)
	if _, err := MergeSplit(shared, &SplitDelta{
		Format: object.SHA1,
		Link: LinkExtension{
			SharedID:      id1,
			DeleteBitmap:  oobDel,
			ReplaceBitmap: ewah.New(),
		},
	}, nil); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for out-of-bounds delete bit, got %v", err)
	}

	// Same entry marked both deleted and replaced must fail with ErrCorrupt.
	bit0, _ := ewah.FromPositions(0)
	if _, err := MergeSplit(shared, &SplitDelta{
		Format: object.SHA1,
		Link: LinkExtension{
			SharedID:      id1,
			DeleteBitmap:  bit0,
			ReplaceBitmap: bit0.Clone(),
		},
		Replacements: []ReplacementEntry{
			{Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged},
		},
	}, nil); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for entry both deleted and replaced, got %v", err)
	}

	// Extra unreferenced Replacements when ReplaceBitmap is empty must fail with ErrCorrupt.
	if _, err := MergeSplit(shared, &SplitDelta{
		Format: object.SHA1,
		Link: LinkExtension{
			SharedID:      id1,
			DeleteBitmap:  ewah.New(),
			ReplaceBitmap: ewah.New(),
		},
		Replacements: []ReplacementEntry{
			{Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged},
		},
	}, nil); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for extra unreferenced ReplacementEntry, got %v", err)
	}

	// Shared checksum mismatch or SkipHash on non-zero SharedID must fail with ErrCorrupt (REQ-index-file-split-check).
	sharedWithChecksum := shared.Clone()
	sharedWithChecksum.SetChecksum(id2)
	if _, err := MergeSplit(sharedWithChecksum, &SplitDelta{
		Format: object.SHA1,
		Link: LinkExtension{
			SharedID:      id1,
			DeleteBitmap:  ewah.New(),
			ReplaceBitmap: ewah.New(),
		},
	}, nil); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for shared digest mismatch, got %v", err)
	}
	sharedSkipHash := shared.Clone()
	sharedSkipHash.SetChecksum(object.ID{})
	sharedSkipHash.SetSkipHash(true)
	if _, err := MergeSplit(sharedSkipHash, &SplitDelta{
		Format: object.SHA1,
		Link: LinkExtension{
			SharedID:      id1,
			DeleteBitmap:  ewah.New(),
			ReplaceBitmap: ewah.New(),
		},
	}, nil); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt when shared index has SkipHash=true for nonzero SharedID, got %v", err)
	}

	// Zero shared digest with empty bitmaps succeeds without shared index (REQ-index-file-split-zero).
	mergedZero, err := MergeSplit(nil, &SplitDelta{
		Format:  object.SHA1,
		Version: 2,
		Link: LinkExtension{
			SharedID:      object.ID{},
			DeleteBitmap:  ewah.New(),
			ReplaceBitmap: ewah.New(),
		},
		Added: []index.Entry{
			{Path: "local.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged},
		},
	}, nil)
	if err != nil {
		t.Fatalf("MergeSplit zero digest: %v", err)
	}
	wantLocal := index.New(object.SHA1)
	_ = wantLocal.Set(index.Entry{Path: "local.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	if !mergedZero.EqualValue(wantLocal) {
		t.Fatalf("mergedZero != wantLocal")
	}

	// Zero shared digest with non-empty Replacements fails with ErrCorrupt.
	if _, err := MergeSplit(nil, &SplitDelta{
		Format: object.SHA1,
		Link: LinkExtension{
			SharedID:      object.ID{},
			DeleteBitmap:  ewah.New(),
			ReplaceBitmap: ewah.New(),
		},
		Replacements: []ReplacementEntry{
			{Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged},
		},
	}, nil); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for zero-SharedID with Replacements, got %v", err)
	}
}

func TestRapidSplitDeltaMergeRoundTrip(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	sharedDigest := mustID(t, object.SHA1, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

	rapid.Check(t, func(t *rapid.T) {
		shared := index.New(object.SHA1)
		full := index.New(object.SHA1)
		paths := []string{"a", "b", "c", "d", "e", "f"}
		for _, p := range paths {
			inShared := rapid.Bool().Draw(t, "shared_"+p)
			inFull := rapid.Bool().Draw(t, "full_"+p)
			if inShared {
				_ = shared.Set(index.Entry{Path: p, Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
			}
			if inFull {
				oid := id1
				mode := object.ModeRegular
				if rapid.Bool().Draw(t, "mod_"+p) {
					oid = id2
					mode = object.ModeExecutable
				}
				_ = full.Set(index.Entry{Path: p, Mode: mode, ID: oid, Stage: index.StageMerged})
			}
		}
		delta, err := DiffSplit(shared, full, sharedDigest)
		if err != nil {
			t.Fatalf("DiffSplit: %v", err)
		}
		ver := rapid.SampledFrom([]uint32{2, 4}).Draw(t, "ver")
		wireBytes, err := EncodeSplit(delta, EncodeOptions{Version: ver})
		if err != nil {
			t.Fatalf("EncodeSplit: %v", err)
		}
		_, decDelta, err := DecodeSplit(wireBytes, DecodeOptions{Format: object.SHA1})
		if err != nil {
			t.Fatalf("DecodeSplit: %v", err)
		}
		got, err := MergeSplit(shared, decDelta, nil)
		if err != nil {
			t.Fatalf("MergeSplit: %v", err)
		}
		if !got.EqualValue(full) {
			t.Fatalf("got %+v != full %+v", got.Entries(), full.Entries())
		}
	})
}

func TestEncodeSplitDeltaValidationAndRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-index-file-split-write")

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")

	base := index.New(object.SHA1)
	_ = base.Set(index.Entry{Path: "a/keep.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	_ = base.Set(index.Entry{Path: "b/mod.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	_ = base.Set(index.Entry{Path: "c/del.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})

	sharedID, sharedBytes, _, err := Split(base, EncodeOptions{})
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	sharedDecoded, err := Decode(sharedBytes, DecodeOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("Decode(sharedBytes): %v", err)
	}

	// Error precedence and validation checks.
	if _, err := EncodeSplitDelta(nil, base, sharedID, EncodeOptions{}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry for nil shared, got %v", err)
	}
	if _, err := EncodeSplitDelta(sharedDecoded, nil, sharedID, EncodeOptions{}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry for nil full, got %v", err)
	}
	if _, err := EncodeSplitDelta(sharedDecoded, base, object.ID{}, EncodeOptions{}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry for zero sharedID, got %v", err)
	}
	skipShared := sharedDecoded.Clone()
	skipShared.SetSkipHash(true)
	if _, err := EncodeSplitDelta(skipShared, base, sharedID, EncodeOptions{}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry for shared.SkipHash(), got %v", err)
	}
	mismatchShared := sharedDecoded.Clone()
	mismatchShared.SetChecksum(id3)
	if _, err := EncodeSplitDelta(mismatchShared, base, sharedID, EncodeOptions{}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry for shared checksum mismatch, got %v", err)
	}

	// Unexpanded sparse directory in full rejected when AllowSparseDirs is false.
	sparseFull := sharedDecoded.Clone()
	_, _ = sparseFull.SetWithOptions(index.Entry{
		Path:  "sdir/",
		Mode:  object.ModeDir,
		ID:    id2,
		Stage: index.StageMerged,
		Flags: index.Flags{SkipWorktree: true},
	}, index.SetOptions{AllowSparseDir: true})
	if _, err := EncodeSplitDelta(sharedDecoded, sparseFull, sharedID, EncodeOptions{AllowSparseDirs: false}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry when AllowSparseDirs=false, got %v", err)
	}

	full := sharedDecoded.Clone()
	_, _ = full.Remove("c/del.txt")
	_ = full.Set(index.Entry{Path: "b/mod.txt", Mode: object.ModeExecutable, ID: id2, Stage: index.StageMerged})
	_ = full.Set(index.Entry{Path: "d/add.txt", Mode: object.ModeRegular, ID: id3, Stage: index.StageMerged})

	for _, ver := range []uint32{2, 4} {
		deltaWire, err := EncodeSplitDelta(sharedDecoded, full, sharedID, EncodeOptions{Version: ver})
		if err != nil {
			t.Fatalf("EncodeSplitDelta v%d: %v", ver, err)
		}
		standalone, decDelta, err := DecodeSplit(deltaWire, DecodeOptions{Format: object.SHA1})
		if err != nil || standalone != nil || decDelta == nil {
			t.Fatalf("DecodeSplit v%d = (%v, %v, %v)", ver, standalone, decDelta, err)
		}
		merged, err := MergeSplit(sharedDecoded, decDelta, nil)
		if err != nil {
			t.Fatalf("MergeSplit v%d: %v", ver, err)
		}
		if !merged.EqualValue(full) {
			t.Fatalf("merged v%d != full: got %+v, want %+v", ver, merged.Entries(), full.Entries())
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		paths := []string{"a/1", "a/2", "b/1", "c", "d/sub/x", "e"}
		initial := index.New(object.SHA1)
		for _, p := range paths {
			if rapid.Bool().Draw(rt, "init_"+p) {
				_ = initial.Set(index.Entry{Path: p, Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
			}
		}
		sid, sBytes, _, sErr := Split(initial, EncodeOptions{})
		if sErr != nil {
			rt.Fatalf("Split: %v", sErr)
		}
		sIdx, dErr := Decode(sBytes, DecodeOptions{Format: object.SHA1})
		if dErr != nil {
			rt.Fatalf("Decode(sBytes): %v", dErr)
		}

		mutated := sIdx.Clone()
		for _, p := range paths {
			switch rapid.IntRange(0, 3).Draw(rt, "op_"+p) {
			case 1:
				_, _ = mutated.Remove(p)
			case 2:
				_ = mutated.Set(index.Entry{Path: p, Mode: object.ModeExecutable, ID: id2, Stage: index.StageMerged})
			case 3:
				_ = mutated.Set(index.Entry{Path: p, Mode: object.ModeRegular, ID: id3, Stage: index.StageMerged, Flags: index.Flags{SkipWorktree: true}})
			}
		}

		ver := rapid.SampledFrom([]uint32{2, 3, 4}).Draw(rt, "ver")
		skipHash := rapid.Bool().Draw(rt, "skipHash")
		localBytes, eErr := EncodeSplitDelta(sIdx, mutated, sid, EncodeOptions{Version: ver, SkipHash: skipHash})
		if eErr != nil {
			rt.Fatalf("EncodeSplitDelta: %v", eErr)
		}
		_, delta, dsErr := DecodeSplit(localBytes, DecodeOptions{Format: object.SHA1})
		if dsErr != nil {
			rt.Fatalf("DecodeSplit: %v", dsErr)
		}
		reconstructed, mErr := MergeSplit(sIdx, delta, nil)
		if mErr != nil {
			rt.Fatalf("MergeSplit: %v", mErr)
		}
		if !reconstructed.EqualValue(mutated) || reconstructed.SkipHash() != skipHash {
			rt.Fatalf("reconstructed mismatch: SkipHash=%v (want %v)", reconstructed.SkipHash(), skipHash)
		}
	})
}
