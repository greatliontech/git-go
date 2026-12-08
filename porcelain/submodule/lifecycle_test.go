package submodule_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/submodule"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestAbsorbRemoveAndMoveLifecycles(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-lifecycle-check",
		"REQ-submodule-lifecycle-exclusion",
		"REQ-submodule-absorb-check",
		"REQ-submodule-absorb",
		"REQ-submodule-absorb-repair",
		"REQ-submodule-absorb-descendants",
		"REQ-submodule-absorb-links",
		"REQ-submodule-absorb-guarantee",
		"REQ-submodule-gitdir-lifecycle",
		"REQ-submodule-gitdir-remove-move",
		"REQ-submodule-remove-storage",
		"REQ-submodule-remove-check",
		"REQ-submodule-gitmodules-check",
		"REQ-submodule-remove",
		"REQ-submodule-remove-cached",
		"REQ-submodule-remove-guarantee",
		"REQ-submodule-move-check",
		"REQ-submodule-move",
		"REQ-submodule-move-inplace",
		"REQ-submodule-move-links",
		"REQ-submodule-move-guarantee",
		"REQ-submodule-lifecycle-result",
	)

	ctx := context.Background()
	root := t.TempDir()

	parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
	writeRepoFileAndCommit(t, parent, "README.md", "parent\n", "init")
	if err := os.MkdirAll(filepath.Join(parent.Dir, "moved"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Create an UNABSORBED in-place child repository directly at `<parent>/sub`!
	inPlaceChild := newOnDiskRepoFixture(t, filepath.Join(parent.Dir, "sub"), object.SHA1)
	childC1 := writeRepoFileAndCommit(t, inPlaceChild, "child.txt", "hello\n", "c1")
	_ = gitdir.Close(inPlaceChild.Repo)

	// 1. Add reuses existing in-place repository WITHOUT absorbing it (`REQ-submodule-add-repository`).
	addRes, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:  "https://example.com/sub.git",
		Path: "sub",
	})
	if err != nil {
		t.Fatalf("Add(reuse in-place): %v", err)
	}
	if !addRes.ReusedInPlace || addRes.CommitID != childC1.ID() || !strings.HasSuffix(filepath.ToSlash(addRes.GitDir), "/sub/.git") {
		t.Fatalf("expected ReusedInPlace at childC1 with GitDir ending in /sub/.git, got %+v", addRes)
	}
	commitStagedWorktree(t, parent, "commit in-place sub")

	// 2. Noncached `Remove` MUST refuse an unabsorbed `.git` directory with `ErrUsesGitDirectory` EVEN WHEN `Force: true` (`REQ-submodule-remove-storage`)!
	if _, err := submodule.Remove(ctx, parent.Target, submodule.RemoveOptions{
		Paths: []string{"sub"},
		Force: true,
	}); !errors.Is(err, rulesub.ErrUsesGitDirectory) {
		t.Fatalf("Remove(unabsorbed, Force=true) = %v, want ErrUsesGitDirectory", err)
	}

	// 3. Moving an unabsorbed child preserves its in-place `.git` directory (`REQ-submodule-move-inplace`),
	//    updates `.gitmodules` `path`, preserves dirty child files, and keeps staged gitlink ID (`REQ-submodule-move-check`, `REQ-submodule-move`).
	dirtyChildPath := filepath.Join(parent.Dir, "sub", "dirty.note")
	if err := os.WriteFile(dirtyChildPath, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mvInPlace, err := submodule.Move(ctx, parent.Target, submodule.MoveOptions{
		OldPath: "sub",
		NewPath: "moved/sub",
	})
	if err != nil {
		t.Fatalf("Move(in-place): %v", err)
	}
	if !mvInPlace.InPlace || !mvInPlace.EditedGitmodules || mvInPlace.StagedID != childC1.ID() ||
		!strings.HasSuffix(filepath.ToSlash(mvInPlace.GitDir), "/moved/sub/.git") {
		t.Fatalf("unexpected in-place MoveResult: %+v", mvInPlace)
	}
	fi, err := os.Lstat(filepath.Join(parent.Dir, "moved", "sub", ".git"))
	if err != nil || !fi.IsDir() {
		t.Fatalf("expected in-place .git directory preserved at moved/sub/.git, got (%v, %v)", fi, err)
	}
	if gotDirty, rErr := os.ReadFile(filepath.Join(parent.Dir, "moved", "sub", "dirty.note")); rErr != nil || string(gotDirty) != "keep me\n" {
		t.Fatalf("dirty child file lost across Move: (%q, %v)", string(gotDirty), rErr)
	}
	_ = os.Remove(filepath.Join(parent.Dir, "moved", "sub", "dirty.note"))
	commitStagedWorktree(t, parent, "commit moved/sub")

	// 4. `Absorb` relocates `<parent>/moved/sub/.git` to `<parent>/.git/modules/sub` and writes absorbed `.git` + `core.worktree` links (`REQ-submodule-absorb`, `REQ-submodule-absorb-links`).
	absRes, err := submodule.Absorb(ctx, parent.Target, submodule.DefaultAbsorbOptions())
	if err != nil {
		t.Fatalf("Absorb: %v", err)
	}
	if len(absRes.Records) != 1 || !absRes.Records[0].Relocated || !absRes.Records[0].RepairedLinks {
		t.Fatalf("unexpected AbsorbResult: %+v", absRes)
	}
	gfBytes, err := os.ReadFile(filepath.Join(parent.Dir, "moved", "sub", ".git"))
	if err != nil || string(gfBytes) != "gitdir: ../../.git/modules/sub\n" {
		t.Fatalf("unexpected absorbed .git file: %q (err=%v)", string(gfBytes), err)
	}

	// 5. Simulate interrupted/dangling `.git` link (`REQ-submodule-absorb-repair`) and verify `Absorb` repairs it without renaming again!
	if err := os.WriteFile(filepath.Join(parent.Dir, "moved", "sub", ".git"), []byte("gitdir: ../../.git/modules/missing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repRes, err := submodule.Absorb(ctx, parent.Target, submodule.DefaultAbsorbOptions())
	if err != nil {
		t.Fatalf("Absorb(repair): %v", err)
	}
	if len(repRes.Records) != 1 || repRes.Records[0].Relocated || !repRes.Records[0].RepairedLinks {
		t.Fatalf("expected link repair without relocation, got %+v", repRes)
	}

	// 6. Move absorbed child back to `sub` (`REQ-submodule-move-links`) -> rewrites relative `gitdir:` link!
	mvAbs, err := submodule.Move(ctx, parent.Target, submodule.MoveOptions{
		OldPath: "moved/sub",
		NewPath: "sub",
	})
	if err != nil {
		t.Fatalf("Move(absorbed): %v", err)
	}
	if mvAbs.InPlace || mvAbs.Submodule != "sub" {
		t.Fatalf("unexpected absorbed MoveResult: %+v", mvAbs)
	}
	gfMoved, err := os.ReadFile(filepath.Join(parent.Dir, "sub", ".git"))
	if err != nil || string(gfMoved) != "gitdir: ../.git/modules/sub\n" {
		t.Fatalf("expected repaired absorbed .git file at sub/.git, got %q (%v)", string(gfMoved), err)
	}
	commitStagedWorktree(t, parent, "commit sub back at root")

	// 7. Unstaged `.gitmodules` edit is refused by both cached and noncached `Remove` (`REQ-submodule-gitmodules-check`).
	origGM, err := os.ReadFile(filepath.Join(parent.Dir, ".gitmodules"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), append(origGM, []byte("# unstaged comment\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.Remove(ctx, parent.Target, submodule.RemoveOptions{Paths: []string{"sub"}, Cached: true}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Remove(Cached with unstaged .gitmodules) = %v, want ErrLifecycleRefused", err)
	}
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), origGM, 0o644); err != nil {
		t.Fatal(err)
	}

	// 8. Noncached `Remove` depopulates `sub`, removes `[submodule "sub"]` from `.gitmodules`, stages `.gitmodules`, removes gitlink, and retains `.git/modules/sub` (`REQ-submodule-remove`).
	rmRes, err := submodule.Remove(ctx, parent.Target, submodule.RemoveOptions{Paths: []string{"sub"}})
	if err != nil {
		t.Fatalf("Remove(noncached): %v", err)
	}
	if len(rmRes.Records) != 1 || !rmRes.Records[0].EditedGitmodules {
		t.Fatalf("unexpected RemoveResult: %+v", rmRes)
	}
	if _, err := os.Lstat(filepath.Join(parent.Dir, "sub")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected sub worktree removed, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent.GitDir, "modules", "sub", "HEAD")); err != nil {
		t.Fatalf("expected absorbed module repository retained at .git/modules/sub: %v", err)
	}

	// 9. Cached `Remove` admits unmerged `.gitmodules` and removes only the index gitlink (`REQ-submodule-gitmodules-check`, `REQ-submodule-remove-cached`).
	gmBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("[submodule \"c\"]\n\tpath = c\n\turl = https://example.com/c.git\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Repo.Objects().Persist(ctx, gmBlob); err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: ".gitmodules", Mode: object.ModeRegular, ID: gmBlob.ID(), Stage: index.StageOurs},
		{Path: "embed", Mode: object.ModeGitlink, ID: childC1.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{ReplaceDirectoryFile: true, LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	// Noncached refuses unmerged `.gitmodules`, whereas Cached succeeds!
	if _, err := submodule.Remove(ctx, parent.Target, submodule.RemoveOptions{Paths: []string{"embed"}, Force: true}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Remove(noncached with unmerged .gitmodules) = %v, want ErrLifecycleRefused", err)
	}
	cachedRm, err := submodule.Remove(ctx, parent.Target, submodule.RemoveOptions{Paths: []string{"embed"}, Cached: true, Force: true})
	if err != nil || len(cachedRm.Records) != 1 || !cachedRm.Records[0].Cached {
		t.Fatalf("Remove(Cached with unmerged .gitmodules): (%+v, %v)", cachedRm, err)
	}

	// 10. Undeclared embedded repository `Move` (`REQ-submodule-move`): moves directory and index gitlink without inventing a `.gitmodules` entry!
	cleanParent := newOnDiskRepoFixture(t, filepath.Join(root, "clean-parent"), object.SHA1)
	writeRepoFileAndCommit(t, cleanParent, "README.md", "cp\n", "cp0")
	embedChild := newOnDiskRepoFixture(t, filepath.Join(cleanParent.Dir, "raw-embed"), object.SHA1)
	embedC := writeRepoFileAndCommit(t, embedChild, "e.txt", "e\n", "e1")
	if _, err := cleanParent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "raw-embed", Mode: object.ModeGitlink, ID: embedC.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(embedChild.Repo)
	mvEmbed, err := submodule.Move(ctx, cleanParent.Target, submodule.MoveOptions{
		OldPath: "raw-embed",
		NewPath: "relocated-embed",
	})
	if err != nil {
		t.Fatalf("Move(undeclared embedded repo): %v", err)
	}
	if mvEmbed.Declared || mvEmbed.EditedGitmodules || mvEmbed.StagedID != embedC.ID() {
		t.Fatalf("unexpected undeclared MoveResult: %+v", mvEmbed)
	}
	if _, err := os.Lstat(filepath.Join(cleanParent.Dir, ".gitmodules")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Move(undeclared) must not invent .gitmodules, got %v", err)
	}

	// 11. Nested descendant `Absorb` + `submodule.<desc>.gitdir` relocation (`REQ-submodule-absorb-descendants`, `REQ-submodule-gitdir-lifecycle`).
	nestParent := newOnDiskRepoFixture(t, filepath.Join(root, "nest-parent"), object.SHA1)
	writeRepoFileAndCommit(t, nestParent, "README.md", "np\n", "np0")
	grandUp := newOnDiskRepoFixture(t, filepath.Join(root, "grand-up"), object.SHA1)
	writeRepoFileAndCommit(t, grandUp, "g.txt", "g\n", "g1")

	// Create in-place child at `nestParent/child` that itself absorbs `grand` under `nestParent/child/.git/modules/grand` AND migrates child to `submodulePathConfig` with an absolute path inside `child/.git/modules/grand`!
	inPlaceWithGrand := newOnDiskRepoFixture(t, filepath.Join(nestParent.Dir, "child"), object.SHA1)
	writeRepoFileAndCommit(t, inPlaceWithGrand, "c.txt", "c\n", "c1")
	if _, err := submodule.Add(ctx, inPlaceWithGrand.Target, submodule.AddOptions{
		URL:  grandUp.Dir,
		Path: "grand",
	}); err != nil {
		t.Fatalf("child Add(grand): %v", err)
	}
	commitStagedWorktree(t, inPlaceWithGrand, "add grand")
	if _, err := submodule.MigrateGitDirs(ctx, inPlaceWithGrand.Target, submodule.DefaultMigrateOptions()); err != nil {
		t.Fatalf("child MigrateGitDirs: %v", err)
	}
	// Set child's `submodule.grand.gitdir` to the explicit absolute path inside `child/.git/modules/grand` so relocation MUST rewrite it!
	absOldGrandGitDir := filepath.ToSlash(filepath.Join(inPlaceWithGrand.GitDir, "modules", "grand"))
	if err := inPlaceWithGrand.CfgStore.SetSubmoduleValues(ctx, rulesub.ValuesPatch{
		Name:      "grand",
		GitDir:    opt.Of(absOldGrandGitDir),
		WaitBound: time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	// Write absolute `.git` file at `child/grand/.git` pointing into `child/.git/modules/grand` so relocating `child/.git` makes `child/grand/.git` dangle until repaired!
	if err := os.WriteFile(filepath.Join(inPlaceWithGrand.Dir, "grand", ".git"), []byte("gitdir: "+absOldGrandGitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(inPlaceWithGrand.Repo)

	if _, err := submodule.Add(ctx, nestParent.Target, submodule.AddOptions{
		URL:  "https://example.com/child.git",
		Path: "child",
	}); err != nil {
		t.Fatalf("nestParent Add(in-place child): %v", err)
	}
	commitStagedWorktree(t, nestParent, "add in-place child")

	absNestedRes, err := submodule.Absorb(ctx, nestParent.Target, submodule.DefaultAbsorbOptions())
	if err != nil {
		t.Fatalf("Absorb(in-place child with absorbed grand): %v", err)
	}
	if len(absNestedRes.Records) != 1 || len(absNestedRes.Records[0].RepairedDescendants) != 1 ||
		absNestedRes.Records[0].RepairedDescendants[0] != "child/grand" {
		t.Fatalf("expected child/grand repaired during Absorb, got %+v", absNestedRes.Records)
	}
	relocatedChildStore := nestParent.CfgStore.OpenChildStore(
		filepath.Join(nestParent.GitDir, "modules", "child"),
		filepath.Join(nestParent.GitDir, "modules", "child"),
	)
	newGrandMap, err := relocatedChildStore.LookupGitDir(ctx, "grand")
	if err != nil {
		t.Fatalf("LookupGitDir(grand after parent Absorb): %v", err)
	}
	if strings.Contains(filepath.ToSlash(newGrandMap.Mapping), "/child/.git/") {
		t.Fatalf("expected submodule.grand.gitdir rewritten out of relocated in-place .git, got %q", newGrandMap.Mapping)
	}
}

func TestRemoveCheckStagedVsLocalDirtinessProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-remove-check",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		root := t.TempDir()

		up := newOnDiskRepoFixture(t, filepath.Join(root, "up"), object.SHA1)
		c1 := writeRepoFileAndCommit(t, up, "f.txt", "1\n", "c1")
		c2 := writeRepoFileAndCommit(t, up, "f.txt", "2\n", "c2")

		parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
		writeRepoFileAndCommit(t, parent, "README.md", "p\n", "p0")
		if _, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{URL: up.Dir, Path: "sub"}); err != nil {
			rt.Fatal(err)
		}
		// Commit `c1` as parent HEAD and checkout `c1` in child so baseline is clean.
		if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
			{Path: "sub", Mode: object.ModeGitlink, ID: c1.ID(), Stage: index.StageMerged},
		}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
			rt.Fatal(err)
		}
		commitStagedWorktree(t, parent, "baseline at c1")
		updCheckout := submodule.DefaultUpdateOptions()
		updCheckout.Mode = rulesub.UpdateStrategy{Kind: rulesub.UpdateCheckout}
		if _, err := submodule.Update(ctx, parent.Target, updCheckout); err != nil {
			rt.Fatal(err)
		}

		stagedDiff := rapid.Bool().Draw(rt, "stagedDiff")
		localDiff := rapid.Bool().Draw(rt, "localDiff")
		cachedMode := rapid.Bool().Draw(rt, "cachedMode")

		if stagedDiff {
			if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
				{Path: "sub", Mode: object.ModeGitlink, ID: c2.ID(), Stage: index.StageMerged},
			}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
				rt.Fatal(err)
			}
			if !localDiff {
				// Keep child HEAD equal to staged index (`c2`) so `localChanged == false` while `stagedChanged == true`!
				if _, err := submodule.Update(ctx, parent.Target, updCheckout); err != nil {
					rt.Fatal(err)
				}
			}
		}
		if localDiff {
			if err := os.WriteFile(filepath.Join(parent.Dir, "sub", "untracked.txt"), []byte("dirty\n"), 0o644); err != nil {
				rt.Fatal(err)
			}
		}

		var wantRefuse bool
		if cachedMode {
			// Cached refuses ONLY when BOTH staged and local differences exist!
			wantRefuse = stagedDiff && localDiff
		} else {
			wantRefuse = stagedDiff || localDiff
		}

		_, err := submodule.Remove(ctx, parent.Target, submodule.RemoveOptions{
			Paths:  []string{"sub"},
			Cached: cachedMode,
		})
		if wantRefuse {
			if !errors.Is(err, rulesub.ErrLifecycleRefused) {
				rt.Fatalf("staged=%v local=%v cached=%v: got err=%v, want ErrLifecycleRefused", stagedDiff, localDiff, cachedMode, err)
			}
		} else if err != nil {
			rt.Fatalf("staged=%v local=%v cached=%v: unexpected Remove error: %v", stagedDiff, localDiff, cachedMode, err)
		}
	})
}
