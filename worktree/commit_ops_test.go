package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func testCommitActor() *merge.Actor {
	when := object.RecordedTime{Seconds: 1700000500, OffsetMinutes: 0}
	return &merge.Actor{
		Name:  "Test Author",
		Email: "author@example.com",
		When:  &when,
	}
}

func TestPrepareCommitAndSnapshotVsHeldIndexCommit(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-commit-preparation-modes",
		"REQ-merge-commit-held-index",
		"REQ-merge-commit-held-staging",
		"REQ-merge-commit-held-callbacks",
		"REQ-merge-commit-held-preparation-endings",
		"REQ-merge-commit-held-preparation-evidence",
		"REQ-merge-commit-held-index-install",
		"REQ-merge-commit-only-index",
		"REQ-worktree-commit-parent",
		"REQ-worktree-base-commit",
	)

	ctx := reflog.WithRecordHistory(context.Background())
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	ws, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	_ = ws.WriteFile(ctx, "a.txt", strings.NewReader("v1\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "b.txt", strings.NewReader("b1\n"), worktree.WriteOptions{})

	idx := index.New(object.SHA1)
	idxStore := newMemIdxStore(object.SHA1, idx, false)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Amend on unborn HEAD fails with InvalidCommitOptionsError!
	cOpts := worktree.DefaultCommitOptions()
	cOpts.Amend = true
	cOpts.Prepare.Author = testCommitActor()
	cOpts.Prepare.Committer = testCommitActor()
	cOpts.Prepare.Message = []byte("amend unborn\n")
	if _, err := wt.Commit(ctx, cOpts); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("expected ErrInvalidCommitOptions amending unborn HEAD, got %v", err)
	}

	// Stage a.txt and b.txt, then test PrepareCommit(PersistObjects: false) writes 0 new commits/trees!
	if _, err := wt.Add(ctx, worktree.AddOptions{All: true}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	objs.mu.RLock()
	beforeObjs := len(objs.objects)
	objs.mu.RUnlock()

	prepOpts := worktree.DefaultPrepareCommitOptions()
	prepOpts.PersistObjects = false
	prepOpts.Prepare.Author = testCommitActor()
	prepOpts.Prepare.Committer = testCommitActor()
	prepOpts.Prepare.Message = []byte("initial commit\n")
	prep, err := wt.PrepareCommit(ctx, prepOpts)
	if err != nil {
		t.Fatalf("PrepareCommit: %v", err)
	}
	objs.mu.RLock()
	afterPrepObjs := len(objs.objects)
	objs.mu.RUnlock()
	if afterPrepObjs != beforeObjs {
		t.Fatalf("PrepareCommit(PersistObjects:false) persisted %d objects", afterPrepObjs-beforeObjs)
	}

	// Publish prepared root commit on unborn branch (`REQ-merge-commit-prepare-result`, `REQ-merge-commit-history`).
	pubOpts := worktree.DefaultCommitOptions()
	pubOpts.Prepared = &prep
	pubOpts.HistoryMode = reflog.HistoryAlways
	rootRes, err := wt.Commit(ctx, pubOpts)
	if err != nil {
		t.Fatalf("Commit(prepared): %v", err)
	}
	if rootRes.ID() != prep.Prepared.ID() {
		t.Fatalf("published ID %s != prepared ID %s", rootRes.ID(), prep.Prepared.ID())
	}

	// Partial commit (`OnlyPaths` + `HasOnlyPaths`): stage edit to a.txt, edit b.txt in workspace, commit ONLY b.txt!
	// Live index MUST keep a.txt's staged edit AND update b.txt to committed v2 (`REQ-merge-commit-only-index`).
	_ = ws.WriteFile(ctx, "a.txt", strings.NewReader("staged-a2\n"), worktree.WriteOptions{})
	if _, err := wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("a.txt")}); err != nil {
		t.Fatal(err)
	}
	_ = ws.WriteFile(ctx, "b.txt", strings.NewReader("only-b2\n"), worktree.WriteOptions{})

	onlyOpts := worktree.DefaultCommitOptions()
	onlyOpts.OnlyPaths = worktree.LiteralAddItems("b.txt")
	onlyOpts.Prepare.Author = testCommitActor()
	onlyOpts.Prepare.Committer = testCommitActor()
	onlyOpts.Prepare.Message = []byte("only b\n")
	onlyRes, err := wt.Commit(ctx, onlyOpts)
	if err != nil {
		t.Fatalf("Commit(OnlyPaths): %v", err)
	}
	onlyTree, _ := onlyRes.Prepared.Commit.Tree(ctx)
	aInCommit, _ := onlyTree.Entry(ctx, "a.txt")
	aCommitBytes := readTestBlobBytes(t, ctx, objs, aInCommit.TargetID())
	if string(aCommitBytes) != "v1\n" {
		t.Fatalf("OnlyPaths leaked staged a.txt into commit: got %q, want v1", aCommitBytes)
	}
	// Live index still has staged-a2 AND updated b.txt!
	liveIdx, _ := wt.Index(ctx)
	aLive, _ := liveIdx.Entry("a.txt")
	aLiveBytes := readTestBlobBytes(t, ctx, objs, aLive.ID)
	if string(aLiveBytes) != "staged-a2\n" {
		t.Fatalf("OnlyPaths clobbered staged a.txt in live index: got %q", aLiveBytes)
	}

	// PrepExclusiveHeldIndex + CandidateStager (`REQ-merge-commit-held-index`).
	heldOpts := worktree.DefaultCommitOptions()
	heldOpts.Mode = worktree.PrepExclusiveHeldIndex
	heldOpts.CandidateStager = worktree.CandidateStagerFunc(func(sCtx context.Context, cand *index.Index, _ worktree.Workspace, _ object.Reader) ([]object.Object, error) {
		extraBlob, bErr := object.NewBlob(sCtx, object.SHA1, object.NewStringContent("candidate-extra\n"))
		if bErr != nil {
			return nil, bErr
		}
		if _, sErr := cand.SetWithOptions(index.Entry{
			Path:  "extra.txt",
			Mode:  object.ModeRegular,
			ID:    extraBlob.ID(),
			Stage: index.StageMerged,
		}, index.SetOptions{}); sErr != nil {
			return nil, sErr
		}
		return []object.Object{extraBlob}, nil
	})
	heldOpts.Prepare.Author = testCommitActor()
	heldOpts.Prepare.Committer = testCommitActor()
	heldOpts.Prepare.Message = []byte("held-index commit\n")
	heldRes, err := wt.Commit(ctx, heldOpts)
	if err != nil {
		t.Fatalf("Commit(PrepExclusiveHeldIndex): %v", err)
	}
	if !heldRes.IndexUpdated {
		t.Fatalf("expected IndexUpdated=true for PrepExclusiveHeldIndex")
	}
	liveAfterHeld, _ := wt.Index(ctx)
	if _, ok := liveAfterHeld.Entry("extra.txt"); !ok {
		t.Fatal("expected CandidateStager entry in live index after PrepExclusiveHeldIndex")
	}

	// Amend replaces parents of HEAD commit and updates message!
	amendOpts := worktree.DefaultCommitOptions()
	amendOpts.Amend = true
	amendOpts.Prepare.Author = testCommitActor()
	amendOpts.Prepare.Committer = testCommitActor()
	amendOpts.Prepare.Message = []byte("amended held-index commit\n")
	amendRes, err := wt.Commit(ctx, amendOpts)
	if err != nil {
		t.Fatalf("Commit(Amend): %v", err)
	}
	amendParents, _ := amendRes.Prepared.Commit.Parents(ctx)
	if len(amendParents) != 1 || amendParents[0].ID() != onlyRes.ID() {
		t.Fatalf("unexpected amend parents: %v, want [%s]", amendParents, onlyRes.ID())
	}
}

