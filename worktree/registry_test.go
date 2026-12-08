package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTargetAndRelocationTypes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-registered",
		"REQ-worktree-not-registered-first",
		"REQ-worktree-move-provider",
		"REQ-worktree-prune",
	)

	var zero worktree.Target
	if !zero.IsZero() || zero.HasContradiction() || zero.Label() != "" {
		t.Fatalf("unexpected zero Target behavior: %+v label=%q", zero, zero.Label())
	}

	mainT := worktree.MainTarget()
	if mainT.IsZero() || !mainT.Main || mainT.HasContradiction() || mainT.Label() != "main" {
		t.Fatalf("unexpected MainTarget: %+v label=%q", mainT, mainT.Label())
	}

	idT := worktree.TargetID("wt-1")
	if idT.IsZero() || idT.ID != "wt-1" || idT.HasContradiction() || idT.Label() != "wt-1" {
		t.Fatalf("unexpected TargetID: %+v label=%q", idT, idT.Label())
	}

	pathT := worktree.TargetPath("/tmp/wt")
	if pathT.IsZero() || pathT.Path != "/tmp/wt" || pathT.HasContradiction() || pathT.Label() != "/tmp/wt" {
		t.Fatalf("unexpected TargetPath: %+v label=%q", pathT, pathT.Label())
	}

	contra := worktree.Target{Main: true, ID: "wt-1"}
	if !contra.HasContradiction() || contra.Label() != "wt-1" {
		t.Fatalf("expected contradiction on {Main: true, ID: wt-1}, got %+v label=%q", contra, contra.Label())
	}
	contra2 := worktree.Target{ID: "wt-1", Path: "/tmp/wt"}
	if !contra2.HasContradiction() || contra2.Label() != "wt-1" {
		t.Fatalf("expected contradiction on {ID, Path}, got %+v", contra2)
	}

	if worktree.DefaultAddWorktreeOptions() != (worktree.AddWorktreeOptions{}) {
		t.Fatal("DefaultAddWorktreeOptions must return plain zero struct")
	}
	if worktree.DefaultRemoveWorktreeOptions() != (worktree.RemoveWorktreeOptions{}) {
		t.Fatal("DefaultRemoveWorktreeOptions must return plain zero struct")
	}

	for _, tc := range []struct {
		kind worktree.PruneRetainKind
		want string
	}{
		{worktree.PruneKeepReachable, "reachable"},
		{worktree.PruneKeepLocked, "locked"},
		{worktree.PruneKeepNewerThanCutoff, "newer-than-cutoff"},
		{worktree.PruneKeepUnreadable, "unreadable"},
	} {
		if got := string(tc.kind); got != tc.want {
			t.Fatalf("PruneRetainKind = %q, want %q", got, tc.want)
		}
	}

	for _, tc := range []struct {
		boundary  worktree.RelocationBoundary
		wantValid bool
		wantStr   string
	}{
		{worktree.RelocationAtomic, true, "atomic"},
		{worktree.RelocationPhased, true, "phased"},
		{worktree.RelocationBoundary(99), false, "unknown"},
	} {
		if tc.boundary.Valid() != tc.wantValid || tc.boundary.String() != tc.wantStr {
			t.Fatalf("RelocationBoundary(%d) = valid:%v str:%q, want valid:%v str:%q",
				tc.boundary, tc.boundary.Valid(), tc.boundary.String(), tc.wantValid, tc.wantStr)
		}
	}

	if _, ok := worktree.RelocationBoundaryOf(nil); ok {
		t.Fatal("RelocationBoundaryOf(nil) must report false")
	}
	if !worktree.NormalizePruneCutoff(time.Time{}).Equal(time.Unix(0, 0).UTC()) {
		t.Fatalf("NormalizePruneCutoff(zero) = %v, want epoch zero", worktree.NormalizePruneCutoff(time.Time{}))
	}
	explicitTime := time.Unix(1700000000, 0).UTC()
	if !worktree.NormalizePruneCutoff(explicitTime).Equal(explicitTime) {
		t.Fatalf("NormalizePruneCutoff(explicit) = %v, want %v", worktree.NormalizePruneCutoff(explicitTime), explicitTime)
	}
	if !worktree.PruneCutoffInfinity().After(explicitTime) {
		t.Fatalf("PruneCutoffInfinity() = %v, want > %v", worktree.PruneCutoffInfinity(), explicitTime)
	}
}

