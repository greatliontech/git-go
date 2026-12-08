package gitdir

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type faultTree struct {
	filetree.Tree
	lstatFn    func(ctx context.Context, path string) (filetree.EntryInfo, error)
	readFileFn func(ctx context.Context, path string) ([]byte, error)
	publishFn  func(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error
	removeFn   func(ctx context.Context, path string) error
}

func (f *faultTree) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	if f.lstatFn != nil {
		return f.lstatFn(ctx, path)
	}
	return f.Tree.Lstat(ctx, path)
}

func (f *faultTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if f.readFileFn != nil {
		return f.readFileFn(ctx, path)
	}
	return f.Tree.ReadFile(ctx, path)
}

func (f *faultTree) PublishFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	if f.publishFn != nil {
		return f.publishFn(ctx, path, data, opts)
	}
	return f.Tree.PublishFile(ctx, path, data, opts)
}

func (f *faultTree) Remove(ctx context.Context, path string) error {
	if f.removeFn != nil {
		return f.removeFn(ctx, path)
	}
	return f.Tree.Remove(ctx, path)
}

func TestPackInventoryFuncAndOpenStaticValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-static-open",
		"REQ-repository-directory-static-inputs",
	)

	ctx := context.Background()

	// PackInventoryFunc guards.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx in PackInventoryFunc.PackNames")
			}
		}()
		var fn PackInventoryFunc
		//nolint:staticcheck // Deliberate nil context check.
		_, _ = fn.PackNames(nil)
	}()

	var nilPacks PackInventoryFunc
	if _, err := nilPacks.PackNames(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil PackInventoryFunc.PackNames = %v, want ErrCapabilityUnavailable", err)
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := nilPacks.PackNames(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled PackInventoryFunc.PackNames = %v, want context.Canceled", err)
	}
	okPacks := PackInventoryFunc(func(context.Context) ([]string, error) {
		return []string{"pack-abc.pack"}, nil
	})
	if got, err := okPacks.PackNames(ctx); err != nil || !slices.Equal(got, []string{"pack-abc.pack"}) {
		t.Fatalf("okPacks.PackNames = (%v, %v), want [pack-abc.pack]", got, err)
	}

	// OpenStatic validation and carrier mapping.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx in OpenStatic")
			}
		}()
		//nolint:staticcheck // Deliberate nil context check.
		_, _ = OpenStatic(nil, nil, static.DefaultOpenOptions())
	}()

	badFmtOpts := static.DefaultOpenOptions()
	badFmtOpts.Format = object.Format(99)
	if _, err := OpenStatic(cancelledCtx, nil, badFmtOpts); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("OpenStatic(invalid Format) = %v, want ErrInvalidID", err)
	}
	badBoundsOpts := static.DefaultOpenOptions()
	badBoundsOpts.Bounds.MaxRecords = -1
	if _, err := OpenStatic(cancelledCtx, nil, badBoundsOpts); !errors.Is(err, static.ErrInvalidOptions) {
		t.Fatalf("OpenStatic(negative MaxRecords) = %v, want ErrInvalidStaticOptions", err)
	}
	if _, err := OpenStatic(ctx, nil, static.DefaultOpenOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("OpenStatic(nil tree) = %v, want ErrCapabilityUnavailable", err)
	}

	memTree := filetree.NewMem(filetree.MemOptions{})
	if _, err := OpenStatic(ctx, memTree, static.DefaultOpenOptions()); !errors.Is(err, static.ErrNoEntry) {
		t.Fatalf("OpenStatic(missing info/refs) = %v, want static.ErrNoEntry", err)
	}
	ioFaultTree := &faultTree{
		Tree: memTree,
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			return nil, &filetree.StorageFailureError{Path: path, Op: "read", Err: errors.New("EIO")}
		},
	}
	if _, err := OpenStatic(ctx, ioFaultTree, static.DefaultOpenOptions()); !errors.Is(err, static.ErrCarrierFailure) {
		t.Fatalf("OpenStatic(storage failure) = %v, want static.ErrCarrierFailure", err)
	}
	if _, err := OpenStatic(ctx, &faultTree{
		Tree: memTree,
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			return nil, &filetree.OutsideRootError{Path: path, Reason: "escapes root"}
		},
	}, static.DefaultOpenOptions()); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("OpenStatic(outside root) = %v, want filetree.ErrOutsideRoot", err)
	}
}

