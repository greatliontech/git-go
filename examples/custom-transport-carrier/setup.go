package main

import (
	"context"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// seedHostedRepo creates a hosted in-memory SHA-1 repository on fabric and
// populates it with an initial commit on mainRef plus HEAD -> mainRef.
func seedHostedRepo(ctx context.Context, fabric *MempipeFabric, name string, mainRef reference.Name) (*HostedRepo, object.Commit, error) {
	serverRepo, err := fabric.CreateRepo(name, object.SHA1)
	if err != nil {
		return nil, nil, err
	}
	c1, err := writeSingleFileCommit(ctx, serverRepo.Objects, nil, "README.md", "hello over mempipe\n", "initial commit", 1730000000)
	if err != nil {
		return nil, nil, err
	}
	headRef := reference.MustNewName("HEAD")
	if err := reference.Apply(ctx, serverRepo.Refs,
		reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1.ID())},
		reference.Update{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
	); err != nil {
		return nil, nil, err
	}
	return serverRepo, c1, nil
}

// publishServerRelease commits a release marker on top of parentID in serverRepo
// and creates releaseRef pointing to it.
func publishServerRelease(ctx context.Context, serverRepo *HostedRepo, parentID object.ID, releaseRef reference.Name) (object.Commit, error) {
	rawParent, err := serverRepo.Objects.Object(ctx, parentID)
	if err != nil {
		return nil, err
	}
	c3, err := writeSingleFileCommit(
		ctx,
		serverRepo.Objects,
		object.BindReader(rawParent, serverRepo.Objects).(object.Commit),
		"RELEASE.txt",
		"release=2026.12\n",
		"cut release",
		1730000120,
	)
	if err != nil {
		return nil, err
	}
	if err := reference.Apply(ctx, serverRepo.Refs, reference.Update{
		Name: releaseRef,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(c3.ID()),
	}); err != nil {
		return nil, err
	}
	return c3, nil
}

// writeSingleFileCommit updates a single file on top of parent (if non-nil) and
// persists the resulting blob, trees, and commit into store.
func writeSingleFileCommit(
	ctx context.Context,
	store object.Store,
	parent object.Commit,
	fileName, body, message string,
	ts int64,
) (object.Commit, error) {
	blob, err := object.NewBlob(ctx, store.Format(), object.NewStringContent(body))
	if err != nil {
		return nil, err
	}
	var baseTree object.Tree
	if parent != nil {
		pt, err := parent.Tree(ctx)
		if err != nil {
			return nil, err
		}
		baseTree = object.BindReader(pt, store).(object.Tree)
	}
	edit, err := object.NewTreeEdit(fileName, object.ModeRegular, blob)
	if err != nil {
		return nil, err
	}
	tree, err := object.ModifyTree(ctx, store.Format(), baseTree, edit)
	if err != nil {
		return nil, err
	}
	ident := object.Identity{
		Name:  "Transport Author",
		Email: "author@mempipe.internal",
		When:  object.RecordedTime{Seconds: ts, OffsetMinutes: 0},
	}
	var parents []object.Commit
	if parent != nil {
		parents = []object.Commit{parent}
	}
	commit, err := object.NewCommit(ctx, store.Format(), object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(message + "\n"),
	})
	if err != nil {
		return nil, err
	}
	batch, err := object.CollectPersistBatch(ctx, store.Format(), store, nil, commit)
	if err != nil {
		return nil, err
	}
	objs := make([]object.Object, len(batch))
	for i, pe := range batch {
		objs[i] = pe.Object
	}
	if err := store.Persist(ctx, objs...); err != nil {
		return nil, err
	}
	return object.BindReader(commit, store).(object.Commit), nil
}
