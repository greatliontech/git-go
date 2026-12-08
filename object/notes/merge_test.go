package notes

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestMergeAllStrategiesConflictMatrixAndEmptyBlobs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-key-identity",
		"REQ-notes-keyed-merge",
		"REQ-notes-ours-theirs",
		"REQ-notes-concatenate",
		"REQ-notes-sort-uniq",
	)

	ctx := context.Background()

	// Nil MergeResult accessors never panic.
	var nilRes *MergeResult
	if nilRes.Format() != object.FormatUnset || nilRes.Strategy() != StrategyManual || nilRes.Tree() != nil ||
		nilRes.NoteConflicts() != nil || nilRes.NonNoteConflicts() != nil || nilRes.HasConflicts() {
		t.Fatal("nil MergeResult accessors returned unexpected non-zero values")
	}
	if _, _, _, ok := nilRes.NoteConflictBlobs(object.ID{}); ok {
		t.Fatal("nil MergeResult NoteConflictBlobs returned ok=true")
	}
	if _, _, _, ok := nilRes.NonNoteConflictEntries("p"); ok {
		t.Fatal("nil MergeResult NonNoteConflictEntries returned ok=true")
	}

	// Strategy parser checks case-sensitivity and unknown strategy rejection.
	for _, tc := range []struct {
		in   string
		want MergeStrategy
	}{
		{"manual", StrategyManual},
		{"ours", StrategyOurs},
		{"theirs", StrategyTheirs},
		{"union", StrategyUnion},
		{"cat_sort_uniq", StrategyCatSortUniq},
	} {
		got, err := ParseMergeStrategy(tc.in)
		if err != nil || got != tc.want || got.String() != tc.in || !got.Valid() {
			t.Fatalf("ParseMergeStrategy(%q) = (%v, %v)", tc.in, got, err)
		}
	}
	if _, err := ParseMergeStrategy("OURS"); !errors.Is(err, ErrUnknownMergeStrategy) {
		t.Fatalf("ParseMergeStrategy(OURS) = %v, want ErrUnknownMergeStrategy", err)
	}
	if _, err := ParseMergeStrategy("bogus"); !errors.Is(err, ErrUnknownMergeStrategy) {
		t.Fatalf("ParseMergeStrategy(bogus) = %v, want ErrUnknownMergeStrategy", err)
	}

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		// Exercise the full 15-case 3-way conflict matrix plus 0-byte empty blob cases!
		var c [18]object.ID
		for i := range c {
			c[i] = deterministicID(t, format, uint64(1000+i))
		}

		base, _ := New(format)
		ours, _ := New(format)
		theirs, _ := New(format)

		// c[1]: unchanged absent / absent / absent
		// c[2]: remote added
		_, _ = theirs.SetBytes(ctx, c[2], []byte("z2\n"))
		// c[3]: local added
		_, _ = ours.SetBytes(ctx, c[3], []byte("y3\n"))
		// c[4]: both added same
		_, _ = ours.SetBytes(ctx, c[4], []byte("same4\n"))
		_, _ = theirs.SetBytes(ctx, c[4], []byte("same4\n"))
		// c[5]: add/add different (z\na\n vs b\na\n)
		_, _ = ours.SetBytes(ctx, c[5], []byte("z\na\n"))
		_, _ = theirs.SetBytes(ctx, c[5], []byte("b\na\n"))
		// c[6]: both removed
		_, _ = base.SetBytes(ctx, c[6], []byte("x6\n"))
		// c[7]: local removed, remote unchanged
		_, _ = base.SetBytes(ctx, c[7], []byte("x7\n"))
		_, _ = theirs.SetBytes(ctx, c[7], []byte("x7\n"))
		// c[8]: local removed, remote changed (delete/modify)
		_, _ = base.SetBytes(ctx, c[8], []byte("x8\n"))
		_, _ = theirs.SetBytes(ctx, c[8], []byte("z8\n"))
		// c[9]: local unchanged, remote removed
		_, _ = base.SetBytes(ctx, c[9], []byte("x9\n"))
		_, _ = ours.SetBytes(ctx, c[9], []byte("x9\n"))
		// c[10]: both unchanged
		_, _ = base.SetBytes(ctx, c[10], []byte("x10\n"))
		_, _ = ours.SetBytes(ctx, c[10], []byte("x10\n"))
		_, _ = theirs.SetBytes(ctx, c[10], []byte("x10\n"))
		// c[11]: local unchanged, remote changed
		_, _ = base.SetBytes(ctx, c[11], []byte("x11\n"))
		_, _ = ours.SetBytes(ctx, c[11], []byte("x11\n"))
		_, _ = theirs.SetBytes(ctx, c[11], []byte("z11\n"))
		// c[12]: local changed, remote removed (modify/delete)
		_, _ = base.SetBytes(ctx, c[12], []byte("x12\n"))
		_, _ = ours.SetBytes(ctx, c[12], []byte("y12\n"))
		// c[13]: local changed, remote unchanged
		_, _ = base.SetBytes(ctx, c[13], []byte("x13\n"))
		_, _ = ours.SetBytes(ctx, c[13], []byte("y13\n"))
		_, _ = theirs.SetBytes(ctx, c[13], []byte("x13\n"))
		// c[14]: both changed to same
		_, _ = base.SetBytes(ctx, c[14], []byte("x14\n"))
		_, _ = ours.SetBytes(ctx, c[14], []byte("same14\n"))
		_, _ = theirs.SetBytes(ctx, c[14], []byte("same14\n"))
		// c[15]: modify/modify different
		_, _ = base.SetBytes(ctx, c[15], []byte("x15\n"))
		_, _ = ours.SetBytes(ctx, c[15], []byte("y15\n"))
		_, _ = theirs.SetBytes(ctx, c[15], []byte("z15\n"))
		// c[16]: ours has 0-byte empty blob vs theirs deleted! (empty != absent!)
		_, _ = base.SetBytes(ctx, c[16], []byte("x16\n"))
		_, _ = ours.SetBytes(ctx, c[16], []byte{})
		// c[17]: ours deleted vs theirs has 0-byte empty blob!
		_, _ = base.SetBytes(ctx, c[17], []byte("x17\n"))
		_, _ = theirs.SetBytes(ctx, c[17], []byte{})

		assertNote := func(tr *Tree, id object.ID, wantPresent bool, want string) {
			t.Helper()
			got, ok, err := tr.GetBytes(ctx, id)
			if err != nil {
				t.Fatalf("%s GetBytes(%s): %v", format, id, err)
			}
			if ok != wantPresent {
				t.Fatalf("%s Present(%s) = %v, want %v (got=%q)", format, id, ok, wantPresent, string(got))
			}
			if wantPresent && string(got) != want {
				t.Fatalf("%s Bytes(%s) = %q, want %q", format, id, string(got), want)
			}
		}

		// 1. StrategyOurs
		resOurs, err := Merge(ctx, format, base, ours, theirs, MergeOptions{Strategy: StrategyOurs})
		if err != nil || resOurs.HasConflicts() || resOurs.Format() != format || resOurs.Strategy() != StrategyOurs {
			t.Fatalf("%s StrategyOurs = (%+v, %v)", format, resOurs, err)
		}
		oursMergedTree := resOurs.Tree()
		assertNote(oursMergedTree, c[2], true, "z2\n")
		assertNote(oursMergedTree, c[3], true, "y3\n")
		assertNote(oursMergedTree, c[5], true, "z\na\n")
		assertNote(oursMergedTree, c[8], false, "")
		assertNote(oursMergedTree, c[9], false, "")
		assertNote(oursMergedTree, c[11], true, "z11\n")
		assertNote(oursMergedTree, c[12], true, "y12\n")
		assertNote(oursMergedTree, c[15], true, "y15\n")
		assertNote(oursMergedTree, c[16], true, "")
		assertNote(oursMergedTree, c[17], false, "")

		// 2. StrategyTheirs
		resTheirs, err := Merge(ctx, format, base, ours, theirs, MergeOptions{Strategy: StrategyTheirs})
		if err != nil || resTheirs.HasConflicts() {
			t.Fatalf("%s StrategyTheirs = (%+v, %v)", format, resTheirs, err)
		}
		theirsMergedTree := resTheirs.Tree()
		assertNote(theirsMergedTree, c[3], true, "y3\n")
		assertNote(theirsMergedTree, c[5], true, "b\na\n")
		assertNote(theirsMergedTree, c[8], true, "z8\n")
		assertNote(theirsMergedTree, c[12], false, "")
		assertNote(theirsMergedTree, c[13], true, "y13\n")
		assertNote(theirsMergedTree, c[15], true, "z15\n")
		assertNote(theirsMergedTree, c[16], false, "")
		assertNote(theirsMergedTree, c[17], true, "")

		// 3. StrategyUnion
		resUnion, err := Merge(ctx, format, base, ours, theirs, MergeOptions{Strategy: StrategyUnion})
		if err != nil || resUnion.HasConflicts() {
			t.Fatalf("%s StrategyUnion = (%+v, %v)", format, resUnion, err)
		}
		unionMergedTree := resUnion.Tree()
		assertNote(unionMergedTree, c[5], true, "z\na\n\nb\na\n")
		assertNote(unionMergedTree, c[8], true, "z8\n")
		assertNote(unionMergedTree, c[12], true, "y12\n")
		assertNote(unionMergedTree, c[15], true, "y15\n\nz15\n")
		assertNote(unionMergedTree, c[16], true, "")
		assertNote(unionMergedTree, c[17], true, "")

		// 4. StrategyCatSortUniq
		resCSU, err := Merge(ctx, format, base, ours, theirs, MergeOptions{Strategy: StrategyCatSortUniq})
		if err != nil || resCSU.HasConflicts() {
			t.Fatalf("%s StrategyCatSortUniq = (%+v, %v)", format, resCSU, err)
		}
		csuMergedTree := resCSU.Tree()
		assertNote(csuMergedTree, c[5], true, "a\nb\nz\n")
		assertNote(csuMergedTree, c[8], true, "z8\n")
		assertNote(csuMergedTree, c[12], true, "y12\n")
		assertNote(csuMergedTree, c[15], true, "y15\nz15\n")
		assertNote(csuMergedTree, c[16], true, "")
		assertNote(csuMergedTree, c[17], true, "")

		// 5. StrategyManual: conflicted notes (c[5], c[8], c[12], c[15], c[16], c[17])
		// MUST be omitted from PartialTree and reported in ascending AnnotatedID order!
		resManual, err := Merge(ctx, format, base, ours, theirs, DefaultMergeOptions())
		if err != nil || !resManual.HasConflicts() {
			t.Fatalf("%s StrategyManual = (%+v, %v)", format, resManual, err)
		}
		wantConflictIDs := []object.ID{c[5], c[8], c[12], c[15], c[16], c[17]}
		object.SortIDs(wantConflictIDs)
		manualConflicts := resManual.NoteConflicts()
		if len(manualConflicts) != len(wantConflictIDs) {
			t.Fatalf("%s NoteConflicts len = %d, want %d", format, len(manualConflicts), len(wantConflictIDs))
		}
		manualTree := resManual.Tree()
		for i, nc := range manualConflicts {
			if nc.AnnotatedID != wantConflictIDs[i] {
				t.Fatalf("%s conflict[%d] = %s, want %s", format, i, nc.AnnotatedID, wantConflictIDs[i])
			}
			// Omitted from partial tree!
			assertNote(manualTree, nc.AnnotatedID, false, "")

			// Empty blob vs absence side distinction on c[16] and c[17]!
			if nc.AnnotatedID == c[16] {
				if !nc.Ours.Present() || nc.Ours.ID != format.EmptyBlobID() || nc.Theirs.Present() {
					t.Fatalf("%s c[16] empty-vs-absent sides wrong: %+v", format, nc)
				}
			}
			if nc.AnnotatedID == c[17] {
				if nc.Ours.Present() || !nc.Theirs.Present() || nc.Theirs.ID != format.EmptyBlobID() {
					t.Fatalf("%s c[17] absent-vs-empty sides wrong: %+v", format, nc)
				}
			}
			if _, _, _, ok := resManual.NoteConflictBlobs(nc.AnnotatedID); !ok {
				t.Fatalf("%s NoteConflictBlobs(%s) = false", format, nc.AnnotatedID)
			}
		}

		// MergeResult immutability: mutating returned Tree() or NoteConflicts() slice
		// never mutates MergeResult!
		_, _ = manualTree.SetBytes(ctx, wantConflictIDs[0], []byte("caller mutated clone\n"))
		assertNote(resManual.Tree(), wantConflictIDs[0], false, "")
		manualConflicts[0] = NoteConflict{}
		if resManual.NoteConflicts()[0].AnnotatedID != wantConflictIDs[0] {
			t.Fatal("NoteConflicts() leaked internal slice")
		}

		// Verify FormatMergeMessage with and without conflicts.
		cleanMsg := FormatMergeMessage("refs/notes/commits", "refs/notes/side", nil)
		if cleanMsg != "Merged notes from refs/notes/side into refs/notes/commits" {
			t.Fatalf("clean FormatMergeMessage = %q", cleanMsg)
		}
		conflictMsg := FormatMergeMessage("refs/notes/commits", "refs/notes/side", resManual.NoteConflicts())
		wantMsg := "Merged notes from refs/notes/side into refs/notes/commits\n\nConflicts:\n"
		for _, id := range wantConflictIDs {
			wantMsg += "\t" + id.String() + "\n"
		}
		if conflictMsg != wantMsg {
			t.Fatalf("conflict FormatMergeMessage = %q, want %q", conflictMsg, wantMsg)
		}

		// In-process Resolve: incomplete map MUST fail with ErrIncompleteResolution
		// without mutating resManual.Tree()!
		partialBefore, err := resManual.Tree().Build(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := resManual.Resolve(ctx, MergeResolutions{
			Notes: map[object.ID]object.Blob{
				wantConflictIDs[0]: mustBlob(t, format, "only one resolved\n"),
			},
		}); !errors.Is(err, ErrIncompleteResolution) {
			t.Fatalf("Resolve(incomplete) = %v, want ErrIncompleteResolution", err)
		}
		partialAfter, err := resManual.Tree().Build(ctx)
		if err != nil || partialAfter.Root.ID() != partialBefore.Root.ID() {
			t.Fatalf("Resolve(incomplete) mutated MergeResult.Tree()!")
		}

		// Complete resolution (mixing replacement blobs and nil deletions).
		fullResMap := make(map[object.ID]object.Blob, len(wantConflictIDs))
		for i, id := range wantConflictIDs {
			if i%2 == 0 {
				fullResMap[id] = mustBlob(t, format, "resolved\n")
			} else {
				fullResMap[id] = nil // explicit deletion
			}
		}
		resolvedTree, err := resManual.Resolve(ctx, MergeResolutions{Notes: fullResMap})
		if err != nil {
			t.Fatalf("Resolve(complete): %v", err)
		}
		for i, id := range wantConflictIDs {
			assertNote(resolvedTree, id, i%2 == 0, "resolved\n")
		}
	}
}

