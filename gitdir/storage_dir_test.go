package gitdir_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestResolveStorageDirAndStandaloneSubdirResolver(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-layout",
		"REQ-lfs-boundary",
		"REQ-lfs-directory-confinement",
		"REQ-lfs-transfer-indirect-url",
		"REQ-lfs-transfer-standalone-file",
		"REQ-lfs-transfer-standalone-file-policy",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	var nilResolver gitdir.StorageRootResolverFunc
	if root, orig, err := nilResolver.ResolveStorageRoot(ctx, nil, "/repo/.git"); err != nil || root != "" || orig.Kind != "" {
		t.Fatalf("nil StorageRootResolverFunc = (%q, %+v, %v)", root, orig, err)
	}
	if _, err := gitdir.ResolveStorageDir(canceledCtx, gitdir.Layout{}, "lfs", nil); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("ResolveStorageDir(empty CommonDir, canceledCtx) = %v, want ErrInvalidRepositoryInput", err)
	}
	if _, err := gitdir.ResolveStorageDir(canceledCtx, gitdir.Layout{CommonDir: "/repo/.git"}, "../escape", nil); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("ResolveStorageDir(escaping subdir, canceledCtx) = %v, want ErrInvalidRepositoryInput", err)
	}

	bareDir := filepath.Join(realTempDir(t), "remote-bare.git")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Bare = true
	repo, err := gitdir.Init(ctx, bareDir, initOpts)
	if err != nil {
		t.Fatalf("gitdir.Init: %v", err)
	}
	_ = gitdir.Close(repo)

	canonBareDir, err := filepath.EvalSymlinks(bareDir)
	if err != nil {
		t.Fatal(err)
	}

	defDir, err := gitdir.ResolveStorageDir(ctx, gitdir.Layout{CommonDir: bareDir}, "lfs", nil)
	if err != nil || defDir != filepath.Join(canonBareDir, "lfs") {
		t.Fatalf("ResolveStorageDir(default) = (%q, %v)", defDir, err)
	}

	customBase := t.TempDir()
	canonCustomBase, err := filepath.EvalSymlinks(customBase)
	if err != nil {
		t.Fatal(err)
	}
	customRoot := filepath.Join(canonCustomBase, "custom-lfs-root")
	gotCustom, err := gitdir.ResolveStorageDir(
		ctx,
		gitdir.Layout{CommonDir: bareDir},
		"lfs",
		gitdir.StorageRootResolverFunc(func(_ context.Context, _ filetree.Reader, _ string) (string, urlpolicy.Origin, error) {
			return customRoot, urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: filepath.Join(bareDir, "config")}, nil
		}),
	)
	if err != nil || gotCustom != customRoot {
		t.Fatalf("ResolveStorageDir(custom) = (%q, %v), want %q", gotCustom, err, customRoot)
	}

	sentinelTrust := errors.New("untrusted repo")
	untrusted := gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
		Subdir: "lfs",
		Trust:  func(context.Context, gitdir.Candidate) error { return sentinelTrust },
	})
	if _, _, err := untrusted.ResolveStandaloneDir(ctx, bareDir, bareDir, false, nil); !errors.Is(err, sentinelTrust) {
		t.Fatalf("ResolveStandaloneDir(Trust refusal) = %v, want sentinelTrust", err)
	}

	escapedDir := filepath.Join(canonCustomBase, "escaped-lfs")
	escapeResolver := gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
		Subdir: "lfs",
		StorageRootResolver: gitdir.StorageRootResolverFunc(func(context.Context, filetree.Reader, string) (string, urlpolicy.Origin, error) {
			return escapedDir, urlpolicy.Origin{}, nil
		}),
	})
	if _, _, err := escapeResolver.ResolveStandaloneDir(ctx, bareDir, bareDir, false, nil); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("ResolveStandaloneDir(escaping root with nil URLPolicy) = %v, want ErrURLRefused", err)
	}

	relResolver := gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
		Subdir:      "lfs",
		StartingDir: filepath.Dir(bareDir),
	})
	dir, found, err := relResolver.ResolveStandaloneDir(ctx, "remote-bare", "remote-bare", false, nil)
	if err != nil || !found || dir != filepath.Join(canonBareDir, "lfs") {
		t.Fatalf("ResolveStandaloneDir(StartingDir + .git suffix) = (%q, %v, %v)", dir, found, err)
	}
	if _, foundMissing, mErr := relResolver.ResolveStandaloneDir(ctx, "nonexistent", "nonexistent", false, nil); mErr != nil || foundMissing {
		t.Fatalf("ResolveStandaloneDir(nonexistent) = (%v, %v), want (false, nil)", foundMissing, mErr)
	}

	// Symlink confinement checks (`REQ-lfs-directory-confinement`, `REQ-lfs-transfer-standalone-file-policy`):
	// 1. Symlinked `<CommonDir>/lfs -> outsideVictim` with default options is rejected with ErrOutsideRoot.
	outsideVictim := filepath.Join(canonCustomBase, "outside-victim")
	if err := os.MkdirAll(outsideVictim, 0o755); err != nil {
		t.Fatal(err)
	}
	lfsLinkPath := filepath.Join(bareDir, "lfs")
	if err := os.Symlink(outsideVictim, lfsLinkPath); err == nil {
		defer func() { _ = os.Remove(lfsLinkPath) }()
		if _, err := gitdir.ResolveStorageDir(ctx, gitdir.Layout{CommonDir: bareDir}, "lfs", nil); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("ResolveStorageDir(symlinked <CommonDir>/lfs) = %v, want ErrOutsideRoot", err)
		}
		defSubResolver := gitdir.NewStandaloneSubdirResolver(gitdir.DefaultStandaloneSubdirOptions("lfs"))
		if _, _, err := defSubResolver.ResolveStandaloneDir(ctx, bareDir, bareDir, false, urlpolicy.AllowAll()); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("ResolveStandaloneDir(symlinked <CommonDir>/lfs) = %v, want ErrOutsideRoot", err)
		}

		// 2. Override `<CommonDir>/sub/link -> outsideVictim` via StorageRootResolver must NOT bypass URLPolicy!
		subLinkParent := filepath.Join(bareDir, "sub")
		if err := os.MkdirAll(subLinkParent, 0o755); err != nil {
			t.Fatal(err)
		}
		subLink := filepath.Join(subLinkParent, "link")
		if err := os.Symlink(outsideVictim, subLink); err != nil {
			t.Fatal(err)
		}
		symOverrideResolver := gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
			Subdir: "lfs",
			StorageRootResolver: gitdir.StorageRootResolverFunc(func(_ context.Context, _ filetree.Reader, common string) (string, urlpolicy.Origin, error) {
				return filepath.Join(common, "sub", "link"), urlpolicy.Origin{}, nil
			}),
		})
		if _, _, err := symOverrideResolver.ResolveStandaloneDir(ctx, bareDir, bareDir, false, nil); !errors.Is(err, urlpolicy.ErrURLRefused) {
			t.Fatalf("ResolveStandaloneDir(symlink override inside CommonDir -> outsideVictim with nil URLPolicy) = %v, want ErrURLRefused", err)
		}
	}
}

