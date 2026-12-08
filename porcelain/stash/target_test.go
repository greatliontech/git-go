package stash_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	porcstash "github.com/greatliontech/git-go/porcelain/stash"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

type readOnlyObjReader struct{ inner object.Reader }

func (r readOnlyObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.inner.Object(ctx, id)
}

type readOnlyRefReader struct{ inner reference.Reader }

func (r readOnlyRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return r.inner.Lookup(ctx, name)
}

type plainRefStoreWithoutHistory struct{ inner reference.Store }

func (s plainRefStoreWithoutHistory) Format() object.Format { return s.inner.Format() }
func (s plainRefStoreWithoutHistory) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.inner.Lookup(ctx, name)
}
func (s plainRefStoreWithoutHistory) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.inner.Each(ctx, prefix, fn)
}
func (s plainRefStoreWithoutHistory) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return s.inner.Update(ctx, b)
}

func TestStashTargetSingleSourceOfTruthAndFormatAgreement(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-stash-inputs",
		"REQ-stash-composition",
		"REQ-stash-precedence",
		"REQ-stash-cancel",
		"REQ-stash-no-implicit",
	)

	if _, err := porcstash.ForWorktree(nil); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcstash.ForRepository(nil); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) = %v, want ErrInvalidOptions", err)
	}
	objs1, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs256, storeErr2 := refmem.New(object.SHA256, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	if _, err := porcstash.ForStores(nil, refs256, object.FormatUnset); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("ForStores(nil, refs) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcstash.ForStores(objs1, nil, object.FormatUnset); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("ForStores(objs, nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcstash.ForStores(objs1, refs256, object.FormatUnset); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(SHA1, SHA256) = %v, want ErrFormatMismatch", err)
	}

	rig := newStashRig(t)
	storeTgt, err := porcstash.ForStores(rig.objs, rig.refs, object.FormatUnset)
	if err != nil || !storeTgt.Valid() || storeTgt.Format() != object.SHA1 {
		t.Fatalf("ForStores = (%+v, %v)", storeTgt, err)
	}
	repoTgt, err := porcstash.ForRepository(rig.repo)
	if err != nil || !repoTgt.Valid() || repoTgt.Objects() != rig.repo.Objects() || repoTgt.References() != rig.repo.References() {
		t.Fatalf("ForRepository = (%+v, %v)", repoTgt, err)
	}
	withWT := repoTgt.WithWorktree(rig.wt)
	if withWT.Worktree() != rig.wt || withWT.Objects() != rig.repo.Objects() {
		t.Fatalf("WithWorktree = %+v", withWT)
	}
	clearedWT := withWT.WithWorktree(nil)
	if clearedWT.Worktree() != nil || clearedWT.Objects() != rig.repo.Objects() {
		t.Fatalf("WithWorktree(nil) = %+v", clearedWT)
	}

	// Attaching a Worktree whose object.Store differs from Target.Objects() is refused in preflight!
	otherObjs, storeErr3 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("objmem.New: %v", storeErr3)
	}
	otherWS, _ := worktree.NewTreeWorkspace(object.SHA1, nil, otherObjs)
	otherIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	otherWT, err := worktree.OpenWithOptions(otherObjs, rig.refs, otherWS, otherIdx, worktree.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := porcstash.List(rig.ctx, repoTgt.WithWorktree(otherWT)); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("List(mismatched worktree objs) = %v, want ErrInvalidOptions", err)
	}

	// Store/Push/Import on a reference.Store lacking reflog.BatchUpdater must fail
	// upfront with ErrCapabilityUnavailable before persisting objects or deleting historyless refs/stash!
	cInit := rig.seedMainAt(t, map[string]string{"f.txt": "v1\n"}, "init\n", 1700000100)
	rig.writeFile(t, "f.txt", "dirty\n")
	cr, err := porcstash.Create(rig.ctx, rig.target(t), porcstash.CreateOptions{
		Author:    rig.actor(1700000150),
		Committer: rig.actor(1700000150),
	})
	if err != nil {
		t.Fatal(err)
	}
	rawNoHistRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	noHistRefs := plainRefStoreWithoutHistory{inner: rawNoHistRefs}
	_, _ = noHistRefs.Update(rig.ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("HEAD"), New: reference.SetDirect(cInit.ID()), NoDeref: true},
			{Name: reference.MustNewName("refs/stash"), New: reference.SetDirect(cr.StashCommitID), NoDeref: true},
		},
	})
	noHistWT, err := worktree.OpenWithOptions(rig.repo.Objects(), noHistRefs, rig.ws, rig.idxStore, worktree.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	noHistTgt, _ := porcstash.ForWorktree(noHistWT)
	if _, err := porcstash.Push(rig.ctx, noHistTgt, porcstash.DefaultPushOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Push(no BatchUpdater) = %v, want ErrCapabilityUnavailable", err)
	}
	// Historyless refs/stash must STILL exist untouched!
	if val, err := noHistRefs.Lookup(rig.ctx, reference.MustNewName("refs/stash")); err != nil || val.TargetID() != cr.StashCommitID {
		t.Fatalf("refs/stash deleted when BatchUpdater was unavailable: (%+v, %v)", val, err)
	}
	noHistStoreTgt, _ := porcstash.ForStores(rig.objs, noHistRefs, object.SHA1)
	if _, err := porcstash.Store(rig.ctx, noHistStoreTgt, porcstash.StoreOptions{StashID: cr.StashCommitID}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Store(no BatchUpdater) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := porcstash.Import(rig.ctx, noHistStoreTgt, porcstash.ImportOptions{CommitID: cr.StashCommitID}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Import(no BatchUpdater) = %v, want ErrCapabilityUnavailable", err)
	}

	trSrc := revision.TrackingSourceFunc(func(_ string) (revision.BranchTracking, bool) {
		return revision.BranchTracking{Upstream: reference.MustNewName("refs/remotes/origin/main")}, true
	})
	withTr := clearedWT.WithTracking(trSrc)
	if withTr.Tracking() == nil {
		t.Fatal("WithTracking did not retain TrackingSource")
	}

	// Read-only Reader target supports List without requiring Store capabilities,
	// while mutating Store/Clear/Drop report ErrCapabilityUnavailable.
	roObjs := readOnlyObjReader{inner: rig.objs}
	roRefs := readOnlyRefReader{inner: rig.refs}
	if _, err := porcstash.ForStores(roObjs, roRefs, object.FormatUnset); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("ForStores(readers, zero format) = %v, want ErrInvalidOptions", err)
	}
	roTgt, err := porcstash.ForStores(roObjs, roRefs, object.SHA1)
	if err != nil {
		t.Fatalf("ForStores(readers, SHA1): %v", err)
	}
	roList, err := porcstash.List(rig.ctx, roTgt)
	if err != nil || len(roList) != 0 {
		t.Fatalf("List(read-only target) = (%+v, %v)", roList, err)
	}
	if _, err := porcstash.Store(rig.ctx, roTgt, porcstash.DefaultStoreOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Store(read-only target) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := porcstash.Clear(rig.ctx, roTgt, porcstash.DefaultClearOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Clear(read-only target) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := porcstash.Drop(rig.ctx, roTgt, porcstash.DefaultDropOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Drop(read-only target) = %v, want ErrCapabilityUnavailable", err)
	}

	// Store-only target can run List cleanly, while Push requires ForWorktree (`REQ-stash-precedence`).
	entries, err := porcstash.List(rig.ctx, storeTgt)
	if err != nil || len(entries) != 0 {
		t.Fatalf("List(empty store target) = (%+v, %v)", entries, err)
	}
	if _, err := porcstash.Push(rig.ctx, storeTgt, porcstash.DefaultPushOptions()); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Push(store-only target) = %v, want ErrInvalidOptions", err)
	}

	// Already-cancelled context stops before reads (`REQ-stash-cancel`, `REQ-stash-precedence`).
	cctx, cancel := context.WithCancel(rig.ctx)
	cancel()
	if _, err := porcstash.List(cctx, storeTgt); !errors.Is(err, context.Canceled) {
		t.Fatalf("List(canceled) = %v, want context.Canceled", err)
	}

	// Read-only porcwt.ConfigReader (without mutating ConfigStore methods) attaches cleanly via Target.WithConfig.
	var roCfg porcwt.ConfigReader = stashReadOnlyConfigReader{}
	withRO := storeTgt.WithConfig(roCfg)
	if withRO.Config() != roCfg {
		t.Fatalf("Target.WithConfig(read-only ConfigReader) did not round-trip")
	}

	// Verify ForRepository captures repo.ImplicitHead() and WithHeadRef / HeadRef() work cleanly.
	sessionHead := reference.MustNewName("SESSION_HEAD")
	customRepoOpts := repository.DefaultOptions()
	customRepoOpts.ImplicitHead = sessionHead
	customRepo, err := repository.New(rig.objs, rig.refs, customRepoOpts)
	if err != nil {
		t.Fatal(err)
	}
	customRepoTgt, err := porcstash.ForRepository(customRepo)
	if err != nil {
		t.Fatal(err)
	}
	if customRepoTgt.HeadRef() != sessionHead {
		t.Fatalf("ForRepository.HeadRef() = %q, want %q", customRepoTgt.HeadRef(), sessionHead)
	}
	if storeTgt.HeadRef().String() != "HEAD" {
		t.Fatalf("default ForStores.HeadRef() = %q, want HEAD", storeTgt.HeadRef())
	}
	if storeTgt.WithHeadRef(sessionHead).HeadRef() != sessionHead {
		t.Fatalf("WithHeadRef.HeadRef() = %q, want %q", storeTgt.WithHeadRef(sessionHead).HeadRef(), sessionHead)
	}

	// ForWorktree(wt).WithHeadRef(other) detaches Worktree() while keeping store capabilities,
	// and WithHeadRef(reference.Name{}) normalizes to "HEAD".
	wtCustomOpts := worktree.DefaultOptions()
	wtCustomOpts.HeadRef = sessionHead
	customWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, rig.objs)
	if err != nil {
		t.Fatal(err)
	}
	customIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	customWT, err := worktree.OpenWithOptions(rig.objs, rig.refs, customWS, customIdx, wtCustomOpts)
	if err != nil {
		t.Fatal(err)
	}
	wtCustomTgt, err := porcstash.ForWorktree(customWT)
	if err != nil || wtCustomTgt.HeadRef() != sessionHead || wtCustomTgt.Worktree() != customWT {
		t.Fatalf("ForWorktree(customWT) = (%+v, %v)", wtCustomTgt, err)
	}
	if sameHead := wtCustomTgt.WithHeadRef(sessionHead); sameHead.Worktree() != customWT || sameHead.HeadRef() != sessionHead {
		t.Fatalf("WithHeadRef(same) = (HeadRef=%s, wt=%v)", sameHead.HeadRef(), sameHead.Worktree())
	}
	resetWTTgt := wtCustomTgt.WithHeadRef(reference.Name{})
	if resetWTTgt.HeadRef() != reference.MustNewName("HEAD") || resetWTTgt.Worktree() != nil || !resetWTTgt.Valid() {
		t.Fatalf("WithHeadRef(zero) = (HeadRef=%s, wt=%v, valid=%v), want (HEAD, nil, true)", resetWTTgt.HeadRef(), resetWTTgt.Worktree(), resetWTTgt.Valid())
	}

	baseWTTgt := rig.target(t)
	detachedWTTgt := baseWTTgt.WithHeadRef(sessionHead)
	if detachedWTTgt.HeadRef() != sessionHead || detachedWTTgt.Worktree() != nil || !detachedWTTgt.Valid() {
		t.Fatalf("ForWorktree.WithHeadRef(other) = (HeadRef=%s, wt=%v, valid=%v)", detachedWTTgt.HeadRef(), detachedWTTgt.Worktree(), detachedWTTgt.Valid())
	}
	if _, err := porcstash.List(rig.ctx, detachedWTTgt); err != nil {
		t.Fatalf("List(detached ForWorktree.WithHeadRef): %v", err)
	}
	if _, err := porcstash.Push(rig.ctx, detachedWTTgt, porcstash.DefaultPushOptions()); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Push(detached ForWorktree.WithHeadRef) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcstash.Apply(rig.ctx, detachedWTTgt, porcstash.DefaultApplyOptions()); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Apply(detached ForWorktree.WithHeadRef) = %v, want ErrInvalidOptions", err)
	}
}

