package object_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
)

func ExampleNewCommit() {
	ctx := context.Background()
	readme, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("# git-go\n"))
	if err != nil {
		panic(err)
	}
	entry, err := object.NewEntry("README.md", object.ModeRegular, readme)
	if err != nil {
		panic(err)
	}
	baseTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	if err != nil {
		panic(err)
	}

	guide, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("Getting started\n"))
	if err != nil {
		panic(err)
	}
	nextTree, err := object.ModifyTree(ctx, object.SHA1, baseTree,
		object.MustNewTreeEdit("docs/guide.md", object.ModeRegular, guide),
	)
	if err != nil {
		panic(err)
	}

	ident := object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      nextTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("Add guide\n"),
	})
	if err != nil {
		panic(err)
	}

	found, err := object.LookupPath(ctx, nextTree, "docs/guide.md")
	if err != nil {
		panic(err)
	}
	fmt.Println(commit.Kind(), found.Name(), found.Mode(), found.TargetID() == guide.ID())
	// Output:
	// commit guide.md 100644 true
}
