package notes

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestOpenDecodeDuplicatesMixedCaseAndMaxFanoutBoundary(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-decode",
		"REQ-notes-duplicates",
		"REQ-notes-fanout-path",
		"REQ-notes-nonnotes",
	)

	ctx := context.Background()

	// Admission & error precedence on New / Open.
	if _, err := New(object.FormatUnset); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("New(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := Open(ctx, object.FormatUnset, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("Open(FormatUnset) = %v, want ErrInvalidID", err)
	}
	sha256Empty, err := object.NewTree(ctx, object.SHA256, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, object.SHA1, sha256Empty); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Open(format mismatch) = %v, want ErrFormatMismatch", err)
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Open(cancelledCtx, object.SHA1, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(cancelled) = %v, want context.Canceled", err)
	}

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		// Nil root opens as an empty notes tree.
		emptyNotes, err := Open(ctx, format, nil)
		if err != nil {
			t.Fatal(err)
		}
		list, err := emptyNotes.List(ctx)
		if err != nil || len(list) != 0 {
			t.Fatalf("%s empty List = (%v, %v)", format, list, err)
		}

		// Target IDs for mixed-case, executable-mode, duplicate, and non-note tests.
		idExec := idWithBytePrefix(t, format, []byte{0xab, 0xcd}, 0x11)
		idDup := idWithBytePrefix(t, format, []byte{0xde, 0xad}, 0x22)
		idSym := idWithBytePrefix(t, format, []byte{0xef, 0x01}, 0x33)
		idGitlink := idWithBytePrefix(t, format, []byte{0xca, 0xfe}, 0x44)
		subCommitID := deterministicID(t, format, 777)

		blobExec := mustBlob(t, format, "executable note\n")
		blobDupFirst := mustBlob(t, format, "first note\n")
		blobDupSecond := mustBlob(t, format, "second note\n")
		blobSym := mustBlob(t, format, "../target")
		blobNonNote := mustBlob(t, format, "non-note body\n")

		upperExecPath := strings.ToUpper(idExec.String()[:2]) + "/" + strings.ToUpper(idExec.String()[2:])
		dup2FanoutPath := idDup.String()[:2] + "/" + idDup.String()[2:]
		dupFlatPath := idDup.String()

		// Notice Git tree entry order: "de" (ModeDir, compares as "de/") sorts
		// BEFORE "dead..." ('/' == 0x2f < 'a' == 0x61), so dup2FanoutPath is
		// loaded BEFORE dupFlatPath when "de/" is unpacked!
		execEntry, _ := object.NewEntry("x", object.ModeExecutable, blobExec)
		dupEntry1, _ := object.NewEntry("x", object.ModeRegular, blobDupFirst)
		dupEntry2, _ := object.NewEntry("x", object.ModeRegular, blobDupSecond)
		symEntry, _ := object.NewEntry("x", object.ModeSymlink, blobSym)
		gitlinkEntry, _ := object.NewGitlink(format, "x", subCommitID)
		nnEntry, _ := object.NewEntry("x", object.ModeRegular, blobNonNote)

		// Also construct a 2-hex-digit ModeDir at depth rawSize-1 (19 slashes in
		// SHA-1, 31 in SHA-256), which MUST become a NonNote rather than a
		// rawSize-th fanout level!
		var deepParts []string
		for i := range format.RawSize() - 1 {
			deepParts = append(deepParts, hex.EncodeToString([]byte{byte(i + 1)}))
		}
		deepDirNonNoteFile := strings.Join(deepParts, "/") + "/ff/inside.txt"

		rawTree := mustBuildPathTree(t, format, map[string]object.Entry{
			upperExecPath:       execEntry,
			dup2FanoutPath:      dupEntry1,
			dupFlatPath:         dupEntry2,
			idSym.String():      symEntry,
			idGitlink.String():  gitlinkEntry,
			"foobar/readme.txt": nnEntry,
			"de/adbeef":         nnEntry,
			deepDirNonNoteFile:  nnEntry,
		})

		nt, err := Open(ctx, format, rawTree)
		if err != nil {
			t.Fatalf("%s Open: %v", format, err)
		}

		// Executable uppercase-hex note decoded cleanly.
		gotExec, ok, err := nt.GetBytes(ctx, idExec)
		if err != nil || !ok || string(gotExec) != "executable note\n" {
			t.Fatalf("%s GetBytes(idExec) = (%q, %v, %v)", format, string(gotExec), ok, err)
		}

		// Duplicate notes concatenated in native load order ("de/..." then "dead...").
		gotDup, ok, err := nt.GetBytes(ctx, idDup)
		if err != nil || !ok || string(gotDup) != "first note\n\nsecond note\n" {
			t.Fatalf("%s GetBytes(idDup) = (%q, %v, %v)", format, string(gotDup), ok, err)
		}

		// Symlink and gitlink with 40/64-hex names are NOT notes; they are NonNotes!
		if _, ok, err := nt.Get(ctx, idSym); err != nil || ok {
			t.Fatalf("%s symlink falsely interpreted as note: ok=%v err=%v", format, ok, err)
		}
		if _, ok, err := nt.Get(ctx, idGitlink); err != nil || ok {
			t.Fatalf("%s gitlink falsely interpreted as note: ok=%v err=%v", format, ok, err)
		}

		nonNotes, err := nt.NonNotes(ctx)
		if err != nil {
			t.Fatalf("%s NonNotes: %v", format, err)
		}
		nnByPath := make(map[string]NonNote, len(nonNotes))
		for _, nn := range nonNotes {
			nnByPath[nn.Path] = nn
		}
		deepMaxDirPath := strings.Join(deepParts, "/") + "/ff"
		for _, wantPath := range []string{
			idSym.String(),
			idGitlink.String(),
			"foobar",
			"de/adbeef",
			deepMaxDirPath,
		} {
			if _, ok := nnByPath[wantPath]; !ok {
				t.Fatalf("%s missing expected NonNote %q in %v", format, wantPath, nonNotes)
			}
		}
		if nnByPath[deepMaxDirPath].Mode != object.ModeDir {
			t.Fatalf("%s deep boundary NonNote mode = %v, want ModeDir", format, nnByPath[deepMaxDirPath].Mode)
		}

		// Rebuilding normalizes rewritten note modes to 100644 and lowercase names
		// while preserving every non-note entry!
		built, err := nt.Build(ctx)
		if err != nil {
			t.Fatalf("%s Build: %v", format, err)
		}
		flatPaths := make(map[string]object.Entry)
		collectTreePathsRecursive(t, built.Root, "", flatPaths)
		rebuiltExec, ok := flatPaths[idExec.String()]
		if !ok || rebuiltExec.Mode() != object.ModeRegular {
			t.Fatalf("%s rebuilt idExec entry = (%v, %v), want ModeRegular at lowercase %s", format, rebuiltExec, ok, idExec)
		}
		if flatPaths[idSym.String()].Mode() != object.ModeSymlink {
			t.Fatalf("%s symlink NonNote mode lost on rebuild", format)
		}
		if flatPaths[idGitlink.String()].Mode() != object.ModeGitlink || flatPaths[idGitlink.String()].TargetID() != subCommitID {
			t.Fatalf("%s gitlink NonNote lost on rebuild", format)
		}
		if _, ok := flatPaths[deepDirNonNoteFile]; !ok {
			t.Fatalf("%s deep boundary NonNote file lost on rebuild", format)
		}
	}
}

