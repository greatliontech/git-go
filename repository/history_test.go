package repository_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func mustUnwrapReflogStore(t *testing.T, s reference.Store) reflog.Store {
	t.Helper()
	rs, ok := reference.UnwrapAs[reflog.Store](s)
	if !ok {
		t.Fatalf("expected reflog.Store capability on %T", s)
	}
	return rs
}

func TestGuardedAndUnguardedDeleteHistoryAndRaceBarrier(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-guarded-history",
		"REQ-repository-guarded-history-race",
		"REQ-repository-unguarded-history",
		"REQ-repository-history-operation",
		"REQ-repository-history-guarantee",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")
	c2 := mustPersistCommit(ctx, objs, object.SHA1, "c2", c1)
	blob := mustPersistBlob(ctx, objs, object.SHA1, "blob")

	// 1. Unguarded repository (ReferenceValidator == nil) delegates pure predicate DeleteHistory directly.
	refsUnguarded, brickUnguarded, _ := newMemRefStoreWithLog(object.SHA1)
	branch := reference.MustNewName("refs/heads/main")
	brickUnguarded.setDirect(branch, c2.ID())

	repoUnguarded, err := repository.New(objs, refsUnguarded, repository.Options{
		TargetKindRule: branchCommitKindRule,
	})
	if err != nil {
		t.Fatal(err)
	}
	histUnguarded := mustUnwrapReflogStore(t, repoUnguarded.References())
	if err := histUnguarded.ImportHistory(ctx, branch, []reflog.Entry{
		{OldID: reference.NullID(object.SHA1), NewID: c1.ID(), Committer: sampleIdent(100), Message: "old"},
		{OldID: c1.ID(), NewID: c2.ID(), Committer: sampleIdent(200), Message: "new"},
	}); err != nil {
		t.Fatalf("ImportHistory: %v", err)
	}
	delRes, err := histUnguarded.DeleteHistory(ctx, reflog.DeleteRequest{
		Name: branch,
		Predicate: func(_ int, e reflog.Entry) bool {
			return e.Committer.When.Seconds < 150
		},
		Rewrite: true,
	})
	if err != nil || len(delRes.RemovedEntries) != 1 || len(delRes.Rewritten) != 1 {
		t.Fatalf("unguarded predicate DeleteHistory = (%+v, %v)", delRes, err)
	}

	// Unguarded DeleteHistory with UpdateTip STILL enforces UnheldTarget and TargetKindRule!
	unheldID := sampleID(object.SHA1, 0xaa)
	rawLog, _ := reference.UnwrapAs[reflog.Store](refsUnguarded)
	if err := rawLog.ImportHistory(ctx, branch, []reflog.Entry{
		{OldID: reference.NullID(object.SHA1), NewID: unheldID, Committer: sampleIdent(100), Message: "unheld-tip"},
		{OldID: unheldID, NewID: c2.ID(), Committer: sampleIdent(200), Message: "cur"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := histUnguarded.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      branch,
		UpdateTip: true,
		Predicate: func(ord int, _ reflog.Entry) bool { return ord == 0 },
	}); !errors.Is(err, repository.ErrUnheldTarget) {
		t.Fatalf("DeleteHistory(UpdateTip -> unheld) = %v, want ErrUnheldTarget", err)
	}
	if err := rawLog.ImportHistory(ctx, branch, []reflog.Entry{
		{OldID: reference.NullID(object.SHA1), NewID: blob.ID(), Committer: sampleIdent(100), Message: "blob-tip"},
		{OldID: blob.ID(), NewID: c2.ID(), Committer: sampleIdent(200), Message: "cur"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := histUnguarded.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      branch,
		UpdateTip: true,
		Predicate: func(ord int, _ reflog.Entry) bool { return ord == 0 },
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("DeleteHistory(UpdateTip -> blob on branch) = %v, want reference.ErrInvalidNewValue", err)
	}

	// 2. Guarded predicate DeleteHistory race barrier (REQ-repository-guarded-history-race):
	//    Attempt 1 snapshots 1 deletable entry and enters ReferenceValidator; while paused,
	//    a concurrent writer appends a 2nd entry whose NewID == c1.ID() (which the validator FORBIDS
	//    leaving as the deleted state / or when predicate selects all entries, validator forbids deleting
	//    when ref has NewID == c1.ID()). ExpectedHistory MUST catch the race under lock, retry, re-evaluate
	//    Predicate + ReferenceValidator on the fresh state, and reject with PublicationDeniedError!
	refsGuarded, brickGuarded, _ := newMemRefStoreWithLog(object.SHA1)
	rawGuardedLog, _ := reference.UnwrapAs[reflog.Store](refsGuarded)
	brickGuarded.setDirect(branch, c2.ID())
	if err := rawGuardedLog.ImportHistory(ctx, branch, []reflog.Entry{
		{OldID: reference.NullID(object.SHA1), NewID: c2.ID(), Committer: sampleIdent(100), Message: "initial"},
	}); err != nil {
		t.Fatal(err)
	}

	var validateCalls atomic.Int32
	repoGuarded, err := repository.New(objs, refsGuarded, repository.Options{
		ReferenceValidator: reference.ValidatorFunc(func(vCtx context.Context, req reference.ValidationRequest) error {
			call := validateCalls.Add(1)
			if call == 1 {
				// Simulate a concurrent reflog + ref mutation occurring AFTER snapshot & predicate evaluation
				// but BEFORE the underlying DeleteHistory acquires the per-ref lock!
				if err := rawGuardedLog.AppendHistory(vCtx, reflog.AppendRequest{
					Name:      branch,
					OldID:     c2.ID(),
					NewID:     c1.ID(),
					Committer: sampleIdent(300),
					Message:   "PROTECTED-CONCURRENT-ENTRY",
				}); err != nil {
					return err
				}
				return nil
			}
			// On retry after ExpectedHistory catches the race, check current log and forbid deleting protected entry!
			entries, hErr := rawGuardedLog.History(vCtx, req.OriginalName)
			if hErr != nil {
				return hErr
			}
			for _, e := range entries {
				if strings.Contains(e.Message, "PROTECTED") {
					return errors.New("cannot delete history containing PROTECTED entry")
				}
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	histGuarded := mustUnwrapReflogStore(t, repoGuarded.References())
	_, err = histGuarded.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      branch,
		Predicate: func(_ int, _ reflog.Entry) bool { return true },
	})
	if !errors.Is(err, repository.ErrPublicationDenied) {
		t.Fatalf("guarded DeleteHistory race = %v, want ErrPublicationDenied after ExpectedHistory retry", err)
	}
	if validateCalls.Load() < 2 {
		t.Fatalf("expected retry to re-invoke ReferenceValidator, got %d calls", validateCalls.Load())
	}
	surviving, err := histGuarded.History(ctx, branch)
	if err != nil || len(surviving) != 2 || surviving[0].Message != "PROTECTED-CONCURRENT-ENTRY" {
		t.Fatalf("concurrently appended entry was lost or corrupted: %+v, err=%v", surviving, err)
	}
}

func TestTransferAppendImportAndUpdateWithLogChecks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-history-operation",
		"REQ-repository-history-guarantee",
		"REQ-repository-batch-history",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")
	c2 := mustPersistCommit(ctx, objs, object.SHA1, "c2", c1)

	mainRefs, mainBrick, _ := newMemRefStoreWithLog(object.SHA1)
	wt1Refs, wt1Brick, _ := newLinkedWorktreeRefStore(object.SHA1, mainRefs)

	head := reference.MustNewName("HEAD")
	mainBranch := reference.MustNewName("refs/heads/main")
	wt1OldBranch := reference.MustNewName("refs/heads/wt1-old")
	wt1NewBranch := reference.MustNewName("refs/heads/wt1-new")

	mainBrick.setDirect(mainBranch, c1.ID())
	mainBrick.setSymbolic(head, mainBranch)
	mainBrick.setDirect(wt1OldBranch, c2.ID())
	wt1Brick.setSymbolic(head, wt1OldBranch)

	reg := &memWorktreeRegistry{}
	repo, err := repository.New(objs, mainRefs, repository.Options{
		Registry:       reg,
		TargetKindRule: branchCommitKindRule,
	})
	if err != nil {
		t.Fatal(err)
	}
	wt1Guarded, err := repo.WrapWorktreeReferences(wt1Refs)
	if err != nil {
		t.Fatal(err)
	}
	mainWT := mustOpenWorktree(repo.Objects(), repo.References(), "", "/repo", nil, nil)
	wt1 := mustOpenWorktree(repo.Objects(), wt1Guarded, "wt1", "/repo-wt1", nil, nil)
	reg.main = mainWT
	reg.linked = []*worktree.Worktree{wt1}

	repoHist := mustUnwrapReflogStore(t, repo.References())
	unheldID := sampleID(object.SHA1, 0xcc)

	// 1. AppendHistory & ImportHistory enforce UnheldTarget and pre-cancel framing.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := repoHist.AppendHistory(cancelledCtx, reflog.AppendRequest{
		Name: reference.RawName(""),
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("AppendHistory pre-cancel invalid name = %v, want ErrInvalidName", err)
	}
	if err := repoHist.AppendHistory(ctx, reflog.AppendRequest{
		Name:      mainBranch,
		OldID:     reference.NullID(object.SHA1),
		NewID:     unheldID,
		Committer: sampleIdent(100),
		Message:   "bad",
	}); !errors.Is(err, repository.ErrUnheldTarget) {
		t.Fatalf("AppendHistory(unheld) = %v, want ErrUnheldTarget", err)
	}
	if err := repoHist.ImportHistory(ctx, mainBranch, []reflog.Entry{
		{OldID: reference.NullID(object.SHA1), NewID: unheldID, Committer: sampleIdent(100), Message: "bad"},
	}); !errors.Is(err, repository.ErrUnheldTarget) {
		t.Fatalf("ImportHistory(unheld) = %v, want ErrUnheldTarget", err)
	}

	// 2. TransferHistory external rename of checked-out wt1OldBranch fails with CheckedOutBranchError!
	if _, err := repoHist.TransferHistory(ctx, reflog.TransferRequest{
		Source:      wt1OldBranch,
		Destination: wt1NewBranch,
		Committer:   sampleIdent(200),
		Message:     "Branch: renamed",
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("external rename of checked-out branch = %v, want ErrCheckedOutBranch", err)
	}

	// 3. Own rename with RetargetSymref explicitly disabled MUST fail CheckedOutBranchError!
	if _, err := repoHist.TransferHistory(worktree.WithOwnUpdate(ctx, wt1), reflog.TransferRequest{
		Source:         wt1OldBranch,
		Destination:    wt1NewBranch,
		RetargetSymref: opt.Of(reference.Name{}),
		Committer:      sampleIdent(200),
		Message:        "Branch: renamed",
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("own rename without HEAD retargeting = %v, want ErrCheckedOutBranch", err)
	}

	// 4. Own rename onto a branch checked out in ANOTHER worktree (mainBranch) MUST fail CheckedOutBranchError!
	if _, err := repoHist.TransferHistory(worktree.WithOwnUpdate(ctx, wt1), reflog.TransferRequest{
		Source:      wt1OldBranch,
		Destination: mainBranch,
		Committer:   sampleIdent(200),
		Message:     "Branch: renamed",
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("own rename clobbering other worktree branch = %v, want ErrCheckedOutBranch", err)
	}

	// 5. Valid own rename of wt1OldBranch -> wt1NewBranch renames the shared branch AND retargets wt1's private HEAD!
	trRes, err := repoHist.TransferHistory(worktree.WithOwnUpdate(ctx, wt1), reflog.TransferRequest{
		Source:      wt1OldBranch,
		Destination: wt1NewBranch,
		RecordLog:   true,
		Committer:   sampleIdent(200),
		Message:     "Branch: renamed wt1-old to wt1-new",
	})
	if err != nil || !trRes.HasDestRef || trRes.HasSourceRef {
		t.Fatalf("valid own rename failed: (%+v, %v)", trRes, err)
	}
	wt1HeadVal, err := wt1.References().Lookup(ctx, head)
	if err != nil || !wt1HeadVal.IsSymbolic() || wt1HeadVal.Target() != wt1NewBranch {
		t.Fatalf("wt1 HEAD after own rename = (%v, %v), want -> %s", wt1HeadVal, err, wt1NewBranch)
	}

	// 6. UpdateWithLog drops Log on unchanged state (REQ-repository-batch-history).
	if _, err := repoHist.UpdateWithLog(worktree.WithOwnUpdate(ctx, mainWT), reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: mainBranch,
			New:  reference.SetDirect(c1.ID()), // unchanged!
			Log:  opt.Of(reflog.Input{Committer: sampleIdent(300), Message: "noop"}),
		}},
	}); err != nil {
		t.Fatalf("UpdateWithLog(unchanged) failed: %v", err)
	}
	if entries, _ := repoHist.History(ctx, mainBranch); len(entries) != 0 {
		t.Fatalf("UpdateWithLog(unchanged) wrote reflog entries: %+v", entries)
	}

	// 7. UpdateWithLog(unchanged) with an invalid Log.SymrefMessage still fails validation instead of silently dropping Log!
	badSymMsg := "invalid\nsymref-message"
	if _, err := repoHist.UpdateWithLog(worktree.WithOwnUpdate(ctx, mainWT), reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: mainBranch,
			New:  reference.SetDirect(c1.ID()), // unchanged!
			Log: opt.Of(reflog.Input{
				Committer:     sampleIdent(301),
				Message:       "valid-message",
				SymrefMessage: opt.Of(badSymMsg),
			}),
		}},
	}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("UpdateWithLog(unchanged with invalid SymrefMessage) = %v, want ErrInvalidHistoryEntry", err)
	}

	// 8. Structural history request errors win ahead of CheckedOutBranch:
	//    (a) DeleteHistory with conflicting RemoveAll + DeleteRef + Rewrite on checked-out mainBranch -> ErrInvalidHistoryOp!
	if _, err := repoHist.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      mainBranch,
		RemoveAll: true,
		DeleteRef: true,
		Rewrite:   true,
	}); !errors.Is(err, reflog.ErrInvalidHistoryOp) {
		t.Fatalf("DeleteHistory(conflicting flags on checked-out branch) = %v, want ErrInvalidHistoryOp", err)
	}
	//    (b) TransferHistory with Source == Destination on checked-out mainBranch -> ErrInvalidHistoryOp!
	if _, err := repoHist.TransferHistory(ctx, reflog.TransferRequest{
		Source:      mainBranch,
		Destination: mainBranch,
	}); !errors.Is(err, reflog.ErrInvalidHistoryOp) {
		t.Fatalf("TransferHistory(Source==Destination on checked-out branch) = %v, want ErrInvalidHistoryOp", err)
	}
	//    (c) TransferHistory with symbolic Source (HEAD) -> ErrInvalidHistoryOp!
	if _, err := repoHist.TransferHistory(ctx, reflog.TransferRequest{
		Source:      head,
		Destination: reference.MustNewName("refs/heads/from-sym"),
	}); !errors.Is(err, reflog.ErrInvalidHistoryOp) {
		t.Fatalf("TransferHistory(symbolic Source) = %v, want ErrInvalidHistoryOp", err)
	}
}

