//go:build gitgo_oracle

package notes

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func loadOracleTreeIntoMem(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format, treeHex string) (*memObjectStore, object.Tree) {
	t.Helper()
	store := newMemObjectStore(format)
	treeID, err := object.ParseID(format, treeHex)
	if err != nil {
		t.Fatalf("ParseID(%s): %v", treeHex, err)
	}
	loadOracleObjectGraph(t, ctx, h, repoDir, format, store, treeID, object.KindTree)
	obj, err := store.Object(ctx, treeID)
	if err != nil {
		t.Fatalf("store.Object(%s): %v", treeID, err)
	}
	return store, obj.(object.Tree)
}

func loadOracleObjectGraph(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format, store *memObjectStore, id object.ID, kind object.Kind) {
	t.Helper()
	if ok, _ := store.Has(ctx, id); ok {
		return
	}
	raw := h.Run(ctx, repoDir, "cat-file", kind.String(), id.String())
	if kind == object.KindTree {
		cur := object.NewTreeCursor(format, raw)
		for cur.Next() {
			mode, _, err := cur.Mode()
			if err != nil {
				t.Fatal(err)
			}
			if childKind, ok := mode.TargetKind(); ok {
				loadOracleObjectGraph(t, ctx, h, repoDir, format, store, cur.ID(), childKind)
			}
		}
		if err := cur.Err(); err != nil {
			t.Fatal(err)
		}
	}
	lazy, err := object.NewLazyObject(id, kind, object.NewBytesContent(raw), store)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, lazy); err != nil {
		t.Fatal(err)
	}
}

func writeLooseObjectToGitRepo(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, obj object.Object, written map[object.ID]struct{}) {
	t.Helper()
	id := obj.ID()
	if _, done := written[id]; done {
		return
	}
	written[id] = struct{}{}

	if obj.Kind() == object.KindTree {
		tr, ok := obj.(object.Tree)
		if !ok {
			t.Fatalf("tree object %s does not implement object.Tree", id)
		}
		entries, err := tr.Entries(ctx)
		if err != nil {
			t.Fatalf("Entries(%s): %v", id, err)
		}
		for _, e := range entries {
			if child, hasObj := e.Object(); hasObj && child != nil {
				writeLooseObjectToGitRepo(t, ctx, h, repoDir, child, written)
			}
		}
	}

	hexID := id.String()
	objPath := filepath.Join(repoDir, ".git", "objects", hexID[:2], hexID[2:])
	if _, err := os.Stat(objPath); err == nil {
		return
	}
	raw, err := object.ReadAll(ctx, obj)
	if err != nil {
		t.Fatalf("ReadAll(%s): %v", id, err)
	}
	gotHex := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, raw, "hash-object", "-w", "-t", obj.Kind().String(), "--stdin")))
	if gotHex != hexID {
		t.Fatalf("hash-object(%s) = %s, want %s", obj.Kind(), gotHex, hexID)
	}
}

func formatListLines(entries []Entry) string {
	lines := make([]string, len(entries))
	for i, item := range entries {
		lines[i] = item.NoteID.String() + " " + item.AnnotatedID.String()
	}
	return strings.Join(lines, "\n")
}

