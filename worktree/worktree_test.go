package worktree_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOpenAndOptionsValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-parts",
		"REQ-worktree-explicit",
		"REQ-worktree-unavailable",
	)

	def := worktree.DefaultOptions()
	if def.HeadRef.String() != "HEAD" || def.Locked || def.Unreachable || def.ID != "" || def.Path != "" {
		t.Fatalf("unexpected DefaultOptions(): %+v", def)
	}
	var zero worktree.Options
	if !zero.HeadRef.IsZero() {
		t.Fatalf("expected zero Options.HeadRef to be unset, got %q", zero.HeadRef)
	}

	objsSHA1 := newMemObjStore(object.SHA1)
	refsSHA1 := newMemRefStore(object.SHA1)
	objsSHA256 := newMemObjStore(object.SHA256)
	refsSHA256 := newMemRefStore(object.SHA256)
	idxStoreSHA256 := newMemIdxStore(object.SHA256, nil, false)

	if _, err := worktree.Open(nil, refsSHA1, nil, nil); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil objs error = %v, want object.ErrCapabilityUnavailable", err)
	}
	if _, err := worktree.Open(objsSHA1, nil, nil, nil); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("nil refs error = %v, want reference.ErrCapabilityUnavailable", err)
	}
	if _, err := worktree.Open(newMemObjStore(object.FormatUnset), refsSHA1, nil, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("invalid objs format error = %v, want object.ErrInvalidID", err)
	}
	if _, err := worktree.Open(objsSHA1, newMemRefStore(object.FormatUnset), nil, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("invalid refs format error = %v, want object.ErrInvalidID", err)
	}
	if _, err := worktree.Open(objsSHA1, refsSHA256, nil, nil); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("refs format mismatch error = %v, want object.ErrFormatMismatch", err)
	}
	if _, err := worktree.Open(objsSHA1, refsSHA1, nil, idxStoreSHA256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("IndexStore format mismatch error = %v, want object.ErrFormatMismatch", err)
	}
	if _, err := worktree.Open(objsSHA1, refsSHA1, nil, newMemIdxStore(object.FormatUnset, nil, false)); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("invalid IndexStore format error = %v, want object.ErrInvalidID", err)
	}
	wsSHA256, err := worktree.NewTreeWorkspace(object.SHA256, nil, objsSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if wsSHA256.Format() != object.SHA256 {
		t.Fatalf("TreeWorkspace.Format() = %q, want sha256", wsSHA256.Format())
	}
	if _, err := worktree.Open(objsSHA1, refsSHA1, wsSHA256, nil); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Workspace format mismatch error = %v, want object.ErrFormatMismatch", err)
	}
	if _, err := worktree.Open(objsSHA1, refsSHA1, unsetFormatWorkspace{Workspace: wsSHA256}, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("invalid Workspace format error = %v, want object.ErrInvalidID", err)
	}
	if _, err := worktree.OpenWithOptions(objsSHA1, refsSHA1, nil, nil, worktree.Options{
		HeadRef: reference.RawName("bad\nref"),
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("invalid HeadRef error = %v, want reference.ErrInvalidName", err)
	}

	// Unlocked worktree ignores stray LockReason; unreachable worktree with nil Workspace remains readable (REQ-worktree-unavailable).
	wtUnlocked, err := worktree.OpenWithOptions(objsSHA256, refsSHA256, nil, nil, worktree.Options{
		ID:          "wt-1",
		Path:        "/mnt/unmounted/wt-1",
		HeadRef:     reference.MustNewName("HEAD"),
		Locked:      false,
		LockReason:  "stale-reason",
		Unreachable: true,
	})
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	if locked, reason := wtUnlocked.Locked(); locked || reason != "" {
		t.Fatalf("Locked() on unlocked worktree = (%v, %q), want (false, \"\")", locked, reason)
	}
	if wtUnlocked.Reachable() {
		t.Fatal("expected Reachable() == false when Unreachable: true")
	}
	if wtUnlocked.Workspace() != nil || wtUnlocked.ID() != "wt-1" || wtUnlocked.Path() != "/mnt/unmounted/wt-1" || wtUnlocked.Format() != object.SHA256 {
		t.Fatalf("unexpected accessors on wtUnlocked")
	}

	wtLocked, err := worktree.OpenWithOptions(objsSHA1, refsSHA1, nil, nil, worktree.Options{
		Locked:     true,
		LockReason: "portable SSD",
	})
	if err != nil {
		t.Fatal(err)
	}
	if locked, reason := wtLocked.Locked(); !locked || reason != "portable SSD" {
		t.Fatalf("Locked() = (%v, %q), want (true, \"portable SSD\")", locked, reason)
	}
}

