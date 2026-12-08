package gitdir

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/stores/reference/reftable"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseRefBackendAndDefaults(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-migrate-inputs",
		"REQ-repository-directory-migrate-refused",
	)

	if b, ok := ParseRefBackend("files"); !ok || b != RefBackendFiles {
		t.Fatalf("ParseRefBackend(files) = (%v, %v), want (RefBackendFiles, true)", b, ok)
	}
	if b, ok := ParseRefBackend("reftable"); !ok || b != RefBackendReftable {
		t.Fatalf("ParseRefBackend(reftable) = (%v, %v), want (RefBackendReftable, true)", b, ok)
	}
	for _, bad := range []string{"", "FILES", "Reftable", "files://alt", "reftable://alt", "packed", "sqlite"} {
		if b, ok := ParseRefBackend(bad); ok || b.Valid() {
			t.Fatalf("ParseRefBackend(%q) = (%v, %v), want (_, false) with !Valid()", bad, b, ok)
		}
	}

	def := DefaultMigrateRefFormatOptions()
	if def.LockTimeout != time.Second || def.DropHistory || def.DryRun {
		t.Fatalf("DefaultMigrateRefFormatOptions() = %+v, want LockTimeout=1s, DropHistory=false, DryRun=false", def)
	}
}

func seedMigratedTestRepo(
	t testing.TB,
	format object.Format,
	backend RefBackend,
	payloadDir string,
) (repo *repository.Repository, commitA, commitB object.ID) {
	t.Helper()
	ctx := context.Background()
	root := filepath.Join(realTempDir(t), "repo.git")

	var allowExternal urlpolicy.Policy
	var treeSup TreeSupplier
	initOpts := DefaultInitOptions()
	initOpts.Bare = true
	initOpts.Format = format
	initOpts.RefBackend = backend
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	if payloadDir != "" {
		allowExternal = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
		treeSup = OSTreeSupplier(fsio.SharedPerm{})
		initOpts.RefStoragePayload = opt.Of(payloadDir)
		initOpts.RefStorageOrigin = urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Key: "extensions.refStorage"}
		initOpts.Open.URLPolicy = allowExternal
		initOpts.Open.TreeSupplier = treeSup
	}

	repo, err := Init(ctx, root, initOpts)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = Close(repo) })

	treeObj, err := object.NewTree(ctx, format, nil)
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	sig := object.Identity{
		Name:  "Migration Tester",
		Email: "migrate@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	cObjA, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      treeObj,
		Author:    sig,
		Committer: sig,
		Message:   object.NewStringContent("commit A\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit(commitA): %v", err)
	}
	cObjB, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      treeObj,
		Parents:   []object.Commit{cObjA},
		Author:    sig,
		Committer: sig,
		Message:   object.NewStringContent("commit B\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit(commitB): %v", err)
	}
	if err := repo.Objects().Persist(ctx, treeObj, cObjA, cObjB); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	ls, ok := reference.UnwrapAs[reflog.BatchUpdater](repo.References())
	if !ok {
		t.Fatal("repo.References() missing reflog.BatchUpdater")
	}
	if _, err := ls.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: reference.MustNewName("refs/heads/main"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(cObjA.ID()),
				Log:  opt.Of(reflog.Input{Committer: sig, Message: "commit (initial): commit A"}),
			},
			{
				Name: reference.MustNewName("refs/tags/v1"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(cObjA.ID()),
			},
			{
				Name:    reference.MustNewName("ORIG_HEAD"),
				Old:     reference.ExpectNoRef(),
				New:     reference.SetDirect(cObjA.ID()),
				NoDeref: true,
			},
		},
	}); err != nil {
		t.Fatalf("UpdateWithLog initial: %v", err)
	}
	if _, err := ls.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: reference.MustNewName("HEAD"),
			Old:  reference.ExpectID(cObjA.ID()),
			New:  reference.SetDirect(cObjB.ID()),
			Log:  opt.Of(reflog.Input{Committer: sig, Message: "commit: commit B"}),
		}},
	}); err != nil {
		t.Fatalf("UpdateWithLog advance: %v", err)
	}
	return repo, cObjA.ID(), cObjB.ID()
}

func TestMigrateRefFormatPrecedenceAndRefusals(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-migrate-inputs",
		"REQ-repository-directory-migrate-refused",
		"REQ-repository-directory-migrate-outcomes",
	)

	// 1. Nil context panics.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context")
			}
		}()
		//nolint:staticcheck // Deliberate nil context check.
		_, _ = MigrateRefFormat(nil, nil, RefBackendReftable, MigrateRefFormatOptions{})
	}()

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	repo, _, _ := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
	layout, _ := LayoutOf(repo)

	// 2. Invalid target, negative LockTimeout, and nil repo beat cancelled ctx.
	for _, tc := range []struct {
		name   string
		r      *repository.Repository
		target RefBackend
		opts   MigrateRefFormatOptions
	}{
		{name: "unknown-target", r: repo, target: RefBackend(99), opts: MigrateRefFormatOptions{}},
		{name: "negative-timeout", r: repo, target: RefBackendReftable, opts: MigrateRefFormatOptions{LockTimeout: -time.Millisecond}},
		{name: "nil-repo", r: nil, target: RefBackendReftable, opts: MigrateRefFormatOptions{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := MigrateRefFormat(cancelledCtx, tc.r, tc.target, tc.opts)
			if !errors.Is(err, reference.ErrMigrationRefused) {
				t.Fatalf("MigrateRefFormat(%s) with cancelled ctx = %v, want ErrMigrationRefused", tc.name, err)
			}
		})
	}

	// 3. Cancelled context fails before inspecting storage.
	if _, err := MigrateRefFormat(cancelledCtx, repo, RefBackendReftable, DefaultMigrateRefFormatOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("MigrateRefFormat(cancelledCtx) = %v, want context.Canceled", err)
	}

	// 4. Non-gitdir repository fails with ErrMigrationRefused.
	memObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatalf("objmem.New: %v", err)
	}
	memRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatalf("refmem.New: %v", err)
	}
	memRepo, err := repository.New(memObjs, memRefs, repository.Options{})
	if err != nil {
		t.Fatalf("repository.New(mem): %v", err)
	}
	if _, err := MigrateRefFormat(context.Background(), memRepo, RefBackendReftable, DefaultMigrateRefFormatOptions()); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("MigrateRefFormat(memRepo) = %v, want ErrMigrationRefused", err)
	}

	// 5. Same backend refuses before staging any ref_migration.* directory.
	if _, err := MigrateRefFormat(context.Background(), repo, RefBackendFiles, DefaultMigrateRefFormatOptions()); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("MigrateRefFormat(same backend) = %v, want ErrMigrationRefused", err)
	}
	assertNoMigrationDirs(t, layout.GitDir)

	// 6. Linked worktree refuses before staging.
	wtRegDir := filepath.Join(layout.CommonDir, "worktrees", "wt1")
	if err := os.MkdirAll(wtRegDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtRegDir, "gitdir"), []byte(filepath.Join(t.TempDir(), ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateRefFormat(context.Background(), repo, RefBackendReftable, DefaultMigrateRefFormatOptions()); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("MigrateRefFormat(with linked worktree) = %v, want ErrMigrationRefused", err)
	}
	if err := os.RemoveAll(filepath.Join(layout.CommonDir, "worktrees")); err != nil {
		t.Fatal(err)
	}

	// 7. Malformed INI syntax in <commonDir>/config fails with config.ErrInvalidConfig before staging.
	cfgPath := filepath.Join(layout.CommonDir, "config")
	origCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[core\n\trepositoryformatversion = 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateRefFormat(context.Background(), repo, RefBackendReftable, DefaultMigrateRefFormatOptions()); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("MigrateRefFormat(bad INI) = %v, want config.ErrInvalidConfig", err)
	}
	assertNoMigrationDirs(t, layout.GitDir)

	// 8. Multi-valued core.repositoryformatversion fails with config.ErrConflict before staging.
	if err := os.WriteFile(cfgPath, []byte("[core]\n\trepositoryformatversion = 0\n\trepositoryformatversion = 0\n\tbare = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateRefFormat(context.Background(), repo, RefBackendReftable, DefaultMigrateRefFormatOptions()); !errors.Is(err, config.ErrConflict) {
		t.Fatalf("MigrateRefFormat(duplicate repositoryformatversion) = %v, want config.ErrConflict", err)
	}
	assertNoMigrationDirs(t, layout.GitDir)

	// 9. Unknown extension ignored in v0 fails with repository.ErrUnsupportedFormat when target upgrades to v1.
	if err := os.WriteFile(cfgPath, []byte("[core]\n\trepositoryformatversion = 0\n\tbare = true\n[extensions]\n\tfutureUnknownExt = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateRefFormat(context.Background(), repo, RefBackendReftable, DefaultMigrateRefFormatOptions()); !errors.Is(err, repository.ErrUnsupportedFormat) {
		t.Fatalf("MigrateRefFormat(v0->v1 unknown ext) = %v, want repository.ErrUnsupportedFormat", err)
	}
	assertNoMigrationDirs(t, layout.GitDir)
	if err := os.WriteFile(cfgPath, origCfg, 0o644); err != nil {
		t.Fatal(err)
	}

	// 10. reftable://. (dot payload) refuses migration to files://. with ErrUnsupportedFormat.
	dotRoot := filepath.Join(realTempDir(t), "dot-payload.git")
	dotInit := DefaultInitOptions()
	dotInit.Bare = true
	dotInit.RefBackend = RefBackendReftable
	dotInit.RefStoragePayload = opt.Of(".")
	dotInit.RefStorageOrigin = urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Key: "extensions.refStorage"}
	dotInit.Open.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
	dotInit.Open.TreeSupplier = OSTreeSupplier(fsio.SharedPerm{})
	dotRepo, err := Init(context.Background(), dotRoot, dotInit)
	if err != nil {
		t.Fatalf("Init(reftable://.): %v", err)
	}
	defer func() { _ = Close(dotRepo) }()
	if _, err := MigrateRefFormat(context.Background(), dotRepo, RefBackendFiles, DefaultMigrateRefFormatOptions()); !errors.Is(err, repository.ErrUnsupportedFormat) {
		t.Fatalf("MigrateRefFormat(reftable://. -> files) = %v, want repository.ErrUnsupportedFormat", err)
	}
}

func assertNoMigrationDirs(t testing.TB, gitDir string) {
	t.Helper()
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", gitDir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "ref_migration.") {
			t.Fatalf("unexpected staging directory %q left in %s", e.Name(), gitDir)
		}
	}
}