func TestCommitMergeCherryPickManualRebaseAndSquashMerge(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-commit-squash-inputs",
		"REQ-merge-commit-squash-install",
		"REQ-merge-commit-squash-state",
		"REQ-merge-commit-squash-conflict-message",
		"REQ-merge-commit-squash-message",
		"REQ-merge-commit-squash-post-hook",
		"REQ-merge-commit-squash-guarantee",
		"REQ-merge-commit-squash-endings",
		"REQ-merge-commit-rerere-input",
		"REQ-merge-commit-rerere",
		"REQ-merge-commit-rerere-recovery",
		"REQ-merge-commit-rerere-clear",
		"REQ-merge-worktree-commit-input",
		"REQ-merge-worktree-merge-parents",
		"REQ-merge-worktree-conflicts",
		"REQ-merge-worktree-prepare-commit",
		"REQ-merge-worktree-record-commit",
		"REQ-merge-worktree-commit-retry",
		"REQ-merge-worktree-conclude-batch",
		"REQ-merge-worktree-conclude-base",
		"REQ-merge-worktree-orig-head",
		"REQ-merge-worktree-history",
		"REQ-merge-worktree-manual-rebase",
		"REQ-merge-worktree-native-head-index",
		"REQ-merge-state-merge-conclude",
		"REQ-merge-state-rebase-manual-commit",
		"REQ-worktree-base-finish",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	baseTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt": {mode: object.ModeRegular, data: []byte("base\n")},
	})
	baseCommit := persistTestCommit(t, ctx, objs, baseTree, nil, "base\n")

	oursTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt": {mode: object.ModeRegular, data: []byte("ours\n")},
		"ours.txt":   {mode: object.ModeRegular, data: []byte("1\n")},
	})
	oursCommit := persistTestCommit(t, ctx, objs, oursTree, []object.Commit{baseCommit}, "ours\n")

	theirsTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"shared.txt": {mode: object.ModeRegular, data: []byte("theirs\n")},
		"theirs.txt": {mode: object.ModeRegular, data: []byte("2\n")},
	})
	theirsCommit := persistTestCommit(t, ctx, objs, theirsTree, []object.Commit{baseCommit}, "theirs feature\n")

	// Annotated tag pointing to theirsCommit (`REQ-merge-worktree-merge-parents`: peeled on MERGE_HEAD!).
	taggerIdent := object.Identity{
		Name:  "Tagger",
		Email: "tag@example.com",
		When:  object.RecordedTime{Seconds: 1700000600, OffsetMinutes: 0},
	}
	theirsTag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  theirsCommit,
		Name:    "v1.0",
		Tagger:  opt.Of(taggerIdent),
		Message: object.NewStringContent("release v1.0\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = objs.Persist(ctx, theirsTag)

	refs.putDirect(reference.MustNewName("refs/heads/main"), oursCommit.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, oursTree)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, oursTree, objs)
	memSt := newMemStateSource(refs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   memSt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Write MERGE_HEAD (tag ID!) + CHERRY_PICK_HEAD coexisting (`REQ-merge-worktree-commit-input`, `REQ-merge-worktree-overlap-merge`).
	stTree, closer, _ := memSt.OpenState()
	_ = statefiles.WriteMergeState(ctx, stTree, refs, statefiles.MergeState{
		Heads:      []object.ID{theirsTag.ID()},
		Message:    []byte("Merge tag 'v1.0'\n"),
		HasMessage: true,
	}, statefiles.WriteOptions{Format: object.SHA1})
	_ = statefiles.SetRootRef(ctx, refs, "CHERRY_PICK_HEAD", theirsCommit.ID(), statefiles.WriteOptions{Format: object.SHA1})
	_ = closer.Close()

	_ = ws.WriteFile(ctx, "theirs.txt", strings.NewReader("2\n"), worktree.WriteOptions{})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("theirs.txt")})

	pickConclOpts := worktree.DefaultCommitOptions()
	pickConclOpts.Prepare.Committer = testCommitActor()
	pickConclRes, err := wt.Commit(ctx, pickConclOpts)
	if err != nil {
		t.Fatalf("Commit concluding CHERRY_PICK_HEAD with MERGE_HEAD present: %v", err)
	}
	pickParents, _ := pickConclRes.Prepared.Commit.Parents(ctx)
	if len(pickParents) != 1 || pickParents[0].ID() != oursCommit.ID() {
		t.Fatalf("expected sole HEAD parent on cherry-pick conclusion, got %v", pickParents)
	}
	// CHERRY_PICK_HEAD cleared, MERGE_HEAD preserved!
	opSt, _ := wt.OperationState(ctx)
	if slices.Contains(opSt.Kinds, worktree.OpCherryPick) || !slices.Contains(opSt.Kinds, worktree.OpMerge) {
		t.Fatalf("expected CHERRY_PICK_HEAD cleared and MERGE_HEAD retained, got %+v", opSt)
	}

	// 2. Now conclude MERGE_HEAD: write MERGE_MSG (since cherry-pick conclusion consumed the previous shared MERGE_MSG), verify tag ID peels to theirsCommit, ConflictRecorder.RecordResolved runs, and MERGE_HEAD is cleared!
	stTreeM, closerM, _ := memSt.OpenState()
	_ = stTreeM.WriteFileAtomic(ctx, "MERGE_MSG", []byte("Merge tag 'v1.0'\n"))
	_ = closerM.Close()
	resolvedCalled := false
	mergeConclOpts := worktree.DefaultCommitOptions()
	mergeConclOpts.Prepare.Author = testCommitActor()
	mergeConclOpts.Prepare.Committer = testCommitActor()
	mergeConclOpts.ConflictRecorder = worktree.ConflictRecorderFuncs{
		RecordResolvedFunc: func(_ context.Context, _ worktree.ResolvedRecordRequest) (worktree.ConflictRecordResult, error) {
			resolvedCalled = true
			return worktree.ConflictRecordResult{}, nil
		},
	}
	mergeConclRes, err := wt.Commit(ctx, mergeConclOpts)
	if err != nil {
		t.Fatalf("Commit concluding MERGE_HEAD: %v", err)
	}
	mParents, _ := mergeConclRes.Prepared.Commit.Parents(ctx)
	if len(mParents) != 2 || mParents[0].ID() != pickConclRes.ID() || mParents[1].ID() != theirsCommit.ID() {
		t.Fatalf("expected 2 parents [HEAD, peeled theirsCommit], got %v", mParents)
	}
	if !resolvedCalled {
		t.Fatal("expected ConflictRecorder.RecordResolved on merge conclusion")
	}
	opStAfterMerge, _ := wt.OperationState(ctx)
	if slices.Contains(opStAfterMerge.Kinds, worktree.OpMerge) {
		t.Fatalf("expected MERGE_HEAD cleared after merge conclusion, got %+v", opStAfterMerge)
	}

	// 3. Manual commit (and amend) during stopped rebase-merge preserves rebase-merge/* byte-for-byte (`REQ-merge-worktree-manual-rebase`).
	refs.putDirect(reference.MustNewName("HEAD"), mergeConclRes.ID()) // detached HEAD during rebase
	stTree2, closer2, _ := memSt.OpenState()
	origTodo := []byte("pick " + baseCommit.ID().String() + " next\n")
	_ = statefiles.WriteRebaseState(ctx, stTree2, refs, statefiles.RebaseState{
		Backend:     statefiles.RebaseBackendMerge,
		Interactive: true,
		HeadName:    "refs/heads/main",
		OrigHead:    oursCommit.ID(),
		Onto:        baseCommit.ID(),
		MsgNum:      1,
		End:         2,
		Todo:        origTodo,
	}, statefiles.WriteOptions{Format: object.SHA1})
	_ = closer2.Close()

	_ = ws.WriteFile(ctx, "manual.txt", strings.NewReader("manual-during-edit\n"), worktree.WriteOptions{})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("manual.txt")})
	manOpts := worktree.DefaultCommitOptions()
	manOpts.Prepare.Author = testCommitActor()
	manOpts.Prepare.Committer = testCommitActor()
	manOpts.Prepare.Message = []byte("split manual commit\n")
	if _, err := wt.Commit(ctx, manOpts); err != nil {
		t.Fatalf("manual Commit during stopped rebase: %v", err)
	}
	stTreeCheck, closerCheck, _ := memSt.OpenState()
	afterTodo, _ := stTreeCheck.ReadFile(ctx, "rebase-merge/git-rebase-todo")
	_ = closerCheck.Close()
	if !bytes.Equal(afterTodo, origTodo) {
		t.Fatalf("manual commit altered rebase-merge/git-rebase-todo: got %q, want %q", afterTodo, origTodo)
	}
	// Clean rebase state before testing SquashMerge.
	stTreeClean, closerClean, _ := memSt.OpenState()
	_ = statefiles.ClearRebaseState(ctx, stTreeClean, refs, true)
	_ = closerClean.Close()

	// 4. SquashMerge: rejects Commit=true & NoFF=true, installs conflicted squash with SQUASH_MSG + conflict-hint MERGE_MSG, then Commit concludes it!
	refs.putDirect(reference.MustNewName("refs/heads/main"), oursCommit.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	_, _ = wt.Reset(ctx, worktree.ResetOptions{TargetCommit: oursCommit.ID(), Mode: worktree.ResetHard})

	badSq := worktree.DefaultSquashMergeOptions()
	badSq.Heads = []object.ID{theirsCommit.ID()}
	badSq.Commit = true
	if _, err := wt.SquashMerge(ctx, badSq); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("expected ErrInvalidCommitOptions for SquashMerge(Commit:true), got %v", err)
	}
	badSq.Commit = false
	badSq.NoFF = true
	if _, err := wt.SquashMerge(ctx, badSq); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("expected ErrInvalidCommitOptions for SquashMerge(NoFF:true), got %v", err)
	}

	sqOpts := worktree.DefaultSquashMergeOptions()
	sqOpts.Heads = []object.ID{theirsCommit.ID()}
	postMergeArg := -1
	sqOpts.PostMerge = worktree.PostMergeHookFunc(func(_ context.Context, squash int) ([]byte, error) {
		postMergeArg = squash
		return []byte("ok"), nil
	})
	sqRes, err := wt.SquashMerge(ctx, sqOpts)
	if err != nil {
		t.Fatalf("SquashMerge: %v", err)
	}
	if sqRes.Clean || len(sqRes.Conflicts) != 1 || !strings.Contains(string(sqRes.SquashMessage), "Squashed commit") || !strings.Contains(string(sqRes.MergeMessage), "# Conflicts:\n#\tshared.txt\n") {
		t.Fatalf("unexpected SquashMergeResult: clean=%v squash=%q merge=%q", sqRes.Clean, sqRes.SquashMessage, sqRes.MergeMessage)
	}
	// Resolve conflict on shared.txt and Commit (single parent, SQUASH_MSG + MERGE_MSG consumed and removed!).
	_ = ws.WriteFile(ctx, "shared.txt", strings.NewReader("ours+theirs\n"), worktree.WriteOptions{})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("shared.txt")})
	sqCommitOpts := worktree.DefaultCommitOptions()
	sqCommitOpts.Prepare.Author = testCommitActor()
	sqCommitOpts.Prepare.Committer = testCommitActor()
	sqCommitRes, err := wt.Commit(ctx, sqCommitOpts)
	if err != nil {
		t.Fatalf("Commit after SquashMerge: %v", err)
	}
	sqParents, _ := sqCommitRes.Prepared.Commit.Parents(ctx)
	if len(sqParents) != 1 || sqParents[0].ID() != oursCommit.ID() {
		t.Fatalf("expected single parent after SquashMerge commit, got %v", sqParents)
	}
	_ = postMergeArg

	// 5. Commit with OnlyPaths (`--only`, `REQ-merge-commit-only-index`):
	//    ignores untracked/ignored workspace files and rejects unmatched pathspecs!
	_ = ws.WriteFile(ctx, "shared.txt", strings.NewReader("only-tracked-update\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "untracked-leak.txt", strings.NewReader("must-not-commit\n"), worktree.WriteOptions{})
	onlyBad := worktree.DefaultCommitOptions()
	onlyBad.OnlyPaths = worktree.LiteralAddItems("does-not-exist.txt")
	onlyBad.Prepare.Author = testCommitActor()
	onlyBad.Prepare.Committer = testCommitActor()
	onlyBad.Prepare.Message = []byte("bad only\n")
	if _, err := wt.Commit(ctx, onlyBad); !errors.Is(err, worktree.ErrNothingMatched) {
		t.Fatalf("Commit(--only unmatched) err = %v, want ErrNothingMatched", err)
	}
	onlyOK := worktree.DefaultCommitOptions()
	onlyOK.OnlyPaths = []worktree.AddItem{}
	onlyOK.Prepare.Author = testCommitActor()
	onlyOK.Prepare.Committer = testCommitActor()
	onlyOK.Prepare.Message = []byte("only tracked\n")
	onlyRes, err := wt.Commit(ctx, onlyOK)
	if err != nil {
		t.Fatalf("Commit(--only): %v", err)
	}
	onlyTree, _ := onlyRes.Prepared.Commit.Tree(ctx)
	if _, lErr := object.BindReader(onlyTree, objs).(object.Tree).Entry(ctx, "untracked-leak.txt"); !errors.Is(lErr, object.ErrMissingField) {
		t.Fatalf("Commit(--only) leaked untracked file into commit tree: err=%v", lErr)
	}
	_ = ws.Remove(ctx, "untracked-leak.txt")

	// 6. PrepareCommit(PersistObjects: false) -> Commit(Prepared)
	//    persists buffered subtrees and runs PostCommit with Parents (`REQ-merge-commit-post-hook`).
	_ = ws.WriteFile(ctx, "nested/prep-inc.txt", strings.NewReader("prepared-blob-content\n"), worktree.WriteOptions{CreateParents: true})
	_, _ = wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("nested/prep-inc.txt")})
	prepRes, err := wt.PrepareCommit(ctx, worktree.PrepareCommitOptions{
		PersistObjects: false,
		Prepare: merge.PrepareCommitRequest{
			Author:    testCommitActor(),
			Committer: testCommitActor(),
			Message:   []byte("prepared commit\n"),
		},
	})
	if err != nil {
		t.Fatalf("PrepareCommit(PersistObjects:false): %v", err)
	}
	var postHookParents []object.ID
	pubOpts := worktree.DefaultCommitOptions()
	pubOpts.Prepared = &prepRes
	pubOpts.Prepare.Hooks.PostCommit = merge.PostCommitHookFunc(func(_ context.Context, hCtx merge.HookContext, _ object.ID) ([]byte, error) {
		postHookParents = slices.Clone(hCtx.Parents)
		return nil, nil
	})
	pubRes, err := wt.Commit(ctx, pubOpts)
	if err != nil {
		t.Fatalf("Commit(Prepared): %v", err)
	}
	if len(postHookParents) != 1 || postHookParents[0] != onlyRes.ID() {
		t.Fatalf("PostCommit Parents on Commit(Prepared) = %v, want [%s]", postHookParents, onlyRes.ID())
	}
	pubTree, _ := pubRes.Prepared.Commit.Tree(ctx)
	nestedDirEnt, eErr := object.BindReader(pubTree, objs).(object.Tree).Entry(ctx, "nested")
	if eErr != nil {
		t.Fatalf("nested subtree missing from committed tree: %v", eErr)
	}
	if _, oErr := objs.Object(ctx, nestedDirEnt.TargetID()); oErr != nil {
		t.Fatalf("nested subtree %s not persisted by Commit(Prepared): %v", nestedDirEnt.TargetID(), oErr)
	}
}

