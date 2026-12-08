package worktree_test

import (
	"context"
	"errors"
	"testing"

	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	porcsub "github.com/greatliontech/git-go/porcelain/submodule"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

var (
	_ porcwt.ConfigReader = (*cfgremote.RepositoryConfigStore)(nil)
	_ porcwt.ConfigStore  = (*cfgremote.RepositoryConfigStore)(nil)
)

func TestTargetConstructionAndCapabilityWiring(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-programmatic",
		"REQ-porcelain-inputs",
		"REQ-porcelain-precedence",
		"REQ-porcelain-composition",
	)

	if _, err := porcwt.ForWorktree(nil); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.ForRepository(nil); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) = %v, want ErrInvalidOptions", err)
	}
	var zero porcwt.Target
	if zero.Valid() {
		t.Fatal("zero Target should not be Valid")
	}

	rig := newWTRig(t)
	repoTgt, err := porcwt.ForRepository(rig.repo)
	if err != nil || !repoTgt.Valid() || repoTgt.Format() != object.SHA1 {
		t.Fatalf("ForRepository(bare-style repo) = (%+v, %v)", repoTgt, err)
	}
	base, err := porcwt.ForWorktree(rig.wt)
	if err != nil {
		t.Fatalf("ForWorktree: %v", err)
	}
	if !base.Valid() || base.Worktree() != rig.wt {
		t.Fatal("ForWorktree did not preserve *worktree.Worktree")
	}

	trSrc := revision.TrackingSourceFunc(func(_ string) (revision.BranchTracking, bool) {
		return revision.BranchTracking{
			Upstream: reference.MustNewName("refs/remotes/origin/main"),
		}, true
	})
	wtSrc := porcrefs.WorktreeSourceFunc(func(_ context.Context) ([]porcrefs.WorktreeAttachment, error) {
		return nil, nil
	})
	subTgt, err := porcsub.ForWorktree(rig.wt)
	if err != nil {
		t.Fatalf("porcsub.ForWorktree: %v", err)
	}

	full := base.WithConfig(rig.cfg).WithTracking(trSrc).WithWorktrees(wtSrc).WithSubmodules(&subTgt)
	if full.Config() != rig.cfg || full.Tracking() == nil || full.Worktrees() == nil || full.Submodules() != &subTgt {
		t.Fatal("Target.With* builders did not retain capabilities")
	}
	if base.Config() != nil || base.Tracking() != nil || base.Worktrees() != nil || base.Submodules() != nil {
		t.Fatal("Target value-copy builders mutated original Target")
	}

	// Zero Target must fail before reads on every operation (`REQ-porcelain-precedence`).
	if _, err := porcwt.Switch(rig.ctx, zero, porcwt.SwitchOptions{Target: porcwt.SwitchTo("main")}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Switch(zero) = %v, want ErrInvalidOptions", err)
	}

	// Already-cancelled context must fail before reads after target & option validation (`REQ-porcelain-precedence`, `REQ-porcelain-cancel`).
	cctx, cancel := context.WithCancel(rig.ctx)
	cancel()
	if _, err := porcwt.Switch(cctx, full, porcwt.SwitchOptions{Target: porcwt.SwitchTo("main")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Switch(canceled) = %v, want context.Canceled", err)
	}

	// Verify Tracking capability is consulted for @{upstream} revision expressions.
	c1 := rig.seedMainAt(t, map[string]string{"a.txt": "v1\n"}, "c1\n", 1700000100)
	c2 := rig.putCommit(t, map[string]string{"a.txt": "v2\n"}, []object.Commit{c1}, "c2\n", 1700000200)
	rig.setRef(t, "refs/remotes/origin/main", c2.ID())

	swRes, err := porcwt.Switch(rig.ctx, full, porcwt.SwitchOptions{
		Target:     porcwt.SwitchDetach(),
		StartPoint: porcwt.StartAtRevision("@{upstream}"),
	})
	if err != nil || swRes.Outcome != porcwt.SwitchOutcomeDetached || swRes.DetachedCommitID != c2.ID() {
		t.Fatalf("Switch(@{upstream} detach) = (%+v, %v)", swRes, err)
	}

	// Verify ForWorkspace, ForStores, WithIndex, and WithWorkspace validation & format agreement.
	if _, err := porcwt.ForWorkspace(nil, nil); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("ForWorkspace(nil) = %v, want ErrInvalidOptions", err)
	}
	idx256, err := idxmem.New(object.SHA256, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.ForWorkspace(rig.ws, idx256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForWorkspace(SHA1 ws, SHA256 idx) = %v, want ErrFormatMismatch", err)
	}
	wsTgt, err := porcwt.ForWorkspace(rig.ws, index.NewReader(index.New(object.SHA1)))
	if err != nil || !wsTgt.Valid() {
		t.Fatalf("ForWorkspace = (%+v, %v)", wsTgt, err)
	}

	if _, err := porcwt.ForStores(nil, rig.refs, object.SHA1); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("ForStores(nil objs) = %v, want ErrInvalidOptions", err)
	}
	probeObjs1, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	probeRefs256, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.ForStores(probeObjs1, probeRefs256, 0); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(SHA1 vs SHA256) = %v, want ErrFormatMismatch", err)
	}
	stTgt, err := porcwt.ForStores(rig.objs, rig.refs, 0)
	if err != nil || !stTgt.Valid() || stTgt.Format() != object.SHA1 {
		t.Fatalf("ForStores = (%+v, %v)", stTgt, err)
	}
	stTgt = stTgt.WithIndex(rig.idxStore)
	stWithWS := stTgt.WithWorkspace(rig.ws)
	if !stWithWS.Valid() || stWithWS.Format() != object.SHA1 {
		t.Fatalf("ForStores.WithWorkspace = %+v", stWithWS)
	}

	// Replacing a workspace on a workspace-only target recomputes Format() without stale caching.
	objs256, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	ws256, err := worktree.NewTreeWorkspace(object.SHA256, nil, objs256)
	if err != nil {
		t.Fatal(err)
	}
	ws256Tgt, err := porcwt.ForWorkspace(ws256, nil)
	if err != nil || ws256Tgt.Format() != object.SHA256 {
		t.Fatalf("ForWorkspace(SHA256) = (%+v, %v), want SHA256", ws256Tgt, err)
	}
	replacedWSTgt := ws256Tgt.WithWorkspace(rig.ws)
	if replacedWSTgt.Format() != object.SHA1 {
		t.Fatalf("ForWorkspace(SHA256).WithWorkspace(SHA1).Format() = %v, want SHA1", replacedWSTgt.Format())
	}
	if _, err := porcwt.Clean(rig.ctx, replacedWSTgt, porcwt.CleanOptions{DryRun: true}); err != nil {
		t.Fatalf("Clean(DryRun on replaced SHA1 workspace): %v", err)
	}

	// Verify exported Target.HeadRef() and WithHeadRef() on store and worktree targets.
	if base.HeadRef().String() != "HEAD" {
		t.Fatalf("ForWorktree.HeadRef() = %q, want HEAD", base.HeadRef())
	}
	customHead := reference.MustNewName("SESSION_HEAD")
	stCustomHead := stTgt.WithHeadRef(customHead)
	if stCustomHead.HeadRef() != customHead {
		t.Fatalf("WithHeadRef.HeadRef() = %q, want %q", stCustomHead.HeadRef(), customHead)
	}

	// ForWorktree(wt).WithHeadRef(other) detaches wt while preserving store/index/workspace capabilities.
	rig.setRef(t, customHead.String(), c1.ID())
	detachedWT := base.WithHeadRef(customHead)
	if detachedWT.HeadRef() != customHead || detachedWT.Worktree() != nil || !detachedWT.Valid() {
		t.Fatalf("ForWorktree.WithHeadRef(custom) = (HeadRef=%s, wt=%v, valid=%v), want (%s, nil, true)",
			detachedWT.HeadRef(), detachedWT.Worktree(), detachedWT.Valid(), customHead)
	}
	if _, err := porcwt.Switch(rig.ctx, detachedWT, porcwt.SwitchOptions{Target: porcwt.SwitchTo("main")}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Switch(detachedWT) = %v, want ErrInvalidOptions", err)
	}
	softRes, err := porcwt.Reset(rig.ctx, detachedWT, porcwt.ResetOptions{
		Mode:   worktree.ResetSoft,
		Target: "main",
	})
	if err != nil || softRes.TargetCommitID != c1.ID() {
		t.Fatalf("Reset(ResetSoft on detached ForWorktree.WithHeadRef) = (%+v, %v)", softRes, err)
	}
	if _, err := porcwt.Clean(rig.ctx, detachedWT, porcwt.CleanOptions{DryRun: true}); err != nil {
		t.Fatalf("Clean(DryRun on detached ForWorktree.WithHeadRef): %v", err)
	}

	wtOptsCustom := worktree.DefaultOptions()
	wtOptsCustom.HeadRef = customHead
	customIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	customWT, err := worktree.OpenWithOptions(rig.objs, rig.refs, rig.ws, customIdx, wtOptsCustom)
	if err != nil {
		t.Fatal(err)
	}
	customWTTgt, err := porcwt.ForWorktree(customWT)
	if err != nil || customWTTgt.HeadRef() != customHead || customWTTgt.Worktree() != customWT {
		t.Fatalf("ForWorktree(customWT) = (%+v, %v)", customWTTgt, err)
	}
	if sameTgt := customWTTgt.WithHeadRef(customHead); sameTgt.Worktree() != customWT || sameTgt.HeadRef() != customHead {
		t.Fatalf("WithHeadRef(same) = (HeadRef=%s, wt=%v)", sameTgt.HeadRef(), sameTgt.Worktree())
	}
	zeroResetTgt := customWTTgt.WithHeadRef(reference.Name{})
	if zeroResetTgt.HeadRef() != reference.MustNewName("HEAD") || zeroResetTgt.Worktree() != nil {
		t.Fatalf("WithHeadRef(zero) = (HeadRef=%s, wt=%v), want (HEAD, nil)", zeroResetTgt.HeadRef(), zeroResetTgt.Worktree())
	}
}

