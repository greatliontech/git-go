package refs_test

import (
	"context"
	"errors"
	"testing"

	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

// Compile-time check that *cfgremote.RepositoryConfigStore implicitly satisfies
// porcrefs.ConfigReader and porcrefs.ConfigStore without porcrefs importing config/*.
var (
	_ porcrefs.ConfigReader = (*cfgremote.RepositoryConfigStore)(nil)
	_ porcrefs.ConfigStore  = (*cfgremote.RepositoryConfigStore)(nil)
)

func TestTargetConstructionAndSingleSourceOfTruth(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-inputs",
		"REQ-porcelain-programmatic",
		"REQ-porcelain-composition",
	)

	if _, err := porcrefs.ForRepository(nil); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.ForWorktree(nil); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(nil) = %v, want ErrInvalidOptions", err)
	}
	probeObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	probeRefs1, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	probeRefs256, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := porcrefs.ForStores(nil, probeRefs1, object.SHA1); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("ForStores(nil objs) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.ForStores(probeObjs, nil, object.SHA1); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("ForStores(nil refs) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.ForStores(probeObjs, probeRefs256, 0); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(SHA1 vs SHA256) = %v, want ErrFormatMismatch", err)
	}

	rig := newRefsRig(t)
	repoTgt, err := porcrefs.ForRepository(rig.repo)
	if err != nil || !repoTgt.Valid() || repoTgt.Format() != object.SHA1 {
		t.Fatalf("ForRepository = (%+v, %v)", repoTgt, err)
	}

	wtTgt := repoTgt.WithWorktree(rig.wt).WithConfig(rig.cfg)
	if wtTgt.Worktree() != rig.wt || wtTgt.References() != rig.wt.References() || wtTgt.Config() != rig.cfg || wtTgt.Reflogs() == nil {
		t.Fatalf("WithWorktree did not synchronize capabilities: %+v", wtTgt)
	}
	atts, err := wtTgt.Worktrees().WorktreeAttachments(context.Background())
	if err != nil || len(atts) != 1 || !atts[0].Unborn || atts[0].CheckedOutBranch.String() != "refs/heads/main" {
		t.Fatalf("WorktreeAttachments = (%+v, %v)", atts, err)
	}

	storesTgt, err := porcrefs.ForStores(rig.objs, rig.refs, 0)
	if err != nil || !storesTgt.Valid() || storesTgt.Format() != object.SHA1 {
		t.Fatalf("ForStores = (%+v, %v)", storesTgt, err)
	}

	// Verify ForWorktree(wt1).WithWorktree(wt2) dynamically reflects wt2 (zero stale wt1 closure),
	// and WithWorktree(nil) detaches Worktrees().
	refs2, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	_ = reference.Apply(rig.ctx, refs2, reference.Update{
		Name:    reference.MustNewName("HEAD"),
		NoDeref: true,
		New:     reference.SetSymbolic(reference.MustNewName("refs/heads/topic")),
	})
	ws2, err := worktree.NewTreeWorkspace(object.SHA1, nil, rig.objs)
	if err != nil {
		t.Fatal(err)
	}
	wt2Opts := worktree.DefaultOptions()
	wt2Opts.ID = "wt-two"
	idx2, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	wt2, err := worktree.OpenWithOptions(rig.repo.Objects(), refs2, ws2, idx2, wt2Opts)
	if err != nil {
		t.Fatal(err)
	}
	fw1, err := porcrefs.ForWorktree(rig.wt)
	if err != nil {
		t.Fatal(err)
	}
	fw2 := fw1.WithWorktree(wt2)
	atts2, err := fw2.Worktrees().WorktreeAttachments(rig.ctx)
	if err != nil || len(atts2) != 1 || atts2[0].WorktreeID != "wt-two" || atts2[0].CheckedOutBranch.String() != "refs/heads/topic" {
		t.Fatalf("WithWorktree(wt2) attachments = (%+v, %v), want wt-two on topic", atts2, err)
	}
	fwNil := fw2.WithWorktree(nil)
	if fwNil.Worktree() != nil || fwNil.Worktrees() != nil {
		t.Fatalf("WithWorktree(nil) left stale worktree state: wt=%v worktrees=%v", fwNil.Worktree(), fwNil.Worktrees())
	}

	// Attaching a Worktree with a different object.Store or Format is rejected by validateRead!
	otherObjs, storeErr2 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("objmem.New: %v", storeErr2)
	}
	otherWS, _ := worktree.NewTreeWorkspace(object.SHA1, nil, otherObjs)
	otherIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	otherWT, err := worktree.OpenWithOptions(otherObjs, refs2, otherWS, otherIdx, worktree.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	mismatchedTgt := fw1.WithWorktree(otherWT)
	if _, err := porcrefs.ListReferences(rig.ctx, mismatchedTgt, porcrefs.DefaultListReferencesOptions()); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("ListReferences(mismatched worktree objs) = %v, want ErrInvalidOptions", err)
	}

	// Read-only ConfigReader satisfies ListReferences and CreateBranch without tracking write,
	// while failing with object.ErrCapabilityUnavailable when tracking/section mutation is requested!
	c := rig.putCommit(t, map[string]string{"x.txt": "1\n"}, nil, "seed\n", 1700000100)
	rig.setRef(t, "refs/heads/main", c.ID())
	rig.setRef(t, "refs/remotes/origin/main", c.ID())
	roCfg := struct{ porcrefs.ConfigReader }{ConfigReader: rig.cfg}
	roTgt := repoTgt.WithConfig(roCfg)
	if _, err := porcrefs.ListReferences(rig.ctx, roTgt, porcrefs.DefaultListReferencesOptions()); err != nil {
		t.Fatalf("ListReferences(read-only ConfigReader): %v", err)
	}
	if _, err := porcrefs.CreateBranch(rig.ctx, roTgt, porcrefs.CreateBranchOptions{
		Name:       "no-track-branch",
		StartPoint: "main",
	}); err != nil {
		t.Fatalf("CreateBranch(read-only ConfigReader without tracking write): %v", err)
	}
	if _, err := porcrefs.CreateBranch(rig.ctx, roTgt, porcrefs.CreateBranchOptions{
		Name:       "needs-track",
		StartPoint: "origin/main",
		Track:      porcrefs.TrackDirect,
	}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("CreateBranch(read-only ConfigReader + TrackDirect) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := porcrefs.SetBranchUpstream(rig.ctx, roTgt, porcrefs.SetBranchUpstreamOptions{
		Branch:   "no-track-branch",
		Upstream: "origin/main",
	}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("SetBranchUpstream(read-only ConfigReader) = %v, want ErrCapabilityUnavailable", err)
	}

	// Custom ImplicitHead on Repository and WithHeadRef on store Target are honored
	// across CreateBranch, SetBranchUpstream, UnsetBranchUpstream, CreateTag, and ListReferences
	// even when standard "HEAD" does not exist!
	sessionHead := reference.MustNewName("SESSION_HEAD")
	customRefs, storeErr3 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("refmem.New: %v", storeErr3)
	}
	cHead := rig.putCommit(t, map[string]string{"h.txt": "head\n"}, nil, "session head\n", 1700000400)
	_ = reference.Apply(rig.ctx, customRefs, reference.Update{
		Name:    reference.MustNewName("refs/heads/session"),
		New:     reference.SetDirect(cHead.ID()),
		NoDeref: true,
	})
	_ = reference.Apply(rig.ctx, customRefs, reference.Update{
		Name:    reference.MustNewName("refs/remotes/origin/session"),
		New:     reference.SetDirect(cHead.ID()),
		NoDeref: true,
	})
	_ = reference.Apply(rig.ctx, customRefs, reference.Update{
		Name:    sessionHead,
		New:     reference.SetSymbolic(reference.MustNewName("refs/heads/session")),
		NoDeref: true,
	})
	customRepoOpts := repository.DefaultOptions()
	customRepoOpts.ImplicitHead = sessionHead
	customRepo, err := repository.New(rig.objs, customRefs, customRepoOpts)
	if err != nil {
		t.Fatal(err)
	}
	customRepoTgt, err := porcrefs.ForRepository(customRepo)
	if err != nil {
		t.Fatal(err)
	}
	if customRepoTgt.HeadRef() != sessionHead {
		t.Fatalf("ForRepository.HeadRef() = %q, want %q", customRepoTgt.HeadRef(), sessionHead)
	}
	customStoreTgt, err := porcrefs.ForStores(rig.objs, customRefs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if customStoreTgt.HeadRef().String() != "HEAD" {
		t.Fatalf("default ForStores.HeadRef() = %q, want HEAD", customStoreTgt.HeadRef())
	}
	customStoreTgt = customStoreTgt.WithHeadRef(sessionHead).WithConfig(newMemRefsConfigStore())
	if customStoreTgt.HeadRef() != sessionHead {
		t.Fatalf("WithHeadRef.HeadRef() = %q, want %q", customStoreTgt.HeadRef(), sessionHead)
	}

	cbRes, err := porcrefs.CreateBranch(rig.ctx, customStoreTgt, porcrefs.CreateBranchOptions{
		Name:         "from-session",
		CreateReflog: true,
	})
	if err != nil || cbRes.CommitID != cHead.ID() {
		t.Fatalf("CreateBranch(default SESSION_HEAD) = (%+v, %v)", cbRes, err)
	}
	if _, err := porcrefs.SetBranchUpstream(rig.ctx, customStoreTgt, porcrefs.SetBranchUpstreamOptions{
		UpstreamRef: reference.MustNewName("refs/remotes/origin/session"),
	}); err != nil {
		t.Fatalf("SetBranchUpstream(implicit SESSION_HEAD branch): %v", err)
	}
	if _, err := porcrefs.UnsetBranchUpstream(rig.ctx, customStoreTgt, porcrefs.UnsetBranchUpstreamOptions{}); err != nil {
		t.Fatalf("UnsetBranchUpstream(implicit SESSION_HEAD branch): %v", err)
	}
	ctOpts := porcrefs.DefaultCreateTagOptions()
	ctOpts.Name = "v-session"
	ctRes, err := porcrefs.CreateTag(rig.ctx, customRepoTgt, ctOpts)
	if err != nil || ctRes.TagResult.RefTargetID() != cHead.ID() {
		t.Fatalf("CreateTag(default ImplicitHead) = (%+v, %v)", ctRes, err)
	}
	lrRes, err := porcrefs.ListReferences(rig.ctx, customRepoTgt, porcrefs.ListReferencesOptions{
		Namespace:   porcrefs.ListNamespaceTags,
		IncludeHEAD: true,
		PointsAt:    []string{""},
	})
	if err != nil || len(lrRes.Records) != 2 || lrRes.Records[0].Name != sessionHead {
		t.Fatalf("ListReferences(IncludeHEAD + PointsAt empty with ImplicitHead) = (%+v, %v)", lrRes, err)
	}

	// Overriding HeadRef on ForWorktree(wt) detaches Worktree() while keeping store
	// capabilities intact, and zero Name normalizes to "HEAD".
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
	customWT, err := worktree.OpenWithOptions(rig.objs, customRefs, customWS, customIdx, wtCustomOpts)
	if err != nil {
		t.Fatal(err)
	}
	wtCustomTgt, err := porcrefs.ForWorktree(customWT)
	if err != nil || wtCustomTgt.HeadRef() != sessionHead || wtCustomTgt.Worktree() != customWT {
		t.Fatalf("ForWorktree(customWT) = (%+v, %v)", wtCustomTgt, err)
	}
	if sameHead := wtCustomTgt.WithHeadRef(sessionHead); sameHead.Worktree() != customWT || sameHead.HeadRef() != sessionHead {
		t.Fatalf("WithHeadRef(same) = (HeadRef=%s, wt=%v), want (%s, %v)", sameHead.HeadRef(), sameHead.Worktree(), sessionHead, customWT)
	}
	resetHeadTgt := wtCustomTgt.WithHeadRef(reference.Name{})
	if resetHeadTgt.HeadRef() != reference.MustNewName("HEAD") || resetHeadTgt.Worktree() != nil || !resetHeadTgt.Valid() {
		t.Fatalf("WithHeadRef(zero) = (HeadRef=%s, wt=%v, valid=%v), want (HEAD, nil, true)", resetHeadTgt.HeadRef(), resetHeadTgt.Worktree(), resetHeadTgt.Valid())
	}
	altHead := reference.MustNewName("ALT_HEAD")
	_ = reference.Apply(rig.ctx, customRefs, reference.Update{
		Name:    altHead,
		New:     reference.SetDirect(cHead.ID()),
		NoDeref: true,
	})
	detachedHeadTgt := wtTgt.WithHeadRef(altHead)
	if detachedHeadTgt.HeadRef() != altHead || detachedHeadTgt.Worktree() != nil || detachedHeadTgt.References() != rig.wt.References() {
		t.Fatalf("ForWorktree.WithHeadRef(alt) = (HeadRef=%s, wt=%v)", detachedHeadTgt.HeadRef(), detachedHeadTgt.Worktree())
	}
}

