package idxfile

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestFileStorePrecedenceAndOptimisticReplacement(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-snapshot",
		"REQ-index-replace",
		"REQ-index-replace-exclusive",
		"REQ-index-replace-optimistic",
		"REQ-index-replace-evidence",
		"REQ-index-replace-durable",
		"REQ-index-replace-crash",
		"REQ-index-read-no-write",
		"REQ-index-outcomes",
		"REQ-index-truthful",
		"REQ-index-kinds",
		"REQ-index-cancel",
		"REQ-index-live",
		"REQ-index-file-inputs",
		"REQ-index-file-version-write",
		"REQ-index-file-index-exclusion",
		"REQ-index-file-wait",
		"REQ-index-file-snapshot-token",
		"REQ-index-file-replaced-check",
		"REQ-index-file-replacement-evidence",
		"REQ-index-file-index-publish",
		"REQ-index-file-index-name-durable",
		"REQ-index-file-record-read",
		"REQ-index-file-no-index",
		"REQ-index-file-abandon",
		"REQ-index-file-late-failure",
		"REQ-index-file-late-cancel",
		"REQ-index-file-success",
		"REQ-index-file-outcomes",
		"REQ-index-file-error-kinds",
		"REQ-index-file-precedence",
		"REQ-index-file-live",
		"REQ-index-file-no-private-sidecars",
	)

	ctx := context.Background()
	dir := t.TempDir()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")

	// 1. Precedence: already-cancelled context before option validation or storage access.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Open(cancelledCtx, dir, object.SHA1, Options{Version: 99}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled before option validation on Open, got %v", err)
	}
	if _, err := OpenTree(cancelledCtx, nil, object.FormatUnset, Options{Version: 99}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled before option validation on OpenTree, got %v", err)
	}

	// 2. Option validation before taking locks, plus zero-value &Store{} guard.
	badOSTree, err := filetree.OpenOS(dir, filetree.OSOptions{})
	if err != nil {
		t.Fatalf("OpenOS: %v", err)
	}
	defer func() { _ = badOSTree.Close() }()
	badStore := &Store{
		opts: Options{
			Version: 99,
		},
		format:     object.SHA1,
		tree:       badOSTree,
		sharedTree: badOSTree,
	}
	if _, err := badStore.LockIndex(ctx, 0); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption before lock, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("index.lock must not be created when options are invalid")
	}
	if _, err := (&Store{}).ReadIndex(ctx); !errors.Is(err, index.ErrStorageFailure) {
		t.Fatalf("zero Store ReadIndex = %v, want ErrStorageFailure", err)
	}

	opts := DefaultOptions()
	opts.WaitBound = 50 * time.Millisecond

	store, err := Open(ctx, dir, object.SHA1, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	if store.WaitBound() != 50*time.Millisecond {
		t.Fatalf("WaitBound() = %v, want 50ms", store.WaitBound())
	}

	snap0, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex absent: %v", err)
	}
	if snap0.Present || snap0.Index.EntryCount() != 0 {
		t.Fatalf("expected Present=false and empty entries for absent index (REQ-index-file-no-index)")
	}

	// Forged Present=true snapshot when index file does not exist must fail with ErrReplaced.
	forgedPresent := index.Snapshot{Index: index.New(object.SHA1), Present: true}
	if _, err := store.ReplaceIndex(ctx, forgedPresent, index.New(object.SHA1)); !errors.Is(err, index.ErrReplaced) {
		t.Fatalf("expected ErrReplaced for forged Present=true when index is absent, got %v", err)
	}

	idx1 := index.New(object.SHA1)
	_, _ = idx1.SetStat(index.Entry{
		Path:  "src/main.go",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: 42, MTimeSec: 1000},
	}, false)
	snap1, err := store.ReplaceIndex(ctx, snap0, idx1)
	if err != nil {
		t.Fatalf("ReplaceIndex idx1: %v", err)
	}
	if !snap1.Present || !snap1.Index.EqualValue(idx1) {
		t.Fatalf("snap1 mismatch")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "index" {
		t.Fatalf("unexpected files in dir: %v", entries)
	}

	// Re-encoding the same index value on disk as version 4 must not break optimistic replacement.
	v4Bytes, err := dirc.Encode(idx1, dirc.EncodeOptions{Version: 4, SkipHash: true})
	if err != nil {
		t.Fatalf("Encode v4: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index"), v4Bytes, 0o644); err != nil {
		t.Fatalf("WriteFile v4: %v", err)
	}

	idx2 := idx1.Clone()
	_, _ = idx2.SetStat(index.Entry{
		Path:  "src/util.go",
		Mode:  object.ModeRegular,
		ID:    id2,
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: 84, MTimeSec: 2000},
	}, false)
	snap2, err := store.ReplaceIndex(ctx, snap1, idx2)
	if err != nil {
		t.Fatalf("expected ReplaceIndex to succeed across equivalent v2/v4 encoding, got %v", err)
	}

	// Changing cached Stat on disk must fail optimistic replacement with ErrReplaced.
	idxModifiedStat := idx2.Clone()
	_, _ = idxModifiedStat.SetStat(index.Entry{
		Path:  "src/main.go",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: 999, MTimeSec: 1000},
	}, false)
	modBytes, err := dirc.Encode(idxModifiedStat, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("Encode modBytes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index"), modBytes, 0o644); err != nil {
		t.Fatalf("WriteFile modBytes: %v", err)
	}
	if _, err := store.ReplaceIndex(ctx, snap2, idx1); !errors.Is(err, index.ErrReplaced) {
		t.Fatalf("expected ErrReplaced when on-disk Stat changed, got %v", err)
	}

	// Late failure after rename reports ErrOutcomeUnknown with RenameCompleted=true.
	lateFailStore, err := Open(ctx, dir, object.SHA1, Options{
		syncDir: func(string) error {
			return errors.New("simulated directory fsync error")
		},
	})
	if err != nil {
		t.Fatalf("Open lateFailStore: %v", err)
	}
	defer func() { _ = lateFailStore.Close() }()

	curSnap, err := lateFailStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex curSnap: %v", err)
	}
	var unknownErr *index.OutcomeUnknownError
	if _, err := lateFailStore.ReplaceIndex(ctx, curSnap, curSnap.Index); !errors.Is(err, index.ErrOutcomeUnknown) || !errors.As(err, &unknownErr) {
		t.Fatalf("expected ErrOutcomeUnknown on post-rename syncDir failure, got %v", err)
	}
	if !unknownErr.RenameCompleted || unknownErr.Path != "index" {
		t.Fatalf("unexpected OutcomeUnknownError: %+v", unknownErr)
	}
}

