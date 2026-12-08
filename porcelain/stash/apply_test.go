package stash_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcstash "github.com/greatliontech/git-go/porcelain/stash"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestApplyPopDropClearAndBranch(t *testing.T) {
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
		"REQ-stash-pop",
		"REQ-stash-apply-guarantee",
		"REQ-stash-pop-guarantee",
		"REQ-stash-drop-selection",
		"REQ-stash-drop-result",
		"REQ-stash-clear-result",
		"REQ-stash-drop-clear-guarantee",
		"REQ-stash-branch",
		"REQ-stash-branch-guarantee",
		"REQ-stash-live",
	)

	rig := newStashRig(t)
	c1 := rig.seedMainAt(t, map[string]string{
		"f.txt": "line1\n",
		"s.txt": "staged-v1\n",
	}, "c1\n", 1700000100)
	tgt := rig.target(t)

	// Stage `s.txt = staged-v2`, edit `f.txt = stash-line`, add untracked `u.txt = u-body`, and Push:
	rig.writeFile(t, "s.txt", "staged-v2\n")
	if _, err := rig.wt.Add(rig.ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("s.txt")}); err != nil {
		t.Fatal(err)
	}
	rig.writeFile(t, "f.txt", "stash-line\n")
	rig.writeFile(t, "u.txt", "u-body\n")

	pRes, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		UntrackedMode: worktree.StashUntrackedOnly,
		Author:        rig.actor(1700000200),
		Committer:     rig.actor(1700000200),
	})
	if err != nil || pRes.NoChanges {
		t.Fatalf("Push = (%+v, %v)", pRes, err)
	}

	// 1. Drop & Pop must refuse an arbitrary commit ID (`OnStack == false`) as ErrPreconditionFailed (`REQ-stash-drop-selection`)!
	if _, err := porcstash.Drop(rig.ctx, tgt, porcstash.DropOptions{
		Selector: porcstash.AtID(pRes.StashCommitID),
	}); !errors.Is(err, porcstash.ErrPreconditionFailed) {
		t.Fatalf("Drop(by ID) = %v, want ErrPreconditionFailed", err)
	}
	if _, err := porcstash.Pop(rig.ctx, tgt, porcstash.ApplyOptions{
		Selector: porcstash.AtID(pRes.StashCommitID),
	}); !errors.Is(err, porcstash.ErrPreconditionFailed) {
		t.Fatalf("Pop(by ID) = %v, want ErrPreconditionFailed", err)
	}

	// 2. Apply with `RestoreIndex: true` restores staged `s.txt`, worktree `f.txt`, and untracked `u.txt` while retaining stack (`REQ-stash-apply-index`, `REQ-stash-apply-untracked`)!
	apOpts := porcstash.DefaultApplyOptions()
	apOpts.RestoreIndex = true
	apRes, err := porcstash.Apply(rig.ctx, tgt, apOpts)
	if err != nil || apRes.Outcome != porcstash.ApplyOutcomeClean || apRes.Dropped || !apRes.Apply.IndexRestored {
		t.Fatalf("Apply(RestoreIndex) = (%+v, %v)", apRes, err)
	}
	if rig.readFile(t, "f.txt") != "stash-line\n" || rig.readFile(t, "u.txt") != "u-body\n" {
		t.Fatal("Apply did not restore tracked and untracked files")
	}
	stAfterApply, err := rig.wt.Status(rig.ctx, worktree.DefaultStatusOptions())
	if err != nil || len(stAfterApply.Staged) != 1 || stAfterApply.Staged[0].Path != "s.txt" {
		t.Fatalf("Apply(RestoreIndex) did not restore staged s.txt: %+v, err=%v", stAfterApply.Staged, err)
	}

	// Reset worktree & clean u.txt, then commit a conflicting change to `f.txt` on `main` to test conflicted Pop (`REQ-stash-apply-conflicts`, `REQ-stash-pop`)!
	_ = rig.ws.Remove(rig.ctx, "u.txt")
	c2 := rig.seedMainAt(t, map[string]string{
		"f.txt": "main-diverged\n",
		"s.txt": "staged-v1\n",
	}, "c2\n", 1700000300)
	_ = c2

	popConfOpts := porcstash.DefaultApplyOptions()
	popConfOpts.OursLabel = "CustomOurs"
	popConfOpts.TheirsLabel = "CustomTheirs"
	popConfOpts.BaseLabel = "CustomBase"
	popConf, err := porcstash.Pop(rig.ctx, tgt, popConfOpts)
	if err != nil || !popConf.Stopped || popConf.Outcome != porcstash.ApplyOutcomeStoppedConflict || popConf.Dropped {
		t.Fatalf("Pop(conflict) = (%+v, %v), want StoppedConflict with Dropped=false", popConf, err)
	}
	markers := rig.readFile(t, "f.txt")
	if !strings.Contains(markers, "CustomOurs") || !strings.Contains(markers, "CustomTheirs") {
		t.Fatalf("custom labels missing in conflict markers: %q", markers)
	}
	// Untracked `u.txt` is STILL restored even after tracked conflict (`REQ-stash-apply-untracked`)!
	if rig.readFile(t, "u.txt") != "u-body\n" {
		t.Fatal("u.txt was not restored after tracked conflict")
	}
	// Stack entry must still be retained!
	remStack, _ := porcstash.List(rig.ctx, tgt)
	if len(remStack) != 1 {
		t.Fatalf("stack len after conflicted Pop = %d, want 1", len(remStack))
	}

	// Clean up conflict, then run `Branch` (`REQ-stash-branch`, `REQ-stash-branch-guarantee`):
	// switches to new branch `from-stash` at `c1` (`H`), applies cleanly with `--index`, and drops the stack entry!
	_ = rig.ws.Remove(rig.ctx, "u.txt")
	if _, err := rig.wt.Checkout(rig.ctx, worktree.CheckoutOptions{
		Mode:       worktree.CheckoutReset,
		TargetTree: rig.buildNestedTree(t, map[string]string{"f.txt": "main-diverged\n", "s.txt": "staged-v1\n"}),
	}); err != nil {
		t.Fatal(err)
	}

	brOpts := porcstash.DefaultBranchOptions()
	brOpts.BranchName = "from-stash"
	brRes, err := porcstash.Branch(rig.ctx, tgt, brOpts)
	if err != nil || brRes.Outcome != porcstash.ApplyOutcomeClean || !brRes.Dropped || brRes.BranchName.String() != "refs/heads/from-stash" {
		t.Fatalf("Branch = (%+v, %v)", brRes, err)
	}
	headRes, err := reference.Resolve(rig.ctx, rig.refs, reference.MustNewName("HEAD"))
	if err != nil || headRes.ID != c1.ID() {
		t.Fatalf("HEAD after Branch = (%+v, %v), want %s", headRes, err, c1.ID())
	}
	emptyAfterBranch, _ := porcstash.List(rig.ctx, tgt)
	if len(emptyAfterBranch) != 0 {
		t.Fatalf("stack after Branch should be empty, got %+v", emptyAfterBranch)
	}

	// 3. Push two entries, Drop ordinal 1, then Clear (`REQ-stash-drop-result`, `REQ-stash-clear-result`)!
	_ = rig.ws.Remove(rig.ctx, "u.txt")
	rig.writeFile(t, "f.txt", "s-older\n")
	_, _ = porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{Author: rig.actor(1700000400), Committer: rig.actor(1700000400)})
	rig.writeFile(t, "f.txt", "s-newer\n")
	newerP, _ := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{Author: rig.actor(1700000410), Committer: rig.actor(1700000410)})

	drop1, err := porcstash.Drop(rig.ctx, tgt, porcstash.DropOptions{
		Selector: porcstash.AtOrdinal(1),
	})
	if err != nil || drop1.DroppedOrdinal != 1 || drop1.RefDeleted {
		t.Fatalf("Drop(1) = (%+v, %v)", drop1, err)
	}
	leftAfterDrop, _ := porcstash.List(rig.ctx, tgt)
	if len(leftAfterDrop) != 1 || leftAfterDrop[0].CommitID != newerP.StashCommitID {
		t.Fatalf("remaining stack after Drop(1) = %+v", leftAfterDrop)
	}

	// Verify typed BranchRef + mutual-exclusion validation on Branch.
	if _, err := porcstash.Branch(rig.ctx, tgt, porcstash.BranchOptions{
		BranchName: "dup",
		BranchRef:  reference.MustNewName("refs/heads/dup"),
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Branch(BranchName + BranchRef) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcstash.Branch(rig.ctx, tgt, porcstash.BranchOptions{
		BranchRef: reference.MustNewName("refs/tags/not-a-branch"),
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Branch(non-branch BranchRef) = %v, want ErrInvalidOptions", err)
	}
	typedBrOpts := porcstash.DefaultBranchOptions()
	typedBrOpts.BranchRef = reference.MustNewName("refs/heads/typed-from-stash")
	typedBrRes, err := porcstash.Branch(rig.ctx, tgt, typedBrOpts)
	if err != nil || typedBrRes.Outcome != porcstash.ApplyOutcomeClean || !typedBrRes.Dropped || typedBrRes.BranchName.String() != "refs/heads/typed-from-stash" {
		t.Fatalf("Branch(BranchRef) = (%+v, %v)", typedBrRes, err)
	}

	// Re-push one entry so Clear exercises non-empty stack removal:
	rig.writeFile(t, "f.txt", "s-for-clear\n")
	_, _ = porcstash.Push(rig.ctx, tgt, porcstash.DefaultPushOptions())

	clRes, err := porcstash.Clear(rig.ctx, tgt, porcstash.DefaultClearOptions())
	if err != nil || clRes.Unchanged || len(clRes.RemovedIDs) != 1 {
		t.Fatalf("Clear = (%+v, %v)", clRes, err)
	}
	if _, err := rig.refs.Lookup(rig.ctx, reference.MustNewName("refs/stash")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("refs/stash still present after Clear: %v", err)
	}
	// Clear on already-empty stack succeeds with Unchanged=true!
	clEmpty, err := porcstash.Clear(rig.ctx, tgt, porcstash.DefaultClearOptions())
	if err != nil || !clEmpty.Unchanged {
		t.Fatalf("Clear(empty) = (%+v, %v), want Unchanged=true", clEmpty, err)
	}
}

type mutatingBeforeDeleteRefStore struct {
	reference.Store
	del      reflog.Deleter
	onDelete func(ctx context.Context)
}

func (s *mutatingBeforeDeleteRefStore) UnwrapStore() reference.Store {
	return s.Store
}

func (s *mutatingBeforeDeleteRefStore) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	if s.onDelete != nil {
		fn := s.onDelete
		s.onDelete = nil
		fn(ctx)
	}
	return s.del.DeleteHistory(ctx, req)
}

func TestConcurrentStackMutationRejectedOnPopBranchDropAndClear(t *testing.T) {
	t.Parallel()

	newConcurrentRig := func(t *testing.T) (*stashRig, *mutatingBeforeDeleteRefStore, porcstash.Target) {
		t.Helper()
		rig := newStashRig(t)
		baseRefs := rig.repo.References()
		del, ok := reference.UnwrapAs[reflog.Deleter](baseRefs)
		if !ok {
			t.Fatal("missing reflog.Deleter on repo references")
		}
		wrappedRefs := &mutatingBeforeDeleteRefStore{
			Store: baseRefs,
			del:   del,
		}
		wtOpts := worktree.DefaultOptions()
		wtOpts.ID = "concurrent"
		wt, err := worktree.OpenWithOptions(rig.repo.Objects(), wrappedRefs, rig.ws, rig.idxStore, wtOpts)
		if err != nil {
			t.Fatal(err)
		}
		rig.wt = wt
		tgt, err := porcstash.ForWorktree(wt)
		if err != nil {
			t.Fatal(err)
		}
		return rig, wrappedRefs, tgt
	}

	// 1. Pop with concurrent stack push between selection and drop returns
	//    PhaseFailureError wrapping ErrHistorySelectionChanged and retains BOTH entries!
	{
		rig, wrapped, tgt := newConcurrentRig(t)
		rig.seedMainAt(t, map[string]string{"f.txt": "v1\n", "other.txt": "o1\n"}, "init\n", 1700000100)

		rig.writeFile(t, "other.txt", "concurrent-stash\n")
		cr, err := porcstash.Create(rig.ctx, tgt, porcstash.CreateOptions{
			Author:    rig.actor(1700000150),
			Committer: rig.actor(1700000150),
		})
		if err != nil {
			t.Fatal(err)
		}
		rig.writeFile(t, "other.txt", "o1\n")

		rig.writeFile(t, "f.txt", "stashed-v2\n")
		p1, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
			Author:    rig.actor(1700000200),
			Committer: rig.actor(1700000200),
		})
		if err != nil {
			t.Fatal(err)
		}

		wrapped.onDelete = func(ctx context.Context) {
			baseTgt, _ := porcstash.ForRepository(rig.repo)
			_, _ = porcstash.Store(ctx, baseTgt, porcstash.StoreOptions{
				StashID:   cr.StashCommitID,
				Message:   "concurrent-entry",
				Committer: rig.actor(1700000250),
			})
		}

		popRes, popErr := porcstash.Pop(rig.ctx, tgt, porcstash.DefaultApplyOptions())
		if !errors.Is(popErr, reflog.ErrHistorySelectionChanged) {
			t.Fatalf("Pop(concurrent stack change) = %v, want ErrHistorySelectionChanged", popErr)
		}
		var phErr *porcstash.PhaseFailureError
		if !errors.As(popErr, &phErr) || !phErr.StashApplied || popRes.Dropped {
			t.Fatalf("Pop PhaseFailureError mismatch: res=%+v err=%v", popRes, popErr)
		}
		list, _ := porcstash.List(rig.ctx, tgt)
		if len(list) != 2 || list[0].CommitID != cr.StashCommitID || list[1].CommitID != p1.StashCommitID {
			t.Fatalf("stack after failed concurrent Pop = %+v, want [cr, p1]", list)
		}
	}

	// 2. Branch with concurrent stack push returns PhaseFailureError wrapping
	//    ErrHistorySelectionChanged and retains BOTH entries!
	{
		rig, wrapped, tgt := newConcurrentRig(t)
		rig.seedMainAt(t, map[string]string{"f.txt": "v1\n"}, "init\n", 1700000100)

		rig.writeFile(t, "f.txt", "concurrent-v\n")
		cr, err := porcstash.Create(rig.ctx, tgt, porcstash.CreateOptions{
			Author:    rig.actor(1700000150),
			Committer: rig.actor(1700000150),
		})
		if err != nil {
			t.Fatal(err)
		}
		rig.writeFile(t, "f.txt", "stashed-v2\n")
		if _, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
			Author:    rig.actor(1700000200),
			Committer: rig.actor(1700000200),
		}); err != nil {
			t.Fatal(err)
		}

		wrapped.onDelete = func(ctx context.Context) {
			baseTgt, _ := porcstash.ForRepository(rig.repo)
			_, _ = porcstash.Store(ctx, baseTgt, porcstash.StoreOptions{
				StashID:   cr.StashCommitID,
				Message:   "concurrent-entry",
				Committer: rig.actor(1700000250),
			})
		}

		brOpts := porcstash.DefaultBranchOptions()
		brOpts.BranchName = "concurrent-branch"
		brRes, brErr := porcstash.Branch(rig.ctx, tgt, brOpts)
		if !errors.Is(brErr, reflog.ErrHistorySelectionChanged) || brRes.Dropped {
			t.Fatalf("Branch(concurrent stack change) = (%+v, %v), want ErrHistorySelectionChanged", brRes, brErr)
		}
		list, _ := porcstash.List(rig.ctx, tgt)
		if len(list) != 2 {
			t.Fatalf("stack len after failed concurrent Branch = %d, want 2", len(list))
		}
	}

	// 3. Drop and Clear on both reflogged and historyless stacks report
	//    ErrHistorySelectionChanged when a concurrent stash arrives before DeleteHistory!
	{
		rig, wrapped, tgt := newConcurrentRig(t)
		rig.seedMainAt(t, map[string]string{"f.txt": "v1\n"}, "init\n", 1700000100)

		rig.writeFile(t, "f.txt", "c1\n")
		cr1, _ := porcstash.Create(rig.ctx, tgt, porcstash.CreateOptions{Author: rig.actor(1700000150), Committer: rig.actor(1700000150)})
		rig.writeFile(t, "f.txt", "c2\n")
		cr2, _ := porcstash.Create(rig.ctx, tgt, porcstash.CreateOptions{Author: rig.actor(1700000160), Committer: rig.actor(1700000160)})
		rig.writeFile(t, "f.txt", "v1\n")

		// Seed historyless `refs/stash` pointing at cr1:
		if _, err := rig.refs.Update(rig.ctx, reference.Batch{
			Updates: []reference.Update{{
				Name:    reference.MustNewName("refs/stash"),
				New:     reference.SetDirect(cr1.StashCommitID),
				NoDeref: true,
			}},
		}); err != nil {
			t.Fatal(err)
		}

		// Concurrenthistoryless mutation (`refs/stash` repointed to cr2 without reflog) during Drop:
		wrapped.onDelete = func(ctx context.Context) {
			_, _ = rig.refs.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name:    reference.MustNewName("refs/stash"),
					New:     reference.SetDirect(cr2.StashCommitID),
					NoDeref: true,
				}},
			})
		}
		if _, err := porcstash.Drop(rig.ctx, tgt, porcstash.DefaultDropOptions()); !errors.Is(err, reflog.ErrHistorySelectionChanged) {
			t.Fatalf("Drop(historyless concurrent repoint) = %v, want ErrHistorySelectionChanged", err)
		}

		// Concurrent Store (appending reflog entry) during Clear:
		wrapped.onDelete = func(ctx context.Context) {
			baseTgt, _ := porcstash.ForRepository(rig.repo)
			_, _ = porcstash.Store(ctx, baseTgt, porcstash.StoreOptions{
				StashID:   cr1.StashCommitID,
				Message:   "arrived-during-clear",
				Committer: rig.actor(1700000300),
			})
		}
		if _, err := porcstash.Clear(rig.ctx, tgt, porcstash.DefaultClearOptions()); !errors.Is(err, reflog.ErrHistorySelectionChanged) {
			t.Fatalf("Clear(concurrent Store) = %v, want ErrHistorySelectionChanged", err)
		}
		list, _ := porcstash.List(rig.ctx, tgt)
		if len(list) != 1 || list[0].CommitID != cr1.StashCommitID {
			t.Fatalf("stack after aborted Clear = %+v, want [cr1]", list)
		}
		_ = repository.New
	}

	// 4. Static Selector and BranchName/BranchRef validation runs BEFORE canceled ctx and BEFORE IdentityResolver!
	{
		rig := newStashRig(t)
		rig.seedMainAt(t, map[string]string{"f.txt": "v1\n"}, "init\n", 1700000100)
		tgt := rig.target(t)

		canceledCtx, cancel := context.WithCancel(rig.ctx)
		cancel()
		spyCalls := 0
		spyResolver := merge.IdentityResolverFunc(func(_ context.Context, _ merge.IdentityRole) (merge.Actor, error) {
			spyCalls++
			return merge.Actor{Name: "Spy", Email: "spy@example.com"}, nil
		})
		sha256ID, _ := object.ParseID(object.SHA256, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

		for _, badSel := range []porcstash.Selector{
			porcstash.AtOrdinal(-1),
			porcstash.AtRevision(""),
			porcstash.AtID(object.ID{}),
			porcstash.AtID(reference.NullID(object.SHA1)),
		} {
			if _, err := porcstash.Apply(canceledCtx, tgt, porcstash.ApplyOptions{Selector: badSel}); !errors.Is(err, porcstash.ErrInvalidOptions) {
				t.Fatalf("Apply(canceled, %+v) = %v, want ErrInvalidOptions", badSel, err)
			}
			if _, err := porcstash.Pop(canceledCtx, tgt, porcstash.ApplyOptions{Selector: badSel}); !errors.Is(err, porcstash.ErrInvalidOptions) {
				t.Fatalf("Pop(canceled, %+v) = %v, want ErrInvalidOptions", badSel, err)
			}
			if _, err := porcstash.Drop(canceledCtx, tgt, porcstash.DropOptions{Selector: badSel}); !errors.Is(err, porcstash.ErrInvalidOptions) {
				t.Fatalf("Drop(canceled, %+v) = %v, want ErrInvalidOptions", badSel, err)
			}
			if _, err := porcstash.Branch(canceledCtx, tgt, porcstash.BranchOptions{
				BranchName:       "valid-branch",
				Selector:         badSel,
				IdentityResolver: spyResolver,
			}); !errors.Is(err, porcstash.ErrInvalidOptions) {
				t.Fatalf("Branch(canceled, %+v) = %v, want ErrInvalidOptions", badSel, err)
			}
		}
		if _, err := porcstash.Apply(canceledCtx, tgt, porcstash.ApplyOptions{Selector: porcstash.AtID(sha256ID)}); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("Apply(canceled, SHA256) = %v, want ErrFormatMismatch", err)
		}
		if _, err := porcstash.Drop(canceledCtx, tgt, porcstash.DropOptions{Selector: porcstash.AtID(sha256ID)}); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("Drop(canceled, SHA256) = %v, want ErrFormatMismatch", err)
		}
		if _, err := porcstash.Branch(canceledCtx, tgt, porcstash.BranchOptions{
			BranchName:       "valid-branch",
			Selector:         porcstash.AtID(sha256ID),
			IdentityResolver: spyResolver,
		}); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("Branch(canceled, SHA256) = %v, want ErrFormatMismatch", err)
		}

		for _, badBranch := range []porcstash.BranchOptions{
			{BranchName: "-bad", IdentityResolver: spyResolver},
			{BranchName: "HEAD", IdentityResolver: spyResolver},
			{BranchName: "bad..name", IdentityResolver: spyResolver},
			{BranchRef: reference.MustNewName("refs/tags/v1"), IdentityResolver: spyResolver},
			{BranchRef: reference.MustNewName("refs/heads/HEAD"), IdentityResolver: spyResolver},
			{BranchRef: reference.MustNewName("refs/heads/-bad"), IdentityResolver: spyResolver},
			{BranchRef: reference.RawName("refs/heads/bad..name"), IdentityResolver: spyResolver},
		} {
			if _, err := porcstash.Branch(canceledCtx, tgt, badBranch); !errors.Is(err, porcstash.ErrInvalidOptions) {
				t.Fatalf("Branch(canceled, %+v) = %v, want ErrInvalidOptions", badBranch, err)
			}
		}
		if spyCalls != 0 {
			t.Fatalf("IdentityResolver called %d times on static invalid Branch options, want 0", spyCalls)
		}
	}
}
