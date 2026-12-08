package remote_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestBackfillLazyTreesWithoutOneByOneBlobFetchSparseFilteringAndBatching(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-backfill-inputs",
		"REQ-remote-backfill-selection",
		"REQ-remote-backfill-batches",
		"REQ-remote-backfill-guarantee",
	)

	ctx := context.Background()

	// 1. Preflight rejections (`REQ-remote-backfill-inputs`):
	// rejects negative MinBatchSize, Follow, SelectionPredicate, MaximalOnly+IncludeEdges,
	// BlobLimit, TreeDepth(>0), and Custom filter before any repository read,
	// while allowing `FilterTreeDepth(0)`!
	blobLim, _ := revision.FilterBlobLimit(1024)
	treeDepth1, _ := revision.FilterTreeDepth(1)
	treeDepth0, _ := revision.FilterTreeDepth(0)
	customFlt, _ := revision.FilterCustom(revision.FilterProviderFunc(func(context.Context, object.Reader, bool) (revision.FilterSession, error) {
		return nil, nil
	}))
	pred := revision.SelectionPredicateFunc(func(context.Context, revision.SelectionCandidate) (bool, error) {
		return true, nil
	})

	baseInvalid := remote.DefaultBackfillOptions()
	baseInvalid.Objects = newTestMemObjectStore(object.SHA1)
	baseInvalid.PromisorFetcher = promisor.FetcherFunc(func(context.Context, ...object.ID) error { return nil })

	for _, bad := range []func(*remote.BackfillOptions){
		func(o *remote.BackfillOptions) { o.MinBatchSize = -1 },
		func(o *remote.BackfillOptions) { o.Walk.Options.Follow = &revision.FollowOptions{Path: "a.txt"} },
		func(o *remote.BackfillOptions) { o.Walk.Options.Predicate = pred },
		func(o *remote.BackfillOptions) {
			o.IncludeEdges = true
			o.Walk.Options.MaximalOnly = true
		},
		func(o *remote.BackfillOptions) { o.Filter = blobLim },
		func(o *remote.BackfillOptions) { o.Filter = treeDepth1 },
		func(o *remote.BackfillOptions) { o.Filter = customFlt },
	} {
		tcOpts := baseInvalid
		bad(&tcOpts)
		if _, err := remote.Backfill(ctx, tcOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
			t.Fatalf("expected ErrInvalidRemotePlan on invalid BackfillOptions, got %v", err)
		}
	}

	// `FilterTreeDepth(0)` is accepted!
	okTree0 := baseInvalid
	okTree0.Filter = treeDepth0
	if _, err := remote.Backfill(ctx, okTree0); err != nil {
		t.Fatalf("expected FilterTreeDepth(0) to be accepted, got %v", err)
	}

	// 2. End-to-end `tree:0` partial clone + `promisor.NewReader` + `SparseSelection`:
	// - Trees are MISSING locally and hydrated on miss via `lazyReader`
	// - Out-of-cone blobs (`excluded/secret.txt`) are NEVER fetched
	// - In-cone blobs (`inc/a.txt`, `inc/b.txt`, `inc/c.txt`) are NEVER fetched 1-by-1 during `WalkObjects`,
	//   and are instead requested in canonical path order in batches of `MinBatchSize = 2`!
	srv := newTestRepo(object.SHA1)
	bIncA1 := srv.objs.putBlob(ctx, "inc-a-v1\n")
	bIncB1 := srv.objs.putBlob(ctx, "inc-b-v1\n")
	bIncC1 := srv.objs.putBlob(ctx, "inc-c-v1\n")
	bExc := srv.objs.putBlob(ctx, "excluded-secret\n")

	incTree1 := srv.objs.putTreeEntries(ctx,
		treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: bIncA1},
		treeEntrySpec{mode: object.ModeRegular, name: "b.txt", id: bIncB1},
		treeEntrySpec{mode: object.ModeRegular, name: "c.txt", id: bIncC1},
	)
	excTree := srv.objs.putTreeEntries(ctx,
		treeEntrySpec{mode: object.ModeRegular, name: "secret.txt", id: bExc},
	)
	rootTree1 := srv.objs.putTreeEntries(ctx,
		treeEntrySpec{mode: object.ModeDir, name: "excluded", id: excTree},
		treeEntrySpec{mode: object.ModeDir, name: "inc", id: incTree1},
	)
	c1 := srv.objs.putCommit(ctx, rootTree1, nil, 1700030000, "c1\n")
	srv.refs.putDirect("refs/heads/main", c1)

	rawURL, dialOpts := newInMemUploadAndReceivePeer(t, srv, transport.ProtocolV2)
	peer, err := transport.Dial(ctx, rawURL, dialOpts)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = peer.Close() }()

	// Clone with `tree:0` so `rootTree1`, `incTree1`, `excTree`, and ALL blobs are initially missing & promised!
	promBack := newTestMemObjectStore(object.SHA1)
	promWrap := promisor.WrapStore(promBack)
	cf := transport.DefaultFetchOptions()
	cf.Format = object.SHA1
	cf.Objects = promWrap
	cf.Persister = promWrap
	cf.Promisor = promWrap
	cf.FilterSpec = "tree:0"
	cf.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
	if _, err := peer.Fetch(ctx, cf); err != nil {
		t.Fatalf("tree:0 Fetch: %v", err)
	}
	if hasTree, _ := promBack.Has(ctx, rootTree1); hasTree {
		t.Fatalf("tree:0 Fetch unexpectedly downloaded rootTree1")
	}

	locRefs := newTestMemRefStore()
	locRefs.putDirect("refs/heads/main", c1)
	locRefs.putSymbolic("HEAD", "refs/heads/main")

	pfOpts := remote.DefaultPromisorFetcherOptions()
	pfOpts.Format = object.SHA1
	pfOpts.Objects = promWrap
	pfOpts.Persister = promWrap
	pfOpts.Promisor = promWrap
	pfOpts.ConfiguredRemotes = []remote.Remote{{Name: "origin"}}
	pfOpts.Peers = map[string]transport.Peer{"origin": peer}
	pfOpts.Dial = dialOpts
	realPromFetcher := remote.NewPromisorFetcher(pfOpts)

	// Zero-value `BackfillOptions` (`UseHead: false`) with empty `Starts` is a zero-commit no-op even when `References` is supplied!
	zeroRes, err := remote.Backfill(ctx, remote.BackfillOptions{
		Objects:         promWrap,
		References:      locRefs,
		PromisorFetcher: realPromFetcher,
	})
	if err != nil || len(zeroRes.Batches) != 0 {
		t.Fatalf("zero-value BackfillOptions with UseHead=false should be no-op, got (%+v, %v)", zeroRes, err)
	}

	// Track every lazy fetch-on-miss call vs explicit batch fetch call!
	var mu sync.Mutex
	var lazyFetchedIDs []object.ID
	var batchCalls [][]object.ID

	trackingLazyFetcher := promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
		mu.Lock()
		lazyFetchedIDs = append(lazyFetchedIDs, ids...)
		mu.Unlock()
		return realPromFetcher.Fetch(fCtx, ids...)
	})
	trackingBatchFetcher := promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
		mu.Lock()
		batchCalls = append(batchCalls, slices.Clone(ids))
		mu.Unlock()
		return realPromFetcher.Fetch(fCtx, ids...)
	})

	lazyReader := promisor.NewReader(promisor.WrapClassifier(promWrap), trackingLazyFetcher)

	// Cone-like sparse selection allowing ONLY directory `"inc"` (`excluded` is out-of-cone)!
	sparseSel := revision.SparseSelectionFunc(func(_ context.Context, path string, _ bool) (pattern.PatternDecision, error) {
		if path == "inc" || strings.HasPrefix(path, "inc/") {
			return pattern.DecisionInclude, nil
		}
		return pattern.DecisionExclude, nil
	})

	bfOpts := remote.DefaultBackfillOptions()
	bfOpts.Objects = lazyReader
	bfOpts.References = locRefs
	bfOpts.PromisorFetcher = trackingBatchFetcher
	bfOpts.SparseSelection = sparseSel
	bfOpts.RestrictSparse = true
	bfOpts.MinBatchSize = 2

	bfRes, err := remote.Backfill(ctx, bfOpts)
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}

	// Verify ZERO blobs were fetched via lazy fetch-on-miss during `WalkObjects`!
	for _, lid := range lazyFetchedIDs {
		if lid == bIncA1 || lid == bIncB1 || lid == bIncC1 || lid == bExc {
			t.Fatalf("blob %s was lazily fetched one-by-one during WalkObjects instead of batched!", lid)
		}
	}

	// Verify `bExc` (`excluded/secret.txt`) was NEVER fetched!
	if hasExc, _ := promBack.Has(ctx, bExc); hasExc {
		t.Fatalf("sparse-excluded blob bExc was downloaded by Backfill!")
	}

	// Verify `bIncA1`, `bIncB1`, `bIncC1` were fetched in canonical path order (`inc/a.txt`, `inc/b.txt` in batch 0; `inc/c.txt` in batch 1)!
	if len(bfRes.Batches) != 2 || len(batchCalls) != 2 {
		t.Fatalf("expected 2 batches (size 2 + remainder 1), got batches=%+v calls=%+v", bfRes.Batches, batchCalls)
	}
	if !slices.Equal(batchCalls[0], []object.ID{bIncA1, bIncB1}) || !slices.Equal(batchCalls[1], []object.ID{bIncC1}) {
		t.Fatalf("unexpected canonical-path batch order: batch[0]=%v (want [%s, %s]), batch[1]=%v (want [%s])", batchCalls[0], bIncA1, bIncB1, batchCalls[1], bIncC1)
	}

	// 3. `PathSelector` restricts blob backfilling to matching paths (`excluded/secret.txt` selected ONLY when matched),
	// and corrupt non-promised missing blobs fail fast with `object.ErrNotFound`!
	corruptStore := newTestMemObjectStore(object.SHA1)
	corruptTree := corruptStore.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "missing.txt", id: bExc})
	corruptCommit := corruptStore.putCommit(ctx, corruptTree, nil, 1700031000, "corrupt\n")
	corruptRefs := newTestMemRefStore()
	corruptRefs.putDirect("refs/heads/main", corruptCommit)
	corruptRefs.putSymbolic("HEAD", "refs/heads/main")
	corruptOpts := remote.DefaultBackfillOptions()
	corruptOpts.Objects = corruptStore
	corruptOpts.References = corruptRefs
	corruptOpts.PromisorFetcher = promisor.FetcherFunc(func(context.Context, ...object.ID) error { return nil })
	if _, err := remote.Backfill(ctx, corruptOpts); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("expected non-promised missing blob to fail with object.ErrNotFound, got %v", err)
	}

	// Verify `PathSelector` excluding `"excluded"` prevents `bExc` from being fetched even without `RestrictSparse`!
	psOpts := remote.DefaultBackfillOptions()
	psOpts.Objects = lazyReader
	psOpts.References = locRefs
	psOpts.PromisorFetcher = trackingBatchFetcher
	psOpts.Walk.Options.PathSelector = diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Path == "inc" || strings.HasPrefix(in.Path, "inc/") {
			return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
		}
		return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
	})
	if _, err := remote.Backfill(ctx, psOpts); err != nil {
		t.Fatalf("Backfill(PathSelector): %v", err)
	}
	if hasExc, _ := promBack.Has(ctx, bExc); hasExc {
		t.Fatalf("PathSelector-excluded blob bExc was downloaded by Backfill!")
	}

	// Missing HEAD commit object under UseHead=true MUST return an error rather than empty success!
	danglingRefs := newTestMemRefStore()
	danglingRefs.putDirect("refs/heads/main", bExc) // bExc is missing in corruptStore
	danglingRefs.putSymbolic("HEAD", "refs/heads/main")
	danglingOpts := remote.DefaultBackfillOptions()
	danglingOpts.Objects = newTestMemObjectStore(object.SHA1)
	danglingOpts.References = danglingRefs
	danglingOpts.PromisorFetcher = promisor.FetcherFunc(func(context.Context, ...object.ID) error { return nil })
	if _, err := remote.Backfill(ctx, danglingOpts); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("expected missing HEAD object to fail with object.ErrNotFound, got %v", err)
	}

	// Boundary commit `cBase` that is TREESAME on `PathSelector` (`"inc"`) MUST still have its `"inc"` blobs backfilled under `IncludeEdges: true`!
	edgeSrv := newTestRepo(object.SHA1)
	bEdgeA := edgeSrv.objs.putBlob(ctx, "edge-a\n")
	bEdgeB := edgeSrv.objs.putBlob(ctx, "edge-b\n")
	bOther1 := edgeSrv.objs.putBlob(ctx, "other-1\n")
	bOther2 := edgeSrv.objs.putBlob(ctx, "other-2\n")
	tEdgeInc0 := edgeSrv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: bEdgeA})
	tEdgeInc1 := edgeSrv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "b.txt", id: bEdgeB})
	tOther1 := edgeSrv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "x.txt", id: bOther1})
	tOther2 := edgeSrv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "x.txt", id: bOther2})
	rEdgeBase := edgeSrv.objs.putTreeEntries(ctx,
		treeEntrySpec{mode: object.ModeDir, name: "inc", id: tEdgeInc0},
		treeEntrySpec{mode: object.ModeDir, name: "other", id: tOther1},
	)
	rEdge0 := edgeSrv.objs.putTreeEntries(ctx,
		treeEntrySpec{mode: object.ModeDir, name: "inc", id: tEdgeInc0}, // TREESAME on "inc" to cEdgeBase!
		treeEntrySpec{mode: object.ModeDir, name: "other", id: tOther2},
	)
	rEdge1 := edgeSrv.objs.putTreeEntries(ctx,
		treeEntrySpec{mode: object.ModeDir, name: "inc", id: tEdgeInc1},
		treeEntrySpec{mode: object.ModeDir, name: "other", id: tOther2},
	)
	cEdgeBase := edgeSrv.objs.putCommit(ctx, rEdgeBase, nil, 1700040000, "base\n")
	cEdge0 := edgeSrv.objs.putCommit(ctx, rEdge0, []object.ID{cEdgeBase}, 1700040100, "c0-treesame-inc\n")
	cEdge1 := edgeSrv.objs.putCommit(ctx, rEdge1, []object.ID{cEdge0}, 1700040200, "c1-mod-inc\n")
	edgeSrv.refs.putDirect("refs/heads/main", cEdge1)

	edgeURL, edgeDial := newInMemUploadAndReceivePeer(t, edgeSrv, transport.ProtocolV2)
	edgePeer, _ := transport.Dial(ctx, edgeURL, edgeDial)
	defer func() { _ = edgePeer.Close() }()
	edgeBack := newTestMemObjectStore(object.SHA1)
	edgeProm := promisor.WrapStore(edgeBack)
	edgeCF := transport.DefaultFetchOptions()
	edgeCF.Format = object.SHA1
	edgeCF.Objects = edgeProm
	edgeCF.Persister = edgeProm
	edgeCF.Promisor = edgeProm
	edgeCF.FilterSpec = "blob:none"
	edgeCF.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
	if _, err := edgePeer.Fetch(ctx, edgeCF); err != nil {
		t.Fatalf("edge Fetch: %v", err)
	}
	edgePFOpts := remote.DefaultPromisorFetcherOptions()
	edgePFOpts.Format = object.SHA1
	edgePFOpts.Objects = edgeProm
	edgePFOpts.Persister = edgeProm
	edgePFOpts.Promisor = edgeProm
	edgePFOpts.ConfiguredRemotes = []remote.Remote{{Name: "origin"}}
	edgePFOpts.Peers = map[string]transport.Peer{"origin": edgePeer}
	edgePF := remote.NewPromisorFetcher(edgePFOpts)

	cmEdge0Obj, _ := edgeProm.Object(ctx, cEdge0)
	cmEdge1Obj, _ := edgeProm.Object(ctx, cEdge1)
	edgeBF := remote.DefaultBackfillOptions()
	edgeBF.Objects = promisor.WrapClassifier(edgeProm)
	edgeBF.PromisorFetcher = edgePF
	edgeBF.IncludeEdges = true
	edgeBF.Walk = revision.WalkDefinition{
		Starts:   []object.Commit{cmEdge1Obj.(object.Commit)},
		Excludes: []object.Commit{cmEdge0Obj.(object.Commit)},
		Options: revision.WalkOptions{
			PathSelector: diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
				if in.Path == "inc" || strings.HasPrefix(in.Path, "inc/") {
					return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
				}
				return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
			}),
		},
	}
	if _, err := remote.Backfill(ctx, edgeBF); err != nil {
		t.Fatalf("Backfill(TREESAME boundary commit + PathSelector): %v", err)
	}
	for _, wantEdgeBlob := range []object.ID{bEdgeA, bEdgeB} {
		if ok, _ := edgeBack.Has(ctx, wantEdgeBlob); !ok {
			t.Fatalf("expected boundary/tip 'inc' blob %s to be backfilled!", wantEdgeBlob)
		}
	}

	// Custom `HeadRef` on `BackfillOptions` resolves linked-worktree HEAD instead of hardcoded `"HEAD"`.
	wtRefs := newTestMemRefStore()
	wtRefs.putDirect("refs/heads/wt-branch", cEdge1)
	wtRefs.putSymbolic("worktrees/wt1/HEAD", "refs/heads/wt-branch")
	wtBack := newTestMemObjectStore(object.SHA1)
	wtProm := promisor.WrapStore(wtBack)
	wtCF := transport.DefaultFetchOptions()
	wtCF.Format = object.SHA1
	wtCF.Objects = wtProm
	wtCF.Persister = wtProm
	wtCF.Promisor = wtProm
	wtCF.FilterSpec = "blob:none"
	wtCF.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
	if _, err := edgePeer.Fetch(ctx, wtCF); err != nil {
		t.Fatalf("wt Fetch: %v", err)
	}
	wtPFOpts := remote.DefaultPromisorFetcherOptions()
	wtPFOpts.Format = object.SHA1
	wtPFOpts.Objects = wtProm
	wtPFOpts.Persister = wtProm
	wtPFOpts.Promisor = wtProm
	wtPFOpts.ConfiguredRemotes = []remote.Remote{{Name: "origin"}}
	wtPFOpts.Peers = map[string]transport.Peer{"origin": edgePeer}
	wtBF := remote.DefaultBackfillOptions()
	wtBF.Objects = promisor.WrapClassifier(wtProm)
	wtBF.References = wtRefs
	wtBF.HeadRef = reference.MustNewName("worktrees/wt1/HEAD")
	wtBF.PromisorFetcher = remote.NewPromisorFetcher(wtPFOpts)
	if _, err := remote.Backfill(ctx, wtBF); err != nil {
		t.Fatalf("Backfill(custom HeadRef): %v", err)
	}
	if ok, _ := wtBack.Has(ctx, bEdgeB); !ok {
		t.Fatalf("expected bEdgeB backfilled via custom HeadRef")
	}

	// Backfill with FilterSparseBlob + SparsePatternParser backfills only sparse-matched blobs.
	spBlobID := edgeSrv.objs.putBlob(ctx, "/inc/*\n")
	spBack := newTestMemObjectStore(object.SHA1)
	spProm := promisor.WrapStore(spBack)
	spCF := transport.DefaultFetchOptions()
	spCF.Format = object.SHA1
	spCF.Objects = spProm
	spCF.Persister = spProm
	spCF.Promisor = spProm
	spCF.FilterSpec = "blob:none"
	spCF.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
	if _, err := edgePeer.Fetch(ctx, spCF); err != nil {
		t.Fatalf("sp Fetch: %v", err)
	}
	// Make the sparse specification blob locally readable.
	spSpecObj, err := edgeSrv.objs.Object(ctx, spBlobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := spBack.Persist(ctx, spSpecObj); err != nil {
		t.Fatal(err)
	}
	spPFOpts := remote.DefaultPromisorFetcherOptions()
	spPFOpts.Format = object.SHA1
	spPFOpts.Objects = spProm
	spPFOpts.Persister = spProm
	spPFOpts.Promisor = spProm
	spPFOpts.ConfiguredRemotes = []remote.Remote{{Name: "origin"}}
	spPFOpts.Peers = map[string]transport.Peer{"origin": edgePeer}
	spRefs := newTestMemRefStore()
	spRefs.putDirect("refs/heads/main", cEdge1)
	spRefs.putSymbolic("HEAD", "refs/heads/main")
	spBF := remote.DefaultBackfillOptions()
	spBF.Objects = promisor.WrapClassifier(spProm)
	spBF.References = spRefs
	spBF.PromisorFetcher = remote.NewPromisorFetcher(spPFOpts)
	spBF.Filter, err = revision.FilterSparseBlob(spBlobID)
	if err != nil {
		t.Fatal(err)
	}
	spBF.SparsePatternParser = wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions())
	if _, err := remote.Backfill(ctx, spBF); err != nil {
		t.Fatalf("Backfill(FilterSparseBlob): %v", err)
	}
	if ok, _ := spBack.Has(ctx, bEdgeB); !ok {
		t.Fatalf("expected sparse-included blob bEdgeB to be backfilled")
	}
	if ok, _ := spBack.Has(ctx, bOther2); ok {
		t.Fatalf("expected sparse-excluded blob bOther2 to be skipped")
	}
}