func TestMergeNonNotePathMergeConflictsAndSubtreeReuse(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-other-merge",
		"REQ-notes-subtree-reuse",
	)

	ctx := context.Background()

	// 1. Non-note path merge: remote-only README retained, subdirectory expanded
	// cleanly when both sides edit different files, untouched opaque non-note
	// subtree preserved with ZERO Entries() reads, and conflicting non-note
	// paths recorded while keeping ours's tentative entry in PartialTree!
	untouchedDirTree := mustBuildPathTree(t, object.SHA1, map[string]object.Entry{
		"deep.txt": mustEntry(t, "deep.txt", object.ModeRegular, mustBlob(t, object.SHA1, "untouched")),
	})
	var opaqueReads atomic.Int64
	opaqueCountingSub := &leafCountingSubtree{
		inner: untouchedDirTree,
		reads: &opaqueReads,
	}
	opaqueEntry, err := object.NewEntry("opaque", object.ModeDir, opaqueCountingSub)
	if err != nil {
		t.Fatal(err)
	}

	baseSharedDir := mustBuildPathTree(t, object.SHA1, map[string]object.Entry{
		"a.txt":        mustEntry(t, "a.txt", object.ModeRegular, mustBlob(t, object.SHA1, "a0\n")),
		"conflict.txt": mustEntry(t, "conflict.txt", object.ModeRegular, mustBlob(t, object.SHA1, "c0\n")),
	})
	oursSharedDir := mustBuildPathTree(t, object.SHA1, map[string]object.Entry{
		"a.txt":        mustEntry(t, "a.txt", object.ModeRegular, mustBlob(t, object.SHA1, "a_ours\n")),
		"conflict.txt": mustEntry(t, "conflict.txt", object.ModeRegular, mustBlob(t, object.SHA1, "c_ours\n")),
	})
	theirsSharedDir := mustBuildPathTree(t, object.SHA1, map[string]object.Entry{
		"a.txt":        mustEntry(t, "a.txt", object.ModeRegular, mustBlob(t, object.SHA1, "a0\n")),
		"b.txt":        mustEntry(t, "b.txt", object.ModeRegular, mustBlob(t, object.SHA1, "b_theirs\n")),
		"conflict.txt": mustEntry(t, "conflict.txt", object.ModeRegular, mustBlob(t, object.SHA1, "c_theirs\n")),
	})

	baseNN, _ := New(object.SHA1)
	oursNN, _ := New(object.SHA1)
	theirsNN, _ := New(object.SHA1)

	_ = baseNN.PutNonNote(ctx, "opaque", opaqueEntry)
	_ = oursNN.PutNonNote(ctx, "opaque", opaqueEntry)
	_ = theirsNN.PutNonNote(ctx, "opaque", opaqueEntry)

	_ = baseNN.PutNonNote(ctx, "shared", mustEntry(t, "shared", object.ModeDir, baseSharedDir))
	_ = oursNN.PutNonNote(ctx, "shared", mustEntry(t, "shared", object.ModeDir, oursSharedDir))
	_ = theirsNN.PutNonNote(ctx, "shared", mustEntry(t, "shared", object.ModeDir, theirsSharedDir))

	// Remote-only README (spec probe: retained where native drops it!).
	_ = theirsNN.PutNonNote(ctx, "README", mustEntry(t, "README", object.ModeRegular, mustBlob(t, object.SHA1, "remote readme\n")))

	// File/directory conflict at "dfpath": ours has regular file, theirs has
	// virtual expanded children "dfpath/sub.txt" + "dfpath/sub2.txt" so
	// materializeNNSubtree synthesizes an in-memory directory Tree!
	oursDFFile := mustBlob(t, object.SHA1, "ours is file\n")
	_ = oursNN.PutNonNote(ctx, "dfpath", mustEntry(t, "dfpath", object.ModeRegular, oursDFFile))
	_ = theirsNN.PutNonNote(ctx, "dfpath/sub.txt", mustEntry(t, "sub.txt", object.ModeRegular, mustBlob(t, object.SHA1, "theirs dir child\n")))
	_ = theirsNN.PutNonNote(ctx, "dfpath/sub2.txt", mustEntry(t, "sub2.txt", object.ModeRegular, mustBlob(t, object.SHA1, "theirs dir child 2\n")))

	// Also merge under StrategyOurs to prove MergeStrategy only auto-resolves
	// notes, NOT non-note conflicts!
	res, err := Merge(ctx, object.SHA1, baseNN, oursNN, theirsNN, MergeOptions{Strategy: StrategyOurs})
	if err != nil {
		t.Fatalf("Merge(non-notes): %v", err)
	}
	nnConflicts := res.NonNoteConflicts()
	if !res.HasConflicts() || len(nnConflicts) != 2 {
		t.Fatalf("expected 2 NonNoteConflicts (dfpath and shared/conflict.txt), got %+v", nnConflicts)
	}
	if nnConflicts[0].Path != "dfpath" || nnConflicts[1].Path != "shared/conflict.txt" {
		t.Fatalf("unexpected NonNoteConflicts: %+v", nnConflicts)
	}
	if nnConflicts[0].Base.Present() || !nnConflicts[0].Ours.Present() || !nnConflicts[0].Theirs.Present() {
		t.Fatalf("dfpath NonNoteSide Present() flags wrong: %+v", nnConflicts[0])
	}
	nnConflicts[0] = NonNoteConflict{}
	if res.NonNoteConflicts()[0].Path != "dfpath" {
		t.Fatal("NonNoteConflicts() leaked internal slice")
	}

	// NonNoteConflictEntries exposes bound Entry handles, including the
	// synthesized directory Tree for theirs at "dfpath"!
	dfBaseE, dfOursE, dfTheirsE, ok := res.NonNoteConflictEntries("dfpath")
	if !ok || dfBaseE != nil || dfOursE == nil || dfTheirsE == nil || dfTheirsE.Mode() != object.ModeDir {
		t.Fatalf("NonNoteConflictEntries(dfpath) = (%v, %v, %v, %v)", dfBaseE, dfOursE, dfTheirsE, ok)
	}
	if _, _, _, ok := res.NonNoteConflictEntries("nonexistent"); ok {
		t.Fatal("NonNoteConflictEntries(nonexistent) = true")
	}

	// Opaque unchanged non-note subtree was NEVER read!
	if opaqueCountingSub.reads.Load() != 0 {
		t.Fatalf("unchanged opaque non-note subtree was read %d times", opaqueCountingSub.reads.Load())
	}

	// PartialTree MUST hold clean merged non-notes (README, shared/a.txt,
	// shared/b.txt, opaque/deep.txt) AND tentative ours entries for conflicts
	// (dfpath = oursDFFile, shared/conflict.txt = c_ours)!
	partialBuilt, err := res.Tree().Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	partialPaths := make(map[string]object.Entry)
	collectTreePathsRecursive(t, partialBuilt.Root, "", partialPaths)
	if partialPaths["README"].TargetID() != mustBlob(t, object.SHA1, "remote readme\n").ID() {
		t.Fatal("missing remote-only README in PartialTree")
	}
	if partialPaths["shared/a.txt"].TargetID() != mustBlob(t, object.SHA1, "a_ours\n").ID() {
		t.Fatal("wrong shared/a.txt in PartialTree")
	}
	if partialPaths["shared/b.txt"].TargetID() != mustBlob(t, object.SHA1, "b_theirs\n").ID() {
		t.Fatal("missing shared/b.txt in PartialTree")
	}
	if partialPaths["shared/conflict.txt"].TargetID() != mustBlob(t, object.SHA1, "c_ours\n").ID() {
		t.Fatal("tentative shared/conflict.txt in PartialTree must be ours's entry")
	}
	if partialPaths["dfpath"].TargetID() != oursDFFile.ID() {
		t.Fatal("tentative dfpath in PartialTree must be ours's file")
	}

	// Resolve non-note conflicts in-process using the synthesized dfTheirsE from
	// NonNoteConflictEntries("dfpath") and deleting "shared/conflict.txt"!
	resolvedNNTree, err := res.Resolve(ctx, MergeResolutions{
		NonNotes: map[string]object.Entry{
			"dfpath":              dfTheirsE,
			"shared/conflict.txt": nil,
		},
	})
	if err != nil {
		t.Fatalf("Resolve(NonNotes): %v", err)
	}
	finalBuilt, err := resolvedNNTree.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	finalPaths := make(map[string]object.Entry)
	collectTreePathsRecursive(t, finalBuilt.Root, "", finalPaths)
	if _, ok := finalPaths["dfpath/sub.txt"]; !ok {
		t.Fatal("expected dfpath/sub.txt after resolving dfpath to synthesized dfTheirsE")
	}
	if _, ok := finalPaths["dfpath/sub2.txt"]; !ok {
		t.Fatal("expected dfpath/sub2.txt after resolving dfpath to synthesized dfTheirsE")
	}
	if _, ok := finalPaths["shared/conflict.txt"]; ok {
		t.Fatal("expected shared/conflict.txt deleted after nil resolution")
	}

	// 2. Non-notes inside unloaded 2/38 fanout subtrees:
	//  - Scenario A: ours has 2/38 unloaded "ab/README.txt" & "cd/meta.txt" while
	//    base is empty and theirs (flat 0/40, zero notes in 0xab/0xcd!) adds
	//    conflicting "ab/README.txt" AND file "cd" (file-vs-dir conflict)!
	//  - Scenario B: base (flat 0/40) has "ef/old.txt", ours (2/38) keeps
	//    "ef/old.txt" inside unloaded "ef/", and theirs (flat 0/40) deletes
	//    "ef/old.txt" -> merged tree MUST delete "ef/old.txt" without resurrecting it!
	fanoutOurs, _ := New(object.SHA1)
	for i := range 300 {
		_, _ = fanoutOurs.SetBytes(ctx, deterministicID(t, object.SHA1, uint64(8000+i)), []byte("n\n"))
	}
	// Ensure buckets "ab", "cd", "ef" exist in fanoutOurs!
	idCDNote := idWithBytePrefix(t, object.SHA1, []byte{0xcd, 0x11}, 0x11)
	_, _ = fanoutOurs.SetBytes(ctx, idWithBytePrefix(t, object.SHA1, []byte{0xab, 0x11}, 0x11), []byte("ab\n"))
	_, _ = fanoutOurs.SetBytes(ctx, idCDNote, []byte("cd\n"))
	_, _ = fanoutOurs.SetBytes(ctx, idWithBytePrefix(t, object.SHA1, []byte{0xef, 0x11}, 0x11), []byte("ef\n"))
	_ = fanoutOurs.PutNonNote(ctx, "ab/README.txt", mustEntry(t, "README.txt", object.ModeRegular, mustBlob(t, object.SHA1, "ours ab readme\n")))
	_ = fanoutOurs.PutNonNote(ctx, "cd/meta.txt", mustEntry(t, "meta.txt", object.ModeRegular, mustBlob(t, object.SHA1, "ours cd meta\n")))
	_ = fanoutOurs.PutNonNote(ctx, "ef/old.txt", mustEntry(t, "old.txt", object.ModeRegular, mustBlob(t, object.SHA1, "old ef\n")))
	fanoutOursBuilt, err := fanoutOurs.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}

	flatBase, _ := New(object.SHA1)
	_ = flatBase.PutNonNote(ctx, "ef/old.txt", mustEntry(t, "old.txt", object.ModeRegular, mustBlob(t, object.SHA1, "old ef\n")))
	flatBaseBuilt, err := flatBase.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}

	flatTheirs, _ := New(object.SHA1)
	_ = flatTheirs.PutNonNote(ctx, "ab/README.txt", mustEntry(t, "README.txt", object.ModeRegular, mustBlob(t, object.SHA1, "theirs ab readme\n")))
	_ = flatTheirs.PutNonNote(ctx, "cd", mustEntry(t, "cd", object.ModeRegular, mustBlob(t, object.SHA1, "theirs cd file\n")))
	// Note: flatTheirs omits "ef/old.txt", deleting it relative to flatBase!
	flatTheirsBuilt, err := flatTheirs.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}

	hiddenRes, err := MergeTrees(ctx, object.SHA1, flatBaseBuilt.Root, fanoutOursBuilt.Root, flatTheirsBuilt.Root, DefaultMergeOptions())
	if err != nil {
		t.Fatalf("MergeTrees(hidden non-notes in unloaded 2/38): %v", err)
	}
	hiddenConflicts := hiddenRes.NonNoteConflicts()
	if len(hiddenConflicts) != 2 || hiddenConflicts[0].Path != "ab/README.txt" || hiddenConflicts[1].Path != "cd" {
		t.Fatalf("expected NonNoteConflicts [ab/README.txt, cd], got %+v", hiddenConflicts)
	}
	// Verify deleted "ef/old.txt" was NOT resurrected from unloaded "ef/"!
	hiddenBuilt, err := hiddenRes.Tree().Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hiddenPaths := make(map[string]object.Entry)
	collectTreePathsRecursive(t, hiddenBuilt.Root, "", hiddenPaths)
	if _, resurrected := hiddenPaths["ef/old.txt"]; resurrected {
		t.Fatal("deleted non-note ef/old.txt was resurrected from unloaded 2/38 bucket!")
	}

	// Resolving "cd" (a 2-hex fanout directory prefix!) in favor of ours's
	// synthesized directory entry from NonNoteConflictEntries("cd") MUST weave
	// "cd/meta.txt" cleanly alongside the 2/38 note in "cd/" without duplicate
	// "cd" directory entries on Build!
	_, abOursE, _, ok := hiddenRes.NonNoteConflictEntries("ab/README.txt")
	if !ok || abOursE == nil {
		t.Fatalf("NonNoteConflictEntries(ab/README.txt) = (%v, %v)", abOursE, ok)
	}
	_, cdOursE, _, ok := hiddenRes.NonNoteConflictEntries("cd")
	if !ok || cdOursE == nil || cdOursE.Mode() != object.ModeDir {
		t.Fatalf("NonNoteConflictEntries(cd) = (%v, %v)", cdOursE, ok)
	}
	resolvedHidden, err := hiddenRes.Resolve(ctx, MergeResolutions{
		NonNotes: map[string]object.Entry{
			"ab/README.txt": abOursE,
			"cd":            cdOursE,
		},
	})
	if err != nil {
		t.Fatalf("Resolve(cd fanout prefix): %v", err)
	}
	resolvedHiddenBuilt, err := resolvedHidden.Build(ctx)
	if err != nil {
		t.Fatalf("Build(after Resolve on cd fanout prefix): %v", err)
	}
	reopenedHidden, err := Open(ctx, object.SHA1, resolvedHiddenBuilt.Root)
	if err != nil {
		t.Fatal(err)
	}
	if gotCD, ok, err := reopenedHidden.GetBytes(ctx, idCDNote); err != nil || !ok || string(gotCD) != "cd\n" {
		t.Fatalf("reopenedHidden GetBytes(idCDNote) = (%q, %v, %v)", string(gotCD), ok, err)
	}
	if metaE, ok, err := reopenedHidden.NonNoteEntry(ctx, "cd/meta.txt"); err != nil || !ok || metaE.TargetID() != mustBlob(t, object.SHA1, "ours cd meta\n").ID() {
		t.Fatalf("reopenedHidden NonNoteEntry(cd/meta.txt) = (%v, %v, %v)", metaE, ok, err)
	}

	// 3. Lazy fanout-subtree reuse during Merge of 300-note 2/38 trees!
	largeBase, _ := New(object.SHA1)
	for i := range 300 {
		_, _ = largeBase.SetBytes(ctx, deterministicID(t, object.SHA1, uint64(5000+i)), []byte("base\n"))
	}
	largeBaseBuilt, _ := largeBase.Build(ctx)

	largeOurs, _ := Open(ctx, object.SHA1, largeBaseBuilt.Root)
	idOursEdit := deterministicID(t, object.SHA1, 5000)
	_, _ = largeOurs.SetBytes(ctx, idOursEdit, []byte("ours edit\n"))
	largeOursBuilt, _ := largeOurs.Build(ctx)

	largeTheirs, _ := Open(ctx, object.SHA1, largeBaseBuilt.Root)
	idTheirsEdit := deterministicID(t, object.SHA1, 5001)
	_, _ = largeTheirs.SetBytes(ctx, idTheirsEdit, []byte("theirs edit\n"))
	largeTheirsBuilt, _ := largeTheirs.Build(ctx)

	cBase := wrapCountingTree(largeBaseBuilt.Root)
	cOurs := wrapCountingTree(largeOursBuilt.Root)
	cTheirs := wrapCountingTree(largeTheirsBuilt.Root)

	mergeLarge, err := MergeTrees(ctx, object.SHA1, cBase, cOurs, cTheirs, DefaultMergeOptions())
	if err != nil || mergeLarge.HasConflicts() {
		t.Fatalf("MergeTrees(large): conflicts=%v err=%v", mergeLarge.HasConflicts(), err)
	}
	mergeLargeBuilt, err := mergeLarge.Tree().Build(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Only bucket of idTheirsEdit needed unpacking across cBase, cOurs, AND cTheirs!
	theirsBucket := idTheirsEdit.String()[:2]
	rootDirs, _ := largeBaseBuilt.Root.Entries(ctx)
	for _, d := range rootDirs {
		if d.Name() == theirsBucket {
			continue
		}
		if r := cBase.ReadsForSubdir(d.Name()); r != 0 {
			t.Fatalf("Merge unpacked untouched base bucket %q (%d reads)", d.Name(), r)
		}
		if r := cOurs.ReadsForSubdir(d.Name()); r != 0 {
			t.Fatalf("Merge unpacked untouched ours bucket %q (%d reads)", d.Name(), r)
		}
		if r := cTheirs.ReadsForSubdir(d.Name()); r != 0 {
			t.Fatalf("Merge unpacked untouched theirs bucket %q (%d reads)", d.Name(), r)
		}
	}

	// Reopen mergeLargeBuilt.Root and verify all 300 notes including both edits!
	reopenedLarge, err := Open(ctx, object.SHA1, mergeLargeBuilt.Root)
	if err != nil {
		t.Fatal(err)
	}
	largeList, err := reopenedLarge.List(ctx)
	if err != nil || len(largeList) != 300 {
		t.Fatalf("reopenedLarge List len = %d, err = %v", len(largeList), err)
	}
	if b, ok, err := reopenedLarge.GetBytes(ctx, idOursEdit); err != nil || !ok || string(b) != "ours edit\n" {
		t.Fatalf("reopenedLarge idOursEdit = (%q, %v, %v)", string(b), ok, err)
	}
	if b, ok, err := reopenedLarge.GetBytes(ctx, idTheirsEdit); err != nil || !ok || string(b) != "theirs edit\n" {
		t.Fatalf("reopenedLarge idTheirsEdit = (%q, %v, %v)", string(b), ok, err)
	}

	// 4. Zero-read pruning for Skip Rule A (ours-only bucket) and Skip Rule C
	// (identical concurrent edit on ours and theirs), plus mixed-depth subtrees
	// and non-note ASCII < '/' boundary handling.
	idRuleA := idWithBytePrefix(t, object.SHA1, []byte{0xa0}, 0x11)
	idRuleC := idWithBytePrefix(t, object.SHA1, []byte{0xc0}, 0x22)
	idActive := idWithBytePrefix(t, object.SHA1, []byte{0xd0}, 0x33)

	baseAC, _ := New(object.SHA1)
	baseAC.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 1 }))
	_, _ = baseAC.SetBytes(ctx, idRuleC, []byte("base C\n"))
	_, _ = baseAC.SetBytes(ctx, idActive, []byte("base active\n"))
	baseACBuilt, err := baseAC.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}

	oursAC, _ := New(object.SHA1)
	oursAC.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 1 }))
	_, _ = oursAC.SetBytes(ctx, idRuleA, []byte("ours only A\n"))
	_, _ = oursAC.SetBytes(ctx, idRuleC, []byte("same edit C\n"))
	_, _ = oursAC.SetBytes(ctx, idActive, []byte("base active\n"))
	oursACBuilt, err := oursAC.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}

	theirsAC, _ := New(object.SHA1)
	theirsAC.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 1 }))
	_, _ = theirsAC.SetBytes(ctx, idRuleC, []byte("same edit C\n"))
	_, _ = theirsAC.SetBytes(ctx, idActive, []byte("theirs active\n"))
	theirsACBuilt, err := theirsAC.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}

	cBaseAC := wrapCountingTree(baseACBuilt.Root)
	cOursAC := wrapCountingTree(oursACBuilt.Root)
	cTheirsAC := wrapCountingTree(theirsACBuilt.Root)

	resAC, err := MergeTrees(ctx, object.SHA1, cBaseAC, cOursAC, cTheirsAC, DefaultMergeOptions())
	if err != nil || resAC.HasConflicts() {
		t.Fatalf("MergeTrees(Skip A/C): conflicts=%v err=%v", resAC.HasConflicts(), err)
	}
	mergedAC := resAC.Tree()
	mergedAC.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 1 }))
	builtAC, err := mergedAC.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r := cOursAC.ReadsForSubdir("a0"); r != 0 {
		t.Fatalf("Skip Rule A unpacked ours-only bucket \"a0\" (%d reads)", r)
	}
	if r := cBaseAC.ReadsForSubdir("c0"); r != 0 {
		t.Fatalf("Skip Rule C unpacked base bucket \"c0\" (%d reads)", r)
	}
	if r := cOursAC.ReadsForSubdir("c0"); r != 0 {
		t.Fatalf("Skip Rule C unpacked ours bucket \"c0\" (%d reads)", r)
	}
	if r := cTheirsAC.ReadsForSubdir("c0"); r != 0 {
		t.Fatalf("Skip Rule C unpacked theirs bucket \"c0\" (%d reads)", r)
	}
	reopenedAC, err := Open(ctx, object.SHA1, builtAC.Root)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[object.ID]string{
		idRuleA:  "ours only A\n",
		idRuleC:  "same edit C\n",
		idActive: "theirs active\n",
	} {
		got, ok, err := reopenedAC.GetBytes(ctx, id)
		if err != nil || !ok || string(got) != want {
			t.Fatalf("Skip A/C note %s = (%q, %v, %v), want %q", id, string(got), ok, err, want)
		}
	}

	// 5. Mixed-depth merge: base/theirs at depth 2 ("aa/bb", "aa/cc"), ours edits "aa/cc" at depth 1.
	idAABB := idWithBytePrefix(t, object.SHA1, []byte{0xaa, 0xbb}, 0x01)
	idAACC := idWithBytePrefix(t, object.SHA1, []byte{0xaa, 0xcc}, 0x02)
	mdBase, _ := New(object.SHA1)
	mdBase.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 2 }))
	_, _ = mdBase.SetBytes(ctx, idAABB, []byte("deep bb\n"))
	_, _ = mdBase.SetBytes(ctx, idAACC, []byte("deep cc\n"))
	mdBaseBuilt, _ := mdBase.Build(ctx)

	mdOurs, _ := New(object.SHA1)
	mdOurs.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 1 }))
	_, _ = mdOurs.SetBytes(ctx, idAABB, []byte("deep bb\n"))
	_, _ = mdOurs.SetBytes(ctx, idAACC, []byte("ours cc\n"))
	mdOursBuilt, _ := mdOurs.Build(ctx)

	mdTheirs, _ := New(object.SHA1)
	mdTheirs.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 2 }))
	_, _ = mdTheirs.SetBytes(ctx, idAABB, []byte("deep bb\n"))
	_, _ = mdTheirs.SetBytes(ctx, idAACC, []byte("deep cc\n"))
	mdTheirsBuilt, _ := mdTheirs.Build(ctx)

	mdRes, err := MergeTrees(ctx, object.SHA1, mdBaseBuilt.Root, mdOursBuilt.Root, mdTheirsBuilt.Root, DefaultMergeOptions())
	if err != nil || mdRes.HasConflicts() {
		t.Fatalf("MergeTrees(mixed-depth): conflicts=%v err=%v", mdRes.HasConflicts(), err)
	}
	if got, ok, err := mdRes.Tree().GetBytes(ctx, idAABB); err != nil || !ok || string(got) != "deep bb\n" {
		t.Fatalf("mixed-depth idAABB = (%q, %v, %v)", string(got), ok, err)
	}
	if got, ok, err := mdRes.Tree().GetBytes(ctx, idAACC); err != nil || !ok || string(got) != "ours cc\n" {
		t.Fatalf("mixed-depth idAACC = (%q, %v, %v)", string(got), ok, err)
	}

	// 6. Merge non-note ASCII < '/' regression: ours has unloaded "aa/" note subtree;
	// theirs adds both "aa.txt" and "aa/sub.txt". Both non-notes AND note must survive.
	idAA := idWithBytePrefix(t, object.SHA1, []byte{0xaa}, 0x44)
	nnBase, _ := New(object.SHA1)
	nnBaseBuilt, _ := nnBase.Build(ctx)

	nnOurs, _ := New(object.SHA1)
	nnOurs.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 1 }))
	_, _ = nnOurs.SetBytes(ctx, idAA, []byte("ours aa note\n"))
	nnOursBuilt, _ := nnOurs.Build(ctx)

	nnTheirs, _ := New(object.SHA1)
	if err := nnTheirs.PutNonNote(ctx, "aa.txt", mustEntry(t, "aa.txt", object.ModeRegular, mustBlob(t, object.SHA1, "sib\n"))); err != nil {
		t.Fatal(err)
	}
	if err := nnTheirs.PutNonNote(ctx, "aa/sub.txt", mustEntry(t, "sub.txt", object.ModeRegular, mustBlob(t, object.SHA1, "sub\n"))); err != nil {
		t.Fatal(err)
	}
	nnTheirsBuilt, _ := nnTheirs.Build(ctx)

	nnRes, err := MergeTrees(ctx, object.SHA1, nnBaseBuilt.Root, nnOursBuilt.Root, nnTheirsBuilt.Root, DefaultMergeOptions())
	if err != nil || nnRes.HasConflicts() {
		t.Fatalf("MergeTrees(non-note ASCII < '/'): conflicts=%v err=%v", nnRes.HasConflicts(), err)
	}
	nnMerged := nnRes.Tree()
	nnMerged.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 1 }))
	nnBuilt, err := nnMerged.Build(ctx)
	if err != nil {
		t.Fatalf("Build after non-note ASCII < '/' merge: %v", err)
	}
	nnReopened, err := Open(ctx, object.SHA1, nnBuilt.Root)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, err := nnReopened.GetBytes(ctx, idAA); err != nil || !ok || string(got) != "ours aa note\n" {
		t.Fatalf("merged idAA = (%q, %v, %v)", string(got), ok, err)
	}
	gotNNs, err := nnReopened.NonNotes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotNNPaths := make([]string, len(gotNNs))
	for i, nn := range gotNNs {
		gotNNPaths[i] = nn.Path
	}
	if !slices.Equal(gotNNPaths, []string{"aa.txt", "aa/sub.txt"}) {
		t.Fatalf("merged non-note paths = %v, want [aa.txt aa/sub.txt]", gotNNPaths)
	}
}

func TestRapidMergeFanoutInvarianceProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-key-identity", "REQ-notes-keyed-merge")

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		strategy := rapid.SampledFrom([]MergeStrategy{
			StrategyManual,
			StrategyOurs,
			StrategyTheirs,
			StrategyUnion,
			StrategyCatSortUniq,
		}).Draw(rt, "strategy")

		// Generate 6 annotated IDs and build base, ours, theirs in TWO wildly
		// different physical fanout layouts (0/40 flat vs forced 2/2/36 nested)
		// to prove Merge results and conflicts are 100% fanout-invariant!
		var ids [6]object.ID
		for i := range ids {
			ids[i] = rapidNonNullID(object.SHA1).Draw(rt, "id")
		}

		makeSide := func(label string) map[object.ID]string {
			m := make(map[object.ID]string)
			for _, id := range ids {
				choice := rapid.IntRange(0, 3).Draw(rt, label+"_"+id.String()[:6])
				switch choice {
				case 0: // absent
				case 1:
					m[id] = "alpha\nbeta\n"
				case 2:
					m[id] = "gamma\nalpha\n"
				case 3:
					m[id] = "" // empty blob
				}
			}
			return m
		}

		bMap := makeSide("b")
		oMap := makeSide("o")
		rMap := makeSide("r")

		encodeWithForcedFanout := func(m map[object.ID]string, fanout int) object.Tree {
			files := make(map[string]object.Entry, len(m))
			for id, content := range m {
				p := formatFanoutPath(id.String(), fanout)
				parts := bytes.Split([]byte(p), []byte{'/'})
				last := string(parts[len(parts)-1])
				e, err := object.NewEntry(last, object.ModeRegular, mustBlob(t, object.SHA1, content))
				if err != nil {
					rt.Fatal(err)
				}
				files[p] = e
			}
			return mustBuildPathTree(t, object.SHA1, files)
		}

		resFlat, err := MergeTrees(
			ctx,
			object.SHA1,
			encodeWithForcedFanout(bMap, 0),
			encodeWithForcedFanout(oMap, 0),
			encodeWithForcedFanout(rMap, 0),
			MergeOptions{Strategy: strategy},
		)
		if err != nil {
			rt.Fatal(err)
		}

		resMixed, err := MergeTrees(
			ctx,
			object.SHA1,
			encodeWithForcedFanout(bMap, 1),
			encodeWithForcedFanout(oMap, 2),
			encodeWithForcedFanout(rMap, 0),
			MergeOptions{Strategy: strategy},
		)
		if err != nil {
			rt.Fatal(err)
		}

		if !slices.Equal(resFlat.NoteConflicts(), resMixed.NoteConflicts()) {
			rt.Fatalf("NoteConflicts differed across fanout layouts:\nflat=%+v\nmixed=%+v", resFlat.NoteConflicts(), resMixed.NoteConflicts())
		}
		bFlat, err := resFlat.Tree().Build(ctx)
		if err != nil {
			rt.Fatal(err)
		}
		bMixed, err := resMixed.Tree().Build(ctx)
		if err != nil {
			rt.Fatal(err)
		}
		if bFlat.Root.ID() != bMixed.Root.ID() {
			rt.Fatalf("merged Root tree ID differed across fanout layouts: %s vs %s", bFlat.Root.ID(), bMixed.Root.ID())
		}
	})
}
