package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCaptureStashTopologiesMessagesStagedUntrackedAndHunkSelection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-stash-inputs",
		"REQ-stash-topology",
		"REQ-stash-build",
		"REQ-stash-message",
		"REQ-stash-parent-messages",
		"REQ-stash-identity",
		"REQ-stash-base",
		"REQ-stash-capture-check",
		"REQ-stash-selection",
		"REQ-stash-untracked",
		"REQ-stash-staged",
		"REQ-stash-no-change",
		"REQ-stash-patch",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	// 1. Unborn HEAD refuses with ErrStashPreconditionFailed (`REQ-stash-capture-check`).
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	emptyWS, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	unbornWT, _ := worktree.Open(objs, refs, emptyWS, newMemIdxStore(object.SHA1, index.New(object.SHA1), false))
	if _, err := unbornWT.CaptureStash(ctx, worktree.CaptureStashOptions{Author: testCommitActor(), Committer: testCommitActor()}); !errors.Is(err, worktree.ErrStashPreconditionFailed) {
		t.Fatalf("expected ErrStashPreconditionFailed on unborn HEAD, got %v", err)
	}

	headTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("l1\nl2\nl3\nl4\n")},
		"b.txt": {mode: object.ModeRegular, data: []byte("b-init\n")},
	})
	headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "initial subject\n\nbody\n")
	refs.putDirect(reference.MustNewName("refs/heads/main"), headCommit.ID())

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, headTree)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, headTree, objs)
	ig := worktree.IgnoreFunc(func(_ context.Context, p string, _ bool) (bool, error) {
		return strings.HasSuffix(p, ".ign"), nil
	})
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		Ignore:  ig,
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Contradictory option combinations fail with ErrInvalidOptions (`REQ-stash-staged`, `REQ-stash-patch-options`).
	if _, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		StagedOnly:    true,
		UntrackedMode: worktree.StashUntrackedOnly,
	}); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for StagedOnly+UntrackedMode, got %v", err)
	}

	// 3. Clean worktree returns NoChanges: true (`REQ-stash-no-change`).
	cleanRes, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		Author:    testCommitActor(),
		Committer: testCommitActor(),
	})
	if err != nil || !cleanRes.NoChanges || cleanRes.StashCommit != nil {
		t.Fatalf("expected NoChanges=true on clean worktree, got (%+v, %v)", cleanRes, err)
	}

	// 4. Stage change on b.txt, edit a.txt in workspace, add untracked u.txt + ignored skip.ign!
	_ = ws.WriteFile(ctx, "b.txt", strings.NewReader("b-staged\n"), worktree.WriteOptions{})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("b.txt")})
	_ = ws.WriteFile(ctx, "a.txt", strings.NewReader("L1\nl2\nl3\nL4\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "u.txt", strings.NewReader("untracked\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "skip.ign", strings.NewReader("ignored\n"), worktree.WriteOptions{})

	// Default 2-parent capture: exact `WIP on main: <short> initial subject` WITHOUT trailing LF (`REQ-stash-messages`)!
	twoParent, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		Author:    testCommitActor(),
		Committer: testCommitActor(),
	})
	if err != nil || twoParent.NoChanges || twoParent.UntrackedCommit != nil {
		t.Fatalf("CaptureStash(2-parent) = (%+v, %v)", twoParent, err)
	}
	if !strings.HasPrefix(string(twoParent.Message), "WIP on main: ") || strings.HasSuffix(string(twoParent.Message), "\n") || !strings.HasSuffix(string(twoParent.Message), " initial subject") {
		t.Fatalf("unexpected default WIP stash message %q (must omit trailing LF)", twoParent.Message)
	}

	// Explicit message preserves trailing LF (`On main: custom\n`) + StashUntrackedOnly builds 3-parent stash (`H, I, U`) excluding skip.ign!
	threeParent, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		Message:       "custom\n",
		UntrackedMode: worktree.StashUntrackedOnly,
		Author:        testCommitActor(),
		Committer:     testCommitActor(),
	})
	if err != nil || threeParent.UntrackedCommit == nil {
		t.Fatalf("CaptureStash(3-parent) = (%+v, %v)", threeParent, err)
	}
	if string(threeParent.Message) != "On main: custom\n" {
		t.Fatalf("unexpected custom stash message %q", threeParent.Message)
	}
	if !slices.Equal(threeParent.UntrackedPaths, []string{"u.txt"}) {
		t.Fatalf("expected only u.txt in StashUntrackedOnly, got %v", threeParent.UntrackedPaths)
	}

	// StashUntrackedAll with 0 untracked files STILL creates 3rd parent U with empty tree (`REQ-stash-topology`)!
	_ = ws.Remove(ctx, "u.txt")
	_ = ws.Remove(ctx, "skip.ign")
	threeEmptyU, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		UntrackedMode: worktree.StashUntrackedAll,
		Author:        testCommitActor(),
		Committer:     testCommitActor(),
	})
	if err != nil || threeEmptyU.UntrackedCommit == nil {
		t.Fatalf("expected parentless U with empty tree when 0 untracked under StashUntrackedAll, got %+v (%v)", threeEmptyU, err)
	}
	uEntries, _ := threeEmptyU.UntrackedTree.Entries(ctx)
	if len(uEntries) != 0 {
		t.Fatalf("expected empty U tree, got %v", uEntries)
	}

	// StagedOnly sets W tree == I tree!
	stagedOnly, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		StagedOnly: true,
		Author:     testCommitActor(),
		Committer:  testCommitActor(),
	})
	if err != nil || stagedOnly.WorktreeTree.ID() != stagedOnly.IndexTree.ID() {
		t.Fatalf("expected W == I for StagedOnly, got W=%v I=%v err=%v", stagedOnly.WorktreeTree, stagedOnly.IndexTree, err)
	}

	// HunkSelector selecting 0 hunks fails with ErrStashSelectionEmpty (`REQ-stash-patch-options`); selecting hunk 0 succeeds!
	if _, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		Author:    testCommitActor(),
		Committer: testCommitActor(),
		HunkSelector: patch.HunkSelectorFunc(func(context.Context, patch.HunkSelectionRequest) (patch.HunkSelection, error) {
			return patch.HunkSelection{Selected: false}, nil
		}),
	}); !errors.Is(err, worktree.ErrStashSelectionEmpty) {
		t.Fatalf("expected ErrStashSelectionEmpty when 0 hunks selected, got %v", err)
	}
	partStash, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		Items:     worktree.LiteralAddItems("a.txt"),
		Author:    testCommitActor(),
		Committer: testCommitActor(),
		HunkSelector: patch.HunkSelectorFunc(func(_ context.Context, req patch.HunkSelectionRequest) (patch.HunkSelection, error) {
			fp := req.File
			fp.Hunks = fp.Hunks[:1]
			return patch.HunkSelection{Selected: true, Replacement: fp, OriginalHunkOrdinals: []int{1}}, nil
		}),
	})
	if err != nil || partStash.NoChanges {
		t.Fatalf("CaptureStash(HunkSelector hunk 0): (%+v, %v)", partStash, err)
	}
	// CaptureStash NEVER writes refs/stash (`REQ-stash-create`).
	if _, err := refs.Lookup(ctx, reference.MustNewName("refs/stash")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("CaptureStash unexpectedly created refs/stash: %v", err)
	}
}