// verifyOracleNotesTreeInterop verifies bidirectional semantic interoperability
// between a built git-go notes Tree and a native Git notes ref or tree-ish:
//  1. Native Git reads git-go's built tree verbatim via `git notes list` and
//     validates it via `git fsck --strict --no-dangling`, yielding identical
//     (NoteID, AnnotatedID) pairs as native Git's ref.
//  2. git-go reads both its own built tree and native Git's tree via notes.Open,
//     yielding identical List() entries and identical NonNotes() entries.
func verifyOracleNotesTreeInterop(
	t *testing.T,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	format object.Format,
	label string,
	goTree *Tree,
	gitTreeish string,
) {
	t.Helper()

	built, err := goTree.Build(ctx)
	if err != nil {
		t.Fatalf("%s/%s Build: %v", format, label, err)
	}

	// Write git-go's built tree into repoDir and point refs/notes/gitgo-check at it
	// so native Git reads our exact tree bytes.
	written := make(map[object.ID]struct{})
	writeLooseObjectToGitRepo(t, ctx, h, repoDir, built.Root, written)
	checkCommit := h.RunTrimmed(ctx, repoDir, "commit-tree", built.Root.ID().String(), "-m", "gitgo-check "+label)
	h.Run(ctx, repoDir, "update-ref", "refs/notes/gitgo-check", checkCommit)

	gitTreeHex := h.RunTrimmed(ctx, repoDir, "rev-parse", gitTreeish+"^{tree}")
	oracleCommit := h.RunTrimmed(ctx, repoDir, "commit-tree", gitTreeHex, "-m", "oracle-check "+label)
	h.Run(ctx, repoDir, "update-ref", "refs/notes/oracle-check", oracleCommit)

	gitList := strings.TrimSpace(string(h.Run(ctx, repoDir, "notes", "--ref=refs/notes/oracle-check", "list")))
	gitGoCrossList := strings.TrimSpace(string(h.Run(ctx, repoDir, "notes", "--ref=refs/notes/gitgo-check", "list")))
	if gitGoCrossList != gitList {
		t.Fatalf("%s/%s native git notes list mismatch on git-go tree:\ngit-go tree -> git list:\n%s\noracle tree -> git list:\n%s",
			format, label, gitGoCrossList, gitList)
	}

	// Re-open both built.Root and native Git's tree in git-go and verify identical
	// List() and NonNotes().
	reopenedGo, err := Open(ctx, format, built.Root)
	if err != nil {
		t.Fatalf("%s/%s Open(built.Root): %v", format, label, err)
	}
	goEntries, err := reopenedGo.List(ctx)
	if err != nil {
		t.Fatalf("%s/%s reopenedGo.List: %v", format, label, err)
	}
	if got := formatListLines(goEntries); got != gitList {
		t.Fatalf("%s/%s git-go List != git notes list:\ngo:\n%s\ngit:\n%s", format, label, got, gitList)
	}

	_, oracleRoot := loadOracleTreeIntoMem(t, ctx, h, repoDir, format, gitTreeHex)
	openedOracle, err := Open(ctx, format, oracleRoot)
	if err != nil {
		t.Fatalf("%s/%s Open(oracleRoot): %v", format, label, err)
	}
	oracleEntries, err := openedOracle.List(ctx)
	if err != nil {
		t.Fatalf("%s/%s openedOracle.List: %v", format, label, err)
	}
	if !slices.Equal(goEntries, oracleEntries) {
		t.Fatalf("%s/%s List entries mismatch: go=%d oracle=%d", format, label, len(goEntries), len(oracleEntries))
	}

	goNonNotes, err := reopenedGo.NonNotes(ctx)
	if err != nil {
		t.Fatalf("%s/%s reopenedGo.NonNotes: %v", format, label, err)
	}
	oracleNonNotes, err := openedOracle.NonNotes(ctx)
	if err != nil {
		t.Fatalf("%s/%s openedOracle.NonNotes: %v", format, label, err)
	}
	if !slices.Equal(goNonNotes, oracleNonNotes) {
		t.Fatalf("%s/%s NonNotes mismatch:\ngo:     %+v\noracle: %+v", format, label, goNonNotes, oracleNonNotes)
	}

	// Validate wire object integrity of every tree/blob written by git-go.
	h.Run(ctx, repoDir, "fsck", "--strict", "--no-dangling")
}