func TestUpdateServerInfoPreflightForceStepGuaranteesAndOpenStatic(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-static-open",
		"REQ-repository-directory-static-inputs",
		"REQ-repository-directory-info-refs-force",
		"REQ-repository-directory-static-preflight",
		"REQ-repository-directory-static-guarantee",
		"REQ-repository-directory-static-rev-cache",
		"REQ-repository-directory-static-readonly-authority",
		"REQ-repository-directory-static-endings",
		"REQ-repository-directory-static-concurrency",
	)

	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. Initial cancellation checked before storage.
	rep, err := UpdateServerInfo(cancelledCtx, nil, nil, nil, nil, nil, ServerInfoOptions{})
	if !errors.Is(err, context.Canceled) || !slices.Equal(rep.Unattempted, allServerInfoSteps()) {
		t.Fatalf("UpdateServerInfo(cancelled) = (%+v, %v), want context.Canceled and all steps unattempted", rep, err)
	}

	// 2. Missing capabilities report ErrCapabilityUnavailable with all steps unattempted.
	memRefs, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	memObjs, storeErr2 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("objmem.New: %v", storeErr2)
	}
	emptyPacks := PackInventoryFunc(func(context.Context) ([]string, error) { return nil, nil })
	cTree := filetree.NewMem(filetree.MemOptions{})
	oTree := filetree.NewMem(filetree.MemOptions{})

	missingTagBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("missing-peel-target\n"))
	if err != nil {
		t.Fatal(err)
	}
	danglingRefs, storeErr3 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("refmem.New: %v", storeErr3)
	}
	if err := reference.Apply(ctx, danglingRefs, reference.Update{
		Name: reference.MustNewName("refs/tags/dangling"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(missingTagBlob.ID()),
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		refs  static.ReferenceSource
		objs  object.Reader
		packs PackInventory
		ct    filetree.Tree
		ot    filetree.Tree
	}{
		{"nil-refs", nil, memObjs, emptyPacks, cTree, oTree},
		{"nil-objs", memRefs, nil, emptyPacks, cTree, oTree},
		{"nil-packs", danglingRefs, memObjs, nil, cTree, oTree},
		{"typed-nil-packs-func", danglingRefs, memObjs, PackInventoryFunc(nil), cTree, oTree},
		{"nil-common-tree", danglingRefs, memObjs, emptyPacks, nil, oTree},
		{"nil-objects-tree", danglingRefs, memObjs, emptyPacks, cTree, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, cErr := UpdateServerInfo(ctx, tc.refs, tc.objs, tc.packs, tc.ct, tc.ot, ServerInfoOptions{})
			if !errors.Is(cErr, object.ErrCapabilityUnavailable) || !slices.Equal(r.Unattempted, allServerInfoSteps()) {
				t.Fatalf("UpdateServerInfo(%s) = (%+v, %v), want ErrCapabilityUnavailable", tc.name, r, cErr)
			}
		})
	}

	if _, err := UpdateRepositoryServerInfo(ctx, nil, ServerInfoOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("UpdateRepositoryServerInfo(nil) = %v, want ErrCapabilityUnavailable", err)
	}
	nonGitRepo, err := repository.New(memObjs, memRefs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateRepositoryServerInfo(ctx, nonGitRepo, ServerInfoOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("UpdateRepositoryServerInfo(nonGitRepo) = %v, want ErrCapabilityUnavailable", err)
	}

	// 3. Seed a real gitdir repository with loose + packed objects, annotated tag chain, and rev-cache.
	root := filepath.Join(realTempDir(t), "serverinfo.git")
	initOpts := DefaultInitOptions()
	initOpts.Bare = true
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := Init(ctx, root, initOpts)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = Close(repo) }()
	layout, _ := LayoutOf(repo)

	blobA, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello static world\n"))
	if err != nil {
		t.Fatal(err)
	}
	blobB, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("packed sibling payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	// Persist 2 objects in one call so routePersistBatch writes a local packfile!
	if err := repo.Objects().Persist(ctx, blobA, blobB); err != nil {
		t.Fatal(err)
	}
	treeObj, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	sig := object.Identity{
		Name:  "Static Author",
		Email: "static@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	commitObj, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      treeObj,
		Author:    sig,
		Committer: sig,
		Message:   object.NewStringContent("initial\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Persist single loose objects too!
	if err := repo.Objects().Persist(ctx, treeObj); err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, commitObj); err != nil {
		t.Fatal(err)
	}
	innerTag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  commitObj,
		Name:    "v1-inner",
		Tagger:  opt.Of(sig),
		Message: object.NewStringContent("inner tag\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	outerTag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  innerTag,
		Name:    "v1-outer",
		Tagger:  opt.Of(sig),
		Message: object.NewStringContent("outer tag\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, innerTag); err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, outerTag); err != nil {
		t.Fatal(err)
	}

	if err := reference.Apply(ctx, repo.References(),
		reference.Update{Name: reference.MustNewName("refs/heads/main"), Old: reference.ExpectNoRef(), New: reference.SetDirect(commitObj.ID())},
		reference.Update{Name: reference.MustNewName("refs/tags/v1"), Old: reference.ExpectNoRef(), New: reference.SetDirect(outerTag.ID())},
		reference.Update{Name: reference.MustNewName("refs/heads/dangling-sym"), Old: reference.ExpectNoRef(), New: reference.SetSymbolic(reference.MustNewName("refs/heads/unborn")), NoDeref: true},
	); err != nil {
		t.Fatal(err)
	}

	// Seed info/rev-cache and verify preflight zero-write guarantee when a ref points to a missing object!
	revCachePath := filepath.Join(layout.CommonDir, "info", "rev-cache")
	if err := os.MkdirAll(filepath.Dir(revCachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(revCachePath, []byte("stale-rev-cache"), 0o644); err != nil {
		t.Fatal(err)
	}
	missingID, _ := object.ParseID(object.SHA1, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	if _, err := repo.RawReferences().Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    reference.MustNewName("refs/heads/broken-target"),
			Old:     reference.ExpectNoRef(),
			New:     reference.SetDirect(missingID),
			NoDeref: true,
		}},
		SkipObjectCheck: true,
	}); err != nil {
		t.Fatal(err)
	}

	failRep, failErr := UpdateRepositoryServerInfo(ctx, repo, ServerInfoOptions{})
	if !errors.Is(failErr, object.ErrNotFound) {
		t.Fatalf("UpdateRepositoryServerInfo(missing target) = %v, want object.ErrNotFound", failErr)
	}
	if len(failRep.Written) != 0 || !slices.Equal(failRep.Unattempted, allServerInfoSteps()) {
		t.Fatalf("preflight failure report = %+v", failRep)
	}
	if _, err := os.Stat(filepath.Join(layout.CommonDir, "info", "refs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("info/refs must not be created on preflight failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(layout.ObjectsDir, "info", "packs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("objects/info/packs must not be created on preflight failure: %v", err)
	}
	if _, err := os.Stat(revCachePath); err != nil {
		t.Fatalf("info/rev-cache must remain untouched on preflight failure: %v", err)
	}

	// Remove the broken ref and test directory at info/rev-cache preflight rejection.
	if _, err := repo.RawReferences().Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    reference.MustNewName("refs/heads/broken-target"),
			Old:     reference.ExpectAny(),
			New:     reference.Delete(),
			NoDeref: true,
		}},
		SkipObjectCheck: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(revCachePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(revCachePath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, dErr := UpdateRepositoryServerInfo(ctx, repo, ServerInfoOptions{}); !errors.Is(dErr, ErrStorageFailure) {
		t.Fatalf("UpdateRepositoryServerInfo(dir rev-cache) = %v, want ErrStorageFailure", dErr)
	}
	if err := os.Remove(revCachePath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(revCachePath, []byte("stale-rev-cache"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. First valid run writes info/refs & objects/info/packs and removes info/rev-cache!
	rep1, err := UpdateRepositoryServerInfo(ctx, repo, ServerInfoOptions{Force: false})
	if err != nil {
		t.Fatalf("UpdateRepositoryServerInfo(1): %v", err)
	}
	if !slices.Equal(rep1.Written, []string{"info/refs", "objects/info/packs"}) ||
		!slices.Equal(rep1.Removed, []string{"info/rev-cache"}) ||
		!slices.Equal(rep1.Completed, allServerInfoSteps()) {
		t.Fatalf("rep1 = %+v", rep1)
	}
	if _, err := os.Stat(revCachePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("info/rev-cache must be removed: %v", err)
	}

	// 5. Second run without Force marks all 3 steps Unchanged!
	rep2, err := UpdateRepositoryServerInfo(ctx, repo, ServerInfoOptions{Force: false})
	if err != nil {
		t.Fatalf("UpdateRepositoryServerInfo(2): %v", err)
	}
	if len(rep2.Written) != 0 || len(rep2.Removed) != 0 || !slices.Equal(rep2.Unchanged, allServerInfoSteps()) {
		t.Fatalf("rep2 = %+v, want all Unchanged", rep2)
	}

	// 6. Third run with Force=true rewrites both advertisements!
	rep3, err := UpdateRepositoryServerInfo(ctx, repo, ServerInfoOptions{Force: true})
	if err != nil {
		t.Fatalf("UpdateRepositoryServerInfo(Force): %v", err)
	}
	if !slices.Equal(rep3.Written, []string{"info/refs", "objects/info/packs"}) ||
		!slices.Equal(rep3.Unchanged, []string{"info/rev-cache"}) {
		t.Fatalf("rep3 = %+v", rep3)
	}

	// 7. OpenStatic over layout.CommonDir reads advertised refs, peeled tag-of-tag, HEAD, loose & packed objects!
	roTree, err := filetree.OpenOS(layout.CommonDir, filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = roTree.Close() }()

	sv, err := OpenStatic(ctx, roTree, static.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("OpenStatic: %v", err)
	}
	tagAdv, ok := sv.LookupRef(reference.MustNewName("refs/tags/v1"))
	if !ok || tagAdv.ID != outerTag.ID() || !tagAdv.HasPeeled || tagAdv.PeeledID != commitObj.ID() {
		t.Fatalf("StaticView LookupRef(refs/tags/v1) = (%+v, %v), want target=%s peeled=%s", tagAdv, ok, outerTag.ID(), commitObj.ID())
	}
	headVal, headID, hasHead, unborn := sv.Head()
	if !hasHead || unborn || !headVal.IsSymbolic() || headID != commitObj.ID() {
		t.Fatalf("StaticView.Head() = (%v, %s, %v, %v)", headVal, headID, hasHead, unborn)
	}
	for _, wantObj := range []object.Object{blobA, blobB, commitObj, outerTag} {
		gotObj, oErr := sv.Object(ctx, wantObj.ID())
		if oErr != nil {
			t.Fatalf("StaticView.Object(%s): %v", wantObj.ID(), oErr)
		}
		gotBytes, rErr := object.ReadAll(ctx, gotObj)
		if rErr != nil {
			t.Fatal(rErr)
		}
		wantBytes, _ := object.ReadAll(ctx, wantObj)
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("StaticView.Object(%s) payload mismatch", wantObj.ID())
		}
	}

	// 8. Corrupting derived advertisements does NOT affect local authority!
	if err := os.WriteFile(filepath.Join(layout.CommonDir, "info", "refs"), []byte("corrupt-advertisement\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	localMain, err := repo.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || localMain.TargetID() != commitObj.ID() {
		t.Fatalf("local Lookup affected by corrupt info/refs: (%v, %v)", localMain, err)
	}
}

func TestUpdateServerInfoStepFailuresOutcomeUnknownAndInterStepCancel(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-static-guarantee",
		"REQ-repository-directory-static-rev-cache",
		"REQ-repository-directory-static-endings",
		"REQ-repository-directory-static-concurrency",
	)

	ctx := context.Background()
	memRefs, storeErr4 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("refmem.New: %v", storeErr4)
	}
	memObjs, storeErr5 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr5 != nil {
		t.Fatalf("objmem.New: %v", storeErr5)
	}
	packs := PackInventoryFunc(func(context.Context) ([]string, error) {
		return []string{"pack-1111111111111111111111111111111111111111.pack"}, nil
	})

	// 1. OutcomeUnknown on Step 2 (objects/info/packs) retains Step 1 in Completed and Step 3 in Unattempted.
	ct1 := filetree.NewMem(filetree.MemOptions{})
	ot1 := &faultTree{
		Tree: filetree.NewMem(filetree.MemOptions{}),
		publishFn: func(context.Context, string, []byte, filetree.WriteOptions) error {
			return &filetree.OutcomeUnknownError{Path: "info/packs", RenameCompleted: true, Err: errors.New("EIO")}
		},
	}
	rep1, err1 := UpdateServerInfo(ctx, memRefs, memObjs, packs, ct1, ot1, ServerInfoOptions{Force: true})
	if !errors.Is(err1, ErrOutcomeUnknown) {
		t.Fatalf("Step 2 OutcomeUnknown err = %v, want ErrOutcomeUnknown", err1)
	}
	if !slices.Equal(rep1.Completed, []string{"info/refs"}) ||
		!slices.Equal(rep1.Uncertain, []string{"objects/info/packs"}) ||
		!slices.Equal(rep1.Unattempted, []string{"info/rev-cache"}) {
		t.Fatalf("Step 2 OutcomeUnknown report = %+v", rep1)
	}

	// 2. Step 3 remove failure retains Steps 1 & 2 in Completed!
	baseCT2 := filetree.NewMem(filetree.MemOptions{})
	if err := baseCT2.PublishFile(ctx, "info/rev-cache", []byte("x"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	ct2 := &faultTree{
		Tree: baseCT2,
		removeFn: func(context.Context, string) error {
			return errors.New("unlink denied")
		},
	}
	rep2, err2 := UpdateServerInfo(ctx, memRefs, memObjs, packs, ct2, filetree.NewMem(filetree.MemOptions{}), ServerInfoOptions{Force: true})
	if !errors.Is(err2, ErrStorageFailure) {
		t.Fatalf("Step 3 failure err = %v, want ErrStorageFailure", err2)
	}
	if !slices.Equal(rep2.Completed, []string{"info/refs", "objects/info/packs"}) || rep2.Failed != "info/rev-cache" {
		t.Fatalf("Step 3 failure report = %+v", rep2)
	}

	// 3. Cancellation occurring after Step 1's durable rename completes Step 1 and stops before Step 2!
	stepCtx, stepCancel := context.WithCancel(ctx)
	baseCT3 := filetree.NewMem(filetree.MemOptions{})
	ct3 := &faultTree{
		Tree: baseCT3,
		publishFn: func(pCtx context.Context, path string, data []byte, wOpts filetree.WriteOptions) error {
			err := baseCT3.PublishFile(pCtx, path, data, wOpts)
			stepCancel()
			return err
		},
	}
	rep3, err3 := UpdateServerInfo(stepCtx, memRefs, memObjs, packs, ct3, filetree.NewMem(filetree.MemOptions{}), ServerInfoOptions{Force: true})
	if !errors.Is(err3, context.Canceled) {
		t.Fatalf("inter-step cancel err = %v, want context.Canceled", err3)
	}
	if !slices.Equal(rep3.Written, []string{"info/refs"}) ||
		!slices.Equal(rep3.Completed, []string{"info/refs"}) ||
		!slices.Equal(rep3.Unattempted, []string{"objects/info/packs", "info/rev-cache"}) {
		t.Fatalf("inter-step cancel report = %+v", rep3)
	}

	// 4. DefaultServerInfoOptions returns Force=false.
	defOpts := DefaultServerInfoOptions()
	if defOpts.Force {
		t.Fatalf("DefaultServerInfoOptions() = %+v, want Force=false", defOpts)
	}

	// 5. Preflight <tree>/info obstruction check: regular file or symlink at <objectsDir>/info
	//    or <commonDir>/info fails in preflight BEFORE Step 1 without modifying info/refs!
	seedCommon := func() filetree.Tree {
		ct := filetree.NewMem(filetree.MemOptions{})
		if err := ct.PublishFile(ctx, "info/refs", []byte("original-refs\n"), filetree.WriteOptions{CreateParents: true}); err != nil {
			t.Fatal(err)
		}
		return ct
	}

	// 5a. Regular file at objectsTree "info" -> ErrStorageFailure, info/refs untouched!
	ctFile := seedCommon()
	otFile := filetree.NewMem(filetree.MemOptions{})
	if err := otFile.PublishFile(ctx, "info", []byte("not-a-dir"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	repFile, errFile := UpdateServerInfo(ctx, memRefs, memObjs, packs, ctFile, otFile, ServerInfoOptions{Force: true})
	if !errors.Is(errFile, ErrStorageFailure) {
		t.Fatalf("objectsTree regular file 'info': got %v, want ErrStorageFailure", errFile)
	}
	if len(repFile.Written) != 0 || !slices.Equal(repFile.Unattempted, allServerInfoSteps()) {
		t.Fatalf("objectsTree regular file 'info' report = %+v", repFile)
	}
	if got, _ := ctFile.ReadFile(ctx, "info/refs"); string(got) != "original-refs\n" {
		t.Fatalf("info/refs modified despite objects/info preflight failure: %q", got)
	}

	// 5b. Symlink at objectsTree "info" -> filetree.ErrOutsideRoot, info/refs untouched!
	ctSym := seedCommon()
	otSym := &faultTree{
		Tree: filetree.NewMem(filetree.MemOptions{}),
		lstatFn: func(_ context.Context, path string) (filetree.EntryInfo, error) {
			if path == "info" {
				return filetree.EntryInfo{Name: "info", Kind: filetree.KindSymlink}, nil
			}
			return filetree.EntryInfo{}, &filetree.NoEntryError{Path: path}
		},
	}
	repSym, errSym := UpdateServerInfo(ctx, memRefs, memObjs, packs, ctSym, otSym, ServerInfoOptions{Force: true})
	if !errors.Is(errSym, filetree.ErrOutsideRoot) {
		t.Fatalf("objectsTree symlink 'info': got %v, want filetree.ErrOutsideRoot", errSym)
	}
	if len(repSym.Written) != 0 || !slices.Equal(repSym.Unattempted, allServerInfoSteps()) {
		t.Fatalf("objectsTree symlink 'info' report = %+v", repSym)
	}
	if got, _ := ctSym.ReadFile(ctx, "info/refs"); string(got) != "original-refs\n" {
		t.Fatalf("info/refs modified despite objects/info symlink preflight failure: %q", got)
	}

	// 6. Post-Step-3 cancellation (occurring after Step 3's Remove completes) returns err == nil!
	postStep3Ctx, postStep3Cancel := context.WithCancel(ctx)
	baseCT4 := filetree.NewMem(filetree.MemOptions{})
	if err := baseCT4.PublishFile(ctx, "info/rev-cache", []byte("stale"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	ct4 := &faultTree{
		Tree: baseCT4,
		removeFn: func(rCtx context.Context, path string) error {
			err := baseCT4.Remove(rCtx, path)
			postStep3Cancel()
			return err
		},
	}
	rep4, err4 := UpdateServerInfo(postStep3Ctx, memRefs, memObjs, packs, ct4, filetree.NewMem(filetree.MemOptions{}), ServerInfoOptions{Force: true})
	if err4 != nil {
		t.Fatalf("post-Step-3 cancellation err = %v, want nil", err4)
	}
	if !slices.Equal(rep4.Completed, allServerInfoSteps()) || !slices.Equal(rep4.Removed, []string{"info/rev-cache"}) {
		t.Fatalf("post-Step-3 cancellation report = %+v", rep4)
	}
}

func TestUpdateServerInfoRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-info-refs-force",
		"REQ-repository-directory-static-rev-cache",
	)
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		force := rapid.Bool().Draw(rt, "force")
		hasRevCache := rapid.Bool().Draw(rt, "hasRevCache")
		branchCount := rapid.IntRange(0, 4).Draw(rt, "branchCount")

		refs, storeErr6 := refmem.New(format, refmem.DefaultOptions())
		if storeErr6 != nil {
			rt.Fatalf("refmem.New: %v", storeErr6)
		}
		objs, storeErr7 := objmem.New(format, objmem.DefaultOptions())
		if storeErr7 != nil {
			rt.Fatalf("objmem.New: %v", storeErr7)
		}
		var wantIDs []object.ID
		for i := range branchCount {
			bObj, err := object.NewBlob(ctx, format, object.NewStringContent(fmt.Sprintf("blob-%d", i)))
			if err != nil {
				rt.Fatal(err)
			}
			if err := objs.Persist(ctx, bObj); err != nil {
				rt.Fatal(err)
			}
			name := reference.MustNewName(fmt.Sprintf("refs/heads/b%d", i))
			if err := reference.Apply(ctx, refs, reference.Update{
				Name: name,
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(bObj.ID()),
			}); err != nil {
				rt.Fatal(err)
			}
			wantIDs = append(wantIDs, bObj.ID())
		}

		cTree := filetree.NewMem(filetree.MemOptions{})
		oTree := filetree.NewMem(filetree.MemOptions{})
		if hasRevCache {
			if err := cTree.PublishFile(ctx, "info/rev-cache", []byte("old"), filetree.WriteOptions{CreateParents: true}); err != nil {
				rt.Fatal(err)
			}
		}

		rep, err := UpdateServerInfo(ctx, refs, objs, PackInventoryFunc(func(context.Context) ([]string, error) {
			return nil, nil
		}), cTree, oTree, ServerInfoOptions{Force: force})
		if err != nil {
			rt.Fatalf("UpdateServerInfo: %v", err)
		}
		if hasRevCache && !slices.Equal(rep.Removed, []string{"info/rev-cache"}) {
			rt.Fatalf("expected info/rev-cache in Removed, got %+v", rep)
		}
		if !hasRevCache && !slices.Contains(rep.Unchanged, "info/rev-cache") {
			rt.Fatalf("expected info/rev-cache in Unchanged, got %+v", rep)
		}

		sv, err := OpenStatic(ctx, cTree, static.OpenOptions{
			Format: format,
			Bounds: static.DefaultDecodeBounds(),
		})
		if err != nil {
			rt.Fatalf("OpenStatic: %v", err)
		}
		if len(sv.AdvertisedRefs()) != len(wantIDs) {
			rt.Fatalf("len(AdvertisedRefs) = %d, want %d", len(sv.AdvertisedRefs()), len(wantIDs))
		}
	})
}

func TestOpenCommonTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, err := OpenCommonTree(nil); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("OpenCommonTree(nil) = %v, want ErrCapabilityUnavailable", err)
	}
	nonGitObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	nonGitRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	nonGitRepo, err := repository.New(nonGitObjs, nonGitRefs, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCommonTree(nonGitRepo); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("OpenCommonTree(nonGitRepo) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := OpenLayoutCommonTree(Layout{}, fsio.SharedPerm{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("OpenLayoutCommonTree(empty Layout) = %v, want ErrCapabilityUnavailable", err)
	}

	root := filepath.Join(realTempDir(t), "commontree.git")
	initOpts := DefaultInitOptions()
	initOpts.Bare = true
	repo, err := Init(ctx, root, initOpts)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = Close(repo) }()

	layout, _ := LayoutOf(repo)
	layoutTree, err := OpenLayoutCommonTree(layout, fsio.SharedPerm{})
	if err != nil {
		t.Fatalf("OpenLayoutCommonTree(layout): %v", err)
	}
	_ = layoutTree.Close()

	tree, err := OpenCommonTree(repo)
	if err != nil {
		t.Fatalf("OpenCommonTree(repo): %v", err)
	}
	defer func() { _ = tree.Close() }()

	if err := tree.PublishFile(ctx, "lost-found/other/probe", []byte("ok\n"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatalf("PublishFile: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "lost-found", "other", "probe"))
	if err != nil || string(got) != "ok\n" {
		t.Fatalf("ReadFile(probe) = (%q, %v), want ok\\n", got, err)
	}
}
