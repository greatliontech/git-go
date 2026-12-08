package rerere_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRecorderWorktreeLifecycleStashStoppedRecaptureMalformedAndAutoupdate(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-replay-use",
		"REQ-rerere-eligible",
		"REQ-rerere-capture",
		"REQ-rerere-record-resolution",
		"REQ-rerere-record-idempotent",
		"REQ-rerere-scan-malformed",
		"REQ-rerere-recapture",
		"REQ-rerere-install",
		"REQ-rerere-autoupdate",
		"REQ-rerere-stash-hook",
		"REQ-rerere-hooks",
		"REQ-rerere-no-worktree",
		"REQ-rerere-worktree-guarantee",
		"REQ-rerere-stopped-tracking",
		"REQ-rerere-lock-order",
	)
	ctx := context.Background()

	env := newTestWorktreeEnv(t, ctx, object.SHA1, map[string]string{
		"f.txt":   "ctx\nbase\n",
		"del.txt": "delete-vs-modify\n",
	})
	baseHeadVal, _ := env.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	baseCommitObj, _ := env.objs.Object(ctx, baseHeadVal.TargetID())
	baseCommit := object.BindReader(baseCommitObj.(object.Commit), env.objs).(object.Commit)

	// Create `ours` (modifies f.txt & deletes del.txt) and `theirs` (modifies f.txt & modifies del.txt):
	tOurs := mustPersistTree(t, ctx, env.objs, map[string]string{
		"f.txt": "ctx\nours\n",
	})
	cOurs := mustPersistCommit(t, ctx, env.objs, tOurs, []object.Commit{baseCommit}, "ours\n")

	tTheirs := mustPersistTree(t, ctx, env.objs, map[string]string{
		"f.txt":   "ctx\ntheirs\n",
		"del.txt": "modified-on-theirs\n",
	})
	cTheirs := mustPersistCommit(t, ctx, env.objs, tTheirs, []object.Commit{baseCommit}, "theirs\n")

	// Move main + index + workspace to `cOurs`.
	_, _ = env.refs.Update(ctx, reference.Batch{Updates: []reference.Update{
		{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(cOurs.ID())},
	}})
	_, _ = env.wt.Checkout(ctx, worktree.CheckoutOptions{Mode: worktree.CheckoutReset, TargetTree: tOurs, AllowOverwriteAll: true})

	cacheTree := filetree.NewMem(filetree.MemOptions{})
	store, err := rerere.NewTreeStore(cacheTree, rerere.DefaultTreeStoreOptions(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_100, 0).UTC()
	recOpts := rerere.DefaultRecorderOptions()
	recOpts.Clock = object.ClockFunc(func() time.Time { return now })
	rec, err := rerere.NewRecorder(store, recOpts)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Disabled recorder creates neither rr-cache nor MERGE_RR (`REQ-rerere-disabled`).
	disOpts := rerere.DefaultRecorderOptions()
	disOpts.Enabled = false
	disRec, _ := rerere.NewRecorder(store, disOpts)
	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = []object.ID{cTheirs.ID()}
	mOpts.ConflictRecorder = disRec
	mOpts.Prepare.Committer = testActor()
	mRes, err := env.wt.Merge(ctx, mOpts)
	if err != nil || mRes.Clean {
		t.Fatalf("conflicted Merge = (%+v, %v)", mRes, err)
	}
	if _, hasRR, _ := env.wt.ReadMergeRR(ctx); hasRR {
		t.Fatalf("disabled recorder must not write MERGE_RR")
	}
	if _, lErr := cacheTree.Lstat(ctx, "rr-cache"); !errors.Is(lErr, filetree.ErrNoEntry) {
		t.Fatalf("disabled recorder must not create rr-cache, got %v", lErr)
	}

	// 2. Standalone `RecordWorktree` at a stopped `Merge` frame (`REQ-rerere-stopped-tracking`, `REQ-rerere-eligible`):
	//    Captures `f.txt` (regular stages 2 & 3) and reports `del.txt` as `IneligibleUnmerged`!
	sum1, err := rerere.RecordWorktree(ctx, env.wt, store, recOpts)
	if err != nil {
		t.Fatalf("RecordWorktree capture: %v", err)
	}
	if len(sum1.Captured) != 1 || sum1.Captured[0].Path != "f.txt" || len(sum1.IneligibleUnmerged) != 1 || sum1.IneligibleUnmerged[0] != "del.txt" {
		t.Fatalf("unexpected RecordSummary: %+v", sum1)
	}
	capturedID := sum1.Captured[0].Identity

	// 3. Test `REQ-rerere-recapture` + `REQ-rerere-scan-malformed`:
	//    Edit `f.txt` to an unterminated conflict marker (`<<<<<<< ours\nunterminated\n`) ->
	//    `RecordWorktree` skips `f.txt` without failing, discards its preimage, and clears `MERGE_RR`!
	_ = env.ws.WriteFile(ctx, "f.txt", strings.NewReader("<<<<<<< ours\nunterminated\n"), worktree.WriteOptions{})
	sumMalformed, err := rerere.RecordWorktree(ctx, env.wt, store, recOpts)
	if err != nil {
		t.Fatalf("RecordWorktree on malformed markers failed: %v", err)
	}
	if len(sumMalformed.SkippedMalformed) != 1 || sumMalformed.SkippedMalformed[0] != "f.txt" || len(sumMalformed.Tracking) != 0 {
		t.Fatalf("expected SkippedMalformed=[f.txt] and empty Tracking, got %+v", sumMalformed)
	}
	if _, pErr := store.ReadPreimage(ctx, capturedID, 0); !errors.Is(pErr, filetree.ErrNoEntry) {
		t.Fatalf("expected preimage discarded on malformed scan, got %v", pErr)
	}

	// Restore valid conflict markers in `f.txt`, recapture preimage, then resolve `f.txt` to `"resolved\n=======\n"` (note non-opening `=======` outside conflict!) and record resolution (`REQ-rerere-record-resolution`, `REQ-rerere-record-idempotent`)!
	_ = env.ws.WriteFile(ctx, "f.txt", strings.NewReader("ctx\n<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> topic\n"), worktree.WriteOptions{})
	sumRecap, err := rerere.RecordWorktree(ctx, env.wt, store, recOpts)
	if err != nil || len(sumRecap.Captured) != 1 {
		t.Fatalf("recapture = (%+v, %v)", sumRecap, err)
	}
	_ = env.ws.WriteFile(ctx, "f.txt", strings.NewReader("ctx\nresolved\n=======\n"), worktree.WriteOptions{})
	sumRes, err := rerere.RecordWorktree(ctx, env.wt, store, recOpts)
	if err != nil || len(sumRes.RecordedResolutions) != 1 || len(sumRes.Tracking) != 0 {
		t.Fatalf("record resolution = (%+v, %v)", sumRes, err)
	}
	postImg, err := store.ReadPostimage(ctx, capturedID, 0)
	if err != nil || string(postImg.Bytes) != "ctx\nresolved\n=======\n" {
		t.Fatalf("postimage = (%+v, %v)", postImg, err)
	}
	// Repeating `RecordWorktree` after tracking was already withdrawn is a completed no-op (`REQ-rerere-record-idempotent`)!
	sumNoop, err := rerere.RecordWorktree(ctx, env.wt, store, recOpts)
	if err != nil || len(sumNoop.Captured) != 0 || len(sumNoop.RecordedResolutions) != 0 {
		t.Fatalf("expected idempotent no-op after tracking withdrawn, got (%+v, %v)", sumNoop, err)
	}

	// Clean up stopped merge (`Abort` with `NativeStyle: true`) — verify `merge --abort` does NOT delete `rr-cache` postimage (`REQ-rerere-hooks`)!
	if err := env.wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge, NativeStyle: true, ConflictRecorder: rec}); err != nil {
		t.Fatalf("Merge Abort: %v", err)
	}
	if _, err := store.ReadPostimage(ctx, capturedID, 0); err != nil {
		t.Fatalf("expected merge Abort to retain rr-cache recording, got %v", err)
	}

	// 4. Re-merge `cTheirs` with `AutoUpdate == false`: replays `"ctx\nresolved\n=======\n"` into workspace, updates postimage mtime to `tReplay`, withdraws `f.txt` from `MERGE_RR`, and keeps index stages `1..3` intact (`REQ-rerere-install`, `REQ-rerere-replay-use`)!
	tReplay := now.Add(5 * time.Minute)
	now = tReplay
	mOpts.ConflictRecorder = rec
	mRes2, err := env.wt.Merge(ctx, mOpts)
	if err != nil || mRes2.Clean {
		t.Fatalf("second Merge = (%+v, %v)", mRes2, err)
	}
	replayedBytes, _ := env.ws.ReadFile(ctx, "f.txt")
	if string(replayedBytes) != "ctx\nresolved\n=======\n" {
		t.Fatalf("replayed workspace bytes = %q", string(replayedBytes))
	}
	postAfterReplay, _ := store.ReadPostimage(ctx, capturedID, 0)
	if !postAfterReplay.ModTime.Equal(tReplay) {
		t.Fatalf("expected postimage mtime updated to %v, got %v", tReplay, postAfterReplay.ModTime)
	}
	curIdx2, _ := env.wt.Index(ctx)
	if !curIdx2.IsPathConflicted("f.txt") {
		t.Fatalf("expected f.txt conflict stages retained when AutoUpdate=false")
	}
	_ = env.wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge, NativeStyle: true})

	// 5. Re-merge with `AutoUpdate == true`: stages `f.txt` to stage 0 (recording ResolveUndo) while leaving `del.txt` unmerged (`REQ-rerere-autoupdate`)!
	autoOpts := recOpts
	autoOpts.AutoUpdate = true
	autoRec, _ := rerere.NewRecorder(store, autoOpts)
	mOpts.ConflictRecorder = autoRec
	mOpts.AutoUpdateRerere = true
	_, err = env.wt.Merge(ctx, mOpts)
	if err != nil {
		t.Fatalf("Merge with AutoUpdate: %v", err)
	}
	curIdx3, _ := env.wt.Index(ctx)
	if curIdx3.IsPathConflicted("f.txt") {
		t.Fatalf("expected AutoUpdate to stage f.txt to stage 0")
	}
	if !curIdx3.IsPathConflicted("del.txt") {
		t.Fatalf("expected unrelated del.txt conflict untouched by AutoUpdate")
	}
	if len(curIdx3.ResolveUndo()) == 0 {
		t.Fatalf("expected ResolveUndo recorded for auto-updated f.txt")
	}
	_ = env.wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge, NativeStyle: true})

	// 6. Conflicted `ApplyStash` + `ClearWorktree` (`REQ-rerere-stash-hook`, `REQ-rerere-stopped-tracking`):
	//    Create a stash modifying `f.txt` -> `"ctx\nstash-change\n"` on `baseCommit`, then apply on `cOurs`!
	_, _ = env.refs.Update(ctx, reference.Batch{Updates: []reference.Update{
		{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(baseCommit.ID())},
	}})
	_, _ = env.wt.Checkout(ctx, worktree.CheckoutOptions{Mode: worktree.CheckoutReset, TargetTree: mustPersistTree(t, ctx, env.objs, map[string]string{
		"f.txt":   "ctx\nbase\n",
		"del.txt": "delete-vs-modify\n",
	}), AllowOverwriteAll: true})
	_ = env.ws.WriteFile(ctx, "f.txt", strings.NewReader("ctx\nstash-side\n"), worktree.WriteOptions{})
	capStash, err := env.wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		Author:    testActor(),
		Committer: testActor(),
	})
	if err != nil || capStash.NoChanges {
		t.Fatalf("CaptureStash = (%+v, %v)", capStash, err)
	}
	_, _ = env.refs.Update(ctx, reference.Batch{Updates: []reference.Update{
		{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(cOurs.ID())},
	}})
	_, _ = env.wt.Checkout(ctx, worktree.CheckoutOptions{Mode: worktree.CheckoutReset, TargetTree: tOurs, AllowOverwriteAll: true})

	stashRes, err := env.wt.ApplyStash(ctx, worktree.ApplyStashOptions{
		StashID:          capStash.StashCommit.ID(),
		Merge:            merge.DefaultTreeOptions(),
		ConflictRecorder: rec,
	})
	if err != nil || stashRes.Clean {
		t.Fatalf("ApplyStash = (%+v, %v)", stashRes, err)
	}
	stStatus, err := rerere.StatusWorktree(ctx, env.wt, rerere.DefaultInspectOptions(object.SHA1))
	if err != nil || len(stStatus.Records) != 1 {
		t.Fatalf("StatusWorktree after conflicted stash = (%+v, %v)", stStatus, err)
	}
	clrRes, err := rerere.ClearWorktree(ctx, env.wt, store, rerere.DefaultClearOptions())
	if err != nil || len(clrRes.Cleared) != 1 {
		t.Fatalf("ClearWorktree at stash stop = (%+v, %v)", clrRes, err)
	}
	// Working file and unmerged index remain intact after `ClearWorktree` at stash stop!
	idxAfterClr, _ := env.wt.Index(ctx)
	if !idxAfterClr.IsPathConflicted("f.txt") {
		t.Fatalf("expected unmerged index preserved after ClearWorktree at stash stop")
	}

	// 7. Standalone RecordWorktree with AutoUpdate + RecorderOptions.Filter applies inbound FilterClean when staging!
	filterCalled := false
	rwOpts := rerere.DefaultRecorderOptions()
	rwOpts.AutoUpdate = true
	rwOpts.Clock = object.ClockFunc(func() time.Time { return now })
	rwOpts.Filter = worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		if req.Direction == worktree.FilterClean {
			filterCalled = true
			raw, rErr := io.ReadAll(src)
			if rErr != nil {
				return nil, rErr
			}
			return io.NopCloser(bytes.NewReader(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")))), nil
		}
		return io.NopCloser(src), nil
	})
	_ = env.wt.QuitAll(ctx, worktree.QuitOptions{})
	_, _ = env.wt.Checkout(ctx, worktree.CheckoutOptions{Mode: worktree.CheckoutReset, TargetTree: tOurs, AllowOverwriteAll: true})
	mNoRec := worktree.DefaultMergeOptions()
	mNoRec.Heads = []object.ID{cTheirs.ID()}
	if _, err := env.wt.Merge(ctx, mNoRec); err != nil {
		t.Fatalf("Merge without recorder: %v", err)
	}
	rwSum, err := rerere.RecordWorktree(ctx, env.wt, store, rwOpts)
	if err != nil || len(rwSum.AutoUpdatedPaths) != 1 || !filterCalled {
		t.Fatalf("RecordWorktree(AutoUpdate + Filter) = (%+v, %v), filterCalled=%v", rwSum, err, filterCalled)
	}

	// 8. Nil AcquireMergeRR fails with ErrInvalidOptions across RecordConflicts, RecordResolved, and ClearConflicts!
	if _, err := rec.RecordConflicts(ctx, worktree.ConflictRecordRequest{Workspace: env.ws}); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("RecordConflicts(nil AcquireMergeRR) = %v, want ErrInvalidOptions", err)
	}
	if _, err := rec.RecordResolved(ctx, worktree.ResolvedRecordRequest{Workspace: env.ws}); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("RecordResolved(nil AcquireMergeRR) = %v, want ErrInvalidOptions", err)
	}
	if _, err := rec.ClearConflicts(ctx, worktree.ConflictClearRequest{}); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("ClearConflicts(nil AcquireMergeRR) = %v, want ErrInvalidOptions", err)
	}

	// 9. Resolving a tracked conflict by deleting the file from workspace emits StepRemoveTracking in RecordWorktree!
	delEnv := newTestWorktreeEnv(t, ctx, object.SHA1, map[string]string{"del.txt": "base\n"})
	delStore, _ := rerere.NewMemStore(object.SHA1)
	b2Del, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ours-del\n"))
	b3Del, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("theirs-del\n"))
	_ = delEnv.objs.Persist(ctx, b2Del, b3Del)
	delIdx, _ := delEnv.wt.Index(ctx)
	_, _ = delIdx.Remove("del.txt")
	_, _ = delIdx.SetWithOptions(index.Entry{Path: "del.txt", Mode: object.ModeRegular, ID: b2Del.ID(), Stage: index.StageOurs}, index.SetOptions{})
	_, _ = delIdx.SetWithOptions(index.Entry{Path: "del.txt", Mode: object.ModeRegular, ID: b3Del.ID(), Stage: index.StageTheirs}, index.SetOptions{})
	delSnap, _ := delEnv.idx.ReadIndex(ctx)
	_, _ = delEnv.idx.ReplaceIndex(ctx, delSnap, delIdx)
	_ = delEnv.ws.WriteFile(ctx, "del.txt", strings.NewReader("<<<<<<< a\nours-del\n=======\ntheirs-del\n>>>>>>> b\n"), worktree.WriteOptions{})
	capSum, err := rerere.RecordWorktree(ctx, delEnv.wt, delStore, rerere.DefaultRecorderOptions())
	if err != nil || len(capSum.Captured) != 1 {
		t.Fatalf("RecordWorktree capture before delete = (%+v, %v)", capSum, err)
	}
	// Resolve by removing `del.txt` from index and workspace (`git rm del.txt`).
	_, _ = delIdx.Remove("del.txt")
	delSnap2, _ := delEnv.idx.ReadIndex(ctx)
	_, _ = delEnv.idx.ReplaceIndex(ctx, delSnap2, delIdx)
	_ = delEnv.ws.Remove(ctx, "del.txt")
	delSum, err := rerere.RecordWorktree(ctx, delEnv.wt, delStore, rerere.DefaultRecorderOptions())
	if err != nil {
		t.Fatalf("RecordWorktree after deleting tracked file: %v", err)
	}
	foundRemoveStep := false
	for _, st := range delSum.CacheSteps {
		if st.Kind == rerere.StepRemoveTracking {
			foundRemoveStep = true
		}
	}
	if !foundRemoveStep {
		t.Fatalf("expected StepRemoveTracking in CacheSteps after deleting tracked file, got %+v", delSum.CacheSteps)
	}
}

func TestRecorderIdempotenceRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-rerere-record-idempotent", "REQ-rerere-capture")
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		env := newTestWorktreeEnv(t, ctx, object.SHA1, map[string]string{"a.txt": "base\n"})
		store, _ := rerere.NewMemStore(object.SHA1)
		ts := time.Unix(rapid.Int64Range(10_000, 90_000).Draw(rt, "ts"), 0).UTC()
		opts := rerere.DefaultRecorderOptions()
		opts.Clock = object.ClockFunc(func() time.Time { return ts })

		// Seed unmerged index stages 2 & 3 on `a.txt`.
		b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ours\n"))
		b3, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("theirs\n"))
		_ = env.objs.Persist(ctx, b2, b3)
		curIdx, _ := env.wt.Index(ctx)
		_, _ = curIdx.Remove("a.txt")
		_, _ = curIdx.SetWithOptions(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: b2.ID(), Stage: index.StageOurs}, index.SetOptions{})
		_, _ = curIdx.SetWithOptions(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: b3.ID(), Stage: index.StageTheirs}, index.SetOptions{})
		snap, _ := env.idx.ReadIndex(ctx)
		_, _ = env.idx.ReplaceIndex(ctx, snap, curIdx)

		_ = env.ws.WriteFile(ctx, "a.txt", strings.NewReader("<<<<<<< a\nours\n=======\ntheirs\n>>>>>>> b\n"), worktree.WriteOptions{})
		s1, err := rerere.RecordWorktree(ctx, env.wt, store, opts)
		if err != nil || len(s1.Captured) != 1 {
			rt.Fatalf("capture failed: (%+v, %v)", s1, err)
		}
		resolved := rapid.StringMatching(`res-[a-z0-9]{1,8}`).Draw(rt, "resolved") + "\n"
		_ = env.ws.WriteFile(ctx, "a.txt", strings.NewReader(resolved), worktree.WriteOptions{})
		s2, err := rerere.RecordWorktree(ctx, env.wt, store, opts)
		if err != nil || len(s2.RecordedResolutions) != 1 {
			rt.Fatalf("resolution failed: (%+v, %v)", s2, err)
		}
		// Repeat resolution recording -> must be idempotent no-op!
		s3, err := rerere.RecordWorktree(ctx, env.wt, store, opts)
		if err != nil || len(s3.Captured) != 0 || len(s3.RecordedResolutions) != 0 {
			rt.Fatalf("repeat resolution not idempotent: (%+v, %v)", s3, err)
		}
	})
}

