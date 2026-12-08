package blame_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	pblame "github.com/greatliontech/git-go/porcelain/blame"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	revblame "github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func buildBlameCommit(t testing.TB, ctx context.Context, objs object.Store, path, content string, parents []object.Commit, ts int64) (object.Commit, object.Tree) {
	t.Helper()
	b, err := object.NewBlob(ctx, objs.Format(), object.NewStringContent(content))
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}
	ent, err := object.NewEntry(path, object.ModeRegular, b)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := object.NewTree(ctx, objs.Format(), []object.Entry{ent})
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, tr); err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{
		Name:  "Test User",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: ts, OffsetMinutes: 0},
	}
	cm, err := object.NewCommit(ctx, objs.Format(), object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("commit\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, cm); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(cm, objs).(object.Commit), object.BindReader(tr, objs).(object.Tree)
}

type blamePureObjReader struct {
	r object.Reader
}

func (p blamePureObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return p.r.Object(ctx, id)
}

type blamePureRefReader struct {
	r reference.Reader
}

func (p blamePureRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return p.r.Lookup(ctx, name)
}

type blameDecoratedWorkspace struct {
	inner worktree.Workspace
}

func (w blameDecoratedWorkspace) UnwrapWorkspace() worktree.Workspace { return w.inner }
func (w blameDecoratedWorkspace) Properties() worktree.WorkspaceProperties {
	return w.inner.Properties()
}

func (w blameDecoratedWorkspace) Lstat(ctx context.Context, path string) (worktree.WorkspaceEntry, error) {
	return w.inner.Lstat(ctx, path)
}

func (w blameDecoratedWorkspace) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return w.inner.Open(ctx, path)
}

func (w blameDecoratedWorkspace) ReadFile(ctx context.Context, path string) ([]byte, error) {
	return w.inner.ReadFile(ctx, path)
}

func (w blameDecoratedWorkspace) Readlink(ctx context.Context, path string) (string, error) {
	return w.inner.Readlink(ctx, path)
}

func (w blameDecoratedWorkspace) ReadDir(ctx context.Context, path string) ([]worktree.WorkspaceEntry, error) {
	return w.inner.ReadDir(ctx, path)
}

func (w blameDecoratedWorkspace) WriteFile(ctx context.Context, path string, r io.Reader, opts worktree.WriteOptions) error {
	return w.inner.WriteFile(ctx, path, r, opts)
}

func (w blameDecoratedWorkspace) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	return w.inner.PutSymlink(ctx, path, target, replace)
}

func (w blameDecoratedWorkspace) MkdirAll(ctx context.Context, path string) error {
	return w.inner.MkdirAll(ctx, path)
}

func (w blameDecoratedWorkspace) Remove(ctx context.Context, path string) error {
	return w.inner.Remove(ctx, path)
}

