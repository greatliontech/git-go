package log_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/policy/refpolicy"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/stores/reference/mem"
)

type errObjectReader struct {
	object.Reader
	failID object.ID
	err    error
}

func (r errObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if id == r.failID {
		return nil, r.err
	}
	return r.Reader.Object(ctx, id)
}

func TestRevisionSetSelectorsExclusionsIgnoreMissingTipsSourceAndDecorations(t *testing.T) {
	t.Parallel()
	rig := newLogRig(t)

	t1 := rig.putTree(t, map[string]string{"a.txt": "v1\n"})
	c1 := rig.putCommit(t, t1, nil, "c1\n", 100)

	t2 := rig.putTree(t, map[string]string{"a.txt": "v2\n"})
	c2 := rig.putCommit(t, t2, []object.Commit{c1}, "c2\n", 200)

	t3 := rig.putTree(t, map[string]string{"b.txt": "v3\n"})
	c3 := rig.putCommit(t, t3, []object.Commit{c1}, "c3\n", 300)

	tAlt := rig.putTree(t, map[string]string{"alt.txt": "alt\n"})
	cAlt := rig.putCommit(t, tAlt, nil, "alt\n", 400)

	tWT := rig.putTree(t, map[string]string{"wt.txt": "wt\n"})
	cWT := rig.putCommit(t, tWT, nil, "wt\n", 500)

	tWTReflog := rig.putTree(t, map[string]string{"wt-rl.txt": "wt-rl\n"})
	cWTReflog := rig.putCommit(t, tWTReflog, nil, "wt-rl\n", 550)

	annTag := rig.putTag(t, "v1.0", c2, "release v1.0\n", 250)
	blobTip := rig.putBlob(t, "non-commit-tip\n")

	rig.setRef(t, "refs/heads/main", c2.ID())
	rig.setRef(t, "refs/heads/topic/feat", c3.ID())
	rig.setRef(t, "refs/tags/v1.0", annTag.ID())
	rig.setRef(t, "refs/tags/blob-tag", blobTip.ID())
	rig.setRef(t, "refs/remotes/origin/main", c2.ID())
	rig.setRef(t, "refs/hidden/secret", cAlt.ID())

	prunedID, _ := object.ParseID(object.SHA1, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	rl := &memReflogReader{
		entries: map[reference.Name][]reflog.Entry{
			reference.MustNewName("refs/heads/main"): {
				{OldID: c1.ID(), NewID: c2.ID(), Message: "commit: c2"},
				{OldID: prunedID, NewID: annTag.ID(), Message: "tag: v1.0"},
			},
		},
	}

	linkedRefs, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	if _, err := linkedRefs.Update(rig.ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("HEAD"), New: reference.SetDirect(cWT.ID())},
		},
	}); err != nil {
		t.Fatal(err)
	}
	linkedRL := &memReflogReader{
		entries: map[reference.Name][]reflog.Entry{
			reference.MustNewName("HEAD"): {
				{OldID: object.ID{}, NewID: cWTReflog.ID(), Message: "checkout: linked"},
			},
		},
	}

	tgt, err := porclog.ForRepository(rig.repo)
	if err != nil {
		t.Fatal(err)
	}
	tgt = tgt.
		WithReflogs(rl).
		WithAlternateRefs(porclog.AlternateRefSourceFunc(func(_ context.Context) ([]object.ID, error) {
			return []object.ID{cAlt.ID()}, nil
		})).
		WithWorktreeRefs(porclog.WorktreeRefSourceFunc(func(_ context.Context) ([]porclog.WorktreeRefView, error) {
			return []porclog.WorktreeRefView{
				{
					WorktreeID: "linked1",
					References: linkedRefs,
					Reflogs:    linkedRL,
				},
			}, nil
		}))

	// Check DecorationKind.Valid()!
	if !porclog.DecorationHEAD.Valid() || !porclog.DecorationOther.Valid() || porclog.DecorationKind(0).Valid() || porclog.DecorationKind(99).Valid() {
		t.Fatalf("unexpected DecorationKind.Valid() behavior")
	}

	// 1. `--all` with `--exclude` wildmatch + `--exclude-hidden=uploadpack` (including empty prefix no-op!) + `SingleWorktree` toggle + decorations + source attribution!
	allOpts := porclog.DefaultOptions()
	allOpts.Selectors = []porclog.RevisionSelector{
		{
			Kind:          porclog.SelectorAll,
			ExcludeGlobs:  []string{"refs/heads/topic/*"},
			ExcludeHidden: []porclog.HiddenRefSection{porclog.HiddenSectionUploadPack},
		},
	}
	allOpts.HideRefRulesBySection = map[porclog.HiddenRefSection][]refpolicy.HideRefRule{
		porclog.HiddenSectionUploadPack: {
			refpolicy.ParseHideRefRule(""),
			refpolicy.ParseHideRefRule("refs/hidden"),
		},
	}
	allOpts.TrackSources = true
	allOpts.Decorate = porclog.DecorateShort

	allRes, err := porclog.Log(rig.ctx, tgt, allOpts)
	if err != nil {
		t.Fatalf("Log(--all): %v", err)
	}
	seenIDs := make(map[object.ID]porclog.CommitRecord)
	for _, rec := range allRes.Commits {
		seenIDs[rec.ID] = rec
	}
	if _, hasTopic := seenIDs[c3.ID()]; hasTopic {
		t.Fatalf("expected c3 excluded by ExcludeGlobs")
	}
	if _, hasHidden := seenIDs[cAlt.ID()]; hasHidden {
		t.Fatalf("expected cAlt excluded by ExcludeHidden=uploadpack")
	}
	if _, hasWT := seenIDs[cWT.ID()]; !hasWT {
		t.Fatalf("expected linked worktree HEAD cWT included when SingleWorktree=false")
	}
	if seenIDs[c2.ID()].Source == "" || len(seenIDs[c2.ID()].Decorations) == 0 {
		t.Fatalf("expected source attribution and decorations on c2, got %+v", seenIDs[c2.ID()])
	}

	// `SingleWorktree: true` omits `cWT`!
	allOpts.SingleWorktree = true
	singleRes, err := porclog.Log(rig.ctx, tgt, allOpts)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range singleRes.Commits {
		if rec.ID == cWT.ID() {
			t.Fatalf("SingleWorktree=true must omit linked worktree HEAD")
		}
	}

	// 2. `--branches=topic`, `--tags`, `--glob=refs/remotes/origin`, `--reflog` (including linked worktree reflog + annotated tag!), and `--alternate-refs`!
	enumOpts := porclog.DefaultOptions()
	enumOpts.Selectors = []porclog.RevisionSelector{
		{Kind: porclog.SelectorBranches, Pattern: "topic"},
		{Kind: porclog.SelectorTags},
		{Kind: porclog.SelectorGlob, Pattern: "refs/remotes/origin"},
		{Kind: porclog.SelectorReflog},
		{Kind: porclog.SelectorAlternateRefs},
	}
	enumRes, err := porclog.Log(rig.ctx, tgt, enumOpts)
	if err != nil {
		t.Fatalf("Log(selectors): %v", err)
	}
	if len(enumRes.Notices) != 1 || !strings.Contains(enumRes.Notices[0], "pruned object") {
		t.Fatalf("expected pruned-object reflog notice, got %v", enumRes.Notices)
	}
	foundLinkedRL := false
	for _, rec := range enumRes.Commits {
		if rec.ID == cWTReflog.ID() {
			foundLinkedRL = true
		}
	}
	if !foundLinkedRL {
		t.Fatalf("expected SelectorReflog with SingleWorktree=false to include linked worktree HEAD reflog commit")
	}

	// 3. Direct programmatic `SymmetricSelector` without synthesizing `A...B` text!
	symOpts := porclog.DefaultOptions()
	symOpts.Selectors = []porclog.RevisionSelector{
		porclog.SymmetricSelector(c2, c3, "left-tip", "right-tip"),
	}
	symOpts.TrackSides = true
	symOpts.TrackSources = true
	symRes, err := porclog.Log(rig.ctx, tgt, symOpts)
	if err != nil || len(symRes.Commits) != 2 {
		t.Fatalf("Log(SymmetricSelector) = (%d commits, %v), want 2", len(symRes.Commits), err)
	}

	// 4. `NamespacePrefix` stripping on `hideRefs` (`refs/namespaces/ns1/refs/heads/secret` hidden by `refs/heads/secret`, while `^refs/namespaces/ns1/` matches full name)!
	rig.setRef(t, "refs/namespaces/ns1/refs/heads/secret", cAlt.ID())
	nsOpts := porclog.DefaultOptions()
	nsOpts.NamespacePrefix = namespace.MustNewPrefix("refs/namespaces/ns1/")
	nsOpts.Selectors = []porclog.RevisionSelector{
		{
			Kind:          porclog.SelectorGlob,
			Pattern:       "refs/namespaces/ns1/*",
			ExcludeHidden: []porclog.HiddenRefSection{porclog.HiddenSectionFetch},
		},
	}
	nsOpts.HideRefRulesBySection = map[porclog.HiddenRefSection][]refpolicy.HideRefRule{
		porclog.HiddenSectionFetch: {refpolicy.ParseHideRefRule("refs/heads/secret")},
	}
	nsRes, err := porclog.Log(rig.ctx, tgt, nsOpts)
	if err != nil || len(nsRes.Commits) != 0 {
		t.Fatalf("NamespacePrefix hideRefs = (%d commits, %v), want 0", len(nsRes.Commits), err)
	}

	// 5. `IgnoreMissing: true` skips missing object IDs instead of failing!
	missOpts := porclog.DefaultOptions()
	missOpts.Operands = []string{prunedID.String(), "main"}
	missOpts.IgnoreMissing = true
	missRes, err := porclog.Log(rig.ctx, tgt, missOpts)
	if err != nil || len(missRes.Commits) != 2 {
		t.Fatalf("Log(IgnoreMissing=true) = (%d commits, %v), want 2 commits", len(missRes.Commits), err)
	}

	// 6. WorktreeRefViews error must propagate rather than being swallowed!
	sentinel := errors.New("worktree registry failed")
	errWT := tgt.WithWorktreeRefs(porclog.WorktreeRefSourceFunc(func(_ context.Context) ([]porclog.WorktreeRefView, error) {
		return nil, sentinel
	}))
	allDefault := porclog.DefaultOptions()
	allDefault.Selectors = []porclog.RevisionSelector{{Kind: porclog.SelectorAll}}
	if _, err := porclog.Log(rig.ctx, errWT, allDefault); !errors.Is(err, sentinel) {
		t.Fatalf("Log(SelectorAll with failing WorktreeRefs) = %v, want %v", err, sentinel)
	}

	// 7. Invalid `--exclude-hidden` section, duplicate `ExcludeHidden`, or combining `ExcludeHidden` with `SelectorBranches` fails as ErrInvalidOptions!
	for _, badSel := range []porclog.RevisionSelector{
		{Kind: porclog.SelectorBranches, ExcludeHidden: []porclog.HiddenRefSection{porclog.HiddenSectionFetch}},
		{Kind: porclog.SelectorAll, ExcludeHidden: []porclog.HiddenRefSection{porclog.HiddenSectionFetch, porclog.HiddenSectionUploadPack}},
	} {
		badHidden := porclog.DefaultOptions()
		badHidden.Selectors = []porclog.RevisionSelector{badSel}
		if _, err := porclog.Log(rig.ctx, tgt, badHidden); !errors.Is(err, porclog.ErrInvalidOptions) {
			t.Fatalf("bad ExcludeHidden (%+v) = %v, want ErrInvalidOptions", badSel, err)
		}
	}

	// 8. Negative non-commit path with ".." (`^HEAD:dir/a..b`) is ignored per REQ-porcelain-log-tips,
	//    while invalid `^^HEAD` and `^HEAD^!` fail with revparse.ErrSyntax before canceled ctx!
	tDot := rig.putTree(t, map[string]string{"dir/a..b": "dotblob\n"})
	cDot := rig.putCommit(t, tDot, []object.Commit{c2}, "add dir/a..b\n", 600)
	rig.setRef(t, "refs/heads/main", cDot.ID())

	negBlobOpts := porclog.DefaultOptions()
	negBlobOpts.Operands = []string{"^HEAD:dir/a..b", "HEAD"}
	negBlobRes, err := porclog.Log(rig.ctx, tgt, negBlobOpts)
	if err != nil || len(negBlobRes.Commits) != 3 {
		t.Fatalf("Log(^HEAD:dir/a..b HEAD) = (%d commits, %v), want 3", len(negBlobRes.Commits), err)
	}

	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	for _, badOp := range []string{"^^HEAD", "^HEAD^!", "^HEAD^@", "^HEAD^-1"} {
		bo := porclog.DefaultOptions()
		bo.Operands = []string{badOp}
		if _, err := porclog.Log(canceledCtx, tgt, bo); !errors.Is(err, revision.ErrInvalidExpression) {
			t.Fatalf("Log(%q) on canceled ctx = %v, want revision.ErrInvalidExpression", badOp, err)
		}
	}

	// 9. Decoration loading propagates corruption/storage errors instead of silently omitting decorations!
	corruptErr := &object.CorruptError{ID: cAlt.ID(), Detail: "corrupt commit"}
	corruptTgt, err := porclog.ForStores(errObjectReader{Reader: rig.objs, failID: cAlt.ID(), err: corruptErr}, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	decOpts := porclog.DefaultOptions()
	decOpts.Operands = []string{"main"}
	decOpts.Decorate = porclog.DecorateShort
	if _, err := porclog.Log(rig.ctx, corruptTgt, decOpts); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Log(DecorateShort with corrupt ref target) = %v, want object.ErrCorrupt", err)
	}

	// 10. `TrackSources: true` with `..` inside braced search (`HEAD^{/dir/a..b}..topic/feat`) and open right endpoint (`c2..`)!
	srcDotsOpts := porclog.DefaultOptions()
	srcDotsOpts.Operands = []string{"HEAD^{/dir/a..b}..topic/feat"}
	srcDotsOpts.TrackSources = true
	srcDotsOpts.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	srcDotsRes, err := porclog.Log(rig.ctx, tgt, srcDotsOpts)
	if err != nil || len(srcDotsRes.Commits) != 1 || srcDotsRes.Commits[0].Source != "topic/feat" {
		t.Fatalf("TrackSources(HEAD^{/dir/a..b}..topic/feat) = (%+v, %v), want Source=topic/feat", srcDotsRes.Commits, err)
	}
	openRightOpts := porclog.DefaultOptions()
	openRightOpts.Operands = []string{c2.ID().String() + ".."}
	openRightOpts.TrackSources = true
	openRightRes, err := porclog.Log(rig.ctx, tgt, openRightOpts)
	if err != nil || len(openRightRes.Commits) != 1 || openRightRes.Commits[0].Source != "HEAD" {
		t.Fatalf("TrackSources(c2..) = (%+v, %v), want Source=HEAD", openRightRes.Commits, err)
	}
}