func TestMigrateRefFormatDryRunBidirectionalAndDropHistory(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-migrate-dry-run",
		"REQ-repository-directory-migrate-switch",
		"REQ-repository-directory-migrate-live",
	)

	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		for _, withPayload := range []bool{false, true} {
			name := fmt.Sprintf("%s/payload=%v", format, withPayload)
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				var payloadDir string
				if withPayload {
					payloadDir = filepath.Join(realTempDir(t), "ext-refs")
				}
				repo, idA, idB := seedMigratedTestRepo(t, format, RefBackendFiles, payloadDir)
				layout, _ := LayoutOf(repo)
				cfgBefore, err := os.ReadFile(filepath.Join(layout.CommonDir, "config"))
				if err != nil {
					t.Fatal(err)
				}

				// Write an unrelated metadata file (FETCH_HEAD) to verify it is preserved.
				fetchHeadPath := filepath.Join(layout.GitDir, "FETCH_HEAD")
				if err := os.WriteFile(fetchHeadPath, []byte(idA.String()+"\t\tbranch 'main'\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				// 1. DryRun: stages ref_migration.<6chars> and leaves active store & config untouched.
				dryRes, err := MigrateRefFormat(ctx, repo, RefBackendReftable, MigrateRefFormatOptions{
					DryRun:      true,
					LockTimeout: time.Second,
				})
				if err != nil {
					t.Fatalf("MigrateRefFormat(DryRun): %v", err)
				}
				if dryRes.Migrated {
					t.Fatal("DryRun reported Migrated=true")
				}
				if !slices.Equal(dryRes.CompletedPhases, []string{"copy"}) {
					t.Fatalf("DryRun CompletedPhases = %v, want [copy]", dryRes.CompletedPhases)
				}
				if filepath.Dir(dryRes.StagingDir) != layout.GitDir {
					t.Fatalf("DryRun StagingDir parent = %q, want %q", filepath.Dir(dryRes.StagingDir), layout.GitDir)
				}
				base := filepath.Base(dryRes.StagingDir)
				suffix, ok := strings.CutPrefix(base, "ref_migration.")
				if !ok || len(suffix) != 6 {
					t.Fatalf("DryRun StagingDir basename = %q, want ref_migration.<6-chars>", base)
				}
				for i := 0; i < len(suffix); i++ {
					if !strings.ContainsRune(migrationRandomAlphabet, rune(suffix[i])) {
						t.Fatalf("DryRun StagingDir suffix %q contains non-alphanumeric char %q", suffix, suffix[i])
					}
				}
				cfgAfterDry, err := os.ReadFile(filepath.Join(layout.CommonDir, "config"))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(cfgBefore, cfgAfterDry) {
					t.Fatalf("DryRun modified config:\nbefore:\n%s\nafter:\n%s", cfgBefore, cfgAfterDry)
				}
				stagedStore, err := OpenReferences(ctx, dryRes.StagingDir, format, ReferenceOptions{
					Backend: RefBackendReftable,
				})
				if err != nil {
					t.Fatalf("OpenReferences(StagingDir): %v", err)
				}
				vMain, err := stagedStore.Lookup(ctx, reference.MustNewName("refs/heads/main"))
				if err != nil || vMain.TargetID() != idB {
					t.Fatalf("staged Lookup(refs/heads/main) = (%v, %v), want %s", vMain, err, idB)
				}
				_ = os.RemoveAll(dryRes.StagingDir)

				// 2. Live migration files -> reftable (retaining history).
				res1, err := MigrateRefFormat(ctx, repo, RefBackendReftable, DefaultMigrateRefFormatOptions())
				if err != nil {
					t.Fatalf("MigrateRefFormat(files->reftable): %v", err)
				}
				if !res1.Migrated || res1.StagingDir != "" {
					t.Fatalf("files->reftable result = %+v, want Migrated=true, StagingDir=\"\"", res1)
				}
				wantPhases := []string{"copy", "remove-old-store", "move-new-store", "update-config"}
				if !slices.Equal(res1.CompletedPhases, wantPhases) {
					t.Fatalf("CompletedPhases = %v, want %v", res1.CompletedPhases, wantPhases)
				}
				assertNoMigrationDirs(t, layout.GitDir)

				// Active repo handle is immediately live on reftable!
				newLayout, _ := LayoutOf(repo)
				if newLayout.Format.RefBackend != RefBackendReftable || newLayout.Format.Version != 1 {
					t.Fatalf("post-migrate Layout.Format = %+v, want RefBackendReftable, Version=1", newLayout.Format)
				}
				for _, refName := range []struct {
					name string
					id   object.ID
				}{
					{"refs/heads/main", idB},
					{"refs/tags/v1", idA},
					{"ORIG_HEAD", idA},
				} {
					got, lErr := repo.References().Lookup(ctx, reference.MustNewName(refName.name))
					if lErr != nil || got.TargetID() != refName.id {
						t.Fatalf("post-migrate Lookup(%s) = (%v, %v), want %s", refName.name, got, lErr, refName.id)
					}
				}
				lr, ok := reference.UnwrapAs[reflog.Reader](repo.References())
				if !ok {
					t.Fatal("missing reflog.Reader after migration")
				}
				hist, err := lr.History(ctx, reference.MustNewName("refs/heads/main"))
				if err != nil || len(hist) != 2 {
					t.Fatalf("post-migrate History(refs/heads/main) = (%d entries, %v), want 2", len(hist), err)
				}
				if _, err := os.Stat(fetchHeadPath); err != nil {
					t.Fatalf("FETCH_HEAD must remain untouched: %v", err)
				}

				// Mutate via live repo.References() after migration, then migrate back reftable -> files with DropHistory=true!
				if err := reference.Apply(ctx, repo.References(), reference.Update{
					Name: reference.MustNewName("refs/heads/post-mig"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(idA),
				}); err != nil {
					t.Fatalf("Apply on live migrated repo: %v", err)
				}

				res2, err := MigrateRefFormat(ctx, repo, RefBackendFiles, MigrateRefFormatOptions{
					DropHistory: true,
					LockTimeout: time.Second,
				})
				if err != nil {
					t.Fatalf("MigrateRefFormat(reftable->files, DropHistory): %v", err)
				}
				if !res2.Migrated || !slices.Equal(res2.CompletedPhases, wantPhases) {
					t.Fatalf("reftable->files result = %+v", res2)
				}
				backLayout, _ := LayoutOf(repo)
				wantVer := 0
				if format == object.SHA256 || withPayload {
					wantVer = 1
				}
				if backLayout.Format.RefBackend != RefBackendFiles || backLayout.Format.Version != wantVer {
					t.Fatalf("backLayout.Format = %+v, want RefBackendFiles, Version=%d", backLayout.Format, wantVer)
				}
				lc, _ := reference.UnwrapAs[reflog.Checker](repo.References())
				if has, hErr := lc.HasHistory(ctx, reference.MustNewName("refs/heads/main")); hErr != nil || has {
					t.Fatalf("HasHistory after DropHistory=true = (%v, %v), want (false, nil)", has, hErr)
				}
				gotPost, err := repo.References().Lookup(ctx, reference.MustNewName("refs/heads/post-mig"))
				if err != nil || gotPost.TargetID() != idA {
					t.Fatalf("Lookup(refs/heads/post-mig) = (%v, %v), want %s", gotPost, err, idA)
				}

				// Re-opening from disk via Open succeeds cleanly.
				openOpts := DefaultOpenOptions()
				if withPayload {
					openOpts.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
					openOpts.TreeSupplier = OSTreeSupplier(fsio.SharedPerm{})
				}
				reopened, err := Open(ctx, layout.GitDir, openOpts)
				if err != nil {
					t.Fatalf("reopen after round-trip migration: %v", err)
				}
				_ = Close(reopened)
			})
		}
	}
}