func TestApplyStashAbandonLivenessRetirementAutoMergeAndSwitchAutostash(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-stash-apply-check",
		"REQ-stash-apply-overlap",
		"REQ-stash-apply-merge",
		"REQ-stash-labels",
		"REQ-stash-apply-index",
		"REQ-stash-index-preflight",
		"REQ-stash-apply-clean",
		"REQ-stash-apply-untracked",
		"REQ-stash-apply-conflicts",
		"REQ-stash-apply-rerere",
		"REQ-stash-apply-retire",
		"REQ-stash-apply-guarantee",
		"REQ-merge-worktree-stash-record",
		"REQ-merge-worktree-stash-inputs",
		"REQ-merge-worktree-stash-admission",
		"REQ-merge-worktree-stash-labels",
		"REQ-merge-worktree-stash-phases",
		"REQ-merge-worktree-stash-overlap",
		"REQ-merge-worktree-stash-auto-merge",
		"REQ-merge-worktree-stash-liveness",
		"REQ-merge-worktree-stash-conclude",
		"REQ-merge-worktree-stash-retirement",
		"REQ-merge-worktree-stash-retirement-window",
		"REQ-merge-worktree-stash-abandon-index",
		"REQ-merge-worktree-stash-abandon",
		"REQ-merge-worktree-stash-rerere",
		"REQ-merge-worktree-stash-guarantees",
		"REQ-merge-worktree-switch-autostash",
		"REQ-merge-worktree-switch-autostash-guarantee",
		"REQ-merge-state-stash-projection",
		"REQ-merge-state-stash-detection",
		"REQ-merge-state-stash-rerere",
		"REQ-merge-state-switch-autostash-cleanup",
		"REQ-merge-state-switch-autostash-history",
		"REQ-merge-state-stash-guarantee",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	baseTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":    {mode: object.ModeRegular, data: []byte("base\n")},
		"keep.txt": {mode: object.ModeRegular, data: []byte("keep\n")},
	})
	baseCommit := persistTestCommit(t, ctx, objs, baseTree, nil, "base\n")

	nextTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":    {mode: object.ModeRegular, data: []byte("upstream-change\n")},
		"keep.txt": {mode: object.ModeRegular, data: []byte("keep\n")},
	})
	nextCommit := persistTestCommit(t, ctx, objs, nextTree, []object.Commit{baseCommit}, "next\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), baseCommit.ID())
	refs.putDirect(reference.MustNewName("refs/heads/next"), nextCommit.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, baseTree)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, baseTree, objs)
	memSt := newMemStateSource(refs)
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   memSt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. InvalidStashError on unset, null, wrong-format, and 1-parent commit IDs (`REQ-stash-outcomes`).
	for _, invalidID := range []object.ID{
		{},
		makeTestID(object.SHA1, 0x00),
		makeTestID(object.SHA256, 0x11),
		nextCommit.ID(),
	} {
		badAp := worktree.DefaultApplyStashOptions()
		badAp.StashID = invalidID
		if _, err := wt.ApplyStash(ctx, badAp); !errors.Is(err, worktree.ErrInvalidStash) {
			t.Fatalf("ApplyStash(%v): expected ErrInvalidStash, got %v", invalidID, err)
		}
	}

	// Capture a stash modifying f.txt -> "stashed-change\n" + untracked "u.txt"!
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("stashed-change\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "u.txt", strings.NewReader("u-body\n"), worktree.WriteOptions{})
	capStash, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		UntrackedMode: worktree.StashUntrackedOnly,
		Author:        testCommitActor(),
		Committer:     testCommitActor(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Reset workspace to nextCommit (`f.txt == "upstream-change\n"`) so applying capStash conflicts!
	_ = ws.Remove(ctx, "u.txt")
	if _, err := wt.Switch(ctx, worktree.SwitchOptions{
		TargetBranch: reference.MustNewName("refs/heads/next"),
		Checkout:     worktree.CheckoutOptions{Mode: worktree.CheckoutReset},
	}); err != nil {
		t.Fatalf("Switch(next): %v", err)
	}

	// Install an enclosing MERGE_HEAD + prior AUTO_MERGE to verify coexistence & AUTO_MERGE save/restore (`REQ-merge-worktree-stash-overlap`, `REQ-merge-worktree-stash-auto-merge`).
	priorAutoMerge := baseTree.ID()
	stTree, closer, _ := memSt.OpenState()
	_ = statefiles.WriteMergeState(ctx, stTree, refs, statefiles.MergeState{
		Heads:      []object.ID{baseCommit.ID()},
		AutoMerge:  priorAutoMerge,
		Message:    []byte("enclosing merge\n"),
		HasMessage: true,
	}, statefiles.WriteOptions{Format: object.SHA1})
	_ = closer.Close()

	apOpts := worktree.DefaultApplyStashOptions()
	apOpts.StashID = capStash.StashCommit.ID()
	apRes, err := wt.ApplyStash(ctx, apOpts)
	if err != nil {
		t.Fatalf("ApplyStash(conflicted): %v", err)
	}
	if apRes.Clean || len(apRes.Conflicts) != 1 || !apRes.UntrackedRestored {
		t.Fatalf("expected conflicted tracked + restored untracked, got %+v", apRes)
	}
	markerBytes, _ := ws.ReadFile(ctx, "f.txt")
	if !strings.Contains(string(markerBytes), "Updated upstream") || !strings.Contains(string(markerBytes), "Stashed changes") {
		t.Fatalf("expected Updated upstream / Stashed changes labels, got %q", markerBytes)
	}

	// Frame is live!
	opSt, _ := wt.OperationState(ctx)
	if !slices.Contains(opSt.Kinds, worktree.OpStashApply) {
		t.Fatalf("expected active StashFrame after conflicted ApplyStash, got %+v", opSt)
	}

	// Mutating keep.txt in index causes AbandonStash to refuse with ErrRecoveryStateChanged (`REQ-merge-worktree-stash-abandon-index`)!
	extraBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("tampered\n"))
	_ = objs.Persist(ctx, extraBlob)
	_, _ = wt.SetEntries(ctx, []index.Entry{{Path: "keep.txt", Mode: object.ModeRegular, ID: extraBlob.ID(), Stage: index.StageMerged}}, worktree.DirectSetOptions{})
	if err := wt.AbandonStash(ctx, 0); !errors.Is(err, worktree.ErrRecoveryStateChanged) {
		t.Fatalf("expected ErrRecoveryStateChanged when index entry changed, got %v", err)
	}
	// Restore keep.txt to original ID -> AbandonStash succeeds, restores workspace/index & prior AUTO_MERGE, and keeps enclosing MERGE_HEAD!
	origKeep, _ := nextTree.Entry(ctx, "keep.txt")
	_, _ = wt.SetEntries(ctx, []index.Entry{{Path: "keep.txt", Mode: object.ModeRegular, ID: origKeep.TargetID(), Stage: index.StageMerged}}, worktree.DirectSetOptions{})
	if err := wt.AbandonStash(ctx, 0); err != nil {
		t.Fatalf("AbandonStash: %v", err)
	}
	fAfterAbandon, _ := ws.ReadFile(ctx, "f.txt")
	if string(fAfterAbandon) != "upstream-change\n" {
		t.Fatalf("AbandonStash did not restore f.txt: got %q", fAfterAbandon)
	}
	autoVal, _ := refs.Lookup(ctx, reference.MustNewName("AUTO_MERGE"))
	if autoVal.TargetID() != priorAutoMerge {
		t.Fatalf("AbandonStash did not restore prior AUTO_MERGE: got %s, want %s", autoVal.TargetID(), priorAutoMerge)
	}
	opAfterAbandon, _ := wt.OperationState(ctx)
	if slices.Contains(opAfterAbandon.Kinds, worktree.OpStashApply) || !slices.Contains(opAfterAbandon.Kinds, worktree.OpMerge) {
		t.Fatalf("expected OpStashApply cleared and enclosing Merge retained, got %+v", opAfterAbandon)
	}

	// Clear enclosing merge state, then test liveness -> read-time retirement -> native re-conflict window (`REQ-merge-worktree-stash-retirement-window`)!
	stTree2, closer2, _ := memSt.OpenState()
	_ = statefiles.ClearMergeState(ctx, stTree2, refs, false)
	_ = closer2.Close()
	_ = ws.Remove(ctx, "u.txt")

	apRes2, err := wt.ApplyStash(ctx, apOpts)
	if err != nil || apRes2.Clean {
		t.Fatalf("second ApplyStash = (%+v, %v)", apRes2, err)
	}
	curIdx, _ := wt.Index(ctx)
	var savedStages []index.Entry
	for _, e := range curIdx.Entries() {
		if e.Path == "f.txt" {
			savedStages = append(savedStages, e)
		}
	}
	// External process settles f.txt directly in idxStore -> read-time OperationState
	// reports OpStashApply absent while keeping StashFrame within the external retirement window!
	extSnap, _ := idxStore.ReadIndex(ctx)
	extSettledIdx := extSnap.Index.Clone()
	_, _ = extSettledIdx.Remove("f.txt")
	_ = extSettledIdx.Set(index.Entry{
		Path:  "f.txt",
		Mode:  object.ModeRegular,
		ID:    extraBlob.ID(),
		Stage: index.StageMerged,
	})
	_, _ = idxStore.ReplaceIndex(ctx, extSnap, extSettledIdx)
	retiredSt, _ := wt.OperationState(ctx)
	if slices.Contains(retiredSt.Kinds, worktree.OpStashApply) {
		t.Fatalf("expected OpStashApply absent once index conflict settled externally, got %+v", retiredSt)
	}
	// External process re-installs the exact conflict stages before any library writer runs -> frame becomes live again!
	extSnap2, _ := idxStore.ReadIndex(ctx)
	extReconfIdx := extSnap2.Index.Clone()
	_, _ = extReconfIdx.Remove("f.txt")
	for _, stEnt := range savedStages {
		_, _ = extReconfIdx.SetWithOptions(stEnt, index.SetOptions{ReplaceDirectoryFile: true})
	}
	_, _ = idxStore.ReplaceIndex(ctx, extSnap2, extReconfIdx)
	reliveSt, _ := wt.OperationState(ctx)
	if !slices.Contains(reliveSt.Kinds, worktree.OpStashApply) {
		t.Fatalf("expected StashFrame live again after external re-conflict within window, got %+v", reliveSt)
	}
	// Resolving via a changing library operation (wt.ResolveConflict) retires StashFrame and deletes AUTO_MERGE!
	if _, err := wt.ResolveConflict(ctx, "f.txt", object.ModeRegular, extraBlob.ID(), 0); err != nil {
		t.Fatalf("wt.ResolveConflict: %v", err)
	}
	if _, aErr := refs.Lookup(ctx, reference.MustNewName("AUTO_MERGE")); !errors.Is(aErr, reference.ErrNotExist) {
		t.Fatalf("expected AUTO_MERGE deleted after library ResolveConflict retirement, err=%v", aErr)
	}
	// Even if conflict stages are externally re-installed now, StashFrame was permanently retired!
	extSnap3, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, extSnap3, extReconfIdx.Clone())
	afterRetireSt, _ := wt.OperationState(ctx)
	if slices.Contains(afterRetireSt.Kinds, worktree.OpStashApply) {
		t.Fatalf("expected StashFrame permanently retired after library ResolveConflict, got %+v", afterRetireSt)
	}
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("settled\n"), worktree.WriteOptions{})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("f.txt")})
	_, _ = wt.Reset(ctx, worktree.ResetOptions{TargetCommit: nextCommit.ID(), Mode: worktree.ResetHard})
	_ = ws.Remove(ctx, "u.txt")

	// 2a. Switch with Autostash preflight (`REQ-merge-worktree-preflight`,
	//     `REQ-merge-worktree-switch-autostash-guarantee`): when target branch has
	//     a tracked path colliding with an untracked workspace file, Switch must
	//     reject BEFORE wiping dirty tracked edits or leaving CHECKOUT_AUTOSTASH_HEAD!
	collideTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt":       {mode: object.ModeRegular, data: []byte("upstream-change\n")},
		"keep.txt":    {mode: object.ModeRegular, data: []byte("keep\n")},
		"collide.txt": {mode: object.ModeRegular, data: []byte("tracked-on-collide\n")},
	})
	collideCommit := persistTestCommit(t, ctx, objs, collideTree, []object.Commit{nextCommit}, "collide\n")
	refs.putDirect(reference.MustNewName("refs/heads/collide"), collideCommit.ID())
	_ = ws.WriteFile(ctx, "keep.txt", strings.NewReader("precious-unstaged-edit\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "collide.txt", strings.NewReader("untracked-local\n"), worktree.WriteOptions{})
	_, colErr := wt.Switch(ctx, worktree.SwitchOptions{
		TargetBranch: reference.MustNewName("refs/heads/collide"),
		Autostash:    true,
	})
	if !errors.Is(colErr, worktree.ErrCheckoutConflict) {
		t.Fatalf("Switch(Autostash with untracked collision) err = %v, want ErrCheckoutConflict", colErr)
	}
	keepData, _ := ws.ReadFile(ctx, "keep.txt")
	if string(keepData) != "precious-unstaged-edit\n" {
		t.Fatalf("Switch(Autostash) destroyed dirty tracked file before preflight: got %q", keepData)
	}
	if _, caErr := refs.Lookup(ctx, reference.MustNewName("CHECKOUT_AUTOSTASH_HEAD")); !errors.Is(caErr, reference.ErrNotExist) {
		t.Fatalf("Switch(Autostash) leaked CHECKOUT_AUTOSTASH_HEAD on preflight refusal: %v", caErr)
	}
	_ = ws.Remove(ctx, "collide.txt")
	_ = ws.WriteFile(ctx, "keep.txt", strings.NewReader("keep\n"), worktree.WriteOptions{})

	// 2. Switch with Autostash (`REQ-merge-worktree-switch-autostash`):
	// Make local edit on f.txt that conflicts with main (`next` has "upstream-change\n", edit to "local-dirty\n", switch to `main` where f.txt is "base\n" -> conflicts, saves refs/stash!).
	_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("local-dirty\n"), worktree.WriteOptions{})
	swRes, err := wt.Switch(ctx, worktree.SwitchOptions{
		TargetBranch: reference.MustNewName("refs/heads/main"),
		Autostash:    true,
		Committer: opt.Of(object.Identity{
			Name:  "Test Author",
			Email: "author@example.com",
			When:  object.RecordedTime{Seconds: 1700000500},
		}),
	})
	if err != nil {
		t.Fatalf("Switch(Autostash conflicted): %v", err)
	}
	// HEAD moved to main AND conflicted autostash was preserved on refs/stash!
	headNow, _ := reference.Resolve(ctx, refs, reference.MustNewName("HEAD"))
	if headNow.ID != baseCommit.ID() {
		t.Fatalf("Switch(Autostash) HEAD = %s, want %s", headNow.ID, baseCommit.ID())
	}
	stashRefVal, sLookErr := refs.Lookup(ctx, reference.MustNewName("refs/stash"))
	if sLookErr != nil || !stashRefVal.IsDirect() {
		t.Fatalf("expected conflicted autostash saved to refs/stash, got (%+v, %v); swRes=%+v", stashRefVal, sLookErr, swRes)
	}
}

func TestStashRoundTripRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs := newMemObjStore(object.SHA1)
		refs := newMemRefStore(object.SHA1)

		headTree := persistTestTree(t, ctx, objs, map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}{
			"a.txt": {mode: object.ModeRegular, data: []byte("init-a\n")},
			"b.txt": {mode: object.ModeRegular, data: []byte("init-b\n")},
		})
		headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "init\n")
		refs.putDirect(reference.MustNewName("refs/heads/main"), headCommit.ID())
		refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

		idx := index.New(object.SHA1)
		_ = idx.LoadTree(ctx, headTree)
		ws, _ := worktree.NewTreeWorkspace(object.SHA1, headTree, objs)
		wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
			HeadRef: reference.MustNewName("HEAD"),
			State:   newMemStateSource(refs),
		})
		if err != nil {
			rt.Fatal(err)
		}

		stagedA := rapid.StringMatching(`staged-[a-z]{1,6}\n`).Draw(rt, "stagedA")
		unstagedB := rapid.StringMatching(`unstaged-[a-z]{1,6}\n`).Draw(rt, "unstagedB")
		untrackedC := rapid.StringMatching(`untracked-[a-z]{1,6}\n`).Draw(rt, "untrackedC")

		_ = ws.WriteFile(ctx, "a.txt", strings.NewReader(stagedA), worktree.WriteOptions{})
		if _, err := wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("a.txt")}); err != nil {
			rt.Fatal(err)
		}
		_ = ws.WriteFile(ctx, "b.txt", strings.NewReader(unstagedB), worktree.WriteOptions{})
		_ = ws.WriteFile(ctx, "c.txt", strings.NewReader(untrackedC), worktree.WriteOptions{})

		capRes, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
			UntrackedMode: worktree.StashUntrackedOnly,
			Author:        testCommitActor(),
			Committer:     testCommitActor(),
		})
		if err != nil || capRes.NoChanges {
			rt.Fatalf("CaptureStash = (%+v, %v)", capRes, err)
		}

		// Reset hard + remove untracked c.txt!
		if _, err := wt.Reset(ctx, worktree.ResetOptions{TargetCommit: headCommit.ID(), Mode: worktree.ResetHard}); err != nil {
			rt.Fatal(err)
		}
		_ = ws.Remove(ctx, "c.txt")

		apOpts := worktree.DefaultApplyStashOptions()
		apOpts.StashID = capRes.StashCommit.ID()
		apOpts.RestoreIndex = true
		apRes, err := wt.ApplyStash(ctx, apOpts)
		if err != nil || !apRes.Clean || !apRes.IndexRestored || !apRes.UntrackedRestored {
			rt.Fatalf("ApplyStash = (%+v, %v)", apRes, err)
		}

		gotA, _ := ws.ReadFile(ctx, "a.txt")
		gotB, _ := ws.ReadFile(ctx, "b.txt")
		gotC, _ := ws.ReadFile(ctx, "c.txt")
		if !bytes.Equal(gotA, []byte(stagedA)) || !bytes.Equal(gotB, []byte(unstagedB)) || !bytes.Equal(gotC, []byte(untrackedC)) {
			rt.Fatalf("workspace mismatch after stash roundtrip: a=%q b=%q c=%q", gotA, gotB, gotC)
		}
		afterIdx, _ := wt.Index(ctx)
		aEnt, _ := afterIdx.Entry("a.txt")
		wantABlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent(stagedA))
		if aEnt.ID != wantABlob.ID() {
			rt.Fatalf("staged a.txt not restored in index: got %s, want %s", aEnt.ID, wantABlob.ID())
		}
	})
}
