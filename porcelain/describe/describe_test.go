package describe_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	pdescribe "github.com/greatliontech/git-go/porcelain/describe"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	revdescribe "github.com/greatliontech/git-go/revision/describe"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type failingWorkspace struct {
	worktree.Workspace
	err error
}

func (f failingWorkspace) Lstat(context.Context, string) (worktree.WorkspaceEntry, error) {
	return worktree.WorkspaceEntry{}, f.err
}

func TestDescribeWorktreeReadOnlyPreservesIndexAndFingerprints(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-worktree",
		"REQ-describe-worktree-read-only",
		"REQ-describe-inputs",
	)
	ctx := context.Background()

	objs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr2)
	}

	b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	_ = objs.Persist(ctx, b)
	ent, _ := object.NewEntry("hello.txt", object.ModeRegular, b)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	_ = objs.Persist(ctx, tr)
	ident := object.Identity{
		Name:  "Tagger",
		Email: "tagger@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	cm, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("v1 commit\n"),
	})
	_ = objs.Persist(ctx, cm)
	tagObj, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  cm,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("release v1.0.0\n"),
	})
	_ = objs.Persist(ctx, tagObj)

	mainRef := reference.MustNewName("refs/heads/main")
	_, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(cm.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
			{Name: reference.MustNewName("refs/tags/v1.0.0"), New: reference.SetDirect(tagObj.ID())},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Deliberately populate stale non-zero stat fingerprint on the index entry for "hello.txt" while workspace bytes STILL equal "hello\n":
	// native `git describe --dirty` would refresh & rewrite the index fingerprint, whereas `REQ-describe-worktree-read-only` MUST NOT!
	idxStore, storeErr3 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	staleStat := index.Stat{
		MTimeSec:  999,
		MTimeNsec: 12345,
		Size:      999999,
	}
	initIdx := index.New(object.SHA1)
	if _, err := initIdx.SetStat(index.Entry{
		Path:  "hello.txt",
		Mode:  object.ModeRegular,
		ID:    b.ID(),
		Stage: index.StageMerged,
		Stat:  staleStat,
	}, false); err != nil {
		t.Fatal(err)
	}
	snapBefore, _ := idxStore.ReadIndex(ctx)
	if _, err := idxStore.ReplaceIndex(ctx, snapBefore, initIdx); err != nil {
		t.Fatal(err)
	}
	beforeCheck, _ := idxStore.ReadIndex(ctx)

	ws, err := worktree.NewTreeWorkspace(object.SHA1, tr, objs)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Clean content with stale stat fingerprint -> Identifier == "v1.0.0" (Dirty == false) AND index stat fingerprint MUST remain untouched!
	opts := pdescribe.DefaultWorktreeOptions()
	opts.CheckDirty = true
	resClean, err := pdescribe.Worktree(ctx, wt, opts)
	if err != nil || resClean.Dirty || resClean.Identifier != "v1.0.0" {
		t.Fatalf("DescribeWorktree(clean) = (%+v, %v), want v1.0.0", resClean, err)
	}
	afterClean, _ := idxStore.ReadIndex(ctx)
	entAfter, _ := afterClean.Index.Entry("hello.txt")
	if entAfter.Stat != staleStat || !index.SnapshotEqualValue(beforeCheck, afterClean) {
		t.Fatalf("DescribeWorktree mutated index or stat fingerprint: got %+v, want %+v", entAfter.Stat, staleStat)
	}

	// 2. Dirty tracked file -> Identifier == "v1.0.0-dirty" AND index STILL untouched!
	_ = ws.WriteFile(ctx, "hello.txt", strings.NewReader("modified\n"), worktree.WriteOptions{})
	resDirty, err := pdescribe.Worktree(ctx, wt, opts)
	if err != nil || !resDirty.Dirty || resDirty.Identifier != "v1.0.0-dirty" {
		t.Fatalf("DescribeWorktree(dirty) = (%+v, %v), want v1.0.0-dirty", resDirty, err)
	}
	afterDirty, _ := idxStore.ReadIndex(ctx)
	entAfterDirty, _ := afterDirty.Index.Entry("hello.txt")
	if entAfterDirty.Stat != staleStat {
		t.Fatalf("DescribeWorktree(dirty) mutated stat fingerprint: %+v", entAfterDirty.Stat)
	}

	// 3. Broken workspace with CheckBroken: true -> appends "-broken" and records StatusErr!
	ioBoom := errors.New("simulated storage failure")
	brokenWT, err := worktree.OpenWithOptions(objs, refs, failingWorkspace{Workspace: ws, err: ioBoom}, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
	})
	if err != nil {
		t.Fatal(err)
	}
	bOpts := pdescribe.DefaultWorktreeOptions()
	bOpts.Options.CheckBroken = true
	resBroken, err := pdescribe.Worktree(ctx, brokenWT, bOpts)
	if err != nil || !resBroken.Broken || !errors.Is(resBroken.StatusErr, ioBoom) || resBroken.Identifier != "v1.0.0-broken" {
		t.Fatalf("DescribeWorktree(broken) = (%+v, %v), want v1.0.0-broken", resBroken, err)
	}

	// Without CheckBroken, status failure propagates.
	var nilProbe *pdescribe.WorktreeStatusProbe
	if _, pErr := nilProbe.CheckWorktreeDirty(ctx); !errors.Is(pErr, revdescribe.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions from nil WorktreeStatusProbe, got %v", pErr)
	}

	// 4. Unborn HEAD and absent HEAD map to ErrCannotDescribe (ReasonUnbornHEAD) (`REQ-describe-endings`).
	unbornRefs, storeErr4 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr4)
	}
	unbornWT, err := worktree.OpenWithOptions(objs, unbornRefs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var cannotErr *revdescribe.CannotDescribeError
	_, err = pdescribe.Worktree(ctx, unbornWT, pdescribe.DefaultWorktreeOptions())
	if !errors.Is(err, revdescribe.ErrCannotDescribe) || !errors.As(err, &cannotErr) || cannotErr.Reason != revdescribe.ReasonUnbornHEAD {
		t.Fatalf("absent HEAD DescribeWorktree = %v (%+v), want ErrCannotDescribe ReasonUnbornHEAD", err, cannotErr)
	}
	_, _ = unbornRefs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(reference.MustNewName("refs/heads/unborn"))},
		},
	})
	cannotErr = nil
	_, err = pdescribe.Worktree(ctx, unbornWT, pdescribe.DefaultWorktreeOptions())
	if !errors.Is(err, revdescribe.ErrCannotDescribe) || !errors.As(err, &cannotErr) || cannotErr.Reason != revdescribe.ReasonUnbornHEAD {
		t.Fatalf("unborn HEAD DescribeWorktree = %v (%+v), want ErrCannotDescribe ReasonUnbornHEAD", err, cannotErr)
	}

	// 5. Invalid supplied Commit (SHA-256 commit on SHA-1 worktree) fails BEFORE ctx.Err() (`REQ-describe-precedence`).
	b256, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("x\n"))
	e256, _ := object.NewEntry("x.txt", object.ModeRegular, b256)
	tr256, _ := object.NewTree(ctx, object.SHA256, []object.Entry{e256})
	cm256, _ := object.NewCommit(ctx, object.SHA256, object.CommitSpec{
		Tree:      tr256,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("sha256\n"),
	})
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	badCommitOpts := pdescribe.DefaultWorktreeOptions()
	badCommitOpts.Commit = cm256
	var fmtErr *object.FormatMismatchError
	_, err = pdescribe.Worktree(canceledCtx, wt, badCommitOpts)
	if !errors.As(err, &fmtErr) {
		t.Fatalf("DescribeWorktree(canceledCtx, mismatched Commit) = %v, want *object.FormatMismatchError before context.Canceled", err)
	}
}

