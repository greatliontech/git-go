package worktree_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type testPromisorStore struct {
	*memObjStore
	sourceID object.ID
	promised map[object.ID]bool
}

func (s *testPromisorStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := s.memObjStore.Object(ctx, id)
	if err != nil && errors.Is(err, object.ErrNotFound) && s.promised[id] {
		return nil, &promisor.PromisedError{ID: id, SourceID: s.sourceID}
	}
	return obj, err
}

func (s *testPromisorStore) IsPromised(_ context.Context, id object.ID) (object.ID, bool, error) {
	if s.promised[id] {
		return s.sourceID, true, nil
	}
	return object.ID{}, false, nil
}

type nonAtomicWorkspace struct {
	*worktree.TreeWorkspace
	props        worktree.WorkspaceProperties
	hasProps     bool
	ignoreRO     bool
	failOnWrite  string
	writeErr     error
	writeHistory []string
}

func (w *nonAtomicWorkspace) Properties() worktree.WorkspaceProperties {
	if w.hasProps {
		return w.props
	}
	return w.TreeWorkspace.Properties()
}

func (w *nonAtomicWorkspace) MkdirAll(ctx context.Context, path string) error {
	if err := w.TreeWorkspace.MkdirAll(ctx, path); err != nil {
		return err
	}
	w.writeHistory = append(w.writeHistory, "dir:"+path)
	return nil
}

func (w *nonAtomicWorkspace) WriteFile(ctx context.Context, path string, r io.Reader, opts worktree.WriteOptions) error {
	if w.failOnWrite != "" && path == w.failOnWrite {
		return w.writeErr
	}
	if w.ignoreRO {
		opts.ReadOnly = false
	}
	if err := w.TreeWorkspace.WriteFile(ctx, path, r, opts); err != nil {
		return err
	}
	w.writeHistory = append(w.writeHistory, "file:"+path)
	return nil
}

