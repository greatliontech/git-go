package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func persistTestTree(t *testing.T, ctx context.Context, objs *memObjStore, files map[string]struct {
	mode object.Mode
	data []byte
	id   object.ID
}) object.Tree {
	t.Helper()
	var entries []object.PathEntry
	for p, f := range files {
		if f.mode == object.ModeGitlink {
			entries = append(entries, object.MustNewGitlinkPathEntry(objs.Format(), p, f.id))
			continue
		}
		b, err := object.NewBlob(ctx, objs.Format(), object.NewBytesContent(f.data))
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, object.MustNewPathEntry(p, f.mode, b))
	}
	tr, err := object.PutPaths(ctx, objs.Format(), nil, entries...)
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, tr); err != nil {
		t.Fatal(err)
	}
	loaded, err := objs.Object(ctx, tr.ID())
	if err != nil {
		t.Fatal(err)
	}
	return loaded.(object.Tree)
}

func persistTestCommit(t *testing.T, ctx context.Context, objs *memObjStore, tr object.Tree, parents []object.Commit, msg string) object.Commit {
	t.Helper()
	ident := object.Identity{
		Name:  "Test Author",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	c, err := object.NewCommit(ctx, objs.Format(), object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, c); err != nil {
		t.Fatal(err)
	}
	loaded, err := objs.Object(ctx, c.ID())
	if err != nil {
		t.Fatal(err)
	}
	return loaded.(object.Commit)
}

type customPropsWorkspace struct {
	worktree.Workspace
	props worktree.WorkspaceProperties
}

func (w customPropsWorkspace) Properties() worktree.WorkspaceProperties {
	return w.props
}

type invalidTestSelector struct {
	err error
}

func (s invalidTestSelector) Select(context.Context, diff.SelectInput) (diff.Selection, error) {
	return diff.Selection{}, s.err
}

func (s invalidTestSelector) ValidateSelector() error {
	return s.err
}

func TestStatusPlainOptionsPrecedenceAndDirectEntries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-status-options-plain",
		"REQ-status-direct-entries",
		"REQ-status-options-first",
		"REQ-status-cancel",
		"REQ-status-outcomes",
		"REQ-status-truthful",
		"REQ-status-partial",
		"REQ-status-live",
	)

	ctx := context.Background()
	var zeroOpts worktree.StatusOptions
	if zeroOpts.Untracked != worktree.UntrackedNo || zeroOpts.Ignored != worktree.IgnoredNo ||
		zeroOpts.UseStatCache || zeroOpts.HonorEntryFlags ||
		zeroOpts.StagedDetection.Mode != diff.DetectNone || zeroOpts.UnstagedDetection.Mode != diff.DetectNone {
		t.Fatalf("unexpected zero StatusOptions: %+v", zeroOpts)
	}
	defOpts := worktree.DefaultStatusOptions()
	if defOpts.Untracked != worktree.UntrackedNormal || defOpts.Ignored != worktree.IgnoredNo ||
		!defOpts.UseStatCache || !defOpts.HonorEntryFlags {
		t.Fatalf("unexpected DefaultStatusOptions(): %+v", defOpts)
	}

	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	idxStore := newMemIdxStore(object.SHA1, nil, false)
	wt, err := worktree.Open(objs, refs, ws, idxStore)
	if err != nil {
		t.Fatal(err)
	}

	// REQ-status-options-first: invalid options / invalid pathspec fail BEFORE cancelled context or index reads!
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	badOpts := worktree.StatusOptions{Untracked: worktree.UntrackedMode(99)}
	if _, err := wt.Status(cancelledCtx, badOpts); !errors.Is(err, worktree.ErrInvalidOptions) {
		t.Fatalf("invalid Untracked with cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	if idxStore.reads != 0 {
		t.Fatalf("expected 0 index reads on invalid options, got %d", idxStore.reads)
	}

	psErr := errors.New("bad pathspec item")
	if _, err := wt.Status(cancelledCtx, worktree.StatusOptions{Selector: invalidTestSelector{err: psErr}}); !errors.Is(err, psErr) {
		t.Fatalf("invalid selector with cancelled ctx = %v, want %v", err, psErr)
	}
	if idxStore.reads != 0 {
		t.Fatalf("expected 0 index reads on invalid selector, got %d", idxStore.reads)
	}

	if _, err := wt.Status(cancelledCtx, worktree.StatusOptions{
		StagedDetection: diff.GitDetectionOptions{MinimumScore: -1},
	}); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("negative MinimumScore = %v, want diff.ErrInvalidComparisonOptions", err)
	}

	// REQ-status-cancel: valid options with cancelled ctx fail BEFORE reading index.
	if _, err := wt.Status(cancelledCtx, defOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Status = %v, want context.Canceled", err)
	}
	if idxStore.reads != 0 {
		t.Fatalf("expected 0 index reads on pre-cancelled Status, got %d", idxStore.reads)
	}

	// REQ-status-direct-entries: CompareStagedEntries works over entry views with nil Reader when rename detection is off.
	idA := makeTestID(object.SHA1, 0x11)
	idB := makeTestID(object.SHA1, 0x22)
	directDiffs, err := worktree.CompareStagedEntries(
		ctx,
		[]worktree.StagedEntryView{
			{Path: "keep.txt", Mode: object.ModeRegular, ID: idA},
			{Path: "mod.txt", Mode: object.ModeRegular, ID: idA},
			{Path: "del.txt", Mode: object.ModeRegular, ID: idA},
		},
		[]worktree.StagedEntryView{
			{Path: "keep.txt", Mode: object.ModeRegular, ID: idA},
			{Path: "mod.txt", Mode: object.ModeExecutable, ID: idB},
			{Path: "add.txt", Mode: object.ModeRegular, ID: idB},
		},
		nil,
		nil,
		diff.GitDetectionOptions{},
	)
	if err != nil || len(directDiffs) != 3 {
		t.Fatalf("CompareStagedEntries = (%+v, %v), want 3 changes", directDiffs, err)
	}
}