func TestMigrateRefFormatPostCopyFailureLockHeldOutcomeUnknownAndExclusion(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-migrate-guarantee",
		"REQ-repository-directory-migrate-exclusion",
		"REQ-repository-directory-migrate-outcomes",
	)

	ctx := context.Background()

	// 1. Failure after "copy" preserves StagingDir and CompletedPhases.
	t.Run("failure-after-remove-old-retains-staging", func(t *testing.T) {
		t.Parallel()
		repo, _, idB := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
		injected := errors.New("boom after remove-old")
		res, err := migrateRefFormat(ctx, repo, RefBackendReftable, DefaultMigrateRefFormatOptions(), migrateHooks{
			afterRemoveOld: func(string) error { return injected },
		})
		if !errors.Is(err, injected) {
			t.Fatalf("err = %v, want %v", err, injected)
		}
		if res.Migrated || res.StagingDir == "" {
			t.Fatalf("res = %+v, want Migrated=false and non-empty StagingDir", res)
		}
		if !slices.Equal(res.CompletedPhases, []string{"copy", "remove-old-store"}) {
			t.Fatalf("CompletedPhases = %v, want [copy remove-old-store]", res.CompletedPhases)
		}
		// Verify staged references in res.StagingDir are intact!
		staged, oErr := OpenReferences(ctx, res.StagingDir, object.SHA1, ReferenceOptions{
			Backend: RefBackendReftable,
		})
		if oErr != nil {
			t.Fatalf("OpenReferences(StagingDir): %v", oErr)
		}
		val, lErr := staged.Lookup(ctx, reference.MustNewName("refs/heads/main"))
		if lErr != nil || val.TargetID() != idB {
			t.Fatalf("staged Lookup(refs/heads/main) = (%v, %v), want %s", val, lErr, idB)
		}
	})

	// 2. Contended <commonDir>/config.lock fails with ErrLockHeld, leaving old store intact and StagingDir populated.
	t.Run("config-lock-held", func(t *testing.T) {
		t.Parallel()
		repo, _, idB := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
		layout, _ := LayoutOf(repo)
		cfgLock, err := lockfile.Acquire(ctx, filepath.Join(layout.CommonDir, "config"), lockfile.AcquireOptions{})
		if err != nil {
			t.Fatalf("Acquire(config.lock): %v", err)
		}
		defer func() { _ = cfgLock.Rollback() }()

		res, mErr := MigrateRefFormat(ctx, repo, RefBackendReftable, MigrateRefFormatOptions{LockTimeout: 0})
		if !errors.Is(mErr, reference.ErrLockHeld) || !errors.Is(mErr, lockfile.ErrLockHeld) {
			t.Fatalf("MigrateRefFormat(config locked) = %v, want ErrLockHeld", mErr)
		}
		if res.StagingDir == "" || !slices.Equal(res.CompletedPhases, []string{"copy"}) {
			t.Fatalf("res = %+v, want StagingDir set and CompletedPhases=[copy]", res)
		}
		val, lErr := repo.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
		if lErr != nil || val.TargetID() != idB {
			t.Fatalf("old store Lookup after config lock failure = (%v, %v), want %s", val, lErr, idB)
		}
	})

	// 3. Post-commit directory sync failure reports ErrOutcomeUnknown.
	t.Run("outcome-unknown-on-post-commit-sync-failure", func(t *testing.T) {
		t.Parallel()
		repo, _, _ := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
		layout, _ := LayoutOf(repo)
		failSync := false
		res, err := migrateRefFormat(ctx, repo, RefBackendReftable, DefaultMigrateRefFormatOptions(), migrateHooks{
			afterMoveNew: func(string) error {
				failSync = true
				return nil
			},
			syncDir: func(dir string) error {
				if failSync && filepath.Clean(dir) == filepath.Clean(layout.CommonDir) {
					return errors.New("simulated fsync EIO")
				}
				return nil
			},
		})
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("err = %v, want ErrOutcomeUnknown", err)
		}
		var outErr *OutcomeUnknownError
		if !errors.As(err, &outErr) || !slices.Contains(outErr.Uncertain, "update-config") {
			t.Fatalf("OutcomeUnknownError = %+v (res=%+v)", outErr, res)
		}
		// Once Phase 3 ("move-new-store") has moved staged entries out of stagingDir,
		// result.StagingDir MUST be cleared so Phase 4 failure never reports an emptied/deleted staging dir!
		if res.StagingDir != "" {
			t.Fatalf("res.StagingDir after move-new-store = %q, want empty", res.StagingDir)
		}
	})

	// 4. Shared coordination exclusion orders library batches across all handles!
	t.Run("shared-coordination-exclusion-across-handles", func(t *testing.T) {
		t.Parallel()
		repo, idA, _ := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
		layout, _ := LayoutOf(repo)

		secondHandle, err := OpenReferences(ctx, layout.CommonDir, object.SHA1, ReferenceOptions{
			Backend: RefBackendFiles,
		})
		if err != nil {
			t.Fatalf("OpenReferences(secondHandle): %v", err)
		}

		inCopy := make(chan struct{})
		releaseCopy := make(chan struct{})
		migDone := make(chan error, 1)
		go func() {
			_, mErr := migrateRefFormat(ctx, repo, RefBackendReftable, MigrateRefFormatOptions{
				LockTimeout: 5 * time.Second,
			}, migrateHooks{
				afterCopy: func(string) error {
					close(inCopy)
					<-releaseCopy
					return nil
				},
			})
			migDone <- mErr
		}()

		select {
		case <-inCopy:
		case mErr := <-migDone:
			t.Fatalf("migration exited before afterCopy: %v", mErr)
		}
		// Immediate batch on both repo.References() and secondHandle must fail with ErrLockHeld!
		_, uErr1 := repo.References().Update(ctx, reference.Batch{
			Updates: []reference.Update{{
				Name: reference.MustNewName("refs/heads/blocked1"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(idA),
			}},
			LockTimeout: opt.Of(time.Duration(0)),
		})
		if !errors.Is(uErr1, reference.ErrLockHeld) {
			close(releaseCopy)
			t.Fatalf("repo.References().Update(LockTimeout=0) during migration = %v, want ErrLockHeld", uErr1)
		}
		_, uErr2 := secondHandle.Update(ctx, reference.Batch{
			Updates: []reference.Update{{
				Name: reference.MustNewName("refs/heads/blocked2"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(idA),
			}},
			LockTimeout: opt.Of(time.Duration(0)),
		})
		if !errors.Is(uErr2, reference.ErrLockHeld) {
			close(releaseCopy)
			t.Fatalf("secondHandle.Update(LockTimeout=0) during migration = %v, want ErrLockHeld", uErr2)
		}

		// A contender with generous LockTimeout waits for migration to finish and applies onto the migrated reftable store!
		waitBound := 5 * time.Second
		contenderDone := make(chan error, 1)
		go func() {
			_, cErr := repo.References().Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: reference.MustNewName("refs/heads/after-wait"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(idA),
				}},
				LockTimeout: opt.Of(waitBound),
			})
			contenderDone <- cErr
		}()

		close(releaseCopy)
		if mErr := <-migDone; mErr != nil {
			t.Fatalf("migration failed: %v", mErr)
		}
		if cErr := <-contenderDone; cErr != nil {
			t.Fatalf("waiting contender failed: %v", cErr)
		}
		got, lErr := repo.References().Lookup(ctx, reference.MustNewName("refs/heads/after-wait"))
		if lErr != nil || got.TargetID() != idA {
			t.Fatalf("Lookup(refs/heads/after-wait) = (%v, %v), want %s", got, lErr, idA)
		}
	})
}