func TestDescribeWorktreeReadOnlyStatImmutabilityRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-describe-worktree-read-only")
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		mtimeSec := rapid.Uint32Range(1, 2_000_000_000).Draw(rt, "mtimeSec")
		dirty := rapid.Bool().Draw(rt, "dirty")

		objs, storeErr5 := objmem.New(object.SHA1, objmem.DefaultOptions())
		if storeErr5 != nil {
			rt.Fatalf("objmem.New: %v", storeErr5)
		}
		refs, storeErr6 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
		if storeErr6 != nil {
			rt.Fatalf("refmem.NewPure: %v", storeErr6)
		}
		b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("base\n"))
		_ = objs.Persist(ctx, b)
		ent, _ := object.NewEntry("f.txt", object.ModeRegular, b)
		tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
		_ = objs.Persist(ctx, tr)
		ident := object.Identity{
			Name:  "T",
			Email: "t@example.com",
			When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
		}
		cm, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent("c\n"),
		})
		_ = objs.Persist(ctx, cm)
		mainRef := reference.MustNewName("refs/heads/main")
		_, _ = refs.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: mainRef, New: reference.SetDirect(cm.ID())},
				{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
				{Name: reference.MustNewName("refs/tags/v0.1"), New: reference.SetDirect(cm.ID())},
			},
		})

		fp := index.Stat{MTimeSec: mtimeSec, Size: 777}
		idxStore, storeErr7 := idxmem.New(object.SHA1, idxmem.Options{})
		if storeErr7 != nil {
			rt.Fatalf("idxmem.New: %v", storeErr7)
		}
		initIdx := index.New(object.SHA1)
		_, _ = initIdx.SetStat(index.Entry{Path: "f.txt", Mode: object.ModeRegular, ID: b.ID(), Stage: index.StageMerged, Stat: fp}, false)
		snap0, _ := idxStore.ReadIndex(ctx)
		_, _ = idxStore.ReplaceIndex(ctx, snap0, initIdx)

		ws, _ := worktree.NewTreeWorkspace(object.SHA1, tr, objs)
		if dirty {
			_ = ws.WriteFile(ctx, "f.txt", strings.NewReader("dirty\n"), worktree.WriteOptions{})
		}
		wt, _ := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{HeadRef: reference.MustNewName("HEAD")})

		dOpts := pdescribe.DefaultWorktreeOptions()
		dOpts.CheckDirty = true
		dOpts.Options.Scope = revdescribe.ScopeAllTags
		res, err := pdescribe.Worktree(ctx, wt, dOpts)
		if err != nil || res.Dirty != dirty {
			rt.Fatalf("DescribeWorktree = (%+v, %v), want Dirty=%v", res, err, dirty)
		}
		snapAfter, _ := idxStore.ReadIndex(ctx)
		gotEnt, _ := snapAfter.Index.Entry("f.txt")
		if gotEnt.Stat != fp {
			rt.Fatalf("stat fingerprint mutated from %+v to %+v", fp, gotEnt.Stat)
		}
	})
}