func TestMainAndLinkedViewsReadOnlySemanticsAndOwnUpdate(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-view-main",
		"REQ-worktree-view-linked",
		"REQ-worktree-reads",
		"REQ-worktree-base-rename",
		"REQ-worktree-own-update",
		"REQ-worktree-outcomes",
		"REQ-worktree-truthful",
		"REQ-worktree-live",
		"REQ-worktree-concurrent",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	repoRefs := newMemRefStore(object.SHA1)
	linkedPriv := newMemRefStore(object.SHA1)
	linkedView := &linkedWorktreeRefView{private: linkedPriv, shared: repoRefs}

	mainCommit := makeTestID(object.SHA1, 0x10)
	featCommit := makeTestID(object.SHA1, 0x20)
	privNote := makeTestID(object.SHA1, 0x30)

	repoRefs.putDirect(reference.MustNewName("refs/heads/main"), mainCommit)
	repoRefs.putDirect(reference.MustNewName("refs/heads/feature"), featCommit)
	repoRefs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	linkedPriv.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/feature"))
	linkedPriv.putDirect(reference.MustNewName("refs/worktree/local"), privNote)

	wsMain, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	mainWT, err := worktree.Open(objs, repoRefs, wsMain, nil)
	if err != nil {
		t.Fatal(err)
	}

	// REQ-worktree-view-main: main worktree shares repository's own reference view.
	if mainWT.References() != repoRefs {
		t.Fatal("main worktree view must be the repository's own reference store")
	}

	// REQ-worktree-view-linked: linked worktree isolates HEAD and refs/worktree/* while sharing refs/heads/*.
	linkedIdx := index.New(object.SHA1)
	if err := linkedIdx.Set(index.Entry{
		Path:  "staged.txt",
		Mode:  object.ModeRegular,
		ID:    makeTestID(object.SHA1, 0x44),
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatal(err)
	}
	idxStore := newMemIdxStore(object.SHA1, linkedIdx, true)
	ig := worktree.IgnoreFunc(func(_ context.Context, p string, _ bool) (bool, error) {
		return strings.HasSuffix(p, ".tmp"), nil
	})
	fl := worktree.FilterFunc(nil)
	stateSrc := worktree.NewMemStateSource(worktree.OperationSummary{
		Kinds: []worktree.OperationKind{"merge"},
	})

	linkedWT, err := worktree.OpenWithOptions(objs, linkedView, nil, idxStore, worktree.Options{
		ID:      "linked-1",
		HeadRef: reference.MustNewName("HEAD"),
		State:   stateSrc,
		Ignore:  ig,
		Filter:  fl,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := mainWT.StateSource().(*worktree.MemStateStore); linkedWT.StateSource() != stateSrc || !ok {
		t.Fatalf("unexpected StateSource() getters: linked=%v main=%T", linkedWT.StateSource(), mainWT.StateSource())
	}
	if _, _, err := linkedWT.OpenWritableStateTree(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("OpenWritableStateTree on read-only StateSource = %v, want object.ErrCapabilityUnavailable", err)
	}
	if linkedWT.Objects() != objs || linkedWT.IndexStore() != idxStore || linkedWT.Ignore() == nil || linkedWT.Filter() == nil || linkedWT.HeadRef().String() != "HEAD" {
		t.Fatal("unexpected linkedWT capability accessors")
	}

	mainRes, err := reference.Resolve(ctx, mainWT.References(), reference.MustNewName("HEAD"))
	if err != nil || mainRes.ID != mainCommit {
		t.Fatalf("main HEAD resolved to (%+v, %v), want %s", mainRes, err, mainCommit)
	}
	linkedRes, err := reference.Resolve(ctx, linkedWT.References(), reference.MustNewName("HEAD"))
	if err != nil || linkedRes.ID != featCommit {
		t.Fatalf("linked HEAD resolved to (%+v, %v), want %s", linkedRes, err, featCommit)
	}
	if _, err := mainWT.References().Lookup(ctx, reference.MustNewName("refs/worktree/local")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("linked private ref leaked into main view: %v", err)
	}
	if val, err := linkedWT.References().Lookup(ctx, reference.MustNewName("refs/worktree/local")); err != nil || val.TargetID() != privNote {
		t.Fatalf("linked private ref lookup = (%v, %v), want %s", val, err, privNote)
	}

	// REQ-worktree-reads: opening and reading Index / OperationState performs zero writes and returns independent clones.
	readIdx, err := linkedWT.Index(ctx)
	if err != nil || readIdx.EntryCount() != 1 {
		t.Fatalf("linkedWT.Index = (%v, %v), want 1 entry", readIdx, err)
	}
	if _, err := readIdx.Remove("staged.txt"); err != nil {
		t.Fatal(err)
	}
	readIdxAgain, err := linkedWT.Index(ctx)
	if err != nil || readIdxAgain.EntryCount() != 1 {
		t.Fatalf("mutating returned *index.Index leaked into IndexStore: count=%d err=%v", readIdxAgain.EntryCount(), err)
	}
	if idxStore.writes != 0 {
		t.Fatalf("expected 0 index store writes during read-only operations, got %d", idxStore.writes)
	}

	// Absent index file in IndexStore returns an empty index without writing to storage.
	absentIdxStore := newMemIdxStore(object.SHA1, nil, false)
	freshWT, err := worktree.Open(objs, repoRefs, nil, absentIdxStore)
	if err != nil {
		t.Fatal(err)
	}
	emptyIdx, err := freshWT.Index(ctx)
	if err != nil || emptyIdx.EntryCount() != 0 || absentIdxStore.writes != 0 {
		t.Fatalf("absent IndexStore read = (count=%d, writes=%d, err=%v)", emptyIdx.EntryCount(), absentIdxStore.writes, err)
	}

	// IndexStore returning a snapshot with mismatched Index.Format() fails with *object.FormatMismatchError.
	mismatchSnapStore := newMemIdxStore(object.SHA1, index.New(object.SHA256), true)
	mismatchWT, err := worktree.Open(objs, repoRefs, nil, mismatchSnapStore)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mismatchWT.Index(ctx); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("mismatched Snapshot.Index format = %v, want object.ErrFormatMismatch", err)
	}

	// Nil IndexStore returns an empty index of w.Format() on each Index(ctx) read.
	memWT, err := worktree.Open(objs, repoRefs, wsMain, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotIdx, err := memWT.Index(ctx)
	if err != nil || gotIdx.EntryCount() != 0 || gotIdx.Format() != object.SHA1 {
		t.Fatalf("nil IndexStore read = (count=%d, format=%v, err=%v)", gotIdx.EntryCount(), gotIdx.Format(), err)
	}
	_ = gotIdx.Set(index.Entry{Path: "after-read.txt", Mode: object.ModeRegular, ID: mainCommit, Stage: index.StageMerged})
	if gotIdxAgain, err := memWT.Index(ctx); err != nil || gotIdxAgain.EntryCount() != 0 {
		t.Fatalf("returned Index mutation leaked into subsequent read: count=%d err=%v", gotIdxAgain.EntryCount(), err)
	}

	// REQ-worktree-cancel on Index and OperationState.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := linkedWT.Index(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Index() = %v, want context.Canceled", err)
	}
	if _, err := linkedWT.OperationState(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled OperationState() = %v, want context.Canceled", err)
	}

	// REQ-worktree-own-update: pointer-identity authorization token.
	if worktree.OwnUpdateWorktree(ctx) != nil || worktree.IsOwnUpdate(ctx, mainWT) || worktree.IsOwnUpdate(ctx, nil) {
		t.Fatal("unexpected own-update match on plain context")
	}
	ownCtx := worktree.WithOwnUpdate(ctx, mainWT)
	if worktree.OwnUpdateWorktree(ownCtx) != mainWT {
		t.Fatal("OwnUpdateWorktree did not return mainWT")
	}
	if !worktree.IsOwnUpdate(ownCtx, mainWT) {
		t.Fatal("IsOwnUpdate(ownCtx, mainWT) = false, want true")
	}
	if worktree.IsOwnUpdate(ownCtx, linkedWT) || worktree.IsOwnUpdate(ownCtx, nil) {
		t.Fatal("IsOwnUpdate matched wrong or nil Worktree")
	}
	nilWTCtx := worktree.WithOwnUpdate(ctx, nil)
	if worktree.IsOwnUpdate(nilWTCtx, nil) {
		t.Fatal("WithOwnUpdate(ctx, nil) must never authorize IsOwnUpdate")
	}
}

func TestOwnUpdateNilContextPanics(t *testing.T) {
	t.Parallel()

	for _, fn := range []func(){
		func() { _ = worktree.WithOwnUpdate(nil, nil) }, //nolint:staticcheck // testing nil context guard
		func() { _ = worktree.OwnUpdateWorktree(nil) },  //nolint:staticcheck // testing nil context guard
		func() { _ = worktree.IsOwnUpdate(nil, nil) },   //nolint:staticcheck // testing nil context guard
	} {
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			fn()
		}()
		if !panicked {
			t.Fatal("expected nil context to panic")
		}
	}
}

type unsetFormatWorkspace struct {
	worktree.Workspace
}

func (unsetFormatWorkspace) Format() object.Format { return object.FormatUnset }

func TestHoldOperationExclusionAndContextReentrancy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := worktree.OpenWithOptions(objs, refs, ws, nil, worktree.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	// Negative waitBound rejected.
	if _, _, err := wt.HoldOperation(ctx, -time.Millisecond); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("HoldOperation(negative) = %v, want ErrInvalidOptions", err)
	}
	var nilWT *worktree.Worktree
	if _, _, err := nilWT.HoldOperation(ctx, 0); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("nilWT.HoldOperation = %v, want ErrInvalidOptions", err)
	}

	heldCtx, release, err := wt.HoldOperation(ctx, time.Second)
	if err != nil {
		t.Fatalf("HoldOperation: %v", err)
	}
	defer release()

	// Independent context fails to acquire when waitBound == 0.
	if _, _, err := wt.HoldOperation(ctx, 0); !errors.Is(err, index.ErrLockHeld) {
		t.Fatalf("concurrent HoldOperation(plain ctx) = %v, want index.ErrLockHeld", err)
	}

	// Nested HoldOperation and nested worktree operations on heldCtx succeed without deadlock!
	nestedCtx, nestedRel, err := wt.HoldOperation(heldCtx, 0)
	if err != nil {
		t.Fatalf("nested HoldOperation(heldCtx): %v", err)
	}
	nestedRel()
	if _, err := wt.Status(nestedCtx, worktree.StatusOptions{}); err != nil {
		t.Fatalf("wt.Status(heldCtx): %v", err)
	}

	// Once outer release() runs, stale heldCtx no longer bypasses exclusion!
	release()
	otherCtx, otherRel, err := wt.HoldOperation(ctx, 0)
	if err != nil {
		t.Fatalf("post-release HoldOperation: %v", err)
	}
	defer otherRel()
	_ = otherCtx
	if _, _, err := wt.HoldOperation(heldCtx, 0); !errors.Is(err, index.ErrLockHeld) {
		t.Fatalf("stale heldCtx after release = %v, want index.ErrLockHeld", err)
	}
}