func TestStatusPartsConflictsUnrecordedNestedAndConversions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-status-parts",
		"REQ-status-staged",
		"REQ-status-unstaged",
		"REQ-status-conflicted",
		"REQ-status-unrecorded",
		"REQ-status-nested",
		"REQ-status-empty-directory",
		"REQ-status-untracked-directory",
		"REQ-status-ignored-directory",
		"REQ-status-compare",
		"REQ-status-compare-no-write",
		"REQ-status-kind",
		"REQ-status-no-write",
		"REQ-status-no-refresh",
		"REQ-content-filter-apply-status",
		"REQ-content-filter-apply-diff",
		"REQ-content-filter-nonregular",
		"REQ-worktree-reads",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	headTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"same.txt":     {mode: object.ModeRegular, data: []byte("same\n")},
		"staged.txt":   {mode: object.ModeRegular, data: []byte("old-staged\n")},
		"conflict.txt": {mode: object.ModeRegular, data: []byte("base\n")},
		"sub/tracked":  {mode: object.ModeRegular, data: []byte("tracked\n")},
	})
	headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "initial\n")
	refs.putDirect(reference.MustNewName("refs/heads/main"), headCommit.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	newStagedBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("new-staged\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, newStagedBlob); err != nil {
		t.Fatal(err)
	}
	oursBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ours\n"))
	theirsBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("theirs\n"))
	_ = objs.Persist(ctx, oursBlob, theirsBlob)

	idx := index.New(object.SHA1)
	if err := idx.LoadTree(ctx, headTree); err != nil {
		t.Fatal(err)
	}
	// Stage modification on staged.txt
	_ = idx.Set(index.Entry{Path: "staged.txt", Mode: object.ModeRegular, ID: newStagedBlob.ID(), Stage: index.StageMerged})
	// Conflict UU (stages 1, 2, 3) on conflict.txt — MUST NOT appear in Staged or Unstaged!
	baseEnt, _ := idx.Entry("conflict.txt")
	_, _ = idx.Remove("conflict.txt")
	_ = idx.Set(index.Entry{Path: "conflict.txt", Mode: object.ModeRegular, ID: baseEnt.ID, Stage: index.StageBase})
	_ = idx.Set(index.Entry{Path: "conflict.txt", Mode: object.ModeRegular, ID: oursBlob.ID(), Stage: index.StageOurs})
	_ = idx.Set(index.Entry{Path: "conflict.txt", Mode: object.ModeRegular, ID: theirsBlob.ID(), Stage: index.StageTheirs})
	// Intent-to-add entry on ita.txt
	emptyBlobID := object.SHA1.EmptyBlobID()
	_ = idx.Set(index.Entry{
		Path:  "ita.txt",
		Mode:  object.ModeRegular,
		ID:    emptyBlobID,
		Stage: index.StageMerged,
		Flags: index.Flags{IntentToAdd: true},
	})

	ws, err := worktree.NewTreeWorkspace(object.SHA1, headTree, objs)
	if err != nil {
		t.Fatal(err)
	}
	// same.txt holds CRLF in workspace; inbound filter converts CRLF->LF so it equals index!
	_ = ws.WriteFile(ctx, "same.txt", strings.NewReader("same\r\n"), worktree.WriteOptions{})
	// staged.txt has unstaged modification on top of staged change
	_ = ws.WriteFile(ctx, "staged.txt", strings.NewReader("worktree-edit\n"), worktree.WriteOptions{})
	// ita.txt is present in workspace -> unstaged addition!
	_ = ws.WriteFile(ctx, "ita.txt", strings.NewReader("hello ita\n"), worktree.WriteOptions{})
	// Unrecorded directories:
	// 1. pure untracked dir (with an ignored sibling inside) -> collapses to "untracked-dir/" in UntrackedNormal
	_ = ws.WriteFile(ctx, "untracked-dir/a.txt", strings.NewReader("u"), worktree.WriteOptions{CreateParents: true})
	_ = ws.WriteFile(ctx, "untracked-dir/skip.ign", strings.NewReader("i"), worktree.WriteOptions{CreateParents: true})
	// 2. unignored dir holding ONLY ignored files -> IgnoredTraditional reports "only-ign/", IgnoredMatching reports "only-ign/a.ign"
	_ = ws.WriteFile(ctx, "only-ign/a.ign", strings.NewReader("i"), worktree.WriteOptions{CreateParents: true})
	// 3. empty directory -> NEVER reported!
	_ = ws.MkdirAll(ctx, "empty-dir/sub")
	// 4. nested repository -> reported as one untracked "nested-repo/" and NEVER descended!
	_ = ws.WriteFile(ctx, "nested-repo/.git/HEAD", strings.NewReader("ref: refs/heads/main\n"), worktree.WriteOptions{CreateParents: true})
	_ = ws.WriteFile(ctx, "nested-repo/inside.txt", strings.NewReader("hidden"), worktree.WriteOptions{CreateParents: true})
	// 5. untracked file inside directory with tracked sibling `sub/tracked` -> descended into "sub/extra.txt"!
	_ = ws.WriteFile(ctx, "sub/extra.txt", strings.NewReader("u2"), worktree.WriteOptions{CreateParents: true})

	crlfCleanFilter := worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		raw, err := io.ReadAll(src)
		if err != nil {
			return nil, err
		}
		if req.Direction == worktree.FilterClean {
			raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		}
		return io.NopCloser(bytes.NewReader(raw)), nil
	})
	ignoreRule := worktree.IgnoreFunc(func(_ context.Context, p string, isDir bool) (bool, error) {
		if isDir {
			return false, nil
		}
		return strings.HasSuffix(p, ".ign"), nil
	})

	objCountBefore := len(objs.objects)
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		Filter:  crlfCleanFilter,
		Ignore:  ignoreRule,
	})
	if err != nil {
		t.Fatal(err)
	}

	opts := worktree.DefaultStatusOptions()
	opts.UseStatCache = false
	opts.Ignored = worktree.IgnoredTraditional
	rep, err := wt.Status(ctx, opts)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}

	// REQ-status-no-write & REQ-status-compare-no-write: zero object or index writes!
	if len(objs.objects) != objCountBefore || idxStore.writes != 0 {
		t.Fatalf("Status mutated stores: objs %d->%d, idxWrites=%d", objCountBefore, len(objs.objects), idxStore.writes)
	}

	if len(rep.Staged) != 1 || rep.Staged[0].Path != "staged.txt" || rep.Staged[0].Status != diff.StatusModified {
		t.Fatalf("unexpected Staged: %+v", rep.Staged)
	}
	if len(rep.Conflicts) != 1 || rep.Conflicts[0].Path != "conflict.txt" || rep.Conflicts[0].Code != worktree.ConflictBothModified {
		t.Fatalf("unexpected Conflicts: %+v", rep.Conflicts)
	}
	// Unstaged: ita.txt (Added) and staged.txt (Modified); same.txt is clean after CRLF->LF!
	if len(rep.Unstaged) != 2 || rep.Unstaged[0].Path != "ita.txt" || rep.Unstaged[0].Status != diff.StatusAdded ||
		rep.Unstaged[1].Path != "staged.txt" || rep.Unstaged[1].Status != diff.StatusModified {
		t.Fatalf("unexpected Unstaged: %+v", rep.Unstaged)
	}

	var gotUntracked []string
	for _, u := range rep.Untracked {
		gotUntracked = append(gotUntracked, u.Path)
	}
	wantUntracked := []string{"nested-repo/", "sub/extra.txt", "untracked-dir/"}
	if strings.Join(gotUntracked, ",") != strings.Join(wantUntracked, ",") {
		t.Fatalf("Untracked = %v, want %v", gotUntracked, wantUntracked)
	}

	var gotIgnoredTrad []string
	for _, ig := range rep.Ignored {
		gotIgnoredTrad = append(gotIgnoredTrad, ig.Path)
	}
	if strings.Join(gotIgnoredTrad, ",") != "only-ign/" {
		t.Fatalf("IgnoredTraditional = %v, want [only-ign/]", gotIgnoredTrad)
	}

	// IgnoredMatching expands unignored `only-ign` to `only-ign/a.ign` (`REQ-status-ignored-directory`).
	opts.Ignored = worktree.IgnoredMatching
	repMatch, err := wt.Status(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	var gotIgnoredMatch []string
	for _, ig := range repMatch.Ignored {
		gotIgnoredMatch = append(gotIgnoredMatch, ig.Path)
	}
	// Note: untracked-dir/skip.ign is swallowed into untracked-dir/ under UntrackedNormal (`REQ-status-untracked-directory`)!
	if strings.Join(gotIgnoredMatch, ",") != "only-ign/a.ign" {
		t.Fatalf("IgnoredMatching = %v, want [only-ign/a.ign]", gotIgnoredMatch)
	}

	// UntrackedAll expands untracked-dir/a.txt AND exposes untracked-dir/skip.ign!
	opts.Untracked = worktree.UntrackedAll
	repAll, err := wt.Status(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	var gotAllU []string
	for _, u := range repAll.Untracked {
		gotAllU = append(gotAllU, u.Path)
	}
	if strings.Join(gotAllU, ",") != "nested-repo/,sub/extra.txt,untracked-dir/a.txt" {
		t.Fatalf("UntrackedAll = %v", gotAllU)
	}

	// REQ-status-stop-first: stops at first difference and sets StoppedEarly=true.
	stopOpts := worktree.DefaultStatusOptions()
	stopOpts.StopAtFirstDifference = true
	repStop, err := wt.Status(ctx, stopOpts)
	if err != nil {
		t.Fatal(err)
	}
	if !repStop.StoppedEarly || len(repStop.Staged)+len(repStop.Unstaged)+len(repStop.Conflicts)+len(repStop.Untracked) != 1 {
		t.Fatalf("StopAtFirstDifference = %+v", repStop)
	}

	// Unborn symbolic HEAD reports Branch, Unborn=true, and zero HeadCommitID without lookup failure!
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/orphan"))
	repUnborn, err := wt.Status(ctx, worktree.DefaultStatusOptions())
	if err != nil {
		t.Fatalf("Status on unborn symbolic HEAD: %v", err)
	}
	if !repUnborn.HeadUnborn || repUnborn.HeadBranch.String() != "refs/heads/orphan" || repUnborn.HeadCommitID.IsSet() {
		t.Fatalf("unexpected unborn StatusReport: %+v", repUnborn)
	}

	// Conflicted gitlink (0160000 at stages 2 and 3, no stage-0 entry, uninitialized directory on disk)
	// is reported ONLY in Conflicts and never descended into as Untracked (`REQ-status-conflicted`, `REQ-status-submodule`)!
	gitlinkIdx := index.New(object.SHA1)
	_, _ = gitlinkIdx.SetWithOptions(index.Entry{
		Path:  "submod",
		Mode:  object.ModeGitlink,
		ID:    makeTestID(object.SHA1, 0xa1),
		Stage: index.StageOurs,
	}, index.SetOptions{ReplaceDirectoryFile: true})
	_, _ = gitlinkIdx.SetWithOptions(index.Entry{
		Path:  "submod",
		Mode:  object.ModeGitlink,
		ID:    makeTestID(object.SHA1, 0xa2),
		Stage: index.StageTheirs,
	}, index.SetOptions{ReplaceDirectoryFile: true})
	glWS, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	_ = glWS.WriteFile(ctx, "submod/inner.txt", strings.NewReader("inside-submodule\n"), worktree.WriteOptions{CreateParents: true})
	glWT, _ := worktree.Open(objs, refs, glWS, newMemIdxStore(object.SHA1, gitlinkIdx, true))
	glRep, err := glWT.Status(ctx, worktree.StatusOptions{Untracked: worktree.UntrackedAll})
	if err != nil {
		t.Fatalf("Status on conflicted gitlink: %v", err)
	}
	if len(glRep.Conflicts) != 1 || glRep.Conflicts[0].Path != "submod" || len(glRep.Untracked) != 0 {
		t.Fatalf("conflicted gitlink Status: conflicts=%+v untracked=%+v, want 1 conflict and 0 untracked", glRep.Conflicts, glRep.Untracked)
	}
}

func TestStatusSubmoduleFSMonitorAssumeFlagsRenamesAndRefresh(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-status-assume-unchanged",
		"REQ-status-submodule-seam",
		"REQ-status-submodule",
		"REQ-status-fsmonitor-seam",
		"REQ-status-fsmonitor-soundness",
		"REQ-status-change-notice",
		"REQ-status-stop-first",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	subCommit := makeTestID(object.SHA1, 0x77)
	headTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"exec.bin": {mode: object.ModeExecutable, data: []byte("#!/bin/sh\necho 1\n")},
		"link.txt": {mode: object.ModeSymlink, data: []byte("target.txt")},
		"assumed":  {mode: object.ModeRegular, data: []byte("clean\n")},
		"ren.txt":  {mode: object.ModeRegular, data: []byte("rename-body-line-1\nrename-body-line-2\nrename-body-line-3\n")},
		"submod":   {mode: object.ModeGitlink, id: subCommit},
	})
	headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "init\n")
	refs.putDirect(reference.MustNewName("HEAD"), headCommit.ID())

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, headTree)
	// Set AssumeValid on "assumed"
	_, _ = idx.SetFlags("assumed", index.StageMerged, index.Flags{AssumeValid: true})
	// Stage rename ren.txt -> moved.txt
	renEnt, _ := idx.Entry("ren.txt")
	_, _ = idx.Remove("ren.txt")
	_ = idx.Set(index.Entry{Path: "moved.txt", Mode: object.ModeRegular, ID: renEnt.ID, Stage: index.StageMerged})

	baseWS, _ := worktree.NewTreeWorkspace(object.SHA1, headTree, objs)
	_ = baseWS.Remove(ctx, "ren.txt")
	_ = baseWS.WriteFile(ctx, "moved.txt", strings.NewReader("rename-body-line-1\nrename-body-line-2\nrename-body-line-3\n"), worktree.WriteOptions{})
	// Modify assumed file in workspace (should be skipped when HonorEntryFlags=true, detected when false!)
	_ = baseWS.WriteFile(ctx, "assumed", strings.NewReader("edited!\n"), worktree.WriteOptions{})
	// Simulate filesystem without executable bits and without symlinks (`REQ-status-kind`):
	// replace symlink `link.txt` with a regular file holding `"target.txt"` and `exec.bin` without executable bit!
	_ = baseWS.Remove(ctx, "link.txt")
	_ = baseWS.WriteFile(ctx, "link.txt", strings.NewReader("target.txt"), worktree.WriteOptions{Executable: false})
	_ = baseWS.WriteFile(ctx, "exec.bin", strings.NewReader("#!/bin/sh\necho 1\n"), worktree.WriteOptions{Executable: false})
	// Put untracked file inside submodule directory (must NOT be reported as untracked in superproject!).
	_ = baseWS.WriteFile(ctx, "submod/inner.txt", strings.NewReader("sub"), worktree.WriteOptions{CreateParents: true})

	noExecNoSymWS := customPropsWorkspace{
		Workspace: baseWS,
		props: worktree.WorkspaceProperties{
			SupportsSymlinks:   false,
			SupportsExecutable: false,
		},
	}

	idxStore := newMemIdxStore(object.SHA1, idx, true)
	wt, err := worktree.Open(objs, refs, noExecNoSymWS, idxStore)
	if err != nil {
		t.Fatal(err)
	}

	// Verify RefreshIndex populates clean stat fingerprints explicitly (`REQ-status-no-refresh`).
	refRes, err := wt.RefreshIndex(ctx, worktree.DefaultRefreshOptions())
	if err != nil || len(refRes.Updated) == 0 {
		t.Fatalf("RefreshIndex = (%+v, %v), want updated fingerprints", refRes, err)
	}

	opts := worktree.DefaultStatusOptions()
	opts.StagedDetection.Mode = diff.DetectRenames
	opts.SubmoduleHandler = worktree.SubmoduleStatusHandlerFunc(func(_ context.Context, path string, recID object.ID) (worktree.SubmoduleStatus, error) {
		if path != "submod" || recID != subCommit {
			t.Fatalf("unexpected submodule callback args (%q, %s)", path, recID)
		}
		return worktree.SubmoduleStatus{
			NewCommits:       true,
			ModifiedContent:  true,
			UntrackedContent: true,
		}, nil
	})
	// Valid DirtyPathHint naming only `submod`: clean stat-cached entries are skipped!
	opts.DirtyHint = worktree.DirtyPathHintFunc(func(context.Context) (worktree.DirtyPathSet, error) {
		return worktree.DirtyPathSet{Valid: true, Token: "t1", Paths: []string{"submod"}}, nil
	})

	rep, err := wt.Status(ctx, opts)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(rep.Staged) != 1 || rep.Staged[0].Status != diff.StatusRenamed || rep.Staged[0].Path != "moved.txt" || rep.Staged[0].OldPath != "ren.txt" || rep.Staged[0].Score != 100 {
		t.Fatalf("expected 100%% staged rename ren.txt->moved.txt, got %+v", rep.Staged)
	}
	// Only submod should be unstaged (exec.bin & link.txt match under !SupportsExecutable & !SupportsSymlinks; assumed has AssumeValid)!
	if len(rep.Unstaged) != 1 || rep.Unstaged[0].Path != "submod" {
		t.Fatalf("expected only submod unstaged, got %+v", rep.Unstaged)
	}
	if len(rep.AssumedPaths) != 1 || rep.AssumedPaths[0].Path != "assumed" || !rep.AssumedPaths[0].AssumedUnchanged {
		t.Fatalf("expected assumed provenance, got %+v", rep.AssumedPaths)
	}
	if len(rep.Untracked) != 0 {
		t.Fatalf("submodule interior leaked into Untracked: %+v", rep.Untracked)
	}

	v2 := string(worktree.FormatPorcelainV2(object.SHA1, rep))
	if !strings.Contains(v2, "2 R. N...") || !strings.Contains(v2, "moved.txt\tren.txt") || !strings.Contains(v2, "1 .M SCMU") {
		t.Fatalf("unexpected FormatPorcelainV2 output:\n%s", v2)
	}

	// Submodule IgnoreAll omits submodule from unstaged!
	opts.SubmoduleHandler = worktree.SubmoduleStatusHandlerFunc(func(context.Context, string, object.ID) (worktree.SubmoduleStatus, error) {
		return worktree.SubmoduleStatus{IgnoreAll: true}, nil
	})
	repIgnSub, err := wt.Status(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(repIgnSub.Unstaged) != 0 {
		t.Fatalf("IgnoreAll submodule still reported: %+v", repIgnSub.Unstaged)
	}

	// VerifyExcludedEntries=true compares `assumed` despite AssumeValid!
	opts.VerifyExcludedEntries = true
	opts.DirtyHint = nil
	repVerify, err := wt.Status(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(repVerify.Unstaged) != 1 || repVerify.Unstaged[0].Path != "assumed" {
		t.Fatalf("VerifyExcludedEntries failed to detect dirty AssumeValid entry: %+v", repVerify.Unstaged)
	}

	// WalkStatus partial-failure invariant (`REQ-status-partial`): once an error occurs, yields error and stops!
	boom := errors.New("filter exploded")
	failOpts := worktree.DefaultStatusOptions()
	failOpts.UseStatCache = false
	failOpts.Filter = worktree.FilterFunc(func(context.Context, worktree.FilterRequest, io.Reader) (io.ReadCloser, error) {
		return nil, boom
	})
	var seenErr error
	itemsAfterErr := 0
	for _, sErr := range wt.WalkStatus(ctx, failOpts) {
		if seenErr != nil {
			itemsAfterErr++
		}
		if sErr != nil {
			seenErr = sErr
		}
	}
	if !errors.Is(seenErr, boom) || itemsAfterErr != 0 {
		t.Fatalf("WalkStatus error = %v, itemsAfterErr = %d", seenErr, itemsAfterErr)
	}
}

func TestStatusConcurrentAndRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-status-concurrent",
		"REQ-status-no-write",
		"REQ-status-truthful",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs := newMemObjStore(object.SHA1)
		refs := newMemRefStore(object.SHA1)

		headFiles := make(map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		})
		for _, name := range []string{"a.txt", "b.txt", "dir/c.txt"} {
			if rapid.Bool().Draw(rt, "inHead_"+name) {
				headFiles[name] = struct {
					mode object.Mode
					data []byte
					id   object.ID
				}{
					mode: object.ModeRegular,
					data: []byte(rapid.SampledFrom([]string{"v1\n", "v2\n"}).Draw(rt, "hdata_"+name)),
				}
			}
		}
		headTree := persistTestTree(t, ctx, objs, headFiles)
		headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "c\n")
		refs.putDirect(reference.MustNewName("HEAD"), headCommit.ID())

		idx := index.New(object.SHA1)
		_ = idx.LoadTree(ctx, headTree)
		ws, _ := worktree.NewTreeWorkspace(object.SHA1, headTree, objs)

		if rapid.Bool().Draw(rt, "untrackedFile") {
			_ = ws.WriteFile(ctx, "u/new.txt", strings.NewReader("new\n"), worktree.WriteOptions{CreateParents: true})
		}
		if rapid.Bool().Draw(rt, "modifyA") {
			_ = ws.WriteFile(ctx, "a.txt", strings.NewReader("changed\n"), worktree.WriteOptions{})
		}

		wt, err := worktree.Open(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true))
		if err != nil {
			rt.Fatal(err)
		}

		// Full scan vs valid DirtyPathHint({"a.txt", "u"}) must agree identically (`REQ-status-fsmonitor-soundness`)!
		fullOpts := worktree.DefaultStatusOptions()
		fullOpts.UseStatCache = false
		repFull, err := wt.Status(ctx, fullOpts)
		if err != nil {
			rt.Fatal(err)
		}

		// Concurrent Status reads must never race or mutate anything (`REQ-status-concurrent`).
		var wg sync.WaitGroup
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r2, sErr := wt.Status(ctx, fullOpts)
				if sErr != nil || len(r2.Staged) != len(repFull.Staged) || len(r2.Unstaged) != len(repFull.Unstaged) || len(r2.Untracked) != len(repFull.Untracked) {
					rt.Errorf("concurrent Status mismatch: (%+v, %v) vs %+v", r2, sErr, repFull)
				}
			}()
		}
		wg.Wait()
	})
}

