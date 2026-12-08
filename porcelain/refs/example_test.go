package refs_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
)

func ExampleCreateBranch() {
	ctx := context.Background()

	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	refs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	repo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v1\n"))
	if err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("app.txt", object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		panic(err)
	}
	when := object.RecordedTime{Seconds: 1_700_000_000}
	ident := object.Identity{Name: "Alice", Email: "alice@example.com", When: when}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, blob, tree, commit); err != nil {
		panic(err)
	}

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(commit.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef), NoDeref: true},
		},
	}); err != nil {
		panic(err)
	}

	target, err := porcrefs.ForRepository(repo)
	if err != nil {
		panic(err)
	}

	createOpts := porcrefs.DefaultCreateBranchOptions()
	createOpts.Name = "feature"
	createOpts.Committer = &merge.Actor{Name: "Alice", Email: "alice@example.com", When: &when}
	created, err := porcrefs.CreateBranch(ctx, target, createOpts)
	if err != nil {
		panic(err)
	}

	listOpts := porcrefs.DefaultListReferencesOptions()
	listOpts.Namespace = porcrefs.ListNamespaceBranches
	branches, err := porcrefs.ListReferences(ctx, target, listOpts)
	if err != nil {
		panic(err)
	}

	fmt.Println("created:", created.Ref)
	for _, b := range branches.Records {
		fmt.Println("branch:", b.ShortName)
	}
	// Output:
	// created: refs/heads/feature
	// branch: feature
	// branch: main
}
