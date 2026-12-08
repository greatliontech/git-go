package submodule_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
)

func ExampleList() {
	ctx := context.Background()

	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	refs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	subBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("sdk\n"))
	if err != nil {
		panic(err)
	}
	subEnt, err := object.NewEntry("sdk.go", object.ModeRegular, subBlob)
	if err != nil {
		panic(err)
	}
	subTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{subEnt})
	if err != nil {
		panic(err)
	}
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	subCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      subTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("sdk v1\n"),
	})
	if err != nil {
		panic(err)
	}

	gitmodules := "[submodule \"sdk\"]\n\tpath = vendor/sdk\n\turl = https://example.com/sdk.git\n"
	gmBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(gitmodules))
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, subBlob, subTree, subCommit, gmBlob); err != nil {
		panic(err)
	}

	idx := index.New(object.SHA1)
	if err := idx.Set(index.Entry{
		Path:  ".gitmodules",
		Mode:  object.ModeRegular,
		ID:    gmBlob.ID(),
		Stage: index.StageMerged,
	}); err != nil {
		panic(err)
	}
	if err := idx.Set(index.Entry{
		Path:  "vendor/sdk",
		Mode:  object.ModeGitlink,
		ID:    subCommit.ID(),
		Stage: index.StageMerged,
	}); err != nil {
		panic(err)
	}
	rootTree, err := idx.BuildTree(ctx, objs)
	if err != nil {
		panic(err)
	}
	rootCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      rootTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("add sdk submodule\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, rootCommit); err != nil {
		panic(err)
	}

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(rootCommit.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef), NoDeref: true},
		},
	}); err != nil {
		panic(err)
	}

	repo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		panic(err)
	}
	target, err := submodule.ForRepository(repo)
	if err != nil {
		panic(err)
	}

	entries, err := submodule.List(ctx, target, submodule.DefaultListOptions())
	if err != nil {
		panic(err)
	}
	fmt.Println("count:", len(entries))
	fmt.Println("name:", entries[0].Declaration.Name)
	fmt.Println("path:", entries[0].Path)
	fmt.Println("safe:", entries[0].Safe)
	// Output:
	// count: 1
	// name: sdk
	// path: vendor/sdk
	// safe: true
}
