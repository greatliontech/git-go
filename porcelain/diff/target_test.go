package diff_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
	"pgregory.net/rapid"
)

type readerOnlyReflogStub struct {
	entries map[reference.Name][]reflog.Entry
}

func (r readerOnlyReflogStub) History(_ context.Context, name reference.Name) ([]reflog.Entry, error) {
	list, ok := r.entries[name]
	if !ok {
		return nil, &reference.NotExistError{Name: name}
	}
	return list, nil
}

type uncomparableIndexReader struct {
	format object.Format
	tags   []string // slice field makes struct value dynamically uncomparable
}

func (u uncomparableIndexReader) Format() object.Format { return u.format }

func (u uncomparableIndexReader) ReadIndex(_ context.Context) (index.Snapshot, error) {
	return index.Snapshot{Index: index.New(u.format), Present: false}, nil
}

func TestTargetConstructorsSingleSourceOfTruthAndFormatChecks(t *testing.T) {
	t.Parallel()
	rig := newDiffRig(t)

	if _, err := porcdiff.ForRepository(nil); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcdiff.ForWorktree(nil); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcdiff.ForStores(nil, nil, object.SHA1); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("ForStores(nil, ...) = %v, want ErrInvalidOptions", err)
	}

	// Format mismatch between object and reference stores is rejected.
	refs256, storeErr := refmem.New(object.SHA256, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	if _, err := porcdiff.ForStores(rig.objs, refs256, object.FormatUnset); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(SHA1, SHA256) = %v, want ErrFormatMismatch", err)
	}
	if _, err := porcdiff.ForStores(rig.objs, nil, object.SHA256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(SHA1, explicit SHA256) = %v, want ErrFormatMismatch", err)
	}

	repoTarget, err := porcdiff.ForRepository(rig.repo)
	if err != nil || !repoTarget.Valid() || repoTarget.Format() != object.SHA1 {
		t.Fatalf("ForRepository = (%+v, %v)", repoTarget, err)
	}

	wtTarget, err := porcdiff.ForWorktree(rig.wt)
	if err != nil || wtTarget.Worktree() != rig.wt || wtTarget.Index() == nil || wtTarget.Workspace() == nil {
		t.Fatalf("ForWorktree = (%+v, %v)", wtTarget, err)
	}

	// Overriding Index with an uncomparable custom index.Reader must never panic
	// and must detach the previous Worktree session to preserve single-source-of-truth state!
	uncomp := uncomparableIndexReader{format: object.SHA1, tags: []string{"custom"}}
	detached := wtTarget.WithIndex(uncomp)
	if detached.Worktree() != nil || detached.Index() == nil {
		t.Fatalf("WithIndex(custom) must detach Worktree, got %+v", detached)
	}

	// Re-attaching a linked Worktree with its own per-worktree HEAD syncs References, Reflogs, IndexStore, and Workspace!
	linkedRefs, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	linkedWT, err := worktree.Open(rig.objs, linkedRefs, rig.ws, rig.idxStore)
	if err != nil {
		t.Fatal(err)
	}
	reattached := repoTarget.WithWorktree(linkedWT)
	if reattached.Worktree() != linkedWT || reattached.References() != linkedRefs || reattached.Reflogs() != reflog.Reader(linkedRefs) || reattached.Index() != rig.idxStore {
		t.Fatalf("WithWorktree(linkedWT) did not sync References/Reflogs/IndexStore: %+v", reattached)
	}

	// Overriding Workspace with another Workspace detaches Worktree.
	altObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	altWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, altObjs)
	if err != nil {
		t.Fatal(err)
	}
	detachedWS := wtTarget.WithWorkspace(altWS)
	if detachedWS.Worktree() != nil || detachedWS.Workspace() != altWS {
		t.Fatalf("WithWorkspace(altWS) must detach Worktree: %+v", detachedWS)
	}

	// Standalone reflog.Reader (without reflog.Checker) wired via WithReflogs resolves @{N} in Diff!
	c1 := rig.putCommit(t, rig.putTreeFlat(t, map[string]fileSpec{"f.txt": {content: "v1\n"}}), nil, "c1", 100)
	c2 := rig.putCommit(t, rig.putTreeFlat(t, map[string]fileSpec{"f.txt": {content: "v2\n"}}), []object.Commit{c1}, "c2", 200)
	rig.setRef(t, "refs/heads/main", c2.ID())

	// Custom ImplicitHead on Repository and HeadRef on Worktree / WithHeadRef propagate into --cached and --merge-base!
	customHead := reference.MustNewName("HEAD_WT")
	cAlt := rig.putCommit(t, rig.putTreeFlat(t, map[string]fileSpec{"f.txt": {content: "alt\n"}}), []object.Commit{c1}, "cAlt", 250)
	if _, err := rig.refs.Update(rig.ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: customHead, New: reference.SetSymbolic(reference.MustNewName("refs/heads/wt-branch"))},
			{Name: reference.MustNewName("refs/heads/wt-branch"), New: reference.SetDirect(cAlt.ID())},
		},
	}); err != nil {
		t.Fatal(err)
	}
	repoOpts := repository.DefaultOptions()
	repoOpts.ImplicitHead = customHead
	customRepo, err := repository.New(rig.objs, rig.refs, repoOpts)
	if err != nil {
		t.Fatal(err)
	}
	customRepoTarget, err := porcdiff.ForRepository(customRepo)
	if err != nil || customRepoTarget.HeadRef() != customHead {
		t.Fatalf("ForRepository(customRepo).HeadRef() = (%s, %v), want %s", customRepoTarget.HeadRef(), err, customHead)
	}
	wtOpts := worktree.DefaultOptions()
	wtOpts.HeadRef = customHead
	customWT, err := worktree.OpenWithOptions(rig.objs, rig.refs, rig.ws, rig.idxStore, wtOpts)
	if err != nil {
		t.Fatal(err)
	}
	customWTTarget, err := porcdiff.ForWorktree(customWT)
	if err != nil || customWTTarget.HeadRef() != customHead || customWTTarget.Worktree() != customWT {
		t.Fatalf("ForWorktree(customWT) = (%+v, %v)", customWTTarget, err)
	}
	// Overriding HeadRef to a different ref detaches Worktree; empty Name resets to "HEAD".
	overridden := customWTTarget.WithHeadRef(reference.Name{})
	if overridden.HeadRef() != reference.MustNewName("HEAD") || overridden.Worktree() != nil {
		t.Fatalf("WithHeadRef(zero) = (HeadRef=%s, wt=%v), want (HEAD, nil)", overridden.HeadRef(), overridden.Worktree())
	}
	if _, err := porcdiff.Diff(rig.ctx, customRepoTarget.WithHeadRef(reference.RawName("bad\nref")), porcdiff.DefaultOptions()); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("invalid Target.HeadRef = %v, want ErrInvalidOptions", err)
	}
	// ModeTreeToIndex (0 operands) resolves customHead (cAlt: f.txt="alt\n") rather than "HEAD" (c2: f.txt="v2\n")!
	idxAlt := index.New(object.SHA1)
	bAlt := rig.putBlob(t, "alt\n")
	if err := idxAlt.Set(index.Entry{Path: "f.txt", Mode: object.ModeRegular, ID: bAlt.ID(), Stage: index.StageMerged}); err != nil {
		t.Fatal(err)
	}
	rig.replaceIndex(t, idxAlt)
	cachedCustomOpts := porcdiff.DefaultOptions()
	cachedCustomOpts.Cached = true
	cachedCustomRes, err := porcdiff.Diff(rig.ctx, customWTTarget, cachedCustomOpts)
	if err != nil || len(cachedCustomRes.Diffs) != 0 {
		t.Fatalf("ModeTreeToIndex on custom HeadRef = (%+v, %v), want 0 diffs against cAlt", cachedCustomRes.Diffs, err)
	}
	// Single-operand MergeBase resolves customHead (cAlt) against main (c2) -> merge base c1!
	mbSingleOpts := porcdiff.DefaultOptions()
	mbSingleOpts.MergeBase = true
	mbSingleOpts.Cached = true
	mbSingleOpts.Operands = []string{"main"}
	mbSingleRes, err := porcdiff.Diff(rig.ctx, customWTTarget, mbSingleOpts)
	if err != nil || mbSingleRes.MergeBaseID != c1.ID() {
		t.Fatalf("single-operand MergeBase on custom HeadRef = (mb=%s, err=%v), want %s", mbSingleRes.MergeBaseID, err, c1.ID())
	}
	plainRefs, storeErr3 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("refmem.New: %v", storeErr3)
	}
	if _, err := plainRefs.Update(rig.ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(reference.MustNewName("refs/heads/main"))},
			{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(c2.ID())},
		},
	}); err != nil {
		t.Fatal(err)
	}
	rlStub := readerOnlyReflogStub{
		entries: map[reference.Name][]reflog.Entry{
			reference.MustNewName("refs/heads/main"): {
				{OldID: c1.ID(), NewID: c2.ID(), Message: "commit: c2"},
				{OldID: object.ID{}, NewID: c1.ID(), Message: "commit (initial): c1"},
			},
		},
	}
	storesTarget, err := porcdiff.ForStores(rig.objs, plainRefs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	storesTarget = storesTarget.WithReflogs(rlStub)
	if storesTarget.Reflogs() == nil {
		t.Fatal("expected non-nil Reflogs() after WithReflogs")
	}
	rlOpts := porcdiff.DefaultOptions()
	rlOpts.Operands = []string{"main@{1}", "main@{0}"}
	rlRes, err := porcdiff.Diff(rig.ctx, storesTarget, rlOpts)
	if err != nil || len(rlRes.Diffs) != 1 || rlRes.Diffs[0].New.ID == (object.ID{}) {
		t.Fatalf("Diff(main@{1} main@{0}) with WithReflogs = (%+v, %v)", rlRes, err)
	}

	// SubmoduleInspectorFunc nil safety and nil-ctx panic.
	var nilIns porcdiff.SubmoduleInspectorFunc
	if insp, err := nilIns.InspectSubmodule(rig.ctx, "sub", object.ID{}); err != nil || insp != (porcdiff.SubmoduleInspection{}) {
		t.Fatalf("nil SubmoduleInspectorFunc = (%+v, %v)", insp, err)
	}
	defer func() {
		if recover() == nil {
			t.Fatalf("expected SubmoduleInspectorFunc.InspectSubmodule(nil, ...) to panic")
		}
	}()
	var nilCtx context.Context
	_, _ = nilIns.InspectSubmodule(nilCtx, "sub", object.ID{})
}

