package worktree_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

func ExampleSwitch() {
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

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("old.txt", object.ModeRegular, blob)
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
			{Name: headRef, New: reference.SetSymbolic(mainRef), NoDeref: true},
		},
	}); err != nil {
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
	wt, err := worktree.Open(objs, refs, ws, idxStore)
	if err != nil {
		panic(err)
	}
	if _, err := wt.Checkout(ctx, worktree.CheckoutOptions{
		Mode:       worktree.CheckoutReset,
		TargetTree: object.BindReader(tree, objs).(object.Tree),
	}); err != nil {
		panic(err)
	}

	target, err := porcwt.ForWorktree(wt)
	if err != nil {
		panic(err)
	}

	swOpts := porcwt.DefaultSwitchOptions()
	swOpts.Target = porcwt.SwitchCreateBranch("topic")
	swOpts.Committer = &merge.Actor{Name: "Alice", Email: "alice@example.com", When: &when}
	swRes, err := porcwt.Switch(ctx, target, swOpts)
	if err != nil {
		panic(err)
	}

	mvOpts := porcwt.DefaultMovePathsOptions()
	mvOpts.Sources = []string{"old.txt"}
	mvOpts.Destination = "new.txt"
	mvRes, err := porcwt.MovePaths(ctx, target, mvOpts)
	if err != nil {
		panic(err)
	}

	fmt.Println("outcome:", swRes.Outcome)
	fmt.Println("branch:", swRes.NewBranch)
	fmt.Printf("moved: %s -> %s\n", mvRes.AppliedRenames[0].Source, mvRes.AppliedRenames[0].Destination)
	// Output:
	// outcome: created-and-switched
	// branch: refs/heads/topic
	// moved: old.txt -> new.txt
}