func TestFileStorePreservesSparseDirectoryEntriesAndCustomFileName(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")
	treeID := mustFileTestID(t, object.SHA1, "3333333333333333333333333333333333333333")

	store, err := Open(ctx, dir, object.SHA1, Options{
		FileName:       "custom.index",
		WriteCacheTree: true,
	})
	if err != nil {
		t.Fatalf("Open custom FileName: %v", err)
	}
	defer func() { _ = store.Close() }()

	snap0, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex absent custom: %v", err)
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

	// 1. ReplaceIndex writes sparse-dir entries without needing an ObjectReader.
	snap1, err := store.ReplaceIndex(ctx, snap0, sparseIdx)
	if err != nil {
		t.Fatalf("ReplaceIndex sparseIdx: %v", err)
	}
	if !snap1.Index.HasSparseDirs() || snap1.Index.EntryCount() != 2 {
		t.Fatalf("expected preserved sparse dirs in snap1, got HasSparseDirs=%v count=%d", snap1.Index.HasSparseDirs(), snap1.Index.EntryCount())
	}
	if _, err := os.Stat(filepath.Join(dir, "custom.index")); err != nil {
		t.Fatalf("expected custom.index on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "index")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default index file must not exist when FileName=custom.index")
	}

	// 2. ReadIndex decodes sdir entries as-is without requiring an ObjectReader.
	reopened, err := Open(ctx, dir, object.SHA1, Options{
		FileName:       "custom.index",
		WriteCacheTree: true,
	})
	if err != nil {
		t.Fatalf("Open reopened: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	snapRead, err := reopened.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("reopened.ReadIndex: %v", err)
	}
	if !snapRead.Index.HasSparseDirs() || !snapRead.Index.EqualValue(sparseIdx) {
		t.Fatalf("expected reopened ReadIndex to preserve sparse entries")
	}

	// 3. LockIndex + Lease.Commit preserves untouched sdir entries while updating regular entries.
	lease, err := reopened.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("reopened.LockIndex: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "custom.index.lock")); err != nil {
		_ = lease.Rollback()
		t.Fatalf("expected custom.index.lock while locked: %v", err)
	}
	next := lease.Snapshot().Index
	_ = next.Set(index.Entry{
		Path:  "cone/in.txt",
		Mode:  object.ModeRegular,
		ID:    id2,
		Stage: index.StageMerged,
	})
	snap2, err := lease.Commit(ctx, next)
	if err != nil {
		t.Fatalf("lease.Commit sparse: %v", err)
	}
	dirEntry, ok := snap2.Index.Entry("outside/")
	if !ok || dirEntry.Mode != object.ModeDir || dirEntry.ID != treeID {
		t.Fatalf("expected outside/ sparse-dir entry preserved after Commit, got ok=%v entry=%+v", ok, dirEntry)
	}

	// 4. Split-index file with missing sharedindex.<hex> fails with StorageFailureError
	// naming sharedindex.<hex>, then succeeds once sharedindex.<hex> is present.
	sharedID, sharedBytes, localSplitBytes, err := dirc.Split(index.New(object.SHA1), dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("dirc.Split: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "custom.index"), localSplitBytes, 0o644); err != nil {
		t.Fatalf("WriteFile split: %v", err)
	}
	wantSharedName := sharedIndexPrefix + sharedID.String()
	var sfe *index.StorageFailureError
	if _, err := reopened.ReadIndex(ctx); !errors.Is(err, index.ErrStorageFailure) || !errors.As(err, &sfe) || sfe.Path != wantSharedName {
		t.Fatalf("expected StorageFailureError{Path: %q} on missing sharedindex, got %v (%+v)", wantSharedName, err, sfe)
	}
	sfe = nil
	if _, err := reopened.LockIndex(ctx, 0); !errors.Is(err, index.ErrStorageFailure) || !errors.As(err, &sfe) || sfe.Path != wantSharedName {
		t.Fatalf("expected StorageFailureError{Path: %q} on LockIndex with missing sharedindex, got %v (%+v)", wantSharedName, err, sfe)
	}

	dec, err := reopened.readDecoded(ctx)
	if err != nil {
		t.Fatalf("readDecoded split: %v", err)
	}
	if dec.Split == nil || dec.Index != nil {
		t.Fatalf("expected Split != nil and Index == nil from readDecoded, got %+v", dec)
	}

	if err := os.WriteFile(filepath.Join(dir, wantSharedName), sharedBytes, 0o644); err != nil {
		t.Fatalf("WriteFile sharedindex: %v", err)
	}
	mergedSnap, err := reopened.ReadIndex(ctx)
	if err != nil || mergedSnap.Index.EntryCount() != 0 {
		t.Fatalf("ReadIndex with present sharedindex = (%+v, %v)", mergedSnap, err)
	}
}

func TestFileStoreSplitIndexOptimisticEquivalenceAndSparseDecorator(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-file-split-read",
		"REQ-index-file-split-zero",
		"REQ-index-file-split-check",
		"REQ-index-file-split-bitmaps",
		"REQ-index-file-split-write",
		"REQ-index-file-shared-publication",
		"REQ-index-file-split-default",
		"REQ-index-file-sparse-read",
		"REQ-index-file-sparse-errors",
		"REQ-index-file-sparse-write",
		"REQ-index-file-value-agreement-scope",
		"REQ-index-file-replacement-evidence",
		"REQ-index-file-no-private-sidecars",
		"REQ-index-file-late-failure",
		"REQ-index-file-late-cancel",
		"REQ-index-file-native-read",
		"REQ-index-file-native-write",
	)

	ctx := context.Background()
	gitDir := t.TempDir()
	objStore := newTestObjectStore(object.SHA1)
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustFileTestID(t, object.SHA1, "3333333333333333333333333333333333333333")

	// 1. Fresh SplitIndex write publishes sharedindex.<hex> BEFORE index becomes visible (REQ-index-file-shared-publication).
	var sharedSeenBeforeIndex bool
	splitStore, err := Open(ctx, gitDir, object.SHA1, Options{
		SplitIndex:      true,
		MaxSplitPercent: 20,
		WriteCacheTree:  true,
		afterSharedPublish: func(sharedName string) {
			_, sharedErr := os.Stat(filepath.Join(gitDir, sharedName))
			_, indexErr := os.Stat(filepath.Join(gitDir, "index"))
			if sharedErr == nil && errors.Is(indexErr, os.ErrNotExist) {
				sharedSeenBeforeIndex = true
			}
		},
	})
	if err != nil {
		t.Fatalf("Open splitStore: %v", err)
	}
	defer func() { _ = splitStore.Close() }()

	snap0, err := splitStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex(0): %v", err)
	}

	idx5 := index.New(object.SHA1)
	for _, p := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"} {
		_ = idx5.Set(index.Entry{Path: p, Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	}
	_ = idx5.SetResolveUndo([]index.ResolveUndoEntry{{
		Path:   "conflict.txt",
		Stages: [3]index.ResolveUndoStage{{Mode: object.ModeRegular, ID: id1}},
	}})
	snap1, err := splitStore.ReplaceIndex(ctx, snap0, idx5)
	if err != nil {
		t.Fatalf("ReplaceIndex(idx5): %v", err)
	}
	if !sharedSeenBeforeIndex {
		t.Fatalf("expected sharedindex.<hex> to be durably published before index")
	}
	initialShared := listSharedIndexNames(t, gitDir)
	if len(initialShared) != 1 {
		t.Fatalf("expected 1 sharedindex file, got %v", initialShared)
	}

	// 2. Incremental split delta write within MaxSplitPercent=20 (1 of 5 = 20% <= 20%):
	// modifies 1 entry without publishing a new sharedindex.*, encoding an EWAH replacement.
	nextSmall := snap1.Index.Clone()
	_ = nextSmall.Set(index.Entry{Path: "c.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	snap2, err := splitStore.ReplaceIndex(ctx, snap1, nextSmall)
	if err != nil {
		t.Fatalf("ReplaceIndex(nextSmall): %v", err)
	}
	if gotShared := listSharedIndexNames(t, gitDir); !slices.Equal(gotShared, initialShared) {
		t.Fatalf("expected no rollover for 20%% delta, got shared files %v vs %v", gotShared, initialShared)
	}
	decSmall, err := splitStore.readDecoded(ctx)
	if err != nil {
		t.Fatalf("readDecoded(small): %v", err)
	}
	if decSmall.Split == nil || len(decSmall.Split.Replacements) != 1 || len(decSmall.Split.Added) != 0 {
		t.Fatalf("expected 1 replacement and 0 added in split delta, got %+v", decSmall.Split)
	}

	// 3. Exceeding MaxSplitPercent=20 (mutating 2 of 5 = 40% > 20%) rolls over a new sharedindex.<hex>.
	nextLarge := snap2.Index.Clone()
	_ = nextLarge.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id3, Stage: index.StageMerged})
	_ = nextLarge.Set(index.Entry{Path: "b.txt", Mode: object.ModeRegular, ID: id3, Stage: index.StageMerged})
	snap3, err := splitStore.ReplaceIndex(ctx, snap2, nextLarge)
	if err != nil {
		t.Fatalf("ReplaceIndex(nextLarge): %v", err)
	}
	rolledShared := listSharedIndexNames(t, gitDir)
	if len(rolledShared) != 2 {
		t.Fatalf("expected rollover to create 2nd sharedindex file, got %v", rolledShared)
	}

	// 4. MaxSplitPercent=100 never rolls over even when 100% of entries change.
	neverRollStore, err := Open(ctx, gitDir, object.SHA1, Options{
		SplitIndex:      true,
		MaxSplitPercent: 100,
	})
	if err != nil {
		t.Fatalf("Open neverRollStore: %v", err)
	}
	defer func() { _ = neverRollStore.Close() }()
	nextAllChanged := snap3.Index.Clone()
	for _, p := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"} {
		_ = nextAllChanged.Set(index.Entry{Path: p, Mode: object.ModeExecutable, ID: id2, Stage: index.StageMerged})
	}
	snap4, err := neverRollStore.ReplaceIndex(ctx, snap3, nextAllChanged)
	if err != nil {
		t.Fatalf("neverRollStore.ReplaceIndex: %v", err)
	}
	if gotShared := listSharedIndexNames(t, gitDir); !slices.Equal(gotShared, rolledShared) {
		t.Fatalf("MaxSplitPercent=100 rolled over unexpectedly: %v vs %v", gotShared, rolledShared)
	}

	// 5. External Dir + FileName with SharedTree resolves sharedindex.<hex> from SharedTree.
	extDir := t.TempDir()
	localBytes, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatalf("ReadFile(index): %v", err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "ext.index"), localBytes, 0o644); err != nil {
		t.Fatalf("WriteFile(ext.index): %v", err)
	}
	gitSharedTree, err := filetree.OpenOS(gitDir, filetree.OSOptions{})
	if err != nil {
		t.Fatalf("OpenOS gitDir: %v", err)
	}
	defer func() { _ = gitSharedTree.Close() }()
	extStore, err := Open(ctx, extDir, object.SHA1, Options{
		FileName:   "ext.index",
		SharedTree: gitSharedTree,
	})
	if err != nil {
		t.Fatalf("Open extStore: %v", err)
	}
	defer func() { _ = extStore.Close() }()
	extSnap, err := extStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("extStore.ReadIndex: %v", err)
	}
	if !extSnap.Index.EqualValue(snap4.Index) {
		t.Fatalf("extStore failed to reconstruct split index from SharedDir")
	}
	_, err = extStore.ReplaceIndex(ctx, snap0, snap4.Index)
	var ire *index.ReplacedError
	if !errors.As(err, &ire) || ire.Path != "ext.index" {
		t.Fatalf("expected ReplacedError{Path: \"ext.index\"}, got %+v (%v)", ire, err)
	}

	// 6. Writing with SplitIndex=false writes full standalone index without link and leaves sharedindex.* intact (REQ-index-file-split-default).
	fullV4Store, err := Open(ctx, gitDir, object.SHA1, Options{
		Version:    4,
		SplitIndex: false,
	})
	if err != nil {
		t.Fatalf("Open fullV4Store: %v", err)
	}
	defer func() { _ = fullV4Store.Close() }()
	snap5, err := fullV4Store.ReplaceIndex(ctx, snap4, snap4.Index)
	if err != nil {
		t.Fatalf("fullV4Store.ReplaceIndex: %v", err)
	}
	decFull, err := fullV4Store.readDecoded(ctx)
	if err != nil || decFull.Split != nil || decFull.Index.StoredVersion() != 4 {
		t.Fatalf("expected standalone v4 index, got split=%+v ver=%d err=%v", decFull.Split, decFull.Index.StoredVersion(), err)
	}
	if gotShared := listSharedIndexNames(t, gitDir); !slices.Equal(gotShared, rolledShared) {
		t.Fatalf("SplitIndex=false modified existing sharedindex files: %v vs %v", gotShared, rolledShared)
	}
	_ = snap5

	// 7. Zero shared digest in `link` extension has no shared-index dependency (REQ-index-file-split-zero).
	zeroLinkDir := t.TempDir()
	zeroDelta := &dirc.SplitDelta{
		Format:  object.SHA1,
		Version: 2,
		Added: []index.Entry{{
			Path:  "zero.txt",
			Mode:  object.ModeRegular,
			ID:    id1,
			Stage: index.StageMerged,
		}},
	}
	zeroLinkBytes, err := dirc.EncodeSplit(zeroDelta, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("EncodeSplit zeroDelta: %v", err)
	}
	if err := os.WriteFile(filepath.Join(zeroLinkDir, "index"), zeroLinkBytes, 0o644); err != nil {
		t.Fatalf("WriteFile zeroLink: %v", err)
	}
	zeroLinkStore, err := Open(ctx, zeroLinkDir, object.SHA1, Options{})
	if err != nil {
		t.Fatalf("Open zeroLinkStore: %v", err)
	}
	defer func() { _ = zeroLinkStore.Close() }()
	zeroSnap, err := zeroLinkStore.ReadIndex(ctx)
	if err != nil || zeroSnap.Index.EntryCount() != 1 {
		t.Fatalf("zeroLinkStore.ReadIndex = (%+v, %v)", zeroSnap, err)
	}

	// 8. WrapSparse over Store: sparse `sdir` read expansion without rewriting disk,
	// missing tree propagation, and expanded write (REQ-index-file-sparse-*).
	sparseDir := t.TempDir()
	subTreeID := buildTestTreeID(t, objStore, []index.Entry{
		{Path: "one.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged},
		{Path: "two.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged},
	})
	onDiskSparse := index.New(object.SHA1)
	onDiskSparse.SetSparseDirs(true)
	if err := onDiskSparse.Set(index.Entry{
		Path:  "cone/in.txt",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatalf("onDiskSparse.Set(cone/in.txt): %v", err)
	}
	if _, err := onDiskSparse.SetWithOptions(index.Entry{
		Path:  "outside/",
		Mode:  object.ModeDir,
		ID:    subTreeID,
		Stage: index.StageMerged,
		Flags: index.Flags{SkipWorktree: true},
	}, index.SetOptions{AllowSparseDir: true}); err != nil {
		t.Fatalf("onDiskSparse.SetWithOptions(outside/): %v", err)
	}
	sparseBytes, err := dirc.Encode(onDiskSparse, dirc.EncodeOptions{Version: 3, AllowSparseDirs: true})
	if err != nil {
		t.Fatalf("Encode sparse: %v", err)
	}
	sparseIndexPath := filepath.Join(sparseDir, "index")
	if err := os.WriteFile(sparseIndexPath, sparseBytes, 0o644); err != nil {
		t.Fatalf("WriteFile sparse: %v", err)
	}

	rawSparseBase, err := Open(ctx, sparseDir, object.SHA1, Options{})
	if err != nil {
		t.Fatalf("Open rawSparseBase: %v", err)
	}
	defer func() { _ = rawSparseBase.Close() }()

	missingSparse := index.WrapSparse(rawSparseBase, newTestObjectStore(object.SHA1))
	if _, err := missingSparse.ReadIndex(ctx); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("expected object.ErrNotFound for missing sparse tree, got %v", err)
	}

	sparseStore := index.WrapSparse(rawSparseBase, objStore)
	sparseSnap, err := sparseStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("sparseStore.ReadIndex: %v", err)
	}
	if sparseSnap.Index.HasSparseDirs() || sparseSnap.Index.EntryCount() != 3 {
		t.Fatalf("expected 3 expanded entries, got HasSparseDirs=%v count=%d", sparseSnap.Index.HasSparseDirs(), sparseSnap.Index.EntryCount())
	}
	expOne, ok := sparseSnap.Index.EntryStage("outside/one.txt", index.StageMerged)
	if !ok || !expOne.Flags.SkipWorktree || expOne.Mode != object.ModeRegular {
		t.Fatalf("unexpected expanded entry outside/one.txt: %+v (ok=%v)", expOne, ok)
	}
	diskBytesAfterRead, err := os.ReadFile(sparseIndexPath)
	if err != nil || !slices.Equal(diskBytesAfterRead, sparseBytes) {
		t.Fatalf("ReadIndex rewrote sparse index on disk")
	}

	if _, err := sparseStore.ReplaceIndex(ctx, sparseSnap, sparseSnap.Index); err != nil {
		t.Fatalf("sparseStore.ReplaceIndex: %v", err)
	}
	decAfterWrite, err := rawSparseBase.readDecoded(ctx)
	if err != nil {
		t.Fatalf("readDecoded after sparse write: %v", err)
	}
	if decAfterWrite.Index.HasSparseDirs() || decAfterWrite.Index.EntryCount() != 3 {
		t.Fatalf("expected on-disk index to be expanded without sdir, got HasSparseDirs=%v count=%d",
			decAfterWrite.Index.HasSparseDirs(), decAfterWrite.Index.EntryCount())
	}

	// 9. Digest-only `link` payload without bitmaps fails with ErrCorrupt carrying File="index" (REQ-index-file-split-bitmaps).
	corruptDir := t.TempDir()
	badLinkPayload := make([]byte, 20)
	badLinkPayload[0] = 0xaa
	var badBuf []byte
	badBuf = append(badBuf, 'D', 'I', 'R', 'C')
	badBuf = binary.BigEndian.AppendUint32(badBuf, 2)
	badBuf = binary.BigEndian.AppendUint32(badBuf, 0)
	badBuf = append(badBuf, 'l', 'i', 'n', 'k')
	badBuf = binary.BigEndian.AppendUint32(badBuf, uint32(len(badLinkPayload)))
	badBuf = append(badBuf, badLinkPayload...)
	badBuf = append(badBuf, make([]byte, 20)...) // skipHash all-zero trailer
	if err := os.WriteFile(filepath.Join(corruptDir, "index"), badBuf, 0o644); err != nil {
		t.Fatalf("WriteFile badLink: %v", err)
	}
	corruptStore, err := Open(ctx, corruptDir, object.SHA1, Options{})
	if err != nil {
		t.Fatalf("Open corruptStore: %v", err)
	}
	defer func() { _ = corruptStore.Close() }()
	_, err = corruptStore.ReadIndex(ctx)
	var ce *index.CorruptError
	if !errors.Is(err, index.ErrCorrupt) || !errors.As(err, &ce) || ce.File != "index" || ce.Offset != 12 {
		t.Fatalf("expected CorruptError{File: \"index\", Offset: 12}, got %+v (%v)", ce, err)
	}

	// 10. Out-of-bounds delete bitmap in MergeSplit attaches File="index" onto CorruptError (REQ-index-file-damage).
	boundsDir := t.TempDir()
	sID, sBytes, _, err := dirc.Split(index.New(object.SHA1), dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("dirc.Split empty: %v", err)
	}
	if err := os.WriteFile(filepath.Join(boundsDir, sharedIndexPrefix+sID.String()), sBytes, 0o644); err != nil {
		t.Fatalf("WriteFile shared: %v", err)
	}
	nonEmptyBase := index.New(object.SHA1)
	_ = nonEmptyBase.Set(index.Entry{Path: "gone.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	oobDelta, err := dirc.DiffSplit(nonEmptyBase, index.New(object.SHA1), sID)
	if err != nil {
		t.Fatalf("DiffSplit oob: %v", err)
	}
	oobBytes, err := dirc.EncodeSplit(oobDelta, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("EncodeSplit oob: %v", err)
	}
	if err := os.WriteFile(filepath.Join(boundsDir, "index"), oobBytes, 0o644); err != nil {
		t.Fatalf("WriteFile oob: %v", err)
	}
	boundsStore, err := Open(ctx, boundsDir, object.SHA1, Options{})
	if err != nil {
		t.Fatalf("Open boundsStore: %v", err)
	}
	defer func() { _ = boundsStore.Close() }()
	ce = nil
	if _, err := boundsStore.ReadIndex(ctx); !errors.Is(err, index.ErrCorrupt) || !errors.As(err, &ce) || ce.File != "index" {
		t.Fatalf("expected CorruptError{File: \"index\"} on MergeSplit bounds failure, got %+v (%v)", ce, err)
	}

	// 11. Late post-rename durability failure reports ErrOutcomeUnknown with RenameCompleted=true (REQ-index-file-late-failure).
	faultTree := &outcomeUnknownTree{Tree: filetree.NewMem(filetree.MemOptions{})}
	faultStore, err := OpenTree(ctx, faultTree, object.SHA1, Options{})
	if err != nil {
		t.Fatalf("Open faultStore: %v", err)
	}
	defer func() { _ = faultStore.Close() }()

	faultSnap0, err := faultStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("faultStore.ReadIndex: %v", err)
	}
	faultTree.setFailTarget("index")
	_, err = faultStore.ReplaceIndex(ctx, faultSnap0, idx5)
	var oue *index.OutcomeUnknownError
	if !errors.Is(err, index.ErrOutcomeUnknown) || !errors.As(err, &oue) || !oue.RenameCompleted || oue.Path != "index" {
		t.Fatalf("expected OutcomeUnknownError{Path: \"index\", RenameCompleted: true}, got %+v (%v)", oue, err)
	}
}

func TestFileStoreSnapshotCacheHitInvalidationAndCloneIsolation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustFileTestID(t, object.SHA1, "3333333333333333333333333333333333333333")

	var validatorCalls atomic.Int32
	store, err := Open(ctx, dir, object.SHA1, Options{
		Validator: index.EntryValidatorFunc(func(string, object.Mode, index.Stage) error {
			validatorCalls.Add(1)
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	snap0, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex absent: %v", err)
	}

	idx1 := index.New(object.SHA1)
	_, _ = idx1.SetStat(index.Entry{
		Path:  "cached.txt",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: 100, MTimeSec: 10},
	}, false)

	// 1. ReplaceIndex warms the cache so an immediate ReadIndex hits the cache without decoding.
	if _, err := store.ReplaceIndex(ctx, snap0, idx1); err != nil {
		t.Fatalf("ReplaceIndex idx1: %v", err)
	}
	validatorCalls.Store(0)

	readHit1, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex hit 1: %v", err)
	}
	if got := validatorCalls.Load(); got != 0 {
		t.Fatalf("expected immediate ReadIndex after ReplaceIndex to hit cache with 0 decode validator calls, got %d", got)
	}

	// 2. Mutating the caller's returned Snapshot.Index clone must NOT corrupt the cached snapshot.
	_, _ = readHit1.Index.Remove("cached.txt")
	_ = readHit1.Index.Set(index.Entry{
		Path:  "mutated-in-memory.txt",
		Mode:  object.ModeRegular,
		ID:    id2,
		Stage: index.StageMerged,
	})
	validatorCalls.Store(0)

	readHit2, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex hit 2: %v", err)
	}
	if got := validatorCalls.Load(); got != 0 {
		t.Fatalf("expected second unchanged ReadIndex to hit cache with 0 decode validator calls, got %d", got)
	}
	if !readHit2.Index.EqualValue(idx1) {
		t.Fatalf("caller mutation of Snapshot.Index leaked into store snapshot cache")
	}

	// 3. Atomic rename invalidates the cache and decodes the new file once, then caches it.
	idx2 := index.New(object.SHA1)
	_, _ = idx2.SetStat(index.Entry{
		Path:  "cached.txt",
		Mode:  object.ModeRegular,
		ID:    id2,
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: 100, MTimeSec: 20},
	}, false)
	raw2, err := dirc.Encode(idx2, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("Encode idx2: %v", err)
	}
	tmpPath := filepath.Join(dir, "index.tmp")
	if err := os.WriteFile(tmpPath, raw2, 0o644); err != nil {
		t.Fatalf("WriteFile tmp: %v", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, "index")); err != nil {
		t.Fatalf("Rename tmp: %v", err)
	}

	validatorCalls.Store(0)
	afterRename, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex after rename: %v", err)
	}
	if got := validatorCalls.Load(); got != 1 {
		t.Fatalf("expected 1 decode validator call on cache miss after atomic rename, got %d", got)
	}
	if !afterRename.Index.EqualValue(idx2) {
		t.Fatalf("expected idx2 after atomic rename")
	}
	validatorCalls.Store(0)
	if _, err := store.ReadIndex(ctx); err != nil {
		t.Fatalf("ReadIndex repeat after rename: %v", err)
	}
	if got := validatorCalls.Load(); got != 0 {
		t.Fatalf("expected cache hit after re-caching renamed index, got %d", got)
	}

	// 4. Same-size in-place os.WriteFile byte mutation (even if timestamp is restored) invalidates cache via bytes.Equal.
	idx3 := index.New(object.SHA1)
	_, _ = idx3.SetStat(index.Entry{
		Path:  "cached.txt",
		Mode:  object.ModeRegular,
		ID:    id3,
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: 100, MTimeSec: 20},
	}, false)
	raw3, err := dirc.Encode(idx3, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("Encode idx3: %v", err)
	}
	if len(raw3) != len(raw2) {
		t.Fatalf("expected same byte length for in-place overwrite test: %d vs %d", len(raw3), len(raw2))
	}
	indexPath := filepath.Join(dir, "index")
	stBefore, err := os.Stat(indexPath)
	if err != nil {
		t.Fatalf("Stat before overwrite: %v", err)
	}
	if err := os.WriteFile(indexPath, raw3, 0o644); err != nil {
		t.Fatalf("WriteFile in-place raw3: %v", err)
	}
	_ = os.Chtimes(indexPath, stBefore.ModTime(), stBefore.ModTime())

	validatorCalls.Store(0)
	afterInPlace, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex after same-size in-place WriteFile: %v", err)
	}
	if got := validatorCalls.Load(); got != 1 {
		t.Fatalf("expected cache invalidation on same-size in-place byte mutation, got %d decode calls", got)
	}
	if !afterInPlace.Index.EqualValue(idx3) {
		t.Fatalf("expected idx3 after same-size in-place WriteFile")
	}

	// 5. Removing the index file clears the cache and returns Present=false.
	if err := os.Remove(indexPath); err != nil {
		t.Fatalf("Remove index: %v", err)
	}
	absentAfter, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex after remove: %v", err)
	}
	if absentAfter.Present {
		t.Fatalf("expected Present=false after removing index file")
	}

	// 6. On a coarse-clock tree without inode identity (sameCacheEntryInfo == true),
	// same-size byte mutation still invalidates the cache via !bytes.Equal(rawBytes, cached.rawBytes).
	memTree := noIdentityTree{MemTree: filetree.NewMem(filetree.MemOptions{})}
	var memValidatorCalls atomic.Int32
	memStore, err := OpenTree(ctx, memTree, object.SHA1, Options{
		Validator: index.EntryValidatorFunc(func(string, object.Mode, index.Stage) error {
			memValidatorCalls.Add(1)
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Open memStore: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	if err := memTree.PublishFile(ctx, "index", raw2, filetree.WriteOptions{}); err != nil {
		t.Fatalf("PublishFile raw2: %v", err)
	}
	if _, err := memStore.ReadIndex(ctx); err != nil {
		t.Fatalf("memStore ReadIndex raw2: %v", err)
	}
	memValidatorCalls.Store(0)
	if err := memTree.PublishFile(ctx, "index", raw3, filetree.WriteOptions{}); err != nil {
		t.Fatalf("PublishFile same-tick same-size raw3: %v", err)
	}
	afterSameInfoMut, err := memStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("memStore ReadIndex after same-tick same-size raw3: %v", err)
	}
	if got := memValidatorCalls.Load(); got != 1 {
		t.Fatalf("expected 1 decode validator call on same-EntryInfo byte mutation, got %d", got)
	}
	if !afterSameInfoMut.Index.EqualValue(idx3) {
		t.Fatalf("expected idx3 on same-EntryInfo byte mutation")
	}
}

func TestFileStoreOverConfinedMemTreeAndErrorTranslation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	memTree := filetree.NewMem(filetree.MemOptions{})
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")

	store, err := OpenTree(ctx, memTree, object.SHA1, Options{
		Validator: index.EntryValidatorFunc(func(path string, _ object.Mode, _ index.Stage) error {
			if path == "forbidden.txt" {
				return errors.New("policy rejected")
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Open MemTree store: %v", err)
	}
	defer func() { _ = store.Close() }()

	snap0, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex: %v", err)
	}
	idx := index.New(object.SHA1)
	_ = idx.Set(index.Entry{Path: "hello.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	snap1, err := store.ReplaceIndex(ctx, snap0, idx)
	if err != nil {
		t.Fatalf("ReplaceIndex MemTree: %v", err)
	}
	if !snap1.Present || !snap1.Index.EqualValue(idx) {
		t.Fatalf("MemTree snap1 mismatch")
	}
	if err := snap1.Index.Set(index.Entry{Path: "forbidden.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected committed Snapshot.Index to carry store Validator, got %v", err)
	}

	cleanupBoom := errors.New("cleanup unlink failed")
	ftCancelCleanup := &filetree.StorageFailureError{
		Path:       "index",
		Op:         "put-file",
		Err:        context.Canceled,
		PriorErr:   context.Canceled,
		CleanupErr: cleanupBoom,
	}
	mappedFT := translateTreeError("index", "put-file", ftCancelCleanup)
	if !errors.Is(mappedFT, index.ErrStorageFailure) || !errors.Is(mappedFT, context.Canceled) || !errors.Is(mappedFT, cleanupBoom) {
		t.Fatalf("translateTreeError(cancel+cleanup) = %v, want index.ErrStorageFailure wrapping Canceled and cleanupBoom", mappedFT)
	}
	if errors.Is(mappedFT, filetree.ErrStorageFailure) {
		t.Fatalf("translateTreeError leaked filetree.ErrStorageFailure: %v", mappedFT)
	}

	// Direct WrapSparse composition over file.Store with custom FileName and Validator.
	altStore, err := OpenTree(ctx, memTree, object.SHA1, Options{
		FileName: "alt.index",
		Validator: index.EntryValidatorFunc(func(path string, _ object.Mode, _ index.Stage) error {
			if path == "forbidden.txt" {
				return errors.New("policy rejected")
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Open altStore: %v", err)
	}
	defer func() { _ = altStore.Close() }()

	altSparse := index.WrapSparse(altStore, nil)
	altSnap0, err := altSparse.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("altSparse.ReadIndex: %v", err)
	}
	altSnap1, err := altSparse.ReplaceIndex(ctx, altSnap0, idx)
	if err != nil {
		t.Fatalf("altSparse.ReplaceIndex: %v", err)
	}

	// Hold alt.index.lock and verify ReplaceIndex still rejects Validator-invalid candidate BEFORE lock acquisition.
	heldLease, err := altStore.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("altStore.LockIndex: %v", err)
	}
	badCandidate := index.New(object.SHA1)
	_ = badCandidate.Set(index.Entry{Path: "forbidden.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	if _, err := altSparse.ReplaceIndex(ctx, altSnap1, badCandidate); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("expected ErrInvalidEntry from WrapSparse(file.Store) while lock held, got %v", err)
	}
	_ = heldLease.Rollback()

	var ire *index.ReplacedError
	if _, err := altSparse.ReplaceIndex(ctx, altSnap0, idx); !errors.As(err, &ire) || ire.Path != "alt.index" {
		t.Fatalf("expected ReplacedError{Path: \"alt.index\"}, got %+v (%v)", ire, err)
	}
}

func TestCompanionPIDAccompaniesIndexLocks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	opts := DefaultOptions()
	opts.CompanionPID = 4321

	store, err := Open(ctx, dir, object.SHA1, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	pidPath := filepath.Join(dir, "index~pid.lock")

	// 1. LockIndex creates index~pid.lock while held and cleans it up on Rollback.
	lease1, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("LockIndex(1): %v", err)
	}
	gotPID, err := os.ReadFile(pidPath)
	if err != nil || string(gotPID) != "pid 4321\n" {
		t.Fatalf("index~pid.lock while held = %q (%v), want %q", gotPID, err, "pid 4321\n")
	}
	if err := lease1.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if _, stErr := os.Lstat(pidPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("index~pid.lock survived Rollback: %v", stErr)
	}

	// 2. LockIndex + Commit creates index~pid.lock while held and cleans it up on Commit.
	lease2, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("LockIndex(2): %v", err)
	}
	gotPID, err = os.ReadFile(pidPath)
	if err != nil || string(gotPID) != "pid 4321\n" {
		t.Fatalf("index~pid.lock while held (2) = %q (%v), want %q", gotPID, err, "pid 4321\n")
	}
	next := index.New(object.SHA1)
	id := mustFileTestID(t, object.SHA1, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	if err := next.Set(index.Entry{
		Path:  "hello.txt",
		Mode:  object.ModeRegular,
		ID:    id,
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := lease2.Commit(ctx, next); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, stErr := os.Lstat(pidPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("index~pid.lock survived Commit: %v", stErr)
	}
}

func TestFileStoreRollbackErrorTranslationAndCleanupPropagation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")

	removeBoom := errors.New("simulated lock unlink failure")
	writeBoom := errors.New("simulated lock write failure")
	rfTree := &removeFailTree{Tree: filetree.NewMem(filetree.MemOptions{})}

	// 1. Direct Lease.Rollback() on a confined tree translates errors into *index.StorageFailureError.
	store, err := OpenTree(ctx, rfTree, object.SHA1, Options{
		FileName: "custom.index",
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	lease1, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("LockIndex(1): %v", err)
	}
	rfTree.setErrors(nil, removeBoom)
	rbErr := lease1.Rollback()
	var sfe *index.StorageFailureError
	if !errors.Is(rbErr, index.ErrStorageFailure) || !errors.As(rbErr, &sfe) || sfe.Path != "custom.index.lock" || !errors.Is(rbErr, removeBoom) {
		t.Fatalf("expected StorageFailureError{Path: \"custom.index.lock\"} wrapping removeBoom, got %+v (%v)", sfe, rbErr)
	}
	rfTree.setErrors(nil, nil)
	_ = rfTree.Tree.Remove(ctx, "custom.index.lock")

	// 2. LockIndex failing with pure context cancellation while rollback fails promotes to ErrStorageFailure.
	cancelLockCtx, cancelLock := context.WithCancel(ctx)
	cancelStore, err := OpenTree(ctx, rfTree, object.SHA1, Options{
		FileName: "custom.index",
		afterLockAcquire: func() {
			rfTree.setErrors(nil, removeBoom)
			cancelLock()
		},
	})
	if err != nil {
		t.Fatalf("Open cancelStore: %v", err)
	}
	defer func() { _ = cancelStore.Close() }()

	_, lockErr := cancelStore.LockIndex(cancelLockCtx, 0)
	if !errors.Is(lockErr, index.ErrStorageFailure) || !errors.Is(lockErr, context.Canceled) || !errors.Is(lockErr, removeBoom) {
		t.Fatalf("expected ErrStorageFailure joining context.Canceled and removeBoom on LockIndex, got %v", lockErr)
	}
	rfTree.setErrors(nil, nil)
	_ = rfTree.Tree.Remove(ctx, "custom.index.lock")

	// 3. Lease.Commit failing on write while rollback also fails joins both causes under ErrStorageFailure.
	lease2, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("LockIndex(2): %v", err)
	}
	rfTree.setErrors(writeBoom, removeBoom)
	cand := index.New(object.SHA1)
	_ = cand.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	_, commitErr := lease2.Commit(ctx, cand)
	if !errors.Is(commitErr, index.ErrStorageFailure) || !errors.Is(commitErr, writeBoom) || !errors.Is(commitErr, removeBoom) {
		t.Fatalf("expected ErrStorageFailure joining writeBoom and removeBoom on Commit, got %v", commitErr)
	}
	rfTree.setErrors(nil, nil)
	_ = rfTree.Tree.Remove(ctx, "custom.index.lock")

	// 4. Lease.Commit failing because store is closed while rollback also fails joins both causes.
	closeStore, err := OpenTree(ctx, rfTree, object.SHA1, Options{
		FileName: "custom.index",
	})
	if err != nil {
		t.Fatalf("Open closeStore: %v", err)
	}
	lease3, err := closeStore.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("closeStore.LockIndex: %v", err)
	}
	_ = closeStore.Close()
	rfTree.setErrors(nil, removeBoom)
	_, closedCommitErr := lease3.Commit(ctx, cand)
	if !errors.Is(closedCommitErr, index.ErrStorageFailure) || !errors.Is(closedCommitErr, errStoreClosed) || !errors.Is(closedCommitErr, removeBoom) {
		t.Fatalf("expected ErrStorageFailure joining errStoreClosed and removeBoom, got %v", closedCommitErr)
	}
	rfTree.setErrors(nil, nil)
	_ = rfTree.Tree.Remove(ctx, "custom.index.lock")

	// 5. OS lockfile Rollback error translates to index.ErrStorageFailure (without leaking lockfile.ErrStorageFailure).
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		osDir := t.TempDir()
		osStore, err := Open(ctx, osDir, object.SHA1, Options{})
		if err != nil {
			t.Fatalf("Open osStore: %v", err)
		}
		defer func() { _ = osStore.Close() }()

		osLease, err := osStore.LockIndex(ctx, 0)
		if err != nil {
			t.Fatalf("osStore.LockIndex: %v", err)
		}
		if err := os.Chmod(osDir, 0o500); err != nil {
			t.Fatalf("Chmod 0500: %v", err)
		}
		defer func() { _ = os.Chmod(osDir, 0o700) }()

		osRbErr := osLease.Rollback()
		if !errors.Is(osRbErr, index.ErrStorageFailure) || errors.Is(osRbErr, lockfile.ErrStorageFailure) {
			t.Fatalf("osLease.Rollback() = %v, want index.ErrStorageFailure without lockfile.ErrStorageFailure", osRbErr)
		}
		_ = os.Chmod(osDir, 0o700)
	}
}

func TestFileStoreOpenWithCustomTreeAndSameSharedDir(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")

	osDir := t.TempDir()
	customTree := filetree.NewMem(filetree.MemOptions{})

	idxActive := index.New(object.SHA1)
	_ = idxActive.Set(index.Entry{Path: "active.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	activeID, activeSharedBytes, localSplitBytes, err := dirc.Split(idxActive, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("dirc.Split active: %v", err)
	}

	idxStale := index.New(object.SHA1)
	_ = idxStale.Set(index.Entry{Path: "stale.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	staleID, staleSharedBytes, _, err := dirc.Split(idxStale, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("dirc.Split stale: %v", err)
	}

	// Plant sharedindex files on the host OS directory osDir and local index only in customTree.
	activeSharedName := sharedIndexPrefix + activeID.String()
	staleSharedName := sharedIndexPrefix + staleID.String()
	if err := os.WriteFile(filepath.Join(osDir, activeSharedName), activeSharedBytes, 0o644); err != nil {
		t.Fatalf("WriteFile activeShared: %v", err)
	}
	if err := os.WriteFile(filepath.Join(osDir, staleSharedName), staleSharedBytes, 0o644); err != nil {
		t.Fatalf("WriteFile staleShared: %v", err)
	}
	if err := customTree.PublishFile(ctx, "index", localSplitBytes, filetree.WriteOptions{}); err != nil {
		t.Fatalf("customTree.PublishFile: %v", err)
	}

	// Nil context panics, and empty Dir / nil Tree / invalid Format /
	// SharedDir+SharedTree fail with InvalidOptionError.
	for _, fn := range []func(){
		func() { _, _ = Open(nil, osDir, object.SHA1, Options{}) },          //nolint:staticcheck // intentional nil-context test
		func() { _, _ = OpenTree(nil, customTree, object.SHA1, Options{}) }, //nolint:staticcheck // intentional nil-context test
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected nil-context panic")
				}
			}()
			fn()
		}()
	}
	var invErr *index.InvalidOptionError
	if _, err := Open(ctx, "", object.SHA1, Options{}); !errors.As(err, &invErr) || invErr.Field != "Dir" {
		t.Fatalf("Open(empty dir) = %v, want InvalidOptionError{Field: \"Dir\"}", err)
	}
	if _, err := Open(ctx, osDir, object.FormatUnset, Options{}); !errors.As(err, &invErr) || invErr.Field != "Format" {
		t.Fatalf("Open(FormatUnset) = %v, want InvalidOptionError{Field: \"Format\"}", err)
	}
	if _, err := OpenTree(ctx, nil, object.SHA1, Options{}); !errors.As(err, &invErr) || invErr.Field != "Tree" {
		t.Fatalf("OpenTree(nil) = %v, want InvalidOptionError{Field: \"Tree\"}", err)
	}

	osSharedTree, err := filetree.OpenOS(osDir, filetree.OSOptions{})
	if err != nil {
		t.Fatalf("OpenOS osDir: %v", err)
	}
	defer func() { _ = osSharedTree.Close() }()

	store, err := OpenTree(ctx, customTree, object.SHA1, Options{
		SharedTree: osSharedTree,
	})
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}
	defer func() { _ = store.Close() }()
	if store.opts.SharedTree != nil {
		t.Fatalf("expected stored opts.SharedTree cleared, got %v", store.opts.SharedTree)
	}

	snap, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex: %v", err)
	}
	if !snap.Index.EqualValue(idxActive) {
		t.Fatalf("expected merged idxActive from OS SharedDir, got %+v", snap.Index.Entries())
	}

	pruned, err := store.PruneSharedIndexes(ctx, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("PruneSharedIndexes: %v", err)
	}
	if !slices.Equal(pruned, []string{staleSharedName}) {
		t.Fatalf("pruned = %v, want [%s]", pruned, staleSharedName)
	}

	// Passing an *filetree.OSTree via OpenTree derives the OS root from
	// OSTree.RootPath() and uses lockfile.Acquire (~pid.lock + O_CREAT|O_EXCL + fsync),
	// without taking Close ownership of the caller-supplied OSTree.
	lockDir := t.TempDir()
	osTree, err := filetree.OpenOS(lockDir, filetree.OSOptions{})
	if err != nil {
		t.Fatalf("filetree.OpenOS: %v", err)
	}
	defer func() { _ = osTree.Close() }()

	osTreeStore, err := OpenTree(ctx, osTree, object.SHA1, Options{
		CompanionPID: 4242,
		SplitIndex:   true,
	})
	if err != nil {
		t.Fatalf("Open(Tree: osTree): %v", err)
	}
	lease, err := osTreeStore.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("LockIndex(Tree: osTree): %v", err)
	}
	rawPID, err := os.ReadFile(filepath.Join(lockDir, "index~pid.lock"))
	if err != nil || string(rawPID) != "pid 4242\n" {
		t.Fatalf("index~pid.lock while held = (%q, %v), want %q", rawPID, err, "pid 4242\n")
	}
	committedSnap, err := lease.Commit(ctx, idxActive)
	if err != nil {
		t.Fatalf("lease.Commit(Tree: osTree): %v", err)
	}
	if !committedSnap.Present || !committedSnap.Index.EqualValue(idxActive) {
		t.Fatalf("committedSnap = %+v", committedSnap)
	}
	if _, stErr := os.Lstat(filepath.Join(lockDir, "index~pid.lock")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("index~pid.lock survived commit: %v", stErr)
	}
	if err := osTreeStore.Close(); err != nil {
		t.Fatalf("osTreeStore.Close: %v", err)
	}
	// Caller-owned osTree remains open and readable after osTreeStore.Close().
	if _, err := osTree.Lstat(ctx, "index"); err != nil {
		t.Fatalf("borrowed osTree closed by Store.Close(): %v", err)
	}
}

func TestFileStoreRoundTripPropertyRapid(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustFileTestID(t, object.SHA1, "2222222222222222222222222222222222222222")

	rapid.Check(t, func(t *rapid.T) {
		memTree := filetree.NewMem(filetree.MemOptions{})
		ver := rapid.SampledFrom([]uint32{0, 2, 3, 4}).Draw(t, "ver")
		skipHash := rapid.Bool().Draw(t, "skipHash")
		split := rapid.Bool().Draw(t, "split")
		maxPct := rapid.SampledFrom([]int{0, 20, 50, 100}).Draw(t, "maxPct")
		store, err := OpenTree(ctx, memTree, object.SHA1, Options{
			Version:         ver,
			SkipHash:        skipHash,
			SplitIndex:      split,
			MaxSplitPercent: maxPct,
			WriteCacheTree:  true,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = store.Close() }()

		steps := rapid.IntRange(1, 6).Draw(t, "steps")
		for range steps {
			snap, err := store.ReadIndex(ctx)
			if err != nil {
				t.Fatalf("ReadIndex: %v", err)
			}
			next := snap.Index.Clone()
			path := rapid.SampledFrom([]string{"a.txt", "dir/b.txt", "dir/sub/c.txt"}).Draw(t, "path")
			if rapid.Bool().Draw(t, "setOrRemove") {
				oid := rapid.SampledFrom([]object.ID{id1, id2}).Draw(t, "oid")
				skipWT := rapid.Bool().Draw(t, "skipWT")
				_ = next.Set(index.Entry{
					Path:  path,
					Mode:  object.ModeRegular,
					ID:    oid,
					Stage: index.StageMerged,
					Flags: index.Flags{SkipWorktree: skipWT},
				})
			} else {
				_, _ = next.Remove(path)
			}
			committed, err := store.ReplaceIndex(ctx, snap, next)
			if err != nil {
				t.Fatalf("ReplaceIndex: %v", err)
			}
			readBack, err := store.ReadIndex(ctx)
			if err != nil {
				t.Fatalf("ReadIndex after ReplaceIndex: %v", err)
			}
			if !committed.Index.EqualValue(next) || !readBack.Index.EqualValue(next) {
				t.Fatalf("round-trip EqualValue mismatch")
			}
		}
	})
}

func TestMemTreeIndexLockSymlinkAndFence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mem := filetree.NewMem(filetree.MemOptions{})

	store, err := OpenTree(ctx, mem, object.SHA1, Options{})
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := mem.PutSymlink(ctx, "index.lock", "../outside", false); err != nil {
		t.Fatalf("PutSymlink: %v", err)
	}
	if _, err := store.LockIndex(ctx, 50*time.Millisecond); !errors.Is(err, index.ErrStorageFailure) || !errors.Is(err, filetree.ErrOutsideRoot) || errors.Is(err, index.ErrLockHeld) {
		t.Fatalf("LockIndex over symlink lock = %v, want ErrStorageFailure+ErrOutsideRoot (not ErrLockHeld)", err)
	}
	if err := mem.Remove(ctx, "index.lock"); err != nil {
		t.Fatalf("Remove symlink: %v", err)
	}

	lease1, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("LockIndex(1): %v", err)
	}
	if err := mem.Remove(ctx, "index.lock"); err != nil {
		t.Fatalf("Remove stale lock: %v", err)
	}
	lease2, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("LockIndex(2): %v", err)
	}
	defer func() { _ = lease2.Rollback() }()

	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	cand := index.New(object.SHA1)
	_ = cand.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	if _, err := lease1.Commit(ctx, cand); !errors.Is(err, index.ErrStorageFailure) {
		t.Fatalf("stale lease1.Commit = %v, want ErrStorageFailure", err)
	}
	if _, err := mem.Lstat(ctx, "index.lock"); err != nil {
		t.Fatalf("lease2 lock must survive stale lease1 failure: %v", err)
	}
	if _, err := lease2.Commit(ctx, cand); err != nil {
		t.Fatalf("lease2.Commit: %v", err)
	}
}

func TestNilContextPanicsWithPackagePrefix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store, err := OpenTree(ctx, filetree.NewMem(filetree.MemOptions{}), object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}
	defer func() { _ = store.Close() }()

	snap, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.LockIndex(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Rollback() }()

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"ReadIndex", func() { _, _ = store.ReadIndex(nil) }},
		{"LockIndex", func() { _, _ = store.LockIndex(nil, 0) }},
		{"ReplaceIndex", func() { _, _ = store.ReplaceIndex(nil, snap, index.New(object.SHA1)) }},
		{"Lease.Commit", func() { _, _ = lease.Commit(nil, index.New(object.SHA1)) }},
		{"PruneSharedIndexes", func() { _, _ = store.PruneSharedIndexes(nil, time.Now()) }},
	} {
		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("expected %s(nil) to panic", tc.name)
				}
				if msg, ok := r.(string); !ok || !strings.HasPrefix(msg, "idxfile: ") {
					t.Fatalf("%s(nil) panic = %#v, want idxfile: prefix", tc.name, r)
				}
			}()
			tc.fn()
		}()
	}
}