func TestResolveStandaloneDirPreTrustErrorsTrailingSepAndGitFileCandidate(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-trust-order",
		"REQ-repository-directory-ownership",
		"REQ-lfs-transfer-standalone-file-policy",
	)

	ctx := context.Background()
	root := t.TempDir()

	// 1. Trailing path separator on localPath resolves `<prefix>.git` bare repository cleanly.
	bareDir := filepath.Join(root, "trailing-bare.git")
	bareInit := gitdir.DefaultInitOptions()
	bareInit.Bare = true
	bareRepo, err := gitdir.Init(ctx, bareDir, bareInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(bareRepo)
	canonBareDir := fsio.CanonicalizeBestEffort(bareDir)

	sepResolver := gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
		Subdir:      "lfs",
		StartingDir: root,
	})
	for _, probe := range []string{"trailing-bare/", "trailing-bare\\", bareDir + "/"} {
		dir, found, rErr := sepResolver.ResolveStandaloneDir(ctx, probe, probe, false, nil)
		if rErr != nil || !found || dir != filepath.Join(canonBareDir, "lfs") {
			t.Fatalf("ResolveStandaloneDir(%q) = (%q, %v, %v), want (%q, true, nil)", probe, dir, found, rErr, filepath.Join(canonBareDir, "lfs"))
		}
	}

	// 2. Trust runs BEFORE `<CommonDir>/config` is read: an untrusted repo with syntax-invalid config
	// fails with the Trust error, while a trusted repo fails closed with config.ErrInvalidConfig!
	badCfgRepoDir := filepath.Join(root, "bad-config.git")
	badCfgRepo, err := gitdir.Init(ctx, badCfgRepoDir, bareInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(badCfgRepo)
	if err := os.WriteFile(filepath.Join(badCfgRepoDir, "config"), []byte("[broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sentinelUntrusted := errors.New("refused before config parse")
	preTrustResolver := gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
		Subdir: "lfs",
		Trust:  func(context.Context, gitdir.Candidate) error { return sentinelUntrusted },
	})
	if _, found, err := preTrustResolver.ResolveStandaloneDir(ctx, badCfgRepoDir, badCfgRepoDir, false, nil); found || !errors.Is(err, sentinelUntrusted) {
		t.Fatalf("ResolveStandaloneDir(untrusted + broken config) = (%v, %v), want (false, sentinelUntrusted)", found, err)
	}

	trustedResolver := gitdir.NewStandaloneSubdirResolver(gitdir.DefaultStandaloneSubdirOptions("lfs"))
	if _, found, err := trustedResolver.ResolveStandaloneDir(ctx, badCfgRepoDir, badCfgRepoDir, false, nil); found || !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveStandaloneDir(trusted + broken config) = (%v, %v), want (false, config.ErrInvalidConfig)", found, err)
	}

	// 3. Unknown repository extension, corrupt `.git` file, and corrupt `commondir` all fail closed instead of returning found=false, err=nil!
	unkExtDir := filepath.Join(root, "unk-ext.git")
	unkRepo, err := gitdir.Init(ctx, unkExtDir, bareInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(unkRepo)
	if err := os.WriteFile(filepath.Join(unkExtDir, "config"), []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tnoSuchExt = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, found, err := trustedResolver.ResolveStandaloneDir(ctx, unkExtDir, unkExtDir, false, nil); found || !errors.Is(err, gitdir.ErrUnknownExtension) {
		t.Fatalf("ResolveStandaloneDir(unknown extension) = (%v, %v), want (false, ErrUnknownExtension)", found, err)
	}

	corruptGitFileWT := filepath.Join(root, "corrupt-gitfile-wt")
	if err := os.MkdirAll(corruptGitFileWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptGitFileWT, ".git"), []byte("not-a-valid-gitdir-pointer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, found, err := trustedResolver.ResolveStandaloneDir(ctx, corruptGitFileWT, corruptGitFileWT, false, nil); found || !errors.Is(err, gitdir.ErrCorrupt) {
		t.Fatalf("ResolveStandaloneDir(corrupt .git file) = (%v, %v), want (false, ErrCorrupt)", found, err)
	}

	corruptCommonDir := filepath.Join(root, "corrupt-commondir.git")
	ccRepo, err := gitdir.Init(ctx, corruptCommonDir, bareInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(ccRepo)
	if err := os.WriteFile(filepath.Join(corruptCommonDir, "commondir"), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, found, err := trustedResolver.ResolveStandaloneDir(ctx, corruptCommonDir, corruptCommonDir, false, nil); found || !errors.Is(err, gitdir.ErrCorrupt) {
		t.Fatalf("ResolveStandaloneDir(empty commondir) = (%v, %v), want (false, ErrCorrupt)", found, err)
	}

	// 4. Mid-probe context cancellation propagates context.Canceled rather than masking as not-found.
	probeCtx, cancelProbe := context.WithCancel(ctx)
	cancelInTrust := gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
		Subdir: "lfs",
		Trust: func(c context.Context, _ gitdir.Candidate) error {
			cancelProbe()
			return c.Err()
		},
	})
	if _, found, err := cancelInTrust.ResolveStandaloneDir(probeCtx, bareDir, bareDir, false, nil); found || !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveStandaloneDir(mid-probe cancel) = (%v, %v), want (false, context.Canceled)", found, err)
	}

	// 5. Linked worktree (`.git` location file) populates Candidate.GitFile, CommonDir, WorktreeRoot, and StartingDir for Trust.
	mainDir := filepath.Join(root, "main-wt")
	mainInit := gitdir.DefaultInitOptions()
	mainInit.InitialBranch = reference.MustNewName("refs/heads/main")
	mainRepo, err := gitdir.Init(ctx, mainDir, mainInit)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("x\n"))
	_ = mainRepo.Objects().Persist(ctx, b)
	e, _ := object.NewEntry("x.txt", object.ModeRegular, b)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e})
	_ = mainRepo.Objects().Persist(ctx, tr)
	sig := object.Identity{Name: "T", Email: "t@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	cm, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr, Author: sig, Committer: sig, Message: object.NewStringContent("c\n"),
	})
	_ = mainRepo.Objects().Persist(ctx, cm)
	_ = reference.Apply(ctx, mainRepo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		New:  reference.SetDirect(cm.ID()),
	})
	reg, ok := gitdir.RegistryOf(mainRepo)
	if !ok {
		t.Fatal("missing Registry on mainRepo")
	}
	linkedWTPath := filepath.Join(root, "linked-wt")
	_, addRes, err := reg.Add(ctx, gitdir.AddOptions{
		Path:   linkedWTPath,
		ID:     "linked1",
		Commit: cm.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(mainRepo)

	startDir := filepath.Join(root, "caller-cwd")
	if err := os.MkdirAll(startDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var gotCand gitdir.Candidate
	inspectResolver := gitdir.NewStandaloneSubdirResolver(gitdir.StandaloneSubdirOptions{
		Subdir:      "lfs",
		StartingDir: startDir,
		Trust: func(_ context.Context, cand gitdir.Candidate) error {
			gotCand = cand
			return nil
		},
	})
	canonLinkedWT := fsio.CanonicalizeBestEffort(linkedWTPath)
	canonMainCommon := fsio.CanonicalizeBestEffort(filepath.Join(mainDir, ".git"))
	canonStartDir := fsio.CanonicalizeBestEffort(startDir)

	resolvedLFS, found, err := inspectResolver.ResolveStandaloneDir(ctx, "file://"+linkedWTPath, linkedWTPath, true, nil)
	if err != nil || !found || resolvedLFS != filepath.Join(canonMainCommon, "lfs") {
		t.Fatalf("ResolveStandaloneDir(linked worktree) = (%q, %v, %v), want %q", resolvedLFS, found, err, filepath.Join(canonMainCommon, "lfs"))
	}
	if gotCand.GitFile != filepath.Join(canonLinkedWT, ".git") ||
		gotCand.CommonDir != canonMainCommon ||
		gotCand.GitDir != fsio.CanonicalizeBestEffort(addRes.GitDir) ||
		gotCand.WorktreeRoot != canonLinkedWT ||
		gotCand.StartingDir != canonStartDir ||
		gotCand.IsBare {
		t.Fatalf("Trust Candidate for linked worktree = %+v", gotCand)
	}

	// 6. Candidate precedence parity (`<path>/.git` beats `<path>.git`) and symlinked `<worktree>/.git` WorktreeRoot population.
	dualWorktree := filepath.Join(root, "dual")
	dualWTInit := gitdir.DefaultInitOptions()
	dualRepoWT, err := gitdir.Init(ctx, dualWorktree, dualWTInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(dualRepoWT)
	dualBare, err := gitdir.Init(ctx, dualWorktree+".git", bareInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(dualBare)

	gotCand = gitdir.Candidate{}
	dualLFS, dualFound, err := inspectResolver.ResolveStandaloneDir(ctx, dualWorktree, dualWorktree, false, nil)
	if err != nil || !dualFound {
		t.Fatalf("ResolveStandaloneDir(dual) = (%q, %v, %v)", dualLFS, dualFound, err)
	}
	canonDualWTGit := fsio.CanonicalizeBestEffort(filepath.Join(dualWorktree, ".git"))
	if dualLFS != filepath.Join(canonDualWTGit, "lfs") {
		t.Fatalf("ResolveStandaloneDir(dual) selected %q, want %q (<path>/.git ahead of <path>.git)", dualLFS, filepath.Join(canonDualWTGit, "lfs"))
	}

	extAdminDir := filepath.Join(root, "external-admin-dir")
	extRepo, err := gitdir.Init(ctx, extAdminDir, bareInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(extRepo)
	symlinkWT := filepath.Join(root, "symlink-wt")
	if err := os.MkdirAll(symlinkWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if sErr := os.Symlink(extAdminDir, filepath.Join(symlinkWT, ".git")); sErr == nil {
		gotCand = gitdir.Candidate{}
		_, symFound, symErr := inspectResolver.ResolveStandaloneDir(ctx, symlinkWT, symlinkWT, false, nil)
		if symErr != nil || !symFound {
			t.Fatalf("ResolveStandaloneDir(symlink .git) = (%v, %v)", symFound, symErr)
		}
		canonSymWT := fsio.CanonicalizeBestEffort(symlinkWT)
		if gotCand.WorktreeRoot != canonSymWT || gotCand.IsBare {
			t.Fatalf("symlinked .git Candidate = %+v, want WorktreeRoot=%q IsBare=false", gotCand, canonSymWT)
		}
	}
}