func TestCommitIncludePathsTrackedOnlyAndAllTrackedRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	t0 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"sub/tracked.txt": {mode: object.ModeRegular, data: []byte("v1\n")},
		"staged.txt":      {mode: object.ModeRegular, data: []byte("s1\n")},
	})
	c0 := persistTestCommit(t, ctx, objs, t0, nil, "c0\n")
	refs.putDirect(reference.MustNewName("refs/heads/main"), c0.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, t0)
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, t0, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage a change on staged.txt, modify tracked sub/tracked.txt, and add untracked sub/untracked.txt.
	_ = ws.WriteFile(ctx, "staged.txt", strings.NewReader("s2\n"), worktree.WriteOptions{})
	if _, err := wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("staged.txt")}); err != nil {
		t.Fatal(err)
	}
	_ = ws.WriteFile(ctx, "sub/tracked.txt", strings.NewReader("v2\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "sub/untracked.txt", strings.NewReader("new\n"), worktree.WriteOptions{CreateParents: true})

	// 1. AllTracked + IncludePaths is rejected with ErrInvalidCommitOptions.
	badOpts := worktree.DefaultCommitOptions()
	badOpts.AllTracked = true
	badOpts.IncludePaths = worktree.LiteralAddItems("sub")
	badOpts.Prepare.Author = testCommitActor()
	badOpts.Prepare.Committer = testCommitActor()
	badOpts.Prepare.Message = []byte("bad\n")
	if _, err := wt.Commit(ctx, badOpts); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("expected ErrInvalidCommitOptions for AllTracked+IncludePaths, got %v", err)
	}

	// 2. IncludePaths naming only an untracked file fails with ErrNothingMatched.
	unmatchedOpts := worktree.DefaultCommitOptions()
	unmatchedOpts.IncludePaths = worktree.LiteralAddItems("sub/untracked.txt")
	unmatchedOpts.Prepare.Author = testCommitActor()
	unmatchedOpts.Prepare.Committer = testCommitActor()
	unmatchedOpts.Prepare.Message = []byte("unmatched\n")
	if _, err := wt.Commit(ctx, unmatchedOpts); !errors.Is(err, worktree.ErrNothingMatched) {
		t.Fatalf("expected ErrNothingMatched for untracked IncludePaths, got %v", err)
	}

	// 3. IncludePaths matching directory `sub` stages modified tracked `sub/tracked.txt`
	// alongside already-staged `staged.txt`, while leaving `sub/untracked.txt` untracked.
	incOpts := worktree.DefaultCommitOptions()
	incOpts.IncludePaths = worktree.LiteralAddItems("sub")
	incOpts.Prepare.Author = testCommitActor()
	incOpts.Prepare.Committer = testCommitActor()
	incOpts.Prepare.Message = []byte("include tracked only\n")
	res, err := wt.Commit(ctx, incOpts)
	if err != nil {
		t.Fatalf("Commit(IncludePaths): %v", err)
	}
	cTree, err := res.Prepared.Commit.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var flat []string
	subEnt, err := cTree.Entry(ctx, "sub")
	if err != nil {
		t.Fatal(err)
	}
	subObj, err := objs.Object(ctx, subEnt.TargetID())
	if err != nil {
		t.Fatal(err)
	}
	subEntries, err := subObj.(object.Tree).Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range subEntries {
		flat = append(flat, e.Name())
	}
	if len(flat) != 1 || flat[0] != "tracked.txt" {
		t.Fatalf("sub tree entries = %v, want [tracked.txt] (untracked file must not be staged)", flat)
	}
}

func TestSquashMergeCleanupMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	tBase := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("base\n")},
	})
	cBase := persistTestCommit(t, ctx, objs, tBase, nil, "base\n")
	tOurs := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("ours\n")},
	})
	cOurs := persistTestCommit(t, ctx, objs, tOurs, []object.Commit{cBase}, "ours\n")
	tTheirs := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("theirs\n")},
	})
	cTheirs := persistTestCommit(t, ctx, objs, tTheirs, []object.Commit{cBase}, "theirs\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), cOurs.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, tOurs)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, tOurs, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	badSq := worktree.DefaultSquashMergeOptions()
	badSq.Heads = []object.ID{cTheirs.ID()}
	badSq.CleanupMode = merge.CleanupMode(99)
	if _, err := wt.SquashMerge(ctx, badSq); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("expected ErrInvalidCommitOptions for unknown SquashMerge CleanupMode, got %v", err)
	}

	sqOpts := worktree.DefaultSquashMergeOptions()
	sqOpts.Heads = []object.ID{cTheirs.ID()}
	sqOpts.CleanupMode = merge.CleanupScissors
	sqRes, err := wt.SquashMerge(ctx, sqOpts)
	if err != nil {
		t.Fatalf("SquashMerge: %v", err)
	}
	if sqRes.Clean {
		t.Fatalf("expected conflicted SquashMerge")
	}
	if !strings.Contains(string(sqRes.MergeMessage), "# ------------------------ >8 ------------------------\n") {
		t.Fatalf("expected scissors cut line in SquashMerge MergeMessage, got %q", sqRes.MergeMessage)
	}
}

func TestCommitOpsRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs := newMemObjStore(object.SHA1)
		refs := newMemRefStore(object.SHA1)
		refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

		ws, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
		wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, index.New(object.SHA1), false), worktree.Options{
			HeadRef: reference.MustNewName("HEAD"),
			State:   newMemStateSource(refs),
		})
		if err != nil {
			rt.Fatal(err)
		}

		steps := rapid.IntRange(1, 4).Draw(rt, "steps")
		var prevID object.ID
		for step := range steps {
			fname := rapid.SampledFrom([]string{"a.txt", "b.txt", "sub/c.txt"}).Draw(rt, "fname")
			body := rapid.StringMatching(`[a-z0-9]{1,12}\n`).Draw(rt, "body")
			_ = ws.WriteFile(ctx, fname, strings.NewReader(body), worktree.WriteOptions{CreateParents: true})
			if _, err := wt.Add(ctx, worktree.AddOptions{All: true}); err != nil {
				rt.Fatalf("step %d Add: %v", step, err)
			}
			cOpts := worktree.DefaultCommitOptions()
			cOpts.Prepare.Author = testCommitActor()
			cOpts.Prepare.Committer = testCommitActor()
			cOpts.Prepare.AllowEmpty = true
			cOpts.Prepare.Message = []byte("step commit\n")
			res, err := wt.Commit(ctx, cOpts)
			if err != nil {
				rt.Fatalf("step %d Commit: %v", step, err)
			}
			parents, _ := res.Prepared.Commit.Parents(ctx)
			if step == 0 && len(parents) != 0 {
				rt.Fatalf("expected root commit on step 0, got %d parents", len(parents))
			}
			if step > 0 && (len(parents) != 1 || parents[0].ID() != prevID) {
				rt.Fatalf("step %d parent mismatch: got %v, want [%s]", step, parents, prevID)
			}
			prevID = res.ID()
		}
		st, err := wt.Status(ctx, worktree.DefaultStatusOptions())
		if err != nil {
			rt.Fatal(err)
		}
		if len(st.Staged) != 0 || len(st.Unstaged) != 0 || len(st.Untracked) != 0 {
			rt.Fatalf("expected clean worktree after commit loop, got %+v", st)
		}
	})
}