func TestDiffCustomHeadRefRevparseAndHistoryAliasing(t *testing.T) {
	t.Parallel()

	rig := newDiffRig(t)
	cBase := rig.putCommit(t, rig.putTreeFlat(t, map[string]fileSpec{"f.txt": {content: "base\n"}}), nil, "base", 100)
	cOther := rig.putCommit(t, rig.putTreeFlat(t, map[string]fileSpec{"f.txt": {content: "other\n"}, "only_other.txt": {content: "x\n"}}), []object.Commit{cBase}, "other", 150)
	cPrev := rig.putCommit(t, rig.putTreeFlat(t, map[string]fileSpec{"f.txt": {content: "prev\n"}, "prev_only.txt": {content: "p\n"}}), []object.Commit{cBase}, "prev", 180)
	cMain := rig.putCommit(t, rig.putTreeFlat(t, map[string]fileSpec{"f.txt": {content: "main\n"}, "main_only.txt": {content: "m\n"}}), []object.Commit{cBase}, "main", 200)
	cSess1 := rig.putCommit(t, rig.putTreeFlat(t, map[string]fileSpec{"f.txt": {content: "sess1\n"}, "sess_a.txt": {content: "s1\n"}}), []object.Commit{cBase}, "sess1", 220)
	cSess2 := rig.putCommit(t, rig.putTreeFlat(t, map[string]fileSpec{"f.txt": {content: "sess2\n"}, "sess_b.txt": {content: "s2\n"}}), []object.Commit{cSess1}, "sess2", 240)

	customHead := reference.MustNewName("HEAD_WT")
	if _, err := rig.refs.Update(rig.ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("HEAD"), New: reference.SetDirect(cOther.ID()), NoDeref: true},
			{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(cMain.ID()), NoDeref: true},
			{Name: reference.MustNewName("refs/heads/prev"), New: reference.SetDirect(cPrev.ID()), NoDeref: true},
			{Name: reference.MustNewName("refs/heads/session"), New: reference.SetDirect(cSess2.ID()), NoDeref: true},
			{Name: customHead, New: reference.SetSymbolic(reference.MustNewName("refs/heads/session")), NoDeref: true},
		},
	}); err != nil {
		t.Fatal(err)
	}

	rlStub := readerOnlyReflogStub{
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

	tgt, err := porcdiff.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	tgt = tgt.WithHeadRef(customHead).WithReflogs(rlStub)

	// 1. "HEAD~1" and "@" resolve against customHead (cSess1 -> cSess2), never root "HEAD" (cOther).
	opts := porcdiff.DefaultOptions()
	opts.Operands = []string{"HEAD~1", "@"}
	res, err := porcdiff.Diff(rig.ctx, tgt, opts)
	if err != nil || len(res.Diffs) != 3 {
		t.Fatalf("Diff(HEAD~1, @) = (%+v, %v), want 3 diffs (f.txt, -sess_a.txt, +sess_b.txt)", res.Diffs, err)
	}
	for _, d := range res.Diffs {
		if d.Old.Path == "only_other.txt" || d.New.Path == "only_other.txt" {
			t.Fatalf("Diff(HEAD~1, @) leaked root HEAD commit cOther: %+v", res.Diffs)
		}
	}

	// 2. "..main" resolves implicit left HEAD against customHead (cSess2 -> cMain).
	optsRange := porcdiff.DefaultOptions()
	optsRange.Operands = []string{"..main"}
	resRange, err := porcdiff.Diff(rig.ctx, tgt, optsRange)
	if err != nil || len(resRange.Diffs) != 3 {
		t.Fatalf("Diff(..main) = (%+v, %v), want 3 diffs (f.txt, +main_only.txt, -sess_b.txt)", resRange.Diffs, err)
	}

	// 3. "@{0}" and "HEAD@{1}" read customHead / session reflog rather than root "HEAD" reflog.
	optsHist := porcdiff.DefaultOptions()
	optsHist.Operands = []string{"HEAD@{1}", "@{0}"}
	resHist, err := porcdiff.Diff(rig.ctx, tgt, optsHist)
	if err != nil || len(resHist.Diffs) != 3 {
		t.Fatalf("Diff(HEAD@{1}, @{0}) = (%+v, %v), want 3 diffs (cSess1 -> cSess2)", resHist.Diffs, err)
	}

	// 4. "@{-1}" reads customHead's checkout history ("prev" -> cPrev).
	optsPrev := porcdiff.DefaultOptions()
	optsPrev.Operands = []string{"@{-1}", "@"}
	resPrev, err := porcdiff.Diff(rig.ctx, tgt, optsPrev)
	if err != nil || len(resPrev.Diffs) != 3 {
		t.Fatalf("Diff(@{-1}, @) = (%+v, %v), want 3 diffs (cPrev -> cSess2)", resPrev.Diffs, err)
	}

	// 5. Validator-wrapped store admitting ONLY "refs/*" (rejecting root "HEAD" on
	// Lookup, History, and StoredTarget) with symbolic "refs/sessions/s1/head" -> "refs/heads/main":
	cMsg := rig.putCommit(t, rig.putTreeFlat(t, map[string]fileSpec{"f.txt": {content: "msg\n"}}), []object.Commit{cBase}, "commit\n\ndiff-needle-msg\n", 260)
	rawSessRefs, storeErr4 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("refmem.New: %v", storeErr4)
	}
	sessHead := reference.MustNewName("refs/sessions/s1/head")
	mainRef := reference.MustNewName("refs/heads/main")
	actor := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	if _, err := rawSessRefs.UpdateWithLog(rig.ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: mainRef,
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(cMsg.ID()),
				Log:  opt.Of(reflog.Input{Committer: actor, Message: "seed main"}),
			},
			{
				Name:    sessHead,
				Old:     reference.ExpectAny(),
				New:     reference.SetSymbolic(mainRef),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: actor, Message: "attach session head"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	refsOnlyVal := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		switch req.Op {
		case reference.ValidateOpLookup, reference.ValidateOpHistory, reference.ValidateOpUpdateOperand:
			if !strings.HasPrefix(req.OriginalName.String(), "refs/") {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "only refs/* admitted"}
			}
		case reference.ValidateOpStoredTarget:
			if !strings.HasPrefix(req.OriginalName.String(), "refs/") || !strings.HasPrefix(req.StoredTarget, "refs/") {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "only refs/* admitted"}
			}
		case reference.ValidateOpUpdateTarget:
			if !req.TargetName.IsZero() && !strings.HasPrefix(req.TargetName.String(), "refs/") {
				return &reference.InvalidNameError{Name: req.TargetName.String(), Reason: "only refs/* admitted"}
			}
		}
		return nil
	})
	valSessRefs := reference.WrapValidator(rawSessRefs, refsOnlyVal)
	valTgt, err := porcdiff.ForStores(rig.objs, valSessRefs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	valTgt = valTgt.WithHeadRef(sessHead)
	ere := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	for _, expr := range []string{"HEAD", "@", ":/diff-needle-msg", "HEAD@{0}"} {
		vo := porcdiff.DefaultOptions()
		vo.RegexCompiler = ere
		vo.Operands = []string{"HEAD~1", expr}
		vRes, vErr := porcdiff.Diff(rig.ctx, valTgt, vo)
		if vErr != nil || len(vRes.Diffs) != 1 || vRes.Diffs[0].New.Path != "f.txt" {
			t.Fatalf("Diff(HEAD~1, %q) under refs/*-only validator = (%+v, %v), want 1 diff", expr, vRes.Diffs, vErr)
		}
	}
}

func TestSubmoduleInspectionDirtyUnderModeProperty(t *testing.T) {
	t.Parallel()

	levels := []submodule.IgnoreMode{
		0,
		submodule.IgnoreNone,
		submodule.IgnoreUntracked,
		submodule.IgnoreDirty,
		submodule.IgnoreAll,
	}

	rapid.Check(t, func(rt *rapid.T) {
		mod := rapid.Bool().Draw(rt, "modified")
		untr := rapid.Bool().Draw(rt, "untracked")
		lvl := rapid.SampledFrom(levels).Draw(rt, "lvl")
		insp := porcdiff.SubmoduleInspection{
			ModifiedContent:  mod,
			UntrackedContent: untr,
		}
		got := insp.DirtyUnderMode(lvl)
		var want bool
		switch lvl {
		case submodule.IgnoreAll, submodule.IgnoreDirty:
			want = false
		case submodule.IgnoreNone:
			want = mod || untr
		default:
			want = mod
		}
		if got != want {
			rt.Fatalf("DirtyUnderMode(%+v, %v) = %v, want %v", insp, lvl, got, want)
		}
	})
}
