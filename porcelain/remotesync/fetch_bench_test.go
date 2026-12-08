package remotesync_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
)

var benchRemoteSyncFetchSink remotesync.FetchResult

type benchSyncStores struct {
	objs     *objmem.Store
	refs     *refmem.Store
	repo     *repository.Repository
	baseTip  object.Commit
	deltaTip object.Commit
}

func buildBenchSync1000BasePlus20Delta(b *testing.B) (*benchSyncStores, *benchSyncStores) {
	b.Helper()
	ctx := context.Background()

	remoteObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		b.Fatalf("objmem.New(remote): %v", err)
	}
	remoteRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		b.Fatalf("refmem.New(remote): %v", err)
	}
	remoteRepo, err := repository.New(remoteObjs, remoteRefs, repository.DefaultOptions())
	if err != nil {
		b.Fatalf("repository.New(remote): %v", err)
	}

	localObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		b.Fatalf("objmem.New(local): %v", err)
	}
	localRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		b.Fatalf("refmem.New(local): %v", err)
	}
	localRepo, err := repository.New(localObjs, localRefs, repository.DefaultOptions())
	if err != nil {
		b.Fatalf("repository.New(local): %v", err)
	}

	const (
		numDirs     = 20
		filesPer    = 50
		baseCommits = 1000
		deltaCount  = 20
	)

	dirEntries := make([][]object.Entry, numDirs)
	subTrees := make([]object.Entry, numDirs)
	for d := range numDirs {
		entries := make([]object.Entry, filesPer)
		for f := range filesPer {
			blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("package sync%02d\n\nconst Val%02d = %d\n", d, f, d*filesPer+f)))
			if bErr != nil {
				b.Fatalf("NewBlob: %v", bErr)
			}
			ent, eErr := object.NewEntry(fmt.Sprintf("file_%02d.go", f), object.ModeRegular, blob)
			if eErr != nil {
				b.Fatalf("NewEntry: %v", eErr)
			}
			entries[f] = ent
		}
		dirEntries[d] = entries
		tr, tErr := object.NewTree(ctx, object.SHA1, entries)
		if tErr != nil {
			b.Fatalf("NewTree(sub): %v", tErr)
		}
		dirEnt, dErr := object.NewEntry(fmt.Sprintf("pkg%02d", d), object.ModeDir, tr)
		if dErr != nil {
			b.Fatalf("NewEntry(dir): %v", dErr)
		}
		subTrees[d] = dirEnt
	}
	rootTree, err := object.NewTree(ctx, object.SHA1, subTrees)
	if err != nil {
		b.Fatalf("NewTree(root): %v", err)
	}

	var prev object.Commit
	var baseTip object.Commit
	for c := range baseCommits + deltaCount {
		if c > 0 {
			d := c % numDirs
			f := (c / numDirs) % filesPer
			blob, bErr := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("package sync%02d\n\nconst Val%02d = %d\n", d, f, 50_000+c)))
			if bErr != nil {
				b.Fatalf("NewBlob(%d): %v", c, bErr)
			}
			ent, eErr := object.NewEntry(fmt.Sprintf("file_%02d.go", f), object.ModeRegular, blob)
			if eErr != nil {
				b.Fatalf("NewEntry(%d): %v", c, eErr)
			}
			dirEntries[d][f] = ent
			tr, tErr := object.NewTree(ctx, object.SHA1, dirEntries[d])
			if tErr != nil {
				b.Fatalf("NewTree(sub %d): %v", c, tErr)
			}
			dirEnt, dErr := object.NewEntry(fmt.Sprintf("pkg%02d", d), object.ModeDir, tr)
			if dErr != nil {
				b.Fatalf("NewEntry(dir %d): %v", c, dErr)
			}
			subTrees[d] = dirEnt
			rootTree, err = object.NewTree(ctx, object.SHA1, subTrees)
			if err != nil {
				b.Fatalf("NewTree(root %d): %v", c, err)
			}
		}

		var parents []object.Commit
		if prev != nil {
			parents = []object.Commit{prev}
		}
		actor := object.Identity{
			Name:  "Sync Bench",
			Email: "sync@example.test",
			When:  object.RecordedTime{Seconds: int64(1_700_000_000 + c)},
		}
		cm, cErr := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      rootTree,
			Parents:   parents,
			Author:    actor,
			Committer: actor,
			Message:   object.NewStringContent(fmt.Sprintf("sync commit %04d\n", c)),
		})
		if cErr != nil {
			b.Fatalf("NewCommit(%d): %v", c, cErr)
		}
		prev = cm
		if c == baseCommits-1 {
			baseTip = cm
		}
	}
	deltaTip := prev

	if err := remoteObjs.Persist(ctx, deltaTip); err != nil {
		b.Fatalf("remote Persist: %v", err)
	}
	if err := localObjs.Persist(ctx, baseTip); err != nil {
		b.Fatalf("local Persist: %v", err)
	}

	if err := reference.Apply(ctx, remoteRefs, reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(deltaTip.ID()),
	}); err != nil {
		b.Fatalf("remote ref: %v", err)
	}
	if err := reference.Apply(ctx, localRefs,
		reference.Update{
			Name: reference.MustNewName("refs/heads/main"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(baseTip.ID()),
		},
		reference.Update{
			Name: reference.MustNewName("refs/remotes/origin/main"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(baseTip.ID()),
		},
	); err != nil {
		b.Fatalf("local refs: %v", err)
	}

	return &benchSyncStores{
		objs:     localObjs,
		refs:     localRefs,
		repo:     localRepo,
		baseTip:  baseTip,
		deltaTip: deltaTip,
	}, &benchSyncStores{
		objs:     remoteObjs,
		refs:     remoteRefs,
		repo:     remoteRepo,
		baseTip:  baseTip,
		deltaTip: deltaTip,
	}
}

func makeBenchLocalPeer(b *testing.B, st *benchSyncStores) transport.Peer {
	b.Helper()
	lpOpts := transport.DefaultLocalPeerOptions()
	lpOpts.Format = object.SHA1
	lpOpts.Objects = st.objs
	lpOpts.References = st.refs
	lpOpts.AllReferences = st.refs
	lpOpts.Persister = st.objs
	lpOpts.Updater = st.refs
	peer, err := transport.Local(lpOpts)
	if err != nil {
		b.Fatalf("transport.Local: %v", err)
	}
	return peer
}

func BenchmarkFetchIncremental20CommitsOver1000Base(b *testing.B) {
	ctx := context.Background()
	local, remote := buildBenchSync1000BasePlus20Delta(b)

	// Collect delta objects so we can cleanly reset local state per iteration.
	baseSet := make(map[object.ID]struct{}, 5100)
	if err := local.objs.Each(ctx, func(id object.ID) error {
		baseSet[id] = struct{}{}
		return nil
	}); err != nil {
		b.Fatalf("Each(base): %v", err)
	}
	var deltaIDs []object.ID
	if err := remote.objs.Each(ctx, func(id object.ID) error {
		if _, ok := baseSet[id]; !ok {
			deltaIDs = append(deltaIDs, id)
		}
		return nil
	}); err != nil {
		b.Fatalf("Each(remote): %v", err)
	}

	spec, err := refspec.Parse("+refs/heads/main:refs/remotes/origin/main", refspec.ModeFetch, object.SHA1)
	if err != nil {
		b.Fatalf("refspec.Parse: %v", err)
	}
	tgt, err := remotesync.ForRepository(local.repo)
	if err != nil {
		b.Fatalf("ForRepository: %v", err)
	}
	peer := makeBenchLocalPeer(b, remote)

	opts := remotesync.DefaultFetchOptions()
	opts.WriteFetchHead = false
	opts.Peer = peer
	opts.Target = remotesync.FetchOperand("mem://origin")
	opts.ExplicitSpecs = []refspec.Spec{spec}
	opts.GlobCompiler = wildmatchGlobCompiler()

	trackingRef := reference.MustNewName("refs/remotes/origin/main")

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := local.objs.Delete(ctx, deltaIDs...); err != nil {
			b.Fatalf("Delete(delta): %v", err)
		}
		if err := reference.Apply(ctx, local.refs, reference.Update{
			Name: trackingRef,
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(local.baseTip.ID()),
		}); err != nil {
			b.Fatalf("reset tracking ref: %v", err)
		}

		res, err := remotesync.Fetch(ctx, tgt, opts)
		if err != nil {
			b.Fatalf("Fetch: %v", err)
		}
		benchRemoteSyncFetchSink = res
	}
}
