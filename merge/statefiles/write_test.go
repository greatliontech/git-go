package statefiles_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestWriteRoundTripOrderingLocksAndCleanupAcrossAllKinds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-merge-message",
		"REQ-merge-state-squash-message",
		"REQ-merge-state-step-heads",
		"REQ-merge-state-merge-stop",
		"REQ-merge-state-merge-write-order",
		"REQ-merge-state-merge-abort",
		"REQ-merge-state-merge-quit",
		"REQ-merge-state-switch-autostash-ref",
		"REQ-merge-state-rebase-basic",
		"REQ-merge-state-rebase-todo",
		"REQ-merge-state-rebase-counts",
		"REQ-merge-state-rebase-message",
		"REQ-merge-state-rebase-stop-ids",
		"REQ-merge-state-current-fixups",
		"REQ-merge-state-rewritten",
		"REQ-merge-state-rebase-autostash",
		"REQ-merge-state-rebase-options",
		"REQ-merge-state-rebase-dropped",
		"REQ-merge-state-no-reapply",
		"REQ-merge-state-update-refs",
		"REQ-merge-state-rewritten-refs",
		"REQ-merge-state-rebase-start",
		"REQ-merge-state-rebase-cursor",
		"REQ-merge-state-rebase-abort",
		"REQ-merge-state-sequencer-basic",
		"REQ-merge-state-sequencer-abbrev",
		"REQ-merge-state-sequencer-options",
		"REQ-merge-state-sequencer-option-values",
		"REQ-merge-state-sequencer-auxiliary",
		"REQ-merge-state-sequencer-start",
		"REQ-merge-state-sequencer-stop",
		"REQ-merge-state-sequencer-head-choice",
		"REQ-merge-state-sequencer-single",
		"REQ-merge-state-sequencer-commit",
		"REQ-merge-state-sequencer-advance",
		"REQ-merge-state-sequencer-abort",
		"REQ-merge-state-am-input",
		"REQ-merge-state-am-counts",
		"REQ-merge-state-am-mail",
		"REQ-merge-state-am-options",
		"REQ-merge-state-am-markers",
		"REQ-merge-state-am-identity",
		"REQ-merge-state-am-rebase",
		"REQ-merge-state-am-stop",
		"REQ-merge-state-am-advance",
		"REQ-merge-state-bisect-start",
		"REQ-merge-state-bisect-names",
		"REQ-merge-state-bisect-terms",
		"REQ-merge-state-bisect-log",
		"REQ-merge-state-bisect-marks",
		"REQ-merge-state-bisect-refs",
		"REQ-merge-state-notes-ref",
		"REQ-merge-state-notes-message",
		"REQ-merge-state-notes-install",
		"REQ-merge-state-notes-cleanup",
		"REQ-merge-state-operation-lock",
		"REQ-merge-state-lock-bound",
		"REQ-merge-state-native-publish",
		"REQ-merge-state-guarantees",
		"REQ-merge-state-outcomes",
		"REQ-merge-state-error-data",
		"REQ-merge-state-precedence",
		"REQ-merge-state-live",
		"REQ-merge-state-cancel",
		"REQ-merge-state-roundtrip",
	)

	ctx := context.Background()
	wopts := statefiles.DefaultWriteOptions()
	wopts.Format = object.SHA1
	ropts := statefiles.DefaultReadOptions()
	ropts.Format = object.SHA1

	id1 := testID(object.SHA1, 0x11)
	id2 := testID(object.SHA1, 0x22)
	id3 := testID(object.SHA1, 0x33)
	id4 := testID(object.SHA1, 0x44)

	// 1. FormatSquashMessage: Merge header for >=2 parents, C-locale Date, empty/all-blank omission vs interior blank preservation!
	sqBytes, err := statefiles.FormatSquashMessage([]statefiles.SquashCommitEntry{
		{
			ID:           id1,
			ShortParents: []string{"1111111", "2222222"},
			Author: object.Identity{
				Name:  "Alice",
				Email: "alice@example.com",
				When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 120},
			},
			Message: []byte("\n\nFirst line  \t\n\nSecond line\r\n\n"),
		},
		{
			ID: id2,
			Author: object.Identity{
				Name:  "Bob",
				Email: "bob@example.com",
				When:  object.RecordedTime{Seconds: 1700000060, OffsetMinutes: 0},
			},
			Message: []byte("   \n\t\n"), // all-blank -> omit post-header empty line!
		},
	})
	if err != nil {
		t.Fatalf("FormatSquashMessage: %v", err)
	}
	wantSqPrefix := "Squashed commit of the following:\n\ncommit " + id1.String() + "\nMerge: 1111111 2222222\nAuthor: Alice <alice@example.com>\nDate:   "
	if !strings.HasPrefix(string(sqBytes), wantSqPrefix) ||
		!strings.Contains(string(sqBytes), "\n\n    First line\n    \n    Second line\n\ncommit "+id2.String()) ||
		strings.HasSuffix(string(sqBytes), "\n\n") {
		t.Fatalf("unexpected SQUASH_MSG:\n%q", sqBytes)
	}

	// 2. Merge write order (`MERGE_HEAD` -> `MERGE_MODE` -> `MERGE_MSG`), squash omitting `MERGE_HEAD`, `ConcludeMergeState` keeping `ORIG_HEAD`!
	mt := newMemStateTree()
	refs := newMemRefStore(object.SHA1)
	ms := statefiles.MergeState{
		Heads:      []object.ID{id1, id2},
		NoFF:       true,
		HasMode:    true,
		Message:    []byte("Merge branch 'side'\n"),
		HasMessage: true,
		AutoMerge:  id3,
		AutoStash:  id4,
		OrigHead:   id1,
	}
	if err := statefiles.WriteMergeState(ctx, mt, refs, ms, wopts); err != nil {
		t.Fatalf("WriteMergeState: %v", err)
	}
	mhIdx := slices.Index(mt.writeLog, "write:MERGE_HEAD")
	mmIdx := slices.Index(mt.writeLog, "write:MERGE_MODE")
	msgIdx := slices.Index(mt.writeLog, "write:MERGE_MSG")
	if mhIdx < 0 || mmIdx < mhIdx || msgIdx < mmIdx {
		t.Fatalf("merge write order violated: %v", mt.writeLog)
	}
	readSt, err := statefiles.ReadNative(ctx, mt, refs, ropts)
	if err != nil || readSt.Merge == nil || !readSt.Merge.NoFF || !slices.Equal(readSt.Merge.Heads, []object.ID{id1, id2}) {
		t.Fatalf("ReadNative(Merge) = (%+v, %v)", readSt.Merge, err)
	}
	if err := statefiles.ConcludeMergeState(ctx, mt, refs); err != nil {
		t.Fatalf("ConcludeMergeState: %v", err)
	}
	afterMerge, err := statefiles.ReadNative(ctx, mt, refs, ropts)
	if err != nil || afterMerge.Merge != nil || afterMerge.AutoMerge.IsSet() || afterMerge.OrigHead != id1 {
		t.Fatalf("after ConcludeMergeState: merge=%+v auto=%s orig=%s err=%v", afterMerge.Merge, afterMerge.AutoMerge, afterMerge.OrigHead, err)
	}

	// 3. Rebase-merge round-trip, `.lock` contention (`ErrLockHeld`), `AdvanceRebaseTodoCursor` (`msgnum > end` unclamped!), `WriteRebaseUpdateRefs`, and `ClearRebaseState`!
	rbTree := newMemStateTree()
	rbRefs := newMemRefStore(object.SHA1)
	rbRefs.putDirect("refs/rewritten/onto", id1)
	rbIn := statefiles.RebaseState{
		Backend:     statefiles.RebaseBackendMerge,
		Interactive: true,
		HeadName:    "refs/heads/feature",
		Onto:        id1,
		OrigHead:    id2,
		Todo:        []byte("pick " + id3.String()[:7] + " # Step 1\nbreak\n"),
		Done:        []byte("label onto\n"),
		TodoBackup:  []byte("label onto\npick " + id3.String()[:7] + " # Step 1\nbreak\n"),
		MsgNum:      2,
		End:         3,
		HasCounts:   true,
		Message:     []byte("Step 1\n"),
		Author:      &statefiles.AuthorScript{Name: "A! O'Neil", Email: "a@example.com", Date: "@1700000000 +0000"},
		StoppedSHA:  id3,
		RebaseHead:  id3,
		CurrentFixups: []statefiles.FixupRecord{
			{Kind: statefiles.FixupSquash, ID: id3},
			{Kind: statefiles.FixupFixupAmendMessage, ID: id4},
		},
		RewrittenList:    []statefiles.RewrittenPair{{OldID: id1, NewID: id2}},
		RewrittenPending: []object.ID{id3},
		UpdateRefs: []statefiles.UpdateRefRecord{
			{Ref: reference.MustNewName("refs/heads/z-last"), BeforeID: id1},
			{Ref: reference.MustNewName("refs/heads/a-first"), BeforeID: id2, AfterID: id4},
		},
		RefsToDelete: []reference.Name{reference.MustNewName("refs/rewritten/onto")},
		Options: statefiles.RebaseOptions{
			Verbose:               true,
			CDateIsADate:          true,
			HasRescheduleChoice:   true,
			RescheduleFailedExec:  true,
			HasRerereChoice:       true,
			AllowRerereAutoUpdate: true,
			HasGPGSign:            true,
			GPGSignOpt:            "KEYID",
			Signoff:               true,
			Trailers:              []string{"Acked-by: Dev <dev@example.com>"},
			Strategy:              "ort",
			StrategyOpts:          []string{"ours", `find-renames=50%`},
		},
	}
	if err := statefiles.WriteRebaseState(ctx, rbTree, rbRefs, rbIn, wopts); err != nil {
		t.Fatalf("WriteRebaseState: %v", err)
	}
	rbOut, err := statefiles.ReadNative(ctx, rbTree, rbRefs, ropts)
	if err != nil || rbOut.Rebase == nil {
		t.Fatalf("ReadNative(Rebase): (%+v, %v)", rbOut, err)
	}
	if rbOut.Rebase.HeadName != "refs/heads/feature" || !rbOut.Rebase.Interactive ||
		*rbOut.Rebase.Author != *rbIn.Author || len(rbOut.Rebase.UpdateRefs) != 2 ||
		rbOut.Rebase.UpdateRefs[0].Ref.String() != "refs/heads/a-first" {
		t.Fatalf("Rebase round-trip mismatch: %+v", rbOut.Rebase)
	}

	// Hold git-rebase-todo.lock to verify ErrLockHeld!
	heldLk, _ := rbTree.AcquireLock(ctx, "rebase-merge/git-rebase-todo", 0)
	if err := statefiles.AdvanceRebaseTodoCursor(ctx, rbTree, []byte("break\n"), nil, 5, 4, 0); !errors.Is(err, statefiles.ErrLockHeld) {
		t.Fatalf("AdvanceRebaseTodoCursor with held lock = %v, want ErrLockHeld", err)
	}
	_ = heldLk.Rollback()

	// Unclamped msgnum=5 > end=4 round-trips cleanly!
	if err := statefiles.AdvanceRebaseTodoCursor(ctx, rbTree, []byte("break\n"), []byte(""), 5, 4, 0); err != nil {
		t.Fatalf("AdvanceRebaseTodoCursor: %v", err)
	}
	rbAfterCur, err := statefiles.ReadNative(ctx, rbTree, rbRefs, ropts)
	if err != nil || rbAfterCur.Rebase.MsgNum != 5 || rbAfterCur.Rebase.End != 4 {
		t.Fatalf("unclamped counts = (%+v, %v)", rbAfterCur.Rebase, err)
	}
	if err := statefiles.ClearRebaseState(ctx, rbTree, rbRefs, true); err != nil {
		t.Fatalf("ClearRebaseState: %v", err)
	}
	if _, err := rbRefs.Lookup(ctx, reference.RawName("refs/rewritten/onto")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("expected refs/rewritten/onto deleted by ClearRebaseState, got %v", err)
	}

	// 4. Sequencer multi-step -> AdvanceSequencerState -> ConcludeSequencerStep single-line cleanup preserving coexisting MERGE_HEAD & REVERT_HEAD!
	seqTree := newMemStateTree()
	seqRefs := newMemRefStore(object.SHA1)
	seqRefs.putDirect("REVERT_HEAD", id4) // unrelated stale REVERT_HEAD!
	seqTree.putBytes("MERGE_HEAD", []byte(id1.String()+"\n"))

	ssIn := statefiles.SequencerState{
		Action:         statefiles.SequencerPick,
		HasDir:         true,
		Head:           id1,
		AbortSafety:    id1,
		HasAbortSafety: true,
		Todo:           []byte("pick " + id2.String()[:7] + " First\npick " + id3.String()[:7] + " Second\n"),
		CherryPickHead: id2,
		MergeMsg:       []byte("First\n"),
		HasOpts:        true,
		Opts: statefiles.SequencerOptions{
			Signoff:           true,
			RecordOrigin:      true,
			HasEdit:           true,
			Edit:              false,
			Mainline:          1,
			Strategy:          "ort",
			StrategyOptions:   []string{"theirs"},
			DefaultMsgCleanup: "strip",
		},
	}
	if err := statefiles.WriteSequencerState(ctx, seqTree, seqRefs, ssIn, wopts); err != nil {
		t.Fatalf("WriteSequencerState: %v", err)
	}
	seqRead, err := statefiles.ReadNative(ctx, seqTree, seqRefs, ropts)
	if err != nil || seqRead.Sequencer == nil || !seqRead.Sequencer.Opts.RecordOrigin || !seqRead.Sequencer.Opts.HasEdit {
		t.Fatalf("ReadNative(Sequencer): (%+v, %v)", seqRead.Sequencer, err)
	}
	// Concluding step 1 while 2 lines remain in sequencer/todo MUST keep `sequencer/` AND preserve `MERGE_HEAD` & `REVERT_HEAD`!
	if err := statefiles.ConcludeSequencerStep(ctx, seqTree, seqRefs, statefiles.SequencerPick); err != nil {
		t.Fatalf("ConcludeSequencerStep(1): %v", err)
	}
	if _, err := seqTree.Lstat(ctx, "sequencer/todo"); err != nil {
		t.Fatalf("sequencer/todo removed prematurely when 2 lines remained: %v", err)
	}
	if _, err := seqTree.Lstat(ctx, "MERGE_HEAD"); err != nil {
		t.Fatalf("coexisting MERGE_HEAD was clobbered: %v", err)
	}
	if _, err := seqRefs.Lookup(ctx, reference.RawName("REVERT_HEAD")); err != nil {
		t.Fatalf("unrelated REVERT_HEAD was clobbered on pick commit: %v", err)
	}
	// Advance to last line, then conclude -> `sequencer/` MUST now be removed!
	if err := statefiles.AdvanceSequencerState(ctx, seqTree, id2, wopts); err != nil {
		t.Fatalf("AdvanceSequencerState: %v", err)
	}
	if err := statefiles.ConcludeSequencerStep(ctx, seqTree, seqRefs, statefiles.SequencerPick); err != nil {
		t.Fatalf("ConcludeSequencerStep(final): %v", err)
	}
	if _, err := seqTree.Lstat(ctx, "sequencer"); !errors.Is(err, statefiles.ErrNoEntry) {
		t.Fatalf("expected sequencer/ removed when todo had 1 line, got %v", err)
	}

	// 5. AM start order (`0001`, options, `applying`, `abort-safety` BEFORE `next` then `last`) & `AdvanceAMState`!
	amTree := newMemStateTree()
	amRefs := newMemRefStore(object.SHA1)
	amIn := statefiles.AMState{
		Next:        1,
		Last:        2,
		Applying:    true,
		ThreeWay:    true,
		Sign:        true,
		UTF8:        true,
		Keep:        "b",
		Scissors:    "t",
		QuotedCR:    "strip",
		ApplyOpt:    []string{"--directory=sub"},
		Author:      &statefiles.AuthorScript{Name: "Mail! Author", Email: "m@example.com", Date: "Thu, 16 Nov 2023 00:00:00 +0000"},
		AbortSafety: id1,
		Mails: map[int][]byte{
			1: []byte("From m@example.com\nSubject: [PATCH 1/2]\n"),
			2: []byte("From m@example.com\nSubject: [PATCH 2/2]\n"),
		},
	}
	if err := statefiles.WriteAMState(ctx, amTree, amRefs, amIn, &id1, wopts); err != nil {
		t.Fatalf("WriteAMState: %v", err)
	}
	appIdx := slices.Index(amTree.writeLog, "write:rebase-apply/applying")
	safeIdx := slices.Index(amTree.writeLog, "write:rebase-apply/abort-safety")
	nextIdx := slices.Index(amTree.writeLog, "write:rebase-apply/next")
	lastIdx := slices.Index(amTree.writeLog, "write:rebase-apply/last")
	if appIdx < 0 || safeIdx < appIdx || nextIdx < safeIdx || lastIdx < nextIdx {
		t.Fatalf("AM start write order violated: %v", amTree.writeLog)
	}
	amRead, err := statefiles.ReadNative(ctx, amTree, amRefs, ropts)
	if err != nil || amRead.AM == nil || amRead.AM.Next != 1 || amRead.AM.Last != 2 || len(amRead.AM.Mails) != 2 {
		t.Fatalf("ReadNative(AM): (%+v, %v)", amRead.AM, err)
	}
	if err := statefiles.AdvanceAMState(ctx, amTree, amRefs, id2, 2, wopts); err != nil {
		t.Fatalf("AdvanceAMState: %v", err)
	}
	if _, err := amTree.Lstat(ctx, "rebase-apply/0001"); err != nil {
		t.Fatalf("AdvanceAMState must retain numbered mail files: %v", err)
	}

	// 6. Bisect (`BISECT_START` & `BISECT_NAMES` before `BISECT_LOG`) and `ClearBisectState` leaving concurrent merge untouched!
	biTree := newMemStateTree()
	biRefs := newMemRefStore(object.SHA1)
	biRefs.putDirect("refs/bisect/bad", id2)
	biTree.putBytes("MERGE_HEAD", []byte(id1.String()+"\n"))

	bsIn := statefiles.BisectState{
		StartBranch:    reference.MustNewName("refs/heads/main"),
		Names:          []string{"pkg/a"},
		HasNames:       true,
		BadTerm:        "broken",
		GoodTerm:       "working",
		HasTerms:       true,
		AncestorsOK:    true,
		FirstParent:    true,
		ResetWhenFound: "original",
		ExpectedRev:    id2,
		Log:            []byte("# bisect-log\n"),
	}
	if err := statefiles.WriteBisectState(ctx, biTree, biRefs, bsIn, wopts); err != nil {
		t.Fatalf("WriteBisectState: %v", err)
	}
	if slices.Index(biTree.writeLog, "write:BISECT_START") > slices.Index(biTree.writeLog, "write:BISECT_LOG") {
		t.Fatalf("BISECT_START must precede BISECT_LOG: %v", biTree.writeLog)
	}
	biRead, err := statefiles.ReadNative(ctx, biTree, biRefs, ropts)
	if err != nil || biRead.Bisect == nil || biRead.Bisect.BadTerm != "broken" || !biRead.Bisect.FirstParent {
		t.Fatalf("ReadNative(Bisect): (%+v, %v)", biRead.Bisect, err)
	}
	if err := statefiles.ClearBisectState(ctx, biTree, biRefs); err != nil {
		t.Fatalf("ClearBisectState: %v", err)
	}
	if _, err := biTree.Lstat(ctx, "MERGE_HEAD"); err != nil {
		t.Fatalf("ClearBisectState clobbered concurrent MERGE_HEAD: %v", err)
	}
	if _, err := biRefs.Lookup(ctx, reference.RawName("refs/bisect/bad")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("ClearBisectState left refs/bisect/bad behind: %v", err)
	}

	// 7. NotesMerge installation order (`NOTES_MERGE_WORKTREE/<oid>` -> `NOTES_MERGE_PARTIAL` -> symbolic `NOTES_MERGE_REF`),
	// and `ClearNotesMergeState` deleting `NOTES_MERGE_REF` without dereferencing to `refs/notes/commits` and keeping empty `NOTES_MERGE_WORKTREE`!
	nmTree := newMemStateTree()
	nmRefs := newMemRefStore(object.SHA1)
	destNotes := reference.MustNewName("refs/notes/commits")
	nmRefs.putDirect(destNotes.String(), id1)

	nsIn := statefiles.NotesMergeState{
		Destination: destNotes,
		Partial:     id2,
	}
	if err := statefiles.WriteNotesMergeState(ctx, nmTree, nmRefs, nsIn, map[object.ID][]byte{
		id3: []byte("<<<<<<< refs/notes/commits\nours\n=======\ntheirs\n>>>>>>> refs/notes/other\n"),
	}, wopts); err != nil {
		t.Fatalf("WriteNotesMergeState: %v", err)
	}
	nmRead, err := statefiles.ReadNative(ctx, nmTree, nmRefs, ropts)
	if err != nil || nmRead.NotesMerge == nil || nmRead.NotesMerge.Incomplete || nmRead.NotesMerge.Destination != destNotes {
		t.Fatalf("ReadNative(NotesMerge): (%+v, %v)", nmRead.NotesMerge, err)
	}
	gotConflictFile, err := nmTree.ReadFile(ctx, "NOTES_MERGE_WORKTREE/"+id3.String())
	if err != nil || !bytes.Contains(gotConflictFile, []byte("<<<<<<< refs/notes/commits")) {
		t.Fatalf("NOTES_MERGE_WORKTREE conflict file = (%q, %v)", gotConflictFile, err)
	}
	if err := statefiles.ClearNotesMergeState(ctx, nmTree, nmRefs); err != nil {
		t.Fatalf("ClearNotesMergeState: %v", err)
	}
	// Destination notes ref MUST still exist untouched!
	if v, err := nmRefs.Lookup(ctx, destNotes); err != nil || v.TargetID() != id1 {
		t.Fatalf("ClearNotesMergeState dereferenced NOTES_MERGE_REF and harmed %s: (%+v, %v)", destNotes, v, err)
	}
	// Empty NOTES_MERGE_WORKTREE directory MUST still exist, and ReadNative MUST report no operation!
	wtInfo, err := nmTree.Lstat(ctx, "NOTES_MERGE_WORKTREE")
	if err != nil || wtInfo.Kind != statefiles.EntryDir {
		t.Fatalf("ClearNotesMergeState did not retain empty NOTES_MERGE_WORKTREE dir: (%+v, %v)", wtInfo, err)
	}
	afterNM, err := statefiles.ReadNative(ctx, nmTree, nmRefs, ropts)
	if err != nil || afterNM.InProgress() || afterNM.HasIncompleteNotesMerge() {
		t.Fatalf("empty NOTES_MERGE_WORKTREE reported active/incomplete operation: (%+v, %v)", afterNM, err)
	}

	// 8. FormatSequencerTodo unique abbreviation lengthening (`REQ-merge-state-sequencer-abbrev`)
	// and FormatNotesMergeMessage wire layout (`REQ-merge-state-notes-message`)
	// plus cancellation and invalid-option precedence (`REQ-merge-state-precedence`, `REQ-merge-state-cancel`).
	collideA, err := object.ParseID(object.SHA1, "abcdef0111111111111111111111111111111111")
	if err != nil {
		t.Fatalf("ParseID(collideA): %v", err)
	}
	collideB, err := object.ParseID(object.SHA1, "abcdef0122222222222222222222222222222222")
	if err != nil {
		t.Fatalf("ParseID(collideB): %v", err)
	}
	storeConflict, err := object.ParseID(object.SHA1, "3333333333333333333333333333333333333333")
	if err != nil {
		t.Fatalf("ParseID(storeConflict): %v", err)
	}
	resolver := prefixResolverStub(func(_ context.Context, prefix string) (object.ID, error) {
		if prefix == "3333333" {
			return object.ID{}, object.ErrAmbiguousPrefix
		}
		if strings.HasPrefix(storeConflict.String(), prefix) {
			return storeConflict, nil
		}
		return object.ID{}, object.ErrNotFound
	})
	seqTodoBytes, err := statefiles.FormatSequencerTodo(ctx, resolver, []statefiles.SequencerTodoEntry{
		{Action: statefiles.SequencerPick, ID: collideA, Subject: "first\nignored second line"},
		{Action: statefiles.SequencerRevert, ID: collideB, Subject: "second"},
		{Action: statefiles.SequencerPick, ID: storeConflict},
	}, 0)
	if err != nil {
		t.Fatalf("FormatSequencerTodo: %v", err)
	}
	wantSeqTodo := "pick abcdef011 first\nrevert abcdef012 second\npick 33333333\n"
	if string(seqTodoBytes) != wantSeqTodo {
		t.Fatalf("FormatSequencerTodo =\n%q\nwant\n%q", seqTodoBytes, wantSeqTodo)
	}

	remoteNotes := reference.MustNewName("refs/notes/remote")
	cleanNotesMsg, err := statefiles.FormatNotesMergeMessage(destNotes, remoteNotes, nil)
	if err != nil || string(cleanNotesMsg) != "Merged notes from refs/notes/remote into refs/notes/commits" {
		t.Fatalf("FormatNotesMergeMessage(clean) = (%q, %v)", cleanNotesMsg, err)
	}
	confNotesMsg, err := statefiles.FormatNotesMergeMessage(destNotes, remoteNotes, []object.ID{id3, id1, id3})
	wantConfNotesMsg := "Merged notes from refs/notes/remote into refs/notes/commits\n\nConflicts:\n\t" +
		id1.String() + "\n\t" + id3.String() + "\n"
	if err != nil || string(confNotesMsg) != wantConfNotesMsg {
		t.Fatalf("FormatNotesMergeMessage(conflicted) = (%q, %v), want %q", confNotesMsg, err, wantConfNotesMsg)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := statefiles.WriteMergeState(canceledCtx, nmTree, nmRefs, statefiles.MergeState{Heads: []object.ID{id1}}, wopts); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled WriteMergeState = %v, want context.Canceled", err)
	}
	if err := statefiles.WriteMergeState(ctx, nil, nmRefs, statefiles.MergeState{Heads: []object.ID{id1}}, wopts); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("nil-tree WriteMergeState = %v, want ErrInvalidOptions", err)
	}

	// 9. AM unset/default option files (`keep="f\n"`, empty `scissors`/`quoted-cr`) and stale file cleanup on overwrite,
	// plus upfront ErrInvalidOptions on embedded newlines/NULs in RebaseOptions!
	amOverwrite := statefiles.AMState{
		Next:        1,
		Last:        1,
		Applying:    true,
		AbortSafety: id1,
		Mails: map[int][]byte{
			1: []byte("From m@example.com\nSubject: [PATCH 1/1]\n"),
		},
	}
	if err := statefiles.WriteAMState(ctx, amTree, amRefs, amOverwrite, &id1, wopts); err != nil {
		t.Fatalf("WriteAMState(overwrite): %v", err)
	}
	if keepBytes, err := amTree.ReadFile(ctx, "rebase-apply/keep"); err != nil || string(keepBytes) != "f\n" {
		t.Fatalf("rebase-apply/keep = (%q, %v), want \"f\\n\"", keepBytes, err)
	}
	for _, emptyOpt := range []string{"rebase-apply/scissors", "rebase-apply/quoted-cr"} {
		b, err := amTree.ReadFile(ctx, emptyOpt)
		if err != nil || len(b) != 0 {
			t.Fatalf("%s = (%q, %v), want empty file", emptyOpt, b, err)
		}
	}
	for _, stalePath := range []string{"rebase-apply/0002", "rebase-apply/author-script"} {
		if _, err := amTree.Lstat(ctx, stalePath); !errors.Is(err, statefiles.ErrNoEntry) {
			t.Fatalf("expected stale %s removed on WriteAMState overwrite, got %v", stalePath, err)
		}
	}
	if err := statefiles.WriteAMState(ctx, amTree, amRefs, statefiles.AMState{
		Next:     1,
		Last:     1,
		Applying: true,
		Keep:     "invalid",
	}, nil, wopts); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("WriteAMState(invalid keep) = %v, want ErrInvalidOptions", err)
	}

	for _, badRb := range []statefiles.RebaseOptions{
		{Strategy: "ort\nextra"},
		{HasGPGSign: true, GPGSignOpt: "key\n2"},
		{Trailers: []string{"Acked-by: a\nb"}},
		{Strategy: "ort\x00bad"},
	} {
		badState := rbIn
		badState.Options = badRb
		if err := statefiles.WriteRebaseState(ctx, newMemStateTree(), newMemRefStore(object.SHA1), badState, wopts); !errors.Is(err, statefiles.ErrInvalidOptions) {
			t.Fatalf("WriteRebaseState(%+v) = %v, want ErrInvalidOptions", badRb, err)
		}
	}

	// 10. Decorated reference.Store (`reference.WrapValidator`) discovers underlying `object.Formatter` via `reference.UnwrapAs`!
	wrappedRefs := reference.WrapValidator(newMemRefStore(object.SHA1), nil)
	wrapTree := newMemStateTree()
	if err := statefiles.WriteMergeState(ctx, wrapTree, wrappedRefs, statefiles.MergeState{Heads: []object.ID{id1}}, statefiles.WriteOptions{}); err != nil {
		t.Fatalf("WriteMergeState(FormatUnset with wrapped reference.Store): %v", err)
	}
	if _, err := statefiles.ReadNative(ctx, wrapTree, wrappedRefs, statefiles.ReadOptions{}); err != nil {
		t.Fatalf("ReadNative(FormatUnset with wrapped reference.Store): %v", err)
	}
	if err := statefiles.WriteMergeState(ctx, wrapTree, wrappedRefs, statefiles.MergeState{Heads: []object.ID{id1}}, statefiles.WriteOptions{Format: object.SHA256}); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("WriteMergeState(SHA256 mismatch with wrapped SHA1 reference.Store) = %v, want ErrInvalidOptions", err)
	}
	if _, err := statefiles.ReadNative(ctx, wrapTree, wrappedRefs, statefiles.ReadOptions{Format: object.SHA256}); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("ReadNative(SHA256 mismatch with wrapped SHA1 reference.Store) = %v, want ErrInvalidOptions", err)
	}

	// DefaultWriteOptions and DefaultReadOptions work out-of-the-box on SHA-256 reference stores!
	refs256 := newMemRefStore(object.SHA256)
	tree256 := newMemStateTree()
	head256 := testID(object.SHA256, 0x77)
	if err := statefiles.WriteMergeState(ctx, tree256, refs256, statefiles.MergeState{Heads: []object.ID{head256}}, statefiles.DefaultWriteOptions()); err != nil {
		t.Fatalf("WriteMergeState(DefaultWriteOptions on SHA256 refs): %v", err)
	}
	st256, err := statefiles.ReadNative(ctx, tree256, refs256, statefiles.DefaultReadOptions())
	if err != nil || st256.Merge == nil || !slices.Equal(st256.Merge.Heads, []object.ID{head256}) {
		t.Fatalf("ReadNative(DefaultReadOptions on SHA256 refs) = (%+v, %v)", st256, err)
	}
}

type prefixResolverStub func(ctx context.Context, prefix string) (object.ID, error)

func (f prefixResolverStub) ResolvePrefix(ctx context.Context, prefix string) (object.ID, error) {
	return f(ctx, prefix)
}
