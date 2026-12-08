package worktree_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
)

func TestOperationSummaryAndStateSources(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	var empty worktree.OperationSummary
	if empty.InProgress() {
		t.Fatal("zero OperationSummary reported InProgress=true")
	}

	var nilFn worktree.StateSourceFunc
	st, err := nilFn.ReadState(ctx)
	if err != nil || st.InProgress() {
		t.Fatalf("nil StateSourceFunc = (%+v, %v), want empty", st, err)
	}

	id1 := makeTestID(object.SHA1, 0xaa)
	id2 := makeTestID(object.SHA1, 0xbb)
	nat := &statefiles.State{
		Merge: &statefiles.MergeState{
			Heads:   []object.ID{id1},
			Message: []byte("merge msg\n"),
		},
	}
	initial := worktree.OperationSummary{
		Kinds:             []worktree.OperationKind{"rebase"},
		BlocksCheckout:    true,
		ProtectedRefs:     []reference.Name{reference.MustNewName("refs/heads/feature")},
		ReachabilityRoots: []object.ID{id1},
		Native:            nat,
	}
	mem := worktree.NewMemStateSource(initial)

	// Mutating caller's input slices or nested Native state after NewMemStateSource must not affect stored state.
	initial.Kinds[0] = "mutated"
	initial.ProtectedRefs[0] = reference.MustNewName("refs/heads/mutated")
	initial.ReachabilityRoots[0] = id2
	nat.Merge.Heads[0] = id2
	nat.Merge.Message[0] = 'X'

	got, err := mem.ReadState(ctx)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if !got.InProgress() || !got.BlocksCheckout || got.Kinds[0] != "rebase" ||
		got.ProtectedRefs[0].String() != "refs/heads/feature" || got.ReachabilityRoots[0] != id1 ||
		got.Native == nil || got.Native.Merge == nil || got.Native.Merge.Heads[0] != id1 || string(got.Native.Merge.Message) != "merge msg\n" {
		t.Fatalf("unexpected state: %+v", got)
	}

	// Mutating returned slices or returned Native struct must not affect stored state.
	got.Kinds[0] = "corrupted"
	got.Native.Merge.Heads[0] = id2
	got2, err := mem.ReadState(ctx)
	if err != nil || got2.Kinds[0] != "rebase" || got2.Native.Merge.Heads[0] != id1 {
		t.Fatalf("ReadState slice/Native leaked internal storage: %+v, err=%v", got2, err)
	}

	// Concurrent reads and SetState updates must be race-free.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			mem.SetState(worktree.OperationSummary{
				Kinds:             []worktree.OperationKind{worktree.OperationKind("op")},
				BlocksCheckout:    n%2 == 0,
				ReachabilityRoots: []object.ID{id1, id2},
			})
		}(i)
		go func() {
			defer wg.Done()
			s, rErr := mem.ReadState(ctx)
			if rErr != nil || !s.InProgress() {
				t.Errorf("concurrent ReadState = (%+v, %v)", s, rErr)
			}
		}()
	}
	wg.Wait()

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := mem.ReadState(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled MemStateSource.ReadState = %v, want context.Canceled", err)
	}
	if _, err := nilFn.ReadState(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled StateSourceFunc.ReadState = %v, want context.Canceled", err)
	}

	boom := errors.New("state read failed")
	errFn := worktree.StateSourceFunc(func(context.Context) (worktree.OperationSummary, error) {
		return worktree.OperationSummary{}, boom
	})
	if _, err := errFn.ReadState(ctx); !errors.Is(err, boom) {
		t.Fatalf("StateSourceFunc error = %v, want %v", err, boom)
	}
}

