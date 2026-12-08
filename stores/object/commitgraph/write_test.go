package objcommitgraph

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestWriteStandaloneShallowEmptyPackSelectionAndLocks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-selection-packs",
		"REQ-commit-graph-write-shallow",
		"REQ-commit-graph-write-empty",
		"REQ-commit-graph-write-guarantee",
		"REQ-commit-graph-publish",
		"REQ-commit-graph-publish-lock",
		"REQ-commit-graph-write-record",
		"REQ-commit-graph-write-success",
		"REQ-commit-graph-maintenance-serial",
	)

	ctx := context.Background()
	emptyObjs := newTestMemObjectStore(object.SHA1)

	// 1. REQ-commit-graph-write-empty: empty selection leaves no graph file or lockfile behind.
	emptyTree := newMemTree()
	emptyStore, err := OpenTree(ctx, emptyTree, nil, object.SHA1, emptyObjs, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(empty): %v", err)
	}
	emptyRes, err := emptyStore.Write(ctx, DefaultWriteOptions())
	if err != nil || !emptyRes.NoOp || !emptyRes.EmptyNoOp || len(emptyRes.Summary.Written) != 0 {
		t.Fatalf("Write(empty) = (%+v, %v)", emptyRes, err)
	}
	if _, err := emptyTree.Lstat(ctx, SingleGraphPath); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("expected no graph file after empty no-op, got %v", err)
	}
	if _, err := emptyTree.Lstat(ctx, SingleGraphLockPath); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("expected lock cleaned up after empty no-op, got %v", err)
	}

	// 2. REQ-commit-graph-write-shallow: nonempty shallow boundary succeeds as no-op leaving existing graph untouched.
	objs := newTestMemObjectStore(object.SHA1)
	c1 := persistTestCommit(t, objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "1"}})
	c2 := persistTestCommit(t, objs, 2000, []object.Commit{c1}, testFixtureCommitOpts{files: map[string]string{"b.txt": "2"}})
	c3 := persistTestCommit(t, objs, 3000, []object.Commit{c2}, testFixtureCommitOpts{files: map[string]string{"c.txt": "3"}})

	shallowTree := newMemTree()
	_ = shallowTree.PublishFile(ctx, SingleGraphPath, []byte("existing-marker"), filetree.WriteOptions{CreateParents: true})
	shallowStore, err := OpenTree(ctx, shallowTree, nil, object.SHA1, objs, shallow.StaticSource(c2.ID()), DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(shallowStore): %v", err)
	}
	shRes, err := shallowStore.Write(ctx, DefaultWriteOptions())
	if err != nil || !shRes.NoOp || !shRes.ShallowNoOp || len(shRes.Summary.Written) != 0 {
		t.Fatalf("Write(shallow) = (%+v, %v)", shRes, err)
	}
	markerAfter, err := shallowTree.ReadFile(ctx, SingleGraphPath)
	if err != nil || string(markerAfter) != "existing-marker" {
		t.Fatalf("shallow write modified existing graph: (%q, %v)", markerAfter, err)
	}

	// 3. REQ-commit-graph-selection-packs: pack-index commit selection in pack order + missing/bad pack failure.
	packTree := newMemTree()
	bBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("extra-blob"))
	_ = objs.Persist(ctx, bBlob)
	// Pack index holds [bBlob, c3, c2] in ascending pack offset order; parent closure pulls in c1 too!
	// With MaxNewFilters=1 and ChangedPathsEnabled, c3 (first commit in pack order) gets a computed filter,
	// while c2 and c1 are left filterless!
	writePackIndexFixture(t, packTree, object.SHA1, "pack-test.idx", []object.ID{bBlob.ID(), c3.ID(), c2.ID()})

	packStore, err := OpenTree(ctx, packTree, nil, object.SHA1, objs, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(packStore): %v", err)
	}

	// Missing pack index fails with *commitgraph.InvalidOptionsError before publication.
	badPackOpts := DefaultWriteOptions()
	badPackOpts.PackIndexes = []string{"pack-missing.idx"}
	if _, err := packStore.Write(ctx, badPackOpts); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("Write(missing pack) = %v, want ErrInvalidOptions", err)
	}
	// Non-.idx suffix fails with *commitgraph.InvalidOptionsError.
	nonIdxOpts := DefaultWriteOptions()
	nonIdxOpts.PackIndexes = []string{"pack-test.pack"}
	if _, err := packStore.Write(ctx, nonIdxOpts); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("Write(non-.idx) = %v, want ErrInvalidOptions", err)
	}
	// Corrupt .idx bytes fail with *commitgraph.InvalidOptionsError.
	_ = packTree.PublishFile(ctx, "pack/pack-corrupt.idx", []byte("corrupt-idx"), filetree.WriteOptions{CreateParents: true})
	corruptIdxOpts := DefaultWriteOptions()
	corruptIdxOpts.PackIndexes = []string{"pack-corrupt.idx"}
	if _, err := packStore.Write(ctx, corruptIdxOpts); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("Write(corrupt .idx) = %v, want ErrInvalidOptions", err)
	}

	goodPackOpts := DefaultWriteOptions()
	goodPackOpts.PackIndexes = []string{"pack-test.idx"}
	goodPackOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	goodPackOpts.MaxNewFilters = 1
	packRes, err := packStore.Write(ctx, goodPackOpts)
	if err != nil || packRes.NoOp || packRes.File == nil || packRes.File.NumCommits() != 3 {
		t.Fatalf("Write(pack-test.idx) = (%+v, %v)", packRes, err)
	}
	if !slices.Equal(packRes.Summary.Written, []string{SingleGraphPath}) {
		t.Fatalf("Summary.Written = %v, want [%s]", packRes.Summary.Written, SingleGraphPath)
	}
	pos3, _ := packRes.File.Lookup(c3.ID())
	bf3, ok3 := packRes.File.BloomFilterAt(pos3)
	pos1, _ := packRes.File.Lookup(c1.ID())
	bf1, ok1 := packRes.File.BloomFilterAt(pos1)
	if !ok3 || bf3.IsUncomputed() {
		t.Fatalf("expected c3 (first in pack order) to have computed Bloom filter")
	}
	if !ok1 || !bf1.IsUncomputed() {
		t.Fatalf("expected c1 (beyond MaxNewFilters=1 in pack order) to be filterless")
	}

	// 4. OS-backed Open + standalone Write + zero-wait lock contention (REQ-commit-graph-publish-lock).
	osDir := filepath.Join(t.TempDir(), "objects")
	osOpts := DefaultOptions()
	osOpts.CreateParents = true
	osOpts.CompanionPID = 12345
	osStore, err := Open(ctx, osDir, nil, object.SHA1, objs, nil, osOpts)
	if err != nil {
		t.Fatalf("Open(osDir): %v", err)
	}
	defer func() { _ = osStore.Close() }()

	osRes, err := osStore.Write(ctx, DefaultWriteOptions())
	if err != nil || osRes.File == nil || osRes.File.NumCommits() != 3 {
		t.Fatalf("osStore.Write = (%+v, %v)", osRes, err)
	}

	// Pre-create obstructing info/commit-graph.lock -> Write fails immediately with *object.LockHeldError.
	obstructingLock := filepath.Join(osDir, filepath.FromSlash(SingleGraphLockPath))
	if err := os.WriteFile(obstructingLock, []byte("locked"), 0o644); err != nil {
		t.Fatalf("WriteFile(lock): %v", err)
	}
	var lockErr *object.LockHeldError
	if _, err := osStore.Write(ctx, DefaultWriteOptions()); !errors.As(err, &lockErr) || lockErr.Lock != SingleGraphLockPath {
		t.Fatalf("Write with held lock = %v, want *object.LockHeldError{Lock: %q}", err, SingleGraphLockPath)
	}
	_ = os.Remove(obstructingLock)

	// Obstructing commit-graph-chain.lock -> split Write fails with *object.LockHeldError{Lock: ChainFileLockPath}
	// and rolls back info/commit-graph.lock!
	if err := os.MkdirAll(filepath.Join(osDir, filepath.FromSlash(SplitGraphsDir)), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	chainObstruct := filepath.Join(osDir, filepath.FromSlash(ChainFileLockPath))
	if err := os.WriteFile(chainObstruct, []byte("locked"), 0o644); err != nil {
		t.Fatalf("WriteFile(chain lock): %v", err)
	}
	splitAttempt := DefaultWriteOptions()
	splitAttempt.Split = commitgraph.SplitNoMerge
	if _, err := osStore.Write(ctx, splitAttempt); !errors.As(err, &lockErr) || lockErr.Lock != ChainFileLockPath {
		t.Fatalf("split Write with held chain lock = %v, want *object.LockHeldError{Lock: %q}", err, ChainFileLockPath)
	}
	if _, stErr := os.Lstat(obstructingLock); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("single lock was not rolled back when chain lock failed: %v", stErr)
	}
}

