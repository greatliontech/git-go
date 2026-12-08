package stash_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcstash "github.com/greatliontech/git-go/porcelain/stash"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

func ExamplePush() {
	ctx := context.Background()

	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	headRef := reference.MustNewName("HEAD")
	refOpts := refmem.DefaultOptions()
	refOpts.TrackedSymref = headRef
	refOpts.RetargetSymref = headRef
	refs, err := refmem.New(object.SHA1, refOpts)
	if err != nil {
		panic(err)
	}
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    headRef,
			New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
			NoDeref: true,
		}},
	}); err != nil {
		panic(err)
	}

	repoOpts := repository.DefaultOptions()
	repoOpts.HistoryPolicy = reflog.HistoryPolicyFunc(func(context.Context, reference.Name, bool) (bool, error) {
		return true, nil
	})
	repo, err := repository.New(objs, refs, repoOpts)
	if err != nil {
		panic(err)
	}

	idxStore, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		panic(err)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		panic(err)
	}
	wt, err := worktree.Open(repo.Objects(), repo.References(), ws, idxStore)
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v1\n"))
	if err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("note.txt", object.ModeRegular, blob)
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
	if _, err := reflog.Update(worktree.WithOwnUpdate(ctx, wt), repo.References(), reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: headRef,
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(commit.ID()),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "commit (initial): initial"}),
		}},
	}); err != nil {
		panic(err)
	}
	if _, err := wt.Checkout(ctx, worktree.CheckoutOptions{
		Mode:       worktree.CheckoutReset,
		TargetTree: object.BindReader(tree, objs).(object.Tree),
	}); err != nil {
		panic(err)
	}

	if err := ws.WriteFile(ctx, "note.txt", strings.NewReader("work in progress\n"), worktree.WriteOptions{}); err != nil {
		panic(err)
	}

	target, err := porcstash.ForWorktree(wt)
	if err != nil {
		panic(err)
	}
	actor := &merge.Actor{Name: "Alice", Email: "alice@example.com", When: &when}
	pushOpts := porcstash.DefaultPushOptions()
	pushOpts.Message = "wip"
	pushOpts.Author = actor
	pushOpts.Committer = actor
	pushed, err := porcstash.Push(ctx, target, pushOpts)
	if err != nil {
		panic(err)
	}

	entries, err := porcstash.List(ctx, target)
	if err != nil {
		panic(err)
	}
	cleanBytes, err := ws.ReadFile(ctx, "note.txt")
	if err != nil {
		panic(err)
	}

	popped, err := porcstash.Pop(ctx, target, porcstash.DefaultApplyOptions())
	if err != nil {
		panic(err)
	}
	restoredBytes, err := ws.ReadFile(ctx, "note.txt")
	if err != nil {
		panic(err)
	}

	fmt.Println("stored:", pushed.StackStored)
	fmt.Println("stack size:", len(entries))
	fmt.Println("after push:", strings.TrimSpace(string(cleanBytes)))
	fmt.Println("pop outcome:", popped.Outcome)
	fmt.Println("after pop:", strings.TrimSpace(string(restoredBytes)))
	// Output:
	// stored: true
	// stack size: 1
	// after push: v1
	// pop outcome: clean
	// after pop: work in progress
}
