package maintenance_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

func ExampleWriteLostFound() {
	ctx := context.Background()
	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	refs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	reachBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("tracked\n"))
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, reachBlob); err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("tracked.txt", object.ModeRegular, reachBlob)
	if err != nil {
		panic(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, tree); err != nil {
		panic(err)
	}
	ident := object.Identity{
		Name:  "Maintainer",
		Email: "maint@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("main\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, commit); err != nil {
		panic(err)
	}

	danglingBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("orphaned payload\n"))
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, danglingBlob); err != nil {
		panic(err)
	}

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(commit.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
		},
	}); err != nil {
		panic(err)
	}

	commonTree := filetree.NewMem(filetree.MemOptions{})
	target, err := maintenance.ForStores(objs, refs, object.SHA1)
	if err != nil {
		panic(err)
	}
	target = target.WithCommonTree(commonTree)

	lfRes, err := maintenance.WriteLostFound(ctx, target, maintenance.DefaultLostFoundOptions())
	if err != nil {
		panic(err)
	}
	recovered, err := commonTree.ReadFile(ctx, "lost-found/other/"+danglingBlob.ID().String())
	if err != nil {
		panic(err)
	}
	fmt.Printf("written=%d recovered=%s", len(lfRes.Written), recovered)
	// Output:
	// written=1 recovered=orphaned payload
}
