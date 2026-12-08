package gitignore_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestEffectiveSourceSizeBoundaries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-ignore-size",
		"REQ-worktree-rules-value-bytes",
	)

	const limit = int64(gitignore.MaxIgnoreSourceSize)
	const maxI64 = int64(^uint64(0) >> 1)

	if eff, ex := gitignore.EffectiveSourceSize(nil, 0); eff != 0 || ex {
		t.Fatalf("empty = (%d, %v), want (0, false)", eff, ex)
	}
	if eff, ex := gitignore.EffectiveSourceSize([]byte{}, -1); eff != 0 || ex {
		t.Fatalf("negative raw = (%d, %v), want (0, false)", eff, ex)
	}

	if eff, ex := gitignore.EffectiveSourceSize([]byte("*.o"), limit-1); eff != limit-1 || ex {
		t.Fatalf("limit-1 = (%d, %v), want (%d, false)", eff, ex, limit-1)
	}
	if eff, ex := gitignore.EffectiveSourceSize([]byte("*.o\n"), limit); eff != limit || ex {
		t.Fatalf("limit = (%d, %v), want (%d, false)", eff, ex, limit)
	}
	if eff, ex := gitignore.EffectiveSourceSize([]byte("*.o"), limit+1); eff != limit+1 || !ex {
		t.Fatalf("limit+1 = (%d, %v), want (%d, true)", eff, ex, limit+1)
	}
	if eff, ex := gitignore.EffectiveSourceSize([]byte("x"), maxI64); eff != maxI64 || !ex {
		t.Fatalf("maxInt64 = (%d, %v), want (%d, true)", eff, ex, maxI64)
	}

	// Exact 100 MiB buffer boundary (admitted regardless of trailing byte) vs 100 MiB + 1 (rejected).
	exactBuf := make([]byte, gitignore.MaxIgnoreSourceSize)
	exactBuf[0] = 'a'
	exactBuf[len(exactBuf)-1] = 'z'
	if eff, ex := gitignore.EffectiveSourceSize(exactBuf, int64(len(exactBuf))); eff != limit || ex {
		t.Fatalf("exact 100MiB = (%d, %v), want (%d, false)", eff, ex, limit)
	}
	overBuf := append(exactBuf, '\n')
	if eff, ex := gitignore.EffectiveSourceSize(overBuf, int64(len(overBuf))); eff != limit+1 || !ex {
		t.Fatalf("100MiB+1 = (%d, %v), want (%d, true)", eff, ex, limit+1)
	}
}

func TestRapidEffectiveSourceSizeMatchesWildmatch(t *testing.T) {
	t.Parallel()

	const limit = int64(gitignore.MaxIgnoreSourceSize)
	const maxI64 = int64(^uint64(0) >> 1)

	rapid.Check(t, func(t *rapid.T) {
		data := rapid.SliceOfBytesMatching(".*").Draw(t, "data")
		eff, got := gitignore.EffectiveSourceSize(data, int64(len(data)))
		want := wildmatch.ExceedsMaxPatternSize(data)
		if eff != int64(len(data)) || got != want {
			t.Fatalf("EffectiveSourceSize(len=%d) = (%d, %v), want (%d, %v)", len(data), eff, got, len(data), want)
		}

		rawSize := rapid.SampledFrom([]int64{-5, -1, 0, 1, limit - 2, limit - 1, limit, limit + 1, limit + 2, maxI64}).Draw(t, "rawSize")
		gotEff, gotEx := gitignore.EffectiveSourceSize(data, rawSize)
		wantRaw := max(int64(len(data)), rawSize)
		if wantRaw <= 0 {
			wantRaw = 0
		}
		if gotEff != wantRaw || gotEx != (wantRaw > limit) {
			t.Fatalf("EffectiveSourceSize(len=%d, raw=%d) = (%d, %v), want (%d, %v)",
				len(data), rawSize, gotEff, gotEx, wantRaw, wantRaw > limit)
		}
	})
}