type describePureObjReader struct {
	r object.Reader
}

func (p describePureObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return p.r.Object(ctx, id)
}

type describeReadOnlyRefs struct {
	r reference.Store
}

func (p describeReadOnlyRefs) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return p.r.Lookup(ctx, name)
}

func (p describeReadOnlyRefs) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return p.r.Each(ctx, prefix, fn)
}

type describeLookupOnlyRefs struct {
	r reference.Reader
}

func (p describeLookupOnlyRefs) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return p.r.Lookup(ctx, name)
}

func TestDescribeStatusAndIndexStatusProbeReadOnlyCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-worktree",
		"REQ-describe-worktree-read-only",
		"REQ-describe-inputs",
	)
	ctx := context.Background()

	if _, err := pdescribe.ForWorktree(nil); !errors.Is(err, revdescribe.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(nil) = %v, want ErrInvalidOptions", err)
	}
	probeRefs, err := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pdescribe.ForRepository(nil); !errors.Is(err, revdescribe.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := pdescribe.ForStores(nil, probeRefs, object.SHA1); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ForStores(nil, ...) = %v, want object.ErrCapabilityUnavailable", err)
	}
	probeObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pdescribe.ForStores(probeObjs, nil, object.SHA1); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("ForStores(..., nil, ...) = %v, want reference.ErrCapabilityUnavailable", err)
	}

	var nilIdxProbe *pdescribe.IndexStatusProbe
	if _, err := nilIdxProbe.CheckWorktreeDirty(ctx); !errors.Is(err, revdescribe.ErrInvalidOptions) {
		t.Fatalf("nil IndexStatusProbe = %v, want ErrInvalidOptions", err)
	}

	objs, storeErr8 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr8 != nil {
		t.Fatalf("objmem.New: %v", storeErr8)
	}
	refs, storeErr9 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr9 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr9)
	}

	b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	_ = objs.Persist(ctx, b)
	ent, _ := object.NewEntry("hello.txt", object.ModeRegular, b)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	_ = objs.Persist(ctx, tr)
	boundTr := object.BindReader(tr, objs).(object.Tree)
	ident := object.Identity{
		Name:  "Tagger",
		Email: "tagger@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	cm, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("v1 commit\n"),
	})
	_ = objs.Persist(ctx, cm)
	tagObj, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  cm,
		Name:    "v3.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("release v3.0.0\n"),
	})
	_ = objs.Persist(ctx, tagObj)

	mainRef := reference.MustNewName("refs/heads/main")
	_, _ = refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(cm.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
			{Name: reference.MustNewName("refs/tags/v3.0.0"), New: reference.SetDirect(tagObj.ID())},
		},
	})

	initIdx := index.New(object.SHA1)
	_ = initIdx.LoadTree(ctx, boundTr)
	idxReader := index.NewReader(initIdx)

	ws, err := worktree.NewTreeWorkspace(object.SHA1, boundTr, objs)
	if err != nil {
		t.Fatal(err)
	}

	roObjs := describePureObjReader{r: objs}
	roRefs := describeReadOnlyRefs{r: refs}

	// Direct IndexStatusProbe check over narrow read-only parts:
	probe := pdescribe.NewIndexStatusProbe(roObjs, idxReader, ws, boundTr, pdescribe.DefaultStatusProbeOptions())
	dirty, err := probe.CheckWorktreeDirty(ctx)
	if err != nil || dirty {
		t.Fatalf("NewIndexStatusProbe(clean) = (%v, %v), want false, nil", dirty, err)
	}

	// Status over ForStores (clean -> dirty -> broken) with zero mutating stores:
	roTarget, err := pdescribe.ForStores(roObjs, roRefs, object.SHA1)
	if err != nil {
		t.Fatalf("ForStores: %v", err)
	}
	roTarget = roTarget.WithIndex(idxReader).WithWorkspace(ws)
	roTarget = roTarget.WithHeadRef(reference.MustNewName("HEAD")).WithFilter(nil)
	if (pdescribe.Target{}).HeadRef().String() != "HEAD" || roTarget.WithHeadRef(reference.Name{}).HeadRef().String() != "HEAD" {
		t.Fatalf("expected zero Target.HeadRef and WithHeadRef(zero) to normalize to HEAD")
	}
	if !roTarget.Valid() || roTarget.Objects() == nil || roTarget.References() == nil || roTarget.Index() == nil || roTarget.Workspace() == nil || roTarget.Worktree() != nil {
		t.Fatalf("unexpected roTarget accessors")
	}

	opts := pdescribe.DefaultWorktreeOptions()
	opts.CheckDirty = true
	cleanRes, err := pdescribe.Status(ctx, roTarget, opts)
	if err != nil || cleanRes.Dirty || cleanRes.Identifier != "v3.0.0" {
		t.Fatalf("DescribeStatus(clean) = (%+v, %v), want v3.0.0", cleanRes, err)
	}

	_ = ws.WriteFile(ctx, "hello.txt", strings.NewReader("changed\n"), worktree.WriteOptions{})
	dirtyRes, err := pdescribe.Status(ctx, roTarget, opts)
	if err != nil || !dirtyRes.Dirty || dirtyRes.Identifier != "v3.0.0-dirty" {
		t.Fatalf("DescribeStatus(dirty) = (%+v, %v), want v3.0.0-dirty", dirtyRes, err)
	}

	// Explicit opts.Commit with CheckDirty over ForStores also evaluates dirty state via lazy probe:
	explicitOpts := opts
	explicitOpts.Commit = object.BindReader(cm, roObjs).(object.Commit)
	explicitDirtyRes, err := pdescribe.Status(ctx, roTarget, explicitOpts)
	if err != nil || !explicitDirtyRes.Dirty || explicitDirtyRes.Identifier != "v3.0.0-dirty" {
		t.Fatalf("DescribeStatus(explicit Commit + dirty) = (%+v, %v), want v3.0.0-dirty", explicitDirtyRes, err)
	}

	// Broken workspace on ForStores with CheckBroken: true:
	ioBoom := errors.New("boom")
	brokenTarget, err := pdescribe.ForStores(roObjs, roRefs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	brokenTarget = brokenTarget.WithIndex(idxReader).WithWorkspace(failingWorkspace{Workspace: ws, err: ioBoom})
	brokenOpts := pdescribe.DefaultWorktreeOptions()
	brokenOpts.Options.CheckBroken = true
	brokenRes, err := pdescribe.Status(ctx, brokenTarget, brokenOpts)
	if err != nil || !brokenRes.Broken || !errors.Is(brokenRes.StatusErr, ioBoom) || brokenRes.Identifier != "v3.0.0-broken" {
		t.Fatalf("DescribeStatus(broken) = (%+v, %v), want v3.0.0-broken", brokenRes, err)
	}

	// Missing index/workspace when CheckDirty is requested fails with ErrInvalidOptions:
	noWS, _ := pdescribe.ForStores(roObjs, roRefs, object.SHA1)
	if _, err := pdescribe.Status(ctx, noWS, opts); !errors.Is(err, revdescribe.ErrInvalidOptions) {
		t.Fatalf("DescribeStatus(CheckDirty without idx/ws) = %v, want ErrInvalidOptions", err)
	}
	// Without CheckDirty/CheckBroken, ForStores(objs, refs, SHA1) and ForRepository(repo) succeed:
	plainRes, err := pdescribe.Status(ctx, noWS, pdescribe.DefaultWorktreeOptions())
	if err != nil || plainRes.Identifier != "v3.0.0" {
		t.Fatalf("DescribeStatus(no CheckDirty, nil idx/ws) = (%+v, %v), want v3.0.0", plainRes, err)
	}
	bareRepo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	repoTarget, err := pdescribe.ForRepository(bareRepo)
	if err != nil {
		t.Fatal(err)
	}
	repoRes, err := pdescribe.Status(ctx, repoTarget, pdescribe.DefaultWorktreeOptions())
	if err != nil || repoRes.Identifier != "v3.0.0" {
		t.Fatalf("Status(ForRepository) = (%+v, %v), want v3.0.0", repoRes, err)
	}

	// Lookup-only refs without reference.Scanner fails with reference.ErrCapabilityUnavailable:
	noScanTarget, _ := pdescribe.ForStores(roObjs, describeLookupOnlyRefs{r: refs}, object.SHA1)
	noScanTarget = noScanTarget.WithIndex(idxReader).WithWorkspace(ws)
	if _, err := pdescribe.Status(ctx, noScanTarget, opts); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("DescribeStatus(no Scanner) = %v, want reference.ErrCapabilityUnavailable", err)
	}
}

