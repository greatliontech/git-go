package worktree_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestReachabilityRootsConformance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-roots",
		"REQ-worktree-barrier",
		"REQ-merge-worktree-roots",
		"REQ-merge-worktree-root-barrier",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	rawStore := newMemRefStore(object.SHA1)
	// Wrap with a refs/* scan filter so we prove ReachabilityRoots uses reference.RawView!
	filteredRefs := rawStore.WithValidator(refsOnlyScanValidator{})

	headCommit := makeTestID(object.SHA1, 0x01)
	tagID := makeTestID(object.SHA1, 0x02)
	peeledCommit := makeTestID(object.SHA1, 0x03)
	pseudoCherryPick := makeTestID(object.SHA1, 0x04)
	reflogOld := makeTestID(object.SHA1, 0x05)
	reflogNew := makeTestID(object.SHA1, 0x06)
	extraTempRoot := makeTestID(object.SHA1, 0x07)
	stage0Blob := makeTestID(object.SHA1, 0x08)
	stage2ConflictBlob := makeTestID(object.SHA1, 0x09)
	reucBaseBlob := makeTestID(object.SHA1, 0x0a)
	reucSymlinkBlob := makeTestID(object.SHA1, 0x0b)
	opStateOrigHead := makeTestID(object.SHA1, 0x0c)
	opStateAutostash := makeTestID(object.SHA1, 0x0d)

	// Submodule gitlinks (0160000) and IntentToAdd placeholders MUST be excluded!
	submoduleCommit := makeTestID(object.SHA1, 0xe1)
	reucSubmoduleCommit := makeTestID(object.SHA1, 0xe2)
	itaPlaceholder := makeTestID(object.SHA1, 0xe3)

	rawStore.putDirect(reference.MustNewName("refs/heads/main"), headCommit)
	rawStore.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	rawStore.putSymbolic(reference.MustNewName("refs/SymbolicDangling"), reference.MustNewName("refs/heads/nonexistent"))
	rawStore.putPeeled(reference.MustNewName("refs/tags/v1.0"), tagID, peeledCommit)
	rawStore.putDirect(reference.MustNewName("CHERRY_PICK_HEAD"), pseudoCherryPick)
	rawStore.putHistory(reference.MustNewName("HEAD"), reflog.Entry{
		OldID: reflogOld,
		NewID: reflogNew,
	})
	rawStore.setExtraRoots(extraTempRoot)

	idx := index.New(object.SHA1)
	if err := idx.Set(index.Entry{
		Path:  "file.txt",
		Mode:  object.ModeRegular,
		ID:    stage0Blob,
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Set(index.Entry{
		Path:  "conflict.txt",
		Mode:  object.ModeRegular,
		ID:    stage2ConflictBlob,
		Stage: index.StageOurs,
	}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Set(index.Entry{
		Path:  "submod",
		Mode:  object.ModeGitlink,
		ID:    submoduleCommit,
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Set(index.Entry{
		Path:  "intent.txt",
		Mode:  object.ModeRegular,
		ID:    itaPlaceholder,
		Stage: index.StageMerged,
		Flags: index.Flags{IntentToAdd: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := idx.SetResolveUndo([]index.ResolveUndoEntry{
		{
			Path: "resolved.txt",
			Stages: [3]index.ResolveUndoStage{
				{Mode: object.ModeRegular, ID: reucBaseBlob},
				{Mode: object.ModeSymlink, ID: reucSymlinkBlob},
				{},
			},
		},
		{
			Path: "resolved-submod",
			Stages: [3]index.ResolveUndoStage{
				{Mode: object.ModeGitlink, ID: reucSubmoduleCommit},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	nullSHA1, _ := object.SHA1.NullID()
	stateSrc := worktree.NewMemStateSource(worktree.OperationSummary{
		Kinds: []worktree.OperationKind{"rebase"},
		ReachabilityRoots: []object.ID{
			opStateOrigHead,
			opStateAutostash,
			opStateOrigHead, // duplicate
			nullSHA1,        // null ID ignored
			{},              // unset ID ignored
		},
	})

	wt, err := worktree.OpenWithOptions(objs, filteredRefs, nil, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   stateSrc,
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := wt.RootSource().Roots(ctx)
	if err != nil {
		t.Fatalf("RootSource().Roots: %v", err)
	}

	// Format-mismatched root IDs MUST fail with *object.FormatMismatchError rather than silently dropping!
	wrongFmtID := makeTestID(object.SHA256, 0x99)
	stateSrc.SetState(worktree.OperationSummary{
		Kinds:             []worktree.OperationKind{"rebase"},
		ReachabilityRoots: []object.ID{opStateOrigHead, wrongFmtID},
	})
	var fmtErr *object.FormatMismatchError
	if _, err := wt.ReachabilityRoots(ctx); !errors.Is(err, object.ErrFormatMismatch) || !errors.As(err, &fmtErr) || fmtErr.Expected != object.SHA1 || fmtErr.Actual != object.SHA256 || fmtErr.ID != wrongFmtID {
		t.Fatalf("ReachabilityRoots(wrong-format state root) = %v (%#v), want FormatMismatchError(SHA1 vs SHA256, %s)", err, fmtErr, wrongFmtID)
	}
	stateSrc.SetState(worktree.OperationSummary{Kinds: []worktree.OperationKind{"rebase"}})

	rawStore.setExtraRoots(wrongFmtID)
	if _, err := wt.ReachabilityRoots(ctx); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ReachabilityRoots(wrong-format ExtraRoots) = %v, want ErrFormatMismatch", err)
	}
	rawStore.setExtraRoots(extraTempRoot)

	want := object.NormalizeIDSet([]object.ID{
		headCommit,
		tagID,
		peeledCommit,
		pseudoCherryPick,
		reflogOld,
		reflogNew,
		extraTempRoot,
		stage0Blob,
		stage2ConflictBlob,
		reucBaseBlob,
		reucSymlinkBlob,
		opStateOrigHead,
		opStateAutostash,
	})
	if !slices.Equal(got, want) {
		t.Fatalf("ReachabilityRoots mismatch:\n got: %v\nwant: %v", got, want)
	}
	for _, forbidden := range []object.ID{submoduleCommit, reucSubmoduleCommit, itaPlaceholder} {
		if slices.Contains(got, forbidden) {
			t.Fatalf("ReachabilityRoots falsely retained excluded ID %s", forbidden)
		}
	}
}

func TestReachabilityRootsHeadHiddenFromScanUnbornCycleAndCancel(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	// Simulate a partitioned store whose Each("") scans only refs/* while Lookup("HEAD") works.
	refs.state.hideOutside = true

	// Absent HEAD (steps == 0 -> reference.ErrNotExist) must be tolerated cleanly.
	wt, err := worktree.Open(objs, refs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	roots, err := wt.ReachabilityRoots(ctx)
	if err != nil || len(roots) != 0 {
		t.Fatalf("absent HEAD roots = (%v, %v), want empty", roots, err)
	}

	detachedID := makeTestID(object.SHA1, 0x55)
	refs.putDirect(reference.MustNewName("HEAD"), detachedID)

	roots, err = wt.ReachabilityRoots(ctx)
	if err != nil || !slices.Equal(roots, []object.ID{detachedID}) {
		t.Fatalf("detached HEAD outside Each scan: got (%v, %v), want [%s]", roots, err, detachedID)
	}

	// Unborn HEAD (symbolic -> absent branch) succeeds with empty roots.
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/unborn"))
	roots, err = wt.ReachabilityRoots(ctx)
	if err != nil || len(roots) != 0 {
		t.Fatalf("unborn HEAD roots = (%v, %v), want empty", roots, err)
	}

	// Symbolic reference cycle MUST propagate reference.ErrUnresolvable (never silently drop!).
	refs.putSymbolic(reference.MustNewName("refs/heads/a"), reference.MustNewName("refs/heads/b"))
	refs.putSymbolic(reference.MustNewName("refs/heads/b"), reference.MustNewName("refs/heads/a"))
	if _, err := wt.ReachabilityRoots(ctx); !errors.Is(err, reference.ErrUnresolvable) {
		t.Fatalf("cyclic symref error = %v, want reference.ErrUnresolvable", err)
	}

	// Corrupt reference MUST propagate reference.ErrCorrupt.
	corruptRefs := newMemRefStore(object.SHA1)
	corruptRefs.putBroken("refs/heads/corrupt", "bad hex")
	corruptWT, err := worktree.Open(objs, corruptRefs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := corruptWT.ReachabilityRoots(ctx); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("corrupt ref error = %v, want reference.ErrCorrupt", err)
	}

	// Cancelled context fails immediately before reading stores.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := wt.ReachabilityRoots(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ReachabilityRoots = %v, want context.Canceled", err)
	}
}

func TestReachabilityRootsRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs := newMemObjStore(object.SHA1)
		refs := newMemRefStore(object.SHA1)
		idx := index.New(object.SHA1)
		var expected []object.ID

		// HEAD state: 0=absent, 1=unborn, 2=detached, 3=attached
		switch rapid.IntRange(0, 3).Draw(rt, "headMode") {
		case 1:
			refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/unborn"))
		case 2:
			id := makeTestID(object.SHA1, rapid.ByteRange(1, 40).Draw(rt, "detachedSeed"))
			refs.putDirect(reference.MustNewName("HEAD"), id)
			expected = append(expected, id)
		case 3:
			id := makeTestID(object.SHA1, rapid.ByteRange(41, 80).Draw(rt, "branchSeed"))
			refs.putDirect(reference.MustNewName("refs/heads/main"), id)
			refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
			expected = append(expected, id)
		}

		// Index entries (regular, executable, symlink, gitlink)
		numEntries := rapid.IntRange(0, 5).Draw(rt, "numEntries")
		for i := range numEntries {
			mode := rapid.SampledFrom([]object.Mode{
				object.ModeRegular,
				object.ModeExecutable,
				object.ModeSymlink,
				object.ModeGitlink,
			}).Draw(rt, "entryMode")
			id := makeTestID(object.SHA1, byte(81+i*2)+rapid.ByteRange(0, 1).Draw(rt, "idJit"))
			ita := mode != object.ModeGitlink && rapid.Bool().Draw(rt, "ita")
			path := []string{"f0", "f1", "f2", "f3", "f4"}[i]
			if err := idx.Set(index.Entry{
				Path:  path,
				Mode:  mode,
				ID:    id,
				Stage: index.StageMerged,
				Flags: index.Flags{IntentToAdd: ita},
			}); err != nil {
				rt.Fatal(err)
			}
			if mode != object.ModeGitlink && !ita {
				expected = append(expected, id)
			}
		}

		// REUC records (regular/symlink vs gitlink)
		if rapid.Bool().Draw(rt, "hasREUC") {
			reucMode := rapid.SampledFrom([]object.Mode{
				object.ModeRegular,
				object.ModeSymlink,
				object.ModeGitlink,
			}).Draw(rt, "reucMode")
			reucID := makeTestID(object.SHA1, rapid.ByteRange(150, 200).Draw(rt, "reucSeed"))
			if err := idx.SetResolveUndo([]index.ResolveUndoEntry{
				{
					Path:   "undo-path",
					Stages: [3]index.ResolveUndoStage{{Mode: reucMode, ID: reucID}},
				},
			}); err != nil {
				rt.Fatal(err)
			}
			if reucMode != object.ModeGitlink {
				expected = append(expected, reucID)
			}
		}

		// Operation state roots
		var opRoots []object.ID
		if rapid.Bool().Draw(rt, "hasOpRoot") {
			opID := makeTestID(object.SHA1, rapid.ByteRange(201, 250).Draw(rt, "opSeed"))
			opRoots = append(opRoots, opID)
			expected = append(expected, opID)
		}

		wt, err := worktree.OpenWithOptions(objs, refs, nil, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
			HeadRef: reference.MustNewName("HEAD"),
			State:   worktree.NewMemStateSource(worktree.OperationSummary{ReachabilityRoots: opRoots}),
		})
		if err != nil {
			rt.Fatal(err)
		}
		got, err := wt.ReachabilityRoots(ctx)
		if err != nil {
			rt.Fatalf("ReachabilityRoots: %v", err)
		}
		want := object.NormalizeIDSet(expected)
		if !slices.Equal(got, want) {
			rt.Fatalf("got %v, want %v", got, want)
		}
	})
}
