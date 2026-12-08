package diff_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

func ExampleDiff() {
	ctx := context.Background()
	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	refs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	makeCommit := func(content string, parents []object.Commit, ts int64, msg string) object.Commit {
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(content))
		if err != nil {
			panic(err)
		}
		if err := objs.Persist(ctx, blob); err != nil {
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
		if err := objs.Persist(ctx, tree); err != nil {
			panic(err)
		}
		ident := object.Identity{
			Name:  "Author",
			Email: "author@example.com",
			When:  object.RecordedTime{Seconds: ts},
		}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tree,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent(msg),
		})
		if err != nil {
			panic(err)
		}
		if err := objs.Persist(ctx, cm); err != nil {
			panic(err)
		}
		return object.BindReader(cm, objs).(object.Commit)
	}

	cMain := makeCommit("v1\n", nil, 1_700_000_000, "initial\n")
	cFeature := makeCommit("v1\nv2\n", []object.Commit{cMain}, 1_700_000_060, "feature\n")

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(cMain.ID())},
			{Name: reference.MustNewName("refs/heads/feature"), New: reference.SetDirect(cFeature.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
		},
	}); err != nil {
		panic(err)
	}

	repo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		panic(err)
	}
	target, err := porcdiff.ForRepository(repo)
	if err != nil {
		panic(err)
	}

	opts := porcdiff.DefaultOptions()
	opts.Operands = []string{"main", "feature"}
	opts.IncludeStat = true

	res, err := porcdiff.Diff(ctx, target, opts)
	if err != nil {
		panic(err)
	}
	fmt.Printf("mode=%s files=%d status=%s path=%s\n",
		res.Mode, res.Stat.FilesChanged, res.Diffs[0].Status, res.Diffs[0].New.Path)
	// Output:
	// mode=tree-to-tree files=1 status=M path=app.txt
}