func TestMigrateRefFormatPreCoordPrecedenceMultiHandleSwapMemberFilterAndPayloadCollision(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-migrate-exclusion",
		"REQ-repository-directory-migrate-switch",
		"REQ-repository-directory-migrate-guarantee",
		"REQ-repository-directory-migrate-refused",
		"REQ-repository-directory-migrate-live",
		"REQ-reference-invalid-first",
		"REQ-repository-batch-invalid-first",
		"REQ-repository-ref-hook",
	)
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. Pre-lock invalid-first, PhasePreparing+PhaseAborted before coord lock, non-blocking switchMu
	//    contention during Phase 2, AND live swap of ALL pre-opened Repository/ReferenceStore/Registry handles!
	t.Run("pre-lock-precedence-and-multi-handle-live-swap", func(t *testing.T) {
		t.Parallel()
		repo, idA, idB := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
		layout, _ := LayoutOf(repo)
		refStore, _ := reference.UnwrapAs[*ReferenceStore](repo.RawReferences())

		// Open a SECOND Repository and SECOND standalone ReferenceStore BEFORE MigrateRefFormat runs!
		secondRepo, err := Open(ctx, layout.GitDir, DefaultOpenOptions())
		if err != nil {
			t.Fatalf("Open(secondRepo): %v", err)
		}
		t.Cleanup(func() { _ = Close(secondRepo) })
		secondReg, _ := RegistryOf(secondRepo)

		secondStore, err := OpenReferences(ctx, layout.CommonDir, object.SHA1, ReferenceOptions{
			Backend: RefBackendFiles,
		})
		if err != nil {
			t.Fatalf("OpenReferences(secondStore): %v", err)
		}

		inRemoveOld := make(chan struct{})
		releaseRemoveOld := make(chan struct{})
		migDone := make(chan error, 1)
		go func() {
			_, mErr := migrateRefFormat(ctx, repo, RefBackendReftable, MigrateRefFormatOptions{
				LockTimeout: 5 * time.Second,
			}, migrateHooks{
				afterRemoveOld: func(string) error {
					close(inRemoveOld)
					<-releaseRemoveOld
					return nil
				},
			})
			migDone <- mErr
		}()

		select {
		case <-inRemoveOld:
		case mErr := <-migDone:
			t.Fatalf("migration exited before afterRemoveOld: %v", mErr)
		}

		// At this exact point, MigrateRefFormat holds BOTH coord (exclusive) AND coord.switchMu.Lock()!
		// (a) Invalid-syntax batch on cancelled ctx returns ErrInvalidName immediately without blocking!
		badUpdate := reference.Update{
			Name: reference.RawName("refs/heads/bad\nname"),
			New:  reference.SetDirect(idA),
		}
		if _, err := refStore.Update(canceledCtx, reference.Batch{Updates: []reference.Update{badUpdate}}); !errors.Is(err, reference.ErrInvalidName) {
			close(releaseRemoveOld)
			t.Fatalf("refStore.Update(canceledCtx, invalidName) during migration = %v, want ErrInvalidName", err)
		}
		if _, err := repo.References().Update(canceledCtx, reference.Batch{Updates: []reference.Update{badUpdate}}); !errors.Is(err, reference.ErrInvalidName) {
			close(releaseRemoveOld)
			t.Fatalf("repo.References().Update(canceledCtx, invalidName) during migration = %v, want ErrInvalidName", err)
		}

		// (b) Valid batch with TransactionHook + LockTimeout=0 runs AuthorizeTransaction -> PhasePreparing -> PhaseAborted
		//     and returns ErrLockHeld immediately without blocking on switchMu!
		for label, targetUpdater := range map[string]reference.Updater{
			"refStore":        refStore,
			"repo.References": repo.References(),
		} {
			var authCalled bool
			var phases []reference.TransactionPhase
			hook := reference.WrapTransactionHook(
				txAuthStub(func(context.Context) error {
					authCalled = true
					return nil
				}),
				func(_ context.Context, ev reference.TransactionEvent) error {
					phases = append(phases, ev.Phase)
					return nil
				},
			)
			_, lErr := targetUpdater.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: reference.MustNewName("refs/heads/hooked"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(idA),
				}},
				LockTimeout: opt.Of(time.Duration(0)),
				Callback:    hook,
			})
			if !errors.Is(lErr, reference.ErrLockHeld) {
				close(releaseRemoveOld)
				t.Fatalf("%s: Update(LockTimeout=0) during Phase 2 = %v, want ErrLockHeld", label, lErr)
			}
			if !authCalled || !slices.Equal(phases, []reference.TransactionPhase{reference.PhasePreparing, reference.PhaseAborted}) {
				close(releaseRemoveOld)
				t.Fatalf("%s: authCalled=%v phases=%v, want true and [preparing aborted]", label, authCalled, phases)
			}
		}

		// (c) Launch a contender blocked in secondRepo.References().Update while migration finishes!
		waitBound := 5 * time.Second
		secondUpdateDone := make(chan error, 1)
		go func() {
			_, uErr := secondRepo.References().Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: reference.MustNewName("refs/heads/from-second-repo"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(idA),
				}},
				LockTimeout: opt.Of(waitBound),
			})
			secondUpdateDone <- uErr
		}()

		close(releaseRemoveOld)
		if mErr := <-migDone; mErr != nil {
			t.Fatalf("MigrateRefFormat failed: %v", mErr)
		}
		if uErr := <-secondUpdateDone; uErr != nil {
			t.Fatalf("secondRepo.References().Update after migration unblocked failed: %v", uErr)
		}

		// Verify secondRepo, secondStore, AND secondReg all switched live to Reftable!
		if secondStore.Backend() != RefBackendReftable {
			t.Fatalf("secondStore.Backend() = %v, want RefBackendReftable", secondStore.Backend())
		}
		if secondReg.Layout().Format.RefBackend != RefBackendReftable {
			t.Fatalf("secondReg.Layout().Format.RefBackend = %v, want RefBackendReftable", secondReg.Layout().Format.RefBackend)
		}
		headVal, err := secondRepo.References().Lookup(ctx, reference.MustNewName("HEAD"))
		if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/main" {
			t.Fatalf("secondRepo.References().Lookup(HEAD) = (%v, %v)", headVal, err)
		}
		mainVal, err := secondStore.Lookup(ctx, reference.MustNewName("refs/heads/main"))
		if err != nil || mainVal.TargetID() != idB {
			t.Fatalf("secondStore.Lookup(refs/heads/main) = (%v, %v), want %s", mainVal, err, idB)
		}
		secBranchVal, err := repo.References().Lookup(ctx, reference.MustNewName("refs/heads/from-second-repo"))
		if err != nil || secBranchVal.TargetID() != idA {
			t.Fatalf("repo.References().Lookup(from-second-repo) = (%v, %v), want %s", secBranchVal, err, idA)
		}
	})

	// 2. Path A: MemberFilter preserved during MigrateRefFormat leaves <gitDir>/unrelated_temp
	//    and <gitDir>/GITGUI_EDITMSG completely untouched across files <-> reftable!
	t.Run("member-filter-preserves-non-member-gitdir-files", func(t *testing.T) {
		t.Parallel()
		root := realTempDir(t)
		repoDir := filepath.Join(root, "like-git.git")
		initOpts := DefaultInitOptions()
		initOpts.Bare = true
		initOpts.Open.References.Files.MemberFilter = func(relPath string, isDir bool) bool {
			if relPath == "refs" || strings.HasPrefix(relPath, "refs/") {
				return true
			}
			if isDir {
				return false
			}
			switch relPath {
			case "HEAD", "ORIG_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "AUTO_MERGE":
				return true
			default:
				return false
			}
		}
		r, err := Init(ctx, repoDir, initOpts)
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		t.Cleanup(func() { _ = Close(r) })

		bObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("member-filter\n"))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Objects().Persist(ctx, bObj); err != nil {
			t.Fatal(err)
		}
		if err := reference.Apply(ctx, r.References(), reference.Update{
			Name: reference.MustNewName("refs/heads/main"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(bObj.ID()),
		}); err != nil {
			t.Fatal(err)
		}

		// Write non-member files at <gitDir>/GITGUI_EDITMSG (root-ref syntax!) and <gitDir>/unrelated_temp!
		gitGuiPath := filepath.Join(repoDir, "GITGUI_EDITMSG")
		unrelatedPath := filepath.Join(repoDir, "unrelated_temp")
		if err := os.WriteFile(gitGuiPath, []byte("not a valid oid or symref!\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(unrelatedPath, []byte("scratch bytes\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := MigrateRefFormat(ctx, r, RefBackendReftable, DefaultMigrateRefFormatOptions()); err != nil {
			t.Fatalf("MigrateRefFormat(files->reftable with GITGUI_EDITMSG & unrelated_temp): %v", err)
		}
		for _, p := range []string{gitGuiPath, unrelatedPath} {
			if _, sErr := os.Stat(p); sErr != nil {
				t.Fatalf("expected %s to remain untouched after files->reftable: %v", p, sErr)
			}
		}
		if _, lErr := r.RawReferences().Lookup(ctx, reference.MustNewName("GITGUI_EDITMSG")); !errors.Is(lErr, reference.ErrNotExist) {
			t.Fatalf("GITGUI_EDITMSG must not be imported into reftable: %v", lErr)
		}
		if _, err := MigrateRefFormat(ctx, r, RefBackendFiles, DefaultMigrateRefFormatOptions()); err != nil {
			t.Fatalf("MigrateRefFormat(reftable->files): %v", err)
		}
		for _, p := range []string{gitGuiPath, unrelatedPath} {
			if _, sErr := os.Stat(p); sErr != nil {
				t.Fatalf("expected %s to remain untouched after reftable->files: %v", p, sErr)
			}
		}
	})

	// 3. Path B: MemberFilter == nil migrates custom/branch (files -> reftable), removes custom/branch
	//    on disk (pruning empty custom/), and deleting custom/branch on reftable does NOT resurrect it on reftable -> files!
	t.Run("nil-member-filter-cleans-custom-non-refs-loose-ref", func(t *testing.T) {
		t.Parallel()
		repo, idA, _ := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
		layout, _ := LayoutOf(repo)
		customRef := reference.MustNewName("custom/branch")
		if err := reference.Apply(ctx, repo.References(), reference.Update{
			Name:    customRef,
			Old:     reference.ExpectNoRef(),
			New:     reference.SetDirect(idA),
			NoDeref: true,
		}); err != nil {
			t.Fatalf("Apply(custom/branch): %v", err)
		}

		if _, err := MigrateRefFormat(ctx, repo, RefBackendReftable, DefaultMigrateRefFormatOptions()); err != nil {
			t.Fatalf("files->reftable: %v", err)
		}
		if _, sErr := os.Stat(filepath.Join(layout.CommonDir, "custom")); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("expected <commonDir>/custom to be removed and pruned after files->reftable, got %v", sErr)
		}
		gotCustom, err := repo.References().Lookup(ctx, customRef)
		if err != nil || gotCustom.TargetID() != idA {
			t.Fatalf("Lookup(custom/branch) on reftable = (%v, %v), want %s", gotCustom, err, idA)
		}

		// Delete custom/branch on reftable, then migrate reftable -> files: custom/branch must stay deleted!
		if err := reference.Apply(ctx, repo.References(), reference.Update{
			Name:    customRef,
			Old:     reference.ExpectID(idA),
			New:     reference.Delete(),
			NoDeref: true,
		}); err != nil {
			t.Fatalf("delete custom/branch on reftable: %v", err)
		}
		if _, err := MigrateRefFormat(ctx, repo, RefBackendFiles, DefaultMigrateRefFormatOptions()); err != nil {
			t.Fatalf("reftable->files: %v", err)
		}
		if _, err := repo.References().Lookup(ctx, customRef); !errors.Is(err, reference.ErrNotExist) {
			t.Fatalf("Lookup(custom/branch) resurrected after reftable->files: %v", err)
		}
	})

	// 4. Canonical/resolved payload collision with CommonDir/GitDir (reftable:///abs/repo and reftable://../repo)
	//    is refused before staging any ref_migration.XXXXXX directory!
	for _, tc := range []struct {
		name       string
		makeURIArg func(repoDir string) string
	}{
		{
			name: "absolute-same-dir-payload",
			makeURIArg: func(repoDir string) string {
				return repoDir
			},
		},
		{
			name: "relative-parent-same-dir-payload",
			makeURIArg: func(repoDir string) string {
				return "../" + filepath.Base(repoDir)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := realTempDir(t)
			repoDir := filepath.Join(root, "collide.git")
			payload := tc.makeURIArg(repoDir)

			initOpts := DefaultInitOptions()
			initOpts.Bare = true
			initOpts.RefBackend = RefBackendReftable
			initOpts.RefStoragePayload = opt.Of(payload)
			initOpts.Open.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
			initOpts.Open.TreeSupplier = OSTreeSupplier(fsio.SharedPerm{})

			r, err := Init(ctx, repoDir, initOpts)
			if err != nil {
				t.Fatalf("Init(%s): %v", payload, err)
			}
			t.Cleanup(func() { _ = Close(r) })

			res, mErr := MigrateRefFormat(ctx, r, RefBackendFiles, DefaultMigrateRefFormatOptions())
			if !errors.Is(mErr, repository.ErrUnsupportedFormat) {
				t.Fatalf("MigrateRefFormat(%s -> files) = %v, want repository.ErrUnsupportedFormat", payload, mErr)
			}
			if res.StagingDir != "" || len(res.CompletedPhases) != 0 {
				t.Fatalf("expected zero phases and empty StagingDir on preflight refusal, got %+v", res)
			}
			entries, _ := os.ReadDir(repoDir)
			for _, ent := range entries {
				if strings.HasPrefix(ent.Name(), "ref_migration.") {
					t.Fatalf("leaked staging directory %q on preflight refusal", ent.Name())
				}
			}
		})
	}

	// 5. Removed linked-worktree handles kept alive in memory AND standalone ReferenceStore handles
	//    with a distinct StorageRoot on the same CommonDir do not break or get clobbered by MigrateRefFormat!
	t.Run("removed-linked-worktree-and-distinct-storageroot-left-untouched", func(t *testing.T) {
		t.Parallel()
		repo, idA, idB := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
		layout, _ := LayoutOf(repo)
		reg, _ := RegistryOf(repo)
		refStore, _ := reference.UnwrapAs[*ReferenceStore](repo.RawReferences())

		// Create a linked worktree registration & directory, inspect it via ListRegistrations and OpenWorktree/OpenReferences,
		// then remove the linked worktree before migrating while keeping wtStore1 & wtStore2 reachable!
		wtAdminDir := filepath.Join(layout.CommonDir, "worktrees", "wt1")
		wtWorkDir := filepath.Join(realTempDir(t), "wt1-work")
		if err := os.MkdirAll(wtAdminDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(wtWorkDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtAdminDir, "HEAD"), []byte("ref: refs/heads/wt1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtAdminDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtAdminDir, "gitdir"), []byte(filepath.Join(wtWorkDir, ".git")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtWorkDir, ".git"), []byte("gitdir: "+wtAdminDir+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		regs, err := reg.ListRegistrations(ctx)
		if err != nil || len(regs) == 0 || regs[0].IsMain {
			t.Fatalf("ListRegistrations(with wt1) = (%+v, %v), want linked wt1 registration", regs, err)
		}
		wtStore1, err := refStore.OpenWorktree(ctx, wtAdminDir, "wt1")
		if err != nil {
			t.Fatalf("OpenWorktree(wt1): %v", err)
		}
		wtStore2, err := OpenReferences(ctx, layout.CommonDir, object.SHA1, ReferenceOptions{
			WorktreeDir: wtAdminDir,
			WorktreeID:  "wt1",
			Backend:     RefBackendFiles,
		})
		if err != nil {
			t.Fatalf("OpenReferences(wt1): %v", err)
		}

		// Remove the linked worktree registration & worktree directory!
		if err := os.RemoveAll(filepath.Join(layout.CommonDir, "worktrees")); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(wtWorkDir); err != nil {
			t.Fatal(err)
		}

		// Also open a standalone ReferenceStore sharing CommonDir with an isolated StorageRoot!
		isolatedDir := filepath.Join(realTempDir(t), "isolated-refs")
		if err := os.MkdirAll(filepath.Join(isolatedDir, "refs", "heads"), 0o755); err != nil {
			t.Fatal(err)
		}
		isolatedStore, err := OpenReferences(ctx, layout.CommonDir, object.SHA1, ReferenceOptions{
			StorageRoot: isolatedDir,
			Backend:     RefBackendFiles,
		})
		if err != nil {
			t.Fatalf("OpenReferences(isolatedStore): %v", err)
		}
		if err := reference.Apply(ctx, isolatedStore, reference.Update{
			Name: reference.MustNewName("refs/heads/isolated"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(idA),
		}); err != nil {
			t.Fatalf("Apply(isolated): %v", err)
		}

		res, mErr := MigrateRefFormat(ctx, repo, RefBackendReftable, DefaultMigrateRefFormatOptions())
		if mErr != nil || !res.Migrated {
			t.Fatalf("MigrateRefFormat after removing linked worktree = (%+v, %v), want Migrated=true", res, mErr)
		}
		runtime.KeepAlive(wtStore1)
		runtime.KeepAlive(wtStore2)

		mainVal, err := repo.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
		if err != nil || mainVal.TargetID() != idB {
			t.Fatalf("repo.References().Lookup(main) = (%v, %v), want %s", mainVal, err, idB)
		}
		if isolatedStore.Backend() != RefBackendFiles {
			t.Fatalf("isolatedStore.Backend() = %v, want RefBackendFiles", isolatedStore.Backend())
		}
		isoVal, err := isolatedStore.Lookup(ctx, reference.MustNewName("refs/heads/isolated"))
		if err != nil || isoVal.TargetID() != idA {
			t.Fatalf("isolatedStore.Lookup(isolated) = (%v, %v), want %s", isoVal, err, idA)
		}
		runtime.KeepAlive(isolatedStore)
	})

	// 6. Unconstrained delete of a validator-rejected name lazily acquires coordination inside brokenProbe
	//    so contended calls during Phases 1-4 return ErrLockHeld immediately instead of blocking on switchMu!
	t.Run("unconstrained-invalid-name-delete-acquires-coord-lazily", func(t *testing.T) {
		t.Parallel()
		baseRepo, _, _ := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
		layout, _ := LayoutOf(baseRepo)
		_ = Close(baseRepo)

		noDotDotVal := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
			if strings.Contains(req.OriginalName.String(), "..") {
				return &reference.InvalidNameError{
					Name:   req.OriginalName.String(),
					Reason: "contains '..'",
				}
			}
			return nil
		})
		openOpts := DefaultOpenOptions()
		openOpts.References.Files.Validator = noDotDotVal
		valRepo, err := Open(ctx, layout.GitDir, openOpts)
		if err != nil {
			t.Fatalf("Open(valRepo): %v", err)
		}
		t.Cleanup(func() { _ = Close(valRepo) })
		valRefStore, _ := reference.UnwrapAs[*ReferenceStore](valRepo.References())

		inRemoveOld := make(chan struct{})
		releaseRemoveOld := make(chan struct{})
		migDone := make(chan error, 1)
		go func() {
			_, mErr := migrateRefFormat(ctx, valRepo, RefBackendReftable, MigrateRefFormatOptions{
				LockTimeout: 5 * time.Second,
			}, migrateHooks{
				afterRemoveOld: func(string) error {
					close(inRemoveOld)
					<-releaseRemoveOld
					return nil
				},
			})
			migDone <- mErr
		}()

		select {
		case <-inRemoveOld:
		case mErr := <-migDone:
			t.Fatalf("migration exited before afterRemoveOld: %v", mErr)
		}

		unconstrainedBadDel := reference.Update{
			Name: reference.RawName("refs/heads/bad..name"),
			Old:  reference.ExpectAny(),
			New:  reference.Delete(),
		}
		if _, err := valRepo.References().Update(ctx, reference.Batch{
			Updates:     []reference.Update{unconstrainedBadDel},
			LockTimeout: opt.Of(time.Duration(0)),
		}); !errors.Is(err, reference.ErrLockHeld) {
			close(releaseRemoveOld)
			t.Fatalf("valRepo.References().Update(unconstrained bad..name delete, LockTimeout=0) = %v, want ErrLockHeld", err)
		}
		if _, err := valRefStore.Update(ctx, reference.Batch{
			Updates:     []reference.Update{unconstrainedBadDel},
			LockTimeout: opt.Of(time.Duration(0)),
		}); !errors.Is(err, reference.ErrLockHeld) {
			close(releaseRemoveOld)
			t.Fatalf("valRefStore.Update(unconstrained bad..name delete, LockTimeout=0) = %v, want ErrLockHeld", err)
		}
		repoLogBU, _ := reference.UnwrapAs[reflog.BatchUpdater](valRepo.References())
		if _, err := repoLogBU.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name: reference.RawName("refs/heads/bad..name"),
				Old:  reference.ExpectAny(),
				New:  reference.Delete(),
			}},
			LockTimeout: opt.Of(time.Duration(0)),
		}); !errors.Is(err, reference.ErrLockHeld) {
			close(releaseRemoveOld)
			t.Fatalf("repoLogBU.UpdateWithLog(unconstrained bad..name delete, LockTimeout=0) = %v, want ErrLockHeld", err)
		}

		close(releaseRemoveOld)
		if mErr := <-migDone; mErr != nil {
			t.Fatalf("MigrateRefFormat failed: %v", mErr)
		}

		// Once uncontended, cancelled context with unconstrained bad..name delete still returns ErrInvalidName (REQ-reference-invalid-first)!
		if _, err := valRepo.References().Update(canceledCtx, reference.Batch{
			Updates: []reference.Update{unconstrainedBadDel},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("uncontended canceledCtx unconstrained bad..name delete = %v, want ErrInvalidName", err)
		}
	})
}

