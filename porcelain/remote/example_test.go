package remote_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
)

func ExampleExecuteFetch() {
	ctx := context.Background()

	remoteObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	remoteRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("upstream\n"))
	if err != nil {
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
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := remoteObjs.Persist(ctx, blob, tree, commit); err != nil {
		panic(err)
	}
	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := remoteRefs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(commit.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef), NoDeref: true},
		},
	}); err != nil {
		panic(err)
	}

	peerOpts := transport.DefaultLocalPeerOptions()
	peerOpts.Format = object.SHA1
	peerOpts.Objects = remoteObjs
	peerOpts.References = remoteRefs
	peerOpts.AllReferences = remoteRefs
	peer, err := transport.Local(peerOpts)
	if err != nil {
		panic(err)
	}
	defer func() { _ = peer.Close() }()

	localObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	localRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	spec, err := refspec.Parse("+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)
	if err != nil {
		panic(err)
	}
	rem := remote.Default()
	rem.Name = "origin"
	rem.FetchSpecs = []refspec.Spec{spec}

	fetchOpts := remote.DefaultFetchOptions()
	fetchOpts.Format = object.SHA1
	fetchOpts.Remote = rem
	fetchOpts.Peer = peer
	fetchOpts.Objects = localObjs
	fetchOpts.Persister = localObjs
	fetchOpts.LocalReferences = localRefs
	fetchOpts.Updater = localRefs
	fetchOpts.GlobCompiler = wildmatch.Compiler()
	fetchOpts.Committer = ident

	res, err := remote.ExecuteFetch(ctx, fetchOpts)
	if err != nil {
		panic(err)
	}
	tracked, err := localRefs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main"))
	if err != nil {
		panic(err)
	}
	fmt.Println("published:", res.ObjectsPublished)
	fmt.Println("matches commit:", tracked.TargetID() == commit.ID())
	// Output:
	// published: true
	// matches commit: true
}