type describeDecoratedWorkspace struct {
	inner worktree.Workspace
}

func (w describeDecoratedWorkspace) UnwrapWorkspace() worktree.Workspace { return w.inner }
func (w describeDecoratedWorkspace) Properties() worktree.WorkspaceProperties {
	return w.inner.Properties()
}

func (w describeDecoratedWorkspace) Lstat(ctx context.Context, path string) (worktree.WorkspaceEntry, error) {
	return w.inner.Lstat(ctx, path)
}

func (w describeDecoratedWorkspace) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return w.inner.Open(ctx, path)
}

func (w describeDecoratedWorkspace) ReadFile(ctx context.Context, path string) ([]byte, error) {
	return w.inner.ReadFile(ctx, path)
}

func (w describeDecoratedWorkspace) Readlink(ctx context.Context, path string) (string, error) {
	return w.inner.Readlink(ctx, path)
}

func (w describeDecoratedWorkspace) ReadDir(ctx context.Context, path string) ([]worktree.WorkspaceEntry, error) {
	return w.inner.ReadDir(ctx, path)
}

func (w describeDecoratedWorkspace) WriteFile(ctx context.Context, path string, r io.Reader, opts worktree.WriteOptions) error {
	return w.inner.WriteFile(ctx, path, r, opts)
}