func TestTreeSourceFuncValidationAndNilSafety(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-tree-source",
		"REQ-worktree-rules-query-precedence",
	)

	var nilFn gitignore.TreeSourceFunc
	res, err := nilFn.ReadIgnoreFile(context.Background(), ".gitignore")
	if err != nil || res.Available {
		t.Fatalf("nil TreeSourceFunc = (%+v, %v), want unavailable", res, err)
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := nilFn.ReadIgnoreFile(cancelledCtx, "../escape"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("invalid path with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if _, err := nilFn.ReadIgnoreFile(cancelledCtx, ""); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("empty path with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if _, err := nilFn.ReadIgnoreFile(cancelledCtx, ".gitignore"); !errors.Is(err, context.Canceled) {
		t.Fatalf("valid path with cancelled ctx = %v, want context.Canceled", err)
	}

	assertPanics(t, func() {
		_, _ = nilFn.ReadIgnoreFile(nil, ".gitignore")
	})

	called := false
	fn := gitignore.TreeSourceFunc(func(_ context.Context, rel string) (gitignore.TreeResult, error) {
		called = true
		return gitignore.TreeResult{
			Available:  true,
			Data:       []byte("# " + rel + "\n"),
			ActualSize: int64(len(rel) + 3),
		}, nil
	})
	got, err := fn.ReadIgnoreFile(context.Background(), "sub/.gitignore")
	if err != nil || !called || !got.Available || string(got.Data) != "# sub/.gitignore\n" {
		t.Fatalf("TreeSourceFunc = (%+v, %v)", got, err)
	}
}

func TestWorkspaceTreeSourceKindsErrorsAndLeadingLinks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-tree-source",
		"REQ-worktree-rules-link",
		"REQ-worktree-rules-file-kind",
		"REQ-worktree-rules-file-directory",
		"REQ-worktree-rules-ignore-leading-link",
		"REQ-worktree-rules-read-instance",
		"REQ-worktree-rules-ignore-read-failure",
		"REQ-worktree-rules-no-write",
	)

	assertPanics(t, func() {
		_ = gitignore.WorkspaceTreeSource(nil)
	})

	ctx := context.Background()
	ws := mustNewTreeWorkspace(t, object.SHA1)
	mustWriteWSFile(t, ws, ".gitignore", "*.tmp\n")
	mustWriteWSFile(t, ws, "empty/.gitignore", "")
	mustMkdirWS(t, ws, "dirrule/.gitignore")
	mustWriteWSFile(t, ws, "real-rules", "secret.txt\n")
	mustSymlinkWS(t, ws, "linkrule/.gitignore", "../real-rules")
	mustMkdirWS(t, ws, "targetdir")
	mustSymlinkWS(t, ws, "inroot-link", "targetdir")
	mustSymlinkWS(t, ws, "dangling-link", "missing-target")
	mustSymlinkWS(t, ws, "escape-rel", "../outside")
	mustSymlinkWS(t, ws, "escape-abs", "/etc")
	mustSymlinkWS(t, ws, "chain-link", "escape-rel")

	spy := newSpyWorkspace(ws)
	src := gitignore.WorkspaceTreeSource(spy)
	ac, ok := src.(gitignore.AncestorChecker)
	if !ok {
		t.Fatal("WorkspaceTreeSource must implement AncestorChecker")
	}

	// Regular file and empty regular file are Available.
	regRes, err := src.ReadIgnoreFile(ctx, ".gitignore")
	if err != nil || !regRes.Available || string(regRes.Data) != "*.tmp\n" {
		t.Fatalf("regular .gitignore = (%+v, %v)", regRes, err)
	}
	emptyRes, err := src.ReadIgnoreFile(ctx, "empty/.gitignore")
	if err != nil || !emptyRes.Available || len(emptyRes.Data) != 0 || emptyRes.ActualSize != 0 {
		t.Fatalf("empty .gitignore = (%+v, %v)", emptyRes, err)
	}

	// Directory at .gitignore is Available with empty rules (REQ-worktree-rules-file-directory).
	dirRes, err := src.ReadIgnoreFile(ctx, "dirrule/.gitignore")
	if err != nil || !dirRes.Available || len(dirRes.Data) != 0 {
		t.Fatalf("directory .gitignore = (%+v, %v)", dirRes, err)
	}

	// Final symlink at .gitignore is unavailable without dereferencing (REQ-worktree-rules-link, REQ-worktree-rules-file-kind).
	linkRes, err := src.ReadIgnoreFile(ctx, "linkrule/.gitignore")
	if err != nil || linkRes.Available {
		t.Fatalf("symlink .gitignore = (%+v, %v), want unavailable", linkRes, err)
	}

	// Missing .gitignore is unavailable without error.
	missRes, err := src.ReadIgnoreFile(ctx, "missing/.gitignore")
	if err != nil || missRes.Available {
		t.Fatalf("missing .gitignore = (%+v, %v), want unavailable", missRes, err)
	}

	// KindOther is unavailable without error.
	spy.lstatHook = func(_ context.Context, path string) (worktree.WorkspaceEntry, bool, error) {
		if path == "other/.gitignore" {
			return worktree.WorkspaceEntry{Name: ".gitignore", Path: path, Kind: worktree.KindOther}, true, nil
		}
		return worktree.WorkspaceEntry{}, false, nil
	}
	otherRes, err := src.ReadIgnoreFile(ctx, "other/.gitignore")
	spy.lstatHook = nil
	if err != nil || otherRes.Available {
		t.Fatalf("KindOther .gitignore = (%+v, %v), want unavailable", otherRes, err)
	}

	// Concurrent replacement between Lstat and Open retries once (REQ-worktree-rules-read-instance).
	openAttempts := 0
	spy.openHook = func(ctx context.Context, path string) (io.ReadCloser, bool, error) {
		if path == ".gitignore" && openAttempts == 0 {
			openAttempts++
			mustMkdirWS(t, ws, "replaced-marker")
			mustWriteWSFile(t, ws, ".gitignore", "*.bak\n")
			return nil, true, &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Op: "open", Path: path}
		}
		return nil, false, nil
	}
	spy.writes = 0
	replacedRes, err := src.ReadIgnoreFile(ctx, ".gitignore")
	spy.openHook = nil
	if err != nil || !replacedRes.Available || string(replacedRes.Data) != "*.bak\n" {
		t.Fatalf("concurrently replaced .gitignore = (%+v, %v)", replacedRes, err)
	}

	// Read and close errors propagate rather than masquerading as empty (REQ-worktree-rules-ignore-read-failure).
	ioBoom := errors.New("disk read failure")
	spy.openHook = func(_ context.Context, path string) (io.ReadCloser, bool, error) {
		if path == ".gitignore" {
			return &failingReadCloser{readErr: ioBoom}, true, nil
		}
		return nil, false, nil
	}
	if _, err := src.ReadIgnoreFile(ctx, ".gitignore"); !errors.Is(err, ioBoom) {
		t.Fatalf("expected read error %v, got %v", ioBoom, err)
	}
	// Oversized stream without Stat() drains remaining tail to record exact single-instance ActualSize.
	const wantStreamSize = int64(gitignore.MaxIgnoreSourceSize) + 10
	spy.lstatHook = func(_ context.Context, path string) (worktree.WorkspaceEntry, bool, error) {
		if path == "huge/.gitignore" {
			return worktree.WorkspaceEntry{Name: ".gitignore", Path: path, Kind: worktree.KindRegular, Size: 5}, true, nil
		}
		return worktree.WorkspaceEntry{}, false, nil
	}
	spy.openHook = func(_ context.Context, path string) (io.ReadCloser, bool, error) {
		if path == "huge/.gitignore" {
			return &syntheticStreamReadCloser{totalLen: wantStreamSize, fillByte: 'a'}, true, nil
		}
		return nil, false, nil
	}
	hugeRes, err := src.ReadIgnoreFile(ctx, "huge/.gitignore")
	spy.lstatHook = nil
	spy.openHook = nil
	if err != nil || !hugeRes.Available || hugeRes.ActualSize != wantStreamSize || hugeRes.Data != nil {
		t.Fatalf("oversized non-Stat stream = (avail=%v, actual=%d, dataLen=%d, err=%v), want (true, %d, nil, nil)",
			hugeRes.Available, hugeRes.ActualSize, len(hugeRes.Data), err, wantStreamSize)
	}

	closeBoom := errors.New("close failure")
	spy.openHook = func(_ context.Context, path string) (io.ReadCloser, bool, error) {
		if path == ".gitignore" {
			return &failingReadCloser{r: strings.NewReader("*.a\n"), closeErr: closeBoom}, true, nil
		}
		return nil, false, nil
	}
	if _, err := src.ReadIgnoreFile(ctx, ".gitignore"); !errors.Is(err, closeBoom) {
		t.Fatalf("expected close error %v, got %v", closeBoom, err)
	}
	spy.openHook = nil

	// CheckAncestorDir: missing and regular directories succeed; in-root symlinks fail with ErrNoEntry carrying ancestor;
	// root-escaping symlinks fail with ErrOutsideRoot carrying subjectPath (REQ-worktree-rules-ignore-leading-link).
	if err := ac.CheckAncestorDir(ctx, "nonexistent-dir", "nonexistent-dir/file.txt"); err != nil {
		t.Fatalf("missing ancestor error = %v, want nil", err)
	}
	if err := ac.CheckAncestorDir(ctx, "targetdir", "targetdir/file.txt"); err != nil {
		t.Fatalf("directory ancestor error = %v, want nil", err)
	}
	for _, inRootLink := range []string{"inroot-link", "dangling-link"} {
		err := ac.CheckAncestorDir(ctx, inRootLink, inRootLink+"/sub/file.txt")
		var wsErr *worktree.WorkspaceError
		if !errors.Is(err, worktree.ErrNoEntry) || !errors.As(err, &wsErr) || wsErr.Path != inRootLink {
			t.Fatalf("CheckAncestorDir(%s) = %v (%+v), want ErrNoEntry with Path=%q", inRootLink, err, wsErr, inRootLink)
		}
	}
	for _, escLink := range []string{"escape-rel", "escape-abs", "chain-link"} {
		subj := escLink + "/sub/file.txt"
		err := ac.CheckAncestorDir(ctx, escLink, subj)
		var wsErr *worktree.WorkspaceError
		if !errors.Is(err, worktree.ErrOutsideRoot) || !errors.As(err, &wsErr) || wsErr.Path != subj {
			t.Fatalf("CheckAncestorDir(%s) = %v (%+v), want ErrOutsideRoot with Path=%q", escLink, err, wsErr, subj)
		}
	}

	if spy.writeCount() != 0 {
		t.Fatalf("unexpected workspace writes during evaluation: %d", spy.writeCount())
	}

	// Single-instance size: if Lstat observed an oversized size right before Open read a small 6-byte file,
	// ActualSize comes strictly from the opened handle rather than mixing Lstat's size.
	spy.lstatHook = func(_ context.Context, path string) (worktree.WorkspaceEntry, bool, error) {
		if path == "race-size/.gitignore" {
			return worktree.WorkspaceEntry{
				Name: ".gitignore",
				Path: path,
				Kind: worktree.KindRegular,
				Size: uint64(gitignore.MaxIgnoreSourceSize + 500),
			}, true, nil
		}
		return worktree.WorkspaceEntry{}, false, nil
	}
	spy.openHook = func(_ context.Context, path string) (io.ReadCloser, bool, error) {
		if path == "race-size/.gitignore" {
			return io.NopCloser(strings.NewReader("*.log\n")), true, nil
		}
		return nil, false, nil
	}
	raceSizeRes, err := src.ReadIgnoreFile(ctx, "race-size/.gitignore")
	spy.lstatHook = nil
	spy.openHook = nil
	if err != nil || !raceSizeRes.Available || raceSizeRes.ActualSize != 6 {
		t.Fatalf("single-instance ActualSize = (%+v, %v), want ActualSize=6", raceSizeRes, err)
	}

	// Multi-hop symlink chain where first symlink stays inside root ("hop1" -> "hopdir") and second symlink
	// leaves root ("hopdir/hop2" -> "../../outside") must report ErrOutsideRoot on subjectPath!
	mustMkdirWS(t, ws, "hopdir")
	mustSymlinkWS(t, ws, "hop1", "hopdir")
	mustSymlinkWS(t, ws, "hopdir/hop2", "../../outside")
	chainSubj := "hop1/hop2/secret.txt"
	chainErr := ac.CheckAncestorDir(ctx, "hop1", chainSubj)
	var chainWSErr *worktree.WorkspaceError
	if !errors.Is(chainErr, worktree.ErrOutsideRoot) || !errors.As(chainErr, &chainWSErr) || chainWSErr.Path != chainSubj {
		t.Fatalf("multi-hop escaping symlink = %v (%+v), want ErrOutsideRoot with Path=%q", chainErr, chainWSErr, chainSubj)
	}
}