func TestOpenTreeSessionIsolationAndConcurrentRebases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if worktree.IsRootReferenceSyntax("") || worktree.IsRootReferenceSyntax("refs/heads/main") || worktree.IsRootReferenceSyntax("head") {
		t.Fatal("IsRootReferenceSyntax accepted non-root syntax")
	}
	if !worktree.IsRootReferenceSyntax("HEAD") || !worktree.IsRootReferenceSyntax("ORIG_HEAD") || !worktree.IsRootReferenceSyntax("AUTO-MERGE") {
		t.Fatal("IsRootReferenceSyntax rejected valid uppercase root syntax")
	}
	privMatcher := worktree.DefaultPrivateReferenceMatcher()
	for _, wantPriv := range []string{"HEAD", "ORIG_HEAD", "REBASE_HEAD", "refs/worktree/x", "refs/bisect/bad", "refs/rewritten/label"} {
		if !worktree.IsPrivateReference(wantPriv) || !privMatcher.Match(wantPriv) {
			t.Fatalf("expected %q to match private reference rules", wantPriv)
		}
	}
	if worktree.IsPrivateReference("refs/heads/main") || privMatcher.Match("refs/heads/main") {
		t.Fatal("refs/heads/main must not be classified as private")
	}

	objs := newMemObjStore(object.SHA1)
	sharedRefs := newMemRefStore(object.SHA1)

	baseTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"base.txt": {mode: object.ModeRegular, data: []byte("base\n")},
	})
	baseCommit := persistTestCommit(t, ctx, objs, baseTree, nil, "base\n")

	mainTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"base.txt": {mode: object.ModeRegular, data: []byte("base\n")},
		"main.txt": {mode: object.ModeRegular, data: []byte("main\n")},
	})
	mainCommit := persistTestCommit(t, ctx, objs, mainTree, []object.Commit{baseCommit}, "main\n")

	pr1Tree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"base.txt": {mode: object.ModeRegular, data: []byte("base\n")},
		"pr1.txt":  {mode: object.ModeRegular, data: []byte("pr1\n")},
	})
	pr1Commit := persistTestCommit(t, ctx, objs, pr1Tree, []object.Commit{baseCommit}, "pr1\n")

	pr2Tree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"base.txt": {mode: object.ModeRegular, data: []byte("base\n")},
		"pr2.txt":  {mode: object.ModeRegular, data: []byte("pr2\n")},
	})
	pr2Commit := persistTestCommit(t, ctx, objs, pr2Tree, []object.Commit{baseCommit}, "pr2\n")

	mainRef := reference.MustNewName("refs/heads/main")
	pr1Ref := reference.MustNewName("refs/heads/pr-1")
	pr2Ref := reference.MustNewName("refs/heads/pr-2")
	sharedRefs.putDirect(mainRef, mainCommit.ID())
	sharedRefs.putDirect(pr1Ref, pr1Commit.ID())
	sharedRefs.putDirect(pr2Ref, pr2Commit.ID())
	sharedRefs.putSymbolic(reference.MustNewName("HEAD"), mainRef)

	// Pre-cancellation option and capability validation.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := worktree.OpenTreeSession(cancelledCtx, nil, sharedRefs, newMemRefStore(object.SHA1), newMemIdxStore(object.SHA1, nil, false), worktree.DefaultTreeSessionOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil objs = %v, want ErrCapabilityUnavailable ahead of ctx.Err()", err)
	}
	if _, _, err := worktree.OpenTreeSession(cancelledCtx, objs, sharedRefs, sharedRefs, newMemIdxStore(object.SHA1, nil, false), worktree.DefaultTreeSessionOptions()); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("aliased privateRefs == sharedRefs = %v, want ErrInvalidOptions ahead of ctx.Err()", err)
	}
	bothOpts := worktree.DefaultTreeSessionOptions()
	bothOpts.Branch = pr1Ref
	bothOpts.Commit = pr1Commit.ID()
	if _, _, err := worktree.OpenTreeSession(cancelledCtx, objs, sharedRefs, newMemRefStore(object.SHA1), newMemIdxStore(object.SHA1, nil, false), bothOpts); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("Branch+Commit = %v, want ErrInvalidOptions ahead of ctx.Err()", err)
	}
	selfHeadOpts := worktree.DefaultTreeSessionOptions()
	selfHeadOpts.Branch = reference.MustNewName("HEAD")
	if _, _, err := worktree.OpenTreeSession(cancelledCtx, objs, sharedRefs, newMemRefStore(object.SHA1), newMemIdxStore(object.SHA1, nil, false), selfHeadOpts); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("Branch==HeadRef = %v, want ErrInvalidOptions ahead of ctx.Err()", err)
	}

	// Run two concurrent isolated Rebase sessions over the same objs + sharedRefs!
	runRebase := func(branch reference.Name) error {
		priv := newMemRefStore(object.SHA1)
		idxStore := newMemIdxStore(object.SHA1, nil, false)
		sOpts := worktree.DefaultTreeSessionOptions()
		sOpts.Branch = branch
		wt, tw, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, priv, idxStore, sOpts)
		if err != nil {
			return err
		}
		rbOpts := worktree.DefaultRebaseOptions()
		rbOpts.Upstream = mainCommit.ID()
		rbOpts.Sequence.Prepare.Committer = testCommitActor()
		res, err := wt.Rebase(ctx, rbOpts)
		if err != nil {
			return err
		}
		if !res.Clean {
			return errors.New("expected clean rebase")
		}
		outTree, err := tw.Tree(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := outTree.Entry(ctx, "main.txt"); err != nil {
			return err
		}
		// ORIG_HEAD must live in priv, NOT in sharedRefs!
		if _, err := priv.Lookup(ctx, reference.MustNewName("ORIG_HEAD")); err != nil {
			return err
		}
		return nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, br := range []reference.Name{pr1Ref, pr2Ref} {
		wg.Add(1)
		go func(b reference.Name) {
			defer wg.Done()
			errs <- runRebase(b)
		}(br)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent OpenTreeSession Rebase failed: %v", err)
		}
	}

	// Shared repository's HEAD must still point to refs/heads/main and hold no ORIG_HEAD!
	gotSharedHead, err := sharedRefs.Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || !gotSharedHead.IsSymbolic() || gotSharedHead.Target() != mainRef {
		t.Fatalf("sharedRefs HEAD mutated: (%+v, %v)", gotSharedHead, err)
	}
	if _, err := sharedRefs.Lookup(ctx, reference.MustNewName("ORIG_HEAD")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("sharedRefs leaked ORIG_HEAD from isolated session: %v", err)
	}

	// Detached Commit session + unborn Branch session.
	detOpts := worktree.DefaultTreeSessionOptions()
	detOpts.Commit = mainCommit.ID()
	detWT, detWS, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, newMemRefStore(object.SHA1), newMemIdxStore(object.SHA1, nil, false), detOpts)
	if err != nil {
		t.Fatalf("OpenTreeSession(detached): %v", err)
	}
	detRep, err := detWT.Status(ctx, worktree.DefaultStatusOptions())
	if err != nil || !detRep.HeadDetached || detRep.HeadCommitID != mainCommit.ID() || len(detRep.Staged) != 0 || len(detRep.Unstaged) != 0 {
		t.Fatalf("detached session Status = (%+v, %v)", detRep, err)
	}
	if gotData, err := detWS.ReadFile(ctx, "main.txt"); err != nil || string(gotData) != "main\n" {
		t.Fatalf("detached session ReadFile(main.txt) = (%q, %v)", gotData, err)
	}

	unbornOpts := worktree.DefaultTreeSessionOptions()
	unbornOpts.Branch = reference.MustNewName("refs/heads/unborn-session")
	unbornWT, _, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, newMemRefStore(object.SHA1), newMemIdxStore(object.SHA1, nil, false), unbornOpts)
	if err != nil {
		t.Fatalf("OpenTreeSession(unborn): %v", err)
	}
	unbornRep, err := unbornWT.Status(ctx, worktree.DefaultStatusOptions())
	if err != nil || !unbornRep.HeadUnborn || unbornRep.HeadBranch.String() != "refs/heads/unborn-session" {
		t.Fatalf("unborn session Status = (%+v, %v)", unbornRep, err)
	}

	// ZeroID Commit rejected ahead of cancellation, and PathValidator failure during
	// OpenTreeSession leaves privateRefs untouched!
	zeroID, _ := object.SHA1.NullID()
	zeroOpts := worktree.DefaultTreeSessionOptions()
	zeroOpts.Commit = zeroID
	if _, _, zErr := worktree.OpenTreeSession(cancelledCtx, objs, sharedRefs, newMemRefStore(object.SHA1), newMemIdxStore(object.SHA1, nil, false), zeroOpts); !errors.Is(zErr, worktree.ErrInvalidOptions) {
		t.Fatalf("OpenTreeSession(ZeroID) = %v, want ErrInvalidOptions ahead of ctx.Err()", zErr)
	}

	rejectPriv := newMemRefStore(object.SHA1)
	rejectOpts := worktree.DefaultTreeSessionOptions()
	rejectOpts.Branch = mainRef
	rejectOpts.Worktree.PathValidator = index.EntryValidatorFunc(func(p string, _ object.Mode, _ index.Stage) error {
		return &index.InvalidEntryError{Path: p, Reason: "rejected by test validator"}
	})
	if _, _, vErr := worktree.OpenTreeSession(ctx, objs, sharedRefs, rejectPriv, newMemIdxStore(object.SHA1, nil, false), rejectOpts); !errors.Is(vErr, index.ErrInvalidEntry) {
		t.Fatalf("OpenTreeSession(rejecting validator) = %v, want index.ErrInvalidEntry", vErr)
	}
	if _, hErr := rejectPriv.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(hErr, reference.ErrNotExist) {
		t.Fatalf("failed OpenTreeSession mutated privateRefs HEAD: %v", hErr)
	}
}