func TestMemStateStoreSharedCoordinationAndOptInPolicies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	baseTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("base\n")},
	})
	baseCommit := persistTestCommit(t, ctx, objs, baseTree, nil, "base\n")

	oursTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("ours\n")},
	})
	oursCommit := persistTestCommit(t, ctx, objs, oursTree, []object.Commit{baseCommit}, "ours\n")

	theirsTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"f.txt": {mode: object.ModeRegular, data: []byte("theirs\n")},
	})
	theirsCommit := persistTestCommit(t, ctx, objs, theirsTree, []object.Commit{baseCommit}, "theirs\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), oursCommit.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, oursTree)
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	ws, err := worktree.NewTreeWorkspace(object.SHA1, oursTree, objs)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Read-only StateSource (including when Native != nil, as returned by ReadNativeSummary)
	// refuses mutating Merge and Commit upfront with ErrCapabilityUnavailable without touching ORIG_HEAD, index, or workspace!
	roWT, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State: worktree.NewMemStateSource(worktree.OperationSummary{
			Native: &statefiles.State{},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	roMerge := worktree.DefaultMergeOptions()
	roMerge.Heads = []object.ID{theirsCommit.ID()}
	roMerge.Prepare.Author = testCommitActor()
	roMerge.Prepare.Committer = testCommitActor()
	if _, err := roWT.Merge(ctx, roMerge); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Merge on read-only StateSource(Native!=nil) = %v, want object.ErrCapabilityUnavailable", err)
	}
	if _, err := refs.Lookup(ctx, reference.MustNewName("ORIG_HEAD")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("read-only Merge mutated ORIG_HEAD: %v", err)
	}
	roIdx, err := roWT.Index(ctx)
	if err != nil || len(roIdx.ConflictedPaths()) != 0 {
		t.Fatalf("read-only Merge left conflicted index: (%v, %v)", roIdx.ConflictedPaths(), err)
	}
	if _, err := roWT.Commit(ctx, worktree.CommitOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Commit on read-only StateSource = %v, want object.ErrCapabilityUnavailable", err)
	}

	// 2. Shared 0-arg MemStateStore + Coordination across two Worktree handles preserves MERGE_HEAD, MERGE_MSG, root-ref OperationState, and Abort!
	stStore := worktree.NewMemStateStore()
	coord := worktree.NewCoordination()
	wt1, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef:      reference.MustNewName("HEAD"),
		State:        stStore,
		Coordination: coord,
	})
	if err != nil {
		t.Fatal(err)
	}
	wt2, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef:      reference.MustNewName("HEAD"),
		State:        stStore,
		Coordination: coord,
	})
	if err != nil {
		t.Fatal(err)
	}
	if wt1.Coordination() != coord || wt2.Coordination() != coord {
		t.Fatal("expected wt1 and wt2 to share Coordination")
	}

	// Single-commit CherryPick writes CHERRY_PICK_HEAD to refs (no state-tree file) and wt2.OperationState observes it via ReadStateSource!
	cpOpts := worktree.DefaultCherryPickOptions()
	cpOpts.Commits = []object.ID{theirsCommit.ID()}
	cpOpts.Prepare.Author = testCommitActor()
	cpOpts.Prepare.Committer = testCommitActor()
	cpRes, err := wt1.CherryPick(ctx, cpOpts)
	if err != nil || !cpRes.Stopped {
		t.Fatalf("wt1.CherryPick = (%+v, %v), want stopped", cpRes, err)
	}
	cpSt, err := wt2.OperationState(ctx)
	if err != nil || !cpSt.InProgress() || len(cpSt.Kinds) != 1 || cpSt.Kinds[0] != worktree.OpCherryPick {
		t.Fatalf("wt2.OperationState during single-commit CherryPick = (%+v, %v), want OpCherryPick", cpSt, err)
	}
	if err := wt2.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpCherryPick}); err != nil {
		t.Fatalf("wt2.Abort(OpCherryPick): %v", err)
	}

	// Without PrimaryBranches, default message includes "into main".
	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = []object.ID{theirsCommit.ID()}
	mOpts.HeadLabels = []string{"side"}
	mOpts.Prepare.Author = testCommitActor()
	mOpts.Prepare.Committer = testCommitActor()
	mRes, err := wt1.Merge(ctx, mOpts)
	if err != nil || !mRes.Stopped {
		t.Fatalf("wt1.Merge = (%+v, %v), want stopped", mRes, err)
	}
	if !strings.HasPrefix(string(mRes.MergeMessage), "Merge branch 'side' into main\n") {
		t.Fatalf("MergeMessage without PrimaryBranches = %q, want 'Merge branch \\'side\\' into main'", mRes.MergeMessage)
	}

	// wt2 observes the active merge and can Abort it cleanly!
	opSt, err := wt2.OperationState(ctx)
	if err != nil || !opSt.InProgress() {
		t.Fatalf("wt2.OperationState = (%+v, %v), want InProgress=true", opSt, err)
	}
	if err := wt2.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge}); err != nil {
		t.Fatalf("wt2.Abort = %v", err)
	}
	afterSt, err := wt1.OperationState(ctx)
	if err != nil || afterSt.InProgress() {
		t.Fatalf("wt1.OperationState after wt2.Abort = (%+v, %v), want clean", afterSt, err)
	}

	// With PrimaryBranches naming refs/heads/main, default message suppresses "into main".
	mOpts.PrimaryBranches = []reference.Name{reference.MustNewName("refs/heads/main")}
	mResPrimary, err := wt1.Merge(ctx, mOpts)
	if err != nil || !mResPrimary.Stopped {
		t.Fatalf("wt1.Merge(PrimaryBranches) = (%+v, %v), want stopped", mResPrimary, err)
	}
	if !strings.HasPrefix(string(mResPrimary.MergeMessage), "Merge branch 'side'\n") {
		t.Fatalf("MergeMessage with PrimaryBranches = %q, want 'Merge branch \\'side\\''", mResPrimary.MergeMessage)
	}
	_ = wt1.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge})

	// 3. NestedRepoDetector is opt-in: zero StatusOptions{} descends into child/.git on virtual TreeWorkspace,
	// whereas DefaultStatusOptions() (DotGitNestedRepoDetector) treats child/ as a single nested repository!
	_ = ws.WriteFile(ctx, "child/.git/HEAD", strings.NewReader("ref: refs/heads/main\n"), worktree.WriteOptions{CreateParents: true})
	_ = ws.WriteFile(ctx, "child/file.txt", strings.NewReader("hello\n"), worktree.WriteOptions{CreateParents: true})

	zeroRep, err := wt1.Status(ctx, worktree.StatusOptions{Untracked: worktree.UntrackedAll})
	if err != nil {
		t.Fatal(err)
	}
	var zeroUntracked []string
	for _, u := range zeroRep.Untracked {
		zeroUntracked = append(zeroUntracked, u.Path)
	}
	if strings.Join(zeroUntracked, ",") != "child/.git/HEAD,child/file.txt" {
		t.Fatalf("zero StatusOptions Untracked = %v, want [child/.git/HEAD child/file.txt]", zeroUntracked)
	}

	defStOpts := worktree.DefaultStatusOptions()
	defStOpts.Untracked = worktree.UntrackedAll
	defRep, err := wt1.Status(ctx, defStOpts)
	if err != nil {
		t.Fatal(err)
	}
	if len(defRep.Untracked) != 1 || defRep.Untracked[0].Path != "child/" {
		t.Fatalf("DefaultStatusOptions Untracked = %+v, want [child/]", defRep.Untracked)
	}
}