func TestMixedCaseMultiDepthFanoutAndUnreadableDuplicateFailure(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-decode", "REQ-notes-duplicates", "REQ-notes-keyed-merge")

	ctx := context.Background()

	// Verify multi-depth mixed-case fanout trees ("DE/<2>/<36>" + "de/<38>")
	// unpack cleanly without losing deep or shallow notes across:
	//  1. "DE/ad/" + "DE/be/" + "de/"
	//  2. "DE/0a/" + "de/"
	//  3. "DE/00/" + "de/"
	for _, sc := range []struct {
		name      string
		deepPaths map[object.ID]string
		shallowID object.ID
	}{
		{
			name: "DE_ad_be_plus_de",
			deepPaths: map[object.ID]string{
				idWithBytePrefix(t, object.SHA1, []byte{0xde, 0xad, 0x11}, 0x11): "DE/ad/",
				idWithBytePrefix(t, object.SHA1, []byte{0xde, 0xbe, 0x22}, 0x22): "DE/be/",
			},
			shallowID: idWithBytePrefix(t, object.SHA1, []byte{0xde, 0x55, 0x33}, 0x33),
		},
		{
			name: "DE_0a_plus_de_ff",
			deepPaths: map[object.ID]string{
				idWithBytePrefix(t, object.SHA1, []byte{0xde, 0x0a, 0x22}, 0x22): "DE/0a/",
			},
			shallowID: idWithBytePrefix(t, object.SHA1, []byte{0xde, 0xff, 0x33}, 0x33),
		},
		{
			name: "DE_00_plus_de_ff",
			deepPaths: map[object.ID]string{
				idWithBytePrefix(t, object.SHA1, []byte{0xde, 0x00, 0x22}, 0x22): "DE/00/",
			},
			shallowID: idWithBytePrefix(t, object.SHA1, []byte{0xde, 0xff, 0x33}, 0x33),
		},
	} {
		files := make(map[string]object.Entry)
		wantNotes := make(map[object.ID]string)
		for id, dirPrefix := range sc.deepPaths {
			msg := "deep " + id.String()[:6] + "\n"
			files[dirPrefix+id.String()[4:]] = mustEntry(t, "x", object.ModeRegular, mustBlob(t, object.SHA1, msg))
			wantNotes[id] = msg
		}
		shallowMsg := "shallow " + sc.shallowID.String()[:6] + "\n"
		files["de/"+sc.shallowID.String()[2:]] = mustEntry(t, "x", object.ModeRegular, mustBlob(t, object.SHA1, shallowMsg))
		wantNotes[sc.shallowID] = shallowMsg

		mixedRoot := mustBuildPathTree(t, object.SHA1, files)
		nt, err := Open(ctx, object.SHA1, mixedRoot)
		if err != nil {
			t.Fatalf("%s Open: %v", sc.name, err)
		}

		// GetBytes finds every deep and shallow note.
		for id, want := range wantNotes {
			got, ok, err := nt.GetBytes(ctx, id)
			if err != nil || !ok || string(got) != want {
				t.Fatalf("%s GetBytes(%s) = (%q, %v, %v), want %q", sc.name, id, string(got), ok, err, want)
			}
		}

		// Fresh Open -> List returns strictly ascending AnnotatedIDs!
		ntForList, err := Open(ctx, object.SHA1, mixedRoot)
		if err != nil {
			t.Fatal(err)
		}
		listed, err := ntForList.List(ctx)
		if err != nil || len(listed) != len(wantNotes) {
			t.Fatalf("%s List = (%v, %v), want %d items", sc.name, listed, err, len(wantNotes))
		}
		for i := 1; i < len(listed); i++ {
			if object.CompareID(listed[i-1].AnnotatedID, listed[i].AnnotatedID) >= 0 {
				t.Fatalf("%s List out of order: %s >= %s", sc.name, listed[i-1].AnnotatedID, listed[i].AnnotatedID)
			}
		}

		// Fresh Open -> Remove shallowID succeeds cleanly!
		ntForRemove, err := Open(ctx, object.SHA1, mixedRoot)
		if err != nil {
			t.Fatal(err)
		}
		rem, err := ntForRemove.Remove(ctx, sc.shallowID, false)
		if err != nil || !rem {
			t.Fatalf("%s Remove(shallowID) = (%v, %v), want (true, nil)", sc.name, rem, err)
		}

		// MergeTrees with mixedRoot as theirs adopts every deep and shallow note!
		mergedRes, err := MergeTrees(ctx, object.SHA1, nil, nil, mixedRoot, DefaultMergeOptions())
		if err != nil || mergedRes.HasConflicts() {
			t.Fatalf("%s MergeTrees = (conflicts=%v, err=%v)", sc.name, mergedRes.HasConflicts(), err)
		}
		mergedTree := mergedRes.Tree()
		for id, want := range wantNotes {
			got, ok, err := mergedTree.GetBytes(ctx, id)
			if err != nil || !ok || string(got) != want {
				t.Fatalf("%s MergeTrees GetBytes(%s) = (%q, %v, %v), want %q", sc.name, id, string(got), ok, err, want)
			}
		}
	}

	// Verify REQ-notes-duplicates propagates unreadable blob errors during tree load!
	idDEAd := idWithBytePrefix(t, object.SHA1, []byte{0xde, 0xad, 0x11}, 0x11)
	readBoom := errors.New("corrupt duplicate note blob")
	badBlob, err := object.NewLazyObject(
		deterministicID(t, object.SHA1, 404),
		object.KindBlob,
		brokenContent{size: 8, err: readBoom},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	goodEntry, _ := object.NewEntry(idDEAd.String()[2:], object.ModeRegular, mustBlob(t, object.SHA1, "ok\n"))
	subDE, err := object.NewTree(ctx, object.SHA1, []object.Entry{goodEntry})
	if err != nil {
		t.Fatal(err)
	}
	subDEEntry, _ := object.NewEntry("de", object.ModeDir, subDE)
	badFlatEntry, _ := object.NewEntry(idDEAd.String(), object.ModeRegular, badBlob)
	dupErrRoot, err := object.NewTree(ctx, object.SHA1, []object.Entry{subDEEntry, badFlatEntry})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, object.SHA1, dupErrRoot); !errors.Is(err, readBoom) {
		t.Fatalf("Open(unreadable duplicate note) = %v, want readBoom", err)
	}

	// Verify duplicate load order and non-note preservation when an uppercase
	// flat note ("AB0123...") precedes a matching 2-hex subtree ("ab/") holding
	// a duplicate note and a non-note while the remaining entries stay below
	// the default 256-note fanout threshold (flat 0/40).
	fanout0Files := make(map[string]object.Entry)
	for nib := byte(0); nib < 16; nib++ {
		if nib == 0x0a {
			continue
		}
		id1 := idWithBytePrefix(t, object.SHA1, []byte{nib << 4, 0x11}, 0x11)
		id2 := idWithBytePrefix(t, object.SHA1, []byte{(nib << 4) | 1, 0x22}, 0x22)
		fanout0Files[id1.String()] = mustEntry(t, "x", object.ModeRegular, mustBlob(t, object.SHA1, "n1\n"))
		fanout0Files[id2.String()] = mustEntry(t, "x", object.ModeRegular, mustBlob(t, object.SHA1, "n2\n"))
	}
	idAB := idWithBytePrefix(t, object.SHA1, []byte{0xab, 0x01, 0x23}, 0x44)
	upperFlatAB := "AB" + idAB.String()[2:]
	fanout0Files[upperFlatAB] = mustEntry(t, "x", object.ModeRegular, mustBlob(t, object.SHA1, "upper first\n"))
	fanout0Files["ab/"+idAB.String()[2:]] = mustEntry(t, "x", object.ModeRegular, mustBlob(t, object.SHA1, "lower dup\n"))
	fanout0Files["ab/README.txt"] = mustEntry(t, "README.txt", object.ModeRegular, mustBlob(t, object.SHA1, "readme\n"))

	fanout0Root := mustBuildPathTree(t, object.SHA1, fanout0Files)
	fanout0Tree, err := Open(ctx, object.SHA1, fanout0Root)
	if err != nil {
		t.Fatalf("Open(AB flat + ab/ subtree): %v", err)
	}
	fanout0Built, err := fanout0Tree.Build(ctx)
	if err != nil {
		t.Fatalf("Build(AB flat + ab/ subtree): %v", err)
	}
	fanout0Paths := make(map[string]object.Entry)
	collectTreePathsRecursive(t, fanout0Built.Root, "", fanout0Paths)
	if _, ok := fanout0Paths[idAB.String()]; !ok {
		t.Fatalf("expected flat 0/40 path %s (fanout 0), got paths %v", idAB, fanout0Paths)
	}
	if _, ok := fanout0Paths["ab/README.txt"]; !ok {
		t.Fatal("expected non-note ab/README.txt preserved alongside flat notes")
	}
}

