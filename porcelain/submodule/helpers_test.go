package submodule_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

func testAuthor() object.Identity {
	return object.Identity{
		Name:  "Submodule Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
}

type onDiskRepoFixture struct {
	Dir      string
	GitDir   string
	Common   string
	Repo     *repository.Repository
	Worktree *worktree.Worktree
	CfgStore *cfgstores.SubmoduleConfigStore
	Resolver *submodule.DirectoryResolver
	Cloner   submodule.Cloner
	Target   submodule.Target
}

func newOnDiskRepoFixture(t *testing.T, dir string, format object.Format) *onDiskRepoFixture {
	t.Helper()
	ctx := context.Background()
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Format = format
	repo, err := gitdir.Init(ctx, dir, initOpts)
	if err != nil {
		t.Fatalf("gitdir.Init(%s): %v", dir, err)
	}
	t.Cleanup(func() {
		if reg, ok := gitdir.RegistryOf(repo); ok && reg != nil {
			_ = reg.Close()
		}
	})
	wt, err := repo.Worktree(ctx)
	if err != nil || wt == nil {
		t.Fatalf("repo.Worktree(%s): %v", dir, err)
	}
	reg, ok := gitdir.RegistryOf(repo)
	if !ok || reg == nil {
		t.Fatalf("expected gitdir.Registry on %s", dir)
	}
	lay := reg.Layout()

	allowLocal := urlpolicy.PolicyFunc(func(_ context.Context, req urlpolicy.URLCheckRequest) error {
		return nil
	})
	cfgStore := cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
		CommonDir: lay.CommonDir,
		GitDir:    lay.GitDir,
	})
	drOpts := submodule.DefaultDirectoryResolverOptions()
	drOpts.ParentGitDir = lay.GitDir
	drOpts.ParentCommonDir = lay.CommonDir
	drOpts.ParentWorktreeRoot = dir
	drOpts.ParentWorktreeID = wt.ID()
	drOpts.ParentRegistry = reg
	drOpts.ChildConfig = submodule.ChildConfigOpenerFunc(func(commonDir, gitDir string) submodule.ConfigReader {
		return cfgStore.OpenChildStore(commonDir, gitDir)
	})
	drOpts.URLPolicy = allowLocal
	resolver := submodule.NewDirectoryResolver(drOpts)

	allowAllSchemes := transport.SchemePolicyFunc(func(transport.SchemeCheckRequest) bool { return true })
	clOpts := submodule.DefaultTransportClonerOptions()
	clOpts.Dial.URLPolicy = allowLocal
	clOpts.Dial.SchemePolicy = allowAllSchemes
	clOpts.ChildConfig = drOpts.ChildConfig
	clOpts.Committer = testAuthor()
	cloner := submodule.NewTransportCloner(clOpts)

	tgt, err := submodule.ForWorktree(wt)
	if err != nil {
		t.Fatalf("submodule.ForWorktree: %v", err)
	}
	tgt = tgt.
		WithConfig(cfgStore).
		WithResolver(resolver).
		WithCloner(cloner).
		WithURLPolicy(allowLocal).
		WithSchemePolicy(allowAllSchemes)

	return &onDiskRepoFixture{
		Dir:      dir,
		GitDir:   lay.GitDir,
		Common:   lay.CommonDir,
		Repo:     repo,
		Worktree: wt,
		CfgStore: cfgStore,
		Resolver: resolver,
		Cloner:   cloner,
		Target:   tgt,
	}
}

func writeRepoFileAndCommit(t *testing.T, f *onDiskRepoFixture, relPath, content, message string) object.Commit {
	t.Helper()
	ctx := context.Background()
	full := filepath.Join(f.Dir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", relPath, err)
	}
	addOpts := worktree.DefaultAddOptions()
	addOpts.Items = worktree.LiteralAddItems(relPath)
	if _, err := f.Worktree.Add(ctx, addOpts); err != nil {
		t.Fatalf("Worktree.Add(%s): %v", relPath, err)
	}
	return commitStagedWorktree(t, f, message)
}