func TestOracleNotesFanoutRebalanceMixedNonNotesMessageAndPrune(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-decode",
		"REQ-notes-duplicates",
		"REQ-notes-layout",
		"REQ-notes-fanout",
		"REQ-notes-fanout-path",
		"REQ-notes-subtree-reuse",
		"REQ-notes-nonnotes",
		"REQ-notes-message-input",
		"REQ-notes-separator",
		"REQ-notes-stripspace",
		"REQ-notes-append",
		"REQ-notes-copy-missing",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
		AuthorName:     "Probe",
		AuthorEmail:    "probe@example.test",
		AuthorDate:     "1700000000 +0000",
		CommitterName:  "Probe",
		CommitterEmail: "probe@example.test",
		CommitterDate:  "1700000000 +0000",
	}))
	tmp := t.TempDir()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		repoDir := filepath.Join(tmp, "fanout_"+format.String())
		h.Run(ctx, tmp, "init", "--object-format="+format.String(), repoDir)

		// Batch-create 300 distinct blobs via one fast-import stream and add 1, 2,
		// then 300 notes, verifying bidirectional interop at every step!
		var blobFI bytes.Buffer
		for i := 1; i <= 300; i++ {
			payload := "target #" + strconv.Itoa(i) + "\n"
			blobFI.WriteString("blob\nmark :" + strconv.Itoa(i) + "\ndata " + strconv.Itoa(len(payload)) + "\n" + payload)
		}
		for i := 1; i <= 300; i++ {
			blobFI.WriteString("get-mark :" + strconv.Itoa(i) + "\n")
		}
		marksOut := strings.Fields(string(h.RunStdin(ctx, repoDir, blobFI.Bytes(), "fast-import", "--quiet")))
		if len(marksOut) != 300 {
			t.Fatalf("expected 300 marks, got %d", len(marksOut))
		}
		targetIDs := make([]object.ID, 300)
		for i, hexID := range marksOut {
			parsed, err := object.ParseID(format, hexID)
			if err != nil {
				t.Fatal(err)
			}
			targetIDs[i] = parsed
		}

		goNotes, err := New(format)
		if err != nil {
			t.Fatal(err)
		}

		checkInterop := func(label string) {
			t.Helper()
			verifyOracleNotesTreeInterop(t, ctx, h, repoDir, format, label, goNotes, "refs/notes/commits")
		}

		// 1. Single note (flat 0/40 or 0/64).
		msg1, err := PrepareMessage(ctx, format, []MessageItem{LiteralMessage([]byte("note #1"))}, DefaultMessageOptions())
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = goNotes.Add(ctx, targetIDs[0], msg1, AddOptions{})
		if err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repoDir, "notes", "add", "-m", "note #1", targetIDs[0].String())
		checkInterop("1_note")

		// 2. Two notes (still flat) + append with custom separator.
		msg2, err := PrepareMessage(ctx, format, []MessageItem{
			LiteralMessage([]byte("\n\nnote #2  \n\n\npara 2\n")),
		}, DefaultMessageOptions())
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = goNotes.Add(ctx, targetIDs[1], msg2, AddOptions{})
		if err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repoDir, "notes", "add", "-m", "\n\nnote #2  \n\n\npara 2\n", targetIDs[1].String())
		checkInterop("2_notes")

		appMsg, err := PrepareMessage(ctx, format, []MessageItem{LiteralMessage([]byte("appended"))}, MessageOptions{
			Separator:  "---",
			Stripspace: StripspaceDefault,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = goNotes.Append(ctx, targetIDs[0], appMsg, AppendOptions{Separator: "---"})
		if err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repoDir, "notes", "append", "--separator=---", "-m", "appended", targetIDs[0].String())
		checkInterop("2_notes_append_custom_sep")

		// 3. Populate notes 3..300 via fast-import in git and SetBytes in Go,
		// then trigger a notes rewrite so both emit 2/38 (2/62) fanout trees.
		var fi bytes.Buffer
		fi.WriteString("commit refs/notes/commits\n")
		fi.WriteString("committer Probe <probe@example.test> 1700000000 +0000\n")
		fi.WriteString("data 5\nbulk\nfrom refs/notes/commits^0\n")
		for i := 2; i < 300; i++ {
			noteText := "note #" + strconv.Itoa(i+1) + "\n"
			if _, err := goNotes.SetBytes(ctx, targetIDs[i], []byte(noteText)); err != nil {
				t.Fatal(err)
			}
			fi.WriteString("M 100644 inline " + targetIDs[i].String() + "\n")
			fi.WriteString("data " + strconv.Itoa(len(noteText)) + "\n" + noteText)
		}
		fi.WriteByte('\n')
		h.RunStdin(ctx, repoDir, fi.Bytes(), "fast-import", "--quiet")

		_, _, err = goNotes.Add(ctx, targetIDs[0], []byte("rebalanced #1\n"), AddOptions{Force: true})
		if err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repoDir, "notes", "add", "-f", "-m", "rebalanced #1", targetIDs[0].String())
		checkInterop("300_notes_fanout_1")

		// Verify git-go emits fanout depth 1 (2/38 or 2/62) at 300 notes.
		built300, err := goNotes.Build(ctx)
		if err != nil {
			t.Fatal(err)
		}
		entries300, err := built300.Root.Entries(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries300 {
			if e.Mode() != object.ModeDir || len(e.Name()) != 2 {
				t.Fatalf("%s expected 2-hex fanout dir at 300 notes, got %s (%v)", format, e.Name(), e.Mode())
			}
		}

		// 4. Remove 298 notes so fanout collapses 1 -> 0.
		remArgs := []string{"notes", "remove"}
		for i := 2; i < 300; i++ {
			if _, err := goNotes.Remove(ctx, targetIDs[i], false); err != nil {
				t.Fatal(err)
			}
			remArgs = append(remArgs, targetIDs[i].String())
		}
		h.Run(ctx, repoDir, remArgs...)
		checkInterop("collapsed_fanout_0")

		// 5. git notes copy --for-rewrite when source has no note and
		// destination is occupied under concatenate vs overwrite.
		rewriteStdin := []byte(targetIDs[2].String() + " " + targetIDs[1].String() + "\n")
		if dirty, err := goNotes.Rewrite(ctx, []CopyPair{{From: targetIDs[2], To: targetIDs[1]}}, CombineConcatenate); err != nil || !dirty {
			t.Fatalf("%s Rewrite(concatenate) = (%v, %v)", format, dirty, err)
		}
		h.RunStdin(ctx, repoDir, rewriteStdin,
			"-c", "notes.rewrite.foo=true",
			"-c", "notes.rewriteRef=refs/notes/*",
			"-c", "notes.rewriteMode=concatenate",
			"notes", "copy", "--for-rewrite=foo",
		)
		checkInterop("for_rewrite_missing_src_concatenate")

		if dirty, err := goNotes.Rewrite(ctx, []CopyPair{{From: targetIDs[2], To: targetIDs[1]}}, CombineOverwrite); err != nil || !dirty {
			t.Fatalf("%s Rewrite(overwrite) = (%v, %v)", format, dirty, err)
		}
		h.RunStdin(ctx, repoDir, rewriteStdin,
			"-c", "notes.rewrite.foo=true",
			"-c", "notes.rewriteRef=refs/notes/*",
			"-c", "notes.rewriteMode=overwrite",
			"notes", "copy", "--for-rewrite=foo",
		)
		checkInterop("for_rewrite_missing_src_overwrite")

		// 6. Mixed-case hex + duplicate concatenation + non-notes + Prune,
		// plus mixed uppercase flat note + matching lowercase 2-hex subtree.
		danglingID := deterministicID(t, format, 999999)
		upperDup := strings.ToUpper(targetIDs[0].String()[:2]) + "/" + strings.ToUpper(targetIDs[0].String()[2:])
		var mixedFI bytes.Buffer
		mixedFI.WriteString("commit refs/notes/mixed\n")
		mixedFI.WriteString("committer Probe <probe@example.test> 1700000000 +0000\n")
		mixedFI.WriteString("data 6\nmixed\n")
		mixedFI.WriteString("M 100644 inline " + upperDup + "\ndata 6\nupper\n")
		mixedFI.WriteString("M 100644 inline " + targetIDs[0].String() + "\ndata 6\nlower\n")
		mixedFI.WriteString("M 100644 inline " + danglingID.String() + "\ndata 9\ndangling\n")
		mixedFI.WriteString("M 100644 inline foobar/non-note.txt\ndata 8\nnonnote\n")
		mixedFI.WriteString("M 100644 inline de/adbeef\ndata 7\nde_sub\n\n")
		h.RunStdin(ctx, repoDir, mixedFI.Bytes(), "fast-import", "--quiet")

		mixedGitTreeHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/notes/mixed^{tree}")
		memStore, mixedRoot := loadOracleTreeIntoMem(t, ctx, h, repoDir, format, mixedGitTreeHex)
		loadOracleObjectGraph(t, ctx, h, repoDir, format, memStore, targetIDs[0], object.KindBlob)

		mixedGo, err := Open(ctx, format, mixedRoot)
		if err != nil {
			t.Fatal(err)
		}
		// Verify duplicate concatenation matches `git --ref=mixed notes show`.
		gitShown := string(h.Run(ctx, repoDir, "notes", "--ref=mixed", "show", targetIDs[0].String()))
		goShown, ok, err := mixedGo.GetBytes(ctx, targetIDs[0])
		if err != nil || !ok || string(goShown) != gitShown {
			t.Fatalf("%s duplicate show go=%q git=%q", format, string(goShown), gitShown)
		}

		// Prune danglingID in both Go and git and verify semantic interop (notes + non-notes).
		pruned, err := mixedGo.Prune(ctx, memStore, false)
		if err != nil || !slices.Equal(pruned, []object.ID{danglingID}) {
			t.Fatalf("%s Prune = (%v, %v), want [%s]", format, pruned, err, danglingID)
		}
		h.Run(ctx, repoDir, "notes", "--ref=mixed", "prune")
		verifyOracleNotesTreeInterop(t, ctx, h, repoDir, format, "pruned_mixed", mixedGo, "refs/notes/mixed")

		// Verify semantic interop when an uppercase flat note ("AB...") precedes a
		// matching lowercase 2-hex subtree ("ab/") holding a duplicate note and non-note.
		var f0FI bytes.Buffer
		f0FI.WriteString("commit refs/notes/fanout0\n")
		f0FI.WriteString("committer Probe <probe@example.test> 1700000000 +0000\n")
		f0FI.WriteString("data 8\nfanout0\n")
		var editProbeID object.ID
		for nib := byte(0); nib < 16; nib++ {
			if nib == 0x0a {
				continue
			}
			id1 := idWithBytePrefix(t, format, []byte{nib << 4, 0x11}, 0x11)
			id2 := idWithBytePrefix(t, format, []byte{(nib << 4) | 1, 0x22}, 0x22)
			if nib == 0 {
				editProbeID = targetIDs[0]
			}
			f0FI.WriteString("M 100644 inline " + id1.String() + "\ndata 3\nn1\n")
			f0FI.WriteString("M 100644 inline " + id2.String() + "\ndata 3\nn2\n")
		}
		idAB := idWithBytePrefix(t, format, []byte{0xab, 0x01, 0x23}, 0x44)
		f0FI.WriteString("M 100644 inline AB" + idAB.String()[2:] + "\ndata 6\nupper\n")
		f0FI.WriteString("M 100644 inline ab/" + idAB.String()[2:] + "\ndata 6\nlower\n")
		f0FI.WriteString("M 100644 inline ab/README.txt\ndata 7\nreadme\n")
		if editProbeID.String()[:1] == "a" {
			for _, cand := range targetIDs {
				if cand.String()[:1] != "a" {
					editProbeID = cand
					break
				}
			}
		}
		f0FI.WriteByte('\n')
		h.RunStdin(ctx, repoDir, f0FI.Bytes(), "fast-import", "--quiet")

		f0InitHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/notes/fanout0^{tree}")
		_, f0InitRoot := loadOracleTreeIntoMem(t, ctx, h, repoDir, format, f0InitHex)
		f0Go, err := Open(ctx, format, f0InitRoot)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f0Go.Add(ctx, editProbeID, []byte("touched\n"), AddOptions{Force: true}); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repoDir, "notes", "--ref=fanout0", "add", "-f", "-m", "touched", editProbeID.String())
		verifyOracleNotesTreeInterop(t, ctx, h, repoDir, format, "mixed_upper_flat_and_lower_subtree", f0Go, "refs/notes/fanout0")
	}
}