type txAuthStub func(context.Context) error

func (f txAuthStub) AuthorizeTransaction(ctx context.Context) error { return f(ctx) }
func (f txAuthStub) OnTransaction(context.Context, reference.TransactionEvent) error {
	return nil
}

func TestMigrateRefFormatRoundTripRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-migrate-switch",
		"REQ-repository-directory-migrate-live",
	)
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		dropHistory := rapid.Bool().Draw(rt, "dropHistory")
		branchCount := rapid.IntRange(1, 4).Draw(rt, "branchCount")

		repo, idA, idB := seedMigratedTestRepo(t, format, RefBackendFiles, "")
		wantDirect := map[string]object.ID{
			"refs/heads/main": idB,
			"refs/tags/v1":    idA,
			"ORIG_HEAD":       idA,
		}
		for i := range branchCount {
			bName := fmt.Sprintf("refs/heads/b%d", i)
			target := idA
			if rapid.Bool().Draw(rt, fmt.Sprintf("pickB_%d", i)) {
				target = idB
			}
			if err := reference.Apply(ctx, repo.References(), reference.Update{
				Name: reference.MustNewName(bName),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(target),
			}); err != nil {
				rt.Fatalf("Apply(%s): %v", bName, err)
			}
			wantDirect[bName] = target
		}

		if _, err := MigrateRefFormat(ctx, repo, RefBackendReftable, MigrateRefFormatOptions{
			DropHistory: dropHistory,
			LockTimeout: time.Second,
		}); err != nil {
			rt.Fatalf("files->reftable: %v", err)
		}
		if _, err := MigrateRefFormat(ctx, repo, RefBackendFiles, MigrateRefFormatOptions{
			DropHistory: dropHistory,
			LockTimeout: time.Second,
		}); err != nil {
			rt.Fatalf("reftable->files: %v", err)
		}

		for name, wantID := range wantDirect {
			got, err := repo.References().Lookup(ctx, reference.MustNewName(name))
			if err != nil || !got.IsDirect() || got.TargetID() != wantID {
				rt.Fatalf("Lookup(%s) after round-trip = (%v, %v), want %s", name, got, err, wantID)
			}
		}
		lc, _ := reference.UnwrapAs[reflog.Checker](repo.References())
		hasHist, err := lc.HasHistory(ctx, reference.MustNewName("refs/heads/main"))
		if err != nil {
			rt.Fatalf("HasHistory: %v", err)
		}
		if hasHist == dropHistory {
			rt.Fatalf("HasHistory(main) = %v with dropHistory=%v", hasHist, dropHistory)
		}
		_ = Close(repo)
	})
}