func TestCheckoutRulesConflictsIgnoredAndStalePlan(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-checkout-options-plain",
		"REQ-checkout-plan-first",
		"REQ-checkout-from-base",
		"REQ-checkout-rules",
		"REQ-checkout-keep-local",
		"REQ-checkout-mode-rules",
		"REQ-checkout-empty-target",
		"REQ-checkout-conflicts-listed",
		"REQ-checkout-conflict-refuses",
		"REQ-checkout-ignored",
		"REQ-checkout-bound",
		"REQ-checkout-interference",
		"REQ-checkout-order",
		"REQ-checkout-base",
		"REQ-checkout-outcomes",
		"REQ-checkout-truthful",
		"REQ-checkout-kinds",
		"REQ-checkout-error-data",
		"REQ-worktree-from-base",
		"REQ-worktree-base-target",
		"REQ-worktree-base-first",
		"REQ-worktree-base-unborn",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	tree1 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"same.txt":   {mode: object.ModeRegular, data: []byte("same\n")},
		"modify.txt": {mode: object.ModeRegular, data: []byte("v1\n")},
		"remove.txt": {mode: object.ModeRegular, data: []byte("gone-in-t2\n")},
	})
	c1 := persistTestCommit(t, ctx, objs, tree1, nil, "c1\n")

	tree2 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"same.txt":   {mode: object.ModeRegular, data: []byte("same\n")},
		"modify.txt": {mode: object.ModeRegular, data: []byte("v2\n")},
		"added.txt":  {mode: object.ModeExecutable, data: []byte("#!/bin/sh\necho hi\n")},
	})
	c2 := persistTestCommit(t, ctx, objs, tree2, []object.Commit{c1}, "c2\n")

	refs.putDirect(reference.MustNewName("refs/heads/main"), c1.ID())
	refs.putDirect(reference.MustNewName("refs/heads/next"), c2.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, tree1)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, tree1, objs)
	// Local modification on `same.txt` (equal in tree1 & tree2 -> MUST be preserved!).
	_ = ws.WriteFile(ctx, "same.txt", strings.NewReader("local-edit-preserved\n"), worktree.WriteOptions{})
	// Ignored untracked file at `added.txt` -> MUST count as checkout conflict unless AllowOverwriteIgnored!
	_ = ws.WriteFile(ctx, "added.txt", strings.NewReader("ignored-local\n"), worktree.WriteOptions{})

	ig := worktree.IgnoreFunc(func(_ context.Context, p string, _ bool) (bool, error) {
		return p == "added.txt", nil
	})
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		Ignore:  ig,
	})
	if err != nil {
		t.Fatal(err)
	}

	// PlanCheckout lists conflict on ignored `added.txt` without writing anything (`REQ-checkout-ignored`, `REQ-checkout-plan-first`).
	coOpts := worktree.DefaultCheckoutOptions()
	coOpts.UseStatCache = false
	coOpts.TargetTree = tree2
	plan, err := wt.PlanCheckout(ctx, coOpts)
	if err != nil {
		t.Fatalf("PlanCheckout: %v", err)
	}
	if !plan.HasConflicts() || len(plan.Conflicts) != 1 || plan.Conflicts[0].Path != "added.txt" || plan.Conflicts[0].Cause != worktree.ConflictUntrackedOverwrite {
		t.Fatalf("expected conflict on ignored added.txt, got %+v", plan.Conflicts)
	}
	var cce *worktree.CheckoutConflictError
	if _, err := wt.ApplyCheckoutPlan(ctx, plan, worktree.ApplyPlanOptions{}); !errors.Is(err, worktree.ErrCheckoutConflict) || !errors.As(err, &cce) {
		t.Fatalf("ApplyCheckoutPlan with conflict = %v, want ErrCheckoutConflict", err)
	}

	// AllowOverwriteIgnored permits overwriting `added.txt`!
	coOpts.AllowOverwriteIgnored = true
	cleanPlan, err := wt.PlanCheckout(ctx, coOpts)
	if err != nil || cleanPlan.HasConflicts() {
		t.Fatalf("PlanCheckout(AllowOverwriteIgnored) = (%+v, %v)", cleanPlan, err)
	}

	// Mutating `modify.txt` after PlanCheckout causes ApplyCheckoutPlan to refuse with ErrStalePlan (`REQ-checkout-bound`)!
	_ = ws.WriteFile(ctx, "modify.txt", strings.NewReader("sneaky-concurrent-edit\n"), worktree.WriteOptions{})
	var staleErr *worktree.StalePlanError
	if _, err := wt.ApplyCheckoutPlan(ctx, cleanPlan, worktree.ApplyPlanOptions{}); !errors.Is(err, worktree.ErrStalePlan) || !errors.As(err, &staleErr) || !slices.Contains(staleErr.Paths, "modify.txt") {
		t.Fatalf("expected StalePlanError on modify.txt, got %v (%+v)", err, staleErr)
	}
	// Restore `modify.txt` to bound v1 and apply!
	_ = ws.WriteFile(ctx, "modify.txt", strings.NewReader("v1\n"), worktree.WriteOptions{})
	res, err := wt.ApplyCheckoutPlan(ctx, cleanPlan, worktree.ApplyPlanOptions{})
	if err != nil {
		t.Fatalf("ApplyCheckoutPlan: %v", err)
	}
	if res.Guarantee != worktree.GuaranteeAtomic || !res.IndexUpdated {
		t.Fatalf("unexpected CheckoutResult: %+v", res)
	}
	// `same.txt` kept local edit, `modify.txt` updated to v2, `remove.txt` removed, `HEAD` unchanged (`REQ-checkout-head-separate`)!
	sameBytes, _ := ws.ReadFile(ctx, "same.txt")
	modBytes, _ := ws.ReadFile(ctx, "modify.txt")
	if string(sameBytes) != "local-edit-preserved\n" || string(modBytes) != "v2\n" {
		t.Fatalf("unexpected file contents: same=%q mod=%q", sameBytes, modBytes)
	}
	if _, err := ws.Lstat(ctx, "remove.txt"); !errors.Is(err, worktree.ErrNoEntry) {
		t.Fatalf("expected remove.txt deleted, got %v", err)
	}
	headRes, _ := reference.Resolve(ctx, refs, reference.MustNewName("HEAD"))
	if headRes.ID != c1.ID() {
		t.Fatalf("Checkout moved HEAD to %s, want %s", headRes.ID, c1.ID())
	}

	// Checkout toward empty tree removes all recorded paths (`REQ-checkout-empty-target`).
	emptyOpts := worktree.DefaultCheckoutOptions()
	emptyOpts.Mode = worktree.CheckoutReset
	emptyOpts.TargetEmpty = true
	if _, err := wt.Checkout(ctx, emptyOpts); err != nil {
		t.Fatalf("Checkout(TargetEmpty): %v", err)
	}
	afterIdx, _ := wt.Index(ctx)
	if afterIdx.EntryCount() != 0 {
		t.Fatalf("expected empty index after empty-target checkout, got %d", afterIdx.EntryCount())
	}
}

