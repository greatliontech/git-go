package stash_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcstash "github.com/greatliontech/git-go/porcelain/stash"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestCreateStoreAndPushCleanupModes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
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
		"REQ-stash-push-order",
		"REQ-stash-push-cleanup",
		"REQ-stash-path-cleanup",
		"REQ-stash-staged-cleanup",
		"REQ-stash-push-guarantee",
		"REQ-stash-push-historyless",
		"REQ-stash-store",
		"REQ-stash-history",
		"REQ-stash-store-guarantee",
		"REQ-stash-create",
		"REQ-stash-create-guarantee",
		"REQ-stash-patch",
		"REQ-stash-patch-options",
		"REQ-stash-patch-cleanup",
	)

	// 0. Unborn HEAD capture must fail as ErrPreconditionFailed (`REQ-stash-capture-check`).
	unbornRig := newStashRig(t)
	unbornRig.writeFile(t, "a.txt", "x\n")
	if _, err := porcstash.Push(unbornRig.ctx, unbornRig.target(t), porcstash.DefaultPushOptions()); !errors.Is(err, porcstash.ErrPreconditionFailed) {
		t.Fatalf("Push(unborn) = %v, want ErrPreconditionFailed", err)
	}

	rig := newStashRig(t)
	cHead := rig.seedMainAt(t, map[string]string{
		"a.txt":     "hunk1-old\nc1\nc2\nc3\nc4\nc5\nc6\nc7\nc8\nhunk2-old\n",
		"other.txt": "base\n",
	}, "base commit\n", 1700000100)
	tgt := rig.target(t)

	// 1. Clean worktree returns `NoChanges: true` without updating `refs/stash` (`REQ-stash-no-change`).
	noCh, err := porcstash.Push(rig.ctx, tgt, porcstash.DefaultPushOptions())
	if err != nil || !noCh.NoChanges {
		t.Fatalf("Push(clean) = (%+v, %v), want NoChanges=true", noCh, err)
	}

	// 2. Create builds & persists W without cleaning files or touching refs/stash; Store publishes & records default message (`REQ-stash-create`, `REQ-stash-store`).
	rig.writeFile(t, "other.txt", "dirty\n")
	crRes, err := porcstash.Create(rig.ctx, tgt, porcstash.CreateOptions{
		Author:    rig.actor(1700000150),
		Committer: rig.actor(1700000150),
	})
	if err != nil || crRes.NoChanges || !crRes.StashCommitID.IsSet() {
		t.Fatalf("Create = (%+v, %v)", crRes, err)
	}
	if rig.readFile(t, "other.txt") != "dirty\n" {
		t.Fatal("Create modified worktree file")
	}
	if _, err := rig.refs.Lookup(rig.ctx, reference.MustNewName("refs/stash")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Create wrote refs/stash: %v", err)
	}

	stRes, err := porcstash.Store(rig.ctx, rig.storeTarget(t), porcstash.StoreOptions{
		StashID:   crRes.StashCommitID,
		Committer: rig.actor(1700000160),
	})
	if err != nil || !stRes.Stored || stRes.Message != `Created via "git stash store".` {
		t.Fatalf("Store = (%+v, %v)", stRes, err)
	}
	// Repeated Store of identical W is an unchanged no-op (`REQ-stash-store` note)!
	stDup, err := porcstash.Store(rig.ctx, rig.storeTarget(t), porcstash.StoreOptions{
		StashID:   crRes.StashCommitID,
		Committer: rig.actor(1700000161),
	})
	if err != nil || !stDup.Unchanged || stDup.Stored {
		t.Fatalf("Store(duplicate W) = (%+v, %v), want Unchanged=true", stDup, err)
	}

	// Store of an already-persisted StashID succeeds over (object.Reader, reference.Store)
	// without object.Persister, whereas UnpublishedObjects requires object.Persister!
	_, _ = porcstash.Clear(rig.ctx, tgt, porcstash.DefaultClearOptions())
	roStoreTgt, err := porcstash.ForStores(readOnlyObjReader{inner: rig.objs}, rig.repo.References(), object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	roStRes, err := porcstash.Store(rig.ctx, roStoreTgt, porcstash.StoreOptions{
		StashID:   crRes.StashCommitID,
		Committer: rig.actor(1700000162),
	})
	if err != nil || !roStRes.Stored {
		t.Fatalf("Store(existing StashID over readOnlyObjReader) = (%+v, %v)", roStRes, err)
	}
	if _, err := porcstash.Store(rig.ctx, roStoreTgt, porcstash.StoreOptions{
		StashID:            crRes.StashCommitID,
		UnpublishedObjects: []object.Object{crRes.Capture.StashCommit},
		Committer:          rig.actor(1700000163),
	}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Store(UnpublishedObjects over readOnlyObjReader) = %v, want ErrCapabilityUnavailable", err)
	}

	// 3. Historyless `refs/stash` deletion before Push (`REQ-stash-push-historyless`)!
	_, _ = porcstash.Clear(rig.ctx, tgt, porcstash.DefaultClearOptions())
	// Write a raw historyless `refs/stash` directly on pure store:
	if _, err := rig.refs.Update(rig.ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    reference.MustNewName("refs/stash"),
			New:     reference.SetDirect(crRes.StashCommitID),
			NoDeref: true,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	rig.writeFile(t, "other.txt", "dirty-for-push\n")
	rig.writeFile(t, "untracked.txt", "u-file\n")
	histlessPush, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		UntrackedMode: worktree.StashUntrackedOnly,
		Author:        rig.actor(1700000200),
		Committer:     rig.actor(1700000200),
	})
	if err != nil || !histlessPush.DeletedHistoryless || !histlessPush.StackStored {
		t.Fatalf("Push(historyless) = (%+v, %v)", histlessPush, err)
	}
	if rig.readFile(t, "other.txt") != "base\n" || rig.fileExists(t, "untracked.txt") {
		t.Fatal("whole-tree Push with UntrackedOnly did not clean worktree")
	}
	stackAfterHistless, err := porcstash.List(rig.ctx, tgt)
	if err != nil || len(stackAfterHistless) != 1 || !stackAfterHistless[0].OldID.IsNull() {
		t.Fatalf("first entry after historyless deletion must have null OldID: %+v, err=%v", stackAfterHistless, err)
	}

	// 4. StagedOnly push (`--staged`): stashes staged `other.txt`, retains unstaged `a.txt` (`REQ-stash-staged`, `REQ-stash-staged-cleanup`)!
	if _, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		StagedOnly:    true,
		UntrackedMode: worktree.StashUntrackedOnly,
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Push(StagedOnly+UntrackedOnly) = %v, want ErrInvalidOptions", err)
	}
	rig.writeFile(t, "other.txt", "staged-v2\n")
	if _, err := rig.wt.Add(rig.ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("other.txt")}); err != nil {
		t.Fatal(err)
	}
	rig.writeFile(t, "a.txt", "hunk1-edited\nc1\nc2\nc3\nc4\nc5\nc6\nc7\nc8\nhunk2-old\n")

	stPush, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		StagedOnly: true,
		Author:     rig.actor(1700000300),
		Committer:  rig.actor(1700000300),
	})
	if err != nil || stPush.NoChanges {
		t.Fatalf("Push(StagedOnly) = (%+v, %v)", stPush, err)
	}
	if rig.readFile(t, "other.txt") != "base\n" {
		t.Fatalf("other.txt after StagedOnly push = %q, want base", rig.readFile(t, "other.txt"))
	}
	if !strings.HasPrefix(rig.readFile(t, "a.txt"), "hunk1-edited\n") {
		t.Fatalf("StagedOnly push clobbered unrelated unstaged edit in a.txt: %q", rig.readFile(t, "a.txt"))
	}

	// 5. Path-limited push with KeepIndex (`REQ-stash-path-cleanup`): stashes `a.txt` while leaving `other.txt` dirty!
	rig.writeFile(t, "other.txt", "keep-this-dirty\n")
	pathPush, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		Pathspecs: []string{"a.txt"},
		Author:    rig.actor(1700000400),
		Committer: rig.actor(1700000400),
	})
	if err != nil || pathPush.NoChanges {
		t.Fatalf("Push(Pathspecs=[a.txt]) = (%+v, %v)", pathPush, err)
	}
	if !strings.HasPrefix(rig.readFile(t, "a.txt"), "hunk1-old\n") {
		t.Fatalf("a.txt not cleaned by path-limited push: %q", rig.readFile(t, "a.txt"))
	}
	if rig.readFile(t, "other.txt") != "keep-this-dirty\n" {
		t.Fatal("path-limited push clobbered non-selected other.txt")
	}
	rig.writeFile(t, "other.txt", "base\n")

	// 6. Hunk-filtered push (`REQ-stash-patch`, `REQ-stash-patch-options`, `REQ-stash-patch-cleanup`):
	// Empty selection fails with ErrSelectionEmpty!
	rig.writeFile(t, "a.txt", "hunk1-new\nc1\nc2\nc3\nc4\nc5\nc6\nc7\nc8\nhunk2-new\n")
	if _, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		HunkSelector: patch.HunkSelectorFunc(func(_ context.Context, _ patch.HunkSelectionRequest) (patch.HunkSelection, error) {
			return patch.HunkSelection{Selected: false}, nil
		}),
		Author:    rig.actor(1700000500),
		Committer: rig.actor(1700000500),
	}); !errors.Is(err, porcstash.ErrSelectionEmpty) {
		t.Fatalf("Push(empty hunk selection) = %v, want ErrSelectionEmpty", err)
	}

	// Select ONLY hunk 1: hunk 1 reverts to `hunk1-old` in worktree while hunk 2 (`hunk2-new`) stays in worktree!
	patchPush, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		HunkSelector: patch.HunkSelectorFunc(func(_ context.Context, req patch.HunkSelectionRequest) (patch.HunkSelection, error) {
			fp := req.File
			if len(fp.Hunks) > 1 {
				fp.Hunks = fp.Hunks[:1]
			}
			return patch.HunkSelection{Selected: true, Replacement: fp}, nil
		}),
		Author:    rig.actor(1700000510),
		Committer: rig.actor(1700000510),
	})
	if err != nil || patchPush.NoChanges {
		t.Fatalf("Push(HunkSelector hunk 1) = (%+v, %v)", patchPush, err)
	}
	afterA := rig.readFile(t, "a.txt")
	if !strings.HasPrefix(afterA, "hunk1-old\n") || !strings.HasSuffix(afterA, "hunk2-new\n") {
		t.Fatalf("unexpected a.txt after hunk-filtered Push: %q", afterA)
	}

	// Verify HEAD remained at cHead throughout (`REQ-stash-base`).
	headRes, err := reference.Resolve(rig.ctx, rig.refs, reference.MustNewName("HEAD"))
	if err != nil || headRes.ID != cHead.ID() {
		t.Fatalf("HEAD moved during Push: (%+v, %v)", headRes, err)
	}
	_ = object.SHA1
}

