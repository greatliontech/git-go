package bisect_test

import (
	"context"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	pbisect "github.com/greatliontech/git-go/porcelain/bisect"
	"github.com/greatliontech/git-go/reference"
	revbisect "github.com/greatliontech/git-go/revision/bisect"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

func ExampleRun() {
	ctx := context.Background()
	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	refs, err := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	var commits []object.Commit
	var parents []object.Commit
	var tipTree object.Tree
	for i := range 5 {
		content := "ok\n"
		if i >= 3 {
			content = "bug\n"
		}
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(content))
		if err != nil {
			panic(err)
		}
		if err := objs.Persist(ctx, blob); err != nil {
			panic(err)
		}
		ent, err := object.NewEntry("val.txt", object.ModeRegular, blob)
		if err != nil {
			panic(err)
		}
		tr, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
		if err != nil {
			panic(err)
		}
		if err := objs.Persist(ctx, tr); err != nil {
			panic(err)
		}
		tipTree = object.BindReader(tr, objs).(object.Tree)
		ident := object.Identity{
			Name:  "Dev",
			Email: "dev@example.com",
			When:  object.RecordedTime{Seconds: 1_700_000_000 + int64(i*60)},
		}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tipTree,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent(fmt.Sprintf("commit %d\n", i)),
		})
		if err != nil {
			panic(err)
		}
		if err := objs.Persist(ctx, cm); err != nil {
			panic(err)
		}
		bound := object.BindReader(cm, objs).(object.Commit)
		commits = append(commits, bound)
		parents = []object.Commit{bound}
	}

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(commits[4].ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
		},
	}); err != nil {
		panic(err)
	}

	initIdx := index.New(object.SHA1)
	if err := initIdx.LoadTree(ctx, tipTree); err != nil {
		panic(err)
	}
	idxStore, err := idxmem.New(object.SHA1, idxmem.Options{Initial: initIdx, Present: true})
	if err != nil {
		panic(err)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, tipTree, objs)
	if err != nil {
		panic(err)
	}
	wt, err := worktree.Open(objs, refs, ws, idxStore)
	if err != nil {
		panic(err)
	}
	target, err := pbisect.ForWorktree(wt)
	if err != nil {
		panic(err)
	}

	startOpts := pbisect.DefaultStartOptions()
	startOpts.BadID = commits[4].ID()
	startOpts.GoodIDs = []object.ID{commits[0].ID()}
	if _, err := pbisect.Start(ctx, target, startOpts); err != nil {
		panic(err)
	}

	res, err := pbisect.Run(ctx, target, revbisect.TestPredicateFunc(func(_ context.Context, cand object.Commit) (revbisect.TestOutcome, error) {
		idx := slices.IndexFunc(commits, func(c object.Commit) bool { return c.ID() == cand.ID() })
		if idx >= 3 {
			return revbisect.TestOutcome{Verdict: revbisect.VerdictBad}, nil
		}
		return revbisect.TestOutcome{Verdict: revbisect.VerdictGood}, nil
	}), pbisect.DefaultRunOptions())
	if err != nil {
		panic(err)
	}

	foundIdx := slices.IndexFunc(commits, func(c object.Commit) bool {
		return c.ID() == res.Final.Choice.Candidate.ID()
	})
	fmt.Printf("choice=%s commit=%d\n", res.Final.Choice.Kind, foundIdx)
	// Output:
	// choice=first-bad commit=3
}
