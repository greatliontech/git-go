package index

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestIndexOrderingExclusivityAndDirectMutations(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")
	id4 := mustID(t, object.SHA1, "4444444444444444444444444444444444444444")

	if _, err := NewWithOptions(object.FormatUnset, Options{}); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for unset format, got %v", err)
	}
	if _, err := NewWithOptions(object.SHA1, Options{Version: 5}); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for version 5, got %v", err)
	}
	var zeroIdx Index
	if gotFmt := zeroIdx.Format(); gotFmt != object.FormatUnset {
		t.Fatalf("(&Index{}).Format() = %v, want FormatUnset", gotFmt)
	}
	if err := zeroIdx.Set(Entry{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageMerged}); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("(&Index{}).Set = %v, want ErrInvalidEntry", err)
	}
	if _, err := zeroIdx.Unresolve("a"); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("(&Index{}).Unresolve = %v, want ErrInvalidEntry", err)
	}
	if SnapshotEqualValue(Snapshot{Present: true, Index: nil}, Snapshot{Present: true, Index: &zeroIdx}) ||
		SnapshotEqualValue(Snapshot{Present: true, Index: &zeroIdx}, Snapshot{Present: true, Index: nil}) ||
		SnapshotEqualValue(Snapshot{Present: true, Index: &zeroIdx}, Snapshot{Present: true, Index: &zeroIdx}) {
		t.Fatal("SnapshotEqualValue must return false on unset-format Index")
	}

	idx, err := NewWithOptions(object.SHA1, Options{
		Version: 2,
		Validator: EntryValidatorFunc(func(path string, _ object.Mode, stage Stage) error {
			if strings.EqualFold(path, ".git") {
				return &InvalidEntryError{Path: path, Stage: stage, Reason: "reserved .git"}
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("NewWithOptions: %v", err)
	}

	// Set entries out of order; verify canonical (path, stage) order (REQ-index-order)
	// and zeroed Stat fingerprint (REQ-index-fingerprint-none).
	if err := idx.Set(Entry{
		Path:  "b/file.txt",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: StageMerged,
		Stat:  Stat{Size: 99, MTimeSec: 50},
	}); err != nil {
		t.Fatalf("Set b/file.txt: %v", err)
	}
	if err := idx.Set(Entry{
		Path:  "a/file.txt",
		Mode:  object.ModeExecutable,
		ID:    id2,
		Stage: StageMerged,
	}); err != nil {
		t.Fatalf("Set a/file.txt: %v", err)
	}

	entries := idx.Entries()
	if len(entries) != 2 || entries[0].Path != "a/file.txt" || entries[1].Path != "b/file.txt" {
		t.Fatalf("Entries order = %+v", entries)
	}
	if !StatIsZero(entries[1].Stat) {
		t.Fatalf("direct Set must clear Stat fingerprint, got %+v", entries[1].Stat)
	}

	// Directory/file conflict rejected without ReplaceDirectoryFile (REQ-index-change-set-directory-file).
	if err := idx.Set(Entry{
		Path:  "a/file.txt/nested",
		Mode:  object.ModeRegular,
		ID:    id3,
		Stage: StageMerged,
	}); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected D/F conflict under existing file to fail with ErrInvalidEntry, got %v", err)
	}
	if err := idx.Set(Entry{
		Path:  "a",
		Mode:  object.ModeRegular,
		ID:    id3,
		Stage: StageMerged,
	}); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected D/F conflict above existing file to fail with ErrInvalidEntry, got %v", err)
	}

	// With ReplaceDirectoryFile: true, conflicting entry is replaced and reported in Removed.
	res, err := idx.SetWithOptions(Entry{
		Path:  "a",
		Mode:  object.ModeRegular,
		ID:    id3,
		Stage: StageMerged,
	}, SetOptions{ReplaceDirectoryFile: true})
	if err != nil {
		t.Fatalf("SetWithOptions(ReplaceDirectoryFile): %v", err)
	}
	if !slices.Equal(res.Added, []string{"a"}) || !slices.Equal(res.Removed, []string{"a/file.txt"}) {
		t.Fatalf("MutationResult = %+v", res)
	}
	if _, ok := idx.Entry("a/file.txt"); ok {
		t.Fatalf("expected a/file.txt to be removed")
	}

	// Setting stage 1..3 on a settled path replaces stage 0 (REQ-index-change-set).
	for _, st := range []Stage{StageBase, StageOurs, StageTheirs} {
		oid := id1
		if st == StageOurs {
			oid = id2
		} else if st == StageTheirs {
			oid = id3
		}
		if err := idx.Set(Entry{
			Path:  "b/file.txt",
			Mode:  object.ModeRegular,
			ID:    oid,
			Stage: st,
		}); err != nil {
			t.Fatalf("Set conflict stage %d: %v", st, err)
		}
	}
	if _, ok := idx.Entry("b/file.txt"); ok {
		t.Fatalf("expected stage 0 to be absent on conflicted path b/file.txt")
	}
	if !idx.HasConflicts() || !idx.IsPathConflicted("b/file.txt") || !slices.Equal(idx.ConflictedPaths(), []string{"b/file.txt"}) {
		t.Fatalf("expected b/file.txt to be conflicted")
	}

	// Different conflict stages CAN hold a file on one side and a directory on another side (REQ-index-paths note).
	if err := idx.Set(Entry{
		Path:  "df",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: StageOurs,
	}); err != nil {
		t.Fatalf("Set df at stage 2: %v", err)
	}
	if err := idx.Set(Entry{
		Path:  "df/child",
		Mode:  object.ModeRegular,
		ID:    id2,
		Stage: StageTheirs,
	}); err != nil {
		t.Fatalf("expected df (stage 2) and df/child (stage 3) to coexist across conflict stages: %v", err)
	}
	// Same conflict stage cannot hold both df and df/child.
	if err := idx.Set(Entry{
		Path:  "df/child",
		Mode:  object.ModeRegular,
		ID:    id2,
		Stage: StageOurs,
	}); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected df and df/child at same stage 2 to fail with ErrInvalidEntry, got %v", err)
	}
	_, _ = idx.Remove("df", "df/child")
	idx.ClearResolveUndo()

	// Resolve conflicted path b/file.txt -> stage 0 and verify REUC capture (REQ-index-change-resolve, REQ-index-file-reuc-save).
	resResolve, err := idx.Resolve("b/file.txt", object.ModeRegular, id4)
	if err != nil || !slices.Equal(resResolve.Updated, []string{"b/file.txt"}) {
		t.Fatalf("Resolve(b/file.txt) = (%+v, %v)", resResolve, err)
	}
	if idx.HasConflicts() {
		t.Fatalf("expected no conflicts after Resolve")
	}
	reuc := idx.ResolveUndo()
	if len(reuc) != 1 || reuc[0].Path != "b/file.txt" ||
		reuc[0].Stages[0].ID != id1 || reuc[0].Stages[1].ID != id2 || reuc[0].Stages[2].ID != id3 {
		t.Fatalf("REUC after Resolve = %+v", reuc)
	}

	// Unresolve restores stages 1..3 and consumes the REUC record (REQ-index-file-reuc-retain).
	if _, err := idx.Unresolve("b/file.txt"); err != nil {
		t.Fatalf("Unresolve(b/file.txt): %v", err)
	}
	if !idx.IsPathConflicted("b/file.txt") || len(idx.ResolveUndo()) != 0 {
		t.Fatalf("expected b/file.txt to be conflicted again and REUC consumed")
	}

	// Remove on a conflicted path removes all stages and records them in REUC (REQ-index-change-remove).
	resRm, err := idx.Remove("b/file.txt")
	if err != nil || !slices.Equal(resRm.Removed, []string{"b/file.txt"}) {
		t.Fatalf("Remove(b/file.txt) = (%+v, %v)", resRm, err)
	}
	if len(idx.PathEntries("b/file.txt")) != 0 || len(idx.ResolveUndo()) != 1 {
		t.Fatalf("expected b/file.txt removed and saved in REUC")
	}

	// SetFlags, StoredVersion, and Version promotion from 2 to 3 when extended flags are set (REQ-index-change-flags, REQ-index-file-extended-version).
	if idx.Version() != 2 || idx.StoredVersion() != 2 {
		t.Fatalf("Version/StoredVersion before extended flags = (%d, %d), want (2, 2)", idx.Version(), idx.StoredVersion())
	}
	if _, err := idx.SetFlags("a", StageMerged, Flags{IntentToAdd: true, SkipWorktree: true}); err != nil {
		t.Fatalf("SetFlags(a): %v", err)
	}
	if idx.Version() != 3 {
		t.Fatalf("Version() with extended flags = %d, want 3", idx.Version())
	}
	if idx.StoredVersion() != 2 {
		t.Fatalf("StoredVersion() must stay 2 without promoting for extended flags, got %d", idx.StoredVersion())
	}
	if err := idx.SetVersion(4); err != nil || idx.StoredVersion() != 4 || idx.Version() != 4 {
		t.Fatalf("after SetVersion(4): err=%v StoredVersion=%d Version=%d", err, idx.StoredVersion(), idx.Version())
	}

	// EqualLogical vs EqualValue (REQ-index-file-entry-digest, REQ-index-replace-optimistic, REQ-index-replace-evidence).
	clone := idx.Clone()
	if !idx.EqualLogical(clone) || !idx.EqualValue(clone) {
		t.Fatalf("expected cloned index to be EqualLogical and EqualValue")
	}
	// Changing Stat leaves EqualLogical true, but makes EqualValue false!
	_, err = clone.SetStat(Entry{
		Path:  "a",
		Mode:  object.ModeRegular,
		ID:    id3,
		Stage: StageMerged,
		Flags: Flags{IntentToAdd: true, SkipWorktree: true},
		Stat:  Stat{Size: 10, MTimeSec: 123},
	}, false)
	if err != nil {
		t.Fatalf("SetStat on clone: %v", err)
	}
	if !idx.EqualLogical(clone) {
		t.Fatalf("expected EqualLogical to ignore Stat difference")
	}
	if idx.EqualValue(clone) {
		t.Fatalf("expected EqualValue to detect Stat difference")
	}

	// Changing REUC leaves EqualLogical true, but makes EqualValue false!
	clone2 := idx.Clone()
	clone2.ClearResolveUndo()
	if !idx.EqualLogical(clone2) {
		t.Fatalf("expected EqualLogical to ignore REUC difference")
	}
	if idx.EqualValue(clone2) {
		t.Fatalf("expected EqualValue to detect REUC difference")
	}

	// Cross-stage D/F paths coexist in mid-merge indexes (REQ-index-paths),
	// whereas same-stage D/F conflicts fail with ErrInvalidEntry and leave idx untouched.
	dfCross := New(object.SHA1)
	_ = dfCross.Set(Entry{Path: "dir", Mode: object.ModeRegular, ID: id1, Stage: StageOurs})
	_, _ = dfCross.Remove("dir") // saves "dir" (stage 2) in REUC
	_ = dfCross.Set(Entry{Path: "dir/file.txt", Mode: object.ModeRegular, ID: id2, Stage: StageMerged})
	if _, err := dfCross.Unresolve("dir"); err != nil {
		t.Fatalf("expected Unresolve(dir) at stage 2 alongside stage-0 dir/file.txt to succeed, got %v", err)
	}
	if len(dfCross.PathEntries("dir")) != 1 || dfCross.EntryCount() != 2 {
		t.Fatalf("unexpected entries after cross-stage Unresolve: %+v", dfCross.Entries())
	}
	if err := dfCross.Set(Entry{Path: "dir/sibling.txt", Mode: object.ModeRegular, ID: id3, Stage: StageMerged}); err != nil {
		t.Fatalf("expected stage-0 Set(dir/sibling.txt) alongside stage-2 dir to succeed, got %v", err)
	}

	dfSameStage := New(object.SHA1)
	_ = dfSameStage.Set(Entry{Path: "dir", Mode: object.ModeRegular, ID: id1, Stage: StageOurs})
	_, _ = dfSameStage.Remove("dir") // saves "dir" (stage 2) in REUC
	_ = dfSameStage.Set(Entry{Path: "dir/file.txt", Mode: object.ModeRegular, ID: id2, Stage: StageOurs})
	beforeUnresolve := dfSameStage.Clone()
	if _, err := dfSameStage.Unresolve("dir"); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected same-stage Unresolve(dir) with stage-2 dir/file.txt to fail with ErrInvalidEntry, got %v", err)
	}
	if !dfSameStage.EqualValue(beforeUnresolve) {
		t.Fatalf("failed Unresolve mutated index")
	}

	// SetFlags / SetPathFlags changing IntentToAdd invalidates CacheTree.
	ctIdx := New(object.SHA1)
	_ = ctIdx.Set(Entry{Path: "sub/f.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
	ctIdx.SetCacheTree(&CacheTree{
		EntryCount: 1,
		ID:         id2,
		Subtrees: []CacheTreeSubtree{
			{Name: "sub", Tree: &CacheTree{EntryCount: 1, ID: id3}},
		},
	})
	if _, err := ctIdx.SetPathFlags("sub/f.txt", Flags{IntentToAdd: true}); err != nil {
		t.Fatalf("SetPathFlags: %v", err)
	}
	if CacheTreeHasValidNode(ctIdx.CacheTree()) {
		t.Fatalf("expected SetPathFlags(IntentToAdd) to invalidate CacheTree, got %+v", ctIdx.CacheTree())
	}

	// SetWithOptions at conflict stage with ReplaceDirectoryFile only reports Removed when all stages at conflictPath are gone.
	sIdx := New(object.SHA1)
	_ = sIdx.Set(Entry{Path: "p/child", Mode: object.ModeRegular, ID: id1, Stage: StageOurs})
	_ = sIdx.Set(Entry{Path: "p/child", Mode: object.ModeRegular, ID: id2, Stage: StageTheirs})
	rStage2, err := sIdx.SetWithOptions(Entry{
		Path:  "p",
		Mode:  object.ModeRegular,
		ID:    id3,
		Stage: StageOurs,
	}, SetOptions{ReplaceDirectoryFile: true})
	if err != nil {
		t.Fatalf("SetWithOptions stage 2 D/F replace: %v", err)
	}
	if len(rStage2.Removed) != 0 {
		t.Fatalf("expected p/child not in Removed while stage 3 remains, got %v", rStage2.Removed)
	}
	rStage3, err := sIdx.SetWithOptions(Entry{
		Path:  "p",
		Mode:  object.ModeRegular,
		ID:    id4,
		Stage: StageTheirs,
	}, SetOptions{ReplaceDirectoryFile: true})
	if err != nil {
		t.Fatalf("SetWithOptions stage 3 D/F replace: %v", err)
	}
	if !slices.Equal(rStage3.Removed, []string{"p/child"}) || len(sIdx.ResolveUndo()) != 1 {
		t.Fatalf("expected p/child in Removed and REUC once last stage removed: res=%+v reuc=%+v", rStage3, sIdx.ResolveUndo())
	}
	if gotStages := sIdx.ResolveUndo()[0].Stages; gotStages[1].ID != id1 || gotStages[2].ID != id2 {
		t.Fatalf("expected REUC for p/child to retain both incrementally D/F-displaced stages 2 and 3, got %+v", gotStages)
	}
}

func TestUpdateEntryStatPreservesCacheTreeAndREUC(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")

	var nilIdx *Index
	if nilIdx.StoredVersion() != 2 {
		t.Fatalf("nilIdx.StoredVersion() = %d, want 2", nilIdx.StoredVersion())
	}
	if nilIdx.UpdateEntryStat("a.txt", StageMerged, Stat{Size: 1}) {
		t.Fatalf("expected nilIdx.UpdateEntryStat to return false")
	}

	idx := New(object.SHA1)
	_ = idx.Set(Entry{Path: "dir/a.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
	if err := idx.SetResolveUndo([]ResolveUndoEntry{{
		Path:   "old.txt",
		Stages: [3]ResolveUndoStage{{Mode: object.ModeRegular, ID: id2}},
	}}); err != nil {
		t.Fatalf("SetResolveUndo: %v", err)
	}
	idx.SetCacheTree(&CacheTree{
		EntryCount: 1,
		ID:         id2,
		Subtrees: []CacheTreeSubtree{
			{Name: "dir", Tree: &CacheTree{EntryCount: 1, ID: id3}},
		},
	})

	if idx.UpdateEntryStat("missing.txt", StageMerged, Stat{Size: 10}) {
		t.Fatalf("expected missing path to return false")
	}
	if idx.UpdateEntryStat("dir/a.txt", StageOurs, Stat{Size: 10}) {
		t.Fatalf("expected missing stage to return false")
	}
	if idx.UpdateEntryStat("dir/a.txt", StageMerged, Stat{}) {
		t.Fatalf("expected identical zero Stat to return false")
	}

	wantStat := Stat{MTimeSec: 1234, Size: 42}
	if !idx.UpdateEntryStat("dir/a.txt", StageMerged, wantStat) {
		t.Fatalf("expected UpdateEntryStat to return true when Stat changes")
	}
	if idx.UpdateEntryStat("dir/a.txt", StageMerged, wantStat) {
		t.Fatalf("expected second UpdateEntryStat with identical Stat to return false")
	}

	ent, ok := idx.Entry("dir/a.txt")
	if !ok || ent.Stat != wantStat {
		t.Fatalf("Entry after UpdateEntryStat = (%+v, %v), want Stat %+v", ent, ok, wantStat)
	}
	ct := idx.CacheTree()
	if ct == nil || ct.EntryCount != 1 || ct.ID != id2 || len(ct.Subtrees) != 1 || ct.Subtrees[0].Tree.EntryCount != 1 {
		t.Fatalf("UpdateEntryStat must preserve valid CacheTree, got %+v", ct)
	}
	if len(idx.ResolveUndo()) != 1 || idx.ResolveUndo()[0].Path != "old.txt" {
		t.Fatalf("UpdateEntryStat must preserve ResolveUndo, got %+v", idx.ResolveUndo())
	}
}

func TestNewFromOrderedEntriesValidation(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")

	// Option validation: FormatUnset and invalid Format fail with ErrInvalidOption; version 0 defaults to 2; out-of-range fails with ErrInvalidOption.
	if _, err := NewFromOrderedEntries(object.FormatUnset, 0, nil, false, nil); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for FormatUnset, got %v", err)
	}
	defIdx, err := NewFromOrderedEntries(object.SHA256, 0, nil, false, nil)
	if err != nil || defIdx.Format() != object.SHA256 || defIdx.StoredVersion() != 2 {
		t.Fatalf("NewFromOrderedEntries(SHA256, 0) = (%+v, %v)", defIdx, err)
	}
	panickedNew := false
	func() {
		defer func() {
			if recover() != nil {
				panickedNew = true
			}
		}()
		_ = New(object.FormatUnset)
	}()
	if !panickedNew {
		t.Fatal("expected New(FormatUnset) to panic")
	}
	if _, err := NewFromOrderedEntries(object.Format(99), 2, nil, false, nil); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for invalid format, got %v", err)
	}
	for _, badVer := range []uint32{1, 5} {
		if _, err := NewFromOrderedEntries(object.SHA1, badVer, nil, false, nil); !errors.Is(err, ErrInvalidOption) {
			t.Fatalf("expected ErrInvalidOption for version %d, got %v", badVer, err)
		}
	}

	// Valid ordered entries, including cross-stage D/F coexistence.
	input := []Entry{
		{Path: "a/file.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged, Stat: Stat{Size: 7}},
		{Path: "df", Mode: object.ModeRegular, ID: id1, Stage: StageOurs},
		{Path: "df/child", Mode: object.ModeRegular, ID: id2, Stage: StageTheirs},
	}
	built, err := NewFromOrderedEntries(object.SHA1, 3, input, false, nil)
	if err != nil {
		t.Fatalf("NewFromOrderedEntries(valid): %v", err)
	}
	if built.StoredVersion() != 3 || built.EntryCount() != 3 {
		t.Fatalf("built StoredVersion=%d count=%d", built.StoredVersion(), built.EntryCount())
	}
	// Mutating caller's input slice must not affect built.
	input[0].Path = "mutated"
	if e, ok := built.Entry("a/file.txt"); !ok || e.Stat.Size != 7 {
		t.Fatalf("NewFromOrderedEntries did not clone input slice: %+v", built.Entries())
	}

	corruptCases := []struct {
		name      string
		entries   []Entry
		allowSdir bool
	}{
		{
			name: "invalid entry path",
			entries: []Entry{
				{Path: "../bad", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
			},
		},
		{
			name: "out of order paths",
			entries: []Entry{
				{Path: "b", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "a", Mode: object.ModeRegular, ID: id2, Stage: StageMerged},
			},
		},
		{
			name: "duplicate path and stage",
			entries: []Entry{
				{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "a", Mode: object.ModeRegular, ID: id2, Stage: StageMerged},
			},
		},
		{
			name: "stage 0 coexists with conflict stage",
			entries: []Entry{
				{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "a", Mode: object.ModeRegular, ID: id2, Stage: StageBase},
			},
		},
		{
			name: "same-stage file/directory conflict",
			entries: []Entry{
				{Path: "dir", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "dir.other", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "dir/file.txt", Mode: object.ModeRegular, ID: id2, Stage: StageMerged},
			},
		},
		{
			name:      "sparse directory prefix followed by child file",
			allowSdir: true,
			entries: []Entry{
				{Path: "dir/", Mode: object.ModeDir, ID: id1, Stage: StageMerged, Flags: Flags{SkipWorktree: true}},
				{Path: "dir/file.txt", Mode: object.ModeRegular, ID: id2, Stage: StageMerged},
			},
		},
		{
			name:      "regular file followed by sparse directory with same name",
			allowSdir: true,
			entries: []Entry{
				{Path: "dir", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "dir.other", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "dir/", Mode: object.ModeDir, ID: id2, Stage: StageMerged, Flags: Flags{SkipWorktree: true}},
			},
		},
	}

	for _, tc := range corruptCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewFromOrderedEntries(object.SHA1, 2, tc.entries, tc.allowSdir, nil)
			var ce *CorruptError
			if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) {
				t.Fatalf("%s: got %v, want *CorruptError", tc.name, err)
			}
			if ce.Offset != -1 {
				t.Fatalf("%s: CorruptError.Offset = %d, want -1", tc.name, ce.Offset)
			}
		})
	}
}

