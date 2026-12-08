package worktree_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestRestoreSourceOverlaySparseAndConflictStages(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-restore-source",
		"REQ-porcelain-restore-index",
		"REQ-porcelain-restore-conflict",
		"REQ-porcelain-restore-selection",
		"REQ-porcelain-restore-result",
		"REQ-porcelain-restore-index-guarantee",
		"REQ-porcelain-restore-worktree",
		"REQ-porcelain-restore-worktree-guarantee",
	)

	rig := newWTRig(t)
	c1 := rig.seedMainAt(t, map[string]string{
		"a.txt":      "v1\n",
		"sparse.txt": "s1\n",
	}, "c1\n", 1700000100)
	c2 := rig.putCommit(t, map[string]string{
		"a.txt":   "v2\n",
		"new.txt": "from-c2\n",
	}, []object.Commit{c1}, "c2\n", 1700000200)
	rig.setRef(t, "refs/heads/side", c2.ID())
	tgt := rig.target(t)

	// 1. Option validation: missing pathspec, invalid ConflictStage, ConflictStage + Source/Staged.
	if _, err := porcwt.Restore(rig.ctx, tgt, porcwt.DefaultRestoreOptions()); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Restore(no pathspecs) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Source:        "HEAD",
		ConflictStage: porcwt.ConflictStageOurs,
		Pathspecs:     []string{"a.txt"},
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Restore(Source + ConflictStage) = %v, want ErrInvalidOptions", err)
	}
	c1Tree, err := c1.Tree(rig.ctx)
	if err != nil {
		t.Fatal(err)
	}
	sha256EmptyTree, err := object.NewTree(rig.ctx, object.SHA256, nil)
	if err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	if _, err := porcwt.Restore(canceledCtx, tgt, porcwt.RestoreOptions{
		Source:     "HEAD",
		SourceTree: c1Tree,
		Pathspecs:  []string{"a.txt"},
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Restore(canceled, Source + SourceTree) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.Restore(canceledCtx, tgt, porcwt.RestoreOptions{
		SourceTree: sha256EmptyTree,
		Pathspecs:  []string{"a.txt"},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Restore(canceled, SHA256 SourceTree) = %v, want ErrFormatMismatch", err)
	}
	if _, err := porcwt.Restore(canceledCtx, tgt, porcwt.RestoreOptions{
		GlobCompiler: pattern.GlobCompilerFunc(nil),
		Pathspecs:    []string{"a.txt"},
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Restore(canceled, nil GlobCompilerFunc) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.Restore(canceledCtx, tgt, porcwt.RestoreOptions{
		Pathspecs: []string{"a.txt"},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Restore(canceled, valid Pathspecs) = %v, want context.Canceled", err)
	}
	if _, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Pathspecs: []string{"nonexistent.txt"},
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Restore(unmatched pathspec) = %v, want ErrPreconditionFailed", err)
	}

	// 2. Default worktree restore from index (`REQ-porcelain-restore-source`).
	rig.writeFile(t, "a.txt", "dirty\n")
	res1, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Pathspecs: []string{"a.txt"},
	})
	if err != nil || rig.readFile(t, "a.txt") != "v1\n" || !slices.Contains(res1.WrittenPaths, "a.txt") {
		t.Fatalf("Restore(default worktree) = (%+v, %v)", res1, err)
	}

	// 3. Staged-only restore (`--staged`) in overlay vs no-overlay mode (`REQ-porcelain-restore-index`, `REQ-porcelain-restore-index-guarantee`).
	rig.writeFile(t, "added.txt", "staged-only\n")
	if _, err := rig.wt.Add(rig.ctx, worktree.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}
	// Overlay mode keeps `added.txt` (absent from HEAD) in index!
	ovRes, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Staged:    true,
		Overlay:   true,
		Pathspecs: []string{"added.txt"},
	})
	if err != nil || len(ovRes.RemovedPaths) != 0 {
		t.Fatalf("Restore(Staged+Overlay) = (%+v, %v)", ovRes, err)
	}
	// Default no-overlay mode removes `added.txt` from index while keeping worktree file!
	noOvRes, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Staged:    true,
		Overlay:   false,
		Pathspecs: []string{"added.txt"},
	})
	if err != nil || !slices.Contains(noOvRes.RemovedPaths, "added.txt") || !rig.fileExists(t, "added.txt") {
		t.Fatalf("Restore(Staged no-overlay) = (%+v, %v)", noOvRes, err)
	}

	// 4. Combined Staged + Worktree restore from explicit source `side` (`REQ-porcelain-restore-worktree`).
	combRes, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Source:    "side",
		Staged:    true,
		Worktree:  true,
		Pathspecs: []string{"a.txt", "new.txt"},
	})
	if err != nil || rig.readFile(t, "a.txt") != "v2\n" || rig.readFile(t, "new.txt") != "from-c2\n" {
		t.Fatalf("Restore(Source=side, Staged+Worktree) = (%+v, %v)", combRes, err)
	}

	// 5. Sparse skip-worktree exclusion vs IgnoreSkipWorktree (`REQ-porcelain-restore-selection`).
	curIdx, err := rig.wt.Index(rig.ctx)
	if err != nil {
		t.Fatal(err)
	}
	spEnt, ok := curIdx.Entry("sparse.txt")
	if !ok {
		t.Fatal("sparse.txt missing in index")
	}
	spEnt.Flags.SkipWorktree = true
	if _, err := rig.wt.SetEntries(rig.ctx, []index.Entry{spEnt}, worktree.DirectSetOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = rig.ws.Remove(rig.ctx, "sparse.txt")

	skipRes, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Worktree:  true,
		Pathspecs: []string{"sparse.txt"},
	})
	if err != nil || !slices.Contains(skipRes.SkippedPaths, "sparse.txt") || rig.fileExists(t, "sparse.txt") {
		t.Fatalf("Restore(skip-worktree without IgnoreSkipWorktree) = (%+v, %v)", skipRes, err)
	}
	inclRes, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Worktree:           true,
		IgnoreSkipWorktree: true,
		Pathspecs:          []string{"sparse.txt"},
	})
	if err != nil || rig.readFile(t, "sparse.txt") != "s1\n" || len(inclRes.SkippedPaths) != 0 {
		t.Fatalf("Restore(IgnoreSkipWorktree) = (%+v, %v)", inclRes, err)
	}

	// 6. Conflict-stage selection: Ours, Theirs, missing stage refusal, and MergeRecreate (`REQ-porcelain-restore-conflict`).
	rig.setUnmergedConflict(t, "conf.txt", "base\n", "ours\n", "theirs\n")
	oursRes, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Worktree:      true,
		ConflictStage: porcwt.ConflictStageOurs,
		Pathspecs:     []string{"conf.txt"},
	})
	if err != nil || rig.readFile(t, "conf.txt") != "ours\n" || !slices.Contains(oursRes.UnresolvedPaths, "conf.txt") {
		t.Fatalf("Restore(ConflictStageOurs) = (%+v, %v)", oursRes, err)
	}
	theirsRes, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Worktree:      true,
		ConflictStage: porcwt.ConflictStageTheirs,
		Pathspecs:     []string{"conf.txt"},
	})
	if err != nil || rig.readFile(t, "conf.txt") != "theirs\n" || len(theirsRes.WrittenPaths) != 1 {
		t.Fatalf("Restore(ConflictStageTheirs) = (%+v, %v)", theirsRes, err)
	}
	recRes, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Worktree:      true,
		ConflictStage: porcwt.ConflictStageMergeRecreate,
		ConflictStyle: mergetext.StyleDiff3,
		Pathspecs:     []string{"conf.txt"},
	})
	if err != nil || !slices.Contains(recRes.UnresolvedPaths, "conf.txt") {
		t.Fatalf("Restore(ConflictStageMergeRecreate) = (%+v, %v)", recRes, err)
	}
	recreated := rig.readFile(t, "conf.txt")
	if !strings.Contains(recreated, "<<<<<<< ours") || !strings.Contains(recreated, "||||||| base") || !strings.Contains(recreated, ">>>>>>> theirs") {
		t.Fatalf("recreated diff3 conflict markers missing: %q", recreated)
	}

	// Missing stage 3 (deleted by them) must fail with ErrPreconditionFailed when Theirs is requested,
	// AND must refuse ConflictStageMergeRecreate as a whole BEFORE overwriting earlier selected paths!
	rig.setUnmergedConflict(t, "del-by-them.txt", "base\n", "ours\n", "")
	if _, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Worktree:      true,
		ConflictStage: porcwt.ConflictStageTheirs,
		Pathspecs:     []string{"del-by-them.txt"},
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Restore(missing stage 3) = %v, want ErrPreconditionFailed", err)
	}
	rig.writeFile(t, "conf.txt", "sentinel-unmodified\n")
	if _, err := porcwt.Restore(rig.ctx, tgt, porcwt.RestoreOptions{
		Worktree:      true,
		ConflictStage: porcwt.ConflictStageMergeRecreate,
		Pathspecs:     []string{"conf.txt", "del-by-them.txt"},
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Restore(ConflictStageMergeRecreate with missing stage on 2nd path) = %v, want ErrPreconditionFailed", err)
	}
	if got := rig.readFile(t, "conf.txt"); got != "sentinel-unmodified\n" {
		t.Fatalf("ConflictStageMergeRecreate overwrote conf.txt (%q) before failing preflight on del-by-them.txt", got)
	}

	// Worktree-level PathValidator must be honored by ConflictStageMergeRecreate
	// even when per-call RestoreOptions.PathValidator is nil.
	sentinelValidationErr := errors.New("blocked-by-worktree-validator")
	wtOpts := worktree.DefaultOptions()
	wtOpts.ID = "main"
	wtOpts.PathValidator = index.EntryValidatorFunc(func(path string, _ object.Mode, _ index.Stage) error {
		if path == "conf.txt" {
			return sentinelValidationErr
		}
		return nil
	})
	validatedWT, err := worktree.OpenWithOptions(rig.repo.Objects(), rig.repo.References(), rig.ws, rig.idxStore, wtOpts)
	if err != nil {
		t.Fatal(err)
	}
	validatedTarget, err := porcwt.ForWorktree(validatedWT)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.Restore(rig.ctx, validatedTarget, porcwt.RestoreOptions{
		Worktree:      true,
		ConflictStage: porcwt.ConflictStageMergeRecreate,
		Pathspecs:     []string{"conf.txt"},
	}); !errors.Is(err, sentinelValidationErr) {
		t.Fatalf("Restore(ConflictStageMergeRecreate with Worktree.PathValidator) = %v, want %v", err, sentinelValidationErr)
	}
	if got := rig.readFile(t, "conf.txt"); got != "sentinel-unmodified\n" {
		t.Fatalf("ConflictStageMergeRecreate modified conf.txt (%q) despite Worktree.PathValidator rejection", got)
	}
}