func TestIndexAndObjectTreeSources(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-tree-source",
		"REQ-worktree-rules-ignore-fallback",
		"REQ-worktree-rules-blob-source",
		"REQ-worktree-rules-nonblob",
		"REQ-worktree-rules-ignore-read-failure",
	)

	assertPanics(t, func() {
		_ = gitignore.IndexSkipWorktreeSource(nil, nil)
	})
	assertPanics(t, func() {
		_ = gitignore.IndexTreeSource(nil, nil)
	})

	ctx := context.Background()
	objs := newMemObjectStore(object.SHA1)
	skipBlob := mustBlob(t, objs, "*.skip\n")
	liveBlob := mustBlob(t, objs, "*.live\n")
	symBlob := mustBlob(t, objs, "*.from-symlink-blob\n")
	sparseSubTree := mustBuildTree(t, objs,
		pathBlobSpec{path: ".gitignore", mode: object.ModeRegular, content: "*.sparse\n"},
		pathBlobSpec{path: "deep/.gitignore", mode: object.ModeExecutable, content: "*.deep\n"},
	)

	// Non-blob object stored under an index entry ID must be treated as unavailable (REQ-worktree-rules-nonblob).
	nonBlobTree := mustBuildTree(t, objs, pathBlobSpec{path: "f.txt", content: "x"})
	commitIdent := object.Identity{Name: "T", Email: "t@e", When: object.RecordedTime{Seconds: 1700000000}}
	commitObj, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      nonBlobTree,
		Author:    commitIdent,
		Committer: commitIdent,
		Message:   object.NewStringContent("msg\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	objs.put(t, commitObj)

	idx, err := index.NewFromOrderedEntries(object.SHA1, 3, []index.Entry{
		{Path: ".gitignore", Mode: object.ModeRegular, ID: liveBlob.ID(), Stage: index.StageMerged},
		{Path: "conflict/.gitignore", Mode: object.ModeRegular, ID: skipBlob.ID(), Stage: index.StageOurs, Flags: index.Flags{SkipWorktree: true}},
		{Path: "gitlink/.gitignore", Mode: object.ModeGitlink, ID: commitObj.ID(), Stage: index.StageMerged, Flags: index.Flags{SkipWorktree: true}},
		{Path: "nonblob/.gitignore", Mode: object.ModeRegular, ID: nonBlobTree.ID(), Stage: index.StageMerged, Flags: index.Flags{SkipWorktree: true}},
		{Path: "skip/.gitignore", Mode: object.ModeRegular, ID: skipBlob.ID(), Stage: index.StageMerged, Flags: index.Flags{SkipWorktree: true}},
		{Path: "sparse/", Mode: object.ModeDir, ID: sparseSubTree.ID(), Stage: index.StageMerged, Flags: index.Flags{SkipWorktree: true}},
		{Path: "symlink/.gitignore", Mode: object.ModeSymlink, ID: symBlob.ID(), Stage: index.StageMerged, Flags: index.Flags{SkipWorktree: true}},
	}, true, nil)
	if err != nil {
		t.Fatalf("NewFromOrderedEntries: %v", err)
	}

	skipSrc := gitignore.IndexSkipWorktreeSource(index.NewReader(idx), objs)
	allIdxSrc := gitignore.IndexTreeSource(index.NewReader(idx), objs)

	// Stage-0 without SkipWorktree is ignored by IndexSkipWorktreeSource but read by IndexTreeSource.
	if res, err := skipSrc.ReadIgnoreFile(ctx, ".gitignore"); err != nil || res.Available {
		t.Fatalf("IndexSkipWorktreeSource(non-skip) = (%+v, %v), want unavailable", res, err)
	}
	if res, err := allIdxSrc.ReadIgnoreFile(ctx, ".gitignore"); err != nil || !res.Available || string(res.Data) != "*.live\n" {
		t.Fatalf("IndexTreeSource(non-skip) = (%+v, %v)", res, err)
	}

	// Stage-0 with SkipWorktree (including symlink mode storing pattern text!) is read cleanly.
	if res, err := skipSrc.ReadIgnoreFile(ctx, "skip/.gitignore"); err != nil || !res.Available || string(res.Data) != "*.skip\n" {
		t.Fatalf("IndexSkipWorktreeSource(skip) = (%+v, %v)", res, err)
	}
	if res, err := skipSrc.ReadIgnoreFile(ctx, "symlink/.gitignore"); err != nil || !res.Available || string(res.Data) != "*.from-symlink-blob\n" {
		t.Fatalf("IndexSkipWorktreeSource(symlink blob) = (%+v, %v)", res, err)
	}

	// Sparse directory entries resolve nested .gitignore blobs through objs.
	if res, err := skipSrc.ReadIgnoreFile(ctx, "sparse/.gitignore"); err != nil || !res.Available || string(res.Data) != "*.sparse\n" {
		t.Fatalf("IndexSkipWorktreeSource(sparse/.gitignore) = (%+v, %v)", res, err)
	}
	if res, err := skipSrc.ReadIgnoreFile(ctx, "sparse/deep/.gitignore"); err != nil || !res.Available || string(res.Data) != "*.deep\n" {
		t.Fatalf("IndexSkipWorktreeSource(sparse/deep/.gitignore) = (%+v, %v)", res, err)
	}

	// Conflicted stage-2, gitlink, and non-blob entries contribute no rule file.
	for _, unavailPath := range []string{"conflict/.gitignore", "gitlink/.gitignore", "nonblob/.gitignore", "absent/.gitignore"} {
		if res, err := skipSrc.ReadIgnoreFile(ctx, unavailPath); err != nil || res.Available {
			t.Fatalf("skipSrc(%s) = (%+v, %v), want unavailable", unavailPath, res, err)
		}
		if res, err := allIdxSrc.ReadIgnoreFile(ctx, unavailPath); err != nil || res.Available {
			t.Fatalf("allIdxSrc(%s) = (%+v, %v), want unavailable", unavailPath, res, err)
		}
	}

	// IndexSnapshotSource and IndexSnapshotSkipWorktreeSource handle nil snapshots and deep-clone entries.
	if res, err := gitignore.IndexSnapshotSource(nil, objs).ReadIgnoreFile(ctx, ".gitignore"); err != nil || res.Available {
		t.Fatalf("IndexSnapshotSource(nil) = (%+v, %v), want unavailable", res, err)
	}
	if res, err := gitignore.IndexSnapshotSkipWorktreeSource(nil, objs).ReadIgnoreFile(ctx, "skip/.gitignore"); err != nil || res.Available {
		t.Fatalf("IndexSnapshotSkipWorktreeSource(nil) = (%+v, %v), want unavailable", res, err)
	}
	mutIdx := idx.Clone()
	snapAllSrc := gitignore.IndexSnapshotSource(mutIdx, objs)
	snapSkipSrc := gitignore.IndexSnapshotSkipWorktreeSource(mutIdx, objs)
	if _, err := mutIdx.Remove(".gitignore", "skip/.gitignore"); err != nil {
		t.Fatal(err)
	}
	if res, err := snapAllSrc.ReadIgnoreFile(ctx, ".gitignore"); err != nil || !res.Available || string(res.Data) != "*.live\n" {
		t.Fatalf("IndexSnapshotSource after caller mutation = (%+v, %v)", res, err)
	}
	if res, err := snapSkipSrc.ReadIgnoreFile(ctx, "skip/.gitignore"); err != nil || !res.Available || string(res.Data) != "*.skip\n" {
		t.Fatalf("IndexSnapshotSkipWorktreeSource after caller mutation = (%+v, %v)", res, err)
	}

	// Absent index snapshot returns unavailable; nil object.Reader returns ErrCapabilityUnavailable; index read error propagates.
	absentIdxSrc := gitignore.IndexSkipWorktreeSource(index.NewReader(nil), objs)
	if res, err := absentIdxSrc.ReadIgnoreFile(ctx, "skip/.gitignore"); err != nil || res.Available {
		t.Fatalf("absent index = (%+v, %v)", res, err)
	}
	noObjsSrc := gitignore.IndexSkipWorktreeSource(index.NewReader(idx), nil)
	if _, err := noObjsSrc.ReadIgnoreFile(ctx, "skip/.gitignore"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil object.Reader = %v, want ErrCapabilityUnavailable", err)
	}
	idxBoom := errors.New("corrupt index")
	errIdxSrc := gitignore.IndexTreeSource(errIndexReader{format: object.SHA1, err: idxBoom}, objs)
	if _, err := errIdxSrc.ReadIgnoreFile(ctx, ".gitignore"); !errors.Is(err, idxBoom) {
		t.Fatalf("index error = %v, want %v", err, idxBoom)
	}

	// ObjectTreeSource: walks ModeDir subtrees, reads blob modes (including ModeSymlink), skips non-tree intermediates and non-blobs.
	rootTree := mustBuildTree(t, objs,
		pathBlobSpec{path: ".gitignore", mode: object.ModeRegular, content: "*.root\n"},
		pathBlobSpec{path: "a/b/.gitignore", mode: object.ModeSymlink, content: "*.symtree\n"},
		pathBlobSpec{path: "file-as-dir", mode: object.ModeRegular, content: "not a tree"},
		pathBlobSpec{path: "dir-as-leaf/.gitignore/child", mode: object.ModeRegular, content: "x"},
	)
	lazyRoot, err := object.NewLazyObject(rootTree.ID(), object.KindTree, nil, objs)
	if err != nil {
		t.Fatalf("NewLazyObject: %v", err)
	}
	treeSrc := gitignore.ObjectTreeSource(lazyRoot.(object.Tree), nil) // uses BoundReader on lazyRoot
	if res, err := treeSrc.ReadIgnoreFile(ctx, ".gitignore"); err != nil || !res.Available || string(res.Data) != "*.root\n" {
		t.Fatalf("ObjectTreeSource(.gitignore) = (%+v, %v)", res, err)
	}
	if res, err := treeSrc.ReadIgnoreFile(ctx, "a/b/.gitignore"); err != nil || !res.Available || string(res.Data) != "*.symtree\n" {
		t.Fatalf("ObjectTreeSource(a/b/.gitignore) = (%+v, %v)", res, err)
	}
	for _, unavail := range []string{"missing/.gitignore", "file-as-dir/.gitignore", "dir-as-leaf/.gitignore"} {
		if res, err := treeSrc.ReadIgnoreFile(ctx, unavail); err != nil || res.Available {
			t.Fatalf("ObjectTreeSource(%s) = (%+v, %v), want unavailable", unavail, res, err)
		}
	}
	if res, err := gitignore.ObjectTreeSource(nil, objs).ReadIgnoreFile(ctx, ".gitignore"); err != nil || res.Available {
		t.Fatalf("ObjectTreeSource(nil) = (%+v, %v), want unavailable", res, err)
	}

	// Object read failure propagates rather than treating missing object as empty.
	objBoom := errors.New("pack read error")
	objs.setErr(skipBlob.ID(), objBoom)
	if _, err := skipSrc.ReadIgnoreFile(ctx, "skip/.gitignore"); !errors.Is(err, objBoom) {
		t.Fatalf("expected object read error %v, got %v", objBoom, err)
	}

	// Oversized blob with declared Size() > MaxIgnoreSourceSize skips Open() and
	// reports its declared raw length with nil Data.
	hugeBlobID, err := object.ParseID(object.SHA1, strings.Repeat("b", 40))
	if err != nil {
		t.Fatal(err)
	}
	const hugeBlobLen = int64(gitignore.MaxIgnoreSourceSize) + 2
	declaredOpened := false
	hugeBlob := syntheticLargeBlob{
		id:       hugeBlobID,
		totalLen: hugeBlobLen,
		fillByte: 'a',
		opened:   &declaredOpened,
	}
	hugeEntry, err := object.NewEntry(".gitignore", object.ModeRegular, hugeBlob)
	if err != nil {
		t.Fatal(err)
	}
	hugeTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{hugeEntry})
	if err != nil {
		t.Fatal(err)
	}
	hugeBlobRes, err := gitignore.ObjectTreeSource(hugeTree, singleBlobReader{blob: hugeBlob}).ReadIgnoreFile(ctx, ".gitignore")
	if err != nil || !hugeBlobRes.Available || hugeBlobRes.Data != nil || declaredOpened {
		t.Fatalf("declared-oversized blob ReadIgnoreFile = (%+v, opened=%v, err=%v), want nil Data and skipped Open", hugeBlobRes, declaredOpened, err)
	}
	effSz, exceeded := gitignore.EffectiveSourceSize(hugeBlobRes.Data, hugeBlobRes.ActualSize)
	if !exceeded || effSz != hugeBlobLen {
		t.Fatalf("EffectiveSourceSize on oversized blob = (%d, %v), want (%d, true)", effSz, exceeded, hugeBlobLen)
	}

	// Lying-Size blob (Size() <= MaxIgnoreSourceSize while stream delivers > MaxIgnoreSourceSize)
	// drains the stream tail, releases the buffer (Data == nil), and reports true streamed length.
	lyingOpened := false
	lyingBlob := syntheticLargeBlob{
		id:           hugeBlobID,
		declaredSize: 16,
		totalLen:     hugeBlobLen,
		fillByte:     'a',
		opened:       &lyingOpened,
	}
	lyingEntry, err := object.NewEntry(".gitignore", object.ModeRegular, lyingBlob)
	if err != nil {
		t.Fatal(err)
	}
	lyingTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{lyingEntry})
	if err != nil {
		t.Fatal(err)
	}
	lyingRes, err := gitignore.ObjectTreeSource(lyingTree, singleBlobReader{blob: lyingBlob}).ReadIgnoreFile(ctx, ".gitignore")
	if err != nil || !lyingRes.Available || lyingRes.Data != nil || !lyingOpened {
		t.Fatalf("lying-size oversized blob ReadIgnoreFile = (%+v, opened=%v, err=%v), want nil Data and drained Open", lyingRes, lyingOpened, err)
	}
	effLying, exLying := gitignore.EffectiveSourceSize(lyingRes.Data, lyingRes.ActualSize)
	if !exLying || effLying != hugeBlobLen {
		t.Fatalf("EffectiveSourceSize on lying-size blob = (%d, %v), want (%d, true)", effLying, exLying, hugeBlobLen)
	}
}