func TestMigrateLayoutRefFormatAndSplitBackendRepo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. MigrateLayoutRefFormat migrates a .git Layout directly (including packed-refs!) without opening a Repository or Registry!
	repo1, idA1, idB1 := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
	layout1, ok := LayoutOf(repo1)
	if !ok {
		t.Fatal("LayoutOf(repo1) = false")
	}
	if err := Close(repo1); err != nil {
		t.Fatal(err)
	}
	// Replace loose refs/tags/v1 with a packed-only entry in packed-refs so MigrateLayoutRefFormat MUST read packed-refs!
	packedTagBytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{{
		Name: reference.MustNewName("refs/tags/v1"),
		ID:   idA1,
	}}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout1.CommonDir, "packed-refs"), packedTagBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(layout1.CommonDir, "refs", "tags", "v1")); err != nil {
		t.Fatal(err)
	}

	res1, err := MigrateLayoutRefFormat(ctx, layout1, RefBackendReftable, DefaultMigrateRefFormatOptions())
	if err != nil || !res1.Migrated {
		t.Fatalf("MigrateLayoutRefFormat(files->reftable) = (%+v, %v), want Migrated=true", res1, err)
	}
	// Stale Layout with unset Format.RefBackend re-reads <CommonDir>/config under lock and refuses re-migration!
	staleLayout := Layout{GitDir: layout1.GitDir, CommonDir: layout1.CommonDir}
	if _, err := MigrateLayoutRefFormat(ctx, staleLayout, RefBackendReftable, DefaultMigrateRefFormatOptions()); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("MigrateLayoutRefFormat(stale Layout on already-migrated repo) = %v, want ErrMigrationRefused", err)
	}
	reopened1, err := Open(ctx, layout1.GitDir, DefaultOpenOptions())
	if err != nil {
		t.Fatalf("Open after MigrateLayoutRefFormat: %v", err)
	}
	gotHead1, err := reopened1.References().Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || !gotHead1.IsSymbolic() || gotHead1.Target().String() != "refs/heads/main" {
		t.Fatalf("HEAD after MigrateLayoutRefFormat = (%v, %v), want symbolic refs/heads/main", gotHead1, err)
	}
	gotMain1, err := reopened1.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || !gotMain1.IsDirect() || gotMain1.TargetID() != idB1 {
		t.Fatalf("refs/heads/main after MigrateLayoutRefFormat = (%v, %v), want %s", gotMain1, err, idB1)
	}
	gotTag1, err := reopened1.References().Lookup(ctx, reference.MustNewName("refs/tags/v1"))
	if err != nil || !gotTag1.IsDirect() || gotTag1.TargetID() != idA1 {
		t.Fatalf("refs/tags/v1 after MigrateLayoutRefFormat = (%v, %v), want %s", gotTag1, err, idA1)
	}
	_ = Close(reopened1)

	// 2. Split-backend repository (in-memory object store + gitdir.ReferenceStore, no gitdir.Registry) migrates cleanly via MigrateRefFormat!
	repo2, _, idB2 := seedMigratedTestRepo(t, object.SHA1, RefBackendFiles, "")
	layout2, _ := LayoutOf(repo2)
	_ = Close(repo2)

	refOpts := DefaultReferenceOptions()
	refOpts.Backend = RefBackendFiles
	splitRefs, err := OpenReferences(ctx, layout2.CommonDir, object.SHA1, refOpts)
	if err != nil {
		t.Fatalf("OpenReferences: %v", err)
	}
	splitObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatalf("objmem.New: %v", err)
	}
	splitRepo, err := repository.New(splitObjs, splitRefs, repository.DefaultOptions())
	if err != nil {
		t.Fatalf("repository.New(split): %v", err)
	}
	res2, err := MigrateRefFormat(ctx, splitRepo, RefBackendReftable, DefaultMigrateRefFormatOptions())
	if err != nil || !res2.Migrated || splitRefs.Backend() != RefBackendReftable {
		t.Fatalf("MigrateRefFormat(splitRepo) = (%+v, %v, backend=%v), want Migrated=true & reftable", res2, err, splitRefs.Backend())
	}
	gotSplitMain, err := splitRepo.RawReferences().Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || !gotSplitMain.IsDirect() || gotSplitMain.TargetID() != idB2 {
		t.Fatalf("splitRepo refs/heads/main after live swap = (%v, %v), want %s", gotSplitMain, err, idB2)
	}
	_ = splitRefs.Close()
}

