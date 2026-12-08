package describe_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	pdescribe "github.com/greatliontech/git-go/porcelain/describe"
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

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, blob); err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("hello.txt", object.ModeRegular, blob)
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
		Name:  "Tagger",
		Email: "tagger@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("release\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, commit); err != nil {
		panic(err)
	}
	tagObj, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  commit,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("tag v1.0.0\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, tagObj); err != nil {
		panic(err)
	}

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(commit.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
			{Name: reference.MustNewName("refs/tags/v1.0.0"), New: reference.SetDirect(tagObj.ID())},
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
	wt, err := worktree.Open(objs, refs, ws, idxStore)
	if err != nil {
		panic(err)
	}

	opts := pdescribe.DefaultWorktreeOptions()
	opts.CheckDirty = true

	cleanRes, err := pdescribe.Worktree(ctx, wt, opts)
	if err != nil {
		panic(err)
	}
	if err := ws.WriteFile(ctx, "hello.txt", strings.NewReader("modified\n"), worktree.WriteOptions{}); err != nil {
		panic(err)
	}
	dirtyRes, err := pdescribe.Worktree(ctx, wt, opts)
	if err != nil {
		panic(err)
	}
	fmt.Println(cleanRes.Identifier)
	fmt.Println(dirtyRes.Identifier)
	// Output:
	// v1.0.0
	// v1.0.0-dirty
}
