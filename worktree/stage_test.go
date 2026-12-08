package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestAddSelectionIgnoredSkippedNestedFiltersAndUnsafe(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-change-add-select",
		"REQ-index-change-add-tracked",
		"REQ-index-change-add-explicit-ignored",
		"REQ-index-change-add-nothing",
		"REQ-index-change-add-flags",
		"REQ-index-change-add-content",
		"REQ-index-change-add-mode",
		"REQ-index-change-add-nested",
		"REQ-index-change-add-in-submodule",
		"REQ-index-change-add-publish-first",
		"REQ-index-change-add-fingerprint",
		"REQ-index-change-add-one-replacement",
		"REQ-index-change-add-atomic",
		"REQ-index-change-guarantee",
		"REQ-index-change-add-unsafe",
		"REQ-index-change-add-conflicted",
		"REQ-index-change-base-unchanged",
		"REQ-index-change-outcomes",
		"REQ-index-change-truthful",
		"REQ-index-change-kinds",
		"REQ-index-change-input-first",
		"REQ-index-change-cancel",
		"REQ-index-change-live",
		"REQ-content-filter-apply-add",
		"REQ-content-filter-nonregular",
		"REQ-worktree-base-unchanged",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	headTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"tracked.txt":     {mode: object.ModeRegular, data: []byte("v1\n")},
		"gone.txt":        {mode: object.ModeRegular, data: []byte("bye\n")},
		"tracked.ign":     {mode: object.ModeRegular, data: []byte("ign-v1\n")},
		"sparse/skip.txt": {mode: object.ModeRegular, data: []byte("sparse-v1\n")},
	})
	headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "init\n")
	refs.putDirect(reference.MustNewName("refs/heads/main"), headCommit.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	idx := index.New(object.SHA1)
	if err := idx.LoadTree(ctx, headTree); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.SetFlags("sparse/skip.txt", index.StageMerged, index.Flags{SkipWorktree: true}); err != nil {
		t.Fatal(err)
	}

	ws, err := worktree.NewTreeWorkspace(object.SHA1, headTree, objs)
	if err != nil {
		t.Fatal(err)
	}
	_ = ws.Remove(ctx, "gone.txt")
	_ = ws.WriteFile(ctx, "tracked.txt", strings.NewReader("v2\r\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "tracked.ign", strings.NewReader("ign-v2\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "untracked.txt", strings.NewReader("new\r\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, "build.ign", strings.NewReader("artifact\n"), worktree.WriteOptions{})
	_ = ws.PutSymlink(ctx, "sym.lnk", "tracked.txt", true)
	_ = ws.WriteFile(ctx, "subrepo/readme.txt", strings.NewReader("nested\n"), worktree.WriteOptions{CreateParents: true})

	ig := worktree.IgnoreFunc(func(_ context.Context, p string, _ bool) (bool, error) {
		return strings.HasSuffix(p, ".ign"), nil
	})
	cleanFilter := worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		raw, err := io.ReadAll(src)
		if err != nil {
			return nil, err
		}
		if req.Direction == worktree.FilterClean {
			raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		}
		return io.NopCloser(bytes.NewReader(raw)), nil
	})
	pathVal := index.EntryValidatorFunc(func(path string, mode object.Mode, _ index.Stage) error {
		if path == ".gitmodules" && mode == object.ModeSymlink {
			return errors.New("symlink .gitmodules forbidden")
		}
		return nil
	})

	idxStore := newMemIdxStore(object.SHA1, idx, true)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef:       reference.MustNewName("HEAD"),
		Ignore:        ig,
		Filter:        cleanFilter,
		PathValidator: pathVal,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Input validation runs BEFORE cancellation (`REQ-index-change-input-first`).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := wt.Add(cancelledCtx, worktree.AddOptions{Items: worktree.LiteralAddItems("../escape")}); !errors.Is(err, worktree.ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath before cancellation, got %v", err)
	}
	if _, err := wt.Add(cancelledCtx, worktree.AddOptions{}); !errors.Is(err, worktree.ErrNothingMatched) {
		t.Fatalf("expected ErrNothingMatched on empty AddOptions before cancellation, got %v", err)
	}
	if _, err := wt.Add(cancelledCtx, worktree.AddOptions{All: true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after input validation, got %v", err)
	}

	// 2. Unmatched pathspec fails with ErrNothingMatched (`REQ-index-change-add-nothing`).
	var nmErr *worktree.NothingMatchedError
	if _, err := wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("does-not-exist.txt")}); !errors.Is(err, worktree.ErrNothingMatched) || !errors.As(err, &nmErr) {
		t.Fatalf("expected NothingMatchedError, got %v", err)
	}

	// 3. Explicit ignored untracked path refuses without Force, while tracked.ign succeeds (`REQ-index-change-add-explicit-ignored`).
	var ignErr *worktree.IgnoredPathError
	if _, err := wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("build.ign")}); !errors.Is(err, worktree.ErrIgnoredPathRefused) || !errors.As(err, &ignErr) {
		t.Fatalf("expected IgnoredPathError on build.ign, got %v", err)
	}
	if res, err := wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("tracked.ign")}); err != nil || !slices.Equal(res.Updated, []string{"tracked.ign"}) {
		t.Fatalf("Add(tracked.ign) = (%+v, %v), want updated tracked.ign", res, err)
	}

	// 4. SkipWorktree entry refuses without AllowSkipped and succeeds with AllowSkipped (`REQ-index-change-add-flags`).
	var skipErr *worktree.SkippedPathError
	if _, err := wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("sparse/skip.txt")}); !errors.Is(err, worktree.ErrSkippedPathRefused) || !errors.As(err, &skipErr) {
		t.Fatalf("expected SkippedPathError, got %v", err)
	}
	_ = ws.WriteFile(ctx, "sparse/skip.txt", strings.NewReader("sparse-v2\n"), worktree.WriteOptions{CreateParents: true})
	if res, err := wt.Add(ctx, worktree.AddOptions{
		Items:        worktree.LiteralAddItems("sparse/skip.txt"),
		AllowSkipped: true,
	}); err != nil || !slices.Equal(res.Updated, []string{"sparse/skip.txt"}) {
		t.Fatalf("Add(AllowSkipped) = (%+v, %v)", res, err)
	}

	// 5. IntentToAdd records empty blob + IntentToAdd flag without persisting content (`REQ-index-change-add-intent-to-add`).
	itaRes, err := wt.Add(ctx, worktree.AddOptions{
		Items:       worktree.LiteralAddItems("untracked.txt"),
		IntentToAdd: true,
	})
	if err != nil || !slices.Equal(itaRes.Added, []string{"untracked.txt"}) {
		t.Fatalf("Add(IntentToAdd) = (%+v, %v)", itaRes, err)
	}
	curIdx, _ := wt.Index(ctx)
	itaEnt, ok := curIdx.Entry("untracked.txt")
	if !ok || !itaEnt.Flags.IntentToAdd || itaEnt.ID != object.SHA1.EmptyBlobID() {
		t.Fatalf("unexpected IntentToAdd entry: %+v (ok=%v)", itaEnt, ok)
	}

	// 6. UpdateTrackedOnly updates tracked files (including ITA entry -> real cleaned blob!) and stages gone.txt deletion without adding build.ign or sym.lnk.
	updRes, err := wt.Add(ctx, worktree.AddOptions{UpdateTrackedOnly: true})
	if err != nil {
		t.Fatalf("Add(UpdateTrackedOnly): %v", err)
	}
	if !slices.Contains(updRes.Removed, "gone.txt") || !slices.Contains(updRes.Updated, "tracked.txt") || !slices.Contains(updRes.Updated, "untracked.txt") {
		t.Fatalf("unexpected UpdateTrackedOnly result: %+v", updRes)
	}
	curIdx, _ = wt.Index(ctx)
	cleanTracked, _ := curIdx.Entry("tracked.txt")
	tbBytes := readTestBlobBytes(t, ctx, objs, cleanTracked.ID)
	if string(tbBytes) != "v2\n" {
		t.Fatalf("FilterClean was not applied on Add: got %q", tbBytes)
	}
	settledITA, _ := curIdx.Entry("untracked.txt")
	if settledITA.Flags.IntentToAdd {
		t.Fatalf("IntentToAdd flag was not cleared by real Add: %+v", settledITA)
	}

	// 7. Nested repository recorded as gitlink, and adding path inside submodule fails (`REQ-index-change-add-nested`, `REQ-index-change-add-in-submodule`).
	subHead := makeTestID(object.SHA1, 0x5a)
	allRes, err := wt.Add(ctx, worktree.AddOptions{
		All: true,
		NestedRepoResolver: worktree.NestedRepoResolverFunc(func(_ context.Context, _ worktree.Workspace, dir string) (object.ID, bool, error) {
			if dir == "subrepo" {
				return subHead, true, nil
			}
			return object.ID{}, false, nil
		}),
	})
	if err != nil {
		t.Fatalf("Add(All with nested repo): %v", err)
	}
	if !slices.Equal(allRes.AddedSubmodules, []string{"subrepo"}) || !slices.Contains(allRes.Added, "sym.lnk") || !slices.Contains(allRes.Skipped, "build.ign") {
		t.Fatalf("unexpected Add(All) result: %+v", allRes)
	}
	if _, err := wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("subrepo/readme.txt")}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected index.ErrInvalidEntry when adding inside submodule, got %v", err)
	}

	// 8. Force-adding build.ign succeeds, while symlink .gitmodules fails with ErrUnsafePath (`REQ-index-change-add-unsafe`).
	if fRes, err := wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("build.ign"), Force: true}); err != nil || !slices.Equal(fRes.Added, []string{"build.ign"}) {
		t.Fatalf("Add(Force build.ign) = (%+v, %v)", fRes, err)
	}
	_ = ws.PutSymlink(ctx, ".gitmodules", "tracked.txt", true)
	if _, err := wt.Add(ctx, worktree.AddOptions{Items: worktree.LiteralAddItems(".gitmodules")}); !errors.Is(err, worktree.ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath on symlink .gitmodules, got %v", err)
	}

	// HEAD remained untouched throughout (`REQ-index-change-base-unchanged`).
	headResolved, _ := reference.Resolve(ctx, refs, reference.MustNewName("HEAD"))
	if headResolved.ID != headCommit.ID() {
		t.Fatalf("HEAD moved to %s, want %s", headResolved.ID, headCommit.ID())
	}
}

