package idxfile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSharedIndexReadCacheFallbackAndCorruption(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-file-split-read",
		"REQ-index-file-split-check",
	)

	ctx := context.Background()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustFileTestID(t, object.SHA1, "3333333333333333333333333333333333333333")

	gitDir := t.TempDir()
	var validatorCalls atomic.Int64

	store, err := Open(ctx, gitDir, object.SHA1, Options{
		SplitIndex:      true,
		MaxSplitPercent: 50,
		Validator: index.EntryValidatorFunc(func(string, object.Mode, index.Stage) error {
			validatorCalls.Add(1)
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Write a 4-entry split index so sharedindex.<hex> holds 4 entries.
	baseSnap, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex empty: %v", err)
	}
	idx0 := index.New(object.SHA1)
	for _, p := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
		_ = idx0.Set(index.Entry{Path: p, Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	}
	snap1, err := store.ReplaceIndex(ctx, baseSnap, idx0)
	if err != nil {
		t.Fatalf("ReplaceIndex(idx0): %v", err)
	}

	sharedNames := listSharedIndexNames(t, gitDir)
	if len(sharedNames) != 1 {
		t.Fatalf("expected 1 sharedindex file, got %v", sharedNames)
	}
	sharedName := sharedNames[0]

	sharedID, err := object.ParseID(object.SHA1, sharedName[len(sharedIndexPrefix):])
	if err != nil {
		t.Fatalf("ParseID sharedName: %v", err)
	}

	// Repeated readSharedIndex hits sharedCache directly with 0 dirc.Decode validator calls.
	validatorCalls.Store(0)
	cachedShared, err := store.readSharedIndex(ctx, sharedID)
	if err != nil {
		t.Fatalf("readSharedIndex cached: %v", err)
	}
	if got := validatorCalls.Load(); got != 0 {
		t.Fatalf("expected 0 validator calls on cached readSharedIndex, got %d", got)
	}
	if cachedShared.EntryCount() != 4 {
		t.Fatalf("cachedShared EntryCount = %d, want 4", cachedShared.EntryCount())
	}

	// Repeated ReadIndex hits both index cache and sharedindex cache (0 dirc.Decode validator calls;
	// only MergeSplit's 4 merged-entry validations run, vs 8 on a cold read).
	validatorCalls.Store(0)
	read1, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex cached: %v", err)
	}
	if got := validatorCalls.Load(); got != 4 {
		t.Fatalf("expected 4 MergeSplit validator calls (0 sharedindex decode calls) on cached split ReadIndex, got %d", got)
	}

	// Mutating caller's Snapshot.Index must not pollute cached shared index.
	_ = read1.Index.Set(index.Entry{Path: "mutated.txt", Mode: object.ModeRegular, ID: id3, Stage: index.StageMerged})
	read2, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex after caller mutation: %v", err)
	}
	if _, ok := read2.Index.EntryStage("mutated.txt", index.StageMerged); ok {
		t.Fatalf("caller mutation leaked into cached snapshot")
	}

	// Perform an incremental delta write (1 of 4 = 25% <= 50%): local index changes,
	// while sharedindex.<hex> remains unchanged and stays cached on subsequent reads.
	nextDelta := snap1.Index.Clone()
	_ = nextDelta.Set(index.Entry{Path: "d.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	if _, err := store.ReplaceIndex(ctx, snap1, nextDelta); err != nil {
		t.Fatalf("ReplaceIndex incremental: %v", err)
	}
	if got := listSharedIndexNames(t, gitDir); !slices.Equal(got, sharedNames) {
		t.Fatalf("expected sharedindex list unchanged %v, got %v", sharedNames, got)
	}

	// Open a second reader to verify cold read decodes sharedindex once, then reuses sharedCache
	// even if local index is rewritten externally as another delta against the same sharedindex.
	reader, err := Open(ctx, gitDir, object.SHA1, Options{
		Validator: index.EntryValidatorFunc(func(path string, _ object.Mode, _ index.Stage) error {
			if path == "a.txt" || path == "b.txt" || path == "c.txt" {
				validatorCalls.Add(1)
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Open reader: %v", err)
	}
	defer func() { _ = reader.Close() }()

	validatorCalls.Store(0)
	if _, err := reader.ReadIndex(ctx); err != nil {
		t.Fatalf("reader cold ReadIndex: %v", err)
	}
	if got := validatorCalls.Load(); got == 0 {
		t.Fatalf("expected cold reader to decode sharedindex.<hex>")
	}

	// Rewrite local index with an added entry "e.txt" (still referencing same sharedindex.<hex>).
	snapBeforeAdd, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex before add: %v", err)
	}
	nextAdd := snapBeforeAdd.Index.Clone()
	_ = nextAdd.Set(index.Entry{Path: "e.txt", Mode: object.ModeRegular, ID: id3, Stage: index.StageMerged})
	if _, err := store.ReplaceIndex(ctx, snapBeforeAdd, nextAdd); err != nil {
		t.Fatalf("ReplaceIndex add e.txt: %v", err)
	}

	afterAddSnap, err := reader.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("reader ReadIndex after add: %v", err)
	}
	if !afterAddSnap.Index.EqualValue(nextAdd) {
		t.Fatalf("reader merged index mismatch after incremental delta")
	}

	// Fallback lookup: when Dir differs from SharedDir and sharedindex.<hex> is absent in SharedDir
	// but present beside FileName in Dir, readSharedIndex falls back to Dir.
	emptySharedDir := t.TempDir()
	emptySharedTree, err := filetree.OpenOS(emptySharedDir, filetree.OSOptions{})
	if err != nil {
		t.Fatalf("OpenOS emptySharedDir: %v", err)
	}
	defer func() { _ = emptySharedTree.Close() }()
	altIndexDir := t.TempDir()
	sharedBytes, err := os.ReadFile(filepath.Join(gitDir, sharedName))
	if err != nil {
		t.Fatalf("ReadFile shared: %v", err)
	}
	localBytes, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatalf("ReadFile local: %v", err)
	}
	if err := os.WriteFile(filepath.Join(altIndexDir, sharedName), sharedBytes, 0o644); err != nil {
		t.Fatalf("WriteFile alt shared: %v", err)
	}
	if err := os.WriteFile(filepath.Join(altIndexDir, "alt.index"), localBytes, 0o644); err != nil {
		t.Fatalf("WriteFile alt.index: %v", err)
	}

	altStore, err := Open(ctx, altIndexDir, object.SHA1, Options{
		FileName:   "alt.index",
		SharedTree: emptySharedTree,
	})
	if err != nil {
		t.Fatalf("Open altStore: %v", err)
	}
	defer func() { _ = altStore.Close() }()

	altSnap, err := altStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("altStore.ReadIndex fallback: %v", err)
	}
	if !altSnap.Index.EqualValue(nextAdd) {
		t.Fatalf("altStore fallback index mismatch")
	}

	// Corrupt sharedindex.<hex> by replacing it with SkipHash=true bytes -> ErrCorrupt naming sharedName.
	skipHashBytes, err := dirc.Encode(idx0, dirc.EncodeOptions{SkipHash: true})
	if err != nil {
		t.Fatalf("Encode skipHash shared: %v", err)
	}
	if err := os.WriteFile(filepath.Join(altIndexDir, sharedName), skipHashBytes, 0o644); err != nil {
		t.Fatalf("WriteFile skipHash shared: %v", err)
	}
	_, err = altStore.ReadIndex(ctx)
	if !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for SkipHash sharedindex, got %v", err)
	}
	var ce *index.CorruptError
	if !errors.As(err, &ce) || ce.File != sharedName {
		t.Fatalf("expected CorruptError{File: %q}, got %+v (%v)", sharedName, ce, err)
	}

	// Remove sharedindex.<hex> completely -> ErrStorageFailure naming sharedName.
	if err := os.Remove(filepath.Join(altIndexDir, sharedName)); err != nil {
		t.Fatalf("Remove shared: %v", err)
	}
	_, err = altStore.ReadIndex(ctx)
	if !errors.Is(err, index.ErrStorageFailure) {
		t.Fatalf("expected ErrStorageFailure for missing sharedindex, got %v", err)
	}
	var sfe *index.StorageFailureError
	if !errors.As(err, &sfe) || sfe.Path != sharedName {
		t.Fatalf("expected StorageFailureError{Path: %q}, got %+v (%v)", sharedName, sfe, err)
	}
}

func TestSplitIndexPreservesSparseDirsWhenUnwrapped(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")
	treeID := mustFileTestID(t, object.SHA1, "3333333333333333333333333333333333333333")

	dir := t.TempDir()
	store, err := Open(ctx, dir, object.SHA1, Options{
		SplitIndex:      true,
		MaxSplitPercent: 100,
		WriteCacheTree:  true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	snap0, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex(0): %v", err)
	}

	sparseIdx := index.New(object.SHA1)
	_ = sparseIdx.Set(index.Entry{
		Path:  "cone/in.txt",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: index.StageMerged,
	})
	if _, err := sparseIdx.SetWithOptions(index.Entry{
		Path:  "outside/",
		Mode:  object.ModeDir,
		ID:    treeID,
		Stage: index.StageMerged,
		Flags: index.Flags{SkipWorktree: true},
	}, index.SetOptions{AllowSparseDir: true}); err != nil {
		t.Fatalf("SetWithOptions sparse dir: %v", err)
	}

	// First split write with unexpanded 040000 sdir entry publishes sharedindex.<hex>.
	snap1, err := store.ReplaceIndex(ctx, snap0, sparseIdx)
	if err != nil {
		t.Fatalf("ReplaceIndex(sparseIdx): %v", err)
	}
	if !snap1.Index.HasSparseDirs() {
		t.Fatalf("expected HasSparseDirs=true in snap1")
	}

	// Second split write with MaxSplitPercent=100 skips DiffSplit when sparse dirs are present,
	// rolling a fresh sharedindex.<hex> cleanly without replacement mode errors.
	nextSparse := snap1.Index.Clone()
	_ = nextSparse.Set(index.Entry{
		Path:  "cone/in.txt",
		Mode:  object.ModeRegular,
		ID:    id2,
		Stage: index.StageMerged,
	})
	snap2, err := store.ReplaceIndex(ctx, snap1, nextSparse)
	if err != nil {
		t.Fatalf("ReplaceIndex(nextSparse): %v", err)
	}
	readBack, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex(after): %v", err)
	}
	if !readBack.Index.HasSparseDirs() || !readBack.Index.EqualValue(snap2.Index) {
		t.Fatalf("expected preserved 040000 sparse-dir entries across split-index writes")
	}
}

func TestPruneSharedIndexes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustFileTestID(t, object.SHA1, "3333333333333333333333333333333333333333")

	memTree := filetree.NewMem(filetree.MemOptions{})
	store, err := OpenTree(ctx, memTree, object.SHA1, Options{
		SplitIndex:      true,
		MaxSplitPercent: 0, // always roll over a new sharedindex.<hex>
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Prune on empty store succeeds with nil slice.
	pruned0, err := store.PruneSharedIndexes(ctx, time.Now())
	if err != nil || len(pruned0) != 0 {
		t.Fatalf("PruneSharedIndexes on empty store = (%v, %v)", pruned0, err)
	}

	writeEntry := func(oid object.ID) {
		snap, rErr := store.ReadIndex(ctx)
		if rErr != nil {
			t.Fatalf("ReadIndex: %v", rErr)
		}
		next := index.New(object.SHA1)
		_ = next.Set(index.Entry{Path: "f.txt", Mode: object.ModeRegular, ID: oid, Stage: index.StageMerged})
		if _, rErr := store.ReplaceIndex(ctx, snap, next); rErr != nil {
			t.Fatalf("ReplaceIndex: %v", rErr)
		}
	}

	// Produce 3 distinct sharedindex.<hex> files; the 3rd is active.
	writeEntry(id1)
	entries1, _ := memTree.ReadDir(ctx, "")
	var firstShared string
	for _, e := range entries1 {
		if e.Name != "index" {
			firstShared = e.Name
		}
	}

	writeEntry(id2)
	entries2, _ := memTree.ReadDir(ctx, "")
	var secondShared string
	for _, e := range entries2 {
		if e.Name != "index" && e.Name != firstShared {
			secondShared = e.Name
		}
	}

	writeEntry(id3)
	entries3, _ := memTree.ReadDir(ctx, "")
	var activeShared string
	for _, e := range entries3 {
		if e.Name != "index" && e.Name != firstShared && e.Name != secondShared {
			activeShared = e.Name
		}
	}

	// Also plant non-matching files that PruneSharedIndexes must ignore.
	if err := memTree.PublishFile(ctx, "sharedindex.not-a-hex", []byte("keep"), filetree.WriteOptions{}); err != nil {
		t.Fatalf("PublishFile non-hex: %v", err)
	}
	if err := memTree.PublishFile(ctx, firstShared+".lock", []byte("lock"), filetree.WriteOptions{}); err != nil {
		t.Fatalf("PublishFile .lock: %v", err)
	}

	t0 := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	// firstShared: expired (t0 - 2h)
	// secondShared: fresh (t0 + 2h)
	// activeShared: expired (t0 - 5h) — MUST STILL BE PRESERVED because active!
	_, _ = memTree.SetModTime(ctx, firstShared, t0.Add(-2*time.Hour))
	_, _ = memTree.SetModTime(ctx, secondShared, t0.Add(2*time.Hour))
	_, _ = memTree.SetModTime(ctx, activeShared, t0.Add(-5*time.Hour))
	_, _ = memTree.SetModTime(ctx, "sharedindex.not-a-hex", t0.Add(-5*time.Hour))
	_, _ = memTree.SetModTime(ctx, firstShared+".lock", t0.Add(-5*time.Hour))

	// Cancelled context fails before touching files.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.PruneSharedIndexes(cancelledCtx, t0); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	pruned, err := store.PruneSharedIndexes(ctx, t0)
	if err != nil {
		t.Fatalf("PruneSharedIndexes(t0): %v", err)
	}
	if !slices.Equal(pruned, []string{firstShared}) {
		t.Fatalf("pruned = %v, want [%s]", pruned, firstShared)
	}

	// Even with a far-future expireBefore, activeShared MUST NOT be pruned, while secondShared IS pruned.
	prunedFuture, err := store.PruneSharedIndexes(ctx, t0.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("PruneSharedIndexes(future): %v", err)
	}
	if !slices.Equal(prunedFuture, []string{secondShared}) {
		t.Fatalf("prunedFuture = %v, want [%s]", prunedFuture, secondShared)
	}

	// Store remains readable because activeShared was preserved.
	snapAfter, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex after prune: %v", err)
	}
	gotEntry, ok := snapAfter.Index.EntryStage("f.txt", index.StageMerged)
	if !ok || gotEntry.ID != id3 {
		t.Fatalf("unexpected entry after prune: %+v (ok=%v)", gotEntry, ok)
	}

	// Non-hex and .lock files were left untouched.
	if _, err := memTree.Lstat(ctx, "sharedindex.not-a-hex"); err != nil {
		t.Fatalf("expected sharedindex.not-a-hex untouched: %v", err)
	}
	if _, err := memTree.Lstat(ctx, firstShared+".lock"); err != nil {
		t.Fatalf("expected %s.lock untouched: %v", firstShared, err)
	}

	// Closed store rejects PruneSharedIndexes.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := store.PruneSharedIndexes(ctx, t0); !errors.Is(err, index.ErrStorageFailure) {
		t.Fatalf("expected ErrStorageFailure after Close, got %v", err)
	}
}

