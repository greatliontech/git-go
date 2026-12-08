package rerere_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestStatusRemainingDiffClearAndForget(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-status",
		"REQ-rerere-remaining",
		"REQ-rerere-diff",
		"REQ-rerere-clear",
		"REQ-rerere-forget",
		"REQ-rerere-forget-absent",
		"REQ-rerere-clear-guarantee",
		"REQ-rerere-clear-recovery",
	)
	ctx := context.Background()

	env := newTestWorktreeEnv(t, ctx, object.SHA1, map[string]string{
		"a.txt":   "l1\nbase-a\nl2\n",
		"b.txt":   "l1\nbase-b\nl2\n",
		"del.txt": "base-del\n",
	})
	baseHeadVal, _ := env.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	baseCommitObj, _ := env.objs.Object(ctx, baseHeadVal.TargetID())
	baseCommit := object.BindReader(baseCommitObj.(object.Commit), env.objs).(object.Commit)

	tOurs := mustPersistTree(t, ctx, env.objs, map[string]string{
		"a.txt": "l1\nours-a\nl2\n",
		"b.txt": "l1\nours-b\nl2\n",
	})
	cOurs := mustPersistCommit(t, ctx, env.objs, tOurs, []object.Commit{baseCommit}, "ours\n")

	tTheirs := mustPersistTree(t, ctx, env.objs, map[string]string{
		"a.txt":   "l1\ntheirs-a\nl2\n",
		"b.txt":   "l1\ntheirs-b\nl2\n",
		"del.txt": "theirs-del\n",
	})
	cTheirs := mustPersistCommit(t, ctx, env.objs, tTheirs, []object.Commit{baseCommit}, "theirs\n")

	_, _ = env.refs.Update(ctx, reference.Batch{Updates: []reference.Update{
		{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(cOurs.ID())},
	}})
	_, _ = env.wt.Checkout(ctx, worktree.CheckoutOptions{Mode: worktree.CheckoutReset, TargetTree: tOurs, AllowOverwriteAll: true})

	cacheTree := filetree.NewMem(filetree.MemOptions{})
	store, err := rerere.NewTreeStore(cacheTree, rerere.DefaultTreeStoreOptions(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	recOpts := rerere.DefaultRecorderOptions()
	recOpts.Clock = object.ClockFunc(func() time.Time { return time.Unix(1_700_000_500, 0).UTC() })
	rec, _ := rerere.NewRecorder(store, recOpts)

	// Merge cTheirs -> conflicts on `a.txt`, `b.txt` (tracked in MERGE_RR) and `del.txt` (delete/modify, ineligible)!
	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = []object.ID{cTheirs.ID()}
	mOpts.ConflictRecorder = rec
	mOpts.Prepare.Committer = testActor()
	_, err = env.wt.Merge(ctx, mOpts)
	if err != nil {
		t.Fatal(err)
	}

	// 1. `StatusWorktree`: returns `a.txt` and `b.txt` in bytewise order without rescanning files!
	stRes, err := rerere.StatusWorktree(ctx, env.wt, rerere.DefaultInspectOptions(object.SHA1))
	if err != nil || len(stRes.Records) != 2 || stRes.Records[0].Path != "a.txt" || stRes.Records[1].Path != "b.txt" {
		t.Fatalf("StatusWorktree = (%+v, %v)", stRes, err)
	}

	// 2. `RemainingWorktree`: includes `a.txt`, `b.txt` (Tracked) AND `del.txt` (IneligibleUnmerged)!
	//    When `a.txt` is staged (`wt.Add`), `RemainingWorktree` omits `a.txt` while `StatusWorktree` still shows `a.txt` (until `RecordWorktree` withdraws it)!
	rem1, err := rerere.RemainingWorktree(ctx, env.wt, rerere.DefaultInspectOptions(object.SHA1))
	if err != nil || len(rem1.Entries) != 3 {
		t.Fatalf("RemainingWorktree initial = (%+v, %v)", rem1, err)
	}
	_ = env.ws.WriteFile(ctx, "a.txt", strings.NewReader("l1\nresolved-a\nl2\n"), worktree.WriteOptions{})
	_, _ = env.wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("a.txt")})

	rem2, err := rerere.RemainingWorktree(ctx, env.wt, rerere.DefaultInspectOptions(object.SHA1))
	if err != nil || len(rem2.Entries) != 2 || rem2.Entries[0].Path != "b.txt" || rem2.Entries[1].Path != "del.txt" {
		t.Fatalf("RemainingWorktree after staging a.txt = (%+v, %v)", rem2, err)
	}

	// 3. `DiffWorktree`: compares tracked preimage vs working file in-process (`REQ-rerere-diff`)!
	diffRes, err := rerere.DiffWorktree(ctx, env.wt, store, rerere.DefaultDiffOptions())
	if err != nil || len(diffRes.Entries) != 2 {
		t.Fatalf("DiffWorktree = (%+v, %v)", diffRes, err)
	}
	if !bytes.HasPrefix(diffRes.Entries[0].UnifiedBytes, []byte("--- a/a.txt\n+++ b/a.txt\n@@ ")) {
		t.Fatalf("unexpected UnifiedBytes for a.txt:\n%s", diffRes.Entries[0].UnifiedBytes)
	}
	customDiffOpts := rerere.DefaultDiffOptions()
	customDiffOpts.Lines.ContextLines = 0
	diffZeroCtx, err := rerere.DiffWorktree(ctx, env.wt, store, customDiffOpts)
	if err != nil || len(diffZeroCtx.Entries) != 2 {
		t.Fatalf("DiffWorktree(ContextLines=0) = (%+v, %v)", diffZeroCtx, err)
	}
	if bytes.Contains(diffZeroCtx.Entries[0].UnifiedBytes, []byte("\n l1\n")) || bytes.Contains(diffZeroCtx.Entries[0].UnifiedBytes, []byte("\n l2\n")) {
		t.Fatalf("expected zero context lines in UnifiedBytes:\n%s", diffZeroCtx.Entries[0].UnifiedBytes)
	}
	badDiffOpts := rerere.DefaultDiffOptions()
	badDiffOpts.Lines.ContextLines = -1
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := rerere.DiffWorktree(canceledCtx, env.wt, store, badDiffOpts); !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("DiffWorktree(negative ContextLines) = %v, want ErrInvalidLineOptions before ctx.Err()", err)
	}
	if _, err := rerere.Diff(canceledCtx, store, env.ws, nil, badDiffOpts); !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("Diff(negative ContextLines) = %v, want ErrInvalidLineOptions before ctx.Err()", err)
	}

	// 4. Record resolution on `a.txt` (leaving `b.txt` unresolved in `MERGE_RR`), then `ForgetWorktree`:
	//    - Unmatched pathspec returns unchanged success (`REQ-rerere-forget-absent`)!
	//    - `b.txt` has NO remembered resolution -> fails with `ErrResolutionAbsent` (`REQ-rerere-forget-absent`)!
	//    - `a.txt` (even though already stage-0 staged, reconstructed via `ResolveUndo`!) forgets cleanly, removes `postimage`, replaces `preimage`, and re-adds `a.txt` to `MERGE_RR` while keeping `wt.Index` stage-0 intact (`REQ-rerere-forget`)!
	if _, err := rerere.RecordWorktree(ctx, env.wt, store, recOpts); err != nil {
		t.Fatal(err)
	}
	fOpts := rerere.DefaultForgetOptions()
	fOpts.Pathspec = mustLiteralPathspec(t, "nonexistent.txt")
	fUnmatched, err := rerere.ForgetWorktree(ctx, env.wt, store, fOpts)
	if err != nil || len(fUnmatched.Forgotten) != 0 {
		t.Fatalf("unmatched ForgetWorktree = (%+v, %v)", fUnmatched, err)
	}

	// Mutual exclusion: Selector + non-empty Pathspec fails upfront (`ErrInvalidOptions`),
	// while typed-nil `difftree.SelectorFunc(nil)` is treated as unset.
	bothOpts := rerere.DefaultForgetOptions()
	bothOpts.Pathspec = mustLiteralPathspec(t, "a.txt")
	bothOpts.Selector = diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{Select: in.Path == "a.txt"}, nil
	})
	if _, err := rerere.ForgetWorktree(canceledCtx, env.wt, store, bothOpts); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("ForgetWorktree(Selector + Pathspec) = %v, want ErrInvalidOptions", err)
	}
	nilFnOpts := rerere.DefaultForgetOptions()
	nilFnOpts.Selector = diff.SelectorFunc(nil)
	nilFnOpts.Pathspec = mustLiteralPathspec(t, "nonexistent.txt")
	if nilFnRes, err := rerere.ForgetWorktree(ctx, env.wt, store, nilFnOpts); err != nil || len(nilFnRes.Forgotten) != 0 {
		t.Fatalf("ForgetWorktree(SelectorFunc(nil) + unmatched Pathspec) = (%+v, %v)", nilFnRes, err)
	}

	fOpts.Pathspec = mustLiteralPathspec(t, "b.txt")
	_, bForgetErr := rerere.ForgetWorktree(ctx, env.wt, store, fOpts)
	if !errors.Is(bForgetErr, rerere.ErrResolutionAbsent) {
		t.Fatalf("expected ErrResolutionAbsent on unresolved b.txt, got %v", bForgetErr)
	}

	selOpts := rerere.DefaultForgetOptions()
	selOpts.Selector = diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{Select: in.Path == "a.txt"}, nil
	})
	fARes, err := rerere.ForgetWorktree(ctx, env.wt, store, selOpts)
	if err != nil || len(fARes.Forgotten) != 1 || fARes.Forgotten[0].Path != "a.txt" {
		t.Fatalf("ForgetWorktree(Selector a.txt) = (%+v, %v)", fARes, err)
	}
	// Re-record `a.txt` and verify `Pathspec` alone (without any boolean gate) also forgets `a.txt`.
	if _, err := rerere.RecordWorktree(ctx, env.wt, store, recOpts); err != nil {
		t.Fatal(err)
	}
	fOpts.Pathspec = mustLiteralPathspec(t, "a.txt")
	fARes, err = rerere.ForgetWorktree(ctx, env.wt, store, fOpts)
	if err != nil || len(fARes.Forgotten) != 1 || fARes.Forgotten[0].Path != "a.txt" {
		t.Fatalf("ForgetWorktree(a.txt) = (%+v, %v)", fARes, err)
	}
	// Published index must NOT have been reverted to unmerged (`REQ-rerere-forget`: "without publishing that reconstructed index")!
	idxAfterForget, _ := env.wt.Index(ctx)
	if idxAfterForget.IsPathConflicted("a.txt") {
		t.Fatalf("ForgetWorktree must not publish reconstructed unmerged index")
	}
	// `postimage` for `a.txt` was removed while `preimage` exists with deterministic nil-Clock timestamp!
	if _, pErr := store.ReadPostimage(ctx, fARes.Forgotten[0].Identity, 0); !errors.Is(pErr, filetree.ErrNoEntry) {
		t.Fatalf("expected a.txt postimage removed after ForgetWorktree, got %v", pErr)
	}
	forgottenPre, err := store.ReadPreimage(ctx, fARes.Forgotten[0].Identity, 0)
	if err != nil {
		t.Fatal(err)
	}
	if wantEpoch := time.Unix(1, 0).UTC(); !forgottenPre.ModTime.Equal(wantEpoch) {
		t.Fatalf("forgotten preimage ModTime = %v, want deterministic %v", forgottenPre.ModTime, wantEpoch)
	}
	badClockForget := rerere.DefaultForgetOptions()
	badClockForget.Clock = object.ClockFunc(nil)
	if _, err := rerere.ForgetWorktree(canceledCtx, env.wt, store, badClockForget); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("ForgetWorktree(ClockFunc(nil)) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
	if _, err := rerere.Forget(canceledCtx, store, env.state, idxAfterForget, env.objs, badClockForget); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("Forget(ClockFunc(nil)) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}

	// 5. `ClearWorktree`: removes unresolved variants (`a.txt` and `b.txt`) + empty `rr-cache/<hex>` dirs and withdraws `MERGE_RR` (`REQ-rerere-clear`, `REQ-rerere-clear-guarantee`)!
	clrRes, err := rerere.ClearWorktree(ctx, env.wt, store, rerere.DefaultClearOptions())
	if err != nil || len(clrRes.Cleared) != 2 {
		t.Fatalf("ClearWorktree = (%+v, %v)", clrRes, err)
	}
	if _, hasRR, _ := env.wt.ReadMergeRR(ctx); hasRR {
		t.Fatalf("expected MERGE_RR removed by ClearWorktree")
	}

	// Empty 0-byte MERGE_RR removed by ClearWorktree MUST also report StepRemoveTracking!
	_ = env.state.WriteFileAtomic(ctx, "MERGE_RR", []byte{})
	emptyClr, err := rerere.ClearWorktree(ctx, env.wt, store, rerere.DefaultClearOptions())
	if err != nil || len(emptyClr.CacheSteps) != 1 || emptyClr.CacheSteps[0].Kind != rerere.StepRemoveTracking {
		t.Fatalf("ClearWorktree(0-byte MERGE_RR) = (%+v, %v), want StepRemoveTracking", emptyClr, err)
	}
}

func TestRemainingExcludesReplayedRegularAndResolvedPathsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-rerere-remaining", "REQ-rerere-status")
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		idx := index.New(object.SHA1)
		idA := makeConflictID(t, object.SHA1, 0x11)
		idB := makeConflictID(t, object.SHA1, 0x22)
		bID := object.SHA1.EmptyBlobID()

		stageA := rapid.Bool().Draw(rt, "stageA")
		includeReplayedUnmerged := rapid.Bool().Draw(rt, "replayedUnmerged")
		includePunted := rapid.Bool().Draw(rt, "punted")

		if stageA {
			_ = idx.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: bID, Stage: index.StageMerged})
		} else {
			_, _ = idx.SetWithOptions(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: bID, Stage: index.StageOurs}, index.SetOptions{})
			_, _ = idx.SetWithOptions(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: bID, Stage: index.StageTheirs}, index.SetOptions{})
		}
		_, _ = idx.SetWithOptions(index.Entry{Path: "b.txt", Mode: object.ModeRegular, ID: bID, Stage: index.StageOurs}, index.SetOptions{})
		_, _ = idx.SetWithOptions(index.Entry{Path: "b.txt", Mode: object.ModeRegular, ID: bID, Stage: index.StageTheirs}, index.SetOptions{})
		if includeReplayedUnmerged {
			// Replayed regular file: unmerged stages 2 & 3 in index, NOT in MERGE_RR!
			_, _ = idx.SetWithOptions(index.Entry{Path: "replayed.txt", Mode: object.ModeRegular, ID: bID, Stage: index.StageOurs}, index.SetOptions{})
			_, _ = idx.SetWithOptions(index.Entry{Path: "replayed.txt", Mode: object.ModeRegular, ID: bID, Stage: index.StageTheirs}, index.SetOptions{})
		}
		if includePunted {
			// Delete/modify conflict: stage 1 & 2 only (punted)!
			_, _ = idx.SetWithOptions(index.Entry{Path: "punted.txt", Mode: object.ModeRegular, ID: bID, Stage: index.StageBase}, index.SetOptions{})
			_, _ = idx.SetWithOptions(index.Entry{Path: "punted.txt", Mode: object.ModeRegular, ID: bID, Stage: index.StageOurs}, index.SetOptions{})
		}

		rawRR, err := rerere.EncodeTracking([]rerere.TrackedConflict{
			{Path: "a.txt", Identity: idA, Variant: 0},
			{Path: "b.txt", Identity: idB, Variant: 0},
		}, nil)
		if err != nil {
			rt.Fatal(err)
		}
		rem, err := rerere.Remaining(ctx, rawRR, idx, rerere.DefaultInspectOptions(object.SHA1))
		if err != nil {
			rt.Fatal(err)
		}
		var got []string
		for _, e := range rem.Entries {
			got = append(got, e.Path)
			if e.Path == "replayed.txt" {
				rt.Fatalf("replayed regular file must not be reintroduced in Remaining")
			}
			if stageA && e.Path == "a.txt" {
				rt.Fatalf("stage-0 resolved path a.txt must not appear in Remaining")
			}
		}
		if includePunted {
			foundPunted := false
			for _, p := range got {
				if p == "punted.txt" {
					foundPunted = true
				}
			}
			if !foundPunted {
				rt.Fatalf("expected punted.txt in Remaining, got %v", got)
			}
		}
	})
}

func TestWorktreeInspectFormatAndWorkspacePrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	env := newTestWorktreeEnv(t, ctx, object.SHA1, map[string]string{"f.txt": "v\n"})
	badFmtOpts := rerere.DefaultInspectOptions(object.Format(99))
	if _, err := rerere.StatusWorktree(ctx, env.wt, badFmtOpts); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("StatusWorktree(invalid Format) = %v, want ErrInvalidOptions", err)
	}
	if _, err := rerere.RemainingWorktree(ctx, env.wt, badFmtOpts); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("RemainingWorktree(invalid Format) = %v, want ErrInvalidOptions", err)
	}

	wsNilWT, err := worktree.Open(env.objs, env.refs, nil, env.idx)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := rerere.NewMemStore(object.SHA1)
	if _, err := rerere.DiffWorktree(ctx, wsNilWT, store, rerere.DefaultDiffOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("DiffWorktree(nil Workspace) = %v, want ErrCapabilityUnavailable", err)
	}
}