func TestFallbackBytesAndExternalSources(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-sources",
		"REQ-worktree-rules-fallback",
		"REQ-worktree-rules-ignore-file-order",
		"REQ-worktree-rules-optional",
		"REQ-worktree-rules-value-stable",
	)

	ctx := context.Background()

	// BytesTreeSource deep-clones caller buffers and returned slices.
	rawBuf := []byte("*.gen\n")
	inMap := map[string]gitignore.ByteTreeEntry{
		".gitignore":     {Data: rawBuf},
		"dir/.gitignore": {IsDir: true},
	}
	bTree := gitignore.BytesTreeSource(inMap)
	rawBuf[0] = '#'
	delete(inMap, ".gitignore")

	r1, err := bTree.ReadIgnoreFile(ctx, ".gitignore")
	if err != nil || !r1.Available || string(r1.Data) != "*.gen\n" {
		t.Fatalf("BytesTreeSource after caller mutation = (%+v, %v)", r1, err)
	}
	r1.Data[0] = '!'
	r2, err := bTree.ReadIgnoreFile(ctx, ".gitignore")
	if err != nil || string(r2.Data) != "*.gen\n" {
		t.Fatalf("BytesTreeSource after result mutation = (%+v, %v)", r2, err)
	}

	// FallbackTreeSource: directory stops fallback; oversized emits diagnostic and falls back; read error aborts immediately.
	tier1 := gitignore.TreeSourceFunc(func(_ context.Context, rel string) (gitignore.TreeResult, error) {
		switch rel {
		case "oversized/.gitignore":
			return gitignore.TreeResult{
				Available:  true,
				Data:       []byte("*.big\n"),
				ActualSize: gitignore.MaxIgnoreSourceSize + 1,
			}, nil
		case "dir/.gitignore":
			return gitignore.TreeResult{Available: true}, nil
		case "err/.gitignore":
			return gitignore.TreeResult{}, errors.New("tier1 storage failure")
		default:
			return gitignore.TreeResult{Available: false}, nil
		}
	})
	tier2CalledForDir := false
	tier2CalledForErr := false
	tier2 := gitignore.TreeSourceFunc(func(_ context.Context, rel string) (gitignore.TreeResult, error) {
		switch rel {
		case "dir/.gitignore":
			tier2CalledForDir = true
		case "err/.gitignore":
			tier2CalledForErr = true
		}
		return gitignore.TreeResult{
			Available:  true,
			Data:       []byte("*.fallback\n"),
			ActualSize: 11,
		}, nil
	})
	fb := gitignore.FallbackTreeSource(nil, tier1, tier2)

	ovRes, err := fb.ReadIgnoreFile(ctx, "oversized/.gitignore")
	if err != nil || !ovRes.Available || string(ovRes.Data) != "*.fallback\n" || len(ovRes.Diagnostics) != 1 {
		t.Fatalf("oversized fallback = (%+v, %v)", ovRes, err)
	}
	if ovRes.Diagnostics[0] != (gitignore.Diagnostic{
		Kind:       gitignore.DiagOversizedSource,
		SourceKind: gitignore.SourceTree,
		Source:     "oversized/.gitignore",
		Size:       gitignore.MaxIgnoreSourceSize + 1,
		Limit:      gitignore.MaxIgnoreSourceSize,
	}) {
		t.Fatalf("oversized diagnostic = %+v", ovRes.Diagnostics[0])
	}

	dirStopRes, err := fb.ReadIgnoreFile(ctx, "dir/.gitignore")
	if err != nil || !dirStopRes.Available || len(dirStopRes.Data) != 0 || tier2CalledForDir {
		t.Fatalf("directory fallback stop = (%+v, %v), tier2Called=%v", dirStopRes, err, tier2CalledForDir)
	}

	if _, err := fb.ReadIgnoreFile(ctx, "err/.gitignore"); err == nil || tier2CalledForErr {
		t.Fatalf("read error fallback = %v, tier2Called=%v (must abort immediately)", err, tier2CalledForErr)
	}

	// External sources: NewBytesSource, NewSource, ExpandExternalEntries.
	assertPanics(t, func() {
		_ = gitignore.NewSource(gitignore.SourceExternal, "bad", nil)
	})
	extRaw := []byte("*.user\n")
	userSrc := gitignore.NewBytesSource(gitignore.SourceUser, "xdg/git/ignore", extRaw)
	extRaw[0] = '#'
	sd, err := userSrc.ReadSource(ctx)
	if err != nil || !sd.Present || !bytes.Equal(sd.Data, []byte("*.user\n")) {
		t.Fatalf("NewBytesSource ReadSource = (%+v, %v)", sd, err)
	}

	dynExt := gitignore.NewSource(gitignore.SourceExternal, "dyn-ext", func(_ context.Context) (gitignore.SourceData, error) {
		return gitignore.SourceData{Present: true, Data: []byte("*.dyn\n"), ActualSize: 6}, nil
	})
	dsd, err := dynExt.ReadSource(ctx)
	if err != nil || !dsd.Present || string(dsd.Data) != "*.dyn\n" {
		t.Fatalf("NewSource ReadSource = (%+v, %v)", dsd, err)
	}

	localSrc := gitignore.NewBytesSource(gitignore.SourceLocal, "info/exclude", []byte("*.local\n"))
	beforeSrc := gitignore.NewBytesSource(gitignore.SourceExternal, "before.ignore", []byte("*.before\n"))
	afterSrc := gitignore.NewBytesSource(gitignore.SourceExternal, "after.ignore", []byte("*.after\n"))

	expanded := gitignore.ExpandExternalEntries([]gitignore.ExternalEntry{
		{},
		gitignore.ExplicitExternal(nil),
		gitignore.ExplicitExternal(beforeSrc),
		gitignore.StandardExcludes(),
		gitignore.ExplicitExternal(afterSrc),
	}, userSrc, localSrc)
	if len(expanded) != 4 ||
		expanded[0].Name() != "before.ignore" ||
		expanded[1].Name() != "xdg/git/ignore" ||
		expanded[2].Name() != "info/exclude" ||
		expanded[3].Name() != "after.ignore" {
		t.Fatalf("ExpandExternalEntries order mismatch: %v", []string{
			expanded[0].Name(), expanded[1].Name(), expanded[2].Name(), expanded[3].Name(),
		})
	}

	onlyLocal := gitignore.ExpandExternalEntries([]gitignore.ExternalEntry{gitignore.StandardExcludes()}, nil, localSrc)
	if len(onlyLocal) != 1 || onlyLocal[0].Name() != "info/exclude" {
		t.Fatalf("ExpandExternalEntries(nil userSource) = %v", onlyLocal)
	}

	// ExternalEntry accessors and invalid SourceKind checks.
	stdEntry := gitignore.StandardExcludes()
	if !stdEntry.IsStandard() || stdEntry.Source() != nil {
		t.Fatalf("StandardExcludes accessors = (%v, %v)", stdEntry.IsStandard(), stdEntry.Source())
	}
	expEntry := gitignore.ExplicitExternal(beforeSrc)
	if expEntry.IsStandard() || expEntry.Source() == nil || expEntry.Source().Name() != "before.ignore" {
		t.Fatalf("ExplicitExternal accessors = (%v, %v)", expEntry.IsStandard(), expEntry.Source())
	}
	if _, err := gitignore.NewBytesSource(gitignore.SourceKind(0), "bad", []byte("*.o\n")).ReadSource(ctx); err == nil {
		t.Fatal("expected error on unset SourceKind(0) in NewBytesSource")
	}
}