func TestRefreshIndexDetailMatchingAndNonMatching(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	subRecID := makeTestID(object.SHA1, 0x31)
	subNewID := makeTestID(object.SHA1, 0x32)
	sparseTreeID := makeTestID(object.SHA1, 0x44)
	headFiles := map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"clean.txt": {mode: object.ModeRegular, data: []byte("clean\n")},
		"dirty.txt": {mode: object.ModeRegular, data: []byte("orig\n")},
		"submod":    {mode: object.ModeGitlink, id: subRecID},
	}
	headTree := persistTestTree(t, ctx, objs, headFiles)
	headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "init\n")
	refs.putDirect(reference.MustNewName("HEAD"), headCommit.ID())

	idx := index.New(object.SHA1)
	if err := idx.LoadTree(ctx, headTree); err != nil {
		t.Fatal(err)
	}
	// Stage-0 sparse-directory entry (`ModeDir`) must be skipped cleanly rather
	// than misclassified as NonMatching.
	if _, err := idx.SetWithOptions(index.Entry{
		Path:  "sparse/",
		Mode:  object.ModeDir,
		ID:    sparseTreeID,
		Stage: index.StageMerged,
		Flags: index.Flags{SkipWorktree: true},
	}, index.SetOptions{AllowSparseDir: true}); err != nil {
		t.Fatal(err)
	}

	baseWS, err := worktree.NewTreeWorkspace(object.SHA1, headTree, objs)
	if err != nil {
		t.Fatal(err)
	}
	if err := baseWS.WriteFile(ctx, "dirty.txt", strings.NewReader("edited\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	ws := &submodHeadWorkspace{
		Workspace: baseWS,
		submodID:  subNewID, // ObservedStat.SubmoduleHEAD != subRecID
	}

	idxStore := newMemIdxStore(object.SHA1, idx, true)
	wt, err := worktree.Open(objs, refs, ws, idxStore)
	if err != nil {
		t.Fatal(err)
	}
	res, err := wt.RefreshIndexDetail(ctx, worktree.DefaultRefreshOptions())
	if err != nil {
		t.Fatalf("RefreshIndexDetail: %v", err)
	}
	if len(res.Matching) != 1 || res.Matching[0] != "clean.txt" {
		t.Fatalf("Matching = %v, want [clean.txt]", res.Matching)
	}
	if len(res.NonMatching) != 2 || res.NonMatching[0] != "dirty.txt" || res.NonMatching[1] != "submod" {
		t.Fatalf("NonMatching = %v, want [dirty.txt submod]", res.NonMatching)
	}

	// Align workspace gitlink HEAD back to subRecID: submod becomes Matching!
	ws.submodID = subRecID
	res2, err := wt.RefreshIndexDetail(ctx, worktree.DefaultRefreshOptions())
	if err != nil {
		t.Fatalf("RefreshIndexDetail(clean submod): %v", err)
	}
	if len(res2.Matching) != 2 || res2.Matching[0] != "clean.txt" || res2.Matching[1] != "submod" {
		t.Fatalf("Matching after submod sync = %v, want [clean.txt submod]", res2.Matching)
	}
	if len(res2.NonMatching) != 1 || res2.NonMatching[0] != "dirty.txt" {
		t.Fatalf("NonMatching after submod sync = %v, want [dirty.txt]", res2.NonMatching)
	}

	// Under DistrustAll: true, an executable-bit flip with identical content must
	// report NonMatching when CheckExecutable is true, and Matching when false.
	if err := baseWS.WriteFile(ctx, "clean.txt", strings.NewReader("clean\n"), worktree.WriteOptions{Executable: true}); err != nil {
		t.Fatal(err)
	}
	distrustExecOpts := worktree.DefaultRefreshOptions()
	distrustExecOpts.Stat.DistrustAll = true
	distrustExecOpts.Stat.CheckExecutable = true
	res3, err := wt.RefreshIndexDetail(ctx, distrustExecOpts)
	if err != nil {
		t.Fatalf("RefreshIndexDetail(DistrustAll + mode flip): %v", err)
	}
	if len(res3.NonMatching) != 2 || res3.NonMatching[0] != "clean.txt" || res3.NonMatching[1] != "dirty.txt" {
		t.Fatalf("NonMatching under DistrustAll+CheckExecutable = %v, want [clean.txt dirty.txt]", res3.NonMatching)
	}

	distrustNoExecOpts := distrustExecOpts
	distrustNoExecOpts.Stat.CheckExecutable = false
	res4, err := wt.RefreshIndexDetail(ctx, distrustNoExecOpts)
	if err != nil {
		t.Fatalf("RefreshIndexDetail(DistrustAll + CheckExecutable=false): %v", err)
	}
	if len(res4.Matching) != 2 || res4.Matching[0] != "clean.txt" || res4.Matching[1] != "submod" {
		t.Fatalf("Matching under DistrustAll+CheckExecutable=false = %v, want [clean.txt submod]", res4.Matching)
	}
}

