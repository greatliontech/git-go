package git_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

func ExampleInit() {
	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("", "gitgo-example-*")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	repoDir := filepath.Join(tmpDir, "demo")
	initOpts := git.DefaultInitOptions()
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")

	repo, err := git.Init(ctx, repoDir, initOpts)
	if err != nil {
		panic(err)
	}
	_ = repo.Close()

	// Discover from a nested subdirectory and open the discovered Layout,
	// preserving WorktreeRoot and walk provenance.
	subDir := filepath.Join(repoDir, "pkg", "engine")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		panic(err)
	}
	layout, err := git.Discover(ctx, subDir, git.DefaultDiscoverOptions())
	if err != nil {
		panic(err)
	}
	discovered, err := layout.Open(ctx, gitdir.DefaultOpenOptions())
	if err != nil {
		panic(err)
	}
	defer func() { _ = discovered.Close() }()

	// Open an exact .git directory directly without parent directory walking.
	exactOpts := git.DefaultOpenOptions()
	exactOpts.Resolve.WorktreeDir = opt.Of(repoDir)
	exact, err := git.Open(ctx, filepath.Join(repoDir, ".git"), exactOpts)
	if err != nil {
		panic(err)
	}
	defer func() { _ = exact.Close() }()

	headVal, err := discovered.ResolveImplicitHead(ctx, "example")
	if err != nil {
		panic(err)
	}
	discLayout, ok := gitdir.LayoutOf(discovered)
	if !ok {
		panic("missing layout")
	}
	fmt.Printf("worktree=%s format=%s head=%s exact_format=%s\n",
		filepath.Base(discLayout.WorktreeRoot),
		discovered.Format(),
		headVal.Target(),
		exact.Format(),
	)
	// Output:
	// worktree=demo format=sha1 head=refs/heads/main exact_format=sha1
}

func ExampleCloneInto() {
	ctx := context.Background()

	// Seed a source repository purely in memory without touching the filesystem.
	srcObjs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		panic(storeErr)
	}
	srcRefs, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		panic(storeErr2)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello from git-go\n"))
	if err != nil {
		panic(err)
	}
	tree, err := object.PutPaths(ctx, object.SHA1, nil, object.MustNewPathEntry("README.md", object.ModeRegular, blob))
	if err != nil {
		panic(err)
	}
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial commit\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := srcObjs.Persist(ctx, commit); err != nil {
		panic(err)
	}
	mainRef := reference.MustNewName("refs/heads/main")
	headRef := reference.MustNewName("HEAD")
	if err := reference.Apply(ctx, srcRefs,
		reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(commit.ID())},
		reference.Update{Name: headRef, Old: reference.ExpectAny(), New: reference.SetSymbolic(mainRef)},
	); err != nil {
		panic(err)
	}

	// Clone into an in-memory repository and worktree with zero on-disk .git state.
	dstObjs, storeErr3 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr3 != nil {
		panic(storeErr3)
	}
	dstRefs, storeErr4 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr4 != nil {
		panic(storeErr4)
	}
	dstRepo, err := repository.New(dstObjs, dstRefs, repository.Options{})
	if err != nil {
		panic(err)
	}
	dstWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, dstObjs)
	if err != nil {
		panic(err)
	}
	dstIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		panic(err)
	}
	dstWT, err := worktree.Open(dstObjs, dstRefs, dstWS, dstIdx)
	if err != nil {
		panic(err)
	}
	target, err := clone.ForWorktree(dstRepo, dstWT)
	if err != nil {
		panic(err)
	}

	res, err := git.CloneInto(ctx, clone.FromStores(srcObjs, srcRefs), target, git.DefaultCloneIntoOptions())
	if err != nil {
		panic(err)
	}
	readme, err := dstWS.ReadFile(ctx, "README.md")
	if err != nil {
		panic(err)
	}
	fmt.Printf("branch=%s content=%s", res.Populate.ProposedConfig.BranchShortName, readme)
	// Output:
	// branch=main content=hello from git-go
}

func ExampleCopy() {
	ctx := context.Background()

	// Build a SHA-1 commit graph in memory and replicate it into a SHA-256 store.
	srcObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	srcRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("cross-format payload\n"))
	if err != nil {
		panic(err)
	}
	tree, err := object.PutPaths(ctx, object.SHA1, nil, object.MustNewPathEntry("data.txt", object.ModeRegular, blob))
	if err != nil {
		panic(err)
	}
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("seed\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := srcObjs.Persist(ctx, commit); err != nil {
		panic(err)
	}
	mainRef := reference.MustNewName("refs/heads/main")
	if err := reference.Apply(ctx, srcRefs, reference.Update{
		Name: mainRef,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(commit.ID()),
	}); err != nil {
		panic(err)
	}

	dstObjs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	dstRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	tbl, err := translate.NewMemoryTable(object.SHA256, "example-copy-map")
	if err != nil {
		panic(err)
	}
	copyOpts := git.DefaultCopyOptions()
	copyOpts.MappingTable = tbl

	res, err := git.Copy(ctx, remote.FromStores(srcObjs, srcRefs), remote.ToStores(dstObjs, dstRefs), copyOpts)
	if err != nil {
		panic(err)
	}
	resolved, err := reference.Resolve(ctx, dstRefs, mainRef)
	if err != nil {
		panic(err)
	}
	fmt.Printf("translated=%v format=%s\n", res.Translated, resolved.ID.Format())
	// Output:
	// translated=true format=sha256
}
