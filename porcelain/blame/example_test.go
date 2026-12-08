package blame_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	pblame "github.com/greatliontech/git-go/porcelain/blame"
	"github.com/greatliontech/git-go/reference"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

func ExampleWorktree() {
	ctx := context.Background()
	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	refs, err := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("line1\n"))
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, blob); err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("note.txt", object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	rawTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, rawTree); err != nil {
		panic(err)
	}
	tree := object.BindReader(rawTree, objs).(object.Tree)

	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	rawCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, rawCommit); err != nil {
		panic(err)
	}
	commit := object.BindReader(rawCommit, objs).(object.Commit)

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(commit.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
		},
	}); err != nil {
		panic(err)
	}

	initIdx := index.New(object.SHA1)
	if err := initIdx.LoadTree(ctx, tree); err != nil {
		panic(err)
	}
	idxStore, err := idxmem.New(object.SHA1, idxmem.Options{Initial: initIdx, Present: true})
	if err != nil {
		panic(err)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, tree, objs)
	if err != nil {
		panic(err)
	}
	if err := ws.WriteFile(ctx, "note.txt", strings.NewReader("line1\nworking-line2\n"), worktree.WriteOptions{}); err != nil {
		panic(err)
	}

	wt, err := worktree.Open(objs, refs, ws, idxStore)
	if err != nil {
		panic(err)
	}
	target, err := pblame.ForWorktree(wt)
	if err != nil {
		panic(err)
	}

	res, err := pblame.Worktree(ctx, target, pblame.WorktreeRequest{
		Path:    "note.txt",
		Options: pblame.DefaultWorktreeOptions(),
	})
	if err != nil {
		panic(err)
	}

	for i, r := range res.Ranges {
		fmt.Printf("range %d: committed=%t uncommitted=%t\n", i, r.CommitID == commit.ID(), r.Uncommitted)
	}
	// Output:
	// range 0: committed=true uncommitted=false
	// range 1: committed=false uncommitted=true
}