func TestRefsCustomHeadRefRevparseAndHistoryAliasing(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-inputs",
		"REQ-architecture-substitution",
	)

	rig := newRefsRig(t)
	cBase := rig.putCommit(t, map[string]string{"f.txt": "base\n"}, nil, "base\n", 1700000100)
	cOther := rig.putCommit(t, map[string]string{"f.txt": "other\n"}, []object.Commit{cBase}, "other\n", 1700000120)
	cPrev := rig.putCommit(t, map[string]string{"f.txt": "prev\n"}, []object.Commit{cBase}, "prev\n", 1700000140)
	cMain := rig.putCommit(t, map[string]string{"f.txt": "main\n"}, []object.Commit{cBase}, "main\n", 1700000160)
	cSess1 := rig.putCommit(t, map[string]string{"f.txt": "sess1\n"}, []object.Commit{cBase}, "sess1\n", 1700000180)
	cSess2 := rig.putCommit(t, map[string]string{"f.txt": "sess2\n"}, []object.Commit{cSess1}, "sess2\n", 1700000200)

	customHead := reference.MustNewName("HEAD_WT")
	ident := object.Identity{Name: "Test", Email: "t@e", When: object.RecordedTime{Seconds: 1700000210}}

	rig.setRef(t, "HEAD", cOther.ID())
	rig.setRef(t, "refs/heads/main", cMain.ID())
	rig.setRef(t, "refs/heads/prev", cPrev.ID())

	// Record reflogs on refs/heads/session and customHead via reflog.Update.
	if _, err := reflog.Update(rig.ctx, rig.refs, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name:    reference.MustNewName("refs/heads/session"),
				Old:     reference.ExpectNoRef(),
				New:     reference.SetDirect(cSess1.ID()),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "commit: sess1"}),
			},
			{
				Name:    customHead,
				Old:     reference.ExpectNoRef(),
				New:     reference.SetDirect(cSess1.ID()),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "commit: sess1"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reflog.Update(rig.ctx, rig.refs, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name:    reference.MustNewName("refs/heads/session"),
				Old:     reference.ExpectID(cSess1.ID()),
				New:     reference.SetDirect(cSess2.ID()),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "commit: sess2"}),
			},
			{
				Name:    customHead,
				Old:     reference.ExpectID(cSess1.ID()),
				New:     reference.SetSymbolic(reference.MustNewName("refs/heads/session")),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "checkout: moving from prev to session"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	tgt, err := porcrefs.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	tgt = tgt.WithHeadRef(customHead).WithConfig(rig.cfg)

	for i, tc := range []struct {
		spec string
		want object.ID
	}{
		{"HEAD~1", cSess1.ID()},
		{"@", cSess2.ID()},
		{"@{0}", cSess2.ID()},
		{"HEAD@{1}", cSess1.ID()},
		{"@{-1}", cPrev.ID()},
	} {
		bName := reference.MustNewName("refs/heads/from-spec-" + string(rune('a'+i)))
		cbRes, cbErr := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
			BranchRef:  bName,
			StartPoint: tc.spec,
		})
		if cbErr != nil || cbRes.CommitID != tc.want {
			t.Fatalf("CreateBranch(StartPoint=%q) = (%+v, %v), want %s", tc.spec, cbRes, cbErr, tc.want)
		}

		ctOpts := porcrefs.DefaultCreateTagOptions()
		ctOpts.Name = "tag-spec-" + string(rune('a'+i))
		ctOpts.Target = tc.spec
		ctRes, ctErr := porcrefs.CreateTag(rig.ctx, tgt, ctOpts)
		if ctErr != nil || ctRes.TagResult.RefTargetID() != tc.want {
			t.Fatalf("CreateTag(Target=%q) = (%+v, %v), want %s", tc.spec, ctRes, ctErr, tc.want)
		}

		lrRes, lrErr := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
			Namespace: porcrefs.ListNamespaceTags,
			PointsAt:  []string{tc.spec},
		})
		if lrErr != nil || len(lrRes.Records) == 0 || lrRes.Records[0].TargetID != tc.want {
			t.Fatalf("ListReferences(PointsAt=%q) = (%+v, %v), want %s", tc.spec, lrRes.Records, lrErr, tc.want)
		}
	}

	// "..main" resolves against aliased HEAD and fails cleanly as a range expression (ErrInvalidOptions).
	if _, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		Name:       "bad-range",
		StartPoint: "..main",
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("CreateBranch(StartPoint=..main) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.CreateTag(rig.ctx, tgt, porcrefs.CreateTagOptions{
		Name:   "bad-range-tag",
		Target: "..main",
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("CreateTag(Target=..main) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.ListReferences(rig.ctx, tgt, porcrefs.ListReferencesOptions{
		PointsAt: []string{"..main"},
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("ListReferences(PointsAt=..main) = %v, want ErrInvalidOptions", err)
	}
}