func TestFanoutTransitionsAndLazySubtreeReuseZeroReads(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-layout",
		"REQ-notes-fanout",
		"REQ-notes-fanout-path",
		"REQ-notes-subtree-reuse",
	)

	ctx := context.Background()
	nt, err := New(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}

	// 1 and 2 notes stay flat (fanout 0).
	ids := make([]object.ID, 300)
	for i := range ids {
		ids[i] = deterministicID(t, object.SHA1, uint64(i+1))
	}
	for i := range 2 {
		if _, err := nt.SetBytes(ctx, ids[i], []byte("note\n")); err != nil {
			t.Fatal(err)
		}
		res, err := nt.Build(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rootEntries, err := res.Root.Entries(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range rootEntries {
			if e.Mode() != object.ModeRegular || len(e.Name()) != 40 {
				t.Fatalf("expected flat 0/40 entry with %d note(s), got %s (%v)", i+1, e.Name(), e.Mode())
			}
		}
	}

	// 300 hashed IDs cross the 256-note default threshold -> fanout 1 (2/38).
	for i := 2; i < 300; i++ {
		if _, err := nt.SetBytes(ctx, ids[i], []byte("note\n")); err != nil {
			t.Fatal(err)
		}
	}
	built300, err := nt.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rootEntries, err := built300.Root.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rootEntries {
		if e.Mode() != object.ModeDir || len(e.Name()) != 2 {
			t.Fatalf("expected 2/38 ModeDir at root for 300 notes, got %s (%v)", e.Name(), e.Mode())
		}
	}

	// Wrap built300.Root in countingTree to prove REQ-notes-subtree-reuse:
	// untouched 2-hex buckets MUST have 0 Entries() calls across Open, Get,
	// SetBytes, Remove, and Build!
	counted := wrapCountingTree(built300.Root)
	reopened, err := Open(ctx, object.SHA1, counted)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rootEntries {
		if r := counted.ReadsForSubdir(e.Name()); r != 0 {
			t.Fatalf("Open eagerly read subdir %q (%d reads)", e.Name(), r)
		}
	}

	readTarget := ids[0]
	editTarget := idWithBytePrefix(t, object.SHA1, []byte{0xff, 0xee}, 0x99)
	readBucket := readTarget.String()[:2]
	editBucket := editTarget.String()[:2]

	if _, ok, err := reopened.Get(ctx, readTarget); err != nil || !ok {
		t.Fatalf("Get(%s): ok=%v err=%v", readTarget, ok, err)
	}
	if _, err := reopened.SetBytes(ctx, editTarget, []byte("updated\n")); err != nil {
		t.Fatal(err)
	}
	rebuiltLazy, err := reopened.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}

	touchedBuckets := map[string]bool{
		readBucket: true,
		editBucket: true,
	}
	untouchedChecked := 0
	for _, e := range rootEntries {
		reads := counted.ReadsForSubdir(e.Name())
		if touchedBuckets[e.Name()] {
			if reads != 1 {
				t.Fatalf("touched bucket %q reads = %d, want 1", e.Name(), reads)
			}
		} else {
			if reads != 0 {
				t.Fatalf("untouched bucket %q was read %d time(s); violates REQ-notes-subtree-reuse", e.Name(), reads)
			}
			untouchedChecked++
		}
	}
	if untouchedChecked < 100 {
		t.Fatalf("expected >=100 untouched buckets, got %d", untouchedChecked)
	}

	// Reopen rebuiltLazy.Root and verify all 301 notes round-tripped cleanly!
	reopenedBuilt, err := Open(ctx, object.SHA1, rebuiltLazy.Root)
	if err != nil {
		t.Fatalf("Open(rebuiltLazy.Root): %v", err)
	}
	rebuiltList, err := reopenedBuilt.List(ctx)
	if err != nil || len(rebuiltList) != 301 {
		t.Fatalf("rebuiltLazy List len = %d, err = %v", len(rebuiltList), err)
	}
	gotEdit, ok, err := reopenedBuilt.GetBytes(ctx, editTarget)
	if err != nil || !ok || string(gotEdit) != "updated\n" {
		t.Fatalf("rebuiltLazy GetBytes(editTarget) = (%q, %v, %v)", string(gotEdit), ok, err)
	}
	listed, err := reopened.List(ctx)
	if err != nil || len(listed) != 301 {
		t.Fatalf("List len = %d, err = %v", len(listed), err)
	}

	// Removing all notes except 2 flattens back to fanout 0!
	for _, id := range ids[2:] {
		if _, err := reopened.Remove(ctx, id, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := reopened.Remove(ctx, editTarget, false); err != nil {
		t.Fatal(err)
	}
	collapsed, err := reopened.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	collapsedRoot, err := collapsed.Root.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(collapsedRoot) != 2 {
		t.Fatalf("expected 2 flat root entries after collapse, got %d", len(collapsedRoot))
	}
	for _, e := range collapsedRoot {
		if e.Mode() != object.ModeRegular || len(e.Name()) != 40 {
			t.Fatalf("expected flat 0/40 entry after collapse, got %s (%v)", e.Name(), e.Mode())
		}
	}
}

func TestFanoutPolicyCustomDepthNonNotePrecedenceAndAdmissionErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-fanout", "REQ-notes-fanout-path", "REQ-notes-nonnotes")

	ctx := context.Background()
	nt, err := New(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}

	// Nil receiver SetFanoutPolicy is a safe no-op.
	var nilTree *Tree
	nilTree.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 1 }))

	sample00 := idWithBytePrefix(t, object.SHA1, []byte{0x00, 0xab, 0x01}, 0xcc)
	sample10 := idWithBytePrefix(t, object.SHA1, []byte{0x10, 0x01}, 0xaa)
	if _, err := nt.SetBytes(ctx, sample00, []byte("deep1\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := nt.SetBytes(ctx, sample10, []byte("n1\n")); err != nil {
		t.Fatal(err)
	}

	// Custom FanoutPolicy selecting depth 2 emits 2/2/36 paths, and Clone preserves it.
	nt.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 2 }))
	built2, err := nt.Clone().Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	paths2 := make(map[string]object.Entry)
	collectTreePathsRecursive(t, built2.Root, "", paths2)
	want2236 := sample00.String()[:2] + "/" + sample00.String()[2:4] + "/" + sample00.String()[4:]
	if _, ok := paths2[want2236]; !ok {
		t.Fatalf("expected 2/2/36 path %q under depth-2 FanoutPolicy, got %v", want2236, paths2)
	}

	// Out-of-range policy values clamp to [0, rawSize-1]; reopening a depth-2 tree
	// with a depth-0 policy unpacks and flattens back to 0/40.
	reopened2, err := Open(ctx, object.SHA1, built2.Root)
	if err != nil {
		t.Fatal(err)
	}
	reopened2.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return -3 }))
	builtFlat, err := reopened2.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	flatPaths := make(map[string]object.Entry)
	collectTreePathsRecursive(t, builtFlat.Root, "", flatPaths)
	if _, ok := flatPaths[sample00.String()]; !ok {
		t.Fatalf("expected flat 0/40 path %q when negative policy clamps to 0", sample00)
	}

	// Restoring default policy via typed-nil FanoutPolicyFunc(nil) returns to flat (<256).
	nt.SetFanoutPolicy(FanoutPolicyFunc(nil))
	builtDef, err := nt.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defPaths := make(map[string]object.Entry)
	collectTreePathsRecursive(t, builtDef.Root, "", defPaths)
	if _, ok := defPaths[sample00.String()]; !ok {
		t.Fatalf("expected default flat path %q after nil FanoutPolicyFunc reset", sample00)
	}

	// REQ-notes-nonnotes: generated note takes precedence over NonNote at the exact same path.
	ntSame, _ := New(object.SHA1)
	idTarget := deterministicID(t, object.SHA1, 500)
	if _, err := ntSame.SetBytes(ctx, idTarget, []byte("real note\n")); err != nil {
		t.Fatal(err)
	}
	shadowEntry, _ := object.NewEntry(idTarget.String(), object.ModeExecutable, mustBlob(t, object.SHA1, "shadow non-note\n"))
	if err := ntSame.PutNonNote(ctx, idTarget.String(), shadowEntry); err != nil {
		t.Fatal(err)
	}
	sameRes, err := ntSame.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rootE, err := sameRes.Root.Entry(ctx, idTarget.String())
	if err != nil {
		t.Fatal(err)
	}
	if rootE.Mode() != object.ModeRegular {
		t.Fatalf("note did not take precedence over identical-path non-note: mode=%v", rootE.Mode())
	}
	gotNoteBytes, ok, err := ntSame.GetBytes(ctx, idTarget)
	if err != nil || !ok || string(gotNoteBytes) != "real note\n" {
		t.Fatalf("GetBytes = (%q, %v, %v)", string(gotNoteBytes), ok, err)
	}

	// REQ-notes-nonnotes: file/directory collision (NonNote file "00" vs fanout dir "00/")
	// surfaces *object.InvalidObjectError rather than constructing an invalid tree.
	nt.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 1 }))
	collideEntry, _ := object.NewEntry("00", object.ModeRegular, mustBlob(t, object.SHA1, "file named 00\n"))
	if err := nt.PutNonNote(ctx, "00", collideEntry); err != nil {
		t.Fatal(err)
	}
	if _, err := nt.Build(ctx); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("Build(file/dir collision) = %v, want object.ErrInvalidObject", err)
	}
}