func (w describeDecoratedWorkspace) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	return w.inner.PutSymlink(ctx, path, target, replace)
}

func (w describeDecoratedWorkspace) MkdirAll(ctx context.Context, path string) error {
	return w.inner.MkdirAll(ctx, path)
}

func (w describeDecoratedWorkspace) Remove(ctx context.Context, path string) error {
	return w.inner.Remove(ctx, path)
}

func TestDescribeDecoratedWorkspaceFormatInferenceAndMismatch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-inputs",
		"REQ-describe-worktree",
	)
	ctx := context.Background()

	objs1, storeErr10 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr10 != nil {
		t.Fatalf("objmem.New: %v", storeErr10)
	}
	refs1, storeErr11 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr11 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr11)
	}
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v1\n"))
	_ = objs1.Persist(ctx, b1)
	ent1, _ := object.NewEntry("f.txt", object.ModeRegular, b1)
	tr1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ent1})
	_ = objs1.Persist(ctx, tr1)
	boundTr1 := object.BindReader(tr1, objs1).(object.Tree)
	ident := object.Identity{
		Name:  "T",
		Email: "t@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	cm1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr1,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c1\n"),
	})
	_ = objs1.Persist(ctx, cm1)
	mainRef := reference.MustNewName("refs/heads/main")
	_, _ = refs1.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(cm1.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
			{Name: reference.MustNewName("refs/tags/v1.0.0"), New: reference.SetDirect(cm1.ID())},
		},
	})

	ws1, err := worktree.NewTreeWorkspace(object.SHA1, boundTr1, objs1)
	if err != nil {
		t.Fatal(err)
	}
	wrappedWS1 := describeDecoratedWorkspace{inner: ws1}
	if _, ok := any(wrappedWS1).(object.Formatter); ok {
		t.Fatal("describeDecoratedWorkspace must not directly implement object.Formatter")
	}

	objs256, storeErr12 := objmem.New(object.SHA256, objmem.DefaultOptions())
	if storeErr12 != nil {
		t.Fatalf("objmem.New: %v", storeErr12)
	}
	b256, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("v256\n"))
	_ = objs256.Persist(ctx, b256)
	ent256, _ := object.NewEntry("f.txt", object.ModeRegular, b256)
	tr256, _ := object.NewTree(ctx, object.SHA256, []object.Entry{ent256})
	_ = objs256.Persist(ctx, tr256)
	ws256, err := worktree.NewTreeWorkspace(object.SHA256, object.BindReader(tr256, objs256).(object.Tree), objs256)
	if err != nil {
		t.Fatal(err)
	}
	wrappedWS256 := describeDecoratedWorkspace{inner: ws256}

	roObjs1 := describePureObjReader{r: objs1}
	roRefs1 := describeReadOnlyRefs{r: refs1}

	// 1. Unformatted Objects & References + nil Index + decorated SHA-256 Workspace infers Format == SHA256!
	inferred256, err := pdescribe.ForStores(roObjs1, roRefs1, object.FormatUnset)
	if err != nil {
		t.Fatalf("ForStores(unformatted objs/refs): %v", err)
	}
	inferred256 = inferred256.WithWorkspace(wrappedWS256)
	if inferred256.Format() != object.SHA256 {
		t.Fatalf("inferred256.Format() = %v, want SHA256", inferred256.Format())
	}
	// Resolving SHA-1 HEAD or passing SHA-1 Commit against inferred256 fails with FormatMismatchError!
	var fmtErr *object.FormatMismatchError
	_, err = pdescribe.Status(ctx, inferred256, pdescribe.DefaultWorktreeOptions())
	if !errors.As(err, &fmtErr) {
		t.Fatalf("Status(SHA1 HEAD on inferred SHA256 target) = %v, want FormatMismatchError", err)
	}
	explicitOpts := pdescribe.DefaultWorktreeOptions()
	explicitOpts.Commit = object.BindReader(cm1, roObjs1).(object.Commit)
	fmtErr = nil
	_, err = pdescribe.Status(ctx, inferred256, explicitOpts)
	if !errors.As(err, &fmtErr) {
		t.Fatalf("Status(SHA1 Commit on inferred SHA256 target) = %v, want FormatMismatchError", err)
	}

	// 2. Formatted SHA-1 Objects (or SHA-1 Index) + decorated SHA-256 Workspace fails Status with FormatMismatchError!
	fmtErr = nil
	sha1StoresTgt, err := pdescribe.ForStores(objs1, roRefs1, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pdescribe.Status(ctx, sha1StoresTgt.WithWorkspace(wrappedWS256), pdescribe.DefaultWorktreeOptions()); !errors.As(err, &fmtErr) {
		t.Fatalf("Status(SHA1 objs + decorated SHA256 ws) = %v, want FormatMismatchError", err)
	}
	idx1 := index.New(object.SHA1)
	_ = idx1.LoadTree(ctx, boundTr1)
	fmtErr = nil
	if _, err := pdescribe.Status(ctx, inferred256.WithIndex(index.NewReader(idx1)), pdescribe.DefaultWorktreeOptions()); !errors.As(err, &fmtErr) {
		t.Fatalf("Status(SHA1 idx + decorated SHA256 ws) = %v, want FormatMismatchError", err)
	}

	// 3. Matching decorated SHA-1 Workspace succeeds end-to-end with CheckDirty.
	okTarget, err := pdescribe.ForStores(roObjs1, roRefs1, object.FormatUnset)
	if err != nil {
		t.Fatal(err)
	}
	okTarget = okTarget.WithIndex(index.NewReader(idx1)).WithWorkspace(wrappedWS1)
	if okTarget.Format() != object.SHA1 {
		t.Fatalf("ForStores(decorated SHA1 ws).Format() = %v, want SHA1", okTarget.Format())
	}
	dirtyOpts := pdescribe.DefaultWorktreeOptions()
	dirtyOpts.CheckDirty = true
	dirtyOpts.Options.Scope = revdescribe.ScopeAllTags
	res, err := pdescribe.Status(ctx, okTarget, dirtyOpts)
	if err != nil || res.Dirty || res.Identifier != "v1.0.0" {
		t.Fatalf("DescribeStatus(decorated SHA1 ws) = (%+v, %v), want v1.0.0", res, err)
	}
}

