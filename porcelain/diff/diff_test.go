package diff_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/worktree"
)

type customPropsWorkspace struct {
	worktree.Workspace
	props worktree.WorkspaceProperties
}

func (w customPropsWorkspace) Properties() worktree.WorkspaceProperties {
	return w.props
}

func TestDiffTreeToTreeMergeBaseSymmetricAndBlobs(t *testing.T) {
	t.Parallel()
	rig := newDiffRig(t)

	// Base -> Left (modifies a.txt) and Base -> Right (adds b.txt, modifies c.txt with trailing space).
	tBase := rig.putTreeFlat(t, map[string]fileSpec{
		"a.txt":   {content: "base-a\n"},
		"c.txt":   {content: "clean\n"},
		"old.txt": {content: "rename-body-1\nrename-body-2\nrename-body-3\n"},
	})
	cBase := rig.putCommit(t, tBase, nil, "base\n", 100)

	tLeft := rig.putTreeFlat(t, map[string]fileSpec{
		"a.txt":   {content: "left-a\n"},
		"c.txt":   {content: "clean\n"},
		"old.txt": {content: "rename-body-1\nrename-body-2\nrename-body-3\n"},
	})
	cLeft := rig.putCommit(t, tLeft, []object.Commit{cBase}, "left\n", 200)

	tRight := rig.putTreeFlat(t, map[string]fileSpec{
		"a.txt":   {content: "base-a\n"},
		"b.txt":   {content: "right-b\n"},
		"c.txt":   {content: "trailing   \n"},
		"new.txt": {content: "rename-body-1\nrename-body-2\nrename-body-3\n"},
	})
	cRight := rig.putCommit(t, tRight, []object.Commit{cBase}, "right\n", 300)

	rig.setRef(t, "refs/heads/main", cLeft.ID())
	rig.setRef(t, "refs/heads/right", cRight.ID())

	target, err := porcdiff.ForRepository(rig.repo)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Direct two-tree diff (`main` vs `right`) with rename detection, stat, dirstat, whitespace check, and patch.
	opts := porcdiff.DefaultOptions()
	opts.Operands = []string{"main", "right"}
	opts.IncludeStat = true
	opts.IncludeDirstat = true
	opts.Dirstat = content.DefaultDirstatOptions()
	opts.Dirstat.Permille = 0
	opts.CheckWhitespace = true
	opts.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

	res, err := porcdiff.Diff(rig.ctx, target, opts)
	if err != nil {
		t.Fatalf("Diff(main, right): %v", err)
	}
	if res.Mode != porcdiff.ModeTreeToTree {
		t.Fatalf("Mode = %v, want ModeTreeToTree", res.Mode)
	}
	if res.Stat == nil || res.Stat.FilesChanged != 4 {
		t.Fatalf("expected 4 changed files in Stat, got %+v", res.Stat)
	}
	if res.Whitespace == nil || !res.Whitespace.HasErrors {
		t.Fatalf("expected whitespace finding on c.txt, got %+v", res.Whitespace)
	}
	foundRename := false
	for _, d := range res.Diffs {
		if d.Status == diff.StatusRenamed && d.Old.Path == "old.txt" && d.New.Path == "new.txt" {
			foundRename = true
		}
	}
	if !foundRename {
		t.Fatalf("expected rename old.txt -> new.txt, got %+v", res.Diffs)
	}
	if !strings.Contains(string(res.PatchBytes), "rename from old.txt") {
		t.Fatalf("expected rename header in patch:\n%s", res.PatchBytes)
	}

	// 2. `--merge-base` (`MergeBase: true`) replaces first operand with unique merge base (`cBase`), so `a.txt` is NOT in diff!
	mbOpts := porcdiff.DefaultOptions()
	mbOpts.Operands = []string{"main", "right"}
	mbOpts.MergeBase = true
	mbRes, err := porcdiff.Diff(rig.ctx, target, mbOpts)
	if err != nil {
		t.Fatalf("Diff(--merge-base main right): %v", err)
	}
	if mbRes.MergeBaseID != cBase.ID() {
		t.Fatalf("MergeBaseID = %s, want %s", mbRes.MergeBaseID, cBase.ID())
	}
	for _, d := range mbRes.Diffs {
		if d.Old.Path == "a.txt" || d.New.Path == "a.txt" {
			t.Fatalf("a.txt must not appear in merge-base diff: %+v", mbRes.Diffs)
		}
	}

	// 3. Zero merge bases (unrelated root) is refused as ErrPreconditionFailed under MergeBase and Symmetric!
	tOrphan := rig.putTreeFlat(t, map[string]fileSpec{"z.txt": {content: "orphan\n"}})
	cOrphan := rig.putCommit(t, tOrphan, nil, "orphan\n", 400)
	rig.setRef(t, "refs/heads/orphan", cOrphan.ID())

	noMBOpts := porcdiff.DefaultOptions()
	noMBOpts.Operands = []string{"main", "orphan"}
	noMBOpts.MergeBase = true
	if _, err := porcdiff.Diff(rig.ctx, target, noMBOpts); !errors.Is(err, porcdiff.ErrPreconditionFailed) {
		t.Fatalf("Diff(--merge-base unrelated) = %v, want ErrPreconditionFailed", err)
	}

	// 4. Criss-cross history with 2 merge bases:
	//    - `MergeBase: true` refuses as ErrPreconditionFailed!
	//    - Symmetric `A...B` succeeds using first merge base AND records a notice (`REQ-porcelain-diff-merge-base`)!
	tCriss1 := rig.putTreeFlat(t, map[string]fileSpec{
		"a.txt": {content: "left-a\n"},
		"b.txt": {content: "right-b\n"},
		"x.txt": {content: "criss-1\n"},
	})
	cCriss1 := rig.putCommit(t, tCriss1, []object.Commit{cLeft, cRight}, "criss1\n", 500)

	tCriss2 := rig.putTreeFlat(t, map[string]fileSpec{
		"a.txt": {content: "left-a\n"},
		"b.txt": {content: "right-b\n"},
		"y.txt": {content: "criss-2\n"},
	})
	cCriss2 := rig.putCommit(t, tCriss2, []object.Commit{cLeft, cRight}, "criss2\n", 600)
	rig.setRef(t, "refs/heads/criss1", cCriss1.ID())
	rig.setRef(t, "refs/heads/criss2", cCriss2.ID())

	multiMBOpts := porcdiff.DefaultOptions()
	multiMBOpts.Operands = []string{"criss1", "criss2"}
	multiMBOpts.MergeBase = true
	if _, err := porcdiff.Diff(rig.ctx, target, multiMBOpts); !errors.Is(err, porcdiff.ErrPreconditionFailed) {
		t.Fatalf("Diff(--merge-base criss-cross) = %v, want ErrPreconditionFailed", err)
	}

	var sinkNotices []string
	symOpts := porcdiff.DefaultOptions()
	symOpts.Operands = []string{"criss1...criss2"}
	symOpts.Events = porcdiff.EventSinkFunc(func(_ context.Context, ev porcdiff.Event) {
		sinkNotices = append(sinkNotices, ev.Message)
	})
	symRes, err := porcdiff.Diff(rig.ctx, target, symOpts)
	if err != nil {
		t.Fatalf("Diff(criss1...criss2): %v", err)
	}
	if len(symRes.Notices) != 1 || len(sinkNotices) != 1 || !strings.Contains(symRes.Notices[0], "multiple merge bases") {
		t.Fatalf("expected multiple-merge-base notice in Result and EventSink, got %v / %v", symRes.Notices, sinkNotices)
	}

	// 5. Blob-to-blob diff (`main:a.txt` vs `right:b.txt`), direct programmatic endpoints, and custom DetectionPolicy substitution.
	blobOpts := porcdiff.DefaultOptions()
	blobOpts.Operands = []string{"main:a.txt", "right:b.txt"}
	blobRes, err := porcdiff.Diff(rig.ctx, target, blobOpts)
	if err != nil {
		t.Fatalf("Diff(blob, blob): %v", err)
	}
	if blobRes.Mode != porcdiff.ModeBlobToBlob || len(blobRes.Diffs) != 1 {
		t.Fatalf("unexpected blob-to-blob result: %+v", blobRes)
	}
	if !strings.Contains(string(blobRes.PatchBytes), "-left-a\n+right-b\n") {
		t.Fatalf("unexpected blob-to-blob patch:\n%s", blobRes.PatchBytes)
	}

	// Direct programmatic TreeEndpoint and unpersisted in-memory BlobEndpoint endpoints (`REQ-architecture-direct`).
	progTreeOpts := porcdiff.DefaultOptions()
	progTreeOpts.Old = porcdiff.TreeEndpoint(tLeft)
	progTreeOpts.New = porcdiff.TreeEndpoint(tRight)
	progTreeOpts.Swap = true
	progTreeRes, err := porcdiff.Diff(rig.ctx, target, progTreeOpts)
	if err != nil {
		t.Fatalf("Diff(TreeEndpoint, Swap): %v", err)
	}
	if !strings.Contains(string(progTreeRes.PatchBytes), "diff --git b/") {
		t.Fatalf("expected Swap=true to swap b/ and a/ prefixes:\n%s", progTreeRes.PatchBytes)
	}

	unpersistedOld, err := object.NewBlob(rig.ctx, object.SHA1, object.NewStringContent("#!/bin/sh\necho old\n"))
	if err != nil {
		t.Fatal(err)
	}
	unpersistedNew, err := object.NewBlob(rig.ctx, object.SHA1, object.NewStringContent("#!/bin/sh\necho new\n"))
	if err != nil {
		t.Fatal(err)
	}
	progBlobOpts := porcdiff.DefaultOptions()
	progBlobOpts.Old = porcdiff.BlobEndpoint(unpersistedOld).WithBlobMetadata("script.sh", object.ModeRegular)
	progBlobOpts.New = porcdiff.BlobEndpoint(unpersistedNew).WithBlobMetadata("script.sh", object.ModeExecutable)
	progBlobRes, err := porcdiff.Diff(rig.ctx, target, progBlobOpts)
	if err != nil || progBlobRes.Mode != porcdiff.ModeBlobToBlob || !strings.Contains(string(progBlobRes.PatchBytes), "old mode 100644\nnew mode 100755\n") {
		t.Fatalf("unpersisted programmatic blob diff = (%q, %v)", progBlobRes.PatchBytes, err)
	}

	// Custom `detect.DetectionPolicy` on `DefaultOptions()` is preserved rather than overwritten (`REQ-architecture-substitution`).
	customCalled := false
	subPolicyOpts := porcdiff.DefaultOptions()
	subPolicyOpts.Old = porcdiff.TreeEndpoint(tLeft)
	subPolicyOpts.New = porcdiff.TreeEndpoint(tRight)
	subPolicyOpts.Pipeline.Detection.Policy = diff.DetectionPolicyFunc(func(_ context.Context, req diff.PolicyRequest) (diff.DetectionReport, error) {
		customCalled = true
		return diff.DetectionReport{
			Differences: slices.Clone(req.Differences),
			Evidence:    diff.DetectionEvidence{PolicyName: "custom-noop"},
		}, nil
	})
	subPolicyRes, err := porcdiff.Diff(rig.ctx, target, subPolicyOpts)
	if err != nil || !customCalled || subPolicyRes.Detection.Evidence.PolicyName != "custom-noop" {
		t.Fatalf("custom DetectionPolicy clobbered: called=%v, name=%q, err=%v", customCalled, subPolicyRes.Detection.Evidence.PolicyName, err)
	}
}

