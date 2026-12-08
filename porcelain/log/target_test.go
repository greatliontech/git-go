package log_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

type customLogIndexReader struct {
	format object.Format
	labels []string
}

func (c customLogIndexReader) Format() object.Format { return c.format }
func (c customLogIndexReader) ReadIndex(_ context.Context) (index.Snapshot, error) {
	return index.Snapshot{Index: index.New(c.format)}, nil
}

type stubWorktreeRegistry struct {
	mainWT    *worktree.Worktree
	linkedWTs []*worktree.Worktree
	err       error
}

func (s stubWorktreeRegistry) MainWorktree(_ context.Context) (*worktree.Worktree, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.mainWT, nil
}

func (s stubWorktreeRegistry) LinkedWorktrees(_ context.Context) ([]*worktree.Worktree, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.linkedWTs, nil
}

func TestTargetConstructorsCapabilitiesAndFormatChecks(t *testing.T) {
	t.Parallel()
	rig := newLogRig(t)

	if _, err := porclog.ForRepository(nil); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porclog.ForWorktree(nil); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porclog.ForStores(nil, nil, object.SHA1); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("ForStores(nil, ...) = %v, want ErrInvalidOptions", err)
	}

	refs256, storeErr := refmem.New(object.SHA256, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	if _, err := porclog.ForStores(rig.objs, refs256, object.FormatUnset); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(SHA1, SHA256) = %v, want ErrFormatMismatch", err)
	}

	repoTgt, err := porclog.ForRepository(rig.repo)
	if err != nil || !repoTgt.Valid() || repoTgt.Objects() == nil || repoTgt.References() == nil || repoTgt.HeadRef() != reference.MustNewName("HEAD") {
		t.Fatalf("ForRepository = (%+v, %v)", repoTgt, err)
	}

	wtTgt, err := porclog.ForWorktree(rig.wt)
	if err != nil || wtTgt.StateSource() == nil || wtTgt.Index() == nil || wtTgt.HeadRef() != reference.MustNewName("HEAD") {
		t.Fatalf("ForWorktree = (%+v, %v)", wtTgt, err)
	}

	// Custom ImplicitHead on Repository and custom HeadRef on Worktree are captured by ForRepository / ForWorktree!
	repoOpts := repository.DefaultOptions()
	repoOpts.ImplicitHead = reference.MustNewName("HEAD_REPO")
	customRepo, err := repository.New(rig.objs, rig.refs, repoOpts)
	if err != nil {
		t.Fatal(err)
	}
	customRepoTgt, err := porclog.ForRepository(customRepo)
	if err != nil || customRepoTgt.HeadRef() != reference.MustNewName("HEAD_REPO") {
		t.Fatalf("ForRepository(ImplicitHead=HEAD_REPO) = (%+v, %v)", customRepoTgt, err)
	}

	wtOpts := worktree.DefaultOptions()
	wtOpts.HeadRef = reference.MustNewName("HEAD_WT")
	customWT, err := worktree.OpenWithOptions(rig.objs, rig.refs, rig.ws, rig.idxStore, wtOpts)
	if err != nil {
		t.Fatal(err)
	}
	customWTTgt, err := porclog.ForWorktree(customWT)
	if err != nil || customWTTgt.HeadRef() != reference.MustNewName("HEAD_WT") {
		t.Fatalf("ForWorktree(HeadRef=HEAD_WT) = (%+v, %v)", customWTTgt, err)
	}
	if resetTgt := customWTTgt.WithHeadRef(reference.Name{}); resetTgt.HeadRef() != reference.MustNewName("HEAD") {
		t.Fatalf("WithHeadRef(zero) HeadRef() = %q, want HEAD", resetTgt.HeadRef())
	}

	// Custom index.Reader replaces Index() while preserving narrow StateSource()!
	det := wtTgt.WithIndex(customLogIndexReader{format: object.SHA1, labels: []string{"x"}})
	if det.StateSource() == nil || det.Index() == nil {
		t.Fatalf("WithIndex(custom) must preserve StateSource: %+v", det)
	}

	// Store-only target accepts StateSource directly and respects WithReflogs(nil).
	t1 := rig.putTree(t, map[string]string{"a.txt": "v1\n"})
	c1 := rig.putCommit(t, t1, nil, "c1\n", 100)
	t2 := rig.putTree(t, map[string]string{"a.txt": "v2\n"})
	c2 := rig.putCommit(t, t2, []object.Commit{c1}, "c2\n", 200)
	rig.setRef(t, "refs/heads/main", c2.ID())

	rl := &memReflogReader{
		entries: map[reference.Name][]reflog.Entry{
			reference.MustNewName("refs/heads/main"): {
				{OldID: c1.ID(), NewID: c2.ID(), Message: "c2"},
				{OldID: object.ID{}, NewID: c1.ID(), Message: "c1"},
			},
		},
	}
	storeTgt, err := porclog.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	// Reader-only reflog (without Checker) works for @{1}, and WithReflogs(nil) disables it!
	atOpts := porclog.DefaultOptions()
	atOpts.Operands = []string{"main@{1}"}
	atRes, err := porclog.Log(rig.ctx, storeTgt.WithReflogs(rl), atOpts)
	if err != nil || len(atRes.Commits) != 1 || atRes.Commits[0].ID != c1.ID() {
		t.Fatalf("Log(main@{1}) with reader-only reflogs = (%+v, %v)", atRes.Commits, err)
	}
	if _, err := porclog.Log(rig.ctx, storeTgt.WithReflogs(rl).WithReflogs(nil), atOpts); err == nil {
		t.Fatalf("expected Log(main@{1}) to fail when WithReflogs(nil) clears history")
	}

	// WorktreeRefsFromRegistry format mismatch and error propagation.
	objs256, storeErr2 := objmem.New(object.SHA256, objmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("objmem.New: %v", storeErr2)
	}
	idx256, storeErr3 := idxmem.New(object.SHA256, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	ws256, err := worktree.NewTreeWorkspace(object.SHA256, nil, objs256)
	if err != nil {
		t.Fatal(err)
	}
	wt256, err := worktree.Open(objs256, refs256, ws256, idx256)
	if err != nil {
		t.Fatal(err)
	}
	badRegSrc := porclog.WorktreeRefsFromRegistry(stubWorktreeRegistry{linkedWTs: []*worktree.Worktree{wt256}}, object.SHA1)
	if _, err := badRegSrc.WorktreeRefViews(rig.ctx); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("WorktreeRefsFromRegistry(SHA256 on SHA1) = %v, want ErrInconsistentParts", err)
	}

	// Invalid HeadRef on Target fails upfront before canceled ctx across all entry points!
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	badHeadTgt := repoTgt.WithHeadRef(reference.RawName("bad\nref"))
	if _, err := porclog.Log(canceledCtx, badHeadTgt, porclog.DefaultOptions()); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Log(badHeadTgt, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porclog.RevListCount(canceledCtx, badHeadTgt, porclog.DefaultRevisionQueryOptions()); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("RevListCount(badHeadTgt, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porclog.DiskUsage(canceledCtx, badHeadTgt, porclog.DefaultDiskUsageOptions()); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("DiskUsage(badHeadTgt, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porclog.Show(canceledCtx, badHeadTgt, porclog.DefaultShowOptions()); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Show(badHeadTgt, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porclog.LastModified(canceledCtx, badHeadTgt, porclog.DefaultLastModifiedOptions()); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("LastModified(badHeadTgt, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	// Adapter nil-safety and nil-ctx panics.
	var nilAlt porclog.AlternateRefSourceFunc
	if ids, err := nilAlt.AlternateRefs(rig.ctx); err != nil || len(ids) != 0 {
		t.Fatalf("nil AlternateRefSourceFunc = (%v, %v)", ids, err)
	}
	var nilWTSrc porclog.WorktreeRefSourceFunc
	if views, err := nilWTSrc.WorktreeRefViews(rig.ctx); err != nil || len(views) != 0 {
		t.Fatalf("nil WorktreeRefSourceFunc = (%v, %v)", views, err)
	}

	var nilCtx context.Context
	for _, fn := range []func(){
		func() { _, _ = nilAlt.AlternateRefs(nilCtx) },
		func() { _, _ = nilWTSrc.WorktreeRefViews(nilCtx) },
	} {
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			fn()
		}()
		if !panicked {
			t.Fatalf("expected nil-ctx adapter call to panic")
		}
	}
}

func TestLogShowLastModifiedCustomHeadRefRevparseAndHistoryAliasing(t *testing.T) {
	t.Parallel()

	rig := newLogRig(t)
	cBase := rig.putCommit(t, rig.putTree(t, map[string]string{"f.txt": "base\n"}), nil, "base\n", 100)
	cOther := rig.putCommit(t, rig.putTree(t, map[string]string{"f.txt": "other\n"}), []object.Commit{cBase}, "other\n", 120)
	cPrev := rig.putCommit(t, rig.putTree(t, map[string]string{"f.txt": "prev\n"}), []object.Commit{cBase}, "prev\n", 140)
	cMain := rig.putCommit(t, rig.putTree(t, map[string]string{"f.txt": "main\n"}), []object.Commit{cBase}, "main\n", 160)
	cSess1 := rig.putCommit(t, rig.putTree(t, map[string]string{"f.txt": "sess1\n"}), []object.Commit{cBase}, "sess1\n", 180)
	cSess2 := rig.putCommit(t, rig.putTree(t, map[string]string{"f.txt": "sess2\n"}), []object.Commit{cSess1}, "sess2\n", 200)

	customHead := reference.MustNewName("HEAD_WT")
	rig.setRef(t, "HEAD", cOther.ID())
	rig.setRef(t, "refs/heads/main", cMain.ID())
	rig.setRef(t, "refs/heads/prev", cPrev.ID())
	rig.setRef(t, "refs/heads/session", cSess2.ID())
	rig.setSymbolicRef(t, customHead.String(), "refs/heads/session")

	rl := &memReflogReader{
		entries: map[reference.Name][]reflog.Entry{
			reference.MustNewName("HEAD"): {
				{OldID: cBase.ID(), NewID: cOther.ID(), Message: "checkout: moving from main to other"},
			},
			customHead: {
				{OldID: cPrev.ID(), NewID: cSess2.ID(), Message: "checkout: moving from prev to session"},
				{OldID: cBase.ID(), NewID: cSess1.ID(), Message: "commit: sess1"},
			},
			reference.MustNewName("refs/heads/session"): {
				{OldID: cSess1.ID(), NewID: cSess2.ID(), Message: "commit: sess2"},
				{OldID: cBase.ID(), NewID: cSess1.ID(), Message: "commit: sess1"},
			},
		},
	}

	tgt, err := porclog.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	tgt = tgt.WithHeadRef(customHead).WithReflogs(rl)

	for _, tc := range []struct {
		expr string
		want object.ID
	}{
		{"HEAD~1", cSess1.ID()},
		{"@", cSess2.ID()},
		{"@{0}", cSess2.ID()},
		{"HEAD@{1}", cSess1.ID()},
		{"@{-1}", cPrev.ID()},
	} {
		lOpts := porclog.DefaultOptions()
		lOpts.MaxCount = 1
		lOpts.Operands = []string{tc.expr}
		lRes, lErr := porclog.Log(rig.ctx, tgt, lOpts)
		if lErr != nil || len(lRes.Commits) != 1 || lRes.Commits[0].ID != tc.want {
			t.Fatalf("Log(%q) = (%+v, %v), want [%s]", tc.expr, lRes.Commits, lErr, tc.want)
		}

		sOpts := porclog.DefaultShowOptions()
		sOpts.Operands = []string{tc.expr}
		sRes, sErr := porclog.Show(rig.ctx, tgt, sOpts)
		if sErr != nil || len(sRes.Records) != 1 || sRes.Records[0].ID != tc.want {
			t.Fatalf("Show(%q) = (%+v, %v), want [%s]", tc.expr, sRes.Records, sErr, tc.want)
		}

		lmOpts := porclog.DefaultLastModifiedOptions()
		lmOpts.Revision = tc.expr
		lmRes, lmErr := porclog.LastModified(rig.ctx, tgt, lmOpts)
		if lmErr != nil || len(lmRes.Entries) != 1 || lmRes.Entries[0].CommitID != tc.want {
			t.Fatalf("LastModified(%q) = (%+v, %v), want commit %s", tc.expr, lmRes.Entries, lmErr, tc.want)
		}
	}

	// "..main" excludes customHead (cSess2 -> cSess1 -> cBase) and yields only cMain!
	rngLogOpts := porclog.DefaultOptions()
	rngLogOpts.Operands = []string{"..main"}
	rngLogRes, err := porclog.Log(rig.ctx, tgt, rngLogOpts)
	if err != nil || len(rngLogRes.Commits) != 1 || rngLogRes.Commits[0].ID != cMain.ID() {
		t.Fatalf("Log(..main) = (%+v, %v), want [cMain]", rngLogRes.Commits, err)
	}
	rngShowOpts := porclog.DefaultShowOptions()
	rngShowOpts.Operands = []string{"..main"}
	rngShowRes, err := porclog.Show(rig.ctx, tgt, rngShowOpts)
	if err != nil || len(rngShowRes.Records) != 1 || rngShowRes.Records[0].ID != cMain.ID() {
		t.Fatalf("Show(..main) = (%+v, %v), want [cMain]", rngShowRes.Records, err)
	}
	rngLMOpts := porclog.DefaultLastModifiedOptions()
	rngLMOpts.Revision = "..main"
	rngLMRes, err := porclog.LastModified(rig.ctx, tgt, rngLMOpts)
	if err != nil || len(rngLMRes.Entries) != 1 || rngLMRes.Entries[0].CommitID != cMain.ID() {
		t.Fatalf("LastModified(..main) = (%+v, %v), want [cMain]", rngLMRes.Entries, err)
	}

	// Negative operand "^HEAD~1" + AncestryRevisions + WalkReflogs ("HEAD" / "@") also alias customHead!
	ancOpts := porclog.DefaultOptions()
	ancOpts.Operands = []string{"@", "^HEAD~1"}
	ancOpts.AncestryRevisions = []string{"@"}
	ancRes, err := porclog.Log(rig.ctx, tgt, ancOpts)
	if err != nil || len(ancRes.Commits) != 1 || ancRes.Commits[0].ID != cSess2.ID() {
		t.Fatalf("Log(@ ^HEAD~1 ancestry=@) = (%+v, %v), want [cSess2]", ancRes.Commits, err)
	}

	walkRLOpts := porclog.DefaultOptions()
	walkRLOpts.ReflogWalk = true
	walkRLOpts.Operands = []string{"HEAD"}
	walkRLRes, err := porclog.Log(rig.ctx, tgt, walkRLOpts)
	if err != nil || len(walkRLRes.Commits) != 2 || walkRLRes.Commits[0].ID != cSess2.ID() || walkRLRes.Commits[1].ID != cSess1.ID() {
		t.Fatalf("Log(WalkReflogs HEAD) = (%+v, %v), want [cSess2, cSess1]", walkRLRes.Commits, err)
	}
}