func TestNewFromOrderedEntriesWithOptionsOffsetsSparseAndRapid(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")

	// Sparse directory "a/" coexists cleanly with non-prefix siblings "a-b" (before) and "a0" (after),
	// as well as conflict-stage entries on "a" or "a/b" (stage isolation).
	coexisting := []Entry{
		{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageOurs},
		{Path: "a-b", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
		{Path: "a/", Mode: object.ModeDir, ID: id2, Stage: StageMerged, Flags: Flags{SkipWorktree: true}},
		{Path: "a/b", Mode: object.ModeRegular, ID: id2, Stage: StageTheirs},
		{Path: "a0", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
	}
	validIdx, err := NewFromOrderedEntriesWithOptions(object.SHA1, coexisting, OrderedOptions{
		Version:         3,
		File:            ".git/index",
		EntryOffsets:    []int64{12, 84, 156, 228, 300},
		AllowSparseDirs: true,
	})
	if err != nil {
		t.Fatalf("NewFromOrderedEntriesWithOptions(coexisting): %v", err)
	}
	if !validIdx.HasSparseDirs() || validIdx.EntryCount() != 5 {
		t.Fatalf("validIdx HasSparseDirs=%v EntryCount=%d", validIdx.HasSparseDirs(), validIdx.EntryCount())
	}

	rejectValidator := EntryValidatorFunc(func(path string, _ object.Mode, stage Stage) error {
		if path == "forbidden" {
			return &InvalidEntryError{Path: path, Stage: stage, Reason: "policy rejected"}
		}
		return nil
	})

	offsetCases := []struct {
		name       string
		entries    []Entry
		offsets    []int64
		allowSdir  bool
		validator  EntryValidator
		wantPath   string
		wantOffset int64
	}{
		{
			name: "validator rejection carries File and EntryOffsets",
			entries: []Entry{
				{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "forbidden", Mode: object.ModeRegular, ID: id2, Stage: StageMerged},
			},
			offsets:    []int64{12, 96},
			validator:  rejectValidator,
			wantPath:   "forbidden",
			wantOffset: 96,
		},
		{
			name: "out of order carries File and EntryOffsets",
			entries: []Entry{
				{Path: "b", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "a", Mode: object.ModeRegular, ID: id2, Stage: StageMerged},
			},
			offsets:    []int64{12, 84},
			wantPath:   "a",
			wantOffset: 84,
		},
		{
			name: "duplicate stage carries File and EntryOffsets",
			entries: []Entry{
				{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageOurs},
				{Path: "a", Mode: object.ModeRegular, ID: id2, Stage: StageOurs},
			},
			offsets:    []int64{12, 84},
			wantPath:   "a",
			wantOffset: 84,
		},
		{
			name: "stage 0 plus conflict stage carries File and EntryOffsets",
			entries: []Entry{
				{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "a", Mode: object.ModeRegular, ID: id2, Stage: StageOurs},
			},
			offsets:    []int64{12, 84},
			wantPath:   "a",
			wantOffset: 84,
		},
		{
			name:      "regular file a followed by a-b then sparse dir a/ conflicts at a/",
			allowSdir: true,
			entries: []Entry{
				{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "a-b", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "a/", Mode: object.ModeDir, ID: id2, Stage: StageMerged, Flags: Flags{SkipWorktree: true}},
			},
			offsets:    []int64{12, 84, 164},
			wantPath:   "a/",
			wantOffset: 164,
		},
		{
			name:      "sparse dir a/ followed by descendant a/b conflicts at a/b",
			allowSdir: true,
			entries: []Entry{
				{Path: "a/", Mode: object.ModeDir, ID: id1, Stage: StageMerged, Flags: Flags{SkipWorktree: true}},
				{Path: "a/b", Mode: object.ModeRegular, ID: id2, Stage: StageMerged},
			},
			offsets:    []int64{12, 84},
			wantPath:   "a/b",
			wantOffset: 84,
		},
		{
			name:      "descendant a-b/c followed by a/b then sparse dir a/ after file a with shorter offsets defaults to -1",
			allowSdir: true,
			entries: []Entry{
				{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "a-b/c", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
				{Path: "a/", Mode: object.ModeDir, ID: id2, Stage: StageMerged, Flags: Flags{SkipWorktree: true}},
			},
			offsets:    []int64{12},
			wantPath:   "a/",
			wantOffset: -1,
		},
	}

	for _, tc := range offsetCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewFromOrderedEntriesWithOptions(object.SHA1, tc.entries, OrderedOptions{
				Version:         3,
				File:            "sharedindex.test",
				EntryOffsets:    tc.offsets,
				AllowSparseDirs: tc.allowSdir,
				Validator:       tc.validator,
			})
			var ce *CorruptError
			if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) {
				t.Fatalf("got %v, want *CorruptError", err)
			}
			if ce.File != "sharedindex.test" || ce.Path != tc.wantPath || ce.Offset != tc.wantOffset {
				t.Fatalf("CorruptError = {File:%q Path:%q Offset:%d}, want {File:%q Path:%q Offset:%d}",
					ce.File, ce.Path, ce.Offset, "sharedindex.test", tc.wantPath, tc.wantOffset)
			}
		})
	}

	rapid.Check(t, func(rt *rapid.T) {
		pool := []string{"a", "a-b", "a/", "a/b", "a/b/", "a/b/c", "a0", "b", "b/", "b/x"}
		n := rapid.IntRange(0, 8).Draw(rt, "n")
		entries := make([]Entry, 0, n)
		offsets := make([]int64, 0, n)
		for i := range n {
			p := rapid.SampledFrom(pool).Draw(rt, "path")
			st := Stage(rapid.IntRange(0, 3).Draw(rt, "stage"))
			mode := object.ModeRegular
			var flags Flags
			oid := id1
			if strings.HasSuffix(p, "/") {
				mode = object.ModeDir
				st = StageMerged
				flags = Flags{SkipWorktree: true}
				oid = id2
			}
			entries = append(entries, Entry{
				Path:  p,
				Mode:  mode,
				ID:    oid,
				Stage: st,
				Flags: flags,
			})
			offsets = append(offsets, int64(12+i*72))
		}
		slices.SortFunc(entries, func(a, b Entry) int {
			return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
		})

		gotIdx, gotErr := NewFromOrderedEntriesWithOptions(object.SHA1, entries, OrderedOptions{
			Version:         3,
			File:            "prop.index",
			EntryOffsets:    offsets,
			AllowSparseDirs: true,
		})

		// Reference check: step-by-step insertion without ReplaceDirectoryFile, rejecting duplicates and stage-0/conflict coexistence.
		ref := New(object.SHA1)
		_ = ref.SetVersion(3)
		wantOK := true
		for i, e := range entries {
			if i > 0 {
				prev := entries[i-1]
				if prev.Path == e.Path && (prev.Stage == e.Stage || prev.Stage == StageMerged) {
					wantOK = false
					break
				}
			}
			if _, err := ref.SetWithOptions(e, SetOptions{AllowSparseDir: true}); err != nil {
				wantOK = false
				break
			}
		}

		if wantOK != (gotErr == nil) {
			rt.Fatalf("entries=%+v: wantOK=%v gotErr=%v", entries, wantOK, gotErr)
		}
		if wantOK && !gotIdx.EqualLogical(ref) {
			rt.Fatalf("got entries %+v != ref %+v", gotIdx.Entries(), ref.Entries())
		}
		if !wantOK {
			var ce *CorruptError
			if !errors.As(gotErr, &ce) || ce.File != "prop.index" || ce.Offset < 12 {
				rt.Fatalf("expected *CorruptError with File=prop.index and Offset>=12, got %v", gotErr)
			}
		}
	})
}

