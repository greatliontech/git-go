package gitdir_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func ExampleInit() {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "gitdir-example-*")
	if err != nil {
		panic(err)
	}
	repoDir := filepath.Join(dir, "repo")
	var repoClosed bool
	repo, err := gitdir.Init(ctx, repoDir, gitdir.DefaultInitOptions())
	if err != nil {
		_ = os.RemoveAll(dir)
		panic(err)
	}
	defer func() {
		if !repoClosed {
			_ = gitdir.Close(repo)
		}
		_ = os.RemoveAll(dir)
	}()

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		panic(err)
	}
	if err := repo.Objects().Persist(ctx, blob); err != nil {
		panic(err)
	}

	headVal, err := repo.References().Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil {
		panic(err)
	}
	hasBlob, err := repo.Objects().Has(ctx, blob.ID())
	if err != nil {
		panic(err)
	}

	layout, err := gitdir.Discover(ctx, repoDir, gitdir.DiscoverOptions{})
	if err != nil {
		panic(err)
	}

	repoClosed = true
	_ = gitdir.Close(repo)

	fmt.Printf("head=%s has=%v bare=%v\n", headVal.Target(), hasBlob, layout.Bare)
	// Output:
	// head=refs/heads/master has=true bare=false
}
