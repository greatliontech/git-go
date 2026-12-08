package log_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

func ExampleLog() {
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
		ent, err := object.NewEntry("readme.txt", object.ModeRegular, blob)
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
			Name:  "Alice",
			Email: "alice@example.com",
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

	c1 := makeCommit("v1\n", nil, 1_700_000_000, "initial commit\n")
	c2 := makeCommit("v2\n", []object.Commit{c1}, 1_700_000_060, "add second version\n")

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(c2.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
		},
	}); err != nil {
		panic(err)
	}

	repo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		panic(err)
	}
	target, err := porclog.ForRepository(repo)
	if err != nil {
		panic(err)
	}

	opts := porclog.DefaultOptions()
	opts.Decorate = porclog.DecorateShort

	res, err := porclog.Log(ctx, target, opts)
	if err != nil {
		panic(err)
	}
	for _, rec := range res.Commits {
		fmt.Printf("%s (decorations=%d)\n", strings.TrimSpace(string(rec.Message)), len(rec.Decorations))
	}
	// Output:
	// add second version (decorations=2)
	// initial commit (decorations=0)
}
