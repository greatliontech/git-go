package notes_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	pnotes "github.com/greatliontech/git-go/porcelain/notes"
	"github.com/greatliontech/git-go/reference"
)

func TestMergeControlsTrivialAndFiveStrategies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	env := newNotesEnv(t, ctx, object.SHA1, 3)
	c0, c1 := env.commits[0].ID(), env.commits[1].ID()

	// Strategy enum round-trips & validation:
	if !pnotes.MergeStrategyUnset.Valid() || pnotes.MergeStrategyUnset.String() != "" {
		t.Fatalf("unexpected MergeStrategyUnset: valid=%v str=%q", pnotes.MergeStrategyUnset.Valid(), pnotes.MergeStrategyUnset.String())
	}
	if coreUnset, ok := pnotes.MergeStrategyUnset.Core(); !ok || coreUnset != objnotes.StrategyManual {
		t.Fatalf("MergeStrategyUnset.Core() = (%v, %v), want StrategyManual", coreUnset, ok)
	}
	for _, tc := range []struct {
		name string
		s    pnotes.MergeStrategy
		core objnotes.MergeStrategy
	}{
		{"manual", pnotes.MergeStrategyManual, objnotes.StrategyManual},
		{"ours", pnotes.MergeStrategyOurs, objnotes.StrategyOurs},
		{"theirs", pnotes.MergeStrategyTheirs, objnotes.StrategyTheirs},
		{"union", pnotes.MergeStrategyUnion, objnotes.StrategyUnion},
		{"cat_sort_uniq", pnotes.MergeStrategyCatSortUniq, objnotes.StrategyCatSortUniq},
	} {
		parsed, ok := pnotes.ParseMergeStrategy(tc.name)
		if !ok || parsed != tc.s || parsed.String() != tc.name || !parsed.Valid() {
			t.Fatalf("ParseMergeStrategy(%q) = (%v, %v)", tc.name, parsed, ok)
		}
		gotCore, ok := parsed.Core()
		if !ok || gotCore != tc.core {
			t.Fatalf("%s.Core() = (%v, %v), want %v", tc.name, gotCore, ok, tc.core)
		}
		fromCore, ok := pnotes.MergeStrategyFromCore(tc.core)
		if !ok || fromCore != tc.s {
			t.Fatalf("MergeStrategyFromCore(%v) = (%v, %v), want %v", tc.core, fromCore, ok, tc.s)
		}
	}
	if _, ok := pnotes.ParseMergeStrategy("invalid"); ok {
		t.Fatal("expected ParseMergeStrategy(\"invalid\") false")
	}
	if _, ok := pnotes.MergeStrategyFromCore(objnotes.MergeStrategy(99)); ok {
		t.Fatal("expected MergeStrategyFromCore(99) false")
	}
	badStrat := pnotes.MergeStrategy(99)
	if badStrat.Valid() || !strings.Contains(badStrat.String(), "99") {
		t.Fatalf("unexpected invalid MergeStrategy(99): valid=%v str=%q", badStrat.Valid(), badStrat.String())
	}

	// Option validation: invalid strategy, RemoteRef+Remote mutual exclusion, missing operand -> ErrInvalidOptions:
	if _, err := pnotes.Merge(ctx, env.wtTarget, pnotes.MergeRequest{Remote: "other", Strategy: badStrat}); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("unknown Strategy err = %v, want ErrInvalidOptions", err)
	}
	if _, err := pnotes.Merge(ctx, env.wtTarget, pnotes.MergeRequest{
		RemoteRef: reference.MustNewName("refs/notes/other"),
		Remote:    "other",
	}); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("RemoteRef+Remote err = %v, want ErrInvalidOptions", err)
	}
	if _, err := pnotes.Merge(ctx, env.wtTarget, pnotes.MergeRequest{}); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("missing Remote err = %v", err)
	}

	// Both local and remote absent -> ErrPreconditionFailed (`REQ-notes-trivial-merge`):
	if _, err := pnotes.Merge(ctx, env.stTarget, pnotes.DefaultMergeRequest("other")); !errors.Is(err, pnotes.ErrPreconditionFailed) {
		t.Fatalf("both absent err = %v, want ErrPreconditionFailed", err)
	}
	if _, err := pnotes.Merge(ctx, env.stTarget, pnotes.MergeRequest{
		RemoteRef: reference.MustNewName("refs/notes/other"),
	}); !errors.Is(err, pnotes.ErrPreconditionFailed) {
		t.Fatalf("both absent via RemoteRef err = %v, want ErrPreconditionFailed", err)
	}

	// Seed remote `refs/notes/remote` when local `refs/notes/commits` is absent -> fast-forward:
	addRem := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("base note")))
	addRem.Selection.Explicit = "remote"
	addRem.Object = pnotes.ObjectSpec{ID: c0}
	addRem.Identity = probeIdentityOptions()
	remBase, err := pnotes.Add(ctx, env.stTarget, addRem)
	if err != nil {
		t.Fatal(err)
	}
	ffReq := pnotes.DefaultMergeRequest("remote")
	ffReq.Identity = probeIdentityOptions()
	ffRes, err := pnotes.Merge(ctx, env.stTarget, ffReq)
	if err != nil || !ffRes.FastForward || ffRes.CommitID != remBase.CommitID {
		t.Fatalf("fast-forward from absent local = (%+v, %v)", ffRes, err)
	}
	if ffRes.HistoryMessage != "notes: Merged notes from refs/notes/remote into refs/notes/commits" {
		t.Fatalf("unexpected FF HistoryMessage: %q", ffRes.HistoryMessage)
	}

	// Merging an absent remote into present local -> OutcomeUnchanged / UpToDate:
	upRes, err := pnotes.Merge(ctx, env.stTarget, pnotes.DefaultMergeRequest("missing-remote"))
	if err != nil || !upRes.UpToDate || upRes.Outcome != pnotes.OutcomeUnchanged {
		t.Fatalf("absent remote merge = (%+v, %v)", upRes, err)
	}

	// Diverge local (`z\na\n`) and remote (`b\na\n\x00ignored\n`) on c0, plus non-conflicting c1 on remote:
	updLocal := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("z\na\n")))
	updLocal.Object = pnotes.ObjectSpec{ID: c0}
	updLocal.Force = true
	updLocal.Identity = probeIdentityOptions()
	localTip, err := pnotes.Add(ctx, env.stTarget, updLocal)
	if err != nil {
		t.Fatal(err)
	}

	rawNulBlob := mustPersistBlob(t, ctx, env.objs, "b\na\n\x00after-nul\n")
	updRem0 := pnotes.DefaultAddRequest(pnotes.ReuseBlobID(rawNulBlob.ID()))
	updRem0.Selection.Explicit = "remote"
	updRem0.Object = pnotes.ObjectSpec{ID: c0}
	updRem0.Force = true
	updRem0.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, env.stTarget, updRem0); err != nil {
		t.Fatal(err)
	}
	updRem1 := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("remote c1")))
	updRem1.Selection.Explicit = "remote"
	updRem1.Object = pnotes.ObjectSpec{ID: c1}
	updRem1.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, env.stTarget, updRem1); err != nil {
		t.Fatal(err)
	}

	checkStrategy := func(stratName, wantC0 string) {
		t.Helper()
		branchRef := reference.MustNewName("refs/notes/strat-" + stratName)
		if _, err := env.refs.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: branchRef, New: reference.SetDirect(localTip.CommitID)}},
		}); err != nil {
			t.Fatal(err)
		}
		mReq := pnotes.DefaultMergeRequest("remote")
		mReq.Selection.Ref = branchRef
		stratVal, ok := pnotes.ParseMergeStrategy(stratName)
		if !ok {
			t.Fatalf("ParseMergeStrategy(%q) failed", stratName)
		}
		mReq.Strategy = stratVal
		mReq.Identity = probeIdentityOptions()
		mOut, err := pnotes.Merge(ctx, env.stTarget, mReq)
		if err != nil || mOut.Outcome != pnotes.OutcomeComplete {
			t.Fatalf("strategy %s = (%+v, %v)", stratName, mOut, err)
		}
		// Commit message has NO trailing LF (`REQ-notes-merge-message`):
		if strings.HasSuffix(mOut.ProposedMessage, "\n") {
			t.Fatalf("strategy %s ProposedMessage has trailing LF: %q", stratName, mOut.ProposedMessage)
		}
		sh0, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{
			Selection: pnotes.RefSelection{Ref: branchRef},
			Object:    pnotes.ObjectSpec{ID: c0},
		})
		if err != nil || string(sh0.Content) != wantC0 {
			t.Fatalf("strategy %s c0 content = %q, want %q (err=%v)", stratName, sh0.Content, wantC0, err)
		}
		sh1, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{
			Selection: pnotes.RefSelection{Ref: branchRef},
			Object:    pnotes.ObjectSpec{ID: c1},
		})
		if err != nil || string(sh1.Content) != "remote c1\n" {
			t.Fatalf("strategy %s failed to retain non-conflicting c1: (%+v, %v)", stratName, sh1, err)
		}
	}

	checkStrategy("ours", "z\na\n")
	checkStrategy("theirs", "b\na\n\x00after-nul\n")
	checkStrategy("union", "z\na\n\nb\na\n\x00after-nul\n")
	// `cat_sort_uniq` truncates at first NUL, removes empty lines, sorts & deduplicates (`REQ-notes-sort-uniq`):
	checkStrategy("cat_sort_uniq", "a\nb\nz\n")
}