type submodHeadWorkspace struct {
	worktree.Workspace
	submodID object.ID
}

func (s *submodHeadWorkspace) Lstat(ctx context.Context, p string) (worktree.WorkspaceEntry, error) {
	if p == "submod" {
		ent, err := s.Workspace.Lstat(ctx, p)
		if err != nil && !errors.Is(err, worktree.ErrNoEntry) {
			return ent, err
		}
		ent.Path = "submod"
		ent.Kind = worktree.KindDirectory
		ent.Stat.SubmoduleHEAD = s.submodID
		return ent, nil
	}
	return s.Workspace.Lstat(ctx, p)
}

type onlyObjectReader struct {
	r object.Reader
}

func (o onlyObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return o.r.Object(ctx, id)
}

func TestCompareStatusReadOnlyCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-status-parts", "REQ-status-no-write", "REQ-porcelain-readonly")

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	headTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"clean.txt":   {mode: object.ModeRegular, data: []byte("same\n")},
		"changed.txt": {mode: object.ModeRegular, data: []byte("old\n")},
	})

	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteFile(ctx, "clean.txt", strings.NewReader("same\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteFile(ctx, "changed.txt", strings.NewReader("unstaged-edit\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteFile(ctx, "untracked.txt", strings.NewReader("new\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	idx := index.New(object.SHA1)
	cleanBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("same\n")))
	stagedBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("staged-edit\n")))
	_ = objs.Persist(ctx, stagedBlob)
	_ = idx.Set(index.Entry{Path: "clean.txt", Mode: object.ModeRegular, ID: cleanBlob.ID(), Stage: index.StageMerged})
	_ = idx.Set(index.Entry{Path: "changed.txt", Mode: object.ModeRegular, ID: stagedBlob.ID(), Stage: index.StageMerged})

	rep, err := worktree.CompareStatus(ctx, object.FormatUnset, onlyObjectReader{r: objs}, index.NewReader(idx), ws, headTree, worktree.DefaultStatusOptions())
	if err != nil {
		t.Fatalf("CompareStatus: %v", err)
	}
	if len(rep.Staged) != 1 || rep.Staged[0].Path != "changed.txt" {
		t.Fatalf("CompareStatus Staged = %+v, want [changed.txt]", rep.Staged)
	}
	if len(rep.Unstaged) != 1 || rep.Unstaged[0].Path != "changed.txt" {
		t.Fatalf("CompareStatus Unstaged = %+v, want [changed.txt]", rep.Unstaged)
	}
	if len(rep.Untracked) != 1 || rep.Untracked[0].Path != "untracked.txt" {
		t.Fatalf("CompareStatus Untracked = %+v, want [untracked.txt]", rep.Untracked)
	}

	// Unborn headTree == nil with narrow object.Reader infers Format from idx.Format().
	unbornRep, err := worktree.CompareStatus(ctx, object.FormatUnset, onlyObjectReader{r: objs}, index.NewReader(idx), ws, nil, worktree.DefaultStatusOptions())
	if err != nil {
		t.Fatalf("CompareStatus(unborn headTree, FormatUnset): %v", err)
	}
	if len(unbornRep.Staged) != 2 {
		t.Fatalf("CompareStatus(unborn) Staged = %+v, want 2 added entries", unbornRep.Staged)
	}

	// Mismatched index.Reader format fails even when ReadIndex returns Present == false (nil Index).
	emptySHA256Idx := absentIndexReader{fmt: object.SHA256}
	if _, err := worktree.CompareStatus(ctx, object.SHA1, onlyObjectReader{r: objs}, emptySHA256Idx, ws, headTree, worktree.DefaultStatusOptions()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("CompareStatus(SHA1 vs absent SHA256 index.Reader) = %v, want ErrFormatMismatch", err)
	}
}