func TestDiffStagesIntentToAddRefreshAndIgnoreSubmodules(t *testing.T) {
	t.Parallel()
	rig := newDiffRig(t)

	subOld := rig.putBlob(t, "fake-sub-old").ID()
	subNew := rig.putBlob(t, "fake-sub-new").ID()

	tHead := rig.putTreeFlat(t, map[string]fileSpec{
		"clean.txt": {content: "same-content\n"},
		"ita.txt":   {content: "was-in-head\n"},
		"sub":       {mode: object.ModeGitlink, gitlink: subOld},
	})
	cHead := rig.putCommit(t, tHead, nil, "head\n", 100)
	rig.setRef(t, "refs/heads/main", cHead.ID())

	bSame := rig.putBlob(t, "same-content\n")
	bBase := rig.putBlob(t, "base-line\n")
	bOurs := rig.putBlob(t, "ours-line\n")
	bTheirs := rig.putBlob(t, "theirs-line\n")

	// Populate workspace files:
	if err := rig.ws.WriteFile(rig.ctx, "clean.txt", bytes.NewReader([]byte("same-content\n")), worktree.WriteOptions{
		ModTime: time.Unix(1700000100, 0),
	}); err != nil {
		t.Fatal(err)
	}
	if err := rig.ws.WriteFile(rig.ctx, "new-ita.txt", bytes.NewReader([]byte("brand-new\n")), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := rig.ws.WriteFile(rig.ctx, "conflict.txt", bytes.NewReader([]byte("working-conflict\n")), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	// Build index with:
	// - `clean.txt` having a stale/non-matching stat fingerprint (`MTimeSec: 1`, `Size: 999`) so it is stat-dirty yet content-clean!
	// - `new-ita.txt` marked `IntentToAdd: true`
	// - `conflict.txt` at stages 1, 2, 3
	// - `sub` gitlink at `subOld`
	idx := index.New(object.SHA1)
	if _, err := idx.SetStat(index.Entry{
		Path:  "clean.txt",
		Mode:  object.ModeRegular,
		ID:    bSame.ID(),
		Stage: index.StageMerged,
		Stat:  index.Stat{MTimeSec: 1, Size: 999},
	}, false); err != nil {
		t.Fatal(err)
	}
	if err := idx.Set(index.Entry{
		Path:  "new-ita.txt",
		Mode:  object.ModeRegular,
		ID:    object.SHA1.EmptyBlobID(),
		Stage: index.StageMerged,
		Flags: index.Flags{IntentToAdd: true},
	}); err != nil {
		t.Fatal(err)
	}
	for _, stg := range []struct {
		stage index.Stage
		id    object.ID
	}{
		{index.StageBase, bBase.ID()},
		{index.StageOurs, bOurs.ID()},
		{index.StageTheirs, bTheirs.ID()},
	} {
		if err := idx.Set(index.Entry{
			Path:  "conflict.txt",
			Mode:  object.ModeRegular,
			ID:    stg.id,
			Stage: stg.stage,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.Set(index.Entry{
		Path:  "sub",
		Mode:  object.ModeGitlink,
		ID:    subOld,
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatal(err)
	}
	rig.replaceIndex(t, idx)

	target, err := porcdiff.ForWorktree(rig.wt)
	if err != nil {
		t.Fatal(err)
	}
	target = target.WithSubmodules(porcdiff.SubmoduleInspectorFunc(func(_ context.Context, path string, _ object.ID) (porcdiff.SubmoduleInspection, error) {
		return porcdiff.SubmoduleInspection{
			Name:             path,
			ActualCommitID:   subNew,
			NewCommits:       true,
			UntrackedContent: true,
		}, nil
	}))

	// 1. With `AutoRefreshIndex: false`, no index refresh happens AND stat-dirty `clean.txt` is not written back!
	noRefOpts := porcdiff.DefaultOptions()
	noRefOpts.AutoRefreshIndex = false
	noRefOpts.StatCache = index.StatOptions{CheckStat: index.CheckStatMinimal}
	noRefRes, err := porcdiff.Diff(rig.ctx, target, noRefOpts)
	if err != nil {
		t.Fatalf("Diff(AutoRefreshIndex=false): %v", err)
	}
	if noRefRes.IndexRefreshed {
		t.Fatalf("expected IndexRefreshed=false when AutoRefreshIndex=false")
	}
	snapBefore, _ := rig.idxStore.ReadIndex(rig.ctx)
	cleanBefore, _ := snapBefore.Index.Entry("clean.txt")
	if cleanBefore.Stat.MTimeSec != 1 {
		t.Fatalf("AutoRefreshIndex=false mutated index stat: %+v", cleanBefore.Stat)
	}

	// 2. With `AutoRefreshIndex: true` (default):
	//    - `clean.txt` is omitted from `Diffs` AND its cached stat metadata IS refreshed, leaving `conflict.txt` unmerged!
	//    - `conflict.txt` is reported in `Conflicted` (`UU`) AND compared at stage 2 (`ours-line` -> `working-conflict`) by default, or stage 3 (`theirs-line` -> `working-conflict`) when `CompareStage: StageTheirs`!
	//    - `new-ita.txt` appears as `StatusAdded` (`IntentToAddVisible: false`) vs `StatusModified` (`IntentToAddVisible: true`)!
	refOpts := porcdiff.DefaultOptions()
	refOpts.StatCache = index.StatOptions{CheckStat: index.CheckStatMinimal}
	refRes, err := porcdiff.Diff(rig.ctx, target, refOpts)
	if err != nil {
		t.Fatalf("Diff(AutoRefreshIndex=true): %v", err)
	}
	if !refRes.IndexRefreshed {
		t.Fatalf("expected IndexRefreshed=true on stat-dirty clean entry")
	}
	snapAfter, _ := rig.idxStore.ReadIndex(rig.ctx)
	cleanAfter, _ := snapAfter.Index.Entry("clean.txt")
	if cleanAfter.Stat.MTimeSec == 1 {
		t.Fatalf("expected clean.txt stat refreshed, got %+v", cleanAfter.Stat)
	}
	if len(snapAfter.Index.PathEntries("conflict.txt")) != 3 {
		t.Fatalf("RefreshIndex must leave unmerged entries untouched")
	}
	for _, d := range refRes.Diffs {
		if d.Old.Path == "clean.txt" || d.New.Path == "clean.txt" {
			t.Fatalf("stat-dirty clean.txt must be omitted when AutoRefreshIndex=true: %+v", d)
		}
	}
	if len(refRes.Conflicted) != 1 || refRes.Conflicted[0].Code != worktree.ConflictBothModified {
		t.Fatalf("unexpected Conflicted entries: %+v", refRes.Conflicted)
	}
	if !strings.Contains(string(refRes.PatchBytes), "* Unmerged path conflict.txt\n") || !strings.Contains(string(refRes.PatchBytes), "-ours-line\n+working-conflict\n") {
		t.Fatalf("expected unmerged notice and stage-2 diff in patch:\n%s", refRes.PatchBytes)
	}

	// Stage 3 (`--theirs`):
	theirsOpts := porcdiff.DefaultOptions()
	theirsOpts.CompareStage = index.StageTheirs
	theirsRes, err := porcdiff.Diff(rig.ctx, target, theirsOpts)
	if err != nil {
		t.Fatalf("Diff(StageTheirs): %v", err)
	}
	if !strings.Contains(string(theirsRes.PatchBytes), "-theirs-line\n+working-conflict\n") {
		t.Fatalf("expected stage-3 diff in patch:\n%s", theirsRes.PatchBytes)
	}

	// `IntentToAddVisible`: default (`false`) emits `StatusAdded` on index-to-worktree and omits `new-ita.txt` on `--cached`; `true` emits `StatusModified` on index-to-worktree and `StatusAdded` (empty blob) on `--cached`!
	cachedInvis := porcdiff.DefaultOptions()
	cachedInvis.Cached = true
	cResInvis, err := porcdiff.Diff(rig.ctx, target, cachedInvis)
	if err != nil {
		t.Fatalf("Diff(--cached invisible ITA): %v", err)
	}
	for _, d := range cResInvis.Diffs {
		if d.New.Path == "new-ita.txt" {
			t.Fatalf("invisible ITA must be omitted from --cached diff: %+v", d)
		}
	}

	cachedVis := porcdiff.DefaultOptions()
	cachedVis.Cached = true
	cachedVis.IntentToAddVisible = true
	cResVis, err := porcdiff.Diff(rig.ctx, target, cachedVis)
	if err != nil {
		t.Fatalf("Diff(--cached visible ITA): %v", err)
	}
	foundVisITA := false
	for _, d := range cResVis.Diffs {
		if d.New.Path == "new-ita.txt" && d.Status == diff.StatusAdded && d.New.ID == object.SHA1.EmptyBlobID() {
			foundVisITA = true
		}
	}
	if !foundVisITA {
		t.Fatalf("expected visible ITA added as empty blob in --cached diff: %+v", cResVis.Diffs)
	}

	// Submodule ignore levels (`all`, `dirty`, `untracked`, `none`):
	// - Default (`untracked`): `sub` has `NewCommits=true, UntrackedContent=true` -> reported WITHOUT `-dirty`!
	if !strings.Contains(string(refRes.PatchBytes), "+Subproject commit "+subNew.String()+"\n") {
		t.Fatalf("expected clean new subproject commit under untracked ignore:\n%s", refRes.PatchBytes)
	}
	// - `none`: untracked content makes `sub` `-dirty`!
	noneSubOpts := porcdiff.DefaultOptions()
	noneSubOpts.IgnoreSubmodules = submodule.IgnoreNone
	noneSubRes, err := porcdiff.Diff(rig.ctx, target, noneSubOpts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(noneSubRes.PatchBytes), "+Subproject commit "+subNew.String()+"-dirty\n") {
		t.Fatalf("expected -dirty subproject commit under none ignore:\n%s", noneSubRes.PatchBytes)
	}
	// - `all`: `sub` is completely suppressed!
	allSubOpts := porcdiff.DefaultOptions()
	allSubOpts.IgnoreSubmodules = submodule.IgnoreAll
	allSubRes, err := porcdiff.Diff(rig.ctx, target, allSubOpts)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range allSubRes.Diffs {
		if d.Old.Path == "sub" || d.New.Path == "sub" {
			t.Fatalf("expected sub omitted under IgnoreSubmodules=all, got %+v", d)
		}
	}

	// Standalone store-only Target (`ForStores(...).WithIndex(idxStore).WithWorkspace(ws)`) refreshes stat-dirty clean entries without *worktree.Worktree!
	idx.UpdateEntryStat("clean.txt", index.StageMerged, index.Stat{MTimeSec: 2, Size: 888})
	rig.replaceIndex(t, idx)
	standaloneTarget, err := porcdiff.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	standaloneTarget = standaloneTarget.WithIndex(rig.idxStore).WithWorkspace(rig.ws)
	standaloneRefRes, err := porcdiff.Diff(rig.ctx, standaloneTarget, refOpts)
	if err != nil || !standaloneRefRes.IndexRefreshed {
		t.Fatalf("standalone AutoRefreshIndex without Worktree = (refreshed=%v, err=%v), want (true, nil)", standaloneRefRes.IndexRefreshed, err)
	}

	// Single-pass `NewInboundFilter` normalizes CRLF -> LF once, omits clean entries, and typed-nil hooks are guarded/rejected cleanly.
	if porcdiff.NewInboundFilter(nil) != nil {
		t.Fatalf("NewInboundFilter(nil) must return nil")
	}
	if porcdiff.NewInboundFilter(diff.InboundConverterFunc(nil)) != nil {
		t.Fatalf("NewInboundFilter(InboundConverterFunc(nil)) must return nil")
	}
	if err := rig.ws.WriteFile(rig.ctx, "clean.txt", bytes.NewReader([]byte("same-content\r\n")), worktree.WriteOptions{
		ModTime: time.Unix(1700000500, 0),
	}); err != nil {
		t.Fatal(err)
	}
	convCalls := 0
	crlfOpts := porcdiff.DefaultOptions()
	crlfOpts.Pathspecs = []string{"clean.txt"}
	crlfOpts.Filter = porcdiff.NewInboundFilter(diff.InboundConverterFunc(func(_ context.Context, _ string, raw []byte) ([]byte, bool, error) {
		convCalls++
		norm := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		return norm, !bytes.Equal(norm, raw), nil
	}))
	crlfRes, err := porcdiff.Diff(rig.ctx, standaloneTarget, crlfOpts)
	if err != nil || len(crlfRes.Diffs) != 0 {
		t.Fatalf("NewInboundFilter CRLF->LF clean diff = (%+v, %v), want 0 diffs", crlfRes.Diffs, err)
	}
	// Restore clean.txt to LF for subsequent assertions.
	if err := rig.ws.WriteFile(rig.ctx, "clean.txt", bytes.NewReader([]byte("same-content\n")), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	nilFilterOpts := porcdiff.DefaultOptions()
	nilFilterOpts.Filter = worktree.FilterFunc(nil)
	if _, err := porcdiff.Diff(rig.ctx, standaloneTarget, nilFilterOpts); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("expected typed-nil FilterFunc rejected as ErrInvalidOptions, got %v", err)
	}

	// `:0:<path>` preserves executable index mode and `ModeBlobToWorktree` honors `WorktreeEndpoint` / rejects glob pathspecs.
	bExec := rig.putBlob(t, "#!/bin/sh\necho v1\n")
	if err := idx.Set(index.Entry{
		Path:  "bin/tool.sh",
		Mode:  object.ModeExecutable,
		ID:    bExec.ID(),
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatal(err)
	}
	rig.replaceIndex(t, idx)
	if err := rig.ws.WriteFile(rig.ctx, "bin/tool.sh", bytes.NewReader([]byte("#!/bin/sh\necho v2\n")), worktree.WriteOptions{
		CreateParents: true,
		Executable:    true,
	}); err != nil {
		t.Fatal(err)
	}
	b2wOpts := porcdiff.DefaultOptions()
	b2wOpts.Operands = []string{":0:./tool.sh"}
	b2wOpts.CommandPrefix = "bin/"
	b2wOpts.New = porcdiff.WorktreeEndpoint("./tool.sh")
	b2wRes, err := porcdiff.Diff(rig.ctx, standaloneTarget, b2wOpts)
	if err != nil || b2wRes.Mode != porcdiff.ModeBlobToWorktree || len(b2wRes.Diffs) != 1 || b2wRes.Diffs[0].Old.Mode != object.ModeExecutable {
		t.Fatalf("ModeBlobToWorktree (:0:./tool.sh) = (%+v, %v)", b2wRes, err)
	}
	wantWTBlob := rig.putBlob(t, "#!/bin/sh\necho v2\n")
	if b2wRes.Diffs[0].New.ID != wantWTBlob.ID() {
		t.Fatalf("ModeBlobToWorktree New.ID = %s, want %s", b2wRes.Diffs[0].New.ID, wantWTBlob.ID())
	}
	if strings.Contains(string(b2wRes.PatchBytes), "..0000000") || !strings.Contains(string(b2wRes.PatchBytes), ".."+wantWTBlob.ID().String()[:7]) {
		t.Fatalf("ModeBlobToWorktree PatchBytes missing New.ID index header:\n%s", b2wRes.PatchBytes)
	}
	b2wFull := b2wOpts
	b2wFull.PatchRender.FullIndex = true
	b2wFullRes, err := porcdiff.Diff(rig.ctx, standaloneTarget, b2wFull)
	if err != nil || !strings.Contains(string(b2wFullRes.PatchBytes), bExec.ID().String()+".."+wantWTBlob.ID().String()) {
		t.Fatalf("ModeBlobToWorktree FullIndex = (%v)\n%s", err, b2wFullRes.PatchBytes)
	}
	globB2W := porcdiff.DefaultOptions()
	globB2W.Operands = []string{":0:bin/tool.sh"}
	globB2W.Pathspecs = []string{"bin/*.sh"}
	if _, err := porcdiff.Diff(rig.ctx, standaloneTarget, globB2W); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("glob pathspec in ModeBlobToWorktree = %v, want ErrInvalidOptions", err)
	}

	// Simultaneous Selector + Pathspecs rejected upfront.
	bothSelOpts := porcdiff.DefaultOptions()
	bothSelOpts.Pathspecs = []string{"clean.txt"}
	bothSelOpts.Selector = diff.SelectorFunc(func(context.Context, diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{Select: true}, nil
	})
	if _, err := porcdiff.Diff(rig.ctx, standaloneTarget, bothSelOpts); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("Selector + Pathspecs = %v, want ErrInvalidOptions", err)
	}

	// Index-less `ModeTreeToWorktree` via `ForStores(...).WithWorkspace(...)` compares tree directly against workspace!
	indexlessTarget, err := porcdiff.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	indexlessTarget = indexlessTarget.WithWorkspace(rig.ws)
	t2wOpts := porcdiff.DefaultOptions()
	t2wOpts.Operands = []string{"HEAD"}
	t2wRes, err := porcdiff.Diff(rig.ctx, indexlessTarget, t2wOpts)
	if err != nil {
		t.Fatalf("index-less ModeTreeToWorktree: %v", err)
	}
	if t2wRes.Mode != porcdiff.ModeTreeToWorktree {
		t.Fatalf("expected ModeTreeToWorktree, got %v", t2wRes.Mode)
	}
	foundDeletedITA := false
	for _, d := range t2wRes.Diffs {
		if d.Old.Path == "clean.txt" || d.New.Path == "clean.txt" {
			t.Fatalf("clean.txt matches HEAD tree and must not appear in index-less tree-to-worktree diff: %+v", d)
		}
		if d.Old.Path == "ita.txt" && d.Status == diff.StatusDeleted {
			foundDeletedITA = true
		}
	}
	if !foundDeletedITA {
		t.Fatalf("expected ita.txt deleted in index-less tree-to-worktree diff: %+v", t2wRes.Diffs)
	}

	// Precedence: invalid option rejected BEFORE already-cancelled context!
	cancelledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	badOpts := porcdiff.DefaultOptions()
	badOpts.CompareStage = 99
	if _, err := porcdiff.Diff(cancelledCtx, target, badOpts); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("invalid CompareStage on cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	badGlobOpts := porcdiff.DefaultOptions()
	badGlobOpts.GlobCompiler = pattern.GlobCompilerFunc(nil)
	if _, err := porcdiff.Diff(cancelledCtx, target, badGlobOpts); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("nil GlobCompilerFunc on cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	badGlobOpts.Pathspecs = []string{"a.txt"}
	if _, err := porcdiff.Diff(cancelledCtx, target, badGlobOpts); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("nil GlobCompilerFunc with literal Pathspecs on cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcdiff.Diff(cancelledCtx, target, porcdiff.DefaultOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("valid options on cancelled ctx = %v, want context.Canceled", err)
	}
}

func TestDiffWorkspaceCapabilitiesOperandGrammarAndEndpointPrecedence(t *testing.T) {
	t.Parallel()
	rig := newDiffRig(t)

	// 1. Revisions with ".." in message search (`^{/fix..bug}`) and paths (`HEAD:dir/a..b`), plus `HEAD^!` and `HEAD^-1`.
	t1 := rig.putTreeFlat(t, map[string]fileSpec{
		"dir/a..b": {content: "v1\n"},
		"link.txt": {mode: object.ModeSymlink, content: "target/path"},
		"exec.sh":  {mode: object.ModeRegular, content: "echo hi\n"},
	})
	c1 := rig.putCommit(t, t1, nil, "initial", 100)
	t2 := rig.putTreeFlat(t, map[string]fileSpec{
		"dir/a..b": {content: "v2\n"},
		"link.txt": {mode: object.ModeSymlink, content: "target/path"},
		"exec.sh":  {mode: object.ModeRegular, content: "echo hi\n"},
	})
	c2 := rig.putCommit(t, t2, []object.Commit{c1}, "fix..bug commit", 200)
	tSide := rig.putTreeFlat(t, map[string]fileSpec{
		"dir/a..b": {content: "side\n"},
		"link.txt": {mode: object.ModeSymlink, content: "target/path"},
		"exec.sh":  {mode: object.ModeRegular, content: "echo hi\n"},
	})
	cSide := rig.putCommit(t, tSide, []object.Commit{c1}, "side branch", 210)
	tMerge := rig.putTreeFlat(t, map[string]fileSpec{
		"dir/a..b": {content: "merged\n"},
		"link.txt": {mode: object.ModeSymlink, content: "target/path"},
		"exec.sh":  {mode: object.ModeRegular, content: "echo hi\n"},
	})
	cMerge := rig.putCommit(t, tMerge, []object.Commit{c2, cSide}, "merge side", 300)
	rig.setRef(t, "refs/heads/main", c2.ID())

	target, err := porcdiff.ForWorktree(rig.wt)
	if err != nil {
		t.Fatal(err)
	}

	// `HEAD^!` on single-parent commit compares c1 -> c2.
	bangOpts := porcdiff.DefaultOptions()
	bangOpts.Operands = []string{"HEAD^!"}
	bangRes, err := porcdiff.Diff(rig.ctx, target, bangOpts)
	if err != nil || bangRes.Mode != porcdiff.ModeTreeToTree || len(bangRes.Diffs) != 1 || bangRes.Diffs[0].New.Path != "dir/a..b" {
		t.Fatalf("Diff(HEAD^!) = (%+v, %v)", bangRes, err)
	}

	// `<merge>^-1` compares parent 1 (c2) -> merge (cMerge).
	exclParentOpts := porcdiff.DefaultOptions()
	exclParentOpts.Operands = []string{cMerge.ID().String() + "^-1"}
	exclParentRes, err := porcdiff.Diff(rig.ctx, target, exclParentOpts)
	if err != nil || exclParentRes.Mode != porcdiff.ModeTreeToTree || len(exclParentRes.Diffs) != 1 {
		t.Fatalf("Diff(merge^-1) = (%+v, %v)", exclParentRes, err)
	}

	// `"HEAD^{/fix..bug}"` is a single-commit revision, not a `..` range!
	msgSearchOpts := porcdiff.DefaultOptions()
	msgSearchOpts.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	msgSearchOpts.Operands = []string{c1.ID().String(), "HEAD^{/fix..bug}"}
	msgSearchRes, err := porcdiff.Diff(rig.ctx, target, msgSearchOpts)
	if err != nil || len(msgSearchRes.Diffs) != 1 {
		t.Fatalf("Diff(c1, HEAD^{/fix..bug}) = (%+v, %v)", msgSearchRes, err)
	}
	mbMsgOpts := porcdiff.DefaultOptions()
	mbMsgOpts.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	mbMsgOpts.MergeBase = true
	mbMsgOpts.Operands = []string{"HEAD^{/fix..bug}", cSide.ID().String()}
	if mbRes, err := porcdiff.Diff(rig.ctx, target, mbMsgOpts); err != nil || mbRes.MergeBaseID != c1.ID() {
		t.Fatalf("Diff(--merge-base HEAD^{/fix..bug} cSide) = (%+v, %v)", mbRes, err)
	}

	// `"HEAD:dir/a..b"` in blob-to-worktree mode is a single blob revision, not a range!
	if err := rig.ws.WriteFile(rig.ctx, "dir/a..b", bytes.NewReader([]byte("wt-v3\n")), worktree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	dotPathB2W := porcdiff.DefaultOptions()
	dotPathB2W.Operands = []string{"HEAD:dir/a..b"}
	dotPathB2W.New = porcdiff.WorktreeEndpoint("dir/a..b")
	if res, err := porcdiff.Diff(rig.ctx, target, dotPathB2W); err != nil || res.Mode != porcdiff.ModeBlobToWorktree || len(res.Diffs) != 1 {
		t.Fatalf("Diff(HEAD:dir/a..b, dir/a..b) = (%+v, %v)", res, err)
	}
	progB2W := porcdiff.DefaultOptions()
	progB2W.Old = porcdiff.BlobEndpoint(rig.putBlob(t, "v2\n")).WithBlobMetadata("dir/a..b", object.ModeRegular)
	progB2W.New = porcdiff.WorktreeEndpoint("dir/a..b")
	if res, err := porcdiff.Diff(rig.ctx, target, progB2W); err != nil || res.Mode != porcdiff.ModeBlobToWorktree || len(res.Diffs) != 1 {
		t.Fatalf("Diff(BlobEndpoint, WorktreeEndpoint) = (%+v, %v)", res, err)
	}
	progCommit := porcdiff.DefaultOptions()
	progCommit.Old = porcdiff.CommitEndpoint(c1)
	progCommit.New = porcdiff.CommitEndpoint(c2)
	if res, err := porcdiff.Diff(rig.ctx, target, progCommit); err != nil || res.Mode != porcdiff.ModeTreeToTree || len(res.Diffs) != 1 {
		t.Fatalf("Diff(CommitEndpoint, CommitEndpoint) = (%+v, %v)", res, err)
	}

	// Invalid revision grammar (`^^HEAD`, `^{tree}`) fails before cancelled ctx!
	cancelledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	for _, badOp := range []string{"^^HEAD", "^{tree}"} {
		bad := porcdiff.DefaultOptions()
		bad.Operands = []string{badOp, "HEAD"}
		if _, err := porcdiff.Diff(cancelledCtx, target, bad); !errors.Is(err, revision.ErrInvalidExpression) {
			t.Fatalf("Diff(%q) on cancelled ctx = %v, want revision.ErrInvalidExpression", badOp, err)
		}
	}

	// 2. Misplaced blob metadata or malformed Endpoint values rejected before cancelled ctx!
	if !(porcdiff.Endpoint{}).IsZero() || porcdiff.TreeEndpoint(t1).IsZero() {
		t.Fatalf("unexpected Endpoint.IsZero() behavior")
	}
	for _, mut := range []func(*porcdiff.Options){
		func(o *porcdiff.Options) {
			o.Operands = []string{"HEAD"}
			o.Old = (porcdiff.Endpoint{}).WithBlobMetadata("x.txt", 0)
		},
		func(o *porcdiff.Options) {
			o.Operands = []string{"HEAD"}
			o.Old = (porcdiff.Endpoint{}).WithBlobMetadata("", object.ModeExecutable)
		},
		func(o *porcdiff.Options) {
			o.Old = porcdiff.TreeEndpoint(t1).WithBlobMetadata("x.txt", 0)
			o.New = porcdiff.TreeEndpoint(t2)
		},
		func(o *porcdiff.Options) {
			o.Old = porcdiff.TreeEndpoint(t1)
			o.New = porcdiff.TreeEndpoint(t2).WithBlobMetadata("", object.ModeExecutable)
		},
		func(o *porcdiff.Options) { o.Old = porcdiff.TreeEndpoint(nil) },
		func(o *porcdiff.Options) { o.Old = porcdiff.CommitEndpoint(nil) },
		func(o *porcdiff.Options) { o.Old = porcdiff.BlobEndpoint(nil) },
		func(o *porcdiff.Options) { o.Old = porcdiff.IDEndpoint(object.ID{}) },
		func(o *porcdiff.Options) { o.Old = porcdiff.WorktreeEndpoint("dir/a..b") },
		func(o *porcdiff.Options) { o.New = porcdiff.WorktreeEndpoint("") },
		func(o *porcdiff.Options) { o.New = porcdiff.WorktreeEndpoint("dir/a..b") },
	} {
		bad := porcdiff.DefaultOptions()
		mut(&bad)
		if _, err := porcdiff.Diff(cancelledCtx, target, bad); !errors.Is(err, porcdiff.ErrInvalidOptions) {
			t.Fatalf("expected ErrInvalidOptions on malformed Endpoint before cancelled ctx, got %v", err)
		}
	}
	idCommitWithBlobMeta := porcdiff.DefaultOptions()
	idCommitWithBlobMeta.Old = porcdiff.IDEndpoint(c1.ID()).WithBlobMetadata("not-a-blob.txt", 0)
	if _, err := porcdiff.Diff(rig.ctx, target, idCommitWithBlobMeta); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("IDEndpoint(commit) + WithBlobMetadata = %v, want ErrInvalidOptions", err)
	}

	// 3. SupportsSymlinks=false & CheckExecutable=false workspace handling + filter skip on symlinks + DistrustAll mode check + UseStatCache=false refresh suppression.
	symBlob := rig.putBlob(t, "target/path")
	execBlob := rig.putBlob(t, "echo hi\n")
	idx := index.New(object.SHA1)
	if err := idx.Set(index.Entry{Path: "link.txt", Mode: object.ModeSymlink, ID: symBlob.ID(), Stage: index.StageMerged}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Set(index.Entry{Path: "exec.sh", Mode: object.ModeRegular, ID: execBlob.ID(), Stage: index.StageMerged}); err != nil {
		t.Fatal(err)
	}
	rig.replaceIndex(t, idx)

	noSymObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	noSymWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, noSymObjs)
	if err != nil {
		t.Fatal(err)
	}
	// Checked out as regular file on a SupportsSymlinks=false workspace, and executable bit flipped on tracked regular file.
	if err := noSymWS.WriteFile(rig.ctx, "link.txt", bytes.NewReader([]byte("target/path")), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := noSymWS.WriteFile(rig.ctx, "exec.sh", bytes.NewReader([]byte("echo hi\n")), worktree.WriteOptions{Executable: true}); err != nil {
		t.Fatal(err)
	}
	wrappedWS := customPropsWorkspace{
		Workspace: noSymWS,
		props: worktree.WorkspaceProperties{
			SupportsExecutable: true,
			SupportsSymlinks:   false,
		},
	}
	wsTarget, err := porcdiff.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	wsTarget = wsTarget.WithIndex(rig.idxStore).WithWorkspace(wrappedWS)

	filterCalledOnSymlink := false
	noExecOpts := porcdiff.DefaultOptions()
	noExecOpts.StatCache.CheckExecutable = false
	noExecOpts.Filter = porcdiff.NewInboundFilter(diff.InboundConverterFunc(func(_ context.Context, path string, raw []byte) ([]byte, bool, error) {
		if path == "link.txt" {
			filterCalledOnSymlink = true
			return []byte("mangled"), true, nil
		}
		return raw, false, nil
	}))
	cleanRes, err := porcdiff.Diff(rig.ctx, wsTarget, noExecOpts)
	if err != nil || len(cleanRes.Diffs) != 0 || filterCalledOnSymlink {
		t.Fatalf("SupportsSymlinks=false + CheckExecutable=false diff = (%+v, %v, filterCalledOnSymlink=%v), want 0 diffs and false", cleanRes.Diffs, err, filterCalledOnSymlink)
	}

	// DistrustAll=true with CheckExecutable=true MUST report 100644 -> 100755 mode change and NOT falsely mark clean during refresh!
	distrustOpts := porcdiff.DefaultOptions()
	distrustOpts.StatCache.DistrustAll = true
	distrustRes, err := porcdiff.Diff(rig.ctx, wsTarget, distrustOpts)
	if err != nil || len(distrustRes.Diffs) != 1 || distrustRes.Diffs[0].New.Path != "exec.sh" || distrustRes.Diffs[0].New.Mode != object.ModeExecutable {
		t.Fatalf("DistrustAll executable mode change = (%+v, %v)", distrustRes.Diffs, err)
	}

	// Tree-to-worktree with UseStatCache=false, AutoRefreshIndex=true does not refresh index; invalid StatCache fails before cancelled ctx!
	t2wNoStat := porcdiff.DefaultOptions()
	t2wNoStat.Operands = []string{c1.ID().String()}
	t2wNoStat.UseStatCache = false
	t2wNoStat.AutoRefreshIndex = true
	t2wNoStat.StatCache.CheckExecutable = false
	t2wNoStatRes, err := porcdiff.Diff(rig.ctx, wsTarget, t2wNoStat)
	if err != nil || t2wNoStatRes.IndexRefreshed {
		t.Fatalf("ModeTreeToWorktree(UseStatCache=false) IndexRefreshed = (%v, %v), want (false, nil)", t2wNoStatRes.IndexRefreshed, err)
	}

	badStatNoCache := porcdiff.DefaultOptions()
	badStatNoCache.UseStatCache = false
	badStatNoCache.AutoRefreshIndex = true
	badStatNoCache.StatCache = index.StatOptions{CheckStat: 99}
	if _, err := porcdiff.Diff(cancelledCtx, wsTarget, badStatNoCache); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("invalid StatCache with AutoRefreshIndex=true on cancelled ctx = %v, want ErrInvalidOptions", err)
	}

	// 4. `FindCopiesHarder: true` with `CopySources == nil` succeeds on both populated and empty source trees!
	tCopy := rig.putTreeFlat(t, map[string]fileSpec{
		"dir/a..b": {content: "v2\n"},
		"copy.txt": {content: "v2\n"},
		"link.txt": {mode: object.ModeSymlink, content: "target/path"},
		"exec.sh":  {mode: object.ModeRegular, content: "echo hi\n"},
	})
	harderDet := diff.DefaultGitDetectionOptions()
	harderDet.Mode = diff.DetectCopies
	harderDet.FindCopiesHarder = true
	harderOpts := porcdiff.DefaultOptions()
	harderOpts.Old = porcdiff.TreeEndpoint(t2)
	harderOpts.New = porcdiff.TreeEndpoint(tCopy)
	harderOpts.Pipeline.Detection.Policy = diff.GitDetectionPolicy(harderDet)
	harderRes, err := porcdiff.Diff(rig.ctx, target, harderOpts)
	if err != nil || len(harderRes.Diffs) != 1 || harderRes.Diffs[0].Status != diff.StatusCopied || harderRes.Diffs[0].Old.Path != "dir/a..b" {
		t.Fatalf("Diff(FindCopiesHarder, nil CopySources) = (%+v, %v), want StatusCopied from dir/a..b", harderRes.Diffs, err)
	}

	emptyTree, err := object.NewTree(rig.ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyHarderOpts := harderOpts
	emptyHarderOpts.Old = porcdiff.TreeEndpoint(emptyTree)
	emptyHarderOpts.New = porcdiff.TreeEndpoint(t2)
	if emptyHarderRes, err := porcdiff.Diff(rig.ctx, target, emptyHarderOpts); err != nil || len(emptyHarderRes.Diffs) != 3 {
		t.Fatalf("Diff(FindCopiesHarder on empty OldTree) = (%d diffs, %v), want 3", len(emptyHarderRes.Diffs), err)
	}

	// 5. Direct `OccurrenceMatcher` with `Kind == PickaxeNone` receives `ObjectReader` & `SideContent`!
	directSearchOpts := porcdiff.DefaultOptions()
	directSearchOpts.Old = porcdiff.TreeEndpoint(t1)
	directSearchOpts.New = porcdiff.TreeEndpoint(t2)
	directSearchOpts.Pipeline.Search.OccurrenceMatcher = content.OccurrenceMatcherFunc(func(_ context.Context, data []byte, _ uint64) (uint64, error) {
		return uint64(bytes.Count(data, []byte("v2"))), nil
	})
	directSearchRes, err := porcdiff.Diff(rig.ctx, target, directSearchOpts)
	if err != nil || len(directSearchRes.Diffs) != 1 || directSearchRes.Diffs[0].New.Path != "dir/a..b" {
		t.Fatalf("Diff(OccurrenceMatcher without Kind) = (%+v, %v)", directSearchRes.Diffs, err)
	}

	// 6. Symmetric range with `...` inside braced search (`HEAD^{/a...b}...orphan`) preserves exact endpoint spellings on PreconditionFailedError!
	cDots := rig.putCommit(t, t2, []object.Commit{c1}, "a...b message", 220)
	rig.setRef(t, "refs/heads/main", cDots.ID())
	cOrphan := rig.putCommit(t, t1, nil, "orphan root", 230)
	rig.setRef(t, "refs/heads/orphan", cOrphan.ID())
	symDotsOpts := porcdiff.DefaultOptions()
	symDotsOpts.Operands = []string{"HEAD^{/a...b}...orphan"}
	symDotsOpts.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	_, symErr := porcdiff.Diff(rig.ctx, target, symDotsOpts)
	var preErr *porcdiff.PreconditionFailedError
	if !errors.As(symErr, &preErr) || !slices.Equal(preErr.Refs, []string{"HEAD^{/a...b}", "orphan"}) {
		t.Fatalf("symmetric range Refs = (%+v, %v), want [HEAD^{/a...b} orphan]", preErr, symErr)
	}

	// 7. MaxDepth bounds: -1 unlimited (default), 0 top-level only, 1 one subdir level, -2 rejected before context.Canceled, and >=0 rejected on worktree/index modes!
	tDepthA := rig.putTreeFlat(t, map[string]fileSpec{
		"top.txt":       {content: "a\n"},
		"sub/one.txt":   {content: "a\n"},
		"sub/d/two.txt": {content: "a\n"},
	})
	tDepthB := rig.putTreeFlat(t, map[string]fileSpec{
		"top.txt":       {content: "b\n"},
		"sub/one.txt":   {content: "b\n"},
		"sub/d/two.txt": {content: "b\n"},
	})
	d0Opts := porcdiff.DefaultOptions()
	d0Opts.IncludePatch = false
	d0Opts.Old = porcdiff.TreeEndpoint(tDepthA)
	d0Opts.New = porcdiff.TreeEndpoint(tDepthB)
	d0Opts.MaxDepth = 0
	d0Res, err := porcdiff.Diff(rig.ctx, target, d0Opts)
	if err != nil || len(d0Res.Diffs) != 2 || d0Res.Diffs[0].New.Path != "sub" || d0Res.Diffs[0].New.Mode != object.ModeDir || d0Res.Diffs[1].New.Path != "top.txt" {
		t.Fatalf("Diff(MaxDepth=0) = (%+v, %v), want [sub (dir), top.txt]", d0Res.Diffs, err)
	}
	d1Opts := d0Opts
	d1Opts.MaxDepth = 1
	d1Res, err := porcdiff.Diff(rig.ctx, target, d1Opts)
	if err != nil || len(d1Res.Diffs) != 3 || d1Res.Diffs[0].New.Path != "sub/d" || d1Res.Diffs[1].New.Path != "sub/one.txt" || d1Res.Diffs[2].New.Path != "top.txt" {
		t.Fatalf("Diff(MaxDepth=1) = (%+v, %v), want [sub/d (dir), sub/one.txt, top.txt]", d1Res.Diffs, err)
	}
	negDepthOpts := d0Opts
	negDepthOpts.MaxDepth = -2
	if _, err := porcdiff.Diff(cancelledCtx, target, negDepthOpts); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("Diff(MaxDepth=-2) on cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	wtDepthOpts := porcdiff.DefaultOptions()
	wtDepthOpts.MaxDepth = 0
	if _, err := porcdiff.Diff(cancelledCtx, target, wtDepthOpts); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("Diff(MaxDepth=0 on worktree diff) = %v, want ErrInvalidOptions", err)
	}
}