func commitStagedWorktree(t *testing.T, f *onDiskRepoFixture, message string) object.Commit {
	t.Helper()
	ctx := context.Background()
	tr, err := f.Worktree.WriteTree(ctx, time.Second)
	if err != nil {
		t.Fatalf("WriteTree: %v", err)
	}
	var parents []object.Commit
	if res, rErr := reference.Resolve(ctx, f.Repo.References(), reference.MustNewName("HEAD")); rErr == nil && !res.Unborn && !res.ID.IsAbsent() {
		obj, oErr := f.Repo.Objects().Object(ctx, res.ID)
		if oErr != nil {
			t.Fatalf("load parent commit: %v", oErr)
		}
		parents = append(parents, obj.(object.Commit))
	}
	id := testAuthor()
	commitObj, err := object.NewCommit(ctx, f.Repo.Format(), object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    id,
		Committer: id,
		Message:   object.NewBytesContent([]byte(message + "\n")),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	if err := f.Repo.Objects().Persist(ctx, commitObj); err != nil {
		t.Fatalf("Persist commit: %v", err)
	}
	hVal, lErr := f.Repo.References().Lookup(ctx, reference.MustNewName("HEAD"))
	updCtx := worktree.WithOwnUpdate(ctx, f.Worktree)
	if lErr == nil && hVal.IsSymbolic() {
		if _, err := f.Repo.References().Update(updCtx, reference.Batch{
			Updates: []reference.Update{
				{
					Name: hVal.Target(),
					Old:  reference.ExpectAny(),
					New:  reference.SetDirect(commitObj.ID()),
				},
			},
		}); err != nil {
			t.Fatalf("Update branch ref: %v", err)
		}
	} else {
		if _, err := f.Repo.References().Update(updCtx, reference.Batch{
			Updates: []reference.Update{
				{
					Name:    reference.MustNewName("HEAD"),
					Old:     reference.ExpectAny(),
					New:     reference.SetDirect(commitObj.ID()),
					NoDeref: true,
				},
			},
		}); err != nil {
			t.Fatalf("Update HEAD ref: %v", err)
		}
	}
	return commitObj
}

func stageGitlinkAndGitmodules(t *testing.T, f *onDiskRepoFixture, subPath string, commitID object.ID, gitmodules string) {
	t.Helper()
	ctx := context.Background()
	var entries []index.Entry
	if subPath != "" && !commitID.IsAbsent() {
		entries = append(entries, index.Entry{
			Path:  subPath,
			Mode:  object.ModeGitlink,
			ID:    commitID,
			Stage: index.StageMerged,
		})
	}
	if gitmodules != "" {
		if err := f.Worktree.Workspace().WriteFile(ctx, ".gitmodules", bytes.NewReader([]byte(gitmodules)), worktree.WriteOptions{}); err != nil {
			t.Fatalf("write .gitmodules: %v", err)
		}
		gmBlob, err := object.NewBlob(ctx, f.Repo.Format(), object.NewBytesContent([]byte(gitmodules)))
		if err != nil {
			t.Fatalf("NewBlob(.gitmodules): %v", err)
		}
		if err := f.Repo.Objects().Persist(ctx, gmBlob); err != nil {
			t.Fatalf("Persist(.gitmodules): %v", err)
		}
		entries = append(entries, index.Entry{
			Path:  ".gitmodules",
			Mode:  object.ModeRegular,
			ID:    gmBlob.ID(),
			Stage: index.StageMerged,
		})
	}
	if len(entries) > 0 {
		if _, err := f.Worktree.SetEntries(ctx, entries, worktree.DirectSetOptions{
			ReplaceDirectoryFile: true,
			LockWaitBound:        time.Second,
		}); err != nil {
			t.Fatalf("SetEntries: %v", err)
		}
	}
}