func TestEditOperationsAddAppendCopyBatchRewritePruneAndPersist(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-append",
		"REQ-notes-copy-missing",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	nt, err := New(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if nt.Format() != object.SHA1 {
		t.Fatalf("Format() = %v, want SHA1", nt.Format())
	}
	for _, tc := range []struct {
		s    CopyStatus
		want string
	}{
		{CopyNoOp, "noop"},
		{CopyApplied, "applied"},
		{CopyRemovedDestination, "removed_destination"},
		{CopyRefusedExists, "refused_exists"},
	} {
		if !tc.s.Valid() || tc.s.String() != tc.want {
			t.Fatalf("CopyStatus(%d) = (%q, %v)", tc.s, tc.s.String(), tc.s.Valid())
		}
	}
	if bad := CopyStatus(99); bad.Valid() || bad.String() != "CopyStatus(99)" {
		t.Fatalf("CopyStatus(99) = (%q, %v)", bad.String(), bad.Valid())
	}

	id1 := deterministicID(t, object.SHA1, 10)
	id2 := deterministicID(t, object.SHA1, 20)
	id3 := deterministicID(t, object.SHA1, 30)
	id4 := deterministicID(t, object.SHA1, 40)

	// Add empty without AllowEmpty on absent note is a clean non-dirty no-op.
	changed, removed, err := nt.Add(ctx, id1, nil, AddOptions{})
	if err != nil || changed || removed {
		t.Fatalf("Add(empty absent) = (%v, %v, %v)", changed, removed, err)
	}

	// Add non-empty, refuse overwrite without Force, allow overwrite with Force.
	changed, removed, err = nt.Add(ctx, id1, []byte("  uncleaned raw\n"), AddOptions{})
	if err != nil || !changed || removed {
		t.Fatalf("Add(id1) = (%v, %v, %v)", changed, removed, err)
	}
	if _, _, err := nt.Add(ctx, id1, []byte("other\n"), AddOptions{}); !errors.Is(err, ErrNoteExists) {
		t.Fatalf("Add(duplicate no force) = %v, want ErrNoteExists", err)
	}
	// Append preserves existing uncleaned bytes without re-cleaning!
	changed, removed, err = nt.Append(ctx, id1, []byte("tail\n"), DefaultAppendOptions())
	if err != nil || !changed || removed {
		t.Fatalf("Append(id1) = (%v, %v, %v)", changed, removed, err)
	}
	b1, ok, err := nt.GetBytes(ctx, id1)
	if err != nil || !ok || string(b1) != "  uncleaned raw\n\ntail\n" {
		t.Fatalf("GetBytes(id1 after Append) = %q", string(b1))
	}

	// Add empty WITH AllowEmpty stores 0-byte empty blob (distinct from absence!).
	changed, removed, err = nt.Add(ctx, id2, nil, AddOptions{AllowEmpty: true})
	if err != nil || !changed || removed {
		t.Fatalf("Add(AllowEmpty) = (%v, %v, %v)", changed, removed, err)
	}
	emptyBlob, ok, err := nt.Get(ctx, id2)
	if err != nil || !ok || emptyBlob.ID() != object.SHA1.EmptyBlobID() {
		t.Fatalf("Get(id2 empty) = (%v, %v, %v)", emptyBlob, ok, err)
	}

	// Add empty WITHOUT AllowEmpty removes existing note!
	changed, removed, err = nt.Add(ctx, id2, nil, AddOptions{Force: true, AllowEmpty: false})
	if err != nil || !changed || !removed {
		t.Fatalf("Add(empty remove) = (%v, %v, %v)", changed, removed, err)
	}
	if _, ok, _ := nt.Get(ctx, id2); ok {
		t.Fatal("expected id2 to be removed")
	}

	// Single Copy error precedence: destination occupied checked BEFORE missing source!
	if err := nt.Copy(ctx, id3, id1, false); !errors.Is(err, ErrNoteExists) {
		t.Fatalf("Copy(missing->occupied no force) = %v, want ErrNoteExists", err)
	}
	if err := nt.Copy(ctx, id3, id1, true); !errors.Is(err, ErrNoteNotFound) {
		t.Fatalf("Copy(missing->occupied force) = %v, want ErrNoteNotFound", err)
	}
	if err := nt.Copy(ctx, id1, id2, false); err != nil {
		t.Fatalf("Copy(id1->id2): %v", err)
	}

	// CopyBatch: structured per-pair outcomes without aborting on occupied destination,
	// missing->missing NoOp, and force missing->occupied removal!
	outcomes, dirty, err := nt.CopyBatch(ctx, []CopyPair{
		{From: id1, To: id2}, // refused (occupied, force=false)
		{From: id1, To: id3}, // applied
		{From: id4, To: id4}, // missing->missing NoOp
	}, false)
	if err != nil || !dirty || len(outcomes) != 3 {
		t.Fatalf("CopyBatch(no force) = (%v, %v, %v)", outcomes, dirty, err)
	}
	if outcomes[0].Status != CopyRefusedExists || outcomes[1].Status != CopyApplied || outcomes[2].Status != CopyNoOp {
		t.Fatalf("unexpected CopyBatch statuses: %+v", outcomes)
	}

	outcomesF, dirtyF, err := nt.CopyBatch(ctx, []CopyPair{
		{From: id4, To: id3}, // missing->occupied with force=true removes id3!
	}, true)
	if err != nil || !dirtyF || outcomesF[0].Status != CopyRemovedDestination {
		t.Fatalf("CopyBatch(force remove) = (%v, %v, %v)", outcomesF, dirtyF, err)
	}
	if _, ok, _ := nt.Get(ctx, id3); ok {
		t.Fatal("expected id3 removed by force CopyBatch from missing source")
	}

	// Rewrite:
	// 1. Both source and destination missing -> clean no-op, dirty == false!
	rwDirty, err := nt.Rewrite(ctx, []CopyPair{{From: id4, To: id3}}, CombineConcatenate)
	if err != nil || rwDirty {
		t.Fatalf("Rewrite(missing->missing) = (%v, %v), want (false, nil)", rwDirty, err)
	}
	// 2. Missing source + occupied destination under CombineConcatenate -> dirty == true, destination preserved!
	rwDirty, err = nt.Rewrite(ctx, []CopyPair{{From: id4, To: id2}}, CombineConcatenate)
	if err != nil || !rwDirty {
		t.Fatalf("Rewrite(missing->occupied concatenate) = (%v, %v), want (true, nil)", rwDirty, err)
	}
	if _, ok, _ := nt.Get(ctx, id2); !ok {
		t.Fatal("Rewrite(missing->occupied concatenate) unexpectedly removed destination note")
	}
	// 3. Missing source + occupied destination under CombineOverwrite -> dirty == true, destination REMOVED!
	rwDirty, err = nt.Rewrite(ctx, []CopyPair{{From: id4, To: id2}}, CombineOverwrite)
	if err != nil || !rwDirty {
		t.Fatalf("Rewrite(missing->occupied overwrite) = (%v, %v), want (true, nil)", rwDirty, err)
	}
	if _, ok, _ := nt.Get(ctx, id2); ok {
		t.Fatal("Rewrite(missing->occupied overwrite) failed to remove destination note")
	}
	// 4. Present source -> destination under CombineOverwrite restores id2.
	rwDirty, err = nt.Rewrite(ctx, []CopyPair{{From: id1, To: id2}}, CombineOverwrite)
	if err != nil || !rwDirty {
		t.Fatalf("Rewrite(id1->id2) = (%v, %v)", rwDirty, err)
	}

	// Remove with ignoreMissing=false vs true.
	if _, err := nt.Remove(ctx, id4, false); !errors.Is(err, ErrNoteNotFound) {
		t.Fatalf("Remove(missing, false) = %v, want ErrNoteNotFound", err)
	}
	if rem, err := nt.Remove(ctx, id4, true); err != nil || rem {
		t.Fatalf("Remove(missing, true) = (%v, %v)", rem, err)
	}

	// Prune: persist only id1 in store (leaving id2 absent in store).
	targetObj1 := mustBlob(t, object.SHA1, "target object 1")
	if err := store.Persist(ctx, targetObj1); err != nil {
		t.Fatal(err)
	}
	if _, err := nt.SetBytes(ctx, targetObj1.ID(), []byte("kept note\n")); err != nil {
		t.Fatal(err)
	}
	dryPruned, err := nt.Prune(ctx, store, true)
	if err != nil {
		t.Fatal(err)
	}
	wantPruned := []object.ID{id1, id2}
	object.SortIDs(wantPruned)
	if !slices.Equal(dryPruned, wantPruned) {
		t.Fatalf("Prune(dryRun) = %v, want %v", dryPruned, wantPruned)
	}
	// Dry-run must NOT mutate nt!
	if _, ok, _ := nt.Get(ctx, id1); !ok {
		t.Fatal("Prune(dryRun) mutated tree!")
	}

	realPruned, err := nt.Prune(ctx, store, false)
	if err != nil || !slices.Equal(realPruned, wantPruned) {
		t.Fatalf("Prune(real) = (%v, %v)", realPruned, err)
	}
	remaining, err := nt.List(ctx)
	if err != nil || len(remaining) != 1 || remaining[0].AnnotatedID != targetObj1.ID() {
		t.Fatalf("remaining after Prune = %v, err=%v", remaining, err)
	}

	// Persist writes all new blobs & trees to store so reopening from store works!
	persistedRoot, err := nt.Persist(ctx, store)
	if err != nil {
		t.Fatalf("Persist: %v", err)
	}
	loadedRootObj, err := store.Object(ctx, persistedRoot.ID())
	if err != nil {
		t.Fatalf("store.Object(persistedRoot): %v", err)
	}
	roundTripped, err := Open(ctx, object.SHA1, loadedRootObj.(object.Tree))
	if err != nil {
		t.Fatal(err)
	}
	rtBytes, ok, err := roundTripped.GetBytes(ctx, targetObj1.ID())
	if err != nil || !ok || string(rtBytes) != "kept note\n" {
		t.Fatalf("roundTripped GetBytes = (%q, %v, %v)", string(rtBytes), ok, err)
	}
}

func TestNilZeroReceiverNonNoteEntryAndErrorRollback(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-nonnotes", "REQ-notes-subtree-reuse")

	ctx := context.Background()
	id := deterministicID(t, object.SHA1, 42)
	blob := mustBlob(t, object.SHA1, "payload\n")
	nnEntry := mustEntry(t, "file.txt", object.ModeRegular, blob)
	store := newMemObjectStore(object.SHA1)

	// 1. Nil and zero-value (&Tree{}) receivers never panic and reject with ErrInvalidID!
	var nilTree *Tree
	if nilTree.Format() != object.FormatUnset || nilTree.Clone() != nil {
		t.Fatal("nil Tree Format/Clone mismatch")
	}
	zeroTree := &Tree{}
	if zeroTree.Format() != object.FormatUnset || zeroTree.Clone() == nil {
		t.Fatal("zero Tree Format/Clone mismatch")
	}
	for _, bad := range []*Tree{nilTree, zeroTree, zeroTree.Clone()} {
		if _, _, err := bad.Get(ctx, id); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("Get(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, _, err := bad.GetBytes(ctx, id); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("GetBytes(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, err := bad.List(ctx); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("List(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, err := bad.NonNotes(ctx); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("NonNotes(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, _, err := bad.NonNoteEntry(ctx, "file.txt"); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("NonNoteEntry(bad receiver) = %v, want ErrInvalidID", err)
		}
		if err := bad.Set(ctx, id, blob, CombineOverwrite); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("Set(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, err := bad.SetBytes(ctx, id, []byte("x")); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("SetBytes(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, _, err := bad.Add(ctx, id, []byte("x"), AddOptions{}); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("Add(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, _, err := bad.Append(ctx, id, []byte("x"), DefaultAppendOptions()); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("Append(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, err := bad.Remove(ctx, id, true); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("Remove(bad receiver) = %v, want ErrInvalidID", err)
		}
		if err := bad.Copy(ctx, id, id, true); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("Copy(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, _, err := bad.CopyBatch(ctx, []CopyPair{{From: id, To: id}}, true); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("CopyBatch(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, err := bad.Rewrite(ctx, []CopyPair{{From: id, To: id}}, nil); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("Rewrite(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, err := bad.Prune(ctx, store, true); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("Prune(bad receiver) = %v, want ErrInvalidID", err)
		}
		if err := bad.PutNonNote(ctx, "file.txt", nnEntry); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("PutNonNote(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, err := bad.RemoveNonNote(ctx, "file.txt"); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("RemoveNonNote(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, err := bad.Build(ctx); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("Build(bad receiver) = %v, want ErrInvalidID", err)
		}
		if _, err := bad.Persist(ctx, store); !errors.Is(err, object.ErrInvalidID) {
			t.Fatalf("Persist(bad receiver) = %v, want ErrInvalidID", err)
		}
	}
	if _, err := Merge(ctx, object.SHA1, zeroTree, nil, nil, DefaultMergeOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("Merge(zeroTree) = %v, want ErrInvalidID", err)
	}

	// 2. NonNoteEntry is completely lazy-state-independent across unloaded 2/38
	// fanout buckets AND nested ModeDir non-notes!
	lazyFiles := map[string]object.Entry{
		"ab/" + idWithBytePrefix(t, object.SHA1, []byte{0xab, 0x11}, 0x11).String()[2:]: mustEntry(t, "x", object.ModeRegular, blob),
		"ab/README.txt":      mustEntry(t, "README.txt", object.ModeRegular, mustBlob(t, object.SHA1, "inside ab\n")),
		"docs/sub/guide.txt": mustEntry(t, "guide.txt", object.ModeRegular, mustBlob(t, object.SHA1, "nested guide\n")),
		"docs/sub/keep.txt":  mustEntry(t, "keep.txt", object.ModeRegular, mustBlob(t, object.SHA1, "keep\n")),
	}
	lazyRoot := mustBuildPathTree(t, object.SHA1, lazyFiles)
	ntLazy, err := Open(ctx, object.SHA1, lazyRoot)
	if err != nil {
		t.Fatal(err)
	}
	// Query BEFORE List() unpacks "ab/"!
	// "ab" itself is a 2-hex fanout directory, NOT a non-note directory, so
	// NonNoteEntry(ctx, "ab") MUST return (nil, false, nil)!
	if gotFanoutDir, ok, err := ntLazy.NonNoteEntry(ctx, "ab"); err != nil || ok || gotFanoutDir != nil {
		t.Fatalf("NonNoteEntry(fanout dir ab) = (%v, %v, %v), want (nil, false, nil)", gotFanoutDir, ok, err)
	}
	eBefore, ok, err := ntLazy.NonNoteEntry(ctx, "ab/README.txt")
	if err != nil || !ok || eBefore.TargetID() != mustBlob(t, object.SHA1, "inside ab\n").ID() {
		t.Fatalf("NonNoteEntry(ab/README.txt before List) = (%v, %v, %v)", eBefore, ok, err)
	}
	// Putting a ModeDir at a 2-hex fanout prefix containing a regular hex note
	// filename is rejected as invalid rather than smuggling a note into nonNotes!
	smuggledNoteSub := mustBuildPathTree(t, object.SHA1, map[string]object.Entry{
		idWithBytePrefix(t, object.SHA1, []byte{0xab, 0x99}, 0x99).String()[2:]: mustEntry(t, "x", object.ModeRegular, blob),
	})
	if err := ntLazy.PutNonNote(ctx, "ab", mustEntry(t, "ab", object.ModeDir, smuggledNoteSub)); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("PutNonNote(fanout dir with hex note) = %v, want object.ErrInvalidObject", err)
	}
	// Putting an uppercase fanout-prefix ModeDir ("AB/cd") after a lowercase
	// regular file ("ab") expands canonical ancestors ("ab") so Build succeeds!
	ntMixedAnc, err := New(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if err := ntMixedAnc.PutNonNote(ctx, "ab", mustEntry(t, "ab", object.ModeRegular, blob)); err != nil {
		t.Fatalf("PutNonNote(ab file): %v", err)
	}
	metaBlob := mustBlob(t, object.SHA1, "meta\n")
	subCD := mustBuildPathTree(t, object.SHA1, map[string]object.Entry{
		"meta.txt": mustEntry(t, "meta.txt", object.ModeRegular, metaBlob),
	})
	if err := ntMixedAnc.PutNonNote(ctx, "AB/cd", mustEntry(t, "cd", object.ModeDir, subCD)); err != nil {
		t.Fatalf("PutNonNote(AB/cd dir): %v", err)
	}
	mixedAncBuilt, err := ntMixedAnc.Build(ctx)
	if err != nil {
		t.Fatalf("Build(after PutNonNote ab file -> AB/cd dir): %v", err)
	}
	mixedAncPaths := make(map[string]object.Entry)
	collectTreePathsRecursive(t, mixedAncBuilt.Root, "", mixedAncPaths)
	if gotMeta, ok := mixedAncPaths["ab/cd/meta.txt"]; !ok || gotMeta.TargetID() != metaBlob.ID() {
		t.Fatalf("expected ab/cd/meta.txt in built tree, got %v", mixedAncPaths)
	}
	nestedBefore, ok, err := ntLazy.NonNoteEntry(ctx, "docs/sub/guide.txt")
	if err != nil || !ok || nestedBefore.TargetID() != mustBlob(t, object.SHA1, "nested guide\n").ID() {
		t.Fatalf("NonNoteEntry(docs/sub/guide.txt opaque) = (%v, %v, %v)", nestedBefore, ok, err)
	}
	dirBefore, ok, err := ntLazy.NonNoteEntry(ctx, "docs/sub")
	if err != nil || !ok || dirBefore.Mode() != object.ModeDir {
		t.Fatalf("NonNoteEntry(docs/sub opaque) = (%v, %v, %v)", dirBefore, ok, err)
	}
	// Expand "docs/sub" by updating "docs/sub/guide.txt", then verify NonNoteEntry("docs/sub") still synthesizes ModeDir!
	if err := ntLazy.PutNonNote(ctx, "docs/sub/guide.txt", mustEntry(t, "guide.txt", object.ModeRegular, mustBlob(t, object.SHA1, "updated guide\n"))); err != nil {
		t.Fatal(err)
	}
	dirAfter, ok, err := ntLazy.NonNoteEntry(ctx, "docs/sub")
	if err != nil || !ok || dirAfter.Mode() != object.ModeDir {
		t.Fatalf("NonNoteEntry(docs/sub expanded) = (%v, %v, %v)", dirAfter, ok, err)
	}
	if _, ok, err := ntLazy.NonNoteEntry(ctx, "docs/sub/missing.txt"); err != nil || ok {
		t.Fatalf("NonNoteEntry(missing) = (%v, %v)", ok, err)
	}

	// 3. Atomic rollback on mid-operation errors (unreadable duplicate in lazy subtree & combine failure)!
	idGood := idWithBytePrefix(t, object.SHA1, []byte{0x00, 0x11}, 0x11)
	idBadDup := idWithBytePrefix(t, object.SHA1, []byte{0xab, 0x22}, 0x22)
	boom := errors.New("mid-subtree unpack failure")
	corruptLazyBlob, err := object.NewLazyObject(
		deterministicID(t, object.SHA1, 909),
		object.KindBlob,
		brokenContent{size: 5, err: boom},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	// Put a duplicate inside "ab/" ("22..." AND "22..." via uppercase "AB/" vs "ab/" inside "ab" -> e.g. "ab/22/<36>" + "ab/22<36>")!
	subAB := mustBuildPathTree(t, object.SHA1, map[string]object.Entry{
		"22/" + idBadDup.String()[4:]: mustEntry(t, "x", object.ModeRegular, blob),
		idBadDup.String()[2:]:         mustEntry(t, "x", object.ModeRegular, corruptLazyBlob),
	})
	rootWithCorruptBucket, err := object.NewTree(ctx, object.SHA1, []object.Entry{
		mustEntry(t, idGood.String(), object.ModeRegular, blob),
		mustEntry(t, "ab", object.ModeDir, subAB),
	})
	if err != nil {
		t.Fatal(err)
	}
	ntRollback, err := Open(ctx, object.SHA1, rootWithCorruptBucket)
	if err != nil {
		t.Fatal(err)
	}
	// Failing Get on "ab/..." MUST roll back so "ab" remains intact (subsequent Get fails with the same boom rather than ok=false!).
	if _, _, err := ntRollback.Get(ctx, idBadDup); !errors.Is(err, boom) {
		t.Fatalf("first Get(corrupt bucket) = %v, want boom", err)
	}
	if _, _, err := ntRollback.Get(ctx, idBadDup); !errors.Is(err, boom) {
		t.Fatalf("second Get(corrupt bucket) = %v, want boom (tree was left half-mutated!)", err)
	}
	// Meanwhile good note is completely intact!
	if got, ok, err := ntRollback.GetBytes(ctx, idGood); err != nil || !ok || string(got) != "payload\n" {
		t.Fatalf("GetBytes(idGood after rollback) = (%q, %v, %v)", string(got), ok, err)
	}

	// Failing CombineFunc in Set MUST leave existing note intact!
	ntClean, _ := New(object.SHA1)
	_, _ = ntClean.SetBytes(ctx, idGood, []byte("original\n"))
	beforeBuild, _ := ntClean.Build(ctx)
	combErr := errors.New("combine callback boom")
	if err := ntClean.Set(ctx, idGood, blob, func(context.Context, object.Format, object.Blob, object.Blob) (object.Blob, error) {
		return nil, combErr
	}); !errors.Is(err, combErr) {
		t.Fatalf("Set(failing combine) = %v, want combErr", err)
	}
	afterBuild, _ := ntClean.Build(ctx)
	if afterBuild.Root.ID() != beforeBuild.Root.ID() {
		t.Fatal("Set(failing combine) mutated tree!")
	}
}

func TestRapidNotesBuildOpenRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-decode", "REQ-notes-layout", "REQ-notes-key-identity")

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		n := rapid.IntRange(0, 48).Draw(rt, "n")
		nt, err := New(format)
		if err != nil {
			rt.Fatal(err)
		}
		expected := make(map[object.ID][]byte, n)
		for range n {
			id := rapidNonNullID(format).Draw(rt, "id")
			payload := rapid.SliceOfN(rapid.Byte(), 0, 24).Draw(rt, "payload")
			if _, err := nt.SetBytes(ctx, id, payload); err != nil {
				rt.Fatal(err)
			}
			expected[id] = bytes.Clone(payload)
		}
		res, err := nt.Build(ctx)
		if err != nil {
			rt.Fatal(err)
		}
		if res.Empty != (len(expected) == 0) {
			rt.Fatalf("Empty = %v, len(expected) = %d", res.Empty, len(expected))
		}
		reopened, err := Open(ctx, format, res.Root)
		if err != nil {
			rt.Fatal(err)
		}
		listed, err := reopened.List(ctx)
		if err != nil {
			rt.Fatal(err)
		}
		if len(listed) != len(expected) {
			rt.Fatalf("len(listed) = %d, want %d", len(listed), len(expected))
		}
		for i, e := range listed {
			if i > 0 && object.CompareID(listed[i-1].AnnotatedID, e.AnnotatedID) >= 0 {
				rt.Fatalf("List not strictly sorted at %d: %s >= %s", i, listed[i-1].AnnotatedID, e.AnnotatedID)
			}
			got, ok, err := reopened.GetBytes(ctx, e.AnnotatedID)
			if err != nil || !ok || !bytes.Equal(got, expected[e.AnnotatedID]) {
				rt.Fatalf("GetBytes(%s) = (%q, %v, %v), want %q", e.AnnotatedID, got, ok, err, expected[e.AnnotatedID])
			}
		}
	})
}

func TestNonNotePrefixSearchAndMixedCaseOpenBuildRegression(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-decode", "REQ-notes-nonnotes", "REQ-notes-subtree-reuse")

	ctx := context.Background()

	// 1. Direct hasNonNoteAtOrUnder checks with ASCII characters < '/' ('!', '-', '.').
	nt, err := New(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	blob := mustBlob(t, object.SHA1, "x\n")
	for _, p := range []string{"aa!bang", "aa-dash", "aa.txt"} {
		e, err := object.NewEntry(p, object.ModeRegular, blob)
		if err != nil {
			t.Fatal(err)
		}
		if err := nt.PutNonNote(ctx, p, e); err != nil {
			t.Fatal(err)
		}
	}
	if nt.hasNonNoteAtOrUnder("aa") {
		t.Fatalf("hasNonNoteAtOrUnder(\"aa\") = true with only sibling files < '/', want false")
	}
	subEntry, err := object.NewEntry("README.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	if err := nt.PutNonNote(ctx, "aa/README.txt", subEntry); err != nil {
		t.Fatal(err)
	}
	if !nt.hasNonNoteAtOrUnder("aa") {
		t.Fatalf("hasNonNoteAtOrUnder(\"aa\") = false when both \"aa.txt\" and \"aa/README.txt\" exist, want true")
	}

	// 2. Valid Git notes root tree with mixed-case duplicate directories + sibling
	// "aa.txt" (< "aa/") + lowercase "aa/" note directory must Open and Build cleanly.
	noteID := idWithBytePrefix(t, object.SHA1, []byte{0xaa}, 0x11)
	noteBlob := mustBlob(t, object.SHA1, "note under aa\n")
	readmeBlob := mustBlob(t, object.SHA1, "readme\n")
	otherBlob := mustBlob(t, object.SHA1, "other\n")
	siblingBlob := mustBlob(t, object.SHA1, "sibling\n")

	dirAA, err := object.NewTree(ctx, object.SHA1, []object.Entry{
		mustEntry(t, "README.txt", object.ModeRegular, readmeBlob),
	})
	if err != nil {
		t.Fatal(err)
	}
	dirAa, err := object.NewTree(ctx, object.SHA1, []object.Entry{
		mustEntry(t, "other.txt", object.ModeRegular, otherBlob),
	})
	if err != nil {
		t.Fatal(err)
	}
	diraa, err := object.NewTree(ctx, object.SHA1, []object.Entry{
		mustEntry(t, noteID.String()[2:], object.ModeRegular, noteBlob),
	})
	if err != nil {
		t.Fatal(err)
	}
	root, err := object.NewTree(ctx, object.SHA1, []object.Entry{
		mustEntry(t, "AA", object.ModeDir, dirAA),
		mustEntry(t, "Aa", object.ModeDir, dirAa),
		mustEntry(t, "aa.txt", object.ModeRegular, siblingBlob),
		mustEntry(t, "aa", object.ModeDir, diraa),
	})
	if err != nil {
		t.Fatal(err)
	}

	opened, err := Open(ctx, object.SHA1, root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	opened.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return 1 }))
	built, err := opened.Build(ctx)
	if err != nil {
		t.Fatalf("Build after Open: %v", err)
	}

	reopened, err := Open(ctx, object.SHA1, built.Root)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	gotNote, ok, err := reopened.GetBytes(ctx, noteID)
	if err != nil || !ok || string(gotNote) != "note under aa\n" {
		t.Fatalf("note = (%q, %v, %v), want (%q, true, nil)", string(gotNote), ok, err, "note under aa\n")
	}
	nns, err := reopened.NonNotes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotPaths := make([]string, len(nns))
	for i, nn := range nns {
		gotPaths[i] = nn.Path
	}
	wantPaths := []string{"aa.txt", "aa/README.txt", "aa/other.txt"}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("non-note paths = %v, want %v", gotPaths, wantPaths)
	}
}
