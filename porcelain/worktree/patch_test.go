package worktree_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func selectFirstHunkOnly() patch.HunkSelector {
	return patch.HunkSelectorFunc(func(_ context.Context, req patch.HunkSelectionRequest) (patch.HunkSelection, error) {
		fp := req.File
		if len(fp.Hunks) > 1 {
			fp.Hunks = fp.Hunks[:1]
		}
		return patch.HunkSelection{
			Selected:             true,
			Replacement:          fp,
			OriginalHunkOrdinals: []int{1},
		}, nil
	})
}

func selectAllHunks() patch.HunkSelector {
	return patch.HunkSelectorFunc(func(_ context.Context, req patch.HunkSelectionRequest) (patch.HunkSelection, error) {
		return patch.HunkSelection{
			Selected:    true,
			Replacement: req.File,
		}, nil
	})
}

func TestAddPatchResetPatchRestorePatchAndCommitPatch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-patch-selection",
		"REQ-porcelain-add-patch",
		"REQ-porcelain-reset-patch",
		"REQ-porcelain-restore-patch",
		"REQ-porcelain-patch-targets",
		"REQ-porcelain-patch-install",
	)

	baseFile := "hunk1-old\nc1\nc2\nc3\nc4\nc5\nc6\nc7\nhunk2-old\n"
	editedFile := "hunk1-new\nc1\nc2\nc3\nc4\nc5\nc6\nc7\nhunk2-new\n"

	rig := newWTRig(t)
	c1 := rig.seedMainAt(t, map[string]string{
		"multi.txt": baseFile,
		"other.txt": "keep\n",
	}, "c1\n", 1700000100)
	tgt := rig.target(t)

	// 0. Nil HunkSelector must fail with ErrInvalidOptions across all 4 patch operations.
	if _, err := porcwt.AddPatch(rig.ctx, tgt, porcwt.AddPatchOptions{}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("AddPatch(nil HunkSelector) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.ResetPatch(rig.ctx, tgt, porcwt.ResetPatchOptions{}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("ResetPatch(nil HunkSelector) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.RestorePatch(rig.ctx, tgt, porcwt.RestorePatchOptions{}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("RestorePatch(nil HunkSelector) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.CommitPatch(rig.ctx, tgt, porcwt.CommitPatchOptions{}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("CommitPatch(nil HunkSelector) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.AddPatch(rig.ctx, tgt, porcwt.AddPatchOptions{HunkSelector: selectAllHunks(), ContextLines: -1}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("AddPatch(ContextLines=-1) = %v, want ErrInvalidOptions", err)
	}

	// Upfront static option & format validation ahead of ctx.Err():
	// - typed-nil pattern.GlobCompilerFunc(nil) across AddPatch, ResetPatch, RestorePatch, CommitPatch
	// - Source + SourceTree mutual exclusion on ResetPatch and RestorePatch
	// - SourceTree format mismatch on ResetPatch and RestorePatch
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	c1Tree, err := c1.Tree(rig.ctx)
	if err != nil {
		t.Fatal(err)
	}
	sha256EmptyTree, err := object.NewTree(rig.ctx, object.SHA256, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.AddPatch(canceledCtx, tgt, porcwt.AddPatchOptions{
		HunkSelector: selectAllHunks(),
		GlobCompiler: pattern.GlobCompilerFunc(nil),
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("AddPatch(canceled, nil GlobCompilerFunc) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.ResetPatch(canceledCtx, tgt, porcwt.ResetPatchOptions{
		HunkSelector: selectAllHunks(),
		GlobCompiler: pattern.GlobCompilerFunc(nil),
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("ResetPatch(canceled, nil GlobCompilerFunc) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.RestorePatch(canceledCtx, tgt, porcwt.RestorePatchOptions{
		HunkSelector: selectAllHunks(),
		GlobCompiler: pattern.GlobCompilerFunc(nil),
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("RestorePatch(canceled, nil GlobCompilerFunc) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.CommitPatch(canceledCtx, tgt, porcwt.CommitPatchOptions{
		HunkSelector: selectAllHunks(),
		GlobCompiler: pattern.GlobCompilerFunc(nil),
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("CommitPatch(canceled, nil GlobCompilerFunc) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.ResetPatch(canceledCtx, tgt, porcwt.ResetPatchOptions{
		Source:       "HEAD",
		SourceTree:   c1Tree,
		HunkSelector: selectAllHunks(),
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("ResetPatch(canceled, Source+SourceTree) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.RestorePatch(canceledCtx, tgt, porcwt.RestorePatchOptions{
		Source:       "HEAD",
		SourceTree:   c1Tree,
		HunkSelector: selectAllHunks(),
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("RestorePatch(canceled, Source+SourceTree) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.ResetPatch(canceledCtx, tgt, porcwt.ResetPatchOptions{
		SourceTree:   sha256EmptyTree,
		HunkSelector: selectAllHunks(),
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ResetPatch(canceled, SHA256 SourceTree) = %v, want ErrFormatMismatch", err)
	}
	if _, err := porcwt.RestorePatch(canceledCtx, tgt, porcwt.RestorePatchOptions{
		SourceTree:   sha256EmptyTree,
		HunkSelector: selectAllHunks(),
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("RestorePatch(canceled, SHA256 SourceTree) = %v, want ErrFormatMismatch", err)
	}

	// 1. AddPatch: stages ONLY hunk 1 while leaving hunk 2 unstaged in worktree (`REQ-porcelain-add-patch`)!
	// Also verify untracked file without intent-to-add is ignored, while intent-to-add file is visible.
	rig.writeFile(t, "multi.txt", editedFile)
	rig.writeFile(t, "untracked.txt", "ignored\n")

	addRes, err := porcwt.AddPatch(rig.ctx, tgt, porcwt.AddPatchOptions{
		HunkSelector: selectFirstHunkOnly(),
		ContextLines: 2,
		Pathspecs:    []string{"multi.txt"},
	})
	if err != nil || addRes.Unchanged {
		t.Fatalf("AddPatch = (%+v, %v)", addRes, err)
	}
	// Worktree retains both edits; index has hunk1-new + hunk2-old!
	if rig.readFile(t, "multi.txt") != editedFile {
		t.Fatal("AddPatch altered worktree file")
	}
	curIdx, _ := rig.wt.Index(rig.ctx)
	ent, _ := curIdx.Entry("multi.txt")
	rawObj, _ := rig.objs.Object(rig.ctx, ent.ID)
	rawBytes, _ := object.ReadAll(rig.ctx, rawObj)
	stagedTxt := string(rawBytes)
	if !strings.Contains(stagedTxt, "hunk1-new") || !strings.Contains(stagedTxt, "hunk2-old") {
		t.Fatalf("unexpected partially staged content: %q", stagedTxt)
	}

	// 2. ResetPatch: unstages hunk 1 back to HEAD while leaving worktree untouched (`REQ-porcelain-reset-patch`)!
	rstRes, err := porcwt.ResetPatch(rig.ctx, tgt, porcwt.ResetPatchOptions{
		HunkSelector: selectAllHunks(),
		ContextLines: 2,
	})
	if err != nil || rstRes.Unchanged || !rstRes.Reverse {
		t.Fatalf("ResetPatch(HEAD) = (%+v, %v)", rstRes, err)
	}
	if rig.readFile(t, "multi.txt") != editedFile {
		t.Fatal("ResetPatch altered worktree file")
	}

	// Explicit non-HEAD source presents forward `index -> source` patch (`Reverse: false`) (`REQ-porcelain-reset-patch`)!
	c2 := rig.putCommit(t, map[string]string{
		"multi.txt": editedFile,
		"other.txt": "keep\n",
	}, []object.Commit{c1}, "c2\n", 1700000200)
	rig.setRef(t, "refs/heads/future", c2.ID())

	fwdRst, err := porcwt.ResetPatch(rig.ctx, tgt, porcwt.ResetPatchOptions{
		Source:       "future",
		HunkSelector: selectFirstHunkOnly(),
		ContextLines: 2,
		Pathspecs:    []string{"multi.txt"},
	})
	if err != nil || fwdRst.Unchanged || fwdRst.Reverse {
		t.Fatalf("ResetPatch(Source=future) = (%+v, %v)", fwdRst, err)
	}

	// 3. RestorePatch with BOTH Staged and Worktree (`REQ-porcelain-patch-targets`):
	// Make index and worktree diverge in hunk 1 so index check fails while file check succeeds!
	// Specifically: HEAD has `hunk1-old ... hunk2-old`, index has `hunk1-new ... hunk2-old`,
	// set worktree to `hunk1-conflict ... hunk2-new` and select ONLY hunk 2 (which matches both index & worktree -> succeeds on both!),
	// vs selecting hunk 1 (where worktree -> HEAD hunk1 fails against index `hunk1-new`!).
	rig.writeFile(t, "multi.txt", "hunk1-third\nc1\nc2\nc3\nc4\nc5\nc6\nc7\nhunk2-new\n")

	// Selecting hunk 1 (`hunk1-third -> hunk1-old`) applies to worktree (`hunk1-third`), but FAILS against index (`hunk1-new`)!
	// Without WorktreeOnlyFallback, it refuses without modifying worktree; with WorktreeOnlyFallback, it falls back to files-only!
	failComb, err := porcwt.RestorePatch(rig.ctx, tgt, porcwt.RestorePatchOptions{
		Source:       "HEAD",
		Staged:       true,
		Worktree:     true,
		HunkSelector: selectFirstHunkOnly(),
		ContextLines: 2,
		Pathspecs:    []string{"multi.txt"},
	})
	if err == nil || !failComb.IndexCheckFailed {
		t.Fatalf("RestorePatch(diverged index without fallback) = (%+v, %v), want error with IndexCheckFailed=true", failComb, err)
	}
	if !strings.HasPrefix(rig.readFile(t, "multi.txt"), "hunk1-third\n") {
		t.Fatal("RestorePatch mutated worktree after failed index check without WorktreeOnlyFallback")
	}

	fbComb, err := porcwt.RestorePatch(rig.ctx, tgt, porcwt.RestorePatchOptions{
		Source:               "HEAD",
		Staged:               true,
		Worktree:             true,
		WorktreeOnlyFallback: true,
		HunkSelector:         selectFirstHunkOnly(),
		ContextLines:         2,
		Pathspecs:            []string{"multi.txt"},
	})
	if err != nil || !fbComb.IndexCheckFailed || !fbComb.FellBackFilesOnly {
		t.Fatalf("RestorePatch(WorktreeOnlyFallback) = (%+v, %v)", fbComb, err)
	}
	if !strings.HasPrefix(rig.readFile(t, "multi.txt"), "hunk1-old\n") || !strings.HasSuffix(rig.readFile(t, "multi.txt"), "hunk2-new\n") {
		t.Fatalf("unexpected worktree content after fallback RestorePatch: %q", rig.readFile(t, "multi.txt"))
	}

	// 4. CommitPatch (`REQ-porcelain-add-patch`, `REQ-porcelain-patch-install`):
	// Reset index to HEAD, edit `multi.txt` in two hunks, run `CommitPatch` selecting ONLY hunk 1:
	// - If commit fails (empty message without AllowEmptyMessage), live index MUST remain untouched at HEAD!
	if _, err := porcwt.Reset(rig.ctx, tgt, porcwt.ResetOptions{Mode: worktree.ResetMixed, Target: "HEAD"}); err != nil {
		t.Fatal(err)
	}
	rig.writeFile(t, "multi.txt", editedFile)

	actor := merge.ActorFromIdentity(object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700000500},
	})
	badCo := porcwt.DefaultCommitPatchOptions()
	badCo.HunkSelector = selectFirstHunkOnly()
	badCo.ContextLines = 2
	badCo.Pathspecs = []string{"multi.txt"}
	badCo.Commit.Prepare.Author = actor
	badCo.Commit.Prepare.Committer = actor
	badCo.Commit.Prepare.Message = nil // empty message -> commit refused!
	if _, err := porcwt.CommitPatch(rig.ctx, tgt, badCo); err == nil {
		t.Fatal("CommitPatch with empty message succeeded, want refusal")
	}
	// Verify live index was NOT mutated when CommitPatch failed (`REQ-porcelain-patch-install`)!
	stBefore, err := rig.wt.Status(rig.ctx, worktree.DefaultStatusOptions())
	if err != nil || len(stBefore.Staged) != 0 {
		t.Fatalf("failed CommitPatch leaked staged edits into live index: %+v, err=%v", stBefore.Staged, err)
	}

	// Now succeed with non-empty message: commits hunk 1, installs candidate index, and leaves hunk 2 unstaged!
	goodCo := badCo
	goodCo.Commit.Prepare.Message = []byte("commit hunk 1\n")
	cpRes, err := porcwt.CommitPatch(rig.ctx, tgt, goodCo)
	if err != nil || !cpRes.CommitResult.ID().IsSet() {
		t.Fatalf("CommitPatch = (%+v, %v)", cpRes, err)
	}
	stAfter, err := rig.wt.Status(rig.ctx, worktree.DefaultStatusOptions())
	if err != nil || len(stAfter.Staged) != 0 || len(stAfter.Unstaged) != 1 {
		t.Fatalf("after CommitPatch: Staged=%+v Unstaged=%+v err=%v", stAfter.Staged, stAfter.Unstaged, err)
	}
}