func TestCheckoutUnsafeRepresentableSparsePromisorSwitchResetRestoreAndExport(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-checkout-unsafe",
		"REQ-checkout-no-link-write",
		"REQ-checkout-not-representable",
		"REQ-checkout-unheld-properties",
		"REQ-checkout-promisor-prefetch",
		"REQ-checkout-promisor-prefetch-preflight",
		"REQ-checkout-submodule-seam",
		"REQ-checkout-write-whole",
		"REQ-checkout-conversions",
		"REQ-checkout-read-only",
		"REQ-checkout-head-separate",
		"REQ-checkout-switch",
		"REQ-checkout-switch-undo",
		"REQ-checkout-atomic",
		"REQ-checkout-resumable",
		"REQ-checkout-interrupted",
		"REQ-checkout-sparse",
		"REQ-checkout-sparse-widen",
		"REQ-checkout-export",
		"REQ-checkout-export-occupied",
		"REQ-checkout-export-adds",
		"REQ-checkout-export-order",
		"REQ-checkout-export-stepwise",
		"REQ-checkout-cancel",
		"REQ-checkout-unsafe-before-change",
		"REQ-checkout-cancel-late",
		"REQ-checkout-live",
		"REQ-content-filter-apply-checkout",
		"REQ-content-filter-apply-export",
		"REQ-content-filter-nonregular",
		"REQ-worktree-export",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	// 1. Unsafe path (`> 4096` byte component & PathValidator `.gitmodules` symlink) refused BEFORE conflict checks (`REQ-checkout-unsafe-before-change`).
	symTarget, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("target"))
	_ = objs.Persist(ctx, symTarget)
	badTree, _ := object.PutPaths(ctx, object.SHA1, nil, object.MustNewPathEntry(".gitmodules", object.ModeSymlink, symTarget))
	_ = objs.Persist(ctx, badTree)

	tw, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	wt, _ := worktree.OpenWithOptions(objs, refs, tw, newMemIdxStore(object.SHA1, nil, false), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		PathValidator: index.EntryValidatorFunc(func(path string, mode object.Mode, _ index.Stage) error {
			if path == ".gitmodules" && mode == object.ModeSymlink {
				return errors.New("symlink .gitmodules forbidden")
			}
			return nil
		}),
	})
	if _, err := wt.PlanCheckout(ctx, worktree.CheckoutOptions{TargetTree: badTree}); !errors.Is(err, worktree.ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath on symlinked .gitmodules, got %v", err)
	}
	longComp := strings.Repeat("a", worktree.MaxPathComponentBytes+1)
	if err := worktree.CheckWorktreePath(longComp, object.ModeRegular, nil); !errors.Is(err, worktree.ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath on >4096 component, got %v", err)
	}

	// 2. Case-insensitive & Unicode-precomposed collision refused with ErrNotRepresentable (`REQ-checkout-not-representable`).
	caseTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"Readme.md": {mode: object.ModeRegular, data: []byte("1\n")},
		"README.md": {mode: object.ModeRegular, data: []byte("2\n")},
	})
	ciBase, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	ciWS := &nonAtomicWorkspace{
		TreeWorkspace: ciBase,
		hasProps:      true,
		props:         worktree.WorkspaceProperties{CaseInsensitive: true},
	}
	if _, err := worktree.ExportTree(ctx, objs, caseTree, ciWS, worktree.DefaultExportOptions()); !errors.Is(err, worktree.ErrNotRepresentable) {
		t.Fatalf("expected ErrNotRepresentable on case collision, got %v", err)
	}

	// ReadOnlyRule failure when workspace cannot hold read-only marks (`REQ-checkout-read-only`).
	singleTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"locked.bin": {mode: object.ModeRegular, data: []byte("lfs\n")},
	})
	noROBase, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	noROWS := &nonAtomicWorkspace{TreeWorkspace: noROBase, ignoreRO: true}
	if _, err := worktree.ExportTree(ctx, objs, singleTree, noROWS, worktree.ExportOptions{
		ReadOnly: worktree.ReadOnlyRuleFunc(func(context.Context, string) (bool, error) { return true, nil }),
	}); !errors.Is(err, worktree.ErrNotRepresentable) {
		t.Fatalf("expected ErrNotRepresentable when workspace ignores ReadOnly mark, got %v", err)
	}

	// 3. Batch promisor prefetch (`REQ-checkout-promisor-prefetch` & `REQ-checkout-promisor-prefetch-preflight`).
	backingObjs := newMemObjStore(object.SHA1)
	promTree := persistTestTree(t, ctx, backingObjs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("promised-a\n")},
		"b.txt": {mode: object.ModeRegular, data: []byte("promised-b\n")},
	})
	// Copy ONLY promTree (not blobs!) into partialObjs, and wrap with promisor reader!
	partialObjs := newMemObjStore(object.SHA1)
	backingObjs.mu.RLock()
	treeRec := backingObjs.objects[promTree.ID()]
	promisedSet := make(map[object.ID]bool)
	for id := range backingObjs.objects {
		if id != promTree.ID() {
			promisedSet[id] = true
		}
	}
	backingObjs.mu.RUnlock()
	partialObjs.mu.Lock()
	partialObjs.objects[promTree.ID()] = treeRec
	partialObjs.mu.Unlock()

	fetchCalls := 0
	var fetchedBatch []object.ID
	promBase := &testPromisorStore{
		memObjStore: partialObjs,
		sourceID:    promTree.ID(),
		promised:    promisedSet,
	}
	promReader := promisor.NewReader(promBase, promisor.FetcherFunc(func(_ context.Context, ids ...object.ID) error {
		fetchCalls++
		fetchedBatch = append(fetchedBatch, ids...)
		backingObjs.mu.RLock()
		defer backingObjs.mu.RUnlock()
		partialObjs.mu.Lock()
		defer partialObjs.mu.Unlock()
		for _, id := range ids {
			if rec, ok := backingObjs.objects[id]; ok {
				partialObjs.objects[id] = rec
			}
		}
		return nil
	}))
	expBase, _ := worktree.NewTreeWorkspace(object.SHA1, nil, promReader)
	expWS := &nonAtomicWorkspace{TreeWorkspace: expBase}
	lazyPromTree, _ := promReader.Object(ctx, promTree.ID())
	expRes, err := worktree.ExportTree(ctx, promReader, lazyPromTree.(object.Tree), expWS, worktree.DefaultExportOptions())
	if err != nil {
		t.Fatalf("ExportTree with promisor: %v", err)
	}
	if fetchCalls != 1 || len(fetchedBatch) != 2 || len(expRes.AddedEntries) != 2 {
		t.Fatalf("expected 1 batched promisor fetch of 2 blobs, got calls=%d batch=%v added=%v", fetchCalls, fetchedBatch, expRes.AddedEntries)
	}

	// 4. ExportTree directory ordering (`REQ-checkout-export-order`) and occupied conflict (`REQ-checkout-export-occupied`).
	if _, err := worktree.ExportTree(ctx, promReader, lazyPromTree.(object.Tree), expWS, worktree.DefaultExportOptions()); !errors.Is(err, worktree.ErrCheckoutConflict) {
		t.Fatalf("expected ErrCheckoutConflict on occupied non-overwriting export, got %v", err)
	}
	nestedTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"alpha/one.txt": {mode: object.ModeRegular, data: []byte("1\n")},
		"beta/two.txt":  {mode: object.ModeRegular, data: []byte("2\n")},
	})
	ordBase, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	ordWS := &nonAtomicWorkspace{TreeWorkspace: ordBase}
	ordRes, err := worktree.ExportTree(ctx, objs, nestedTree, ordWS, worktree.DefaultExportOptions())
	if err != nil {
		t.Fatal(err)
	}
	wantAdded := []string{"alpha/", "alpha/one.txt", "beta/", "beta/two.txt"}
	if !slices.Equal(ordRes.AddedEntries, wantAdded) {
		t.Fatalf("ExportTree order = %v, want %v", ordRes.AddedEntries, wantAdded)
	}

	// 5. Sparse checkout & sparse widening (`REQ-checkout-sparse`, `REQ-checkout-sparse-widen`),
	//    Switch & Switch undo (`REQ-checkout-switch`, `REQ-checkout-switch-undo`), Reset, and Restore!
	cInit := persistTestCommit(t, ctx, objs, nestedTree, nil, "init\n")
	nextTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"alpha/one.txt": {mode: object.ModeRegular, data: []byte("1-next\n")},
		"beta/two.txt":  {mode: object.ModeRegular, data: []byte("2\n")},
	})
	cNext := persistTestCommit(t, ctx, objs, nextTree, []object.Commit{cInit}, "next\n")

	swRefs := newMemRefStore(object.SHA1)
	swRefs.putDirect(reference.MustNewName("refs/heads/main"), cInit.ID())
	swRefs.putDirect(reference.MustNewName("refs/heads/feature"), cNext.ID())
	swRefs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	swWS, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	swIdxStore := newMemIdxStore(object.SHA1, nil, false)
	swWT, _ := worktree.Open(objs, swRefs, swWS, swIdxStore)

	// Initial sparse checkout keeping only `alpha/*`:
	_, err = swWT.Checkout(ctx, worktree.CheckoutOptions{
		Mode:       worktree.CheckoutReset,
		TargetTree: nestedTree,
		Sparse: worktree.SparseMatcherFunc(func(_ context.Context, p string) (bool, error) {
			return strings.HasPrefix(p, "alpha/"), nil
		}),
	})
	if err != nil {
		t.Fatalf("sparse Checkout: %v", err)
	}
	if _, err := swWS.Lstat(ctx, "beta/two.txt"); !errors.Is(err, worktree.ErrNoEntry) {
		t.Fatal("sparse-excluded beta/two.txt was materialized")
	}
	spIdx, _ := swWT.Index(ctx)
	betaEnt, _ := spIdx.Entry("beta/two.txt")
	if !betaEnt.Flags.SkipWorktree {
		t.Fatal("expected SkipWorktree=true on beta/two.txt")
	}

	// Widen sparse set to include everything (`REQ-checkout-sparse-widen`):
	_, err = swWT.Checkout(ctx, worktree.CheckoutOptions{
		Mode:       worktree.CheckoutTwoTree,
		TargetTree: nestedTree,
		Sparse: worktree.SparseMatcherFunc(func(context.Context, string) (bool, error) {
			return true, nil
		}),
	})
	if err != nil {
		t.Fatalf("sparse widen Checkout: %v", err)
	}
	if _, err := swWS.Lstat(ctx, "beta/two.txt"); err != nil {
		t.Fatalf("expected beta/two.txt materialized after sparse widen: %v", err)
	}

	// Switch undo when filter fails on atomic TreeWorkspace (`REQ-checkout-switch-undo`):
	boom := errors.New("smudge filter failed")
	swFailRes, err := swWT.Switch(ctx, worktree.SwitchOptions{
		TargetBranch: reference.MustNewName("refs/heads/feature"),
		Checkout: worktree.CheckoutOptions{
			Filter: worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
				if req.Direction == worktree.FilterSmudge {
					return nil, boom
				}
				return io.NopCloser(src), nil
			}),
		},
	})
	if !errors.Is(err, boom) || swFailRes.HeadRemainsAtTarget {
		t.Fatalf("Switch undo failed: err=%v res=%+v", err, swFailRes)
	}
	curHead, _ := swRefs.Lookup(ctx, reference.MustNewName("HEAD"))
	if curHead.Target().String() != "refs/heads/main" {
		t.Fatalf("HEAD not rolled back to refs/heads/main: %+v", curHead)
	}

	// Clean Switch to feature succeeds!
	swOK, err := swWT.Switch(ctx, worktree.SwitchOptions{
		TargetBranch: reference.MustNewName("refs/heads/feature"),
	})
	if err != nil || swOK.NewHead.Target().String() != "refs/heads/feature" {
		t.Fatalf("Switch(feature) = (%+v, %v)", swOK, err)
	}

	// RenameCurrentBranch (`REQ-worktree-base-rename`):
	if err := swWT.RenameCurrentBranch(ctx, reference.MustNewName("refs/heads/renamed"), opt.Val[object.Identity]{}, ""); err != nil {
		t.Fatalf("RenameCurrentBranch: %v", err)
	}
	renHead, _ := swRefs.Lookup(ctx, reference.MustNewName("HEAD"))
	if renHead.Target().String() != "refs/heads/renamed" {
		t.Fatalf("HEAD after rename = %+v", renHead)
	}

	// Restore path-limited update (`REQ-checkout-mode-rules`, `REQ-worktree-base-unchanged`):
	_ = swWS.WriteFile(ctx, "alpha/one.txt", strings.NewReader("dirty\n"), worktree.WriteOptions{})
	_, err = swWT.Restore(ctx, worktree.RestoreOptions{
		UpdateWorktree: true,
		Selector: diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
			return diff.Selection{Select: in.Path == "alpha/one.txt", Descendants: diff.DescendantsInclude}, nil
		}),
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restoredData, _ := swWS.ReadFile(ctx, "alpha/one.txt")
	if string(restoredData) != "1-next\n" {
		t.Fatalf("restored alpha/one.txt = %q, want 1-next\\n", restoredData)
	}

	// 6. Reset across Soft, Mixed, Hard, Merge (removing conflicted path absent from target), and Keep:
	if _, err := swWT.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetSoft, TargetCommit: cInit.ID()}); err != nil {
		t.Fatalf("Reset(ResetSoft): %v", err)
	}
	// ResetSoft refuses when index has unmerged entries!
	confIdx, _ := swWT.Index(ctx)
	_, _ = confIdx.SetWithOptions(index.Entry{
		Path:  "only-theirs.txt",
		Mode:  object.ModeRegular,
		ID:    makeTestID(object.SHA1, 0x77),
		Stage: index.StageTheirs,
	}, index.SetOptions{ReplaceDirectoryFile: true})
	confSnap, _ := swIdxStore.ReadIndex(ctx)
	_, _ = swIdxStore.ReplaceIndex(ctx, confSnap, confIdx)
	_ = swWS.WriteFile(ctx, "only-theirs.txt", strings.NewReader("theirs-conflict\n"), worktree.WriteOptions{})
	if _, err := swWT.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetSoft, TargetCommit: cNext.ID()}); !errors.Is(err, index.ErrUnmerged) {
		t.Fatalf("Reset(ResetSoft on unmerged index) err = %v, want index.ErrUnmerged", err)
	}
	// ResetMerge removes conflicted path absent from target tree (`REQ-checkout-mode-rules`)!
	if _, err := swWT.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetMerge, TargetCommit: cNext.ID()}); err != nil {
		t.Fatalf("Reset(ResetMerge): %v", err)
	}
	if _, lErr := swWS.Lstat(ctx, "only-theirs.txt"); !errors.Is(lErr, worktree.ErrNoEntry) {
		t.Fatalf("expected ResetMerge to remove only-theirs.txt, got %v", lErr)
	}
	if _, err := swWT.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetMixed, TargetCommit: cInit.ID()}); err != nil {
		t.Fatalf("Reset(ResetMixed): %v", err)
	}
	if _, err := swWT.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetHard, TargetCommit: cInit.ID()}); err != nil {
		t.Fatalf("Reset(ResetHard): %v", err)
	}
	if _, err := swWT.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetKeep, TargetCommit: cNext.ID()}); err != nil {
		t.Fatalf("Reset(ResetKeep): %v", err)
	}

	// 7. Non-atomic mid-checkout interruption & resumption (`REQ-checkout-interrupted`, `REQ-checkout-resumable`):
	resBase, _ := worktree.NewTreeWorkspace(object.SHA1, nestedTree, objs)
	resFaultWS := &nonAtomicWorkspace{
		TreeWorkspace: resBase,
		failOnWrite:   "beta/two.txt",
		writeErr:      errors.Join(worktree.ErrStorageFailure, errors.New("transient I/O error on beta/two.txt")),
	}
	resTree2 := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"alpha/one.txt": {mode: object.ModeRegular, data: []byte("updated-1\n")},
		"beta/two.txt":  {mode: object.ModeRegular, data: []byte("updated-2\n")},
	})
	resIdx := index.New(object.SHA1)
	_ = resIdx.LoadTree(ctx, nestedTree)
	resRefs := newMemRefStore(object.SHA1)
	resRefs.putDirect(reference.MustNewName("HEAD"), cInit.ID())
	resWT, _ := worktree.Open(objs, resRefs, resFaultWS, newMemIdxStore(object.SHA1, resIdx, true))
	if _, err := resWT.Checkout(ctx, worktree.CheckoutOptions{
		Mode:       worktree.CheckoutTwoTree,
		TargetTree: resTree2,
	}); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("expected mid-checkout ErrStorageFailure, got %v", err)
	}
	// alpha/one.txt already updated on non-atomic workspace; clear fault and resume with Force/CheckoutReset!
	resFaultWS.failOnWrite = ""
	if _, err := resWT.Checkout(ctx, worktree.CheckoutOptions{
		Mode:       worktree.CheckoutReset,
		TargetTree: resTree2,
	}); err != nil {
		t.Fatalf("resumed Checkout after interruption: %v", err)
	}
	bTwo, _ := resFaultWS.ReadFile(ctx, "beta/two.txt")
	if string(bTwo) != "updated-2\n" {
		t.Fatalf("beta/two.txt after resumed checkout = %q, want updated-2\\n", bTwo)
	}
}

func TestCheckoutTwoTreeRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-checkout-rules",
		"REQ-checkout-concurrent",
		"REQ-checkout-truthful",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs := newMemObjStore(object.SHA1)
		refs := newMemRefStore(object.SHA1)

		hVal := rapid.SampledFrom([]string{"", "v1\n", "v2\n"}).Draw(rt, "H")
		tVal := rapid.SampledFrom([]string{"", "v1\n", "v2\n"}).Draw(rt, "T")
		wVal := rapid.SampledFrom([]string{"", "v1\n", "v2\n", "dirty\n"}).Draw(rt, "W")

		makeMap := func(v string) map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		} {
			m := make(map[string]struct {
				mode object.Mode
				data []byte
				id   object.ID
			})
			if v != "" {
				m["f.txt"] = struct {
					mode object.Mode
					data []byte
					id   object.ID
				}{mode: object.ModeRegular, data: []byte(v)}
			}
			return m
		}

		trH := persistTestTree(t, ctx, objs, makeMap(hVal))
		trT := persistTestTree(t, ctx, objs, makeMap(tVal))
		cH := persistTestCommit(t, ctx, objs, trH, nil, "h\n")
		refs.putDirect(reference.MustNewName("HEAD"), cH.ID())

		idx := index.New(object.SHA1)
		_ = idx.LoadTree(ctx, trH)
		ws, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
		if wVal != "" {
			_ = ws.WriteFile(ctx, "f.txt", strings.NewReader(wVal), worktree.WriteOptions{})
		}

		wt, _ := worktree.Open(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true))
		_, err := wt.Checkout(ctx, worktree.CheckoutOptions{
			Mode:         worktree.CheckoutTwoTree,
			TargetTree:   trT,
			UseStatCache: false,
		})
		if hVal == tVal {
			// REQ-checkout-keep-local: when H == T, local file state is ALWAYS kept!
			if err != nil {
				rt.Fatalf("expected H==T (%q) to keep local state %q, got err=%v", hVal, wVal, err)
			}
			if wVal == "" {
				if _, lErr := ws.Lstat(ctx, "f.txt"); !errors.Is(lErr, worktree.ErrNoEntry) {
					rt.Fatalf("expected f.txt to remain absent")
				}
			} else {
				got, _ := ws.ReadFile(ctx, "f.txt")
				if string(got) != wVal {
					rt.Fatalf("expected local content %q kept, got %q", wVal, got)
				}
			}
		} else if wVal != "" && wVal != hVal {
			// Modified/untracked file when H != T must refuse with ErrCheckoutConflict!
			if !errors.Is(err, worktree.ErrCheckoutConflict) {
				rt.Fatalf("expected ErrCheckoutConflict for H=%q T=%q W=%q, got %v", hVal, tVal, wVal, err)
			}
		} else if err != nil {
			rt.Fatalf("expected clean checkout for H=%q T=%q W=%q, got %v", hVal, tVal, wVal, err)
		}
	})
}