func TestOracleNotesMergeAllStrategiesAndFanoutMismatch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-key-identity",
		"REQ-notes-keyed-merge",
		"REQ-notes-ours-theirs",
		"REQ-notes-concatenate",
		"REQ-notes-sort-uniq",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
		AuthorName:     "Probe",
		AuthorEmail:    "probe@example.test",
		AuthorDate:     "1700000000 +0000",
		CommitterName:  "Probe",
		CommitterEmail: "probe@example.test",
		CommitterDate:  "1700000000 +0000",
	}))
	tmp := t.TempDir()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		repoDir := filepath.Join(tmp, "merge_"+format.String())
		h.Run(ctx, tmp, "init", "--object-format="+format.String(), repoDir)

		// Create 300 target blobs in one fast-import call so local branch w has
		// fanout 1 (2/38) while base x and remote z have fanout 0 (flat)!
		var c [301]object.ID
		var cFI bytes.Buffer
		for i := 1; i <= 300; i++ {
			payload := "obj " + strconv.Itoa(i) + "\n"
			cFI.WriteString("blob\nmark :" + strconv.Itoa(i) + "\ndata " + strconv.Itoa(len(payload)) + "\n" + payload)
		}
		for i := 1; i <= 300; i++ {
			cFI.WriteString("get-mark :" + strconv.Itoa(i) + "\n")
		}
		cMarks := strings.Fields(string(h.RunStdin(ctx, repoDir, cFI.Bytes(), "fast-import", "--quiet")))
		if len(cMarks) != 300 {
			t.Fatalf("expected 300 marks, got %d", len(cMarks))
		}
		for i, hexID := range cMarks {
			id, err := object.ParseID(format, hexID)
			if err != nil {
				t.Fatal(err)
			}
			c[i+1] = id
		}

		// Base refs/notes/x: notes on c[1..8] (flat fanout 0).
		for i := 1; i <= 8; i++ {
			h.Run(ctx, repoDir, "notes", "--ref=x", "add", "-m", "base "+strconv.Itoa(i), c[i].String())
		}

		// Local refs/notes/w (branched from x, 292 extra notes -> fanout 1).
		h.Run(ctx, repoDir, "update-ref", "refs/notes/w", "refs/notes/x")
		var fiW bytes.Buffer
		fiW.WriteString("commit refs/notes/w\n")
		fiW.WriteString("committer Probe <probe@example.test> 1700000000 +0000\n")
		fiW.WriteString("data 2\nw\nfrom refs/notes/w^0\n")
		for i := 9; i <= 300; i++ {
			txt := "extra " + strconv.Itoa(i) + "\n"
			fiW.WriteString("M 100644 inline " + c[i].String() + "\ndata " + strconv.Itoa(len(txt)) + "\n" + txt)
		}
		fiW.WriteByte('\n')
		h.RunStdin(ctx, repoDir, fiW.Bytes(), "fast-import", "--quiet")

		nulLocalHex := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, []byte("z_nul\na_shared\n\x00ignored_tail\n"), "hash-object", "-w", "--stdin")))
		h.Run(ctx, repoDir, "notes", "--ref=w", "add", "-f", "-m", "local 1", c[1].String())
		h.Run(ctx, repoDir, "notes", "--ref=w", "add", "-f", "-m", "z\na", c[3].String())
		h.Run(ctx, repoDir, "notes", "--ref=w", "add", "-f", "-m", "local 4", c[4].String())
		h.Run(ctx, repoDir, "notes", "--ref=w", "remove", c[5].String())
		h.Run(ctx, repoDir, "notes", "--ref=w", "remove", c[6].String())
		h.Run(ctx, repoDir, "notes", "--ref=w", "add", "-f", "-C", nulLocalHex, c[7].String())
		h.Run(ctx, repoDir, "notes", "--ref=w", "add", "-f", "--allow-empty", "-m", "", c[8].String())

		// Remote refs/notes/z (branched from x, stays at flat fanout 0).
		h.Run(ctx, repoDir, "update-ref", "refs/notes/z", "refs/notes/x")
		nulRemoteHex := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, []byte("b_nul\na_shared\n\x00remote_ignored\n"), "hash-object", "-w", "--stdin")))
		h.Run(ctx, repoDir, "notes", "--ref=z", "add", "-f", "-m", "remote 2", c[2].String())
		h.Run(ctx, repoDir, "notes", "--ref=z", "add", "-f", "-m", "b\na", c[3].String())
		h.Run(ctx, repoDir, "notes", "--ref=z", "remove", c[4].String())
		h.Run(ctx, repoDir, "notes", "--ref=z", "add", "-f", "-m", "remote 5", c[5].String())
		h.Run(ctx, repoDir, "notes", "--ref=z", "remove", c[6].String())
		h.Run(ctx, repoDir, "notes", "--ref=z", "add", "-f", "-C", nulRemoteHex, c[7].String())
		h.Run(ctx, repoDir, "notes", "--ref=z", "add", "-f", "-m", "remote 8", c[8].String())
		h.Run(ctx, repoDir, "notes", "--ref=z", "add", "-f", "-m", "remote 9", c[9].String())

		_, baseTree := loadOracleTreeIntoMem(t, ctx, h, repoDir, format, h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/notes/x^{tree}"))
		_, oursTree := loadOracleTreeIntoMem(t, ctx, h, repoDir, format, h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/notes/w^{tree}"))
		_, theirsTree := loadOracleTreeIntoMem(t, ctx, h, repoDir, format, h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/notes/z^{tree}"))

		// Auto-resolving strategies: bidirectional semantic interop & exact note content parity!
		for _, strat := range []MergeStrategy{
			StrategyOurs,
			StrategyTheirs,
			StrategyUnion,
			StrategyCatSortUniq,
		} {
			h.Run(ctx, repoDir, "update-ref", "refs/notes/m", "refs/notes/w")
			h.Run(ctx, repoDir, "notes", "--ref=m", "merge", "-s", strat.String(), "refs/notes/z")

			goRes, err := MergeTrees(ctx, format, baseTree, oursTree, theirsTree, MergeOptions{Strategy: strat})
			if err != nil || goRes.HasConflicts() {
				t.Fatalf("%s/%s MergeTrees: conflicts=%v err=%v", format, strat, goRes.HasConflicts(), err)
			}
			verifyOracleNotesTreeInterop(t, ctx, h, repoDir, format, "merge_"+strat.String(), goRes.Tree(), "refs/notes/m")
		}

		// Manual strategy: verify partial tree interop, partial commit message
		// (FormatMergeMessage), and finalized tree interop after resolving!
		h.Run(ctx, repoDir, "update-ref", "refs/notes/m", "refs/notes/w")
		_, _, manualErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:  repoDir,
			Args: []string{"notes", "--ref=m", "merge", "-s", "manual", "refs/notes/z"},
		})
		if manualErr == nil {
			t.Fatalf("%s expected git notes merge -s manual to exit non-zero on conflict", format)
		}
		rawPartialCommit := h.Run(ctx, repoDir, "cat-file", "commit", "NOTES_MERGE_PARTIAL")
		_, rawPartialBody, _ := bytes.Cut(rawPartialCommit, []byte("\n\n"))

		goManual, err := MergeTrees(ctx, format, baseTree, oursTree, theirsTree, MergeOptions{Strategy: StrategyManual})
		if err != nil || !goManual.HasConflicts() {
			t.Fatalf("%s manual MergeTrees: conflicts=%v err=%v", format, goManual.HasConflicts(), err)
		}
		verifyOracleNotesTreeInterop(t, ctx, h, repoDir, format, "manual_partial", goManual.Tree(), "NOTES_MERGE_PARTIAL")

		manualConflicts := goManual.NoteConflicts()
		goMsg := FormatMergeMessage("refs/notes/m", "refs/notes/z", manualConflicts)
		if goMsg != string(rawPartialBody) {
			t.Fatalf("%s partial commit message mismatch:\ngo = %q\ngit= %q", format, goMsg, string(rawPartialBody))
		}

		// Resolve in both `.git/NOTES_MERGE_WORKTREE` and `goManual.Resolve`,
		// then verify bidirectional semantic interop on the finalized tree!
		wtDir := filepath.Join(repoDir, ".git", "NOTES_MERGE_WORKTREE")
		resMap := make(map[object.ID]object.Blob, len(manualConflicts))
		for i, nc := range manualConflicts {
			wtFile := filepath.Join(wtDir, nc.AnnotatedID.String())
			if i == 0 {
				if err := os.Remove(wtFile); err != nil {
					t.Fatal(err)
				}
				resMap[nc.AnnotatedID] = nil
			} else {
				resolvedBytes := []byte("manual resolution for " + nc.AnnotatedID.String() + "\n")
				if err := os.WriteFile(wtFile, resolvedBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				b, err := object.NewBlob(ctx, format, object.NewBytesContent(resolvedBytes))
				if err != nil {
					t.Fatal(err)
				}
				resMap[nc.AnnotatedID] = b
			}
		}
		h.Run(ctx, repoDir, "notes", "--ref=m", "merge", "--commit")

		goResolvedTree, err := goManual.Resolve(ctx, MergeResolutions{Notes: resMap})
		if err != nil {
			t.Fatalf("%s Resolve: %v", format, err)
		}
		verifyOracleNotesTreeInterop(t, ctx, h, repoDir, format, "manual_finalized", goResolvedTree, "refs/notes/m")
	}
}