func TestPushExplicitItemsIgnoreOptInAndNestedRepoProtection(t *testing.T) {
	t.Parallel()

	// 1. Explicit `PushOptions.Items` with `UntrackedOnly` + `KeepIndex` bounds
	//    post-store cleanup strictly to `Items` without deleting unrelated untracked
	//    files or clobbering unrelated staged/unstaged edits!
	rig := newStashRig(t)
	rig.seedMainAt(t, map[string]string{
		"sub/sel.txt":   "sel-v1\n",
		"sub/other.txt": "other-v1\n",
		"root.txt":      "root-v1\n",
	}, "base\n", 1700000100)
	tgt := rig.target(t)

	// Stage `root.txt = root-staged` AND `sub/sel.txt = sel-staged`, then dirty
	// `sub/sel.txt = sel-wt`, `sub/other.txt = other-wt`, and create untracked
	// `sub/u_in_other.txt` + `unrel.txt` + `sub/sel_dir/u.txt`:
	rig.writeFile(t, "root.txt", "root-staged\n")
	rig.writeFile(t, "sub/sel.txt", "sel-staged\n")
	if _, err := rig.wt.Add(rig.ctx, worktree.AddOptions{
		Items: worktree.LiteralAddItems("root.txt", "sub/sel.txt"),
	}); err != nil {
		t.Fatal(err)
	}
	rig.writeFile(t, "sub/sel.txt", "sel-wt\n")
	rig.writeFile(t, "sub/other.txt", "other-wt\n")
	rig.writeFile(t, "unrel.txt", "keep-untracked\n")
	rig.writeFile(t, "sub/sel_dir/u.txt", "selected-untracked\n")

	var events []porcstash.Event
	itemPush, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		Items:         worktree.LiteralAddItems("sub/sel.txt", "sub/sel_dir"),
		UntrackedMode: worktree.StashUntrackedOnly,
		KeepIndex:     porcstash.KeepIndexTrue,
		Author:        rig.actor(1700000200),
		Committer:     rig.actor(1700000200),
		Events: porcstash.EventSinkFunc(func(_ context.Context, ev porcstash.Event) {
			events = append(events, ev)
		}),
	})
	if err != nil || itemPush.NoChanges {
		t.Fatalf("Push(explicit Items) = (%+v, %v)", itemPush, err)
	}
	if len(events) == 0 {
		t.Fatal("expected EventSink events from Push")
	}
	if !rig.fileExists(t, "unrel.txt") || rig.readFile(t, "unrel.txt") != "keep-untracked\n" {
		t.Fatal("Push(explicit Items) deleted unrelated untracked file unrel.txt")
	}
	if rig.fileExists(t, "sub/sel_dir/u.txt") {
		t.Fatal("Push(explicit Items) did not clean selected untracked sub/sel_dir/u.txt")
	}
	if rig.readFile(t, "sub/other.txt") != "other-wt\n" {
		t.Fatalf("Push(explicit Items) clobbered unselected sub/other.txt: %q", rig.readFile(t, "sub/other.txt"))
	}
	if rig.readFile(t, "sub/sel.txt") != "sel-staged\n" {
		t.Fatalf("Push(explicit Items + KeepIndex) sub/sel.txt = %q, want sel-staged", rig.readFile(t, "sub/sel.txt"))
	}
	if rig.readFile(t, "root.txt") != "root-staged\n" {
		t.Fatalf("Push(explicit Items + KeepIndex) root.txt = %q, want root-staged", rig.readFile(t, "root.txt"))
	}

	// Also verify string Pathspecs + UntrackedOnly + KeepIndex succeeds cleanly!
	rig.writeFile(t, "sub/only_u.txt", "only-untracked\n")
	psPush, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		Pathspecs:     []string{"sub/only_u.txt"},
		UntrackedMode: worktree.StashUntrackedOnly,
		KeepIndex:     porcstash.KeepIndexTrue,
		Author:        rig.actor(1700000210),
		Committer:     rig.actor(1700000210),
	})
	if err != nil || psPush.NoChanges || rig.fileExists(t, "sub/only_u.txt") {
		t.Fatalf("Push(Pathspecs=[sub/only_u.txt] + UntrackedOnly + KeepIndexTrue) = (%+v, %v)", psPush, err)
	}

	// Verify PushOptions.Selector (`difftree.Selector`), KeepIndexMode, IdentityResolver, and clockless determinism.
	if !porcstash.KeepIndexDefault.Valid() || porcstash.KeepIndexDefault.String() != "default" ||
		porcstash.KeepIndexFalse.String() != "false" || porcstash.KeepIndexTrue.String() != "true" ||
		porcstash.KeepIndexMode(9).Valid() {
		t.Fatal("unexpected KeepIndexMode Valid/String behavior")
	}
	for _, bad := range []porcstash.PushOptions{
		{KeepIndex: porcstash.KeepIndexMode(9)},
		{Selector: diff.SelectorFunc(nil)},
		{Pathspecs: []string{"root.txt"}, Selector: diff.SelectorFunc(func(context.Context, diff.SelectInput) (diff.Selection, error) {
			return diff.Selection{}, nil
		})},
		{Items: worktree.LiteralAddItems("root.txt"), Selector: diff.SelectorFunc(func(context.Context, diff.SelectInput) (diff.Selection, error) {
			return diff.Selection{}, nil
		})},
		{Clock: object.ClockFunc(nil)},
		{IdentityResolver: merge.IdentityResolverFunc(nil)},
		{GlobCompiler: pattern.GlobCompilerFunc(nil)},
	} {
		if _, err := porcstash.Push(rig.ctx, tgt, bad); !errors.Is(err, porcstash.ErrInvalidOptions) {
			t.Fatalf("Push(%+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	if _, err := porcstash.Push(canceledCtx, tgt, porcstash.PushOptions{
		GlobCompiler: pattern.GlobCompilerFunc(nil),
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Push(canceled, nil GlobCompilerFunc) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcstash.Push(canceledCtx, tgt, porcstash.PushOptions{
		Pathspecs: []string{"root.txt"},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Push(canceled, valid Pathspecs) = %v, want context.Canceled", err)
	}

	selOnly := diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Kind == diff.SubjectDirectory {
			return diff.Selection{Descendants: diff.DescendantsInclude}, nil
		}
		return diff.Selection{Select: in.Path == "sub/other.txt"}, nil
	})
	selPush, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		Selector: selOnly,
	})
	if err != nil || selPush.NoChanges {
		t.Fatalf("Push(Selector + clockless) = (%+v, %v)", selPush, err)
	}
	if rig.readFile(t, "sub/other.txt") != "other-v1\n" {
		t.Fatalf("sub/other.txt after Selector Push = %q, want other-v1", rig.readFile(t, "sub/other.txt"))
	}
	// Unselected staged root.txt must still remain intact!
	if rig.readFile(t, "root.txt") != "root-staged\n" {
		t.Fatalf("root.txt after Selector Push = %q, want root-staged", rig.readFile(t, "root.txt"))
	}
	stList, err := porcstash.List(rig.ctx, tgt)
	if err != nil || len(stList) == 0 || stList[0].Committer.When.Seconds != 1 {
		t.Fatalf("clockless Push reflog entry = (%+v, %v)", stList, err)
	}

	// 2. Opt-in Ignore (`Law 7`) & nested `.git` protection during `Push -u` -> `Pop`:
	//    Without `Ignore`, `.gitignore` is NOT implicitly parsed, so `ignored.log`
	//    is captured AND cleaned consistently and `Pop` restores cleanly; nested
	//    directory with regular `.git` file is preserved, while `.git` symlink is
	//    not treated as a nested repo when `NestedRepoResolver == nil`.
	rig2 := newStashRig(t)
	rig2.seedMainAt(t, map[string]string{
		".gitignore": "ignored.log\n",
		"f.txt":      "v1\n",
	}, "init\n", 1700000300)
	tgt2 := rig2.target(t)

	rig2.writeFile(t, "ignored.log", "log-body\n")
	rig2.writeFile(t, "nested_valid/.git", "gitdir: ../.git/modules/nested\n")
	rig2.writeFile(t, "nested_valid/sub.txt", "sub\n")
	if err := rig2.ws.MkdirAll(rig2.ctx, "nested_sym"); err != nil {
		t.Fatal(err)
	}
	if err := rig2.ws.PutSymlink(rig2.ctx, "nested_sym/.git", "../outside", true); err != nil {
		t.Fatal(err)
	}
	rig2.writeFile(t, "nested_sym/file.txt", "sym-untracked\n")

	uPush, err := porcstash.Push(rig2.ctx, tgt2, porcstash.PushOptions{
		UntrackedMode: worktree.StashUntrackedOnly,
		Author:        rig2.actor(1700000310),
		Committer:     rig2.actor(1700000310),
	})
	if err != nil || uPush.NoChanges {
		t.Fatalf("Push(-u, nil Ignore) = (%+v, %v)", uPush, err)
	}
	if rig2.fileExists(t, "ignored.log") {
		t.Fatal("ignored.log must be cleaned when Ignore is nil so Pop does not collide")
	}
	if !rig2.fileExists(t, "nested_valid/sub.txt") {
		t.Fatal("nested_valid with regular .git file must not be deleted by single-force Push cleanup")
	}
	if rig2.fileExists(t, "nested_sym/file.txt") {
		t.Fatal("nested_sym with .git symlink must not be protected as a nested repo when NestedRepoResolver == nil")
	}

	popRes, err := porcstash.Pop(rig2.ctx, tgt2, porcstash.DefaultApplyOptions())
	if err != nil || popRes.Outcome != porcstash.ApplyOutcomeClean || !popRes.Dropped {
		t.Fatalf("Pop after Push(-u, nil Ignore) = (%+v, %v), want Clean+Dropped", popRes, err)
	}
	if rig2.readFile(t, "ignored.log") != "log-body\n" {
		t.Fatalf("ignored.log after Pop = %q, want log-body", rig2.readFile(t, "ignored.log"))
	}
}
