package stores_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestInitConeSparseCheckoutValidationStandaloneAndStagedPopulate(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-sparse-init",
	)

	ctx := context.Background()

	// 1. Nil context panics; invalid options/paths and cancelled context fail cleanly.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context")
			}
		}()
		_ = cfgstores.InitConeSparseCheckout(nil, "/a", "/a", cfgfile.EditOptions{}) //nolint:staticcheck // intentional nil-context test
	}()

	if err := cfgstores.InitConeSparseCheckout(ctx, "/a", "/a", cfgfile.EditOptions{WaitBound: -time.Second}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("negative WaitBound = %v, want config.ErrInvalidConfig", err)
	}
	if err := cfgstores.InitConeSparseCheckout(ctx, "/a", "/a", cfgfile.EditOptions{LockfilePID: true, PID: 0}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("non-positive PID with LockfilePID = %v, want config.ErrInvalidConfig", err)
	}
	if err := cfgstores.InitConeSparseCheckout(ctx, "", "/a", cfgfile.EditOptions{}); !errors.Is(err, gitdir.ErrInvalidWorktreeInput) {
		t.Fatalf("empty commonDir = %v, want gitdir.ErrInvalidWorktreeInput", err)
	}
	if err := cfgstores.InitConeSparseCheckout(ctx, "/a", "nul\x00path", cfgfile.EditOptions{}); !errors.Is(err, gitdir.ErrInvalidWorktreeInput) {
		t.Fatalf("NUL worktreeGitDir = %v, want gitdir.ErrInvalidWorktreeInput", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := cfgstores.InitConeSparseCheckout(canceledCtx, "/a", "/a", cfgfile.EditOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled InitConeSparseCheckout = %v, want context.Canceled", err)
	}

	// 2. Staged PopulateInit + InitConeSparseCheckout + initial sparse checkout + reopen!
	tmp := t.TempDir()
	cloneTarget := filepath.Join(tmp, "sparse-clone")
	separateGitDir := filepath.Join(tmp, "separate.git")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.SeparateGitDir = separateGitDir

	repo, commitID, err := gitdir.PopulateInit(ctx, cloneTarget, initOpts, func(ctx context.Context, staged gitdir.StagedRepository) (object.ID, error) {
		// Initialize cone sparse checkout inside the staged destination BEFORE initial checkout!
		if err := cfgstores.InitConeSparseCheckout(ctx, staged.StagedGitDir, staged.StagedGitDir, cfgfile.EditOptions{
			WaitBound:   time.Second,
			LockfilePID: true,
			PID:         12345,
		}); err != nil {
			return object.ID{}, err
		}

		// Create commit with root file `README.md` (matched by `/*\n!/*/\n`) and
		// subdirectory file `sub/deep.txt` (excluded by `!/*/\n`).
		bRoot, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("root readme\n"))
		if err != nil {
			return object.ID{}, err
		}
		bSub, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("nested file\n"))
		if err != nil {
			return object.ID{}, err
		}
		subEnt, err := object.NewEntry("deep.txt", object.ModeRegular, bSub)
		if err != nil {
			return object.ID{}, err
		}
		subTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{subEnt})
		if err != nil {
			return object.ID{}, err
		}
		e1, err := object.NewEntry("README.md", object.ModeRegular, bRoot)
		if err != nil {
			return object.ID{}, err
		}
		e2, err := object.NewEntry("sub", object.ModeDir, subTree)
		if err != nil {
			return object.ID{}, err
		}
		rootTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{e1, e2})
		if err != nil {
			return object.ID{}, err
		}
		ident := object.Identity{Name: "Test", Email: "t@example.com", When: object.RecordedTime{Seconds: 1700000000}}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      rootTree,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent("init\n"),
		})
		if err != nil {
			return object.ID{}, err
		}
		if err := staged.Repository.Objects().Persist(ctx, cm); err != nil {
			return object.ID{}, err
		}
		stagedReg, ok := gitdir.RegistryOf(staged.Repository)
		if !ok || stagedReg == nil {
			return object.ID{}, errors.New("staged repository missing Registry")
		}
		mainWT, err := stagedReg.MainWorktree(ctx)
		if err != nil {
			return object.ID{}, err
		}
		// Perform initial sparse checkout while HEAD is still unborn, then set refs/heads/master!
		rawPatterns, err := os.ReadFile(filepath.Join(staged.StagedGitDir, "info", "sparse-checkout"))
		if err != nil {
			return object.ID{}, err
		}
		patList := wildmatch.ParsePathPatterns(rawPatterns, wildmatch.DefaultPathPatternOptions())
		chkOpts := worktree.DefaultCheckoutOptions()
		chkOpts.TargetTree = rootTree
		chkOpts.Sparse = worktree.SparseMatcherFunc(func(_ context.Context, path string) (bool, error) {
			return patList.MatchSparsePath(path, false), nil
		})
		if _, err := mainWT.Checkout(ctx, chkOpts); err != nil {
			return object.ID{}, err
		}
		if _, err := staged.Repository.References().Update(worktree.WithOwnUpdate(ctx, mainWT), reference.Batch{
			Updates: []reference.Update{
				{
					Name: reference.MustNewName("refs/heads/master"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(cm.ID()),
				},
			},
		}); err != nil {
			return object.ID{}, err
		}
		return cm.ID(), nil
	})
	if err != nil {
		t.Fatalf("PopulateInit with InitConeSparseCheckout: %v", err)
	}
	_ = commitID
	if err := gitdir.Close(repo); err != nil {
		t.Fatal(err)
	}

	// Reopen published repository and verify:
	// - common `config` has `extensions.worktreeConfig = true` and relocated `core.worktree` out of common config
	// - `config.worktree` has relocated `core.worktree`, `core.sparseCheckout = true`, `core.sparseCheckoutCone = true`
	// - `info/sparse-checkout` has exact `"/*\n!/*/\n"`
	// - worktree checked out `README.md` and omitted `sub/deep.txt` (`SkipWorktree` set on `sub/deep.txt`).
	reopened, err := gitdir.Open(ctx, filepath.Join(cloneTarget, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("reopen sparse repo: %v", err)
	}
	defer func() { _ = gitdir.Close(reopened) }()

	layout, ok := gitdir.LayoutOf(reopened)
	if !ok || !layout.Format.WorktreeConfig {
		t.Fatalf("reopened layout WorktreeConfig = false: %+v", layout)
	}

	commonBytes, err := os.ReadFile(filepath.Join(separateGitDir, "config"))
	if err != nil {
		t.Fatal(err)
	}
	commonSrc, err := config.Parse(commonBytes, config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "config"})
	if err != nil {
		t.Fatal(err)
	}
	commonView, err := config.NewView(commonSrc)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasWorktreeInCommon, _, gErr := commonView.Get(config.MustNewKey("core", "", "worktree"), config.ValueSelector{}); gErr != nil || hasWorktreeInCommon {
		t.Fatalf("expected core.worktree to be relocated out of common config (err=%v): %s", gErr, commonBytes)
	}

	wtConfigBytes, err := os.ReadFile(filepath.Join(separateGitDir, "config.worktree"))
	if err != nil {
		t.Fatal(err)
	}
	wtSrc, err := config.Parse(wtConfigBytes, config.Origin{Scope: config.ScopeWorktree, Kind: config.OriginKindFile, Name: "config.worktree"})
	if err != nil {
		t.Fatal(err)
	}
	mergedView, err := config.NewView(commonSrc, wtSrc)
	if err != nil {
		t.Fatal(err)
	}
	scEntry, ok, _, gErr := mergedView.Get(config.MustNewKey("core", "", "sparseCheckout"), config.ValueSelector{})
	if gErr != nil || !ok {
		t.Fatalf("missing core.sparseCheckout in config.worktree: %v", gErr)
	}
	if b, bErr := scEntry.Bool(); bErr != nil || !b {
		t.Fatalf("core.sparseCheckout = (%v, %v), want true", b, bErr)
	}
	sccEntry, ok, _, gErr := mergedView.Get(config.MustNewKey("core", "", "sparseCheckoutCone"), config.ValueSelector{})
	if gErr != nil || !ok {
		t.Fatalf("missing core.sparseCheckoutCone in config.worktree: %v", gErr)
	}
	if b, bErr := sccEntry.Bool(); bErr != nil || !b {
		t.Fatalf("core.sparseCheckoutCone = (%v, %v), want true", b, bErr)
	}

	gotPatterns, err := os.ReadFile(filepath.Join(separateGitDir, "info", "sparse-checkout"))
	if err != nil {
		t.Fatal(err)
	}
	if cfgstores.ConeSparsePatterns != "/*\n!/*/\n" || string(gotPatterns) != cfgstores.ConeSparsePatterns {
		t.Fatalf("info/sparse-checkout = %q, want %q", gotPatterns, cfgstores.ConeSparsePatterns)
	}

	if _, err := os.Stat(filepath.Join(cloneTarget, "README.md")); err != nil {
		t.Fatalf("expected README.md in sparse worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cloneTarget, "sub", "deep.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected sub/deep.txt to be excluded by cone sparse checkout, got %v", err)
	}

	// 3. Concurrent InitConeSparseCheckout on a bare repository (`core.bare = true`
	// relocated under lock) succeeds idempotently with zero config.ErrConflict!
	bareDir := filepath.Join(tmp, "conc-bare.git")
	bareInit := gitdir.DefaultInitOptions()
	bareInit.Bare = true
	bareRepo, err := gitdir.Init(ctx, bareDir, bareInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(bareRepo)

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if cErr := cfgstores.InitConeSparseCheckout(ctx, bareDir, bareDir, cfgfile.EditOptions{
				WaitBound: 5 * time.Second,
			}); cErr != nil {
				errCh <- cErr
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatalf("concurrent InitConeSparseCheckout failed: %v", cErr)
	}

	// 4. Symlinked `<worktreeGitDir>/info` is refused without writing outside `<worktreeGitDir>`,
	// and lock contention across all steps returns `*cfgfile.LockHeldError` (`cfgfile.ErrLockHeld`)
	// without cross-matching `reference.ErrLockHeld`!
	symGitDir := filepath.Join(tmp, "sym-gitdir")
	outsideInfo := filepath.Join(tmp, "outside-info")
	if err := os.MkdirAll(symGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideInfo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symGitDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideInfo, filepath.Join(symGitDir, "info")); err != nil {
		t.Fatal(err)
	}
	if err := cfgstores.InitConeSparseCheckout(ctx, symGitDir, symGitDir, cfgfile.EditOptions{WaitBound: time.Second}); !errors.Is(err, gitdir.ErrStorageFailure) {
		t.Fatalf("symlinked info InitConeSparseCheckout = %v, want gitdir.ErrStorageFailure", err)
	}
	if _, stErr := os.Lstat(filepath.Join(outsideInfo, "sparse-checkout")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("symlinked info escaped to outside directory: %v", stErr)
	}

	lockTestDir := filepath.Join(tmp, "lock-test.git")
	lockRepo, err := gitdir.Init(ctx, lockTestDir, bareInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(lockRepo)
	for _, lockRel := range []string{"config.lock", "config.worktree.lock", filepath.Join("info", "sparse-checkout.lock")} {
		lp := filepath.Join(lockTestDir, lockRel)
		if err := os.MkdirAll(filepath.Dir(lp), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lp, []byte("held"), 0o644); err != nil {
			t.Fatal(err)
		}
		lErr := cfgstores.InitConeSparseCheckout(ctx, lockTestDir, lockTestDir, cfgfile.EditOptions{WaitBound: 0})
		_ = os.Remove(lp)
		if !errors.Is(lErr, cfgfile.ErrLockHeld) || errors.Is(lErr, reference.ErrLockHeld) {
			t.Fatalf("lock contention on %s = %v, want cfgfile.ErrLockHeld without reference.ErrLockHeld", lockRel, lErr)
		}
	}
}

func TestInitConeSparseCheckoutIdempotentRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		dir := filepath.Join(t.TempDir(), rapid.StringMatching(`repo-[a-z0-9]{4}`).Draw(rt, "dir"))
		bare := rapid.Bool().Draw(rt, "bare")
		repeats := rapid.IntRange(1, 3).Draw(rt, "repeats")

		opts := gitdir.DefaultInitOptions()
		opts.Bare = bare
		repo, err := gitdir.Init(ctx, dir, opts)
		if err != nil {
			rt.Fatal(err)
		}
		layout, _ := gitdir.LayoutOf(repo)
		_ = gitdir.Close(repo)

		for range repeats {
			if err := cfgstores.InitConeSparseCheckout(ctx, layout.CommonDir, layout.GitDir, cfgfile.EditOptions{
				WaitBound: time.Second,
			}); err != nil {
				rt.Fatalf("InitConeSparseCheckout failed: %v", err)
			}
		}

		reopened, err := gitdir.Open(ctx, layout.GitDir, gitdir.DefaultOpenOptions())
		if err != nil {
			rt.Fatalf("reopen after %d InitConeSparseCheckout calls (bare=%v): %v", repeats, bare, err)
		}
		reLayout, _ := gitdir.LayoutOf(reopened)
		_ = gitdir.Close(reopened)
		if reLayout.Bare != bare || !reLayout.Format.WorktreeConfig {
			rt.Fatalf("unexpected reopened layout: bare=%v (want %v) worktreeConfig=%v",
				reLayout.Bare, bare, reLayout.Format.WorktreeConfig)
		}
	})
}

func TestProposeConeSparseCheckoutEdits(t *testing.T) {
	t.Parallel()
	localOps, wtOps := cfgstores.ProposeConeSparseCheckoutEdits()
	if len(localOps) != 2 || localOps[1].Key.String() != "extensions.worktreeconfig" || localOps[1].Value != "true" ||
		len(wtOps) != 2 || wtOps[0].Key.String() != "core.sparsecheckout" || wtOps[1].Key.String() != "core.sparsecheckoutcone" {
		t.Fatalf("ProposeConeSparseCheckoutEdits() = (%+v, %+v)", localOps, wtOps)
	}
}