func TestValidateAndSanitizeWorktreeID(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-id-input",
		"REQ-worktree-directory-id-choice",
	)

	validCases := []string{"wt", "feature-1", "a.b", "wt.lock", "a..b", "UPPER_123"}
	for _, id := range validCases {
		if !worktree.ValidateRegistrationID(id) {
			t.Fatalf("ValidateRegistrationID(%q) = false, want true", id)
		}
	}
	invalidCases := []string{"", ".", "..", ".hidden", "a/b", "/abs", "trailing/", "foo\\bar", "nul\x00byte"}
	for _, id := range invalidCases {
		if worktree.ValidateRegistrationID(id) {
			t.Fatalf("ValidateRegistrationID(%q) = true, want false", id)
		}
	}

	sanitizeTable := []struct {
		in   string
		want string
	}{
		{"feature", "feature"},
		{"/path/to/feature/", "feature"},
		{"", "-"},
		{"///", "-"},
		{"@", "-"},
		{".", "-"},
		{".hidden", "-hidden"},
		{"foo@{bar", "foo@-bar"},
		{"a..b...c", "a.b.c"},
		{"foo.lock", "foo"},
		{"foo.lock.lock", "foo"},
		{".lock", "-lock"},
		{".lock.lock", "-lock"},
		{".  weird*..?.lock.lock", "---weird-.-"},
		{"trailing.", "trailing."},
		{"ctl\x01\x1f\x7f :?[\\^~*end", "ctl-----------end"},
	}
	for _, tc := range sanitizeTable {
		if got := worktree.SanitizeWorktreeID(tc.in); got != tc.want {
			t.Fatalf("SanitizeWorktreeID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		raw := string(rapid.SliceOfN(rapid.Byte(), 0, 48).Draw(rt, "raw"))
		san := worktree.SanitizeWorktreeID(raw)
		if !worktree.ValidateRegistrationID(san) {
			rt.Fatalf("SanitizeWorktreeID(%q) = %q failed ValidateRegistrationID", raw, san)
		}
		if strings.HasSuffix(san, ".lock") {
			rt.Fatalf("SanitizeWorktreeID(%q) = %q retained forbidden .lock suffix", raw, san)
		}
		if strings.Contains(san, "..") || strings.Contains(san, "@{") {
			rt.Fatalf("SanitizeWorktreeID(%q) = %q retained '..' or '@{'", raw, san)
		}

		clean := rapid.StringMatching(`[A-Za-z0-9_-]{1,20}`).Draw(rt, "clean")
		if got := worktree.SanitizeWorktreeID(clean); got != clean {
			rt.Fatalf("SanitizeWorktreeID(%q) = %q, want unchanged clean identifier", clean, got)
		}
	})
}