func TestWorktreeCustomHeadRefRevparseAndHistoryAliasing(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-inputs",
		"REQ-architecture-substitution",
	)

	rig := newWTRig(t)
	cBase := rig.seedMainAt(t, map[string]string{"f.txt": "base\n"}, "base\n", 1700000100)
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

	probeHead := reference.MustNewName("PROBE_HEAD")
	rig.setRef(t, probeHead.String(), cBase.ID())
	stTgt, err := porcwt.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	stTgt = stTgt.WithIndex(rig.idxStore).WithHeadRef(customHead)

	// Verify ResetSoft resolves "HEAD~1", "@", "@{0}", "HEAD@{1}", "@{-1}", and explicit "HEAD_WT" against customHead!
	// Move customHead onto an isolated target branch for non-destructive soft-reset target checks:
	for _, tc := range []struct {
		spec string
		want object.ID
	}{
		{"HEAD~1", cSess1.ID()},
		{"@", cSess2.ID()},
		{"@{0}", cSess2.ID()},
		{"HEAD@{1}", cSess1.ID()},
		{"@{-1}", cPrev.ID()},
		{"HEAD_WT", cSess2.ID()},
	} {
		// Restore session tip + reflog before each probe so selectors see identical history:
		if _, uErr := reflog.Update(rig.ctx, rig.refs, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name:    reference.MustNewName("refs/heads/session"),
				Old:     reference.ExpectAny(),
				New:     reference.SetDirect(cSess2.ID()),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: ident, Message: "restore: sess2"}),
			}},
		}); uErr != nil {
			t.Fatal(uErr)
		}
		rRes, rErr := porcwt.Reset(rig.ctx, stTgt, porcwt.ResetOptions{
			Mode:   worktree.ResetSoft,
			Target: tc.spec,
		})
		if rErr != nil || rRes.TargetCommitID != tc.want {
			t.Fatalf("Reset(Target=%q) = (%+v, %v), want %s", tc.spec, rRes, rErr, tc.want)
		}
	}
	if _, err := porcwt.Reset(rig.ctx, stTgt, porcwt.ResetOptions{
		Mode:   worktree.ResetSoft,
		Target: "..main",
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Reset(Target=..main) = %v, want ErrInvalidOptions", err)
	}
}