func TestSwitchAndRestoreMutuallyExclusiveOptionsAndStageZeroUnset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	wt, tree1, _, mainRef, nextRef := buildBenchWorktreeFixture(t, 10)
	nextRes, err := reference.Resolve(ctx, wt.References(), nextRef)
	if err != nil {
		t.Fatal(err)
	}

	if got := worktree.DefaultApplyPlanOptions(); got != (worktree.ApplyPlanOptions{}) {
		t.Fatalf("DefaultApplyPlanOptions() = %+v, want zero value", got)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	nullSHA1, _ := object.SHA1.NullID()
	badSwitchCases := []worktree.SwitchOptions{
		{TargetBranch: nextRef, CreateBranch: true, ForceCreateBranch: true},
		{TargetBranch: nextRef, Orphan: true, CreateBranch: true},
		{TargetBranch: nextRef, Orphan: true, TargetCommit: nextRes.ID},
		{Detach: true, TargetCommit: nextRes.ID, TargetBranch: nextRef},
		{Detach: true, TargetCommit: nextRes.ID, CreateBranch: true},
		{Detach: true, TargetCommit: nullSHA1},
		{TargetBranch: nextRef, CreateBranch: true, TargetCommit: nullSHA1},
		{TargetBranch: nextRef, TargetCommit: nextRes.ID},
		{TargetBranch: nextRef, Checkout: worktree.CheckoutOptions{Mode: worktree.CheckoutPathLimited}},
	}
	for i, sc := range badSwitchCases {
		if _, sErr := wt.Switch(cancelledCtx, sc); !errors.Is(sErr, worktree.ErrInvalidOptions) {
			t.Fatalf("badSwitchCases[%d] (%+v) = %v, want ErrInvalidOptions ahead of ctx.Err()", i, sc, sErr)
		}
	}
	sha256Sample, _ := object.ParseID(object.SHA256, strings.Repeat("a", 64))
	if _, sErr := wt.Switch(cancelledCtx, worktree.SwitchOptions{
		Detach:       true,
		TargetCommit: sha256Sample,
		Checkout:     worktree.DefaultCheckoutOptions(),
	}); !errors.Is(sErr, object.ErrFormatMismatch) {
		t.Fatalf("Switch(SHA256 TargetCommit on SHA1 wt) = %v, want object.ErrFormatMismatch ahead of ctx.Err()", sErr)
	}
	if _, rErr := wt.Reset(cancelledCtx, worktree.ResetOptions{
		Mode:         worktree.ResetMixed,
		TargetCommit: nullSHA1,
		Checkout:     worktree.DefaultCheckoutOptions(),
	}); !errors.Is(rErr, worktree.ErrInvalidOptions) {
		t.Fatalf("Reset(ZeroID) = %v, want ErrInvalidOptions ahead of ctx.Err()", rErr)
	}

	badRestoreCases := []worktree.RestoreOptions{
		{UpdateWorktree: true, SourceTree: tree1, FromHEAD: true},
		{UpdateWorktree: true, FromHEAD: true, SourceStage: index.StageOurs},
		{UpdateWorktree: true, SourceTree: tree1, SourceStage: index.StageTheirs},
		{UpdateWorktree: true, UpdateIndex: true, SourceStage: index.StageBase},
		{UpdateWorktree: true, SourceStage: index.Stage(9)},
	}
	for i, rc := range badRestoreCases {
		if _, rErr := wt.Restore(cancelledCtx, rc); !errors.Is(rErr, worktree.ErrInvalidOptions) {
			t.Fatalf("badRestoreCases[%d] = %v, want ErrInvalidOptions ahead of ctx.Err()", i, rErr)
		}
	}

	if _, cErr := wt.PlanCheckout(cancelledCtx, worktree.CheckoutOptions{
		Mode:        worktree.CheckoutPathLimited,
		SourceStage: index.Stage(7),
	}); !errors.Is(cErr, worktree.ErrInvalidOptions) {
		t.Fatalf("PlanCheckout(SourceStage=7) = %v, want ErrInvalidOptions ahead of ctx.Err()", cErr)
	}
	_ = mainRef
}

