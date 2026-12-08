package statefiles_test

import (
	"slices"
	"testing"

	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestStateEnumsAndSummaryProjections(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-detection-complete",
		"REQ-merge-state-notes-detection",
	)

	for _, k := range []statefiles.Kind{
		statefiles.KindMerge,
		statefiles.KindRebase,
		statefiles.KindCherryPick,
		statefiles.KindRevert,
		statefiles.KindAM,
		statefiles.KindBisect,
		statefiles.KindNotesMerge,
	} {
		if !k.Valid() || k.String() == "" {
			t.Fatalf("Kind %q invalid", k)
		}
	}
	if statefiles.Kind("custom").Valid() {
		t.Fatalf("unexpected Valid() for unknown Kind")
	}

	if statefiles.RebaseBackendMerge.String() != "merge" ||
		statefiles.RebaseBackendApply.String() != "apply" ||
		statefiles.RebaseBackend(99).String() != "unknown" {
		t.Fatalf("unexpected RebaseBackend.String()")
	}
	if statefiles.FixupSquash.String() != "squash" ||
		statefiles.FixupFixup.String() != "fixup" ||
		statefiles.FixupFixupAmendMessage.String() != "fixup -c" ||
		statefiles.FixupKind(99).String() != "unknown" {
		t.Fatalf("unexpected FixupKind.String()")
	}
	if statefiles.SequencerPick.String() != "pick" ||
		statefiles.SequencerRevert.String() != "revert" ||
		statefiles.SequencerAction(99).String() != "unknown" {
		t.Fatalf("unexpected SequencerAction.String()")
	}

	// Empty state projections.
	var empty statefiles.State
	if empty.InProgress() || empty.BlocksCheckout() || empty.HasIncompleteNotesMerge() {
		t.Fatalf("empty State should report inactive")
	}
	if empty.Kinds() != nil || empty.ProtectedRefs() != nil || empty.ReachabilityRoots() != nil {
		t.Fatalf("empty State slices should be nil")
	}

	// Incomplete notes merge: not InProgress, does not block checkout, retains Partial root.
	partialID := testID(object.SHA1, 0x11)
	conflictTargetID := testID(object.SHA1, 0x22)
	incNotes := statefiles.State{
		NotesMerge: &statefiles.NotesMergeState{
			Incomplete:          true,
			Partial:             partialID,
			WorktreeConflictIDs: []object.ID{conflictTargetID},
		},
	}
	if incNotes.InProgress() || incNotes.BlocksCheckout() || !incNotes.HasIncompleteNotesMerge() {
		t.Fatalf("incomplete notes merge summary mismatch: InProgress=%v BlocksCheckout=%v HasIncomplete=%v",
			incNotes.InProgress(), incNotes.BlocksCheckout(), incNotes.HasIncompleteNotesMerge())
	}
	if gotRoots := incNotes.ReachabilityRoots(); !slices.Equal(gotRoots, []object.ID{partialID}) {
		t.Fatalf("incomplete notes merge ReachabilityRoots = %v, want [%s]", gotRoots, partialID)
	}

	// Ready notes merge + bisect: active in Kinds, but neither blocks checkout.
	bisectCommit := testID(object.SHA1, 0x33)
	nonBlocking := statefiles.State{
		Bisect: &statefiles.BisectState{
			Start:       "topic",
			StartBranch: reference.MustNewName("refs/heads/topic"),
			ExpectedRev: bisectCommit,
		},
		NotesMerge: &statefiles.NotesMergeState{
			Incomplete:  false,
			Destination: reference.MustNewName("refs/notes/commits"),
			Partial:     partialID,
		},
	}
	if !nonBlocking.InProgress() || nonBlocking.BlocksCheckout() || nonBlocking.HasIncompleteNotesMerge() {
		t.Fatalf("bisect+notes state mismatch")
	}
	wantKinds := []statefiles.Kind{statefiles.KindBisect, statefiles.KindNotesMerge}
	if !slices.Equal(nonBlocking.Kinds(), wantKinds) {
		t.Fatalf("Kinds = %v, want %v", nonBlocking.Kinds(), wantKinds)
	}

	// ProtectedRefs and ReachabilityRoots deduplication, sorting, and null exclusion.
	nullSHA1, _ := object.SHA1.NullID()
	idA := testID(object.SHA1, 0x01)
	idB := testID(object.SHA1, 0x02)
	idC := testID(object.SHA1, 0x03)
	idD := testID(object.SHA1, 0x04)
	full := statefiles.State{
		Merge: &statefiles.MergeState{
			Heads:     []object.ID{idC, idA},
			AutoStash: idB,
		},
		Rebase: &statefiles.RebaseState{
			HeadName:     "refs/heads/zeta",
			DetachedHead: false,
			Onto:         idA,
			OrigHead:     idB,
			CurrentFixups: []statefiles.FixupRecord{
				{Kind: statefiles.FixupSquash, ID: idD},
			},
			UpdateRefs: []statefiles.UpdateRefRecord{
				{Ref: reference.MustNewName("refs/heads/alpha"), BeforeID: nullSHA1, AfterID: idC},
				{Ref: reference.MustNewName("refs/heads/zeta"), BeforeID: idB, AfterID: nullSHA1},
			},
		},
		Bisect: &statefiles.BisectState{
			StartBranch: reference.MustNewName("refs/heads/middle"),
		},
	}
	if !full.BlocksCheckout() {
		t.Fatalf("expected merge+rebase to block checkout")
	}
	wantProtected := []reference.Name{
		reference.MustNewName("refs/heads/alpha"),
		reference.MustNewName("refs/heads/middle"),
		reference.MustNewName("refs/heads/zeta"),
	}
	if !slices.Equal(full.ProtectedRefs(), wantProtected) {
		t.Fatalf("ProtectedRefs = %v, want %v", full.ProtectedRefs(), wantProtected)
	}
	wantRoots := object.NormalizeIDSet([]object.ID{idA, idB, idC, idD})
	if !slices.Equal(full.ReachabilityRoots(), wantRoots) {
		t.Fatalf("ReachabilityRoots = %v, want %v", full.ReachabilityRoots(), wantRoots)
	}

	// Sequencer, AM, and Rebase.AM roots are all collected.
	idSeq := testID(object.SHA1, 0x05)
	idAM1 := testID(object.SHA1, 0x06)
	idAM2 := testID(object.SHA1, 0x07)
	seqAndAM := statefiles.State{
		Sequencer: &statefiles.SequencerState{
			Action:      statefiles.SequencerPick,
			HasDir:      true,
			Head:        nullSHA1,
			AbortSafety: idSeq,
		},
		AM: &statefiles.AMState{
			Rewritten: []statefiles.RewrittenPair{{OldID: idAM1, NewID: idAM2}},
		},
	}
	wantSeqAM := object.NormalizeIDSet([]object.ID{idSeq, idAM1, idAM2})
	if !slices.Equal(seqAndAM.ReachabilityRoots(), wantSeqAM) {
		t.Fatalf("Sequencer+AM ReachabilityRoots = %v, want %v", seqAndAM.ReachabilityRoots(), wantSeqAM)
	}
}

func TestStateProjectionsRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		nullID, _ := object.SHA1.NullID()
		hasMerge := rapid.Bool().Draw(rt, "hasMerge")
		hasAM := rapid.Bool().Draw(rt, "hasAM")
		hasRebase := !hasAM && rapid.Bool().Draw(rt, "hasRebase")
		hasCP := rapid.Bool().Draw(rt, "hasCP")
		hasRev := rapid.Bool().Draw(rt, "hasRev")
		hasBisect := rapid.Bool().Draw(rt, "hasBisect")
		notesMode := rapid.IntRange(0, 2).Draw(rt, "notesMode") // 0=none, 1=incomplete, 2=ready
		detached := rapid.Bool().Draw(rt, "detached")

		var st statefiles.State
		if hasMerge {
			st.Merge = &statefiles.MergeState{Heads: []object.ID{testID(object.SHA1, 0x10)}}
		}
		if hasAM {
			st.AM = &statefiles.AMState{Next: 1, Last: 1, Applying: true, AbortSafety: testID(object.SHA1, 0x20)}
		}
		if hasRebase {
			headName := "refs/heads/main"
			if detached {
				headName = "detached HEAD"
			}
			st.Rebase = &statefiles.RebaseState{
				Backend:      statefiles.RebaseBackendMerge,
				HeadName:     headName,
				DetachedHead: detached,
				Onto:         testID(object.SHA1, 0x30),
				OrigHead:     testID(object.SHA1, 0x31),
				UpdateRefs: []statefiles.UpdateRefRecord{
					{Ref: reference.MustNewName("refs/heads/stacked"), BeforeID: nullID, AfterID: nullID},
				},
			}
		}
		if hasCP {
			st.CherryPickHead = testID(object.SHA1, 0x40)
		}
		if hasRev {
			st.RevertHead = testID(object.SHA1, 0x50)
		}
		if hasBisect {
			st.Bisect = &statefiles.BisectState{
				StartBranch: reference.MustNewName("refs/heads/bisect-br"),
				BisectHead:  testID(object.SHA1, 0x60),
			}
		}
		switch notesMode {
		case 1:
			st.NotesMerge = &statefiles.NotesMergeState{Incomplete: true, Partial: testID(object.SHA1, 0x70)}
		case 2:
			st.NotesMerge = &statefiles.NotesMergeState{
				Incomplete:  false,
				Destination: reference.MustNewName("refs/notes/commits"),
				Partial:     testID(object.SHA1, 0x70),
			}
		}

		kinds := st.Kinds()
		if st.InProgress() != (len(kinds) > 0) {
			rt.Fatalf("InProgress mismatch with Kinds=%v", kinds)
		}
		wantBlocks := hasMerge || hasAM || hasRebase || hasCP || hasRev
		if st.BlocksCheckout() != wantBlocks {
			rt.Fatalf("BlocksCheckout = %v, want %v", st.BlocksCheckout(), wantBlocks)
		}
		if st.HasIncompleteNotesMerge() != (notesMode == 1) {
			rt.Fatalf("HasIncompleteNotesMerge = %v, want %v", st.HasIncompleteNotesMerge(), notesMode == 1)
		}

		prot := st.ProtectedRefs()
		if !slices.IsSortedFunc(prot, reference.Compare) {
			rt.Fatalf("ProtectedRefs not sorted: %v", prot)
		}
		for i := 1; i < len(prot); i++ {
			if prot[i-1] == prot[i] {
				rt.Fatalf("duplicate ProtectedRefs entry %v", prot[i])
			}
		}

		roots := st.ReachabilityRoots()
		if !slices.IsSortedFunc(roots, object.CompareID) {
			rt.Fatalf("ReachabilityRoots not sorted: %v", roots)
		}
		for i, id := range roots {
			if !id.IsSet() || id.IsNull() {
				rt.Fatalf("invalid root ID at %d: %v", i, id)
			}
			if i > 0 && roots[i-1] == id {
				rt.Fatalf("duplicate root ID %v", id)
			}
		}
	})
}