func TestSetBatchAndNeighborDFProbingRapid(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustID(t, object.SHA1, "3333333333333333333333333333333333333333")

	// Reject intra-batch duplicate, stage-0 + conflict mix, and intra-batch D/F conflict (even with intervening '-' or '.'), leaving idx untouched.
	base := New(object.SHA1)
	_ = base.Set(Entry{Path: "keep.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
	snapBefore := base.Clone()

	badBatches := [][]Entry{
		{
			{Path: "dup.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
			{Path: "dup.txt", Mode: object.ModeExecutable, ID: id2, Stage: StageMerged},
		},
		{
			{Path: "mix.txt", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
			{Path: "mix.txt", Mode: object.ModeRegular, ID: id2, Stage: StageOurs},
		},
		{
			{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageMerged},
			{Path: "a-middle", Mode: object.ModeRegular, ID: id2, Stage: StageMerged},
			{Path: "a.middle", Mode: object.ModeRegular, ID: id2, Stage: StageMerged},
			{Path: "a/child", Mode: object.ModeRegular, ID: id3, Stage: StageMerged},
		},
	}
	for _, bb := range badBatches {
		if _, err := base.SetBatch(bb, SetOptions{ReplaceDirectoryFile: true}); !errors.Is(err, ErrInvalidEntry) {
			t.Fatalf("SetBatch(%+v) = %v, want ErrInvalidEntry", bb, err)
		}
		if !base.EqualValue(snapBefore) {
			t.Fatalf("failed SetBatch mutated receiver: got %+v", base.Entries())
		}
	}

	// Regression: exact-path stage replacement in batch clears same-stage cross-index D/F conflict
	// even when ReplaceDirectoryFile is false, regardless of slice order (including simultaneous swaps).
	for _, tc := range []struct {
		name  string
		init  []Entry
		batch []Entry
	}{
		{
			name:  "stage1-replaced-by-stage0-then-child-stage1",
			init:  []Entry{{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageBase}},
			batch: []Entry{{Path: "a", Mode: object.ModeExecutable, ID: id2, Stage: StageMerged}, {Path: "a/b", Mode: object.ModeExecutable, ID: id2, Stage: StageBase}},
		},
		{
			name:  "stage1-replaced-by-stage0-reversed-slice-order",
			init:  []Entry{{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageBase}},
			batch: []Entry{{Path: "a/b", Mode: object.ModeExecutable, ID: id2, Stage: StageBase}, {Path: "a", Mode: object.ModeExecutable, ID: id2, Stage: StageMerged}},
		},
		{
			name:  "stage0-replaced-by-stage1-then-child-stage0",
			init:  []Entry{{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageMerged}},
			batch: []Entry{{Path: "a", Mode: object.ModeExecutable, ID: id2, Stage: StageBase}, {Path: "a/b", Mode: object.ModeExecutable, ID: id2, Stage: StageMerged}},
		},
		{
			name:  "simultaneous-stage-swap-without-replaceDF",
			init:  []Entry{{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageBase}, {Path: "a/b", Mode: object.ModeRegular, ID: id1, Stage: StageMerged}},
			batch: []Entry{{Path: "a", Mode: object.ModeExecutable, ID: id2, Stage: StageMerged}, {Path: "a/b", Mode: object.ModeExecutable, ID: id2, Stage: StageBase}},
		},
	} {
		idxSwap := New(object.SHA1)
		for _, ie := range tc.init {
			if _, err := idxSwap.SetWithOptions(ie, SetOptions{ReplaceDirectoryFile: true}); err != nil {
				t.Fatalf("%s init: %v", tc.name, err)
			}
		}
		if _, err := idxSwap.SetBatch(tc.batch, SetOptions{ReplaceDirectoryFile: false}); err != nil {
			t.Fatalf("%s: SetBatch(ReplaceDirectoryFile=false) failed: %v", tc.name, err)
		}
		if idxSwap.EntryCount() != 2 {
			t.Fatalf("%s: EntryCount = %d, want 2 (%+v)", tc.name, idxSwap.EntryCount(), idxSwap.Entries())
		}
	}

	// Deterministic regression for multi-stage D/F replacement equivalence between SetBatch and sequential SetWithOptions:
	// displacing conflict stages 1 and 2 of "b" via "b/x" at stages 1 and 2 (and mixed exact-path + cross-path D/F)
	// preserves both displaced conflict stages in REUC.
	dfSeq := New(object.SHA1)
	_ = dfSeq.Set(Entry{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageMerged})
	_ = dfSeq.Set(Entry{Path: "b", Mode: object.ModeRegular, ID: id1, Stage: StageBase})
	_ = dfSeq.Set(Entry{Path: "b", Mode: object.ModeRegular, ID: id1, Stage: StageOurs})
	dfBatch := dfSeq.Clone()
	dfEntries := []Entry{
		{Path: "a", Mode: object.ModeExecutable, ID: id2, Stage: StageMerged},
		{Path: "b/x", Mode: object.ModeExecutable, ID: id2, Stage: StageBase},
		{Path: "b/x", Mode: object.ModeExecutable, ID: id2, Stage: StageOurs},
	}
	for _, de := range dfEntries {
		if _, err := dfSeq.SetWithOptions(de, SetOptions{ReplaceDirectoryFile: true}); err != nil {
			t.Fatalf("dfSeq.SetWithOptions(%+v): %v", de, err)
		}
	}
	if _, err := dfBatch.SetBatch(dfEntries, SetOptions{ReplaceDirectoryFile: true}); err != nil {
		t.Fatalf("dfBatch.SetBatch: %v", err)
	}
	if !dfBatch.EqualValue(dfSeq) {
		t.Fatalf("multi-stage D/F SetBatch != SetWithOptions:\ngot  reuc=%+v\nwant reuc=%+v", dfBatch.ResolveUndo(), dfSeq.ResolveUndo())
	}

	// Mixed exact-path + cross-path D/F in a single batch ("b"@StageBase + "b/x"@StageOurs over "b"@StageOurs).
	mixSeq := New(object.SHA1)
	_ = mixSeq.Set(Entry{Path: "b", Mode: object.ModeRegular, ID: id1, Stage: StageOurs})
	mixBatch := mixSeq.Clone()
	mixEntries := []Entry{
		{Path: "b", Mode: object.ModeExecutable, ID: id2, Stage: StageBase},
		{Path: "b/x", Mode: object.ModeExecutable, ID: id2, Stage: StageOurs},
	}
	for _, me := range mixEntries {
		if _, err := mixSeq.SetWithOptions(me, SetOptions{ReplaceDirectoryFile: true}); err != nil {
			t.Fatalf("mixSeq.SetWithOptions(%+v): %v", me, err)
		}
	}
	if _, err := mixBatch.SetBatch(mixEntries, SetOptions{ReplaceDirectoryFile: true}); err != nil {
		t.Fatalf("mixBatch.SetBatch: %v", err)
	}
	if !mixBatch.EqualValue(mixSeq) {
		t.Fatalf("mixed D/F SetBatch != SetWithOptions:\ngot  reuc=%+v\nwant reuc=%+v", mixBatch.ResolveUndo(), mixSeq.ResolveUndo())
	}

	// Partial D/F conflict-stage displacement followed by StageMerged resolution (or Resolve/Remove)
	// retains earlier displaced conflict stages alongside the newly resolved stage in REUC.
	stepSeq := New(object.SHA1)
	_ = stepSeq.Set(Entry{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageBase})
	_ = stepSeq.Set(Entry{Path: "a", Mode: object.ModeRegular, ID: id1, Stage: StageOurs})
	_ = stepSeq.Set(Entry{Path: "a/b", Mode: object.ModeRegular, ID: id1, Stage: StageTheirs})
	stepBatch := stepSeq.Clone()
	stepRemove := stepSeq.Clone()
	stepEntries := []Entry{
		{Path: "a/b", Mode: object.ModeExecutable, ID: id2, Stage: StageBase},
		{Path: "a", Mode: object.ModeExecutable, ID: id2, Stage: StageMerged},
	}
	for _, se := range stepEntries {
		if _, err := stepSeq.SetWithOptions(se, SetOptions{ReplaceDirectoryFile: true}); err != nil {
			t.Fatalf("stepSeq.SetWithOptions(%+v): %v", se, err)
		}
	}
	if _, err := stepBatch.SetBatch(stepEntries, SetOptions{ReplaceDirectoryFile: true}); err != nil {
		t.Fatalf("stepBatch.SetBatch: %v", err)
	}
	if !stepBatch.EqualValue(stepSeq) {
		t.Fatalf("step D/F + StageMerged SetBatch != SetWithOptions:\ngot  reuc=%+v\nwant reuc=%+v", stepBatch.ResolveUndo(), stepSeq.ResolveUndo())
	}
	if gotREUC := stepSeq.ResolveUndo(); len(gotREUC) != 1 || gotREUC[0].Stages[0].ID != id1 || gotREUC[0].Stages[1].ID != id1 {
		t.Fatalf("expected REUC[a] to retain both stage 1 and stage 2, got %+v", gotREUC)
	}
	if _, err := stepRemove.SetWithOptions(stepEntries[0], SetOptions{ReplaceDirectoryFile: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := stepRemove.Remove("a"); err != nil {
		t.Fatal(err)
	}
	if gotREUC := stepRemove.ResolveUndo(); len(gotREUC) != 1 || gotREUC[0].Stages[0].ID != id1 || gotREUC[0].Stages[1].ID != id1 {
		t.Fatalf("expected REUC[a] after partial D/F + Remove to retain both stage 1 and stage 2, got %+v", gotREUC)
	}

	var equalCacheTree func(a, b *CacheTree) bool
	equalCacheTree = func(a, b *CacheTree) bool {
		if (a == nil) != (b == nil) {
			return false
		}
		if a == nil {
			return true
		}
		if a.EntryCount != b.EntryCount || a.ID != b.ID || len(a.Subtrees) != len(b.Subtrees) {
			return false
		}
		for i := range a.Subtrees {
			if a.Subtrees[i].Name != b.Subtrees[i].Name || !equalCacheTree(a.Subtrees[i].Tree, b.Subtrees[i].Tree) {
				return false
			}
		}
		return true
	}

	// Property test: SetBatch on any valid conflict-free batch is order-independent (entries, REUC, CacheTree, and MutationResult)
	// and matches sequential SetWithOptions on entries, REUC, and CacheTree invalidation!
	rapid.Check(t, func(rt *rapid.T) {
		pool := []string{"a", "a-1", "a.1", "a/", "a/b", "a/b-1", "a/b/", "a/b/c", "a0", "b", "b/x", "c"}
		initIdx := New(object.SHA1)
		_ = initIdx.SetVersion(3)
		initCount := rapid.IntRange(0, 8).Draw(rt, "initCount")
		for range initCount {
			p := rapid.SampledFrom(pool).Draw(rt, "initPath")
			st := Stage(rapid.IntRange(0, 3).Draw(rt, "initStage"))
			mode := object.ModeRegular
			var flags Flags
			if strings.HasSuffix(p, "/") {
				mode = object.ModeDir
				st = StageMerged
				flags = Flags{SkipWorktree: true}
			}
			_, _ = initIdx.SetWithOptions(Entry{
				Path:  p,
				Mode:  mode,
				ID:    id1,
				Stage: st,
				Flags: flags,
			}, SetOptions{ReplaceDirectoryFile: true, AllowSparseDir: true})
		}
		initIdx.SetCacheTree(&CacheTree{
			EntryCount: initIdx.EntryCount(),
			ID:         id1,
			Subtrees: []CacheTreeSubtree{
				{Name: "a", Tree: &CacheTree{EntryCount: 1, ID: id2, Subtrees: []CacheTreeSubtree{{Name: "b", Tree: &CacheTree{EntryCount: 1, ID: id3}}}}},
				{Name: "b", Tree: &CacheTree{EntryCount: 1, ID: id2}},
			},
		})

		replaceDF := rapid.Bool().Draw(rt, "replaceDF")
		batchLen := rapid.IntRange(0, 6).Draw(rt, "batchLen")
		var batch []Entry
		for range batchLen {
			p := rapid.SampledFrom(pool).Draw(rt, "batchPath")
			st := Stage(rapid.IntRange(0, 3).Draw(rt, "batchStage"))
			mode := object.ModeExecutable
			var flags Flags
			oid := id2
			if strings.HasSuffix(p, "/") {
				mode = object.ModeDir
				st = StageMerged
				flags = Flags{SkipWorktree: true}
				oid = id3
			}
			cand := Entry{Path: p, Mode: mode, ID: oid, Stage: st, Flags: flags}
			// Keep generated batch internally conflict-free so sequential SetWithOptions is a valid oracle.
			conflictInBatch := false
			for _, prev := range batch {
				if prev.Path == cand.Path && (prev.Stage == cand.Stage || prev.Stage == StageMerged || cand.Stage == StageMerged) {
					conflictInBatch = true
					break
				}
				if prev.Stage == cand.Stage && PathsConflictAsDirFile(prev.Path, cand.Path) {
					conflictInBatch = true
					break
				}
			}
			if !conflictInBatch {
				batch = append(batch, cand)
			}
		}

		seqIdx := initIdx.Clone()
		batchIdx := initIdx.Clone()
		revBatchIdx := initIdx.Clone()
		opts := SetOptions{ReplaceDirectoryFile: replaceDF, AllowSparseDir: true}

		revBatch := slices.Clone(batch)
		slices.Reverse(revBatch)

		batchRes, batchErr := batchIdx.SetBatch(batch, opts)
		revBatchRes, revBatchErr := revBatchIdx.SetBatch(revBatch, opts)
		if (batchErr == nil) != (revBatchErr == nil) {
			rt.Fatalf("SetBatch order-dependent err: forward=%v reverse=%v", batchErr, revBatchErr)
		}
		if batchErr == nil {
			if !batchIdx.EqualValue(revBatchIdx) || !equalCacheTree(batchIdx.CacheTree(), revBatchIdx.CacheTree()) {
				rt.Fatalf("SetBatch order-dependent value/CacheTree: forward=%+v reverse=%+v", batchIdx.Entries(), revBatchIdx.Entries())
			}
			if !slices.Equal(batchRes.Added, revBatchRes.Added) ||
				!slices.Equal(batchRes.Updated, revBatchRes.Updated) ||
				!slices.Equal(batchRes.Removed, revBatchRes.Removed) {
				rt.Fatalf("SetBatch order-dependent MutationResult: forward=%+v reverse=%+v", batchRes, revBatchRes)
			}
		}

		// Order exact-path updates on existing paths ahead of new paths for the sequential SetWithOptions oracle.
		seqOrder := slices.Clone(batch)
		slices.SortStableFunc(seqOrder, func(a, b Entry) int {
			aEx := len(initIdx.PathEntries(a.Path)) > 0
			bEx := len(initIdx.PathEntries(b.Path)) > 0
			if aEx && !bEx {
				return -1
			}
			if !aEx && bEx {
				return 1
			}
			return 0
		})

		var seqErr error
		for _, e := range seqOrder {
			if _, err := seqIdx.SetWithOptions(e, opts); err != nil {
				seqErr = err
				break
			}
		}

		if batchErr != nil {
			if seqErr == nil {
				rt.Fatalf("SetBatch failed (%v) while sequential SetWithOptions succeeded (init=%+v batch=%+v replaceDF=%v)",
					batchErr, initIdx.Entries(), batch, replaceDF)
			}
			if !batchIdx.EqualValue(initIdx) {
				rt.Fatalf("failed SetBatch mutated receiver!")
			}
			return
		}
		if seqErr == nil {
			if !batchIdx.EqualValue(seqIdx) || !equalCacheTree(batchIdx.CacheTree(), seqIdx.CacheTree()) {
				rt.Fatalf("SetBatch index != sequential SetWithOptions:\ngot  entries=%+v reuc=%+v\nwant entries=%+v reuc=%+v",
					batchIdx.Entries(), batchIdx.ResolveUndo(), seqIdx.Entries(), seqIdx.ResolveUndo())
			}
		} else {
			// Simultaneous stage swap across existing D/F paths when replaceDF == false:
			// exact-path updates in batch replace existing stages at batch paths without
			// deleting any unrelated path, saving conflict stages to REUC iff resolved to stage 0.
			refSwapIdx := initIdx.Clone()
			for _, e := range batch {
				if e.Stage == StageMerged {
					existing := refSwapIdx.PathEntries(e.Path)
					refSwapIdx.saveConflictStagesToREUC(e.Path, existing)
					refSwapIdx.removeAllAtPath(e.Path, false)
				} else {
					refSwapIdx.removeStageAtPath(e.Path, StageMerged)
					refSwapIdx.removeStageAtPath(e.Path, e.Stage)
				}
			}
			for _, e := range batch {
				if _, err := refSwapIdx.SetWithOptions(e, SetOptions{ReplaceDirectoryFile: false, AllowSparseDir: true}); err != nil {
					rt.Fatalf("refSwapIdx SetWithOptions(%+v): %v", e, err)
				}
			}
			if !batchIdx.EqualValue(refSwapIdx) {
				rt.Fatalf("SetBatch swap != refSwapIdx:\ngot  entries=%+v reuc=%+v\nwant entries=%+v reuc=%+v",
					batchIdx.Entries(), batchIdx.ResolveUndo(), refSwapIdx.Entries(), refSwapIdx.ResolveUndo())
			}
		}
	})
}

func TestSetWithOptionsReplaceSparseDirNoDuplicateRemovedPaths(t *testing.T) {
	t.Parallel()
	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")

	idx := New(object.SHA1)
	if _, err := idx.SetWithOptions(Entry{
		Path:  "dir/",
		Mode:  object.ModeDir,
		ID:    id1,
		Stage: StageMerged,
		Flags: Flags{SkipWorktree: true},
	}, SetOptions{AllowSparseDir: true}); err != nil {
		t.Fatal(err)
	}
	res, err := idx.SetWithOptions(Entry{
		Path:  "dir",
		Mode:  object.ModeRegular,
		ID:    id2,
		Stage: StageMerged,
	}, SetOptions{ReplaceDirectoryFile: true})
	if err != nil {
		t.Fatalf("SetWithOptions(replace sparse dir/): %v", err)
	}
	if !slices.Equal(res.Removed, []string{"dir/"}) {
		t.Fatalf("Removed = %v, want [\"dir/\"] without duplicates", res.Removed)
	}
}