type stubOpenerStateStore struct {
	openErr error
}

func (s stubOpenerStateStore) ReadState(context.Context) (worktree.OperationSummary, error) {
	return worktree.OperationSummary{}, nil
}

func (s stubOpenerStateStore) OpenWritableStateTree(context.Context) (statefiles.WritableStateTree, io.Closer, error) {
	return nil, nil, s.openErr
}

func TestReadStateSourceZeroValueMissingDirAndErrorTranslation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Zero-value &MemStateStore{} is usable on both ReadState and OpenWritableStateTree;
	// typed-nil (*MemStateStore)(nil) fails consistently with CapabilityUnavailableError.
	var zeroStore worktree.MemStateStore
	if sum, err := zeroStore.ReadState(ctx); err != nil || sum.InProgress() {
		t.Fatalf("zero MemStateStore.ReadState = (%+v, %v), want idle", sum, err)
	}
	wtree, closer, err := zeroStore.OpenWritableStateTree(ctx)
	if err != nil {
		t.Fatalf("zero MemStateStore.OpenWritableStateTree: %v", err)
	}
	if err := wtree.WriteFileAtomic(ctx, "MERGE_MSG", []byte("hi\n")); err != nil {
		t.Fatalf("WriteFileAtomic on zero MemStateStore: %v", err)
	}
	_ = closer.Close()

	var nilStore *worktree.MemStateStore
	if _, err := nilStore.ReadState(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil *MemStateStore.ReadState = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := worktree.ReadStateSource(ctx, nilStore, nil, object.SHA1); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ReadStateSource(nil *MemStateStore) = %v, want ErrCapabilityUnavailable", err)
	}

	// 2. Missing wtGitDir (statefiles.ErrNoEntry) treats the state tree as empty while still inspecting refs!
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	cid := makeTestID(object.SHA1, 0x33)
	if err := statefiles.SetRootRef(ctx, refs, "CHERRY_PICK_HEAD", cid, statefiles.WriteOptions{Format: object.SHA1}); err != nil {
		t.Fatal(err)
	}
	missingDirStore := stubOpenerStateStore{openErr: statefiles.ErrNoEntry}
	sum, err := worktree.ReadStateSource(ctx, missingDirStore, refs, object.SHA1)
	if err != nil || len(sum.Kinds) != 1 || sum.Kinds[0] != worktree.OpCherryPick {
		t.Fatalf("ReadStateSource(ErrNoEntry) = (%+v, %v), want OpCherryPick from refs", sum, err)
	}

	// 3. statefiles.StorageFailureError / OutsideRootError translate to worktree.WorkspaceError on read paths!
	emptyTree := persistTestTree(t, ctx, objs, nil)
	ws, err := worktree.NewTreeWorkspace(object.SHA1, emptyTree, objs)
	if err != nil {
		t.Fatal(err)
	}
	wtFail, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, index.New(object.SHA1), true), worktree.Options{
		State: stubOpenerStateStore{openErr: &statefiles.StorageFailureError{Path: "/denied", Op: "open", Cause: errors.New("permission denied")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wtFail.OperationState(ctx); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("OperationState(StorageFailureError) = %v, want worktree.ErrStorageFailure", err)
	}

	// 4. Mutating call on a StateStore whose directory is missing (ErrNoEntry) surfaces ErrStorageFailure (not ErrCapabilityUnavailable)!
	wtMissing, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, index.New(object.SHA1), true), worktree.Options{
		State: missingDirStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	abortErr := wtMissing.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpCherryPick})
	if !errors.Is(abortErr, worktree.ErrStorageFailure) || errors.Is(abortErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("Abort(missing StateStore dir) = %v, want worktree.ErrStorageFailure (not ErrCapabilityUnavailable)", abortErr)
	}
}
