package worktree_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestRemovePathsSelectionLocalModificationCachedMissingAndForce(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-rm-select",
		"REQ-porcelain-rm-check",
		"REQ-porcelain-rm-missing",
		"REQ-porcelain-rm-compose",
		"REQ-porcelain-rm-submodule",
		"REQ-porcelain-path-guarantees",
		"REQ-porcelain-submodule-path-guarantees",
	)

	rig := newWTRig(t)
	rig.seedMainAt(t, map[string]string{
		"clean.txt":   "v1\n",
		"dirty.txt":   "v1\n",
		"staged.txt":  "v1\n",
		"both.txt":    "v1\n",
		"missing.txt": "v1\n",
		"dir/sub.txt": "sub\n",
	}, "c1\n", 1700000100)
	tgt := rig.target(t)

	// 1. Unmatched pathspec without IgnoreUnmatch fails; IgnoreUnmatch succeeds unchanged (`REQ-porcelain-rm-select`).
	if _, err := porcwt.RemovePaths(rig.ctx, tgt, porcwt.RemovePathsOptions{
		Pathspecs: []string{"nope.txt"},
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("RemovePaths(unmatched) = %v, want ErrPreconditionFailed", err)
	}
	ignRes, err := porcwt.RemovePaths(rig.ctx, tgt, porcwt.RemovePathsOptions{
		Pathspecs:     []string{"nope.txt"},
		IgnoreUnmatch: true,
	})
	if err != nil || !ignRes.Unchanged {
		t.Fatalf("RemovePaths(IgnoreUnmatch) = (%+v, %v)", ignRes, err)
	}

	// 2. Directory match requires `Recursive: true` (`REQ-porcelain-rm-select`).
	if _, err := porcwt.RemovePaths(rig.ctx, tgt, porcwt.RemovePathsOptions{
		Pathspecs: []string{"dir"},
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("RemovePaths(dir without Recursive) = %v, want ErrPreconditionFailed", err)
	}

	// 3. Local-modification checks (`REQ-porcelain-rm-check`):
	// - `dirty.txt`: unstaged modification -> non-cached refuses, cached succeeds!
	rig.writeFile(t, "dirty.txt", "unstaged\n")
	// - `staged.txt`: staged modification matching worktree -> non-cached refuses, cached succeeds!
	rig.writeFile(t, "staged.txt", "v2\n")
	if _, err := rig.wt.Add(rig.ctx, worktree.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}
	// Restore dirty.txt to unstaged-only (since Add staged it too):
	if _, err := porcwt.ResetPaths(rig.ctx, tgt, porcwt.ResetPathsOptions{Pathspecs: []string{"dirty.txt"}}); err != nil {
		t.Fatal(err)
	}
	// - `both.txt`: staged v2 AND worktree v3 -> BOTH non-cached AND cached refuse without Force!
	rig.writeFile(t, "both.txt", "v2\n")
	if _, err := rig.wt.Add(rig.ctx, worktree.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.ResetPaths(rig.ctx, tgt, porcwt.ResetPathsOptions{Pathspecs: []string{"dirty.txt"}}); err != nil {
		t.Fatal(err)
	}
	rig.writeFile(t, "both.txt", "v3\n")

	for _, p := range []string{"dirty.txt", "staged.txt", "both.txt"} {
		if _, err := porcwt.RemovePaths(rig.ctx, tgt, porcwt.RemovePathsOptions{
			Pathspecs: []string{p},
		}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
			t.Fatalf("RemovePaths(%q non-cached) = %v, want ErrPreconditionFailed", p, err)
		}
	}
	if _, err := porcwt.RemovePaths(rig.ctx, tgt, porcwt.RemovePathsOptions{
		Pathspecs: []string{"both.txt"},
		Cached:    true,
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("RemovePaths(both.txt Cached) = %v, want ErrPreconditionFailed", err)
	}

	// Cached succeeds on `dirty.txt` and `staged.txt`, retaining worktree files!
	cachedRes, err := porcwt.RemovePaths(rig.ctx, tgt, porcwt.RemovePathsOptions{
		Pathspecs: []string{"dirty.txt", "staged.txt"},
		Cached:    true,
	})
	if err != nil || !rig.fileExists(t, "dirty.txt") || !rig.fileExists(t, "staged.txt") || len(cachedRes.RemovedIndexPaths) != 2 {
		t.Fatalf("RemovePaths(Cached) = (%+v, %v)", cachedRes, err)
	}

	// Intent-to-add entry is exempted from Cached local-modification refusal (`REQ-porcelain-rm-check`).
	emptyB, err := object.NewBlob(rig.ctx, object.SHA1, object.NewBytesContent(nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = rig.objs.Persist(rig.ctx, emptyB)
	rig.writeFile(t, "ita.txt", "nonempty\n")
	if _, err := rig.wt.SetEntries(rig.ctx, []index.Entry{{
		Path:  "ita.txt",
		Mode:  object.ModeRegular,
		ID:    emptyB.ID(),
		Stage: index.StageMerged,
		Flags: index.Flags{IntentToAdd: true},
	}}, worktree.DirectSetOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.RemovePaths(rig.ctx, tgt, porcwt.RemovePathsOptions{
		Pathspecs: []string{"ita.txt"},
		Cached:    true,
	}); err != nil {
		t.Fatalf("RemovePaths(Cached intent-to-add) = %v, want nil", err)
	}

	// 4. Missing file and unmerged conflict entry are admitted without Force (`REQ-porcelain-rm-missing`).
	_ = rig.ws.Remove(rig.ctx, "missing.txt")
	rig.setUnmergedConflict(t, "unmerged.txt", "b\n", "o\n", "t\n")
	rig.writeFile(t, "unmerged.txt", "conflict\n")
	missRes, err := porcwt.RemovePaths(rig.ctx, tgt, porcwt.RemovePathsOptions{
		Pathspecs: []string{"missing.txt", "unmerged.txt", "clean.txt"},
	})
	if err != nil || rig.fileExists(t, "clean.txt") || rig.fileExists(t, "unmerged.txt") || len(missRes.RemovedIndexPaths) != 3 {
		t.Fatalf("RemovePaths(missing+unmerged+clean) = (%+v, %v)", missRes, err)
	}

	// 5. Recursive + DryRun vs live removal (`REQ-porcelain-rm-compose`).
	dryDir, err := porcwt.RemovePaths(rig.ctx, tgt, porcwt.RemovePathsOptions{
		Pathspecs: []string{"dir"},
		Recursive: true,
		DryRun:    true,
	})
	if err != nil || !dryDir.DryRun || !rig.fileExists(t, "dir/sub.txt") {
		t.Fatalf("RemovePaths(DryRun) = (%+v, %v)", dryDir, err)
	}
	rmDir, err := porcwt.RemovePaths(rig.ctx, tgt, porcwt.RemovePathsOptions{
		Pathspecs: []string{"dir", "both.txt"},
		Recursive: true,
		Force:     true,
	})
	if err != nil || rig.fileExists(t, "dir/sub.txt") || rig.fileExists(t, "both.txt") || !slices.Contains(rmDir.RemovedIndexPaths, "dir/sub.txt") {
		t.Fatalf("RemovePaths(Recursive+Force) = (%+v, %v)", rmDir, err)
	}

	// 6. Populated `160000` submodule removal via `porcelain/submodule.Remove` (`REQ-porcelain-rm-submodule`, `REQ-porcelain-submodule-path-guarantees`)!
	subRig := newWTRig(t)
	subRig.seedMainAt(t, map[string]string{"readme.txt": "hi\n"}, "init\n", 1700000100)
	subTgt, subHandle, _ := subRig.seedPopulatedSubmodule(t, "libsub", "subs/lib")
	subRmRes, err := porcwt.RemovePaths(subRig.ctx, subTgt, porcwt.RemovePathsOptions{
		Pathspecs: []string{"subs/lib"},
	})
	if err != nil {
		t.Fatalf("RemovePaths(submodule): %v", err)
	}
	if subRmRes.SubmoduleRemove == nil || subHandle.Populated() {
		t.Fatalf("RemovePaths(submodule) = %+v, populated=%v", subRmRes, subHandle.Populated())
	}
	subIdx, _ := subRig.wt.Index(subRig.ctx)
	if _, ok := subIdx.Entry("subs/lib"); ok {
		t.Fatal("removed submodule gitlink still present in index")
	}
}