func TestTwoHopOwnRenameAndOuterDecoratedWorktreeTransferHistory(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")

	mainRefs, mainBrick, _ := newMemRefStoreWithLog(object.SHA1)
	wt1Refs, wt1Brick, _ := newLinkedWorktreeRefStore(object.SHA1, mainRefs)

	head := reference.MustNewName("HEAD")
	mainBranch := reference.MustNewName("refs/heads/main")
	alias := reference.MustNewName("refs/aliases/wt1-cur")
	oldLeaf := reference.MustNewName("refs/heads/two-hop-old")
	newLeaf := reference.MustNewName("refs/heads/two-hop-new")

	mainBrick.setDirect(mainBranch, c1.ID())
	mainBrick.setSymbolic(head, mainBranch)

	// 2-hop chain in wt1: private HEAD -> shared refs/aliases/wt1-cur -> shared refs/heads/two-hop-old.
	mainBrick.setDirect(oldLeaf, c1.ID())
	mainBrick.setSymbolic(alias, oldLeaf)
	wt1Brick.setSymbolic(head, alias)

	var repoValCalls atomic.Int32
	var outerWTValCalls atomic.Int32
	reg := &memWorktreeRegistry{}
	repo, err := repository.New(objs, mainRefs, repository.Options{
		Registry: reg,
		ReferenceValidator: reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error {
			repoValCalls.Add(1)
			return nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	wt1Guarded, err := repo.WrapWorktreeReferences(wt1Refs)
	if err != nil {
		t.Fatal(err)
	}
	// Wrap wt1Guarded in an outer non-bindable reference.WrapValidator decorator!
	wt1OuterDecorated := reference.WrapValidator(wt1Guarded, reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error {
		outerWTValCalls.Add(1)
		return nil
	}))

	mainWT := mustOpenWorktree(repo.Objects(), repo.References(), "", "/repo", nil, nil)
	wt1 := mustOpenWorktree(repo.Objects(), wt1OuterDecorated, "wt1", "/repo-wt1", nil, nil)
	reg.main = mainWT
	reg.linked = []*worktree.Worktree{wt1}

	repoHist := mustUnwrapReflogStore(t, repo.References())

	// 1. Without RetargetSymref: alias, own rename of 2-hop leaf MUST fail because HEAD points to alias, not oldLeaf!
	if _, err := repoHist.TransferHistory(worktree.WithOwnUpdate(ctx, wt1), reflog.TransferRequest{
		Source:      oldLeaf,
		Destination: newLeaf,
		Committer:   sampleIdent(100),
		Message:     "rename without alias retarget",
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("2-hop own rename without RetargetSymref=alias = %v, want ErrCheckedOutBranch", err)
	}

	// 2. With RetargetSymref: alias targeting mainBranch (checked out in mainWT), cross-worktree collision MUST fail!
	if _, err := repoHist.TransferHistory(worktree.WithOwnUpdate(ctx, wt1), reflog.TransferRequest{
		Source:         oldLeaf,
		Destination:    mainBranch,
		RetargetSymref: opt.Of(alias),
		Committer:      sampleIdent(100),
		Message:        "rename onto mainBranch",
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("2-hop own rename onto mainBranch = %v, want ErrCheckedOutBranch", err)
	}

	// 3. With RetargetSymref: alias targeting free newLeaf, own rename succeeds, retargets alias -> newLeaf,
	//    invokes outerWTVal, and strips inner *repoRefStore without double-running repo.refValidator!
	repoValCalls.Store(0)
	outerWTValCalls.Store(0)
	if _, err := repoHist.TransferHistory(worktree.WithOwnUpdate(ctx, wt1), reflog.TransferRequest{
		Source:         oldLeaf,
		Destination:    newLeaf,
		RetargetSymref: opt.Of(alias),
		Committer:      sampleIdent(100),
		Message:        "rename 2-hop leaf",
	}); err != nil {
		t.Fatalf("valid 2-hop own rename failed: %v", err)
	}
	aliasVal, err := mainRefs.Lookup(ctx, alias)
	if err != nil || !aliasVal.IsSymbolic() || aliasVal.Target() != newLeaf {
		t.Fatalf("alias after 2-hop own rename = (%v, %v), want -> %s", aliasVal, err, newLeaf)
	}
	if outerWTValCalls.Load() == 0 {
		t.Fatal("expected outer WrapValidator on wt1.References() to be invoked during own rename")
	}
	// TransferHistory validates Source (history + delete target = 2), Destination (history + operand + target = 3),
	// and effRetarget (operand + target = 2) => 7 calls total when *repoRefStore is NOT re-entered!
	if got := repoValCalls.Load(); got != 7 {
		t.Fatalf("repo.ReferenceValidator calls = %d, want 7 (must not re-enter stripped *repoRefStore)", got)
	}

	// 4. Even when namespace.Wrap wraps WrapWorktreeReferences (hiding StoreUnwrapper), active-transfer
	//    context marker prevents double-running repo.ReferenceValidator on own rename!
	hostRefs, _, _ := newMemRefStoreWithLog(object.SHA1)
	repoGuardedHost, err := repository.New(objs, hostRefs, repository.Options{
		ReferenceValidator: reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error {
			repoValCalls.Add(1)
			return nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	nsOverGuarded := namespace.Wrap(repoGuardedHost.References(), namespace.MustNewPrefix("tenants/t1"))
	tOld := reference.MustNewName("refs/heads/t-old")
	tNew := reference.MustNewName("refs/heads/t-new")
	if _, err := nsOverGuarded.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: tOld, New: reference.SetDirect(c1.ID())},
			{Name: head, NoDeref: true, New: reference.SetSymbolic(tOld)},
		},
	}); err != nil {
		t.Fatalf("seed nsOverGuarded: %v", err)
	}
	nsWT := mustOpenWorktree(repoGuardedHost.Objects(), nsOverGuarded, "wt-ns", "/t1", nil, nil)

	// Assemble a tenant repo whose worktree references wrap repoGuardedHost's *repoRefStore inside namespace.Wrap:
	// calling TransferHistory on repoGuardedHost with WithOwnUpdate(nsWT) delegates into nsOverGuarded -> repoGuardedHost!
	repoValCalls.Store(0)
	hostHist := mustUnwrapReflogStore(t, repoGuardedHost.References())
	if _, err := hostHist.TransferHistory(worktree.WithOwnUpdate(ctx, nsWT), reflog.TransferRequest{
		Source:      tOld,
		Destination: tNew,
		Committer:   sampleIdent(200),
		Message:     "tenant own rename",
	}); err != nil {
		t.Fatalf("own rename through namespace.Wrap(WrapWorktreeReferences) failed: %v", err)
	}
	if got := repoValCalls.Load(); got != 7 {
		t.Fatalf("repo.ReferenceValidator calls across namespace.Wrap(repoRefStore) = %d, want 7 (active-transfer marker must skip inner re-validation)", got)
	}

	// 5. Mixed comparable and dynamically uncomparable StoreUnwrapper decorators never panic in stripRepoRefStore / sameRefStoreToken.
	dynCompWrap := dynRefStoreUnwrapper{Store: wt1.References(), v: "ok"}
	dynUncompWrap := dynRefStoreUnwrapper{Store: dynCompWrap, v: []string{"uncomp"}}
	wtDyn1 := mustOpenWorktree(repo.Objects(), dynUncompWrap, "wt-dyn-1", "/wt-dyn-1", nil, nil)
	leafA := reference.MustNewName("refs/heads/dyn-a")
	leafB := reference.MustNewName("refs/heads/dyn-b")
	leafC := reference.MustNewName("refs/heads/dyn-c")
	if _, err := mainRefs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: leafA, New: reference.SetDirect(c1.ID())}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repoHist.TransferHistory(worktree.WithOwnUpdate(ctx, wtDyn1), reflog.TransferRequest{
		Source:      leafA,
		Destination: leafB,
		Committer:   sampleIdent(300),
		Message:     "dyn uncomp over comp",
	}); err != nil {
		t.Fatalf("TransferHistory(uncomp over comp): %v", err)
	}
	dynUncompInner := dynRefStoreUnwrapper{Store: wt1.References(), v: []string{"uncomp"}}
	dynCompOuter := dynRefStoreUnwrapper{Store: dynUncompInner, v: "ok"}
	wtDyn2 := mustOpenWorktree(repo.Objects(), dynCompOuter, "wt-dyn-2", "/wt-dyn-2", nil, nil)
	if _, err := repoHist.TransferHistory(worktree.WithOwnUpdate(ctx, wtDyn2), reflog.TransferRequest{
		Source:      leafB,
		Destination: leafC,
		Committer:   sampleIdent(301),
		Message:     "dyn comp over uncomp",
	}); err != nil {
		t.Fatalf("TransferHistory(comp over uncomp): %v", err)
	}
	dynUncompOuter2 := dynRefStoreUnwrapper{Store: dynUncompInner, v: []string{"other-uncomp"}}
	wtDyn3 := mustOpenWorktree(repo.Objects(), dynUncompOuter2, "wt-dyn-3", "/wt-dyn-3", nil, nil)
	leafD := reference.MustNewName("refs/heads/dyn-d")
	if _, err := repoHist.TransferHistory(worktree.WithOwnUpdate(ctx, wtDyn3), reflog.TransferRequest{
		Source:      leafC,
		Destination: leafD,
		Committer:   sampleIdent(302),
		Message:     "dyn uncomp over uncomp",
	}); err != nil {
		t.Fatalf("TransferHistory(uncomp over uncomp): %v", err)
	}
}

type dynRefStoreUnwrapper struct {
	reference.Store
	v any
}

func (w dynRefStoreUnwrapper) UnwrapStore() reference.Store { return w.Store }