func TestMigrateRefFormatClosesReplacedReftableStoresAndSkipsClosedCores(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repo, _, idB := seedMigratedTestRepo(t, object.SHA1, RefBackendReftable, "")
	defer func() { _ = Close(repo) }()
	layout, ok := LayoutOf(repo)
	if !ok {
		t.Fatal("LayoutOf returned false")
	}

	mainRS, ok := reference.UnwrapAs[*ReferenceStore](repo.RawReferences())
	if !ok || mainRS == nil {
		t.Fatal("expected *ReferenceStore on repo")
	}
	_, oldMainRT := mainRS.ReftableStores()
	if oldMainRT == nil {
		t.Fatal("expected *refreftable.Store on mainRS")
	}

	refOpts := DefaultReferenceOptions()
	refOpts.StorageRoot = layout.ReferenceStorageRoot()
	refOpts.Backend = RefBackendReftable

	extraStore, err := OpenReferences(ctx, layout.CommonDir, object.SHA1, refOpts)
	if err != nil {
		t.Fatalf("OpenReferences(extra): %v", err)
	}
	defer func() { _ = extraStore.Close() }()
	_, oldExtraRT := extraStore.ReftableStores()
	if oldExtraRT == nil {
		t.Fatal("expected *refreftable.Store on extraStore")
	}

	closedStore, err := OpenReferences(ctx, layout.CommonDir, object.SHA1, refOpts)
	if err != nil {
		t.Fatalf("OpenReferences(closed): %v", err)
	}

	// Handle opened with only the source backend's options populated (Files left zero)
	// must still initialize reffiles.DefaultOptions() (EnablePackedRefs=true) on migration
	// while preserving custom CoordinationLockTimeout from the source backend.
	rtSingleOpts := refreftable.DefaultOptions()
	rtSingleOpts.CoordinationLockTimeout = 4321 * time.Millisecond
	singleBackendStore, err := OpenReferences(ctx, layout.CommonDir, object.SHA1, ReferenceOptions{
		StorageRoot: layout.ReferenceStorageRoot(),
		Backend:     RefBackendReftable,
		Reftable:    rtSingleOpts,
	})
	if err != nil {
		t.Fatalf("OpenReferences(singleBackendStore): %v", err)
	}
	defer func() { _ = singleBackendStore.Close() }()

	// Prime caches on all three handles, then close closedStore before migrating.
	mainRef := reference.MustNewName("refs/heads/main")
	for _, st := range []*ReferenceStore{mainRS, extraStore, closedStore} {
		if val, lErr := st.Lookup(ctx, mainRef); lErr != nil || val.TargetID() != idB {
			t.Fatalf("prime Lookup = (%v, %v), want %s", val, lErr, idB)
		}
	}
	if err := closedStore.Close(); err != nil {
		t.Fatalf("closedStore.Close: %v", err)
	}

	rtDir := fsio.CanonicalizeBestEffort(filepath.Join(layout.ReferenceStorageRoot(), "reftable"))
	countOpenFDsInDir := func(dir string) int {
		if runtime.GOOS != "linux" {
			return -1
		}
		ents, rErr := os.ReadDir("/proc/self/fd")
		if rErr != nil {
			return -1
		}
		prefix := dir + string(filepath.Separator)
		n := 0
		for _, e := range ents {
			target, lErr := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
			if lErr != nil {
				continue
			}
			cleanTarget := strings.TrimSuffix(target, " (deleted)")
			if strings.HasPrefix(cleanTarget, prefix) {
				n++
			}
		}
		return n
	}
	if runtime.GOOS == "linux" {
		if got := countOpenFDsInDir(rtDir); got <= 0 {
			t.Fatalf("expected cached open .ref FDs under %s before migration, got %d", rtDir, got)
		}
	}

	// Migrate reftable -> files while verifying that oldMainRT and oldExtraRT
	// have their reftable caches evicted prior to Phase 2 removal.
	var openDuringRemove int
	res, err := migrateRefFormat(ctx, repo, RefBackendFiles, DefaultMigrateRefFormatOptions(), migrateHooks{
		afterRemoveOld: func(string) error {
			openDuringRemove = countOpenFDsInDir(rtDir)
			return nil
		},
	})
	if err != nil || !res.Migrated {
		t.Fatalf("MigrateRefFormat(reftable->files) = (%+v, %v), want Migrated=true", res, err)
	}
	if runtime.GOOS == "linux" && openDuringRemove != 0 {
		t.Fatalf("open .ref FDs under %s after Phase 2 removeOldRefStoreOnDisk = %d, want 0", rtDir, openDuringRemove)
	}

	// Replaced old *refreftable.Store instances must be closed (not leaked).
	if _, lErr := oldMainRT.Lookup(ctx, mainRef); !errors.Is(lErr, reference.ErrStorageFailure) || !errors.Is(lErr, fs.ErrClosed) {
		t.Fatalf("oldMainRT.Lookup after migration = %v, want ErrStorageFailure wrapping fs.ErrClosed", lErr)
	}
	if _, lErr := oldExtraRT.Lookup(ctx, mainRef); !errors.Is(lErr, reference.ErrStorageFailure) || !errors.Is(lErr, fs.ErrClosed) {
		t.Fatalf("oldExtraRT.Lookup after migration = %v, want ErrStorageFailure wrapping fs.ErrClosed", lErr)
	}

	// Live extraStore must have swapped to files and continue serving refs.
	if extraStore.Backend() != RefBackendFiles {
		t.Fatalf("extraStore.Backend() = %v, want files", extraStore.Backend())
	}
	if val, lErr := extraStore.Lookup(ctx, mainRef); lErr != nil || val.TargetID() != idB {
		t.Fatalf("extraStore.Lookup after migration = (%v, %v), want %s", val, lErr, idB)
	}
	_, migFiles := singleBackendStore.FilesStores()
	if migFiles == nil {
		t.Fatal("expected *reffiles.Store on migrated singleBackendStore")
	}
	if _, pErr := migFiles.PackRefs(ctx, reffiles.PackOptions{}); pErr != nil {
		t.Fatalf("migFiles.PackRefs on migrated single-backend handle = %v, want nil (EnablePackedRefs=true)", pErr)
	}
	if gotWait := singleBackendStore.defaultLockWait(); gotWait != 4321*time.Millisecond {
		t.Fatalf("singleBackendStore.defaultLockWait() after migration = %v, want 4321ms", gotWait)
	}

	// closedStore must remain closed (never resurrected by MigrateRefFormat).
	if closedStore.Backend() != RefBackendReftable {
		t.Fatalf("closedStore.Backend() = %v, want unchanged reftable", closedStore.Backend())
	}
	if _, lErr := closedStore.Lookup(ctx, mainRef); !errors.Is(lErr, reference.ErrStorageFailure) || !errors.Is(lErr, fs.ErrClosed) {
		t.Fatalf("closedStore.Lookup after migration = %v, want ErrStorageFailure wrapping fs.ErrClosed", lErr)
	}
	runtime.KeepAlive(closedStore)
}