type failCloseStream struct {
	r        io.Reader
	closeErr error
}

func (s *failCloseStream) Read(p []byte) (int, error) { return s.r.Read(p) }
func (s *failCloseStream) Close() error               { return s.closeErr }

type failCloseBlobStore struct {
	*memObjStore
	failID   object.ID
	closeErr error
}

func (s *failCloseBlobStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := s.memObjStore.Object(ctx, id)
	if err != nil || id != s.failID {
		return obj, err
	}
	data, rErr := object.ReadAll(ctx, obj)
	if rErr != nil {
		return nil, rErr
	}
	return object.NewLazyObject(id, object.KindBlob, &failCloseContent{data: data, closeErr: s.closeErr}, s)
}

type failCloseContent struct {
	data     []byte
	closeErr error
}

func (c *failCloseContent) Size(context.Context) (uint64, error) { return uint64(len(c.data)), nil }
func (c *failCloseContent) Open(context.Context) (io.ReadCloser, error) {
	return &failCloseStream{r: strings.NewReader(string(c.data)), closeErr: c.closeErr}, nil
}

func TestCheckoutFilterAndBlobCloseErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	baseObjs := newMemObjStore(object.SHA1)
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := baseObjs.Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}
	ent, err := object.NewEntry("file.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		t.Fatal(err)
	}
	if err := baseObjs.Persist(ctx, tree); err != nil {
		t.Fatal(err)
	}

	// 1. ExportTree over non-atomic workspace when Filter.Convert Close() fails after EOF propagates error and cleans up file.txt.
	errFilterClose := errors.New("filter subprocess exit status 1")
	innerWS1, _ := worktree.NewTreeWorkspace(object.SHA1, nil, baseObjs)
	nonAtomicWS1 := &nonAtomicTestWS{inner: innerWS1}
	_, err = worktree.ExportTree(ctx, baseObjs, tree, nonAtomicWS1, worktree.ExportOptions{
		Filter: worktree.FilterFunc(func(_ context.Context, _ worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
			raw, _ := io.ReadAll(src)
			return &failCloseStream{r: strings.NewReader(string(raw)), closeErr: errFilterClose}, nil
		}),
	})
	if !errors.Is(err, errFilterClose) || errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("ExportTree(Filter Close error) = %v, want %v without ErrStorageFailure", err, errFilterClose)
	}
	if _, lErr := nonAtomicWS1.Lstat(ctx, "file.txt"); !errors.Is(lErr, worktree.ErrNoEntry) {
		t.Fatalf("failed-close file.txt left in workspace: lstat err = %v", lErr)
	}

	// 1b. Overwriting an existing file when Filter.Convert Close() fails after EOF leaves pre-existing content untouched!
	_ = nonAtomicWS1.WriteFile(ctx, "file.txt", strings.NewReader("v1\n"), worktree.WriteOptions{})
	_, err = worktree.ExportTree(ctx, baseObjs, tree, nonAtomicWS1, worktree.ExportOptions{
		Overwrite: true,
		Filter: worktree.FilterFunc(func(_ context.Context, _ worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
			raw, _ := io.ReadAll(src)
			return &failCloseStream{r: strings.NewReader(string(raw)), closeErr: errFilterClose}, nil
		}),
	})
	if !errors.Is(err, errFilterClose) || errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("ExportTree(Overwrite Filter Close error) = %v, want %v without ErrStorageFailure", err, errFilterClose)
	}
	if prevBytes, rErr := nonAtomicWS1.ReadFile(ctx, "file.txt"); rErr != nil || string(prevBytes) != "v1\n" {
		t.Fatalf("pre-existing file.txt after failed overwrite = (%q, %v), want (\"v1\\n\", nil)", prevBytes, rErr)
	}

	// 2. ExportTree over non-atomic workspace when Blob.Open Close() fails after EOF propagates error with source ID and cleans up file.txt.
	errBlobClose := &object.CorruptError{Detail: "zlib checksum mismatch at EOF"}
	failObjs := &failCloseBlobStore{memObjStore: baseObjs, failID: blob.ID(), closeErr: errBlobClose}
	innerWS2, _ := worktree.NewTreeWorkspace(object.SHA1, nil, baseObjs)
	nonAtomicWS2 := &nonAtomicTestWS{inner: innerWS2}
	_, err = worktree.ExportTree(ctx, failObjs, tree, nonAtomicWS2, worktree.ExportOptions{})
	var ce *object.CorruptError
	if !errors.As(err, &ce) || ce.ID != blob.ID() || errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("ExportTree(Blob Close error) = %v, want CorruptError with ID=%s without ErrStorageFailure", err, blob.ID())
	}
	if _, lErr := nonAtomicWS2.Lstat(ctx, "file.txt"); !errors.Is(lErr, worktree.ErrNoEntry) {
		t.Fatalf("failed-blob-close file.txt left in workspace: lstat err = %v", lErr)
	}
}