func TestStashCustomHeadRefRevparseAndHistoryAliasing(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-stash-inputs",
		"REQ-stash-select",
		"REQ-architecture-substitution",
	)

	rig := newStashRig(t)
	cBase := rig.seedMainAt(t, map[string]string{"f.txt": "base\n"}, "base\n", 1700000100)

	// Create two real stash commits s1 (f.txt="stash1\n") and s2 (f.txt="stash2\n", parent=s1!)
	// Wait: for Show, any 2-parent stash commit works; let's create sPrev, s1, and s2 via Create!
	rig.writeFile(t, "f.txt", "prev-stash\n")
	crPrev, err := porcstash.Create(rig.ctx, rig.target(t), porcstash.CreateOptions{
		Author:    rig.actor(1700000110),
		Committer: rig.actor(1700000110),
	})
	if err != nil {
		t.Fatal(err)
	}
	rig.writeFile(t, "f.txt", "stash-v1\n")
	cr1, err := porcstash.Create(rig.ctx, rig.target(t), porcstash.CreateOptions{
		Author:    rig.actor(1700000120),
		Committer: rig.actor(1700000120),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Push cr1 onto refs/stash and export an export-chain tip `expRes.TipCommitID` whose parent[0] is root!
	baseTgt := rig.target(t)
	if _, err := porcstash.Store(rig.ctx, baseTgt, porcstash.StoreOptions{
		StashID:   cr1.StashCommitID,
		Message:   "s1",
		Committer: rig.actor(1700000130),
	}); err != nil {
		t.Fatal(err)
	}
	expRes, err := porcstash.Export(rig.ctx, baseTgt, porcstash.DefaultExportOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := porcstash.Clear(rig.ctx, baseTgt, porcstash.DefaultClearOptions()); err != nil {
		t.Fatal(err)
	}

	// Build a second stash cr2 whose H parent is cr1.StashCommitID so HEAD~1 from cr2 is cr1!
	// Advance HEAD to cr1.StashCommitID on main to capture cr2 cleanly:
	if err := reference.Apply(rig.ctx, rig.refs, reference.Update{
		Name:    reference.MustNewName("refs/heads/main"),
		New:     reference.SetDirect(cr1.StashCommitID),
		NoDeref: true,
	}); err != nil {
		t.Fatal(err)
	}
	rig.writeFile(t, "f.txt", "stash-v2\n")
	cr2, err := porcstash.Create(rig.ctx, baseTgt, porcstash.CreateOptions{
		Author:    rig.actor(1700000140),
		Committer: rig.actor(1700000140),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Point root "HEAD" at cBase (NOT a stash commit!), "refs/heads/main" at cr1, "refs/heads/prev" at crPrev,
	// and customHead ("HEAD_WT") -> "refs/heads/session" at cr2 with reflogs!
	customHead := reference.MustNewName("HEAD_WT")
	ident := object.Identity{Name: "Test", Email: "t@e", When: object.RecordedTime{Seconds: 1700000200}}
	if _, err := rig.refs.Update(rig.ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("HEAD"), New: reference.SetDirect(cBase.ID()), NoDeref: true},
			{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(cr1.StashCommitID), NoDeref: true},
			{Name: reference.MustNewName("refs/heads/prev"), New: reference.SetDirect(crPrev.StashCommitID), NoDeref: true},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := reflog.Update(rig.ctx, rig.refs, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name:    reference.MustNewName("refs/heads/session"),
				Old:     reference.ExpectNoRef(),
				New:     reference.SetDirect(cr1.StashCommitID),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "commit: cr1"}),
			},
			{
				Name:    customHead,
				Old:     reference.ExpectNoRef(),
				New:     reference.SetDirect(cr1.StashCommitID),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "commit: cr1"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reflog.Update(rig.ctx, rig.refs, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name:    reference.MustNewName("refs/heads/session"),
				Old:     reference.ExpectID(cr1.StashCommitID),
				New:     reference.SetDirect(cr2.StashCommitID),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "commit: cr2"}),
			},
			{
				Name:    customHead,
				Old:     reference.ExpectID(cr1.StashCommitID),
				New:     reference.SetSymbolic(reference.MustNewName("refs/heads/session")),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "checkout: moving from prev to session"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	customTgt, err := porcstash.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	customTgt = customTgt.WithHeadRef(customHead)

	for _, tc := range []struct {
		rev  string
		want object.ID
	}{
		{"HEAD~1", cr1.StashCommitID},
		{"@", cr2.StashCommitID},
		{"@{0}", cr2.StashCommitID},
		{"HEAD@{1}", cr1.StashCommitID},
		{"@{-1}", crPrev.StashCommitID},
	} {
		shRes, shErr := porcstash.Show(rig.ctx, customTgt, porcstash.ShowOptions{
			Selector: porcstash.AtRevision(tc.rev),
		})
		if shErr != nil || shRes.Selection.CommitID != tc.want {
			t.Fatalf("Show(AtRevision(%q)) = (%+v, %v), want %s", tc.rev, shRes.Selection, shErr, tc.want)
		}
	}
	if _, err := porcstash.Show(rig.ctx, customTgt, porcstash.ShowOptions{
		Selector: porcstash.AtRevision("..main"),
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Show(AtRevision(..main)) = %v, want ErrInvalidOptions", err)
	}

	// Verify Import with Revision: "@", "@{0}", "@{-1}", "EXPORT_HEAD", and "..main" (rejected as range) on customHead!
	expHead := reference.MustNewName("EXPORT_HEAD")
	if err := reference.Apply(rig.ctx, rig.refs, reference.Update{
		Name:    reference.MustNewName("refs/heads/prev-export"),
		New:     reference.SetDirect(expRes.RootCommitID),
		NoDeref: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reflog.Update(rig.ctx, rig.refs, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name:    expHead,
				Old:     reference.ExpectNoRef(),
				New:     reference.SetDirect(expRes.RootCommitID),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "seed root"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reflog.Update(rig.ctx, rig.refs, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name:    expHead,
				Old:     reference.ExpectID(expRes.RootCommitID),
				New:     reference.SetDirect(expRes.TipCommitID),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "checkout: moving from prev-export to tip"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	impTgt := customTgt.WithHeadRef(expHead)
	for _, rev := range []string{"EXPORT_HEAD", "@", "@{0}", "HEAD~1", "@{-1}"} {
		impRes, impErr := porcstash.Import(rig.ctx, impTgt, porcstash.ImportOptions{
			Revision: rev,
		})
		if impErr != nil {
			t.Fatalf("Import(Revision=%q) failed: %v", rev, impErr)
		}
		if (rev == "HEAD~1" || rev == "@{-1}") && impRes.TipCommitID != expRes.RootCommitID {
			t.Fatalf("Import(Revision=%q) TipCommitID = %s, want root %s", rev, impRes.TipCommitID, expRes.RootCommitID)
		}
		if (rev == "EXPORT_HEAD" || rev == "@" || rev == "@{0}") && impRes.TipCommitID != expRes.TipCommitID {
			t.Fatalf("Import(Revision=%q) TipCommitID = %s, want tip %s", rev, impRes.TipCommitID, expRes.TipCommitID)
		}
	}
	if _, err := porcstash.Import(rig.ctx, impTgt, porcstash.ImportOptions{
		Revision: "..main",
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Import(Revision=..main) = %v, want ErrInvalidOptions", err)
	}
}

type stashReadOnlyConfigReader struct{}

func (stashReadOnlyConfigReader) ReadBranchSettings(context.Context) (settings.BranchSettings, error) {
	return settings.BranchSettings{}, nil
}

func (stashReadOnlyConfigReader) LookupBranchTracking(context.Context, string, object.Format, reference.Reader) (settings.BranchTrackingInfo, error) {
	return settings.BranchTrackingInfo{}, nil
}

func (stashReadOnlyConfigReader) ResolveRemoteTrackingMatches(context.Context, reference.Name, object.Format) ([]settings.RemoteTrackingMatch, error) {
	return nil, nil
}

func (stashReadOnlyConfigReader) GuessCheckoutRemoteBranches(context.Context, string, object.Format) (settings.CheckoutRemoteGuess, error) {
	return settings.CheckoutRemoteGuess{}, nil
}