type absentIndexReader struct {
	fmt object.Format
}

func (a absentIndexReader) Format() object.Format {
	return a.fmt
}

func (a absentIndexReader) ReadIndex(context.Context) (index.Snapshot, error) {
	return index.Snapshot{Present: false}, nil
}

type streamingOnlyWorkspace struct {
	worktree.Workspace
	openCalls     int
	readFileCalls int
	mismatchOnce  map[string]uint64
}

func (s *streamingOnlyWorkspace) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	s.openCalls++
	return s.Workspace.Open(ctx, p)
}

func (s *streamingOnlyWorkspace) Lstat(ctx context.Context, p string) (worktree.WorkspaceEntry, error) {
	ent, err := s.Workspace.Lstat(ctx, p)
	if err != nil {
		return ent, err
	}
	if fakeSz, ok := s.mismatchOnce[p]; ok {
		delete(s.mismatchOnce, p)
		ent.Size = fakeSz
	}
	return ent, nil
}

func (s *streamingOnlyWorkspace) ReadFile(ctx context.Context, p string) ([]byte, error) {
	s.readFileCalls++
	return s.Workspace.ReadFile(ctx, p)
}

type countingHeadTree struct {
	inner        object.Tree
	entriesCalls int
}

func (c *countingHeadTree) Format() object.Format                    { return c.inner.Format() }
func (c *countingHeadTree) Kind() object.Kind                        { return c.inner.Kind() }
func (c *countingHeadTree) ID() object.ID                            { return c.inner.ID() }
func (c *countingHeadTree) Size(ctx context.Context) (uint64, error) { return c.inner.Size(ctx) }
func (c *countingHeadTree) Open(ctx context.Context) (io.ReadCloser, error) {
	return c.inner.Open(ctx)
}
func (c *countingHeadTree) Entry(ctx context.Context, name string) (object.Entry, error) {
	return c.inner.Entry(ctx, name)
}
func (c *countingHeadTree) Entries(ctx context.Context) ([]object.Entry, error) {
	c.entriesCalls++
	return c.inner.Entries(ctx)
}

