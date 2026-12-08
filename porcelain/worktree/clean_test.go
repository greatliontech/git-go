package worktree_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCleanIgnoreModesDirectoriesNestedRepoAndCallback(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-clean-select",
		"REQ-porcelain-clean-directories",
		"REQ-porcelain-clean-force",
		"REQ-porcelain-clean-filter",
		"REQ-porcelain-clean-compose",
		"REQ-porcelain-clean-guarantee",
		"REQ-porcelain-readonly",
	)

	rig := newWTRig(t)
	rig.seedMainAt(t, map[string]string{
		"tracked.txt": "keep\n",
		".gitignore":  "*.log\nbuild/\n",
	}, "c1\n", 1700000100)
	tgt := rig.target(t)

	rig.writeFile(t, "untracked.txt", "u\n")
	rig.writeFile(t, "debug.log", "ignored\n")
	rig.writeFile(t, "keep.tmp", "excluded\n")
	rig.writeFile(t, "untracked-dir/file.txt", "in-dir\n")
	rig.writeFile(t, "nested-repo/.git/HEAD", "ref: refs/heads/main\n")
	rig.writeFile(t, "nested-repo/sub.txt", "sub\n")
	if err := rig.ws.MkdirAll(rig.ctx, "empty-dir"); err != nil {
		t.Fatal(err)
	}
	// Symlink `.git` inside an untracked dir is NOT a nested repository (`REQ-porcelain-clean-force`).
	if err := rig.ws.MkdirAll(rig.ctx, "symlink-git-dir"); err != nil {
		t.Fatal(err)
	}
	if err := rig.ws.PutSymlink(rig.ctx, "symlink-git-dir/.git", "../tracked.txt", false); err != nil {
		t.Fatal(err)
	}
	// Bare nested repository recognized via explicit NestedRepoResolver.
	rig.writeFile(t, "bare-nested/HEAD", "ref: refs/heads/main\n")

	igMatcher, err := gitignore.NewMatcher(rig.ctx, gitignore.Options{
		Tree: gitignore.WorkspaceTreeSource(rig.ws),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Incompatible options & RequireForce checks (`REQ-porcelain-clean-select`, `REQ-porcelain-clean-force`).
	if _, err := porcwt.Clean(rig.ctx, tgt, porcwt.CleanOptions{
		Force:          true,
		IncludeIgnored: true,
		OnlyIgnored:    true,
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Clean(IncludeIgnored+OnlyIgnored) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.Clean(rig.ctx, tgt, porcwt.DefaultCleanOptions()); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Clean(RequireForce without Force/DryRun/Callback) = %v, want ErrPreconditionFailed", err)
	}
	clCanceled, clCancel := context.WithCancel(rig.ctx)
	clCancel()
	if _, err := porcwt.Clean(clCanceled, tgt, porcwt.CleanOptions{
		RequireForce: true,
		GlobCompiler: pattern.GlobCompilerFunc(nil),
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Clean(canceled, RequireForce, nil GlobCompilerFunc) = %v, want ErrInvalidOptions", err)
	}

	// Without an explicit Ignore engine on options or Worktree, Clean does NOT
	// implicitly fabricate `.gitignore` rules (`Law 7`): `debug.log` is treated as
	// ordinary untracked!
	noIgDry, err := porcwt.Clean(rig.ctx, tgt, porcwt.CleanOptions{
		DryRun:          true,
		ExcludePatterns: []string{"*.tmp"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var noIgPaths []string
	for _, c := range noIgDry.Candidates {
		noIgPaths = append(noIgPaths, c.Path)
	}
	if !slices.Equal(noIgPaths, []string{"debug.log", "untracked.txt"}) {
		t.Fatalf("Clean without Ignore candidates = %v, want [debug.log untracked.txt]", noIgPaths)
	}

	// 2. DryRun with explicit Ignore and without Directories: selects `untracked.txt`, retains directories, `debug.log`, `keep.tmp` (`REQ-porcelain-readonly`, `REQ-porcelain-clean-directories`).
	dryRes, err := porcwt.Clean(rig.ctx, tgt, porcwt.CleanOptions{
		RequireForce:    true,
		DryRun:          true,
		Ignore:          igMatcher,
		ExcludePatterns: []string{"*.tmp"},
	})
	if err != nil || !dryRes.DryRun {
		t.Fatalf("Clean(DryRun) = (%+v, %v)", dryRes, err)
	}
	var candPaths []string
	for _, c := range dryRes.Candidates {
		candPaths = append(candPaths, c.Path)
	}
	if !slices.Equal(candPaths, []string{"untracked.txt"}) {
		t.Fatalf("DryRun candidates = %v, want [untracked.txt]", candPaths)
	}
	if !rig.fileExists(t, "untracked.txt") {
		t.Fatal("DryRun removed untracked.txt")
	}

	// 3. CandidateSelector validation: returning a non-candidate path fails with ErrInvalidOptions (`REQ-porcelain-clean-filter`).
	if _, err := porcwt.Clean(rig.ctx, tgt, porcwt.CleanOptions{
		RequireForce: true,
		Ignore:       igMatcher,
		SelectCandidates: porcwt.CandidateSelectorFunc(func(_ context.Context, _ []porcwt.CleanCandidate) ([]string, error) {
			return []string{"tracked.txt"}, nil
		}),
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Clean(invalid callback path) = %v, want ErrInvalidOptions", err)
	}

	// 4. OnlyIgnored (`-X`) with explicit ExcludePatterns (`-e *.tmp`) makes `keep.tmp` ignored and eligible (`REQ-porcelain-clean-select` note)!
	onlyIgRes, err := porcwt.Clean(rig.ctx, tgt, porcwt.CleanOptions{
		Force:           true,
		OnlyIgnored:     true,
		Ignore:          igMatcher,
		ExcludePatterns: []string{"*.tmp"},
	})
	if err != nil {
		t.Fatalf("Clean(OnlyIgnored) = %v", err)
	}
	if !slices.Contains(onlyIgRes.RemovedPaths, "debug.log") || !slices.Contains(onlyIgRes.RemovedPaths, "keep.tmp") {
		t.Fatalf("Clean(OnlyIgnored) RemovedPaths = %v, want debug.log and keep.tmp", onlyIgRes.RemovedPaths)
	}
	if !rig.fileExists(t, "untracked.txt") {
		t.Fatal("OnlyIgnored should not remove non-ignored untracked.txt")
	}

	// 5. Directories=true with Force=true (but ForceSubmodules=false) removes `untracked.txt`, `untracked-dir`, `empty-dir`, and `symlink-git-dir` while retaining `nested-repo` and `bare-nested` (`REQ-porcelain-clean-force`).
	nestedResolver := worktree.NestedRepoResolverFunc(func(ctx context.Context, ws worktree.Workspace, relDir string) (object.ID, bool, error) {
		if relDir == "bare-nested" {
			return object.ID{}, true, nil
		}
		ent, lErr := ws.Lstat(ctx, relDir+"/.git")
		if lErr != nil {
			return object.ID{}, false, nil
		}
		return object.ID{}, ent.Kind == worktree.KindRegular || ent.Kind == worktree.KindDirectory, nil
	})
	dirRes, err := porcwt.Clean(rig.ctx, tgt, porcwt.CleanOptions{
		Force:              true,
		Directories:        true,
		Ignore:             igMatcher,
		NestedRepoResolver: nestedResolver,
	})
	if err != nil {
		t.Fatalf("Clean(Force+Directories) = %v", err)
	}
	if rig.fileExists(t, "untracked.txt") || rig.fileExists(t, "untracked-dir") || rig.fileExists(t, "empty-dir") || rig.fileExists(t, "symlink-git-dir") {
		t.Fatalf("Clean(Force+Directories) left untracked entries; Removed=%v", dirRes.RemovedPaths)
	}
	if !rig.fileExists(t, "nested-repo/sub.txt") || !slices.Contains(dirRes.RetainedPaths, "nested-repo") || !rig.fileExists(t, "bare-nested/HEAD") || !slices.Contains(dirRes.RetainedPaths, "bare-nested") {
		t.Fatalf("Clean without ForceSubmodules must retain nested-repo and bare-nested: %+v", dirRes)
	}

	// 6. ForceSubmodules=true (`-ff`) removes `nested-repo` and `bare-nested` as well!
	ffRes, err := porcwt.Clean(rig.ctx, tgt, porcwt.CleanOptions{
		Force:              true,
		ForceSubmodules:    true,
		Directories:        true,
		Ignore:             igMatcher,
		NestedRepoResolver: nestedResolver,
	})
	if err != nil || rig.fileExists(t, "nested-repo") || rig.fileExists(t, "bare-nested") {
		t.Fatalf("Clean(ForceSubmodules) = (%+v, %v)", ffRes, err)
	}

	// 7. ForWorkspace and ForStores(...).WithWorkspace(ws) support DryRun: true with Workspace + index.Reader + WithIgnore
	//    without any *worktree.Worktree or mutating stores, reject DryRun: false, and enforce Workspace format agreement!
	rig.writeFile(t, "ro-untracked.txt", "u\n")
	rig.writeFile(t, "ro-ignored.log", "ig\n")
	snapIdx, err := rig.wt.Index(rig.ctx)
	if err != nil {
		t.Fatal(err)
	}
	roCleanTgt, err := porcwt.ForWorkspace(rig.ws, index.NewReader(snapIdx))
	if err != nil {
		t.Fatal(err)
	}
	roCleanTgt = roCleanTgt.WithIgnore(igMatcher)
	roDry, err := porcwt.Clean(rig.ctx, roCleanTgt, porcwt.CleanOptions{
		DryRun: true,
	})
	if err != nil || !roDry.DryRun || len(roDry.Candidates) != 1 || roDry.Candidates[0].Path != "ro-untracked.txt" {
		t.Fatalf("Clean(ForWorkspace DryRun=true) = (%+v, %v)", roDry, err)
	}
	if _, err := porcwt.Clean(rig.ctx, roCleanTgt, porcwt.CleanOptions{
		Force: true,
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("Clean(ForWorkspace DryRun=false) = %v, want ErrInvalidOptions", err)
	}

	storesCleanTgt, err := porcwt.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	storesCleanTgt = storesCleanTgt.WithIndex(index.NewReader(snapIdx)).WithWorkspace(rig.ws).WithIgnore(igMatcher)
	stDry, err := porcwt.Clean(rig.ctx, storesCleanTgt, porcwt.CleanOptions{
		DryRun: true,
	})
	if err != nil || !stDry.DryRun || len(stDry.Candidates) != 1 || stDry.Candidates[0].Path != "ro-untracked.txt" {
		t.Fatalf("Clean(ForStores.WithWorkspace DryRun=true) = (%+v, %v)", stDry, err)
	}

	objs256, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	ws256, err := worktree.NewTreeWorkspace(object.SHA256, nil, objs256)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.Clean(rig.ctx, storesCleanTgt.WithWorkspace(ws256), porcwt.CleanOptions{
		DryRun: true,
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Clean(SHA1 ForStores + SHA256 WithWorkspace) = %v, want ErrFormatMismatch", err)
	}

	// ForWorktree(wt).WithIgnore(customIgnore) and WithIgnore(nil) override wt.Ignore() without shadowing!
	wtWithBaseIgnore, err := worktree.OpenWithOptions(rig.objs, rig.refs, rig.ws, rig.idxStore, worktree.Options{
		Ignore: worktree.IgnoreFunc(func(_ context.Context, path string, _ bool) (bool, error) {
			return path == "base-ignored.tmp", nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	rig.writeFile(t, "base-ignored.tmp", "1\n")
	rig.writeFile(t, "custom-ignored.tmp", "2\n")
	wtIgnTgt, err := porcwt.ForWorktree(wtWithBaseIgnore)
	if err != nil {
		t.Fatal(err)
	}
	customIgnTgt := wtIgnTgt.WithIgnore(worktree.IgnoreFunc(func(_ context.Context, path string, _ bool) (bool, error) {
		return path == "custom-ignored.tmp", nil
	}))
	onlyCustomRes, err := porcwt.Clean(rig.ctx, customIgnTgt, porcwt.CleanOptions{
		DryRun:      true,
		OnlyIgnored: true,
	})
	if err != nil || len(onlyCustomRes.Candidates) != 1 || onlyCustomRes.Candidates[0].Path != "custom-ignored.tmp" {
		t.Fatalf("Clean(WithIgnore override, OnlyIgnored) = (%+v, %v), want [custom-ignored.tmp]", onlyCustomRes.Candidates, err)
	}
	clearedIgnRes, err := porcwt.Clean(rig.ctx, wtIgnTgt.WithIgnore(nil), porcwt.CleanOptions{
		DryRun:      true,
		OnlyIgnored: true,
	})
	if err != nil || len(clearedIgnRes.Candidates) != 0 {
		t.Fatalf("Clean(WithIgnore(nil), OnlyIgnored) = (%+v, %v), want empty", clearedIgnRes.Candidates, err)
	}
}

func TestCleanDryRunReadonlyProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-porcelain-readonly", "REQ-porcelain-clean-compose")

	rapid.Check(t, func(rt *rapid.T) {
		rig := newWTRig(t)
		rig.seedMainAt(t, map[string]string{"tracked.txt": "keep\n"}, "c1\n", 1700000100)
		tgt := rig.target(t)

		numFiles := rapid.IntRange(0, 5).Draw(rt, "numFiles")
		var created []string
		for i := range numFiles {
			name := rapid.SampledFrom([]string{"u1.txt", "u2.log", "d/x.txt", "d/e/y.txt", "z.tmp"}).Draw(rt, "f")
			_ = i
			rig.writeFile(t, name, "untracked\n")
			if !slices.Contains(created, name) {
				created = append(created, name)
			}
		}
		dirs := rapid.Bool().Draw(rt, "dirs")
		incIg := rapid.Bool().Draw(rt, "incIg")
		onlyIg := !incIg && rapid.Bool().Draw(rt, "onlyIg")

		res, err := porcwt.Clean(rig.ctx, tgt, porcwt.CleanOptions{
			DryRun:         true,
			Directories:    dirs,
			IncludeIgnored: incIg,
			OnlyIgnored:    onlyIg,
		})
		if err != nil {
			rt.Fatalf("Clean(DryRun) failed: %v", err)
		}
		if len(res.RemovedPaths) != 0 {
			rt.Fatalf("DryRun reported RemovedPaths=%v", res.RemovedPaths)
		}
		for _, p := range created {
			if !rig.fileExists(t, p) {
				rt.Fatalf("DryRun mutated workspace by removing %q", p)
			}
		}
	})
}