func TestPruneSharedIndexesAttachesCorruptFileFromExtensionDecoder(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	memTree := filetree.NewMem(filetree.MemOptions{})

	customSig := dirc.ExtensionSignatureFromBytes([4]byte{'X', 'B', 'A', 'D'})
	rawBytes, err := dirc.Encode(index.New(object.SHA1), dirc.EncodeOptions{
		Version: 2,
		ExtraExtensions: []dirc.Extension{
			dirc.RawExtension{Sig: customSig, Payload: []byte("bad")},
		},
	})
	if err != nil {
		t.Fatalf("Encode with custom extension: %v", err)
	}
	if err := memTree.PublishFile(ctx, "custom.index", rawBytes, filetree.WriteOptions{}); err != nil {
		t.Fatalf("PublishFile: %v", err)
	}

	store, err := OpenTree(ctx, memTree, object.SHA1, Options{
		FileName: "custom.index",
		ExtensionDecoders: map[dirc.ExtensionSignature]dirc.ExtensionDecoder{
			customSig: dirc.ExtensionDecoderFunc(func(dirc.ExtensionSignature, []byte, object.Format) (dirc.Extension, error) {
				// Wrapped *index.CorruptError with empty File exercises attachCorruptFileIfEmpty in readDecodedWithWait.
				return nil, fmt.Errorf("custom extension failed: %w", &index.CorruptError{
					Offset: 20,
					Reason: "malformed XBAD payload",
				})
			}),
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	for name, op := range map[string]func() error{
		"ReadIndex": func() error {
			_, rErr := store.ReadIndex(ctx)
			return rErr
		},
		"LockIndex": func() error {
			l, lErr := store.LockIndex(ctx, 0)
			if l != nil {
				_ = l.Rollback()
			}
			return lErr
		},
		"PruneSharedIndexes": func() error {
			_, pErr := store.PruneSharedIndexes(ctx, time.Now())
			return pErr
		},
	} {
		gotErr := op()
		var ce *index.CorruptError
		if !errors.Is(gotErr, index.ErrCorrupt) || !errors.As(gotErr, &ce) || ce.File != "custom.index" {
			t.Fatalf("%s: expected CorruptError{File: \"custom.index\"}, got %+v (%v)", name, ce, gotErr)
		}
	}
}

func TestSharedIndexRolloverThresholdPropertyRapid(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")

	rapid.Check(t, func(t *rapid.T) {
		maxPct := rapid.SampledFrom([]int{0, 20, 50, 100}).Draw(t, "maxPct")
		var publishCount int
		memTree := filetree.NewMem(filetree.MemOptions{})
		store, err := OpenTree(ctx, memTree, object.SHA1, Options{
			SplitIndex:      true,
			MaxSplitPercent: maxPct,
			afterSharedPublish: func(string) {
				publishCount++
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = store.Close() }()

		// Seed initial 5-entry index (always publishes 1 shared index).
		snap0, err := store.ReadIndex(ctx)
		if err != nil {
			t.Fatalf("ReadIndex(0): %v", err)
		}
		baseIdx := index.New(object.SHA1)
		paths := []string{"p0.txt", "p1.txt", "p2.txt", "p3.txt", "p4.txt"}
		for _, p := range paths {
			_ = baseIdx.Set(index.Entry{Path: p, Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
		}
		snap1, err := store.ReplaceIndex(ctx, snap0, baseIdx)
		if err != nil {
			t.Fatalf("ReplaceIndex(base): %v", err)
		}
		if publishCount != 1 {
			t.Fatalf("publishCount after initial write = %d, want 1", publishCount)
		}

		// Mutate k of the 5 entries and optionally add 1 entry.
		mutateCount := rapid.IntRange(0, 5).Draw(t, "mutateCount")
		addExtra := rapid.Bool().Draw(t, "addExtra")
		next := snap1.Index.Clone()
		for i := range mutateCount {
			_ = next.Set(index.Entry{Path: paths[i], Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
		}
		if addExtra {
			_ = next.Set(index.Entry{Path: "p5.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
		}

		publishCount = 0
		snap2, err := store.ReplaceIndex(ctx, snap1, next)
		if err != nil {
			t.Fatalf("ReplaceIndex(next): %v", err)
		}
		if !snap2.Index.EqualValue(next) {
			t.Fatalf("committed snapshot mismatch")
		}

		localCount := mutateCount
		if addExtra {
			localCount++
		}
		wantRollover := maxPct == 0 || (maxPct < 100 && int64(next.EntryCount())*int64(maxPct) < int64(localCount)*100)
		wantPublishes := 0
		if wantRollover {
			wantPublishes = 1
		}
		if publishCount != wantPublishes {
			t.Fatalf("publishCount = %d, want %d (maxPct=%d total=%d localCount=%d)",
				publishCount, wantPublishes, maxPct, next.EntryCount(), localCount)
		}

		readBack, err := store.ReadIndex(ctx)
		if err != nil {
			t.Fatalf("ReadIndex(after): %v", err)
		}
		if !readBack.Index.EqualValue(next) {
			t.Fatalf("ReadIndex mismatch after split write")
		}
	})
}

type uncomparableHookTree struct {
	filetree.Tree
	onOp func(string) // func field makes the struct value uncomparable in Go
}

type taggedTreeWrapper struct {
	filetree.Tree
	tag string
}

func TestSharedCacheWithUncomparableTreeValues(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")

	sharedMem := filetree.NewMem(filetree.MemOptions{})
	indexMem := filetree.NewMem(filetree.MemOptions{})
	var ops int
	sharedHook := taggedTreeWrapper{
		Tree: uncomparableHookTree{Tree: sharedMem, onOp: func(string) { ops++ }},
		tag:  "shared",
	}
	indexHook := taggedTreeWrapper{
		Tree: uncomparableHookTree{Tree: indexMem, onOp: func(string) { ops++ }},
		tag:  "index",
	}

	store, err := OpenTree(ctx, indexHook, object.SHA1, Options{
		SharedTree:      sharedHook,
		SplitIndex:      true,
		MaxSplitPercent: 80,
	})
	if err != nil {
		t.Fatalf("Open with uncomparable Tree values: %v", err)
	}
	defer func() { _ = store.Close() }()

	snap0, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex(initial): %v", err)
	}

	idx1 := index.New(object.SHA1)
	_ = idx1.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	_ = idx1.Set(index.Entry{Path: "b.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	snap1, err := store.ReplaceIndex(ctx, snap0, idx1)
	if err != nil {
		t.Fatalf("ReplaceIndex(idx1): %v", err)
	}

	// Second ReadIndex hits lookupSharedCache without panicking on uncomparable Tree interface values.
	read1, err := store.ReadIndex(ctx)
	if err != nil || !read1.Index.EqualValue(idx1) {
		t.Fatalf("ReadIndex(cached) = (%+v, %v)", read1, err)
	}

	// Incremental delta ReplaceIndex reuses cached shared index without rollover or panic.
	idx2 := snap1.Index.Clone()
	_ = idx2.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	snap2, err := store.ReplaceIndex(ctx, snap1, idx2)
	if err != nil || !snap2.Index.EqualValue(idx2) {
		t.Fatalf("ReplaceIndex(delta) = (%+v, %v)", snap2, err)
	}

	lease, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("LockIndex: %v", err)
	}
	if !lease.Snapshot().Index.EqualValue(idx2) {
		t.Fatalf("LockIndex snapshot mismatch")
	}
	_ = lease.Rollback()
}