func TestClosedLinkedWorktreeRegistryPeerAndMainViewSwapOwnership(t *testing.T) {
	t.Parallel()
	ctx, root, mainRepo, mainReg, emptyCommit, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "")
	defer func() { _ = Close(mainRepo) }()

	wtPath := filepath.Join(root, "wt-peer")
	wtSession, wtRegInfo, err := mainReg.Add(ctx, AddOptions{
		Path:   wtPath,
		ID:     "wt-peer",
		Commit: emptyCommit.ID(),
	})
	if err != nil {
		t.Fatalf("Add(wt-peer): %v", err)
	}

	// 1. Open linked worktree repository, capture its synthesized CommonReferences
	// mainView, and close wtRepo: CommonReferences must be closed immediately and
	// must NOT be resurrected by a subsequent MigrateRefFormat.
	wtRepo, err := Open(ctx, wtRegInfo.GitDir, DefaultOpenOptions())
	if err != nil {
		t.Fatalf("Open(wtPath): %v", err)
	}
	wtReg, ok := RegistryOf(wtRepo)
	if !ok || wtReg == nil {
		t.Fatal("RegistryOf(wtRepo) returned false")
	}
	wtCommon, ok := reference.UnwrapAs[*ReferenceStore](wtReg.CommonReferences())
	if !ok || wtCommon == nil {
		t.Fatal("expected *ReferenceStore from wtReg.CommonReferences()")
	}
	if err := Close(wtRepo); err != nil {
		t.Fatalf("Close(wtRepo): %v", err)
	}
	headRef := reference.MustNewName("HEAD")
	if _, err := wtCommon.Lookup(ctx, headRef); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("wtCommon.Lookup after Close(wtRepo) = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}

	// Also create a live borrowed mainView (ownsShared == false initially) before
	// removing wt-peer so we verify round-trip migration updates ownsShared = true
	// and closes the intermediate reftable store on the reverse swap.
	wtSessionRS, ok := reference.UnwrapAs[*ReferenceStore](wtSession.References())
	if !ok || wtSessionRS == nil {
		t.Fatal("expected *ReferenceStore on wtSession")
	}
	liveMainView := wtSessionRS.mainView()
	defer func() { _ = liveMainView.Close() }()
	if liveMainView.core.ownsShared {
		t.Fatal("expected borrowed mainView to start with ownsShared == false")
	}

	if err := mainReg.Remove(ctx, worktree.TargetID("wt-peer"), RemoveOptions{Force: true}); err != nil {
		t.Fatalf("Remove(wt-peer): %v", err)
	}

	// Migrate files -> reftable: closed wtCommon must stay closed (files), while
	// liveMainView swaps to reftable with ownsShared = true.
	if res, err := MigrateRefFormat(ctx, mainRepo, RefBackendReftable, DefaultMigrateRefFormatOptions()); err != nil || !res.Migrated {
		t.Fatalf("MigrateRefFormat(files->reftable) = (%+v, %v)", res, err)
	}
	if wtCommon.Backend() != RefBackendFiles {
		t.Fatalf("closed wtCommon.Backend() = %v, want unchanged files", wtCommon.Backend())
	}
	if _, err := wtCommon.Lookup(ctx, headRef); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed wtCommon.Lookup after migration = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if liveMainView.Backend() != RefBackendReftable || !liveMainView.core.ownsShared {
		t.Fatalf("liveMainView after files->reftable: backend=%v ownsShared=%v, want (reftable, true)", liveMainView.Backend(), liveMainView.core.ownsShared)
	}
	_, midRT := liveMainView.ReftableStores()
	if midRT == nil {
		t.Fatal("expected *refreftable.Store on liveMainView after files->reftable")
	}
	if _, err := liveMainView.Lookup(ctx, headRef); err != nil {
		t.Fatalf("liveMainView.Lookup(HEAD) on reftable: %v", err)
	}

	// Migrate back reftable -> files: midRT owned by liveMainView must be closed!
	if res, err := MigrateRefFormat(ctx, mainRepo, RefBackendFiles, DefaultMigrateRefFormatOptions()); err != nil || !res.Migrated {
		t.Fatalf("MigrateRefFormat(reftable->files) = (%+v, %v)", res, err)
	}
	if _, err := midRT.Lookup(ctx, headRef); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("midRT.Lookup after reverse migration = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	runtime.KeepAlive(wtRepo)
	runtime.KeepAlive(wtCommon)
}