func TestRecorderClockDeterminismAndTypedNilRejection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-rerere-inputs", "REQ-rerere-explicit")
	ctx := context.Background()

	store, err := rerere.NewMemStore(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	env := newTestWorktreeEnv(t, ctx, object.SHA1, map[string]string{"a.txt": "base\n"})

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	badOpts := rerere.DefaultRecorderOptions()
	badOpts.Clock = object.ClockFunc(nil)
	if _, err := rerere.NewRecorder(store, badOpts); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("NewRecorder(ClockFunc(nil)) = %v, want ErrInvalidOptions", err)
	}
	if _, err := rerere.RecordWorktree(canceledCtx, env.wt, store, badOpts); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("RecordWorktree(ClockFunc(nil)) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}

	// Nil Clock uses deterministic fallback timestamp (1970-01-01T00:00:01Z) rather than host wall clock.
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ours\n"))
	b3, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("theirs\n"))
	_ = env.objs.Persist(ctx, b2, b3)
	curIdx, _ := env.wt.Index(ctx)
	_, _ = curIdx.Remove("a.txt")
	_, _ = curIdx.SetWithOptions(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: b2.ID(), Stage: index.StageOurs}, index.SetOptions{})
	_, _ = curIdx.SetWithOptions(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: b3.ID(), Stage: index.StageTheirs}, index.SetOptions{})
	snap, _ := env.idx.ReadIndex(ctx)
	_, _ = env.idx.ReplaceIndex(ctx, snap, curIdx)
	_ = env.ws.WriteFile(ctx, "a.txt", strings.NewReader("<<<<<<< a\nours\n=======\ntheirs\n>>>>>>> b\n"), worktree.WriteOptions{})

	sum, err := rerere.RecordWorktree(ctx, env.wt, store, rerere.DefaultRecorderOptions())
	if err != nil || len(sum.Captured) != 1 {
		t.Fatalf("RecordWorktree(default nil Clock) = (%+v, %v)", sum, err)
	}
	preImg, err := store.ReadPreimage(ctx, sum.Captured[0].Identity, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantEpoch := time.Unix(1, 0).UTC()
	if !preImg.ModTime.Equal(wantEpoch) {
		t.Fatalf("preimage ModTime = %v, want deterministic %v", preImg.ModTime, wantEpoch)
	}
}