func TestBlameWorktreeInboundFilterAndUncommittedOrigin(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-blame-uncommitted", "REQ-blame-inputs", "REQ-blame-path-error")
	ctx := context.Background()

	if _, err := pblame.ForRepository(nil); !errors.Is(err, revblame.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := pblame.ForWorktree(nil); !errors.Is(err, revblame.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := pblame.ForStores(nil, nil, object.FormatUnset); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ForStores(nil, nil, FormatUnset) = %v, want object.ErrCapabilityUnavailable", err)
	}

	objs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr2)
	}
	c1, _ := buildBlameCommit(t, ctx, objs, "f.txt", "line1\nline2\n", nil, 1_700_000_000)
	c2, tr2 := buildBlameCommit(t, ctx, objs, "f.txt", "line1\nline2-c2\n", []object.Commit{c1}, 1_700_000_060)

	mainRef := reference.MustNewName("refs/heads/main")
	_, _ = refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(c2.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
		},
	})

	idxStore, storeErr3 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	initIdx := index.New(object.SHA1)
	_ = initIdx.LoadTree(ctx, tr2)
	snap, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, snap, initIdx)

	ws, err := worktree.NewTreeWorkspace(object.SHA1, tr2, objs)
	if err != nil {
		t.Fatal(err)
	}
	// Write CRLF workspace content with line1 unchanged (after CRLF->LF clean filter) and line3 dirty!
	if err := ws.WriteFile(ctx, "f.txt", strings.NewReader("line1\r\nline2-c2\r\ndirty-line3\r\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	crlfCleanFilter := worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		if req.Direction != worktree.FilterClean {
			t.Fatalf("expected FilterClean, got %v", req.Direction)
		}
		raw, rErr := io.ReadAll(src)
		if rErr != nil {
			return nil, rErr
		}
		return io.NopCloser(bytes.NewReader(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")))), nil
	})

	// Configure Filter on Worktree itself (leaving WorktreeRequest.Filter nil) so
	// BlameWorktree exercises automatic wt.Filter() fallback (`REQ-blame-uncommitted`).
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		Filter:  crlfCleanFilter,
	})
	if err != nil {
		t.Fatal(err)
	}
	wtTarget, err := pblame.ForWorktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	if !wtTarget.Valid() || wtTarget.Format() != object.SHA1 || wtTarget.Worktree() != wt || wtTarget.Objects() == nil || wtTarget.References() == nil || wtTarget.Index() == nil || wtTarget.Workspace() == nil || wtTarget.Filter() == nil {
		t.Fatalf("unexpected wtTarget accessors: Valid=%v Format=%v", wtTarget.Valid(), wtTarget.Format())
	}

	res, err := pblame.Worktree(ctx, wtTarget, pblame.WorktreeRequest{
		Path:    "f.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	if err != nil {
		t.Fatalf("BlameWorktree: %v", err)
	}
	if len(res.Ranges) != 3 {
		t.Fatalf("Ranges = %+v, want 3 ranges (c1, c2, uncommitted)", res.Ranges)
	}
	// Line 0 -> c1 (not uncommitted, because inbound CRLF->LF clean filter matched stored LF!)
	if res.Ranges[0].Uncommitted || res.Ranges[0].CommitID != c1.ID() {
		t.Fatalf("range[0] = %+v, want c1 %s", res.Ranges[0], c1.ID())
	}
	// Line 1 -> c2
	if res.Ranges[1].Uncommitted || res.Ranges[1].CommitID != c2.ID() {
		t.Fatalf("range[1] = %+v, want c2 %s", res.Ranges[1], c2.ID())
	}
	// Line 2 -> synthetic uncommitted origin (Uncommitted == true, CommitID unset!)
	if !res.Ranges[2].Uncommitted || res.Ranges[2].CommitID.IsSet() {
		t.Fatalf("range[2] = %+v, want Uncommitted=true with zero CommitID", res.Ranges[2])
	}

	// Absent path fails with ErrPathUnavailable.
	if _, err := pblame.OpenWorktree(ctx, wtTarget, pblame.WorktreeRequest{
		Path:    "absent.txt",
		Options: pblame.DefaultWorktreeOptions(),
	}); !errors.Is(err, revblame.ErrPathUnavailable) {
		t.Fatalf("expected ErrPathUnavailable for absent path, got %v", err)
	}

	// REQ-blame-precedence: invalid Path / Options / ContentsMode fail BEFORE ctx.Err() on a canceled context.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := pblame.Worktree(canceledCtx, wtTarget, pblame.WorktreeRequest{
		Path:    "../escape",
		Options: pblame.DefaultWorktreeOptions(),
	}); !errors.Is(err, revblame.ErrInvalidOptions) {
		t.Fatalf("BlameWorktree(canceledCtx, invalid Path) = %v, want ErrInvalidOptions before context.Canceled", err)
	}
	badOpts := pblame.DefaultWorktreeOptions()
	badOpts.MoveScore = -1
	if _, err := pblame.Worktree(canceledCtx, wtTarget, pblame.WorktreeRequest{
		Path:    "f.txt",
		Options: badOpts,
	}); !errors.Is(err, revblame.ErrInvalidOptions) {
		t.Fatalf("BlameWorktree(canceledCtx, invalid MoveScore) = %v, want ErrInvalidOptions before context.Canceled", err)
	}
	for _, badMode := range []object.Mode{object.ModeDir, object.ModeGitlink, object.Mode(0o123456)} {
		if _, err := pblame.Worktree(canceledCtx, wtTarget, pblame.WorktreeRequest{
			Path:         "f.txt",
			Contents:     strings.NewReader("x\n"),
			ContentsMode: badMode,
			Options:      pblame.DefaultWorktreeOptions(),
		}); !errors.Is(err, revblame.ErrInvalidOptions) {
			t.Fatalf("BlameWorktree(ContentsMode=%v) = %v, want ErrInvalidOptions", badMode, err)
		}
	}
	noWSTarget, err := pblame.ForStores(objs, refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	// Bare repository / store-only target (Workspace == nil && Contents == nil)
	// blames the committed file at HEAD (`c2`) without requiring a Workspace!
	bareRepo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	repoTarget, err := pblame.ForRepository(bareRepo)
	if err != nil {
		t.Fatal(err)
	}
	bareRes, err := pblame.Worktree(ctx, repoTarget, pblame.WorktreeRequest{
		Path:    "f.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	if err != nil || len(bareRes.Ranges) != 2 || bareRes.Ranges[0].CommitID != c1.ID() || bareRes.Ranges[1].CommitID != c2.ID() || bareRes.Ranges[0].Uncommitted || bareRes.Ranges[1].Uncommitted {
		t.Fatalf("Worktree(ForRepository bare committed HEAD) = (%+v, %v), want [c1, c2]", bareRes, err)
	}
	// Uncommitted-only fields without Workspace or Contents fail with ErrInvalidOptions before ctx.Err().
	if _, err := pblame.Worktree(canceledCtx, noWSTarget, pblame.WorktreeRequest{
		Path:         "f.txt",
		AllowNewPath: true,
		Options:      pblame.DefaultWorktreeOptions(),
	}); !errors.Is(err, revblame.ErrInvalidOptions) {
		t.Fatalf("Worktree(AllowNewPath with nil Contents and nil Workspace) = %v, want ErrInvalidOptions", err)
	}
	if (pblame.Target{}).HeadRef().String() != "HEAD" || noWSTarget.WithHeadRef(reference.Name{}).HeadRef().String() != "HEAD" {
		t.Fatalf("expected zero Target.HeadRef and WithHeadRef(zero) to normalize to HEAD")
	}

	// ContentsMode: ModeExecutable applies FilterClean; ModeSymlink skips FilterClean!
	filterCalls := 0
	countingFilter := worktree.FilterFunc(func(_ context.Context, _ worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		filterCalls++
		raw, rErr := io.ReadAll(src)
		if rErr != nil {
			return nil, rErr
		}
		return io.NopCloser(bytes.NewReader(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")))), nil
	})
	execRes, err := pblame.Worktree(ctx, wtTarget, pblame.WorktreeRequest{
		Path:         "f.txt",
		Contents:     strings.NewReader("line1\r\nexec-line\r\n"),
		ContentsMode: object.ModeExecutable,
		Filter:       countingFilter,
		Options:      pblame.DefaultWorktreeOptions(),
	})
	if err != nil || filterCalls != 1 || len(execRes.Ranges) != 2 || execRes.Ranges[0].CommitID != c1.ID() {
		t.Fatalf("ContentsMode=ModeExecutable = (%+v, %v), filterCalls=%d", execRes, err, filterCalls)
	}

	if _, err := pblame.Worktree(ctx, wtTarget, pblame.WorktreeRequest{
		Path:         "f.txt",
		Contents:     strings.NewReader("target/path\r\n"),
		ContentsMode: object.ModeSymlink,
		Filter:       countingFilter,
		Options:      pblame.DefaultWorktreeOptions(),
	}); err != nil {
		t.Fatalf("ContentsMode=ModeSymlink failed: %v", err)
	}
	if filterCalls != 1 {
		t.Fatalf("expected ModeSymlink to skip FilterClean, filterCalls=%d want 1", filterCalls)
	}

	// Conflicted merge where `new-merge.txt` is absent from HEAD (`c2`) and present ONLY at higher stage 3 in index + MERGE_HEAD!
	cTheirs, _ := buildBlameCommit(t, ctx, objs, "new-merge.txt", "from-theirs\n", []object.Commit{c1}, 1_700_000_120)
	_, _ = refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("MERGE_HEAD"), New: reference.SetDirect(cTheirs.ID())},
		},
	})
	theirsTree, _ := cTheirs.Tree(ctx)
	theirsEnts, _ := theirsTree.Entries(ctx)
	confIdx := initIdx.Clone()
	_, _ = confIdx.SetWithOptions(index.Entry{
		Path:  "new-merge.txt",
		Mode:  object.ModeRegular,
		ID:    theirsEnts[0].TargetID(),
		Stage: index.StageTheirs,
	}, index.SetOptions{ReplaceDirectoryFile: true})
	snapConf, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, snapConf, confIdx)
	_ = ws.WriteFile(ctx, "new-merge.txt", strings.NewReader("from-theirs\nlocal-addition\n"), worktree.WriteOptions{})

	// 1. Worktree-backed MERGE_HEAD discovery via OperationState:
	mergeWT, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
	})
	if err != nil {
		t.Fatal(err)
	}
	mTree, mCloser, err := mergeWT.OpenWritableStateTree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = mTree.WriteFileAtomic(ctx, "MERGE_HEAD", []byte(cTheirs.ID().String()+"\n"))
	_ = mTree.WriteFileAtomic(ctx, "MERGE_MSG", []byte("Merge branch 'theirs'\n"))
	_ = mCloser.Close()
	mergeWTTarget, err := pblame.ForWorktree(mergeWT)
	if err != nil {
		t.Fatal(err)
	}
	mergeRes, err := pblame.Worktree(ctx, mergeWTTarget, pblame.WorktreeRequest{
		Path:    "new-merge.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	if err != nil {
		t.Fatalf("BlameWorktree on higher-stage conflicted merge path failed: %v", err)
	}
	if len(mergeRes.Ranges) != 2 || mergeRes.Ranges[0].CommitID != cTheirs.ID() || !mergeRes.Ranges[1].Uncommitted {
		t.Fatalf("mergeRes.Ranges = %+v, want [cTheirs, uncommitted]", mergeRes.Ranges)
	}

	// 2. Read-only ForStores(pureObjReader, pureRefReader) + WithIndex(index.NewReader) + WithWorkspace + WithStateSource
	//    discovers MERGE_HEAD via worktree.ReadStateSource with zero mutating capabilities!
	roStoresTarget, err := pblame.ForStores(blamePureObjReader{r: objs}, blamePureRefReader{r: refs}, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	roStoresTarget = roStoresTarget.
		WithIndex(index.NewReader(confIdx)).
		WithWorkspace(ws).
		WithStateSource(mergeWT.StateSource()).
		WithHeadRef(reference.MustNewName("HEAD")).
		WithFilter(crlfCleanFilter)
	if roStoresTarget.StateSource() == nil || roStoresTarget.HeadRef().String() != "HEAD" {
		t.Fatalf("unexpected roStoresTarget StateSource/HeadRef")
	}

	roMergeRes, err := pblame.Worktree(ctx, roStoresTarget, pblame.WorktreeRequest{
		Path:    "new-merge.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	if err != nil {
		t.Fatalf("BlameWorktree over read-only ForStores + WithStateSource failed: %v", err)
	}
	if len(roMergeRes.Ranges) != 2 || roMergeRes.Ranges[0].CommitID != cTheirs.ID() || !roMergeRes.Ranges[1].Uncommitted {
		t.Fatalf("roMergeRes.Ranges = %+v, want [cTheirs, uncommitted]", roMergeRes.Ranges)
	}
}

func TestBlameWorktreeUncommittedLineAccountingRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-blame-uncommitted", "REQ-blame-selection-union")
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		baseCount := rapid.IntRange(1, 5).Draw(rt, "baseCount")
		extraCount := rapid.IntRange(1, 4).Draw(rt, "extraCount")

		var baseLines []string
		for i := range baseCount {
			baseLines = append(baseLines, "base-"+string(rune('a'+i)))
		}
		baseText := strings.Join(baseLines, "\n") + "\n"

		var dirtyLines []string
		dirtyLines = append(dirtyLines, baseLines...)
		for i := range extraCount {
			dirtyLines = append(dirtyLines, "uncommitted-"+string(rune('0'+i)))
		}
		dirtyText := strings.Join(dirtyLines, "\n") + "\n"

		objs, storeErr4 := objmem.New(object.SHA1, objmem.DefaultOptions())
		if storeErr4 != nil {
			rt.Fatalf("objmem.New: %v", storeErr4)
		}
		cBase, _ := buildBlameCommit(t, ctx, objs, "f.txt", baseText, nil, 1_700_000_000)
		target, err := pblame.ForStores(objs, nil, object.SHA1)
		if err != nil {
			rt.Fatal(err)
		}

		res, err := pblame.Worktree(ctx, target, pblame.WorktreeRequest{
			Start:    cBase,
			Path:     "f.txt",
			Contents: strings.NewReader(dirtyText),
			Options:  pblame.DefaultWorktreeOptions(),
		})
		if err != nil {
			rt.Fatalf("BlameWorktree: %v", err)
		}
		if len(res.Ranges) != 2 || res.Ranges[0].CommitID != cBase.ID() || res.Ranges[0].LineCount != baseCount ||
			!res.Ranges[1].Uncommitted || res.Ranges[1].LineCount != extraCount {
			rt.Fatalf("Ranges = %+v, want [%d base, %d uncommitted]", res.Ranges, baseCount, extraCount)
		}
	})
}