func TestStoreCustomExtensionRoundTripStandaloneAndSplit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	idx := index.New(object.SHA1)
	if err := idx.Set(index.Entry{
		Path:  "src/main.go",
		Mode:  object.ModeRegular,
		ID:    id1,
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatal(err)
	}
	optSig := [4]byte{'C', 'U', 'S', 'T'}
	reqSig := [4]byte{'c', 'u', 's', 't'}
	if err := idx.SetExtension(optSig, []byte("opt-v1")); err != nil {
		t.Fatal(err)
	}
	if err := idx.SetExtension(reqSig, []byte("req-v1")); err != nil {
		t.Fatal(err)
	}

	decoders := map[dirc.ExtensionSignature]dirc.ExtensionDecoder{
		dirc.ExtensionSignatureFromBytes(optSig): dirc.RawExtensionDecoder(),
		dirc.ExtensionSignatureFromBytes(reqSig): dirc.RawExtensionDecoder(),
	}
	for _, split := range []bool{false, true} {
		gitDir := t.TempDir()
		opts := DefaultOptions()
		opts.SplitIndex = split
		opts.MaxSplitPercent = 100
		opts.ExtensionDecoders = decoders

		fsStore, err := Open(ctx, gitDir, object.SHA1, opts)
		if err != nil {
			t.Fatalf("Open(split=%v): %v", split, err)
		}
		snap1, err := fsStore.ReplaceIndex(ctx, index.Snapshot{}, idx)
		if err != nil {
			t.Fatalf("ReplaceIndex(split=%v): %v", split, err)
		}
		snapRead, err := fsStore.ReadIndex(ctx)
		if err != nil {
			t.Fatalf("ReadIndex(split=%v): %v", split, err)
		}
		// Reopen a fresh Store over gitDir so ReadIndex exercises actual on-disk dirc.Decode / dirc.DecodeSplit!
		reopened1, err := Open(ctx, gitDir, object.SHA1, opts)
		if err != nil {
			t.Fatalf("reopen1(split=%v): %v", split, err)
		}
		snapDisk1, err := reopened1.ReadIndex(ctx)
		if err != nil {
			t.Fatalf("reopened1.ReadIndex(split=%v): %v", split, err)
		}
		_ = reopened1.Close()

		for label, candidate := range map[string]*index.Index{"committed": snap1.Index, "cached": snapRead.Index, "disk": snapDisk1.Index} {
			p1, ok1 := candidate.Extension(optSig)
			p2, ok2 := candidate.Extension(reqSig)
			if !ok1 || !bytes.Equal(p1, []byte("opt-v1")) || !ok2 || !bytes.Equal(p2, []byte("req-v1")) {
				t.Fatalf("split=%v %s extensions = (%q/%v, %q/%v)", split, label, p1, ok1, p2, ok2)
			}
		}

		mutated := snapRead.Index.Clone()
		if err := mutated.SetExtension(optSig, []byte("opt-v2")); err != nil {
			t.Fatal(err)
		}
		if _, err := fsStore.ReplaceIndex(ctx, snapRead, mutated); err != nil {
			t.Fatalf("second ReplaceIndex(split=%v): %v", split, err)
		}
		reopened2, err := Open(ctx, gitDir, object.SHA1, opts)
		if err != nil {
			t.Fatal(err)
		}
		snapDisk2, err := reopened2.ReadIndex(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_ = reopened2.Close()
		for label, candidate := range map[string]*index.Index{"disk2": snapDisk2.Index} {
			pOpt2, okOpt2 := candidate.Extension(optSig)
			if !okOpt2 || !bytes.Equal(pOpt2, []byte("opt-v2")) {
				t.Fatalf("split=%v %s after update CUST = (%q, %v), want opt-v2", split, label, pOpt2, okOpt2)
			}
		}
		_ = fsStore.Close()

		// Verify cache coherence for unregistered optional extension (dropped) and unregistered mandatory extension (rejected).
		unregDir := t.TempDir()
		unregStore, err := Open(ctx, unregDir, object.SHA1, DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		idxOptOnly := index.New(object.SHA1)
		_ = idxOptOnly.Set(index.Entry{Path: "src/main.go", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
		_ = idxOptOnly.SetExtension(optSig, []byte("unreg-opt"))
		unregSnap, err := unregStore.ReplaceIndex(ctx, index.Snapshot{}, idxOptOnly)
		if err != nil {
			t.Fatal(err)
		}
		if len(unregSnap.Index.Extensions()) != 0 {
			t.Fatalf("unregistered optional extension remained in committed snapshot: %v", unregSnap.Index.Extensions())
		}
		// Unregistered mandatory extension written on disk must not be served from cache and fails ReadIndex with ErrUnknownExtension!
		if _, err := unregStore.ReplaceIndex(ctx, unregSnap, idx); err != nil {
			t.Fatal(err)
		}
		if _, err := unregStore.ReadIndex(ctx); !errors.Is(err, index.ErrUnknownExtension) {
			t.Fatalf("ReadIndex with unregistered mandatory extension = %v, want ErrUnknownExtension", err)
		}
		_ = unregStore.Close()
	}
}

type countingMemObjectStore struct {
	objs            map[object.ID]object.Object
	persists        int
	inMemoryHeldHit int
}

func (s *countingMemObjectStore) Format() object.Format { return object.SHA1 }
func (s *countingMemObjectStore) Has(_ context.Context, id object.ID) (bool, error) {
	_, ok := s.objs[id]
	return ok, nil
}
func (s *countingMemObjectStore) Object(_ context.Context, id object.ID) (object.Object, error) {
	o, ok := s.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(o, s), nil
}
func (s *countingMemObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, object.SHA1, s, func(_ context.Context, obj object.Object) error {
		if object.HasInMemoryPayload(obj) {
			s.inMemoryHeldHit++
		}
		return nil
	}, objs...)
	if err != nil {
		return err
	}
	for _, entry := range batch {
		lazy, lErr := object.NewLazyObject(entry.Object.ID(), entry.Kind, object.NewBytesContent(entry.Data), s)
		if lErr != nil {
			return lErr
		}
		s.objs[entry.Object.ID()] = lazy
		s.persists++
	}
	return nil
}

func TestStoreReplaceIndexPreservesVerifiedCacheTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := &countingMemObjectStore{objs: make(map[object.ID]object.Object)}
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("blob-1\n"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("blob-2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, b1, b2); err != nil {
		t.Fatal(err)
	}
	idx := index.New(object.SHA1)
	_ = idx.Set(index.Entry{Path: "keep/a.txt", Mode: object.ModeRegular, ID: b1.ID(), Stage: index.StageMerged})
	_ = idx.Set(index.Entry{Path: "edit/b.txt", Mode: object.ModeRegular, ID: b1.ID(), Stage: index.StageMerged})

	objs.persists = 0
	if _, err := idx.BuildTree(ctx, objs); err != nil {
		t.Fatalf("initial BuildTree: %v", err)
	}
	if objs.persists != 3 {
		t.Fatalf("initial BuildTree persists = %d, want 3 (keep/, edit/, root)", objs.persists)
	}

	fsStore, err := Open(ctx, t.TempDir(), object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fsStore.Close() }()

	snap, err := fsStore.ReplaceIndex(ctx, index.Snapshot{}, idx)
	if err != nil {
		t.Fatalf("ReplaceIndex: %v", err)
	}
	mut := snap.Index.Clone()
	_ = mut.Set(index.Entry{Path: "edit/b.txt", Mode: object.ModeRegular, ID: b2.ID(), Stage: index.StageMerged})
	objs.persists = 0
	objs.inMemoryHeldHit = 0
	if _, err := mut.BuildTree(ctx, objs); err != nil {
		t.Fatalf("BuildTree after ReplaceIndex: %v", err)
	}
	// Only edit/ subtree + root tree (2 trees) should be persisted, and keep/ must NOT be rebuilt in memory!
	if objs.persists != 2 || objs.inMemoryHeldHit != 0 {
		t.Fatalf("after ReplaceIndex + single-leaf edit: persists=%d inMemoryHeldHit=%d, want 2/0 (keep/ reused via verified CacheTree)",
			objs.persists, objs.inMemoryHeldHit)
	}
}

func TestIndexFileStoreConfinementClosedErrAndTeardown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Nil and zero-value (*Store).Format() return FormatUnset.
	var nilStore *Store
	zeroStore := &Store{}
	if nilStore.Format() != object.FormatUnset || zeroStore.Format() != object.FormatUnset {
		t.Fatalf("nil/zero Format() = (%v, %v), want FormatUnset", nilStore.Format(), zeroStore.Format())
	}

	// 2. OpenTree(osTree) honors osTree.Close() without escaping to raw host paths.
	confDir := filepath.Join(t.TempDir(), "confined")
	osTree, err := filetree.OpenOS(confDir, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	confStore, err := OpenTree(ctx, osTree, object.SHA1, Options{})
	if err != nil {
		_ = osTree.Close()
		t.Fatal(err)
	}
	if err := osTree.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := confStore.LockIndex(ctx, 0); !errors.Is(err, index.ErrStorageFailure) || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("LockIndex after osTree.Close() = %v, want ErrStorageFailure wrapping os.ErrClosed", err)
	}

	// 3. Open(dir) + SharedTree split-index write -> Close() -> fs.ErrClosed -> os.RemoveAll(dir).
	mainDir := filepath.Join(t.TempDir(), "gitdir")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sharedDir := filepath.Join(t.TempDir(), "shared")
	sharedOS, err := filetree.OpenOS(sharedDir, filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	st, err := Open(ctx, mainDir, object.SHA1, Options{
		SplitIndex:      true,
		MaxSplitPercent: 0,
		SharedTree:      sharedOS,
	})
	if err != nil {
		_ = sharedOS.Close()
		t.Fatal(err)
	}
	id1 := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	idx := index.New(object.SHA1)
	_ = idx.Set(index.Entry{Path: "file.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	if _, err := st.ReplaceIndex(ctx, index.Snapshot{}, idx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReadIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close(): %v", err)
	}
	if err := sharedOS.Close(); err != nil {
		t.Fatalf("sharedOS.Close(): %v", err)
	}
	if _, err := st.ReadIndex(ctx); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closed ReadIndex = %v, want os.ErrClosed", err)
	}
	if _, err := st.LockIndex(ctx, 0); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closed LockIndex = %v, want os.ErrClosed", err)
	}
	if err := os.RemoveAll(mainDir); err != nil {
		t.Fatalf("os.RemoveAll(mainDir) after Close(): %v", err)
	}
	if err := os.RemoveAll(sharedDir); err != nil {
		t.Fatalf("os.RemoveAll(sharedDir) after Close(): %v", err)
	}
}