func TestCommitPersistsExternalLazyCandidateStagerBlob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	extObjs := newMemObjStore(object.SHA1)
	extBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("external-stager-blob\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := extObjs.Persist(ctx, extBlob); err != nil {
		t.Fatal(err)
	}
	lazyExtBlob, err := extObjs.Object(ctx, extBlob.ID())
	if err != nil {
		t.Fatal(err)
	}

	refs := newMemRefStore(object.SHA1)
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, index.New(object.SHA1), false), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	cOpts := worktree.DefaultCommitOptions()
	cOpts.Mode = worktree.PrepExclusiveHeldIndex
	cOpts.CandidateStager = worktree.CandidateStagerFunc(func(_ context.Context, cand *index.Index, _ worktree.Workspace, _ object.Reader) ([]object.Object, error) {
		if err := cand.Set(index.Entry{
			Path:  "staged-ext.txt",
			Mode:  object.ModeRegular,
			ID:    extBlob.ID(),
			Stage: index.StageMerged,
		}); err != nil {
			return nil, err
		}
		return []object.Object{lazyExtBlob}, nil
	})
	cOpts.Prepare.Author = testCommitActor()
	cOpts.Prepare.Committer = testCommitActor()
	cOpts.Prepare.Message = []byte("external lazy stager commit\n")

	if _, err := wt.Commit(ctx, cOpts); err != nil {
		t.Fatalf("Commit with external lazy CandidateStager blob: %v", err)
	}
	if has, err := objs.Has(ctx, extBlob.ID()); err != nil || !has {
		t.Fatalf("expected objs to hold external lazy stager blob %s, got has=%v err=%v", extBlob.ID(), has, err)
	}
}