func TestBlameDecoratedWorkspaceFormatInferenceAndMismatch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-blame-inputs", "REQ-blame-precedence")
	ctx := context.Background()

	objs1, storeErr5 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr5 != nil {
		t.Fatalf("objmem.New: %v", storeErr5)
	}
	c1, tr1 := buildBlameCommit(t, ctx, objs1, "f.txt", "sha1-line\n", nil, 1_700_000_000)
	ws1, err := worktree.NewTreeWorkspace(object.SHA1, tr1, objs1)
	if err != nil {
		t.Fatal(err)
	}

	objs256, storeErr6 := objmem.New(object.SHA256, objmem.DefaultOptions())
	if storeErr6 != nil {
		t.Fatalf("objmem.New: %v", storeErr6)
	}
	_, tr256 := buildBlameCommit(t, ctx, objs256, "f.txt", "sha256-line\n", nil, 1_700_000_000)
	ws256, err := worktree.NewTreeWorkspace(object.SHA256, tr256, objs256)
	if err != nil {
		t.Fatal(err)
	}
	wrappedWS256 := blameDecoratedWorkspace{inner: ws256}
	if _, ok := any(wrappedWS256).(object.Formatter); ok {
		t.Fatal("blameDecoratedWorkspace must not directly implement object.Formatter")
	}

	// 1. Unformatted Objects + unformatted References + decorated SHA-256 Workspace infers SHA-256
	//    and rejects a SHA-1 Start commit (or SHA-1 Index) with FormatMismatchError!
	unfmtTarget, err := pblame.ForStores(blamePureObjReader{r: objs1}, nil, object.FormatUnset)
	if err != nil {
		t.Fatal(err)
	}
	if unfmtTarget.Format() != object.FormatUnset {
		t.Fatalf("expected FormatUnset before attaching Workspace, got %v", unfmtTarget.Format())
	}
	withDecoratedWS := unfmtTarget.WithWorkspace(wrappedWS256)
	if withDecoratedWS.Format() != object.SHA256 {
		t.Fatalf("WithWorkspace(decorated SHA256).Format() = %v, want SHA256", withDecoratedWS.Format())
	}

	var fmtErr *object.FormatMismatchError
	_, err = pblame.Worktree(ctx, withDecoratedWS, pblame.WorktreeRequest{
		Start:   c1,
		Path:    "f.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	if !errors.As(err, &fmtErr) {
		t.Fatalf("expected FormatMismatchError between decorated SHA256 Workspace and SHA1 Start commit, got %v", err)
	}

	// Unformatted Objects + SHA-1 Index + decorated SHA-256 Workspace also fails with FormatMismatchError.
	idx1 := index.New(object.SHA1)
	_ = idx1.LoadTree(ctx, tr1)
	idxAndWSMismatch := unfmtTarget.WithIndex(index.NewReader(idx1)).WithWorkspace(wrappedWS256)
	fmtErr = nil
	_, err = pblame.Worktree(ctx, idxAndWSMismatch, pblame.WorktreeRequest{
		Start:   c1,
		Path:    "f.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	if !errors.As(err, &fmtErr) {
		t.Fatalf("expected FormatMismatchError between SHA1 Index and decorated SHA256 Workspace, got %v", err)
	}

	// 2. Formatted SHA-1 Objects + decorated SHA-256 Workspace fails with FormatMismatchError.
	fmtTarget, err := pblame.ForStores(objs1, nil, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	fmtErr = nil
	_, err = pblame.Worktree(ctx, fmtTarget.WithWorkspace(wrappedWS256), pblame.WorktreeRequest{
		Start:   c1,
		Path:    "f.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	if !errors.As(err, &fmtErr) {
		t.Fatalf("expected FormatMismatchError between SHA1 Objects and decorated SHA256 Workspace, got %v", err)
	}

	// 3. Matching decorated SHA-1 Workspace succeeds end-to-end, even after replacing a prior SHA-256 Workspace or Index.
	wrappedWS1 := blameDecoratedWorkspace{inner: ws1}
	replacedTarget := withDecoratedWS.WithIndex(index.NewReader(index.New(object.SHA256))).WithIndex(index.NewReader(idx1)).WithWorkspace(wrappedWS1)
	if replacedTarget.Format() != object.SHA1 {
		t.Fatalf("Format() after replacing SHA256 parts with SHA1 parts = %v, want SHA1", replacedTarget.Format())
	}
	if withDecoratedWS.WithWorkspace(nil).Format() != object.FormatUnset {
		t.Fatalf("Format() after detaching Workspace on unformatted stores = %v, want FormatUnset", withDecoratedWS.WithWorkspace(nil).Format())
	}
	ws1Target := unfmtTarget.WithWorkspace(ws1)
	okRes, err := pblame.Worktree(ctx, replacedTarget, pblame.WorktreeRequest{
		Start:   c1,
		Path:    "f.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	_ = ws1Target
	if err != nil || len(okRes.Ranges) != 1 || okRes.Ranges[0].CommitID != c1.ID() {
		t.Fatalf("BlameWorktree(matching decorated SHA1 Workspace) = (%+v, %v)", okRes, err)
	}

	// 4. ForWorktree(wt).WithStateSource(customState) detaches Worktree() and consults customState for MERGE_HEAD extra parents!
	cSide, _ := buildBlameCommit(t, ctx, objs1, "f.txt", "side-line\n", []object.Commit{c1}, 1700000200)
	refs1, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	idxStore1, err := idxmem.New(object.SHA1, idxmem.Options{Initial: idx1, Present: true})
	if err != nil {
		t.Fatal(err)
	}
	wtPlain, err := worktree.OpenWithOptions(objs1, refs1, ws1, idxStore1, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = refs1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("HEAD"), New: reference.SetDirect(c1.ID()), NoDeref: true}},
	})
	if err := ws1.WriteFile(ctx, "f.txt", strings.NewReader("side-line\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	wtBlameTgt, err := pblame.ForWorktree(wtPlain)
	if err != nil {
		t.Fatal(err)
	}
	withMergeState := wtBlameTgt.WithStateSource(stubBlameMergeState{mergeHead: cSide.ID()})
	if withMergeState.Worktree() != nil {
		t.Fatalf("WithStateSource on ForWorktree must detach Worktree()")
	}
	mBlameRes, err := pblame.Worktree(ctx, withMergeState, pblame.WorktreeRequest{
		Path:    "f.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	if err != nil || len(mBlameRes.Ranges) != 1 || mBlameRes.Ranges[0].CommitID != cSide.ID() {
		t.Fatalf("Worktree blame with WithStateSource(MERGE_HEAD=%s) = (%+v, %v), want attributed to %s", cSide.ID(), mBlameRes, err, cSide.ID())
	}
}

type stubBlameMergeState struct {
	mergeHead object.ID
}

func (s stubBlameMergeState) ReadState(context.Context) (worktree.OperationSummary, error) {
	return worktree.OperationSummary{
		Kinds: []worktree.OperationKind{worktree.OpMerge},
		Native: &statefiles.State{
			Merge: &statefiles.MergeState{
				Heads: []object.ID{s.mergeHead},
			},
		},
	}, nil
}