func TestManualMergeWorktreeStateTreeFinalizeAbortAndInProcessResolve(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newNotesEnv(t, ctx, object.SHA1, 2)
	c0, c1 := env.commits[0].ID(), env.commits[1].ID()

	// Seed conflicting add/add on c0 and c1 between local and remote:
	for _, id := range []object.ID{c0, c1} {
		lReq := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("ours-" + id.String()[:6])))
		lReq.Object = pnotes.ObjectSpec{ID: id}
		lReq.Identity = probeIdentityOptions()
		if _, err := pnotes.Add(ctx, env.wtTarget, lReq); err != nil {
			t.Fatal(err)
		}
		rReq := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("theirs-" + id.String()[:6])))
		rReq.Selection.Explicit = "remote"
		rReq.Object = pnotes.ObjectSpec{ID: id}
		rReq.Identity = probeIdentityOptions()
		if _, err := pnotes.Add(ctx, env.wtTarget, rReq); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Worktree manual merge installs `.git/NOTES_MERGE_*` + `NOTES_MERGE_WORKTREE/<oid>`, leaves ref unmoved:
	beforeTip, _ := reference.Resolve(ctx, env.refs, reference.MustNewName(pnotes.DefaultNotesRef))
	mReq := pnotes.DefaultMergeRequest("remote")
	mReq.Identity = probeIdentityOptions()
	mOut, err := pnotes.Merge(ctx, env.wtTarget, mReq)
	if err != nil || mOut.Outcome != pnotes.OutcomeStoppedConflict || len(mOut.NoteConflicts) != 2 {
		t.Fatalf("manual worktree Merge = (%+v, %v)", mOut, err)
	}
	midTip, _ := reference.Resolve(ctx, env.refs, reference.MustNewName(pnotes.DefaultNotesRef))
	if midTip.ID != beforeTip.ID {
		t.Fatal("stopped manual merge moved destination ref")
	}

	// Resolve c0 in NOTES_MERGE_WORKTREE and delete c1's file (which deletes note on c1 per `REQ-notes-complete`):
	if err := env.state.WriteFileAtomic(ctx, "NOTES_MERGE_WORKTREE/"+c0.String(), []byte("resolved c0\n")); err != nil {
		t.Fatal(err)
	}
	if err := env.state.RemoveFile(ctx, "NOTES_MERGE_WORKTREE/"+c1.String()); err != nil {
		t.Fatal(err)
	}
	finOut, err := pnotes.MergeFinalize(ctx, env.wtTarget, pnotes.MergeFinalizeOptions{
		Identity: probeIdentityOptions(),
	})
	if err != nil || finOut.Outcome != pnotes.OutcomeComplete || len(finOut.Parents) != 2 {
		t.Fatalf("MergeFinalize = (%+v, %v)", finOut, err)
	}
	sh0, _ := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{Object: pnotes.ObjectSpec{ID: c0}})
	sh1, _ := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{Object: pnotes.ObjectSpec{ID: c1}})
	if !sh0.Found || string(sh0.Content) != "resolved c0\n" || sh1.Found {
		t.Fatalf("unexpected finalized notes: c0=%+v, c1=%+v", sh0, sh1)
	}

	//MergeAbort when no merge is active -> PreconditionError:
	if err := pnotes.MergeAbort(ctx, env.wtTarget, pnotes.MergeAbortOptions{}); !errors.Is(err, pnotes.ErrPreconditionFailed) {
		t.Fatalf("MergeAbort without active merge err = %v", err)
	}

	// 2. Non-worktree `WithStateTree` manual merge + incomplete `MergeResolve` retains state + complete `MergeResolve` clears state:
	state2 := newMemStateTree(object.SHA1, env.refs)
	stWithTree, err := env.stTarget.WithStateTree(state2)
	if err != nil {
		t.Fatal(err)
	}
	altLocal := reference.MustNewName("refs/notes/alt-local")
	if _, err := env.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: altLocal, New: reference.SetDirect(beforeTip.ID)}},
	}); err != nil {
		t.Fatal(err)
	}
	stReq := pnotes.DefaultMergeRequest("remote")
	stReq.Selection.Ref = altLocal
	stReq.Identity = probeIdentityOptions()
	stOut, err := pnotes.Merge(ctx, stWithTree, stReq)
	if err != nil || stOut.Outcome != pnotes.OutcomeStoppedConflict || stOut.Pending == nil || !stOut.Pending.StateInstalled {
		t.Fatalf("state-tree manual merge = (%+v, %v)", stOut, err)
	}

	// Incomplete resolution fails with PreconditionError and retains installed state (`REQ-notes-complete`):
	inprocBlob := mustPersistBlob(t, ctx, env.objs, "inproc c0\n")
	if _, err := pnotes.MergeResolve(ctx, stWithTree, stOut.Pending, objnotes.MergeResolutions{
		Notes: map[object.ID]object.Blob{
			c0: inprocBlob,
		},
	}, pnotes.MergeResolveOptions{Identity: probeIdentityOptions()}); !errors.Is(err, pnotes.ErrPreconditionFailed) {
		t.Fatalf("incomplete MergeResolve err = %v", err)
	}
	if _, err := state2.ReadFile(ctx, "NOTES_MERGE_WORKTREE/"+c0.String()); err != nil {
		t.Fatalf("expected NOTES_MERGE_WORKTREE state retained after incomplete MergeResolve: %v", err)
	}

	// Complete in-process resolution succeeds and clears state:
	resOut, err := pnotes.MergeResolve(ctx, stWithTree, stOut.Pending, objnotes.MergeResolutions{
		Notes: map[object.ID]object.Blob{
			c0: inprocBlob,
			c1: nil,
		},
	}, pnotes.MergeResolveOptions{
		Message:  opt.Of("Merged notes from refs/notes/remote into refs/notes/alt-local"),
		Identity: probeIdentityOptions(),
	})
	if err != nil || resOut.Outcome != pnotes.OutcomeComplete {
		t.Fatalf("complete MergeResolve = (%+v, %v)", resOut, err)
	}
	if _, err := state2.ReadFile(ctx, "NOTES_MERGE_WORKTREE/"+c0.String()); err == nil {
		t.Fatal("expected NOTES_MERGE_WORKTREE cleared after complete MergeResolve")
	}

	// 3. Worktree Merge with a raw commit OID and revision expression (`~0`) preserves exact RemoteSpelling
	// in conflict markers and commit message without fabricating `refs/notes/<oid>` (`REQ-notes-merge-message`):
	remoteRes, err := reference.Resolve(ctx, env.refs, reference.MustNewName("refs/notes/remote"))
	if err != nil {
		t.Fatal(err)
	}
	oidLocal := reference.MustNewName("refs/notes/oid-local")
	if _, err := env.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: oidLocal, New: reference.SetDirect(beforeTip.ID)}},
	}); err != nil {
		t.Fatal(err)
	}
	oidMergeReq := pnotes.DefaultMergeRequest("refs/notes/remote~0")
	oidMergeReq.Selection.Ref = oidLocal
	oidMergeReq.Identity = probeIdentityOptions()
	oidOut, err := pnotes.Merge(ctx, env.wtTarget, oidMergeReq)
	if err != nil || oidOut.Outcome != pnotes.OutcomeStoppedConflict {
		t.Fatalf("revision-expression worktree Merge = (%+v, %v)", oidOut, err)
	}
	if !strings.Contains(oidOut.ProposedMessage, "Merged notes from refs/notes/remote~0 into refs/notes/oid-local") {
		t.Fatalf("unexpected ProposedMessage: %q", oidOut.ProposedMessage)
	}
	markerBytes, err := env.state.ReadFile(ctx, "NOTES_MERGE_WORKTREE/"+c0.String())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(markerBytes), ">>>>>>> refs/notes/remote~0") {
		t.Fatalf("expected raw revision label in conflict marker, got:\n%s", markerBytes)
	}
	if err := pnotes.MergeAbort(ctx, env.wtTarget, pnotes.MergeAbortOptions{}); err != nil {
		t.Fatal(err)
	}

	rawOIDMergeReq := pnotes.DefaultMergeRequest(remoteRes.ID.String())
	rawOIDMergeReq.RemoteCommit = remoteRes.ID
	rawOIDMergeReq.Selection.Ref = oidLocal
	rawOIDMergeReq.Strategy = pnotes.MergeStrategyOurs
	rawOIDMergeReq.Identity = probeIdentityOptions()
	rawOIDOut, err := pnotes.Merge(ctx, env.wtTarget, rawOIDMergeReq)
	if err != nil || rawOIDOut.Outcome != pnotes.OutcomeComplete {
		t.Fatalf("raw-OID worktree Merge = (%+v, %v)", rawOIDOut, err)
	}
	if !strings.Contains(rawOIDOut.ProposedMessage, "Merged notes from "+remoteRes.ID.String()+" into refs/notes/oid-local") {
		t.Fatalf("unexpected raw-OID ProposedMessage: %q", rawOIDOut.ProposedMessage)
	}

	// Direct typed RemoteRef resolution (without DWIM expansion):
	refMergeLocal := reference.MustNewName("refs/notes/typed-ref-local")
	if _, err := env.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: refMergeLocal, New: reference.SetDirect(beforeTip.ID)}},
	}); err != nil {
		t.Fatal(err)
	}
	typedRefOut, err := pnotes.Merge(ctx, env.wtTarget, pnotes.MergeRequest{
		Selection: pnotes.RefSelection{Ref: refMergeLocal},
		RemoteRef: reference.MustNewName("refs/notes/remote"),
		Strategy:  pnotes.MergeStrategyTheirs,
		Identity:  probeIdentityOptions(),
	})
	if err != nil || typedRefOut.Outcome != pnotes.OutcomeComplete || typedRefOut.RemoteSpelling != "refs/notes/remote" {
		t.Fatalf("RemoteRef worktree Merge = (%+v, %v)", typedRefOut, err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if abortCapErr := pnotes.MergeAbort(canceledCtx, env.roTarget, pnotes.MergeAbortOptions{}); !errors.Is(abortCapErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("MergeAbort(canceledCtx, roTarget) = %v, want ErrCapabilityUnavailable", abortCapErr)
	}

	// 4. Missing NOTES_MERGE_WORKTREE directory on MergeFinalize fails as CorruptStateError (`REQ-notes-complete`):
	state3 := newMemStateTree(object.SHA1, env.refs)
	stWithTree3, err := env.stTarget.WithStateTree(state3)
	if err != nil {
		t.Fatal(err)
	}
	corruptLocal := reference.MustNewName("refs/notes/corrupt-local")
	if _, err := env.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: corruptLocal, New: reference.SetDirect(beforeTip.ID)}},
	}); err != nil {
		t.Fatal(err)
	}
	cReq := pnotes.DefaultMergeRequest("remote")
	cReq.Selection.Ref = corruptLocal
	cReq.Identity = probeIdentityOptions()
	if _, err := pnotes.Merge(ctx, stWithTree3, cReq); err != nil {
		t.Fatal(err)
	}
	if err := state3.RemoveDirAll(ctx, "NOTES_MERGE_WORKTREE"); err != nil {
		t.Fatal(err)
	}
	if _, err := pnotes.MergeFinalize(ctx, stWithTree3, pnotes.MergeFinalizeOptions{
		Identity: probeIdentityOptions(),
	}); !errors.Is(err, statefiles.ErrCorrupt) {
		t.Fatalf("MergeFinalize with missing NOTES_MERGE_WORKTREE err = %v, want statefiles.ErrCorrupt", err)
	}

	// 5. ForWorktree(wt).WithHeadRef("refs/heads/alt") detaches wt so notes.Merge resolves and executes consistently against the overridden HeadRef!
	altHead := reference.MustNewName("refs/notes/alt-head-src")
	if _, err := env.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: altHead, New: reference.SetDirect(remoteRes.ID)}},
	}); err != nil {
		t.Fatal(err)
	}
	detachedNotesTgt := env.wtTarget.WithHeadRef(altHead)
	if detachedNotesTgt.Worktree() != nil || detachedNotesTgt.HeadRef() != altHead {
		t.Fatalf("WithHeadRef(altHead) on notes.ForWorktree did not detach Worktree()")
	}
	altDest := reference.MustNewName("refs/notes/alt-dest")
	headMergeOut, err := pnotes.Merge(ctx, detachedNotesTgt, pnotes.MergeRequest{
		Selection: pnotes.RefSelection{Ref: altDest},
		Remote:    "HEAD",
		Identity:  probeIdentityOptions(),
	})
	if err != nil || headMergeOut.Outcome != pnotes.OutcomeComplete || headMergeOut.CommitID != remoteRes.ID {
		t.Fatalf("notes.Merge(Remote=HEAD) on WithHeadRef-detached target = (%+v, %v), want %s", headMergeOut, err, remoteRes.ID)
	}
}