func TestWriteSplitTransitionsRecheckSupersedeAndAlternates(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-publish-chain",
		"REQ-commit-graph-publish-transition",
		"REQ-commit-graph-conversion-recheck",
		"REQ-commit-graph-supersede-mtime",
		"REQ-commit-graph-publish-retain",
		"REQ-commit-graph-alternate-readonly",
		"REQ-commit-graph-expire-layout",
	)

	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)
	c1 := persistTestCommit(t, objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "1"}})
	c2 := persistTestCommit(t, objs, 2000, []object.Commit{c1}, testFixtureCommitOpts{files: map[string]string{"b.txt": "2"}})
	c3 := persistTestCommit(t, objs, 3000, []object.Commit{c2}, testFixtureCommitOpts{files: map[string]string{"c.txt": "3"}})
	c4 := persistTestCommit(t, objs, 4000, []object.Commit{c3}, testFixtureCommitOpts{files: map[string]string{"d.txt": "4"}})

	t0 := time.Unix(1_700_000_000, 0).UTC()
	clk := newFixedClock(t0)
	localTree := newMemTree()
	sOpts := DefaultOptions()
	sOpts.Clock = clk

	st, err := OpenTree(ctx, localTree, nil, object.SHA1, objs, nil, sOpts)
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}

	// 1. Write standalone info/commit-graph with {c1, c2}.
	wSingle := DefaultWriteOptions()
	wSingle.Selection = commitgraph.SelectCommits
	wSingle.Commits = []object.ID{c2.ID()}
	rSingle, err := st.Write(ctx, wSingle)
	if err != nil || rSingle.File == nil {
		t.Fatalf("Write(single): (%+v, %v)", rSingle, err)
	}

	// 2. Single-to-split conversion with SplitNoMerge adding {c3}:
	// Promotes {c1, c2} base layer into info/commit-graphs/graph-<c0>.graph,
	// writes tip layer graph-<c1>.graph, unlinks info/commit-graph, and publishes commit-graph-chain!
	wConv := DefaultWriteOptions()
	wConv.Selection = commitgraph.SelectCommits
	wConv.Commits = []object.ID{c3.ID()}
	wConv.Split = commitgraph.SplitNoMerge
	rConv, err := st.Write(ctx, wConv)
	if err != nil || rConv.Chain == nil || rConv.Chain.NumLayers() != 2 {
		t.Fatalf("Write(single->split SplitNoMerge): (%+v, %v)", rConv, err)
	}
	if !slices.Equal(rConv.Summary.Removed, []string{SingleGraphPath}) {
		t.Fatalf("Summary.Removed = %v, want [%s]", rConv.Summary.Removed, SingleGraphPath)
	}
	if _, err := localTree.Lstat(ctx, SingleGraphPath); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("expected info/commit-graph removed after single->split conversion, got %v", err)
	}

	// Set older mtime on the 2 current layers so we can verify SplitMerge refreshes superseded mtimes!
	oldMTime := t0.Add(-1 * time.Hour)
	layer0Path := LayerFilePath(rConv.Chain.Layers()[0].Checksum())
	layer1Path := LayerFilePath(rConv.Chain.Layers()[1].Checksum())
	_, _ = localTree.SetModTime(ctx, layer0Path, oldMTime)
	_, _ = localTree.SetModTime(ctx, layer1Path, oldMTime)

	// 3. SplitMerge adding {c4}: merges trailing local layers and refreshes superseded mtimes to t1!
	t1 := t0.Add(10 * time.Minute)
	clk.Set(t1)
	wMerge := DefaultWriteOptions()
	wMerge.Selection = commitgraph.SelectCommits
	wMerge.Commits = []object.ID{c4.ID()}
	wMerge.Split = commitgraph.SplitMerge
	rMerge, err := st.Write(ctx, wMerge)
	if err != nil || rMerge.Chain == nil || rMerge.Chain.NumLayers() != 1 {
		t.Fatalf("Write(SplitMerge): (%+v, %v)", rMerge, err)
	}
	if len(rMerge.Summary.Touched) != 2 || len(rMerge.Summary.LeftForExpiry) != 2 {
		t.Fatalf("expected 2 superseded layers touched and left for expiry, got %+v", rMerge.Summary)
	}
	for _, supPath := range []string{layer0Path, layer1Path} {
		info, err := localTree.Lstat(ctx, supPath)
		if err != nil {
			t.Fatalf("superseded layer %s was deleted instead of retained for expiry: %v", supPath, err)
		}
		if !info.ModTime.Equal(t1) {
			t.Fatalf("superseded layer %s mtime = %v, want %v", supPath, info.ModTime, t1)
		}
	}

	// 4. Split-to-single transition: publishes info/commit-graph and leaves commit-graph-chain + .graph files for expiry!
	rBackSingle, err := st.Write(ctx, DefaultWriteOptions())
	if err != nil || rBackSingle.File == nil {
		t.Fatalf("Write(split->single): (%+v, %v)", rBackSingle, err)
	}
	if !slices.Contains(rBackSingle.Summary.LeftForExpiry, ChainFilePath) {
		t.Fatalf("expected %s in Summary.LeftForExpiry, got %v", ChainFilePath, rBackSingle.Summary.LeftForExpiry)
	}
	if _, err := localTree.Lstat(ctx, ChainFilePath); err != nil {
		t.Fatalf("split->single should leave commit-graph-chain for explicit Expire, got %v", err)
	}

	// 5. REQ-commit-graph-conversion-recheck: if info/commit-graph is replaced behind the lock before unlink,
	// conversion fails with *commitgraph.GraphReplacedError{Path: "info/commit-graph"} and cleans up new unreferenced layers!
	recheckRaw := newMemTree()
	_ = recheckRaw.PublishFile(ctx, SingleGraphPath, rSingle.File.Bytes(), filetree.WriteOptions{CreateParents: true})
	recheckFault := newFaultTree(recheckRaw)
	recheckFault.publishHook = func(path string) error {
		// Right as the new tip .graph layer is published, simulate an unlocked actor replacing info/commit-graph!
		if path != SingleGraphPath && path != SingleGraphLockPath && path != ChainFileLockPath && path != ChainFilePath {
			_ = recheckRaw.PublishFile(ctx, SingleGraphPath, rBackSingle.File.Bytes(), filetree.WriteOptions{CreateParents: true})
		}
		return nil
	}
	recheckStore, err := OpenTree(ctx, recheckFault, nil, object.SHA1, objs, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(recheckStore): %v", err)
	}
	var replacedErr *commitgraph.GraphReplacedError
	wRecheck := DefaultWriteOptions()
	wRecheck.Selection = commitgraph.SelectCommits
	wRecheck.Commits = []object.ID{c4.ID()}
	wRecheck.Split = commitgraph.SplitReplace
	if _, err := recheckStore.Write(ctx, wRecheck); !errors.As(err, &replacedErr) || replacedErr.Path != SingleGraphPath {
		t.Fatalf("conversion with replaced single file = %v, want *commitgraph.GraphReplacedError{Path: %q}", err, SingleGraphPath)
	}
	entriesAfterAbort, _ := recheckRaw.ReadDir(ctx, SplitGraphsDir)
	for _, e := range entriesAfterAbort {
		t.Fatalf("unexpected leftover file %s in %s after GraphReplacedError abort", e.Name, SplitGraphsDir)
	}

	// 6. REQ-commit-graph-alternate-readonly:
	// Both an alternate split chain and an alternate standalone info/commit-graph remain 100% untouched!
	altSplitRaw := newMemTree()
	altSplitWriter, _ := OpenTree(ctx, altSplitRaw, nil, object.SHA1, objs, nil, DefaultOptions())
	wAltSplit := DefaultWriteOptions()
	wAltSplit.Selection = commitgraph.SelectCommits
	wAltSplit.Commits = []object.ID{c2.ID()}
	wAltSplit.Split = commitgraph.SplitNoMerge
	altSplitRes, err := altSplitWriter.Write(ctx, wAltSplit)
	if err != nil {
		t.Fatalf("altSplitWriter.Write: %v", err)
	}
	altSplitSpy := newFaultTree(altSplitRaw)
	altSplitSpy.forbidMutate = true

	forkTree := newMemTree()
	forkStore, err := OpenTree(ctx, forkTree, []filetree.Reader{altSplitSpy}, object.SHA1, objs, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(forkStore): %v", err)
	}
	wFork := DefaultWriteOptions()
	wFork.Split = commitgraph.SplitReplace // Even SplitReplace MUST stop at non-local alternate layer!
	forkRes, err := forkStore.Write(ctx, wFork)
	if err != nil || forkRes.Chain == nil || forkRes.Chain.NumLayers() != 2 {
		t.Fatalf("forkStore.Write(SplitReplace over alternate chain) = (%+v, %v), want 2-layer chain", forkRes, err)
	}
	if forkRes.Chain.Layers()[0].Checksum() != altSplitRes.Chain.Layers()[0].Checksum() {
		t.Fatalf("expected base layer to remain alternate layer %s, got %s", altSplitRes.Chain.Layers()[0].Checksum(), forkRes.Chain.Layers()[0].Checksum())
	}
	if altSplitSpy.mutationCount() != 0 {
		t.Fatalf("alternate tree mutated %d times, want 0", altSplitSpy.mutationCount())
	}

	// Alternate with standalone info/commit-graph (not split): fork SplitMerge produces 1 self-contained local layer!
	altSingleRaw := newMemTree()
	_ = altSingleRaw.PublishFile(ctx, SingleGraphPath, rSingle.File.Bytes(), filetree.WriteOptions{CreateParents: true})
	altSingleSpy := newFaultTree(altSingleRaw)
	altSingleSpy.forbidMutate = true

	fork2Tree := newMemTree()
	fork2Store, _ := OpenTree(ctx, fork2Tree, []filetree.Reader{altSingleSpy}, object.SHA1, objs, nil, DefaultOptions())
	wFork2 := DefaultWriteOptions()
	wFork2.Split = commitgraph.SplitMerge
	wFork2.Append = true
	fork2Res, err := fork2Store.Write(ctx, wFork2)
	if err != nil || fork2Res.Chain == nil || fork2Res.Chain.NumLayers() != 1 || fork2Res.Chain.NumCommits() != 4 {
		t.Fatalf("fork2Store.Write(split over standalone alternate) = (%+v, %v)", fork2Res, err)
	}
	if altSingleSpy.mutationCount() != 0 {
		t.Fatalf("standalone alternate mutated %d times, want 0", altSingleSpy.mutationCount())
	}

	// 7. Single-to-split conversion over a stale/corrupt unreferenced graph-<checksum>.graph
	// overwrites the corrupt layer cleanly so Verify succeeds; and split no-op over local
	// standalone info/commit-graph reports File != nil and Chain == nil!
	staleConvTree := newMemTree()
	staleConvStore, _ := OpenTree(ctx, staleConvTree, nil, object.SHA1, objs, nil, DefaultOptions())
	wInitSingle := DefaultWriteOptions()
	wInitSingle.Selection = commitgraph.SelectCommits
	wInitSingle.Commits = []object.ID{c2.ID()}
	initSingleRes, err := staleConvStore.Write(ctx, wInitSingle)
	if err != nil {
		t.Fatalf("Write(initSingle): %v", err)
	}
	// Split no-op over standalone info/commit-graph (SelectCommits with empty Commits):
	// File is populated and Chain is nil!
	wSplitNoOp := DefaultWriteOptions()
	wSplitNoOp.Selection = commitgraph.SelectCommits
	wSplitNoOp.Commits = nil
	wSplitNoOp.Split = commitgraph.SplitNoMerge
	noOpSplitRes, err := staleConvStore.Write(ctx, wSplitNoOp)
	if err != nil || !noOpSplitRes.NoOp || noOpSplitRes.File == nil || noOpSplitRes.Chain != nil {
		t.Fatalf("split no-op over standalone file = (%+v, %v), want NoOp with File!=nil and Chain==nil", noOpSplitRes, err)
	}

	// Plant a stale corrupt file at LayerFilePath(initSingleRes.File.Checksum()) before converting to split!
	staleBaseRel := LayerFilePath(initSingleRes.File.Checksum())
	_ = staleConvTree.PublishFile(ctx, staleBaseRel, []byte("stale-corrupt-layer"), filetree.WriteOptions{CreateParents: true})
	wStaleConv := DefaultWriteOptions()
	wStaleConv.Selection = commitgraph.SelectCommits
	wStaleConv.Commits = []object.ID{c3.ID()}
	wStaleConv.Split = commitgraph.SplitNoMerge
	staleConvRes, err := staleConvStore.Write(ctx, wStaleConv)
	if err != nil || staleConvRes.Chain == nil || staleConvRes.Chain.NumLayers() != 2 {
		t.Fatalf("single->split over stale corrupt layer = (%+v, %v)", staleConvRes, err)
	}
	repAfterStaleConv, err := staleConvStore.Verify(ctx, commitgraph.DefaultVerifyOptions())
	if err != nil || !repAfterStaleConv.Clean() {
		t.Fatalf("Verify after overwriting stale corrupt layer = (%+v, %v), want Clean", repAfterStaleConv, err)
	}
}