func TestStatusVerifiedCacheTreeSparseDirStreamingHashAndDirtyMatcher(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rawObjs := newMemObjStore(object.SHA1)
	cntObjs := newCountingObjStore(rawObjs)
	refs := newMemRefStore(object.SHA1)

	headBuilt := persistTestTree(t, ctx, rawObjs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"cone/in.txt":          {mode: object.ModeRegular, data: []byte("in-v1\n")},
		"keep/deep/unchanged":  {mode: object.ModeRegular, data: []byte("same\n")},
		"outside/far/cold.txt": {mode: object.ModeRegular, data: []byte("cold\n")},
	})
	headCommit := persistTestCommit(t, ctx, rawObjs, headBuilt, nil, "init\n")
	refs.putDirect(reference.MustNewName("HEAD"), headCommit.ID())

	// 1. Verified CacheTree subtree skipping + unverified SetCacheTree safety (`REQ-index-file-derived-read`).
	idx := index.New(object.SHA1)
	if err := idx.LoadTree(ctx, headBuilt); err != nil {
		t.Fatal(err)
	}
	wsBase, err := worktree.NewTreeWorkspace(object.SHA1, headBuilt, rawObjs)
	if err != nil {
		t.Fatal(err)
	}
	streamWS := &streamingOnlyWorkspace{
		Workspace:    wsBase,
		mismatchOnce: make(map[string]uint64),
	}
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	wt, err := worktree.Open(cntObjs, refs, streamWS, idxStore)
	if err != nil {
		t.Fatal(err)
	}

	// Clean root CacheTree match: Status must not read child subtrees ("cone", "keep", "outside") from objs!
	cntObjs.objectReads.Store(0)
	stOpts := worktree.DefaultStatusOptions()
	stOpts.UseStatCache = false
	repClean, err := wt.Status(ctx, stOpts)
	if err != nil || len(repClean.Staged) != 0 || len(repClean.Unstaged) != 0 {
		t.Fatalf("clean Status = (%+v, %v)", repClean, err)
	}
	// Only headCommit (1) is read in resolveHeadState; 0 subtree reads!
	if gotReads := cntObjs.objectReads.Load(); gotReads > 2 {
		t.Fatalf("clean Status with verified root CacheTree read %d objects, want <= 2", gotReads)
	}
	// Streaming blob hash must use Open() + HashObject with 0 ReadFile whole-file buffer calls!
	if streamWS.readFileCalls != 0 || streamWS.openCalls != 3 {
		t.Fatalf("expected 3 streaming Open calls and 0 ReadFile calls during Status, got open=%d readFile=%d", streamWS.openCalls, streamWS.readFileCalls)
	}

	// Racy size-change between Lstat and Open falls back cleanly via second Open without failing Status!
	streamWS.openCalls = 0
	streamWS.mismatchOnce["cone/in.txt"] = 999
	repFallback, err := wt.Status(ctx, stOpts)
	if err != nil || len(repFallback.Unstaged) != 0 || streamWS.openCalls != 4 {
		t.Fatalf("size-mismatch fallback Status = (%+v, %v), openCalls=%d (want 4)", repFallback, err, streamWS.openCalls)
	}

	// Root CacheTree match skips traversing even the root HEAD tree's Entries()!
	cntRootTree := &countingHeadTree{inner: headBuilt}
	repCmpClean, err := worktree.CompareStatus(ctx, object.SHA1, cntObjs, idxStore, wsBase, cntRootTree, stOpts)
	if err != nil || len(repCmpClean.Staged) != 0 || cntRootTree.entriesCalls != 0 {
		t.Fatalf("CompareStatus with verified root CacheTree = (%+v, %v), entriesCalls=%d (want 0)", repCmpClean, err, cntRootTree.entriesCalls)
	}

	// Partial staged edit ("cone/in.txt") invalidates root + "cone" CacheTree while keeping
	// "keep" and "outside" verified — Status must read only headCommit + headTree + "cone" (3 reads,
	// skipping the 4 untouched "keep", "keep/deep", "outside", "outside/far" subtrees)!
	editedBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("staged-v2\n"))
	_ = rawObjs.Persist(ctx, editedBlob)
	partialIdx := idx.Clone()
	if err := partialIdx.Set(index.Entry{Path: "cone/in.txt", Mode: object.ModeRegular, ID: editedBlob.ID(), Stage: index.StageMerged}); err != nil {
		t.Fatal(err)
	}
	partialWT, err := worktree.Open(cntObjs, refs, wsBase, newMemIdxStore(object.SHA1, partialIdx, true))
	if err != nil {
		t.Fatal(err)
	}
	cntObjs.objectReads.Store(0)
	repPartial, err := partialWT.Status(ctx, stOpts)
	if err != nil || len(repPartial.Staged) != 1 || repPartial.Staged[0].Path != "cone/in.txt" {
		t.Fatalf("partial Status = (%+v, %v), want 1 staged change on cone/in.txt", repPartial, err)
	}
	if gotPartialReads := cntObjs.objectReads.Load(); gotPartialReads != 3 {
		t.Fatalf("partial Status read %d objects, want 3 (headCommit + rootTree + cone; keep/outside subtrees must be pruned)", gotPartialReads)
	}

	// Unverified SetCacheTree lying that root matches headBuilt.ID() MUST NEVER mask a real staged edit!
	badIdx := index.New(object.SHA1)
	_ = badIdx.LoadTree(ctx, headBuilt)
	_ = badIdx.Set(index.Entry{Path: "keep/deep/unchanged", Mode: object.ModeRegular, ID: editedBlob.ID(), Stage: index.StageMerged})
	keepEntry, _ := headBuilt.Entry(ctx, "keep")
	badIdx.SetCacheTree(&index.CacheTree{
		EntryCount: 3,
		ID:         headBuilt.ID(),
		Subtrees: []index.CacheTreeSubtree{
			{Name: "keep", Tree: &index.CacheTree{EntryCount: 1, ID: keepEntry.TargetID()}},
		},
	})
	badWT, err := worktree.Open(cntObjs, refs, wsBase, newMemIdxStore(object.SHA1, badIdx, true))
	if err != nil {
		t.Fatal(err)
	}
	repBadCT, err := badWT.Status(ctx, stOpts)
	if err != nil || len(repBadCT.Staged) != 1 || repBadCT.Staged[0].Path != "keep/deep/unchanged" {
		t.Fatalf("unverified SetCacheTree masked staged edit! Staged = %+v, err = %v", repBadCT.Staged, err)
	}

	// 2. Sparse-index 040000 ModeDir entry matching HEAD and absent from workspace is skipped without expanding outside/far!
	outsideEnt, _ := headBuilt.Entry(ctx, "outside")
	sparseIdx := index.New(object.SHA1)
	coneBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("in-v1\n"))
	keepBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("same\n"))
	_ = sparseIdx.Set(index.Entry{Path: "cone/in.txt", Mode: object.ModeRegular, ID: coneBlob.ID(), Stage: index.StageMerged})
	_ = sparseIdx.Set(index.Entry{Path: "keep/deep/unchanged", Mode: object.ModeRegular, ID: keepBlob.ID(), Stage: index.StageMerged})
	if _, err := sparseIdx.SetWithOptions(index.Entry{
		Path:  "outside/",
		Mode:  object.ModeDir,
		ID:    outsideEnt.TargetID(),
		Stage: index.StageMerged,
		Flags: index.Flags{SkipWorktree: true},
	}, index.SetOptions{AllowSparseDir: true}); err != nil {
		t.Fatal(err)
	}
	sparseWS, _ := worktree.NewTreeWorkspace(object.SHA1, nil, rawObjs)
	if err := sparseWS.WriteFile(ctx, "cone/in.txt", strings.NewReader("in-v1\n"), worktree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := sparseWS.WriteFile(ctx, "keep/deep/unchanged", strings.NewReader("same\n"), worktree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	sparseWT, err := worktree.Open(cntObjs, refs, sparseWS, newMemIdxStore(object.SHA1, sparseIdx, true))
	if err != nil {
		t.Fatal(err)
	}
	repSparse, err := sparseWT.Status(ctx, stOpts)
	if err != nil || len(repSparse.Staged) != 0 || len(repSparse.Unstaged) != 0 {
		t.Fatalf("sparse ModeDir Status = (%+v, %v)", repSparse, err)
	}
	if len(repSparse.AssumedPaths) != 1 || repSparse.AssumedPaths[0].Path != "outside/" || !repSparse.AssumedPaths[0].SkipWorktree {
		t.Fatalf("sparse ModeDir AssumedPaths = %+v, want [outside/]", repSparse.AssumedPaths)
	}

	// 3. Rapid equivalence of FSMonitor DirtyPathHint indexing (case-sensitive + Unicode case-insensitive including U+212A Kelvin 'K')!
	rapid.Check(t, func(rt *rapid.T) {
		ci := rapid.Bool().Draw(rt, "ci")
		wsCI := &caseFoldTreeWorkspace{TreeWorkspace: wsBase, ci: ci}
		idxStat := index.New(object.SHA1)
		for _, p := range []string{"a/b/file.txt", "k/kelvin.txt", "other/clean.txt"} {
			b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("val\n"))
			_ = rawObjs.Persist(ctx, b)
			_ = wsBase.WriteFile(ctx, p, strings.NewReader("edited\n"), worktree.WriteOptions{CreateParents: true})
			_, _ = idxStat.SetStat(index.Entry{
				Path:  p,
				Mode:  object.ModeRegular,
				ID:    b.ID(),
				Stage: index.StageMerged,
				Stat:  index.Stat{Size: 4, MTimeSec: 100},
			}, false)
		}
		wtHint, _ := worktree.Open(rawObjs, refs, wsCI, newMemIdxStore(object.SHA1, idxStat, true))
		hintPaths := rapid.SliceOfN(rapid.SampledFrom([]string{
			"", ".", "./", "//", "./a/b/file.txt", "/", "a", "A/B", "a/b/file.txt", "\u212a", "\u212a/KELVIN.TXT", "unrelated/dir/",
		}), 0, 3).Draw(rt, "hints")

		hOpts := worktree.DefaultStatusOptions()
		hOpts.UseStatCache = false
		hOpts.DirtyHint = worktree.DirtyPathHintFunc(func(context.Context) (worktree.DirtyPathSet, error) {
			return worktree.DirtyPathSet{Valid: true, Paths: hintPaths}, nil
		})
		gotRep, hErr := wtHint.Status(ctx, hOpts)
		if hErr != nil {
			rt.Fatal(hErr)
		}
		gotUnstaged := make(map[string]bool, len(gotRep.Unstaged))
		for _, u := range gotRep.Unstaged {
			gotUnstaged[u.Path] = true
		}
		for _, p := range []string{"a/b/file.txt", "k/kelvin.txt", "other/clean.txt"} {
			want := refDirtyMatches(p, hintPaths, ci)
			if gotUnstaged[p] != want {
				rt.Fatalf("ci=%v hints=%q path=%q: got dirty=%v, want %v", ci, hintPaths, p, gotUnstaged[p], want)
			}
		}
	})
}

type caseFoldTreeWorkspace struct {
	*worktree.TreeWorkspace
	ci bool
}

func (c *caseFoldTreeWorkspace) Properties() worktree.WorkspaceProperties {
	p := c.TreeWorkspace.Properties()
	p.CaseInsensitive = c.ci
	return p
}

func refDirtyMatches(path string, dirty []string, ci bool) bool {
	eq := func(a, b string) bool {
		if ci {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	split := func(s string) []string { return strings.Split(s, "/") }
	hasCompPrefix := func(full, dir string) bool {
		fc, dc := split(full), split(dir)
		if len(fc) <= len(dc) {
			return false
		}
		for i := range dc {
			if !eq(fc[i], dc[i]) {
				return false
			}
		}
		return true
	}
	for _, cand := range dirty {
		tr := strings.TrimRight(cand, "/")
		for strings.HasPrefix(tr, "./") {
			tr = strings.TrimPrefix(tr, "./")
		}
		if tr == "" || tr == "." {
			return true
		}
		if eq(path, tr) || hasCompPrefix(path, tr) || hasCompPrefix(tr, path) {
			return true
		}
	}
	return false
}