func TestCheckWouldLoseWork(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-truthful",
		"REQ-worktree-remove-refuse",
		"REQ-worktree-remove-guarantee",
		"REQ-worktree-directory-remove-unavailable",
	)

	ctx := context.Background()

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context")
			}
		}()
		_ = worktree.CheckWouldLoseWork(nil, nil) //nolint:staticcheck // intentional nil-context test
	}()

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := worktree.CheckWouldLoseWork(canceledCtx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled CheckWouldLoseWork = %v, want context.Canceled", err)
	}
	if err := worktree.CheckWouldLoseWork(ctx, nil); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("nil wt CheckWouldLoseWork = %v, want ErrInvalidOptions", err)
	}

	writeWS := func(t *testing.T, ws *worktree.TreeWorkspace, path string, data []byte) {
		t.Helper()
		if err := ws.WriteFile(ctx, path, bytes.NewReader(data), worktree.WriteOptions{CreateParents: true}); err != nil {
			t.Fatal(err)
		}
	}

	buildFixture := func(
		t *testing.T,
		withWorkspace bool,
		ignore worktree.Ignore,
		state worktree.StateSource,
	) (*memObjStore, *memRefStore, *worktree.TreeWorkspace, *memIdxStore, *worktree.Worktree, object.Blob, object.Commit) {
		t.Helper()
		objs := newMemObjStore(object.SHA1)
		bA, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alpha\n"))
		if err != nil {
			t.Fatal(err)
		}
		if err := objs.Persist(ctx, bA); err != nil {
			t.Fatal(err)
		}
		entA, err := object.NewEntry("a.txt", object.ModeRegular, bA)
		if err != nil {
			t.Fatal(err)
		}
		tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entA})
		if err != nil {
			t.Fatal(err)
		}
		ident := object.Identity{
			Name:  "Author",
			Email: "author@example.com",
			When:  object.RecordedTime{Seconds: 1700000000},
		}
		commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tree,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent("init\n"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := objs.Persist(ctx, commit); err != nil {
			t.Fatal(err)
		}

		refs := newMemRefStore(object.SHA1)
		mainBr := reference.MustNewName("refs/heads/main")
		refs.putDirect(mainBr, commit.ID())
		refs.putSymbolic(reference.MustNewName("HEAD"), mainBr)

		idx := index.New(object.SHA1)
		if err := idx.Set(index.Entry{
			Path:  "a.txt",
			Mode:  object.ModeRegular,
			ID:    bA.ID(),
			Stage: index.StageMerged,
		}); err != nil {
			t.Fatal(err)
		}
		idxStore := newMemIdxStore(object.SHA1, idx, true)

		var ws worktree.Workspace
		var treeWS *worktree.TreeWorkspace
		if withWorkspace {
			var wsErr error
			treeWS, wsErr = worktree.NewTreeWorkspace(object.SHA1, nil, objs)
			if wsErr != nil {
				t.Fatal(wsErr)
			}
			writeWS(t, treeWS, "a.txt", []byte("alpha\n"))
			ws = treeWS
		}

		wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
			ID:          "wt-check",
			Path:        "/wt-check",
			HeadRef:     reference.MustNewName("HEAD"),
			State:       state,
			Ignore:      ignore,
			Unreachable: !withWorkspace,
		})
		if err != nil {
			t.Fatal(err)
		}
		return objs, refs, treeWS, idxStore, wt, bA, commit
	}

	// 1. Clean worktree -> nil.
	{
		_, _, _, _, wt, _, _ := buildFixture(t, true, nil, nil)
		if err := worktree.CheckWouldLoseWork(ctx, wt); err != nil {
			t.Fatalf("clean worktree CheckWouldLoseWork = %v, want nil", err)
		}
	}

	// 2. Tracked file already deleted from workspace (unstaged deletion) does NOT
	// constitute uncommitted work held in the workspace (idempotent remove resume).
	{
		_, _, treeWS, _, wt, _, _ := buildFixture(t, true, nil, nil)
		if err := treeWS.Remove(ctx, "a.txt"); err != nil {
			t.Fatal(err)
		}
		if err := worktree.CheckWouldLoseWork(ctx, wt); err != nil {
			t.Fatalf("deleted tracked file CheckWouldLoseWork = %v, want nil", err)
		}
	}

	// 3. Modified tracked file -> ErrWouldLoseWork (HasStagedChanges: false).
	{
		_, _, treeWS, _, wt, _, _ := buildFixture(t, true, nil, nil)
		writeWS(t, treeWS, "a.txt", []byte("modified\n"))
		var loseErr *worktree.WouldLoseWorkError
		err := worktree.CheckWouldLoseWork(ctx, wt)
		if !errors.Is(err, worktree.ErrWouldLoseWork) || !errors.As(err, &loseErr) {
			t.Fatalf("modified file = %v, want *WouldLoseWorkError", err)
		}
		if loseErr.HasStagedChanges || !slices.Equal(loseErr.Paths, []string{"a.txt"}) {
			t.Fatalf("unexpected WouldLoseWorkError: %+v", loseErr)
		}
	}

	// 4. Untracked file and ignored file both refuse removal with ErrWouldLoseWork!
	{
		ignoreFn := worktree.IgnoreFunc(func(_ context.Context, p string, _ bool) (bool, error) {
			return strings.HasSuffix(p, ".ignored"), nil
		})
		_, _, treeWS, _, wt, _, _ := buildFixture(t, true, ignoreFn, nil)
		writeWS(t, treeWS, "build.ignored", []byte("artifact"))
		var loseErr *worktree.WouldLoseWorkError
		err := worktree.CheckWouldLoseWork(ctx, wt)
		if !errors.Is(err, worktree.ErrWouldLoseWork) || !errors.As(err, &loseErr) || !slices.Contains(loseErr.Paths, "build.ignored") {
			t.Fatalf("ignored file = %v (%+v), want ErrWouldLoseWork naming build.ignored", err, loseErr)
		}
	}

	// 5. IntentToAdd entry -> ErrWouldLoseWork with HasStagedChanges: true.
	{
		_, _, treeWS, idxStore, wt, bA, _ := buildFixture(t, true, nil, nil)
		writeWS(t, treeWS, "new.txt", []byte("intent"))
		next := index.New(object.SHA1)
		_ = next.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: bA.ID(), Stage: index.StageMerged})
		emptyBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(nil))
		_ = next.Set(index.Entry{
			Path:  "new.txt",
			Mode:  object.ModeRegular,
			ID:    emptyBlob.ID(),
			Stage: index.StageMerged,
			Flags: index.Flags{IntentToAdd: true},
		})
		snap, _ := idxStore.ReadIndex(ctx)
		if _, err := idxStore.ReplaceIndex(ctx, snap, next); err != nil {
			t.Fatal(err)
		}
		var loseErr *worktree.WouldLoseWorkError
		err := worktree.CheckWouldLoseWork(ctx, wt)
		if !errors.Is(err, worktree.ErrWouldLoseWork) || !errors.As(err, &loseErr) || !loseErr.HasStagedChanges || !slices.Contains(loseErr.Paths, "new.txt") {
			t.Fatalf("IntentToAdd = %v (%+v), want HasStagedChanges with new.txt", err, loseErr)
		}
	}

	// 6. Active operation -> ErrWouldLoseWork with Operation populated.
	{
		opState := worktree.NewMemStateSource(worktree.OperationSummary{
			Kinds: []worktree.OperationKind{"rebase"},
		})
		_, _, _, _, wt, _, _ := buildFixture(t, true, nil, opState)
		var loseErr *worktree.WouldLoseWorkError
		err := worktree.CheckWouldLoseWork(ctx, wt)
		if !errors.Is(err, worktree.ErrWouldLoseWork) || !errors.As(err, &loseErr) || loseErr.Operation != "rebase" {
			t.Fatalf("active operation = %v (%+v), want Operation=rebase", err, loseErr)
		}
	}

	// 7. Unavailable workspace: clean index matching HEAD succeeds; staged diff,
	// unmerged stage, IntentToAdd, or head deletion fails with ErrWouldLoseWork.
	{
		objs, _, _, idxStore, wt, bA, _ := buildFixture(t, false, nil, nil)
		if err := worktree.CheckWouldLoseWork(ctx, wt); err != nil {
			t.Fatalf("clean unavailable workspace = %v, want nil", err)
		}

		emptyIdx := index.New(object.SHA1)
		snap, _ := idxStore.ReadIndex(ctx)
		if _, err := idxStore.ReplaceIndex(ctx, snap, emptyIdx); err != nil {
			t.Fatal(err)
		}
		var loseErr *worktree.WouldLoseWorkError
		err := worktree.CheckWouldLoseWork(ctx, wt)
		if !errors.Is(err, worktree.ErrWouldLoseWork) || !errors.As(err, &loseErr) || !loseErr.HasStagedChanges || !slices.Equal(loseErr.Paths, []string{"a.txt"}) {
			t.Fatalf("staged deletion in unavailable workspace = %v (%+v)", err, loseErr)
		}

		bB, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("beta\n"))
		_ = objs.Persist(ctx, bB)
		conflictIdx, err := index.NewFromOrderedEntries(object.SHA1, 2, []index.Entry{
			{Path: "a.txt", Mode: object.ModeRegular, ID: bA.ID(), Stage: index.StageOurs},
			{Path: "a.txt", Mode: object.ModeRegular, ID: bB.ID(), Stage: index.StageTheirs},
		}, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, _ = idxStore.ReadIndex(ctx)
		if _, err := idxStore.ReplaceIndex(ctx, snap, conflictIdx); err != nil {
			t.Fatal(err)
		}
		loseErr = nil
		err = worktree.CheckWouldLoseWork(ctx, wt)
		if !errors.Is(err, worktree.ErrWouldLoseWork) || !errors.As(err, &loseErr) || !loseErr.HasStagedChanges || !slices.Equal(loseErr.Paths, []string{"a.txt"}) {
			t.Fatalf("conflict in unavailable workspace = %v (%+v)", err, loseErr)
		}
	}
}
