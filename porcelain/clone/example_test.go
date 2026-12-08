package clone_test

import (
	"context"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

func ExamplePopulate() {
	ctx := context.Background()

	srcObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	srcRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello from origin\n"))
	if err != nil {
		panic(err)
	}
	if err := srcObjs.Persist(ctx, blob); err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("greeting.txt", object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		panic(err)
	}
	if err := srcObjs.Persist(ctx, tree); err != nil {
		panic(err)
	}
	actor := object.Identity{
		Name:  "Origin",
		Email: "origin@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    actor,
		Committer: actor,
		Message:   object.NewStringContent("initial\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := srcObjs.Persist(ctx, commit); err != nil {
		panic(err)
	}

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := srcRefs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(commit.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef)},
		},
	}); err != nil {
		panic(err)
	}

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srcObjs
	upOpts.References = srcRefs
	upOpts.IDPolicy = transport.IDPolicyAnythingInStore

	memDialOpts := transport.DefaultInMemoryDialerOptions()
	memDialOpts.Format = object.SHA1
	memDialOpts.UploadPack = upOpts

	dialOpts := transport.DefaultDialOptions()
	dialOpts.Carriers = dialOpts.Carriers.WithCarrier("file", transport.NewInMemoryCarrier(memDialOpts))
	dialOpts.SchemePolicy = transport.AllowAllSchemes()

	peer, err := transport.Dial(ctx, "/mem-origin", dialOpts)
	if err != nil {
		panic(err)
	}
	defer func() { _ = peer.Close() }()

	dstObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	dstRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	dstRepo, err := repository.New(dstObjs, dstRefs, repository.DefaultOptions())
	if err != nil {
		panic(err)
	}
	dstWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, dstObjs)
	if err != nil {
		panic(err)
	}
	dstIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		panic(err)
	}
	dstWT, err := worktree.Open(dstObjs, dstRefs, dstWS, dstIdx)
	if err != nil {
		panic(err)
	}
	target, err := clone.ForWorktree(dstRepo, dstWT)
	if err != nil {
		panic(err)
	}

	popOpts := clone.DefaultPopulateOptions()
	popOpts.Committer = actor
	res, err := clone.Populate(ctx, clone.FromPeer(peer), target, popOpts)
	if err != nil {
		panic(err)
	}

	rc, err := dstWS.Open(ctx, "greeting.txt")
	if err != nil {
		panic(err)
	}
	body, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		panic(err)
	}
	fmt.Printf("branch=%s content=%s", res.ProposedConfig.BranchShortName, body)
	// Output:
	// branch=main content=hello from origin
}