func TestWriteCancellationAbandonCleanupAndOutcomeUnknown(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-publish-abandon",
		"REQ-commit-graph-publish-cancel",
		"REQ-commit-graph-outcomes",
	)

	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)
	c1 := persistTestCommit(t, objs, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "1"}})
	c2 := persistTestCommit(t, objs, 2000, []object.Commit{c1}, testFixtureCommitOpts{files: map[string]string{"b.txt": "2"}})

	// 1. REQ-commit-graph-publish-abandon: cancellation before first subject change removes newly staged .graph layer and .lock files.
	abandonTree := newMemTree()
	cancelCtx, cancel := context.WithCancel(ctx)
	abandonOpts := DefaultOptions()
	abandonOpts.beforeChainCommit = func() {
		cancel()
	}
	abandonStore, err := OpenTree(ctx, abandonTree, nil, object.SHA1, objs, nil, abandonOpts)
	if err != nil {
		t.Fatalf("OpenTree(abandonStore): %v", err)
	}
	wSplit := DefaultWriteOptions()
	wSplit.Split = commitgraph.SplitNoMerge
	if _, err := abandonStore.Write(cancelCtx, wSplit); !errors.Is(err, context.Canceled) {
		t.Fatalf("Write(cancelled before chain rename) = %v, want context.Canceled", err)
	}
	if entries, _ := abandonTree.ReadDir(ctx, SplitGraphsDir); len(entries) != 0 {
		t.Fatalf("expected 0 leftover files in %s after abandon, got %v", SplitGraphsDir, entries)
	}
	if _, err := abandonTree.Lstat(ctx, SingleGraphLockPath); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("expected SingleGraphLockPath cleaned up, got %v", err)
	}

	// 2. REQ-commit-graph-publish-abandon cleanup failure: when removing lock/temp fails on cancel,
	// report *object.StorageFailureError instead of context.Canceled!
	failCleanupBase := newMemTree()
	failCleanupTree := newFaultTree(failCleanupBase)
	cancelCtx2, cancel2 := context.WithCancel(ctx)
	failCleanupOpts := DefaultOptions()
	failCleanupOpts.beforeChainCommit = func() {
		failCleanupTree.mu.Lock()
		failCleanupTree.removeHook = func(path string) error {
			if path == SingleGraphLockPath {
				return &filetree.StorageFailureError{Path: path, Op: "remove", Err: errors.New("injected unlink failure")}
			}
			return nil
		}
		failCleanupTree.mu.Unlock()
		cancel2()
	}
	failCleanupStore, _ := OpenTree(ctx, failCleanupTree, nil, object.SHA1, objs, nil, failCleanupOpts)
	if _, err := failCleanupStore.Write(cancelCtx2, DefaultWriteOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Write with cleanup failure = %v, want object.ErrStorageFailure (not Canceled)", err)
	}

	// 3. REQ-commit-graph-publish-cancel: cancellation right after step 1 (info/commit-graph unlink)
	// in single-to-split conversion stops before step 2 (chain rename) and reports Removed: ["info/commit-graph"]!
	convCancelTree := newMemTree()
	seedStore, _ := OpenTree(ctx, convCancelTree, nil, object.SHA1, objs, nil, DefaultOptions())
	wSeed := DefaultWriteOptions()
	wSeed.Selection = commitgraph.SelectCommits
	wSeed.Commits = []object.ID{c1.ID()}
	if _, err := seedStore.Write(ctx, wSeed); err != nil {
		t.Fatalf("seed single write: %v", err)
	}

	convCtx, convCancel := context.WithCancel(ctx)
	convOpts := DefaultOptions()
	convOpts.afterSingleUnlink = func() {
		convCancel()
	}
	convStore, _ := OpenTree(ctx, convCancelTree, nil, object.SHA1, objs, nil, convOpts)
	wConv := DefaultWriteOptions()
	wConv.Selection = commitgraph.SelectCommits
	wConv.Commits = []object.ID{c2.ID()}
	wConv.Split = commitgraph.SplitNoMerge
	partialRes, convErr := convStore.Write(convCtx, wConv)
	if !errors.Is(convErr, context.Canceled) {
		t.Fatalf("conversion cancelled after step 1 err = %v, want context.Canceled", convErr)
	}
	if !slices.Equal(partialRes.Summary.Removed, []string{SingleGraphPath}) {
		t.Fatalf("partialRes.Summary.Removed = %v, want [%s]", partialRes.Summary.Removed, SingleGraphPath)
	}
	if _, err := convCancelTree.Lstat(ctx, ChainFilePath); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("expected step 2 chain publication skipped after step 1 cancel, got %v", err)
	}

	// 4. syncDir failure after publication rename surfaces *object.OutcomeUnknownError with RenameCompleted=true.
	unknownTree := newMemTree()
	unknownOpts := DefaultOptions()
	unknownOpts.syncDir = func(string) error {
		return errors.New("injected fsync dir error")
	}
	unknownStore, _ := OpenTree(ctx, unknownTree, nil, object.SHA1, objs, nil, unknownOpts)
	_, unknownErr := unknownStore.Write(ctx, DefaultWriteOptions())
	var unknownOU *object.OutcomeUnknownError
	if !errors.Is(unknownErr, object.ErrOutcomeUnknown) || !errors.As(unknownErr, &unknownOU) || !unknownOU.RenameCompleted {
		t.Fatalf("Write with post-rename syncDir error = %+v (%v), want OutcomeUnknownError{RenameCompleted: true}", unknownOU, unknownErr)
	}

	// 5. Preexisting identical graph-<tip-checksum>.graph is NOT overwritten (inode/mtime preserved)
	// and is NOT deleted on pre-commit cancellation!
	preTree := newMemTree()
	preBuilder, _ := OpenTree(ctx, newMemTree(), nil, object.SHA1, objs, nil, DefaultOptions())
	wPre := DefaultWriteOptions()
	wPre.Split = commitgraph.SplitNoMerge
	preBuilt, err := preBuilder.Write(ctx, wPre)
	if err != nil {
		t.Fatalf("preBuilder.Write: %v", err)
	}
	preTipRel := LayerFilePath(preBuilt.Chain.Layers()[0].Checksum())
	_ = preTree.PublishFile(ctx, preTipRel, preBuilt.Chain.Layers()[0].Bytes(), filetree.WriteOptions{
		ReadOnly:      true,
		CreateParents: true,
	})
	infoBeforePre, err := preTree.Lstat(ctx, preTipRel)
	if err != nil {
		t.Fatalf("Lstat(preTipRel): %v", err)
	}

	cancelPreCtx, cancelPre := context.WithCancel(ctx)
	preCancelOpts := DefaultOptions()
	preCancelOpts.beforeChainCommit = func() {
		cancelPre()
	}
	preCancelStore, _ := OpenTree(ctx, preTree, nil, object.SHA1, objs, nil, preCancelOpts)
	if _, err := preCancelStore.Write(cancelPreCtx, wPre); !errors.Is(err, context.Canceled) {
		t.Fatalf("preCancelStore.Write = %v, want context.Canceled", err)
	}
	infoAfterCancel, err := preTree.Lstat(ctx, preTipRel)
	if err != nil || !filetree.SameFile(infoBeforePre, infoAfterCancel) {
		t.Fatalf("preexisting identical layer was deleted or replaced on cancel: before=%+v after=%+v err=%v", infoBeforePre, infoAfterCancel, err)
	}

	// Completing the split write reuses the identical preexisting tip layer without rewriting it!
	preOKStore, _ := OpenTree(ctx, preTree, nil, object.SHA1, objs, nil, DefaultOptions())
	preOKRes, err := preOKStore.Write(ctx, wPre)
	if err != nil {
		t.Fatalf("preOKStore.Write: %v", err)
	}
	infoAfterOK, err := preTree.Lstat(ctx, preTipRel)
	if err != nil || !filetree.SameFile(infoBeforePre, infoAfterOK) {
		t.Fatalf("preexisting identical layer inode changed on split write: before=%+v after=%+v err=%v", infoBeforePre, infoAfterOK, err)
	}
	if slices.Contains(preOKRes.Summary.Written, preTipRel) {
		t.Fatalf("Summary.Written = %v, should not include untouched preexisting %s", preOKRes.Summary.Written, preTipRel)
	}

	// 6. `IgnoreExisting: true` rebuilds cleanly under `DamageError` even when a corrupt standalone
	// graph or split chain exists on disk, removing stale split chain files on standalone publication!
	dmgTree := newMemTree()
	_ = dmgTree.PublishFile(ctx, SingleGraphPath, []byte("corrupt-graph"), filetree.WriteOptions{CreateParents: true})
	_ = dmgTree.PublishFile(ctx, ChainFilePath, []byte("corrupt-chain\n"), filetree.WriteOptions{CreateParents: true})
	dmgOpts := DefaultOptions()
	dmgOpts.Damage = commitgraph.DamageError
	dmgOpts.DeferInitialDiscovery = true
	dmgStore, err := OpenTree(ctx, dmgTree, nil, object.SHA1, objs, nil, dmgOpts)
	if err != nil {
		t.Fatalf("OpenTree(DamageError): %v", err)
	}
	if _, err := dmgStore.Write(ctx, DefaultWriteOptions()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Write(IgnoreExisting=false) under DamageError = %v, want object.ErrCorrupt", err)
	}
	ignoreOpts := DefaultWriteOptions()
	ignoreOpts.IgnoreExisting = true
	ignoreRes, err := dmgStore.Write(ctx, ignoreOpts)
	if err != nil || ignoreRes.File == nil {
		t.Fatalf("Write(IgnoreExisting=true) under DamageError = (%+v, %v)", ignoreRes, err)
	}
	if _, err := dmgTree.Lstat(ctx, ChainFilePath); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("expected stale split chain directory removed on IgnoreExisting standalone write, got %v", err)
	}

	// 7. Split write (`SplitMerge`) with `IgnoreExisting: true` removes corrupt `info/commit-graph` and
	// orphaned `.graph` files outside `activeChainLayerPaths`, AND on a 0-commit (`NoOp`) repo removes all corrupt graph artifacts!
	_ = dmgTree.PublishFile(ctx, SingleGraphPath, []byte("corrupt-single"), filetree.WriteOptions{CreateParents: true})
	orphanLayer := SplitGraphsDir + "/graph-0000000000000000000000000000000000000000.graph"
	_ = dmgTree.PublishFile(ctx, orphanLayer, []byte("corrupt-orphan-layer"), filetree.WriteOptions{CreateParents: true})
	splitIgnoreOpts := DefaultWriteOptions()
	splitIgnoreOpts.Split = commitgraph.SplitMerge
	splitIgnoreOpts.IgnoreExisting = true
	splitIgnoreRes, err := dmgStore.Write(ctx, splitIgnoreOpts)
	if err != nil || splitIgnoreRes.Chain == nil {
		t.Fatalf("Write(SplitMerge, IgnoreExisting=true) = (%+v, %v)", splitIgnoreRes, err)
	}
	if _, err := dmgTree.Lstat(ctx, SingleGraphPath); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("expected SingleGraphPath removed on SplitMerge IgnoreExisting write, got %v", err)
	}
	if _, err := dmgTree.Lstat(ctx, orphanLayer); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("expected orphan .graph layer removed on SplitMerge IgnoreExisting write, got %v", err)
	}

	emptyObjs := newTestMemObjectStore(object.SHA1)
	emptyGraphTree := newMemTree()
	_ = emptyGraphTree.PublishFile(ctx, SingleGraphPath, []byte("corrupt-empty-single"), filetree.WriteOptions{CreateParents: true})
	_ = emptyGraphTree.PublishFile(ctx, orphanLayer, []byte("corrupt-empty-layer"), filetree.WriteOptions{CreateParents: true})
	emptyDmgStore, err := OpenTree(ctx, emptyGraphTree, nil, object.SHA1, emptyObjs, nil, dmgOpts)
	if err != nil {
		t.Fatalf("OpenTree(emptyDmgStore): %v", err)
	}
	emptyNoOpRes, err := emptyDmgStore.Write(ctx, splitIgnoreOpts)
	if err != nil || !emptyNoOpRes.NoOp || len(emptyNoOpRes.Summary.Removed) != 2 {
		t.Fatalf("Write(SplitMerge, IgnoreExisting=true, 0 commits) = (%+v, %v), want NoOp with 2 removed files", emptyNoOpRes, err)
	}

	// 8. Post-commit `IgnoreExisting` cleanup failure uses non-cancelled context and returns
	// the populated `WriteResult` (`Chain != nil` + `Summary.Written`) alongside `ErrStorageFailure`.
	postCleanupBase := newMemTree()
	_ = postCleanupBase.PublishFile(ctx, orphanLayer, []byte("corrupt-orphan-after-commit"), filetree.WriteOptions{CreateParents: true})
	postCleanupFault := newFaultTree(postCleanupBase)
	postCancelCtx, postCancel := context.WithCancel(ctx)
	postCleanupFault.removeHook = func(path string) error {
		if path == orphanLayer {
			postCancel()
			return &filetree.StorageFailureError{Path: path, Op: "remove", Err: errors.New("injected post-commit orphan unlink failure")}
		}
		return nil
	}
	postCleanupStore, err := OpenTree(ctx, postCleanupFault, nil, object.SHA1, objs, nil, dmgOpts)
	if err != nil {
		t.Fatalf("OpenTree(postCleanupStore): %v", err)
	}
	postRes, postErr := postCleanupStore.Write(postCancelCtx, splitIgnoreOpts)
	if !errors.Is(postErr, object.ErrStorageFailure) {
		t.Fatalf("post-commit IgnoreExisting cleanup err = %v, want object.ErrStorageFailure (not Canceled)", postErr)
	}
	if postRes.Chain == nil || len(postRes.Summary.Written) == 0 {
		t.Fatalf("expected populated WriteResult alongside post-commit cleanup error, got %+v", postRes)
	}
}