type readerOnlyReflog struct {
	entries map[reference.Name][]reflog.Entry
}

func (r readerOnlyReflog) History(_ context.Context, name reference.Name) ([]reflog.Entry, error) {
	return r.entries[name], nil
}

func TestRevisionSelectorMatchersAndCustomHeadRef(t *testing.T) {
	t.Parallel()
	rig := newLogRig(t)

	cBase := rig.putCommit(t, rig.putTree(t, map[string]string{"base.txt": "base\n"}), nil, "base\n", 100)
	cMain := rig.putCommit(t, rig.putTree(t, map[string]string{"main.txt": "main\n"}), []object.Commit{cBase}, "main\n", 200)
	cTopic := rig.putCommit(t, rig.putTree(t, map[string]string{"topic.txt": "topic\n"}), []object.Commit{cBase}, "topic\n", 300)
	cTag := rig.putCommit(t, rig.putTree(t, map[string]string{"tag.txt": "tag\n"}), nil, "tag\n", 350)
	cRemote := rig.putCommit(t, rig.putTree(t, map[string]string{"rem.txt": "rem\n"}), nil, "rem\n", 375)
	cHeadWT := rig.putCommit(t, rig.putTree(t, map[string]string{"wt.txt": "wt\n"}), nil, "wt\n", 400)
	cRLWT := rig.putCommit(t, rig.putTree(t, map[string]string{"rl-wt.txt": "rl-wt\n"}), nil, "rl-wt\n", 450)

	rig.setRef(t, "refs/heads/main", cMain.ID())
	rig.setRef(t, "refs/heads/topic/feat", cTopic.ID())
	rig.setRef(t, "refs/tags/v1.0", cTag.ID())
	rig.setRef(t, "refs/remotes/origin/main", cRemote.ID())

	tgt, err := porclog.ForRepository(rig.repo)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pre-compiled `Matcher` on `SelectorBranches`, `SelectorTags`, `SelectorRemotes`, and `SelectorGlob`, plus `ExcludeMatchers`!
	wmTopic := wildmatch.Compile("topic/*", wildmatch.Options{Pathname: true})
	wmExcludeTopic := wildmatch.Compile("refs/heads/topic/*", wildmatch.Options{Pathname: true})
	wmFullTag := wildmatch.Compile("refs/tags/v1.*", wildmatch.Options{Pathname: true})

	branchMatchOpts := porclog.DefaultOptions()
	branchMatchOpts.Selectors = []porclog.RevisionSelector{
		{Kind: porclog.SelectorBranches, Matcher: wmTopic},
	}
	branchMatchRes, err := porclog.Log(rig.ctx, tgt, branchMatchOpts)
	if err != nil || len(branchMatchRes.Commits) != 2 || branchMatchRes.Commits[0].ID != cTopic.ID() {
		t.Fatalf("SelectorBranches with Matcher = (%+v, %v), want [cTopic, cBase]", branchMatchRes.Commits, err)
	}

	tagRemoteGlobOpts := porclog.DefaultOptions()
	tagRemoteGlobOpts.Selectors = []porclog.RevisionSelector{
		{
			Kind:    porclog.SelectorTags,
			Matcher: pattern.Func(func(sub string) bool { return sub == "v1.0" }),
		},
		{
			Kind:    porclog.SelectorRemotes,
			Matcher: pattern.Func(func(sub string) bool { return sub == "origin/main" }),
		},
		{
			Kind:            porclog.SelectorAll,
			ExcludeMatchers: []pattern.Matcher{wmExcludeTopic},
		},
		{
			Kind:    porclog.SelectorGlob,
			Matcher: wmFullTag,
		},
	}
	trgRes, err := porclog.Log(rig.ctx, tgt, tagRemoteGlobOpts)
	if err != nil {
		t.Fatalf("Log(Matchers + ExcludeMatchers): %v", err)
	}
	for _, rec := range trgRes.Commits {
		if rec.ID == cTopic.ID() {
			t.Fatalf("expected cTopic excluded by ExcludeMatchers")
		}
	}

	// 2. Upfront Matcher / GlobCompiler validation before canceled ctx!
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	for _, badSel := range []porclog.RevisionSelector{
		{Kind: porclog.SelectorBranches, Pattern: "topic/*", Matcher: wmTopic},
		{Kind: porclog.SelectorGlob},
		{Kind: porclog.SelectorAll, Matcher: wmFullTag},
		{Kind: porclog.SelectorOperand, Expression: "main", Matcher: wmFullTag},
		{Kind: porclog.SelectorBranches, Matcher: pattern.Func(nil)},
		{Kind: porclog.SelectorAll, ExcludeMatchers: []pattern.Matcher{nil}},
		{Kind: porclog.SelectorAll, ExcludeMatchers: []pattern.Matcher{pattern.Func(nil)}},
	} {
		bo := porclog.DefaultOptions()
		bo.Selectors = []porclog.RevisionSelector{badSel}
		if _, err := porclog.Log(canceledCtx, tgt, bo); !errors.Is(err, porclog.ErrInvalidOptions) {
			t.Fatalf("bad selector (%+v) on canceledCtx = %v, want ErrInvalidOptions", badSel, err)
		}
	}
	badGlobComp := porclog.DefaultOptions()
	badGlobComp.GlobCompiler = pattern.GlobCompilerFunc(nil)
	badGlobComp.Selectors = []porclog.RevisionSelector{{Kind: porclog.SelectorBranches, Pattern: "topic/*"}}
	if _, err := porclog.Log(canceledCtx, tgt, badGlobComp); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("typed-nil GlobCompilerFunc on canceledCtx = %v, want ErrInvalidOptions", err)
	}
	badExcludeGlob := porclog.DefaultOptions()
	badExcludeGlob.GlobCompiler = pattern.GlobCompilerFunc(nil)
	badExcludeGlob.Selectors = []porclog.RevisionSelector{{Kind: porclog.SelectorAll, ExcludeGlobs: []string{"refs/tags/*"}}}
	if _, err := porclog.Log(rig.ctx, tgt, badExcludeGlob); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("typed-nil GlobCompilerFunc on ExcludeGlobs = %v, want ErrInvalidOptions", err)
	}

	// 3. Custom `Target.HeadRef()` propagation across:
	//    (a) `defaultHEAD` (resolved + unborn),
	//    (b) `SelectorAll`,
	//    (c) `SelectorReflog` non-Lister fallback + deduplication when `HeadRef` is under `refs/`,
	//    (d) `loadCommitDecorations` (`DecorationHEAD` with custom `RefName` and `DisplayName`).
	rig.setRef(t, "refs/heads/wt-branch", cHeadWT.ID())
	rig.setSymbolicRef(t, "HEAD_WT", "refs/heads/wt-branch")
	wtHeadName := reference.MustNewName("HEAD_WT")
	customTgt := tgt.WithHeadRef(wtHeadName)

	defOpts := porclog.DefaultOptions()
	defOpts.TrackSources = true
	defOpts.Decorate = porclog.DecorateShort
	defRes, err := porclog.Log(rig.ctx, customTgt, defOpts)
	if err != nil || len(defRes.Commits) != 1 || defRes.Commits[0].ID != cHeadWT.ID() || defRes.Commits[0].Source != "HEAD_WT" {
		t.Fatalf("defaultHEAD with WithHeadRef(HEAD_WT) = (%+v, %v)", defRes.Commits, err)
	}
	foundHeadDec := false
	for _, dec := range defRes.Commits[0].Decorations {
		if dec.Kind == porclog.DecorationHEAD && dec.RefName == wtHeadName && dec.DisplayName == "HEAD_WT -> wt-branch" {
			foundHeadDec = true
		}
		if dec.Kind == porclog.DecorationOther && dec.RefName == wtHeadName {
			t.Fatalf("custom HeadRef HEAD_WT must not duplicate as DecorationOther: %+v", defRes.Commits[0].Decorations)
		}
	}
	if !foundHeadDec {
		t.Fatalf("expected DecorationHEAD with DisplayName 'HEAD_WT -> wt-branch', got %+v", defRes.Commits[0].Decorations)
	}

	// `SelectorAll` includes detached `HEAD_WT_DET` commit with `Source: "HEAD_WT_DET"`!
	cDetachedWT := rig.putCommit(t, rig.putTree(t, map[string]string{"det.txt": "det\n"}), nil, "detached-wt\n", 500)
	rig.setRef(t, "HEAD_WT_DET", cDetachedWT.ID())
	allCustomOpts := porclog.DefaultOptions()
	allCustomOpts.TrackSources = true
	allCustomOpts.Selectors = []porclog.RevisionSelector{{Kind: porclog.SelectorAll}}
	allCustomRes, err := porclog.Log(rig.ctx, tgt.WithHeadRef(reference.MustNewName("HEAD_WT_DET")), allCustomOpts)
	if err != nil {
		t.Fatalf("SelectorAll with custom HeadRef: %v", err)
	}
	sawDetachedWT := false
	for _, rec := range allCustomRes.Commits {
		if rec.ID == cDetachedWT.ID() && rec.Source == "HEAD_WT_DET" {
			sawDetachedWT = true
		}
	}
	if !sawDetachedWT {
		t.Fatalf("expected SelectorAll to include detached HEAD_WT_DET with Source=HEAD_WT_DET, got %+v", allCustomRes.Commits)
	}

	// `SelectorReflog` fallback when `reflog.Lister` is absent walks `HEAD_WT` (and deduplicates `refs/heads/main` when `HeadRef` is under `refs/`):
	roRL := readerOnlyReflog{
		entries: map[reference.Name][]reflog.Entry{
			wtHeadName: {
				{OldID: object.ID{}, NewID: cRLWT.ID(), Message: "wt checkout"},
			},
			reference.MustNewName("refs/heads/main"): {
				{OldID: cBase.ID(), NewID: cMain.ID(), Message: "main tip"},
			},
		},
	}
	rlFallbackOpts := porclog.DefaultOptions()
	rlFallbackOpts.SingleWorktree = true
	rlFallbackOpts.Selectors = []porclog.RevisionSelector{{Kind: porclog.SelectorReflog}}
	rlFallbackRes, err := porclog.Log(rig.ctx, customTgt.WithReflogs(roRL), rlFallbackOpts)
	if err != nil {
		t.Fatalf("SelectorReflog non-Lister fallback: %v", err)
	}
	sawRLWT := false
	for _, rec := range rlFallbackRes.Commits {
		if rec.ID == cRLWT.ID() {
			sawRLWT = true
		}
	}
	if !sawRLWT {
		t.Fatalf("expected SelectorReflog fallback to walk HEAD_WT reflog, got %+v", rlFallbackRes.Commits)
	}

	// Deduplication when `HeadRef` is `refs/heads/main` (already yielded by `refs/` scan):
	prunedID, _ := object.ParseID(object.SHA1, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	dupRL := readerOnlyReflog{
		entries: map[reference.Name][]reflog.Entry{
			reference.MustNewName("refs/heads/main"): {
				{OldID: prunedID, NewID: cMain.ID(), Message: "pruned ancestor"},
			},
		},
	}
	dupRes, err := porclog.Log(rig.ctx, tgt.WithHeadRef(reference.MustNewName("refs/heads/main")).WithReflogs(dupRL), rlFallbackOpts)
	if err != nil {
		t.Fatalf("SelectorReflog dedup fallback: %v", err)
	}
	if len(dupRes.Notices) != 1 {
		t.Fatalf("expected refs/heads/main walked once (1 pruned notice), got %d: %v", len(dupRes.Notices), dupRes.Notices)
	}

	// Unborn custom `HeadRef` reports `Subject == "HEAD_WT"`!
	rig.setSymbolicRef(t, "HEAD_WT", "refs/heads/unborn-wt")
	_, err = porclog.Log(rig.ctx, customTgt, porclog.DefaultOptions())
	var preErr *porclog.PreconditionFailedError
	if !errors.As(err, &preErr) || preErr.Subject != "HEAD_WT" {
		t.Fatalf("unborn HEAD_WT error = %v (preErr=%+v), want PreconditionFailedError with Subject=HEAD_WT", err, preErr)
	}
}
