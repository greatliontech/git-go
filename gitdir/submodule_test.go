package gitdir_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/repository"
	"pgregory.net/rapid"
)

func TestInspectSubmoduleWorktreePathAndModulesScan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := realTempDir(t)

	// 1. Missing path.
	insp, err := gitdir.InspectSubmoduleWorktreePath(ctx, root, "sub/missing")
	if err != nil {
		t.Fatalf("InspectSubmoduleWorktreePath(missing): %v", err)
	}
	if insp.Exists || insp.Populated || insp.HasSymlinkComponent {
		t.Fatalf("unexpected missing inspection: %+v", insp)
	}

	// 2. Symlinked intermediate component.
	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	symInsp, err := gitdir.InspectSubmoduleWorktreePath(ctx, root, "linked/sub")
	if err != nil {
		t.Fatalf("InspectSubmoduleWorktreePath(symlink): %v", err)
	}
	if !symInsp.HasSymlinkComponent || symInsp.SymlinkComponent != "linked" {
		t.Fatalf("expected HasSymlinkComponent at 'linked', got %+v", symInsp)
	}

	// 3. In-place repository vs absorbed gitfile vs dangling gitfile.
	inPlaceDir := filepath.Join(root, "inplace")
	childRepo, err := gitdir.Init(ctx, inPlaceDir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init(inplace): %v", err)
	}
	if err := gitdir.Close(childRepo); err != nil {
		t.Fatalf("Close(childRepo): %v", err)
	}

	ipInsp, err := gitdir.InspectSubmoduleWorktreePath(ctx, root, "inplace")
	if err != nil {
		t.Fatalf("InspectSubmoduleWorktreePath(inplace): %v", err)
	}
	if !ipInsp.Exists || !ipInsp.IsDir || !ipInsp.InPlaceGitDir || !ipInsp.Populated {
		t.Fatalf("unexpected inplace inspection: %+v", ipInsp)
	}

	parentDir := filepath.Join(root, "parent")
	parentRepo, err := gitdir.Init(ctx, parentDir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init(parent): %v", err)
	}
	defer func() { _ = gitdir.Close(parentRepo) }()

	parentGitDir := filepath.Join(parentDir, ".git")
	absorbedGitDir := filepath.Join(parentGitDir, "modules", "inplace")
	if err := gitdir.RelocateSubmoduleGitDir(ctx, filepath.Join(inPlaceDir, ".git"), absorbedGitDir, fsio.SharedPerm{}); err != nil {
		t.Fatalf("RelocateSubmoduleGitDir: %v", err)
	}
	relGitDir, err := filepath.Rel(inPlaceDir, absorbedGitDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := gitdir.WriteSubmoduleGitFile(ctx, root, "inplace", []byte("gitdir: "+filepath.ToSlash(relGitDir)+"\n"), time.Second, fsio.SharedPerm{}); err != nil {
		t.Fatalf("WriteSubmoduleGitFile: %v", err)
	}
	gfInsp, err := gitdir.InspectSubmoduleWorktreePath(ctx, root, "inplace")
	if err != nil {
		t.Fatalf("InspectSubmoduleWorktreePath(gitfile): %v", err)
	}
	if !gfInsp.GitFile || !gfInsp.Populated || gfInsp.DanglingGitFile {
		t.Fatalf("unexpected gitfile inspection: %+v", gfInsp)
	}

	// Create a nested module inside `modules/inplace/modules/grandchild` and verify
	// ScanModulesArea reports only `inplace` for the parent's `modules/` area.
	grandchildGitDir := filepath.Join(absorbedGitDir, "modules", "grandchild")
	bareOpts := gitdir.DefaultInitOptions()
	bareOpts.Bare = true
	gcRepo, err := gitdir.Init(ctx, grandchildGitDir, bareOpts)
	if err != nil {
		t.Fatalf("Init(grandchild): %v", err)
	}
	if err := gitdir.Close(gcRepo); err != nil {
		t.Fatalf("Close(gcRepo): %v", err)
	}

	nestedSiblingDir := filepath.Join(parentGitDir, "modules", "group", "leaf")
	nsRepo, err := gitdir.Init(ctx, nestedSiblingDir, bareOpts)
	if err != nil {
		t.Fatalf("Init(group/leaf): %v", err)
	}
	if err := gitdir.Close(nsRepo); err != nil {
		t.Fatalf("Close(nsRepo): %v", err)
	}

	snap, err := gitdir.ScanModulesArea(ctx, filepath.Join(parentGitDir, "modules"))
	if err != nil {
		t.Fatalf("ScanModulesArea: %v", err)
	}
	wantRepos := []string{"group/leaf", "inplace"}
	if !slices.Equal(snap.RecognizedRepoRels, wantRepos) {
		t.Fatalf("RecognizedRepoRels = %v, want %v", snap.RecognizedRepoRels, wantRepos)
	}

	// Dangling gitfile detection.
	danglingWT := filepath.Join(root, "dangling")
	if err := os.MkdirAll(danglingWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := gitdir.WriteSubmoduleGitFile(ctx, root, "dangling", []byte("gitdir: ../nonexistent-mod\n"), time.Second, fsio.SharedPerm{}); err != nil {
		t.Fatalf("WriteSubmoduleGitFile(dangling): %v", err)
	}
	dInsp, err := gitdir.InspectSubmoduleWorktreePath(ctx, root, "dangling")
	if err != nil {
		t.Fatalf("InspectSubmoduleWorktreePath(dangling): %v", err)
	}
	if !dInsp.GitFile || !dInsp.DanglingGitFile || dInsp.Populated {
		t.Fatalf("expected dangling gitfile, got %+v", dInsp)
	}
}

func TestSubmoduleRepoConfigForeignCheckMoveAndDepopulate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()

	mainDir := filepath.Join(base, "main")
	repo, err := gitdir.Init(ctx, mainDir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init(main): %v", err)
	}
	reg, ok := gitdir.RegistryOf(repo)
	if !ok || reg == nil {
		t.Fatal("expected *gitdir.Registry")
	}
	defer func() { _ = gitdir.Close(repo) }()

	linkedDir := filepath.Join(base, "linked")
	ident := object.Identity{
		Name:  "Tester",
		Email: "tester@example.invalid",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	rootCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("root\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, rootCommit); err != nil {
		t.Fatal(err)
	}
	_, linkedReg, err := reg.Add(ctx, gitdir.AddOptions{
		Path:      linkedDir,
		Commit:    rootCommit.ID(),
		WaitBound: time.Second,
	})
	if err != nil {
		t.Fatalf("Registry.Add(linked): %v", err)
	}

	modDir := filepath.Join(base, "shared-mod")
	bareOpts := gitdir.DefaultInitOptions()
	bareOpts.Bare = true
	modRepo, err := gitdir.Init(ctx, modDir, bareOpts)
	if err != nil {
		t.Fatalf("Init(shared-mod): %v", err)
	}
	if err := gitdir.Close(modRepo); err != nil {
		t.Fatalf("Close(modRepo): %v", err)
	}

	linkedSubWT := filepath.Join(linkedDir, "sub")
	if err := os.MkdirAll(linkedSubWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := gitdir.SetRepoCoreWorktree(ctx, modDir, linkedSubWT, false, time.Second, fsio.SharedPerm{}); err != nil {
		t.Fatalf("SetRepoCoreWorktree: %v", err)
	}
	gotWT, hasWT, err := gitdir.ReadRepoCoreWorktree(ctx, modDir)
	if err != nil || !hasWT || gotWT != linkedSubWT {
		t.Fatalf("ReadRepoCoreWorktree = (%q, %v, %v), want %q", gotWT, hasWT, err, linkedSubWT)
	}

	// From main worktree, modDir is foreign because core.worktree points into linkedDir.
	fRep, err := gitdir.CheckForeignSubmoduleRepo(ctx, reg, "", mainDir, "sub", modDir)
	if err != nil {
		t.Fatalf("CheckForeignSubmoduleRepo(main): %v", err)
	}
	if !fRep.Foreign || fRep.OwnerWorktreeID != linkedReg.ID {
		t.Fatalf("expected Foreign owned by %q, got %+v", linkedReg.ID, fRep)
	}

	// From linked worktree itself, modDir is NOT foreign.
	selfRep, err := gitdir.CheckForeignSubmoduleRepo(ctx, reg, linkedReg.ID, linkedDir, "sub", modDir)
	if err != nil {
		t.Fatalf("CheckForeignSubmoduleRepo(linked): %v", err)
	}
	if selfRep.Foreign {
		t.Fatalf("expected non-foreign for owning view, got %+v", selfRep)
	}

	// Unset core.worktree and test gitfile-based foreign detection.
	if err := gitdir.SetRepoCoreWorktree(ctx, modDir, "", true, time.Second, fsio.SharedPerm{}); err != nil {
		t.Fatalf("SetRepoCoreWorktree(unset): %v", err)
	}
	if _, hasAfter, err := gitdir.ReadRepoCoreWorktree(ctx, modDir); err != nil || hasAfter {
		t.Fatalf("expected core.worktree unset, got has=%v err=%v", hasAfter, err)
	}
	if err := gitdir.WriteSubmoduleGitFile(ctx, linkedDir, "sub", []byte("gitdir: "+filepath.ToSlash(modDir)+"\n"), time.Second, fsio.SharedPerm{}); err != nil {
		t.Fatalf("WriteSubmoduleGitFile(linked): %v", err)
	}
	gfForeign, err := gitdir.CheckForeignSubmoduleRepo(ctx, reg, "", mainDir, "sub", modDir)
	if err != nil || !gfForeign.Foreign {
		t.Fatalf("expected gitfile-based foreign detection, got %+v err=%v", gfForeign, err)
	}

	// MissingLayoutConfigKeyError nil safety & config.ErrInvalidConfig classification.
	var nilMissing *gitdir.MissingLayoutConfigKeyError
	if nilMissing.Error() != "" || errors.Is(nilMissing, config.ErrInvalidConfig) {
		t.Fatal("nil MissingLayoutConfigKeyError must be safe")
	}
	mkErr := &gitdir.MissingLayoutConfigKeyError{Key: "test.key", Searched: []string{"/tmp/a"}}
	if !errors.Is(mkErr, config.ErrInvalidConfig) || mkErr.Error() == "" {
		t.Fatalf("expected MissingLayoutConfigKeyError to match config.ErrInvalidConfig, got %v", mkErr)
	}

	// MoveSubmoduleWorktree, FindDescendantGitEntries, and DepopulateSubmoduleWorktree.
	nestedGitFileDir := filepath.Join(linkedSubWT, "nested", "inner")
	if err := os.MkdirAll(nestedGitFileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedGitFileDir, ".git"), []byte("gitdir: ../../../missing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	desc, err := gitdir.FindDescendantGitEntries(ctx, linkedDir, "sub")
	if err != nil || len(desc) != 1 || desc[0].RelPath != "nested/inner" || !desc[0].DanglingGitFile {
		t.Fatalf("FindDescendantGitEntries = %+v, err=%v", desc, err)
	}

	if err := os.MkdirAll(filepath.Join(linkedDir, "moved"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := gitdir.MoveSubmoduleWorktree(ctx, linkedDir, "sub", "moved/sub"); err != nil {
		t.Fatalf("MoveSubmoduleWorktree: %v", err)
	}

	// Depopulate keeping empty dir (`deinit` mode).
	removedKeep, err := gitdir.DepopulateSubmoduleWorktree(ctx, linkedDir, "moved/sub", true, fsio.SharedPerm{})
	if err != nil || len(removedKeep) == 0 {
		t.Fatalf("DepopulateSubmoduleWorktree(keep=true) = %v, err=%v", removedKeep, err)
	}
	afterKeep, err := gitdir.InspectSubmoduleWorktreePath(ctx, linkedDir, "moved/sub")
	if err != nil || !afterKeep.Exists || !afterKeep.IsEmptyDir {
		t.Fatalf("expected empty dir after keep=true, got %+v err=%v", afterKeep, err)
	}

	// Depopulate removing dir and pruning empty parent `moved/` (`remove` mode).
	_, err = gitdir.DepopulateSubmoduleWorktree(ctx, linkedDir, "moved/sub", false, fsio.SharedPerm{})
	if err != nil {
		t.Fatalf("DepopulateSubmoduleWorktree(keep=false): %v", err)
	}
	if _, stErr := os.Stat(filepath.Join(linkedDir, "moved")); !os.IsNotExist(stErr) {
		t.Fatalf("expected empty parent 'moved' pruned, stat err=%v", stErr)
	}

	// PrecheckSubmodulePathConfig and EnableSubmodulePathConfig.
	commonDir := reg.Layout().CommonDir
	if err := gitdir.PrecheckSubmodulePathConfig(ctx, commonDir); err != nil {
		t.Fatalf("PrecheckSubmodulePathConfig(clean): %v", err)
	}
	if err := gitdir.EnableSubmodulePathConfig(ctx, commonDir, gitdir.ConfigWriteOptions{WaitBound: time.Second}); err != nil {
		t.Fatalf("EnableSubmodulePathConfig: %v", err)
	}
	if !reg.Layout().Format.SubmodulePathConfig || reg.Layout().Format.Version != 1 {
		t.Fatalf("expected live registry SubmodulePathConfig=true Version=1, got %+v", reg.Layout().Format)
	}

	// v0 repo with stray unknown extension fails PrecheckSubmodulePathConfig before write.
	badV0Dir := filepath.Join(base, "bad-v0")
	badRepo, err := gitdir.Init(ctx, badV0Dir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(badRepo) }()
	badCfgPath := filepath.Join(badV0Dir, ".git", "config")
	rawCfg, err := os.ReadFile(badCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badCfgPath, append(rawCfg, []byte("\n[extensions]\n\tstrayUnknown = true\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if pErr := gitdir.PrecheckSubmodulePathConfig(ctx, filepath.Join(badV0Dir, ".git")); !errors.Is(pErr, repository.ErrUnsupportedFormat) {
		t.Fatalf("expected ErrUnsupportedFormat on stray v0 extension, got %v", pErr)
	}
}

func TestCanonicalizeAndJoinSubmoduleHostPathProperty(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	aliasDir := filepath.Join(root, "alias")
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Fatal(err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		seg1 := rapid.StringMatching(`[a-z]{2,6}`).Draw(rt, "seg1")
		seg2 := rapid.StringMatching(`[a-z]{2,6}`).Draw(rt, "seg2")
		rel := seg1 + "/" + seg2

		jReal, err := gitdir.JoinSubmoduleHostPath(realDir, rel)
		if err != nil {
			rt.Fatalf("JoinSubmoduleHostPath(real, %q): %v", rel, err)
		}
		jAlias, err := gitdir.JoinSubmoduleHostPath(aliasDir, rel)
		if err != nil {
			rt.Fatalf("JoinSubmoduleHostPath(alias, %q): %v", rel, err)
		}
		// CanonicalizeSubmodulePath resolves existing symlinked ancestors even when trailing segments do not exist yet!
		if cReal, cAlias := gitdir.CanonicalizeSubmodulePath(jReal), gitdir.CanonicalizeSubmodulePath(jAlias); cReal != cAlias {
			rt.Fatalf("CanonicalizeSubmodulePath mismatch: %q vs %q", cReal, cAlias)
		}
		// Traversal segments in JoinSubmoduleHostPath are always rejected.
		if _, badErr := gitdir.JoinSubmoduleHostPath(realDir, seg1+"/../"+seg2); badErr == nil {
			rt.Fatalf("expected JoinSubmoduleHostPath to reject '..' segment")
		}
	})

	// RelocateSubmoduleGitDir rejects symlinked destination ancestors with OutsideRootError naming "submodule git directory".
	srcGitDir := filepath.Join(root, "in-place-sub-git")
	if err := os.MkdirAll(srcGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dstViaSym := filepath.Join(aliasDir, "modules", "sub1")
	err := gitdir.RelocateSubmoduleGitDir(context.Background(), srcGitDir, dstViaSym, fsio.SharedPerm{})
	if !errors.Is(err, filetree.ErrOutsideRoot) || !strings.Contains(err.Error(), "submodule git directory") {
		t.Fatalf("RelocateSubmoduleGitDir(symlinked ancestor) = %v, want OutsideRootError naming submodule git directory", err)
	}
}

func TestFromAndToPOSIXAbsPath(t *testing.T) {
	t.Parallel()

	if got := gitdir.FromPOSIXAbsPath(""); got != "" {
		t.Fatalf("FromPOSIXAbsPath(\"\") = %q, want empty", got)
	}

	root := realTempDir(t)
	hostPath := filepath.Join(root, "modules", "vendor", "sub")
	posixPath, err := gitdir.ToPOSIXAbsPath(hostPath)
	if err != nil {
		t.Fatalf("ToPOSIXAbsPath(%q): %v", hostPath, err)
	}
	if !strings.HasPrefix(posixPath, "/") {
		t.Fatalf("ToPOSIXAbsPath(%q) = %q, want leading '/'", hostPath, posixPath)
	}
	if got := gitdir.FromPOSIXAbsPath(posixPath); got != filepath.Clean(hostPath) {
		t.Fatalf("FromPOSIXAbsPath(%q) = %q, want %q", posixPath, got, filepath.Clean(hostPath))
	}

	if runtime.GOOS == "windows" {
		if got := gitdir.FromPOSIXAbsPath("/C:/Users/alice/repo/.git/modules/sub"); got != `C:\Users\alice\repo\.git\modules\sub` {
			t.Fatalf("FromPOSIXAbsPath(Windows drive) = %q", got)
		}
		if got := gitdir.FromPOSIXAbsPath("/c:/"); got != `c:\` {
			t.Fatalf("FromPOSIXAbsPath(Windows drive root) = %q", got)
		}
	} else {
		if got := gitdir.FromPOSIXAbsPath("/srv/repo/.git/modules/sub"); got != "/srv/repo/.git/modules/sub" {
			t.Fatalf("FromPOSIXAbsPath(Unix) = %q", got)
		}
		// Leading /C:/ is preserved literally on non-Windows platforms.
		if got := gitdir.FromPOSIXAbsPath("/C:/literal"); got != "/C:/literal" {
			t.Fatalf("FromPOSIXAbsPath(/C:/literal on Unix) = %q", got)
		}
	}
}