func TestForWorktreeWithHeadRefDetachesWorktreeProbe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs, storeErr13 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr13 != nil {
		t.Fatalf("objmem.New: %v", storeErr13)
	}
	refs, storeErr14 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr14 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr14)
	}
	ident := object.Identity{
		Name:  "Tagger",
		Email: "tagger@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v1\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v2\n"))
	_ = objs.Persist(ctx, b1, b2)
	e1, _ := object.NewEntry("f.txt", object.ModeRegular, b1)
	e2, _ := object.NewEntry("f.txt", object.ModeRegular, b2)
	tr1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})
	tr2, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e2})
	_ = objs.Persist(ctx, tr1, tr2)

	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr1,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c1\n"),
	})
	_ = objs.Persist(ctx, c1)
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr2,
		Parents:   []object.Commit{c1},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c2\n"),
	})
	_ = objs.Persist(ctx, c2)

	otherHead := reference.MustNewName("refs/worktrees/other/HEAD")
	_, _ = refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("HEAD"), New: reference.SetDirect(c1.ID())},
			{Name: otherHead, New: reference.SetDirect(c2.ID())},
			{Name: reference.MustNewName("refs/tags/v1"), New: reference.SetDirect(c1.ID())},
			{Name: reference.MustNewName("refs/tags/v2"), New: reference.SetDirect(c2.ID())},
		},
	})

	boundTr1 := object.BindReader(tr1, objs).(object.Tree)
	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, boundTr1)
	idxStore, storeErr15 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr15 != nil {
		t.Fatalf("idxmem.New: %v", storeErr15)
	}
	snap, _ := idxStore.ReadIndex(ctx)
	_, _ = idxStore.ReplaceIndex(ctx, snap, idx)
	ws, err := worktree.NewTreeWorkspace(object.SHA1, boundTr1, objs)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
	})
	if err != nil {
		t.Fatal(err)
	}

	wtTarget, err := pdescribe.ForWorktree(wt)
	if err != nil || wtTarget.Worktree() != wt {
		t.Fatalf("ForWorktree = (%+v, %v)", wtTarget, err)
	}
	// Setting the same HeadRef (or zero normalizing to "HEAD") preserves wt:
	if wtTarget.WithHeadRef(reference.Name{}).Worktree() != wt {
		t.Fatal("expected WithHeadRef(zero) on HEAD worktree to retain wt")
	}

	// Overriding HeadRef to otherHead (c2) detaches wt so CheckDirty compares idx/ws (v1) against c2 (v2) -> Dirty: true!
	overridden := wtTarget.WithHeadRef(otherHead)
	if overridden.Worktree() != nil || overridden.HeadRef() != otherHead {
		t.Fatalf("expected overridden target to detach wt and set HeadRef=%s, got wt=%v head=%s", otherHead, overridden.Worktree(), overridden.HeadRef())
	}
	dOpts := pdescribe.DefaultWorktreeOptions()
	dOpts.CheckDirty = true
	dOpts.Options.Scope = revdescribe.ScopeAllTags
	res, err := pdescribe.Status(ctx, overridden, dOpts)
	if err != nil || !res.Dirty || res.Identifier != "v2-dirty" {
		t.Fatalf("DescribeStatus(overridden HeadRef) = (%+v, %v), want v2-dirty", res, err)
	}
}