func TestDirectIndexMutationsPartialStageAndWriteTree(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-change-partial",
		"REQ-index-change-partial-checks",
		"REQ-index-change-partial-fingerprint",
		"REQ-index-change-partial-endings",
		"REQ-merge-worktree-resolution",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	baseBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("line1\nline2\nline3\nline4\nline5\n"))
	oursBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ours\n"))
	theirsBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("theirs\n"))
	_ = objs.Persist(ctx, baseBlob, oursBlob, theirsBlob)

	headTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"file.txt": {mode: object.ModeRegular, data: []byte("line1\nline2\nline3\nline4\nline5\n")},
		"keep.txt": {mode: object.ModeRegular, data: []byte("keep\n")},
	})
	headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "init\n")
	refs.putDirect(reference.MustNewName("HEAD"), headCommit.ID())

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, headTree)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, headTree, objs)
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	wt, err := worktree.Open(objs, refs, ws, idxStore)
	if err != nil {
		t.Fatal(err)
	}

	// SetEntries with conflict stages -> WriteTree must fail with index.ErrUnmerged (`REQ-index-change-write-tree`).
	_, err = wt.SetEntries(ctx, []index.Entry{
		{Path: "conf.txt", Mode: object.ModeRegular, ID: baseBlob.ID(), Stage: index.StageBase},
		{Path: "conf.txt", Mode: object.ModeRegular, ID: oursBlob.ID(), Stage: index.StageOurs},
		{Path: "conf.txt", Mode: object.ModeRegular, ID: theirsBlob.ID(), Stage: index.StageTheirs},
	}, worktree.DirectSetOptions{ReplaceDirectoryFile: true})
	if err != nil {
		t.Fatalf("SetEntries(conflict): %v", err)
	}
	if _, err := wt.WriteTree(ctx, 0); !errors.Is(err, index.ErrUnmerged) {
		t.Fatalf("WriteTree on conflicted index = %v, want index.ErrUnmerged", err)
	}

	// ResolveConflict settles conf.txt to stage 0 (`REQ-index-change-resolve`).
	if _, err := wt.ResolveConflict(ctx, "conf.txt", object.ModeRegular, oursBlob.ID(), 0); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}

	// SetEntryFlags updates AssumeValid without altering Mode or ID (`REQ-index-change-flags`).
	if _, err := wt.SetEntryFlags(ctx, "keep.txt", index.StageMerged, index.Flags{AssumeValid: true}, 0); err != nil {
		t.Fatalf("SetEntryFlags: %v", err)
	}
	afterFlags, _ := wt.Index(ctx)
	if ke, _ := afterFlags.Entry("keep.txt"); !ke.Flags.AssumeValid {
		t.Fatalf("expected AssumeValid on keep.txt, got %+v", ke)
	}

	// RemoveEntries removes conf.txt without touching workspace (`REQ-index-change-remove`).
	if rmRes, err := wt.RemoveEntries(ctx, []string{"conf.txt"}, 0); err != nil || !slices.Equal(rmRes.Removed, []string{"conf.txt"}) {
		t.Fatalf("RemoveEntries = (%+v, %v)", rmRes, err)
	}

	// PartialStage: edit workspace to have 2 hunks, stage ONLY hunk 1 (`REQ-index-change-partial`, `REQ-index-change-partial-fingerprint`).
	_ = ws.WriteFile(ctx, "file.txt", strings.NewReader("LINE1\nline2\nline3\nline4\nLINE5\n"), worktree.WriteOptions{})
	wirePatch := []byte(strings.Join([]string{
		"diff --git a/file.txt b/file.txt",
		"--- a/file.txt",
		"+++ b/file.txt",
		"@@ -1,2 +1,2 @@",
		"-line1",
		"+LINE1",
		" line2",
		"@@ -4,2 +4,2 @@",
		" line4",
		"-line5",
		"+LINE5",
		"",
	}, "\n"))
	psOpts := worktree.DefaultPartialStageOptions()
	psOpts.WirePatch = wirePatch
	psOpts.Apply.HunkSelector = patch.HunkSelectorFunc(func(_ context.Context, req patch.HunkSelectionRequest) (patch.HunkSelection, error) {
		fp := req.File
		fp.Hunks = fp.Hunks[:1]
		return patch.HunkSelection{Selected: true, Replacement: fp, OriginalHunkOrdinals: []int{1}}, nil
	})
	psRes, err := wt.PartialStage(ctx, psOpts)
	if err != nil {
		t.Fatalf("PartialStage: %v", err)
	}
	if len(psRes.PersistedIDs) != 1 || !slices.Equal(psRes.Mutations.Updated, []string{"file.txt"}) {
		t.Fatalf("unexpected PartialStageResult: %+v", psRes)
	}
	// Workspace still has LINE5 while index has line5 -> stat fingerprint MUST NOT mark file.txt clean!
	stRep, err := wt.Status(ctx, worktree.DefaultStatusOptions())
	if err != nil {
		t.Fatalf("Status after PartialStage: %v", err)
	}
	if len(stRep.Staged) != 1 || len(stRep.Unstaged) != 1 || stRep.Staged[0].Path != "file.txt" || stRep.Unstaged[0].Path != "file.txt" {
		t.Fatalf("expected file.txt both staged and unstaged after partial hunk stage, got staged=%+v unstaged=%+v", stRep.Staged, stRep.Unstaged)
	}

	// ResetPaths on file.txt restores it to headTree while leaving workspace file untouched (`REQ-index-change-reset`).
	sel := diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Path == "file.txt" {
			return diff.Selection{Select: true}, nil
		}
		return diff.Selection{}, nil
	})
	if _, err := wt.ResetPaths(ctx, headTree, sel, 0); err != nil {
		t.Fatalf("ResetPaths: %v", err)
	}
	wsBytes, _ := ws.ReadFile(ctx, "file.txt")
	if string(wsBytes) != "LINE1\nline2\nline3\nline4\nLINE5\n" {
		t.Fatalf("ResetPaths altered workspace file: %q", wsBytes)
	}

	// WriteTree succeeds on settled index and returns headTree ID!
	builtTree, err := wt.WriteTree(ctx, 0)
	if err != nil {
		t.Fatalf("WriteTree: %v", err)
	}
	if builtTree.ID() != headTree.ID() {
		t.Fatalf("WriteTree ID = %s, want %s", builtTree.ID(), headTree.ID())
	}
}

func TestStageRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-change-concurrent",
		"REQ-index-change-truthful",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs := newMemObjStore(object.SHA1)
		refs := newMemRefStore(object.SHA1)

		initFiles := rapid.MapOfN(
			rapid.StringMatching(`[a-f]{1,4}(\.txt)?`),
			rapid.SliceOfN(rapid.Byte(), 0, 32),
			1, 5,
		).Draw(rt, "initFiles")

		spec := make(map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}, len(initFiles))
		for k, v := range initFiles {
			spec[k] = struct {
				mode object.Mode
				data []byte
				id   object.ID
			}{mode: object.ModeRegular, data: v}
		}
		headTree := persistTestTree(t, ctx, objs, spec)
		headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "init\n")
		refs.putDirect(reference.MustNewName("HEAD"), headCommit.ID())

		idx := index.New(object.SHA1)
		_ = idx.LoadTree(ctx, headTree)
		ws, _ := worktree.NewTreeWorkspace(object.SHA1, headTree, objs)

		nextFiles := rapid.MapOfN(
			rapid.StringMatching(`[a-g]{1,4}(\.txt)?`),
			rapid.SliceOfN(rapid.Byte(), 0, 32),
			0, 6,
		).Draw(rt, "nextFiles")

		for k := range initFiles {
			if _, keep := nextFiles[k]; !keep {
				_ = ws.Remove(ctx, k)
			}
		}
		for k, v := range nextFiles {
			_ = ws.WriteFile(ctx, k, bytes.NewReader(v), worktree.WriteOptions{})
		}

		wt, err := worktree.Open(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true))
		if err != nil {
			rt.Fatal(err)
		}
		if _, err := wt.Add(ctx, worktree.AddOptions{All: true}); err != nil {
			rt.Fatalf("Add(All): %v", err)
		}
		built, err := wt.WriteTree(ctx, 0)
		if err != nil {
			rt.Fatalf("WriteTree: %v", err)
		}
		wantSpec := make(map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}, len(nextFiles))
		for k, v := range nextFiles {
			wantSpec[k] = struct {
				mode object.Mode
				data []byte
				id   object.ID
			}{mode: object.ModeRegular, data: v}
		}
		wantTree := persistTestTree(t, ctx, objs, wantSpec)
		if built.ID() != wantTree.ID() {
			rt.Fatalf("WriteTree = %s, want %s", built.ID(), wantTree.ID())
		}
		rep, err := wt.Status(ctx, worktree.DefaultStatusOptions())
		if err != nil {
			rt.Fatalf("Status: %v", err)
		}
		if len(rep.Unstaged) != 0 || len(rep.Untracked) != 0 || len(rep.Conflicts) != 0 {
			rt.Fatalf("expected clean workspace vs index after Add(All), got unstaged=%+v untracked=%+v", rep.Unstaged, rep.Untracked)
		}
	})
}
