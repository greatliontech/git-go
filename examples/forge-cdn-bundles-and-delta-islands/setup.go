package main

import (
	"context"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
)

type forkPoolFixture struct {
	stageObjs   *objmem.Store
	poolRefs    *refmem.Store
	mainRef     reference.Name
	forkARef    reference.Name
	forkBRef    reference.Name
	c1          object.Commit
	c2          object.Commit
	c2BlobID    object.ID
	forkACommit object.Commit
	forkBCommit object.Commit
	allPoolIDs  []object.ID
}

// seedForkPool builds an in-memory fork network with upstream commits (c1 -> c2)
// and two forks carrying near-identical blobs that would cross-deltify if packed
// without Delta Islands.
func seedForkPool(ctx context.Context) (*forkPoolFixture, error) {
	stageObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	poolRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		return nil, err
	}

	sharedBaseText := strings.Repeat("func ComputeKernelStep(i int) int { return i * 42 + 7 }\n", 32)
	c1, _, err := createCommit(ctx, stageObjs, nil, nil, "engine/kernel.go", sharedBaseText, "upstream c1\n", 1700010100)
	if err != nil {
		return nil, err
	}
	c1Tree, err := c1.Tree(ctx)
	if err != nil {
		return nil, err
	}

	forkACommit, _, err := createCommit(
		ctx, stageObjs, c1Tree, []object.Commit{c1},
		"engine/kernel.go", sharedBaseText+"// fork-a customization\n",
		"fork-a change\n", 1700010200,
	)
	if err != nil {
		return nil, err
	}
	forkBCommit, _, err := createCommit(
		ctx, stageObjs, c1Tree, []object.Commit{c1},
		"engine/kernel.go", sharedBaseText+"// fork-b customization\n",
		"fork-b change\n", 1700010300,
	)
	if err != nil {
		return nil, err
	}
	c2, c2BlobID, err := createCommit(
		ctx, stageObjs, c1Tree, []object.Commit{c1},
		"engine/kernel.go", sharedBaseText+"// upstream v2 optimization\n",
		"upstream c2\n", 1700010400,
	)
	if err != nil {
		return nil, err
	}

	mainRef := reference.MustNewName("refs/heads/main")
	forkARef := reference.MustNewName("refs/forks/fork-a/refs/heads/feature")
	forkBRef := reference.MustNewName("refs/forks/fork-b/refs/heads/feature")
	if err := reference.Apply(ctx, poolRefs,
		reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2.ID())},
		reference.Update{Name: forkARef, Old: reference.ExpectNoRef(), New: reference.SetDirect(forkACommit.ID())},
		reference.Update{Name: forkBRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(forkBCommit.ID())},
		reference.Update{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetSymbolic(mainRef), NoDeref: true},
	); err != nil {
		return nil, err
	}

	var allPoolIDs []object.ID
	if err := stageObjs.Each(ctx, func(id object.ID) error {
		allPoolIDs = append(allPoolIDs, id)
		return nil
	}); err != nil {
		return nil, err
	}

	return &forkPoolFixture{
		stageObjs:   stageObjs,
		poolRefs:    poolRefs,
		mainRef:     mainRef,
		forkARef:    forkARef,
		forkBRef:    forkBRef,
		c1:          c1,
		c2:          c2,
		c2BlobID:    c2BlobID,
		forkACommit: forkACommit,
		forkBCommit: forkBCommit,
		allPoolIDs:  allPoolIDs,
	}, nil
}

func newHTTPProtocolV2DialOpts() (transport.DialOptions, error) {
	httpCarrier, err := transport.NewHTTPCarrierFromSettings(
		transport.DefaultHTTPClientSettings(),
		transport.DefaultHTTPCarrierOptions(),
	)
	if err != nil {
		return transport.DialOptions{}, err
	}
	dialOpts := transport.DefaultDialOptions()
	dialOpts.UserInitiated = true
	dialOpts.OfferedVersion = transport.ProtocolV2
	dialOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "http", Carrier: httpCarrier})
	return dialOpts, nil
}

func createCommit(
	ctx context.Context,
	store object.Store,
	baseTree object.Tree,
	parents []object.Commit,
	relPath string,
	content string,
	message string,
	unixSec int64,
) (object.Commit, object.ID, error) {
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(content))
	if err != nil {
		return nil, object.ID{}, err
	}
	tree, err := object.PutPaths(ctx, object.SHA1, baseTree, object.MustNewPathEntry(relPath, object.ModeRegular, blob))
	if err != nil {
		return nil, object.ID{}, err
	}
	ident := object.Identity{
		Name:  "Kernel Maintainer",
		Email: "kernel@acme.example",
		When:  object.RecordedTime{Seconds: unixSec},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(message),
	})
	if err != nil {
		return nil, object.ID{}, err
	}
	if err := store.Persist(ctx, commit); err != nil {
		return nil, object.ID{}, err
	}
	return commit, blob.ID(), nil
}
