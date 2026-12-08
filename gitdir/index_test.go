package gitdir_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/index/file"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestOptionsValidate(t *testing.T) {
	t.Parallel()

	memTree := filetree.NewMem(filetree.MemOptions{})

	defaults := gitdir.DefaultIndexOptions()
	if defaults.File.FileName != "index" || !defaults.File.WriteCacheTree || defaults.File.MaxSplitPercent != gitdir.DefaultMaxSplitPercent {
		t.Fatalf("unexpected DefaultIndexOptions: %+v", defaults)
	}
	if err := defaults.Validate(); err != nil {
		t.Fatalf("expected DefaultIndexOptions().Validate() == nil, got %v", err)
	}

	invalidCases := []struct {
		name      string
		opts      gitdir.IndexOptions
		wantField string
	}{
		{
			name:      "both IndexDir and IndexTree set",
			opts:      gitdir.IndexOptions{IndexDir: "/tmp/ext", IndexTree: memTree},
			wantField: "IndexTree",
		},
		{
			name:      "File.SharedTree set",
			opts:      gitdir.IndexOptions{File: idxfile.Options{SharedTree: memTree}},
			wantField: "File",
		},
		{
			name:      "unsupported Version 1",
			opts:      gitdir.IndexOptions{File: idxfile.Options{Version: 1}},
			wantField: "Version",
		},
		{
			name:      "negative WaitBound",
			opts:      gitdir.IndexOptions{File: idxfile.Options{WaitBound: -time.Millisecond}},
			wantField: "WaitBound",
		},
		{
			name:      "negative MaxSplitPercent",
			opts:      gitdir.IndexOptions{File: idxfile.Options{MaxSplitPercent: -1}},
			wantField: "MaxSplitPercent",
		},
		{
			name:      "MaxSplitPercent > 100",
			opts:      gitdir.IndexOptions{File: idxfile.Options{MaxSplitPercent: 101}},
			wantField: "MaxSplitPercent",
		},
		{
			name: "invalid CheckStat",
			opts: gitdir.IndexOptions{
				File: idxfile.Options{
					StatOptions: index.StatOptions{CheckStat: index.CheckStatMode(99)},
				},
			},
			wantField: "CheckStat",
		},
		{
			name:      "FileName slash",
			opts:      gitdir.IndexOptions{File: idxfile.Options{FileName: "dir/index"}},
			wantField: "FileName",
		},
		{
			name:      "FileName dotdot",
			opts:      gitdir.IndexOptions{File: idxfile.Options{FileName: ".."}},
			wantField: "FileName",
		},
		{
			name:      "FileName lock",
			opts:      gitdir.IndexOptions{File: idxfile.Options{FileName: "index.lock"}},
			wantField: "FileName",
		},
	}
	for _, tc := range invalidCases {
		err := tc.opts.Validate()
		if !errors.Is(err, index.ErrInvalidOption) {
			t.Fatalf("%s: expected ErrInvalidOption, got %v", tc.name, err)
		}
		var invErr *index.InvalidOptionError
		if !errors.As(err, &invErr) || invErr.Field != tc.wantField {
			t.Fatalf("%s: InvalidOptionError = %+v, want Field=%q", tc.name, invErr, tc.wantField)
		}
	}
}

func TestOptionsValidatePropertyRapid(t *testing.T) {
	t.Parallel()

	memTree := filetree.NewMem(filetree.MemOptions{})

	rapid.Check(t, func(t *rapid.T) {
		hasIndexTree := rapid.Bool().Draw(t, "hasIndexTree")
		indexDir := rapid.SampledFrom([]string{"", "/tmp/ext"}).Draw(t, "indexDir")
		hasSharedTree := rapid.Bool().Draw(t, "hasSharedTree")
		fileName := rapid.SampledFrom([]string{"", "index", "tmp.index", ".", "..", "a/b", "index.lock"}).Draw(t, "fileName")
		version := rapid.SampledFrom([]uint32{0, 1, 2, 3, 4, 5}).Draw(t, "version")
		waitNs := rapid.Int64Range(-100, 1000).Draw(t, "waitNs")
		maxPct := rapid.IntRange(-10, 120).Draw(t, "maxPct")
		checkStat := index.CheckStatMode(rapid.Uint8Range(0, 4).Draw(t, "checkStat"))

		var indexTree, sharedTree filetree.Tree
		if hasIndexTree {
			indexTree = memTree
		}
		if hasSharedTree {
			sharedTree = memTree
		}
		opts := gitdir.IndexOptions{
			IndexDir:  indexDir,
			IndexTree: indexTree,
			File: idxfile.Options{
				FileName:        fileName,
				SharedTree:      sharedTree,
				Version:         version,
				WaitBound:       time.Duration(waitNs),
				MaxSplitPercent: maxPct,
				StatOptions:     index.StatOptions{CheckStat: checkStat},
			},
		}

		validName := fileName == "" || fileName == "index" || fileName == "tmp.index"
		wantValid := !(hasIndexTree && indexDir != "") &&
			!hasSharedTree &&
			validName &&
			(version == 0 || (version >= 2 && version <= 4)) &&
			waitNs >= 0 &&
			maxPct >= 0 && maxPct <= 100 &&
			(checkStat == 0 || checkStat == index.CheckStatFull || checkStat == index.CheckStatMinimal)

		err := opts.Validate()
		if wantValid && err != nil {
			t.Fatalf("expected valid options for %+v, got %v", opts, err)
		}
		if !wantValid && !errors.Is(err, index.ErrInvalidOption) {
			t.Fatalf("expected ErrInvalidOption for %+v, got %v", opts, err)
		}
	})
}

func TestGitdirStorePrecedenceRegistrationAndUnwrap(t *testing.T) {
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
		"REQ-index-file-location",
		"REQ-index-file-inputs",
		"REQ-index-file-config-version",
		"REQ-index-file-version-write",
		"REQ-index-file-registration-check",
		"REQ-index-file-index-exclusion",
		"REQ-index-file-wait",
		"REQ-index-file-snapshot-token",
		"REQ-index-file-replaced-check",
		"REQ-index-file-value-agreement-scope",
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
	)

	ctx := context.Background()
	gitDir := t.TempDir()
	id1 := mustGitdirTestID(t, object.SHA1, "1111111111111111111111111111111111111111")

	var regMode atomic.Int32 // 0=ok, 1=pruned, 2=empty NotRegisteredError, 3=wrapped named NotRegisteredError, 4=Canceled, 5=lockfile.ErrLockHeld, 6=os.ErrPermission, 7=lockfile.ErrStorageFailure, 8=lockfile.ErrOutcomeUnknown, 9=*os.PathError(EIO), 10=*os.PathError(ErrNotExist)
	var regCalls atomic.Int32
	prunedCause := errors.New("linked worktree pruned")
	emptyCause := &worktree.NotRegisteredError{Reason: "missing admin dir"}
	wrappedNamedErr := fmt.Errorf("registry: %w", &worktree.NotRegisteredError{Name: "explicit-wt", Reason: "gone"})
	lockHeldCause := &lockfile.LockHeldError{Path: "/tmp/worktrees.lock"}
	lockStorageCause := &lockfile.StorageFailureError{Path: "/tmp/worktrees.lock", Op: "open-lock", Err: errors.New("erofs")}
	lockOutcomeCause := &lockfile.OutcomeUnknownError{Path: "/tmp/worktrees.lock", RenameCompleted: true, Err: errors.New("eio")}
	pathIOCause := &os.PathError{Op: "open", Path: "/tmp/worktrees/wt-feature/gitdir", Err: errors.New("i/o error")}
	pathNotExistCause := &os.PathError{Op: "stat", Path: "/tmp/worktrees/wt-feature", Err: os.ErrNotExist}

	opts := gitdir.DefaultIndexOptions()
	opts.File.WaitBound = 50 * time.Millisecond
	opts.WorktreeID = "wt-feature"
	opts.File.Validator = index.EntryValidatorFunc(func(path string, _ object.Mode, _ index.Stage) error {
		if path == "forbidden.txt" {
			return errors.New("forbidden path")
		}
		return nil
	})
	opts.RegistrationCheck = func(_ context.Context, wtID string) error {
		regCalls.Add(1)
		if wtID != "wt-feature" {
			return fmt.Errorf("unexpected worktree ID %q", wtID)
		}
		switch regMode.Load() {
		case 1:
			return prunedCause
		case 2:
			return emptyCause
		case 3:
			return wrappedNamedErr
		case 4:
			return context.Canceled
		case 5:
			return lockHeldCause
		case 6:
			return os.ErrPermission
		case 7:
			return lockStorageCause
		case 8:
			return lockOutcomeCause
		case 9:
			return pathIOCause
		case 10:
			return pathNotExistCause
		default:
			return nil
		}
	}

	store, err := gitdir.OpenIndex(ctx, gitDir, object.SHA1, opts)
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	defer func() { _ = store.Close() }()

	if store.Format() != object.SHA1 {
		t.Fatalf("Format() = %v, want SHA1", store.Format())
	}
	if store.WaitBound() != 50*time.Millisecond {
		t.Fatalf("WaitBound() = %v, want 50ms", store.WaitBound())
	}
	if store.StatOptions() != opts.File.StatOptions {
		t.Fatalf("StatOptions() = %+v, want %+v", store.StatOptions(), opts.File.StatOptions)
	}

	// Unwrap chain reaches *idxfile.Store via index.UnwrapAs.
	rawFileStore, ok := index.UnwrapAs[*idxfile.Store](store)
	if !ok || rawFileStore == nil {
		t.Fatalf("index.UnwrapAs[*idxfile.Store](store) = (%v, %v), want non-nil true", rawFileStore, ok)
	}

	// 1. ReadIndex on absent file returns Present=false without calling RegistrationCheck.
	snap0, err := store.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex initial: %v", err)
	}
	if snap0.Present || snap0.Index.EntryCount() != 0 {
		t.Fatalf("expected initial absent snapshot, got Present=%v count=%d", snap0.Present, snap0.Index.EntryCount())
	}
	if regCalls.Load() != 0 {
		t.Fatalf("ReadIndex must not invoke RegistrationCheck, got %d calls", regCalls.Load())
	}

	// 2. Cancelled context precedes candidate validation, registration check, and locking (REQ-index-file-precedence).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	regMode.Store(1)
	if _, err := store.ReadIndex(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadIndex(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := store.LockIndex(cancelledCtx, -1); !errors.Is(err, context.Canceled) {
		t.Fatalf("LockIndex(cancelled, -1) = %v, want context.Canceled", err)
	}
	if _, err := store.ReplaceIndex(cancelledCtx, snap0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReplaceIndex(cancelled, nil) = %v, want context.Canceled", err)
	}
	if regCalls.Load() != 0 {
		t.Fatalf("cancelled calls must not invoke RegistrationCheck, got %d", regCalls.Load())
	}

	// 3. Negative waitBound on LockIndex fails with ErrInvalidOption before RegistrationCheck.
	if _, err := store.LockIndex(ctx, -time.Millisecond); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("LockIndex(-1ms) = %v, want ErrInvalidOption", err)
	}
	if regCalls.Load() != 0 {
		t.Fatalf("invalid waitBound must precede RegistrationCheck, got %d", regCalls.Load())
	}

	// 4. Candidate validation on ReplaceIndex precedes RegistrationCheck and index.lock.
	badCand := index.New(object.SHA1)
	_ = badCand.Set(index.Entry{Path: "forbidden.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	if _, err := store.ReplaceIndex(ctx, snap0, badCand); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("ReplaceIndex(forbidden) = %v, want ErrInvalidEntry", err)
	}
	sparseCand := index.New(object.SHA1)
	sparseCand.SetSparseDirs(true)
	if _, err := store.ReplaceIndex(ctx, snap0, sparseCand); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("ReplaceIndex(sparseCand) = %v, want ErrInvalidEntry", err)
	}
	if regCalls.Load() != 0 {
		t.Fatalf("candidate validation must precede RegistrationCheck, got %d", regCalls.Load())
	}

	// 5. RegistrationCheck failure returns *worktree.NotRegisteredError matching worktree.ErrNotRegistered BEFORE creating index.lock.
	validCand := index.New(object.SHA1)
	_ = validCand.Set(index.Entry{Path: "ok.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})

	_, err = store.ReplaceIndex(ctx, snap0, validCand)
	if !errors.Is(err, worktree.ErrNotRegistered) || !errors.Is(err, prunedCause) {
		t.Fatalf("ReplaceIndex(unregistered) = %v, want worktree.ErrNotRegistered wrapping prunedCause", err)
	}
	var nre *worktree.NotRegisteredError
	if !errors.As(err, &nre) || nre.Name != "wt-feature" || nre.Reason != "linked worktree pruned" {
		t.Fatalf("expected NotRegisteredError{Name: \"wt-feature\", Reason: \"linked worktree pruned\"}, got %+v", nre)
	}
	if _, statErr := os.Stat(filepath.Join(gitDir, "index.lock")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("index.lock must not exist when RegistrationCheck fails: %v", statErr)
	}
	if regCalls.Load() != 1 {
		t.Fatalf("RegistrationCheck call count = %d, want 1", regCalls.Load())
	}

	// LockIndex also enforces RegistrationCheck before creating index.lock (empty NotRegisteredError fills WorktreeID + preserves Cause, wrapped named NotRegisteredError retains outer wrapper, operational lock/permission errors are NOT misclassified as ErrNotRegistered).
	regMode.Store(2)
	_, err = store.LockIndex(ctx, 0)
	if !errors.Is(err, worktree.ErrNotRegistered) || !errors.Is(err, emptyCause) || !errors.As(err, &nre) || nre.Name != "wt-feature" || nre.Reason != "missing admin dir" {
		t.Fatalf("LockIndex(empty NotRegisteredError) = %v (%+v), want Name=wt-feature + Cause preserved", err, nre)
	}
	regMode.Store(3)
	_, err = store.LockIndex(ctx, 0)
	if err != wrappedNamedErr || !errors.Is(err, worktree.ErrNotRegistered) || !errors.As(err, &nre) || nre.Name != "explicit-wt" {
		t.Fatalf("LockIndex(wrapped named NotRegisteredError) = %v (%+v), want exact wrappedNamedErr", err, nre)
	}
	regMode.Store(4)
	if _, err := store.LockIndex(ctx, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("LockIndex(context.Canceled in RegistrationCheck) = %v, want context.Canceled", err)
	}
	regMode.Store(5)
	_, err = store.LockIndex(ctx, 0)
	if !errors.Is(err, index.ErrLockHeld) || !errors.Is(err, lockHeldCause) || errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("LockIndex(lockfile.ErrLockHeld in RegistrationCheck) = %v, want index.ErrLockHeld without worktree.ErrNotRegistered", err)
	}
	regMode.Store(6)
	_, err = store.LockIndex(ctx, 0)
	if !errors.Is(err, index.ErrStorageFailure) || !errors.Is(err, os.ErrPermission) || errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("LockIndex(os.ErrPermission in RegistrationCheck) = %v, want index.ErrStorageFailure without worktree.ErrNotRegistered", err)
	}
	regMode.Store(7)
	_, err = store.LockIndex(ctx, 0)
	if !errors.Is(err, index.ErrStorageFailure) || !errors.Is(err, lockStorageCause) || errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("LockIndex(lockfile.ErrStorageFailure in RegistrationCheck) = %v, want index.ErrStorageFailure without worktree.ErrNotRegistered", err)
	}
	regMode.Store(8)
	_, err = store.LockIndex(ctx, 0)
	if !errors.Is(err, index.ErrOutcomeUnknown) || !errors.Is(err, lockOutcomeCause) || errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("LockIndex(lockfile.ErrOutcomeUnknown in RegistrationCheck) = %v, want index.ErrOutcomeUnknown without worktree.ErrNotRegistered", err)
	}
	regMode.Store(9)
	_, err = store.LockIndex(ctx, 0)
	if !errors.Is(err, index.ErrStorageFailure) || !errors.Is(err, pathIOCause) || errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("LockIndex(*os.PathError I/O in RegistrationCheck) = %v, want index.ErrStorageFailure without worktree.ErrNotRegistered", err)
	}
	regMode.Store(10)
	_, err = store.LockIndex(ctx, 0)
	if !errors.Is(err, worktree.ErrNotRegistered) || !errors.Is(err, pathNotExistCause) {
		t.Fatalf("LockIndex(*os.PathError ErrNotExist in RegistrationCheck) = %v, want worktree.ErrNotRegistered wrapping pathNotExistCause", err)
	}

	// 6. Re-enable registration -> ReplaceIndex succeeds and leaves zero .lock sidecars.
	regMode.Store(0)
	snap1, err := store.ReplaceIndex(ctx, snap0, validCand)
	if err != nil {
		t.Fatalf("ReplaceIndex(registered): %v", err)
	}
	if !snap1.Present || !snap1.Index.EqualValue(validCand) {
		t.Fatalf("unexpected committed snapshot: %+v", snap1)
	}
	if _, statErr := os.Stat(filepath.Join(gitDir, "index.lock")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("index.lock leaked after ReplaceIndex: %v", statErr)
	}
}

func TestGitdirStoreOptimisticEquivalenceSplitSparseAndLateFailure(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-file-sparse-read",
		"REQ-index-file-sparse-errors",
		"REQ-index-file-sparse-write",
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
	id1 := mustGitdirTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustGitdirTestID(t, object.SHA1, "2222222222222222222222222222222222222222")
	id3 := mustGitdirTestID(t, object.SHA1, "3333333333333333333333333333333333333333")

	// 1. SplitIndex write via gitdir.IndexStore delegates cleanly to file.Store.
	splitStore, err := gitdir.OpenIndex(ctx, gitDir, object.SHA1, gitdir.IndexOptions{
		ObjectReader: objStore,
		File: idxfile.Options{
			SplitIndex:      true,
			MaxSplitPercent: 20,
			WriteCacheTree:  true,
		},
	})
	if err != nil {
		t.Fatalf("OpenIndex splitStore: %v", err)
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
	initialShared := listSharedIndexNames(t, gitDir)
	if len(initialShared) != 1 {
		t.Fatalf("expected 1 sharedindex file, got %v", initialShared)
	}

	// 2. Incremental split delta write within MaxSplitPercent=20.
	nextSmall := snap1.Index.Clone()
	_ = nextSmall.Set(index.Entry{Path: "c.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	snap2, err := splitStore.ReplaceIndex(ctx, snap1, nextSmall)
	if err != nil {
		t.Fatalf("ReplaceIndex(nextSmall): %v", err)
	}
	if gotShared := listSharedIndexNames(t, gitDir); !slices.Equal(gotShared, initialShared) {
		t.Fatalf("expected no rollover for 20%% delta, got shared files %v vs %v", gotShared, initialShared)
	}
	rawSmallBytes, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatalf("ReadFile(index): %v", err)
	}
	_, decSmallSplit, err := dirc.DecodeSplit(rawSmallBytes, dirc.DecodeOptions{
		Format: object.SHA1,
		File:   "index",
	})
	if err != nil {
		t.Fatalf("DecodeSplit(small): %v", err)
	}
	if decSmallSplit == nil || len(decSmallSplit.Replacements) != 1 || len(decSmallSplit.Added) != 0 {
		t.Fatalf("expected 1 replacement and 0 added in split delta, got %+v", decSmallSplit)
	}

	// 3. Exceeding MaxSplitPercent=20 rolls over a new sharedindex.<hex>, and PruneSharedIndexes delegates cleanly.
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
	pruned, err := splitStore.PruneSharedIndexes(ctx, time.Now().Add(time.Hour))
	if err != nil || len(pruned) != 1 {
		t.Fatalf("PruneSharedIndexes = (%v, %v), want 1 pruned stale sharedindex", pruned, err)
	}
	remainingShared := listSharedIndexNames(t, gitDir)

	// 4. Standalone IndexDir + IndexName (`GIT_INDEX_FILE` outside GitDir) reads sharedindex.<hex> from GitDir.
	extDir := t.TempDir()
	localBytes, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatalf("ReadFile(index): %v", err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "ext.index"), localBytes, 0o644); err != nil {
		t.Fatalf("WriteFile(ext.index): %v", err)
	}
	extStore, err := gitdir.OpenIndex(ctx, gitDir, object.SHA1, gitdir.IndexOptions{
		IndexDir: extDir,
		File: idxfile.Options{
			FileName: "ext.index",
		},
	})
	if err != nil {
		t.Fatalf("OpenIndex extStore: %v", err)
	}
	defer func() { _ = extStore.Close() }()
	extSnap, err := extStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("extStore.ReadIndex: %v", err)
	}
	if !extSnap.Index.EqualValue(snap3.Index) {
		t.Fatalf("extStore failed to reconstruct split index from GitDir sharedindex")
	}
	_, err = extStore.ReplaceIndex(ctx, snap0, snap3.Index)
	var ire *index.ReplacedError
	if !errors.As(err, &ire) || ire.Path != "ext.index" {
		t.Fatalf("expected ReplacedError{Path: \"ext.index\"}, got %+v (%v)", ire, err)
	}

	// 5. Writing with SplitIndex=false writes full standalone index without link and leaves sharedindex.* intact.
	fullV4Store, err := gitdir.OpenIndex(ctx, gitDir, object.SHA1, gitdir.IndexOptions{
		File: idxfile.Options{
			Version:    4,
			SplitIndex: false,
		},
	})
	if err != nil {
		t.Fatalf("OpenIndex fullV4Store: %v", err)
	}
	defer func() { _ = fullV4Store.Close() }()
	if _, err := fullV4Store.ReplaceIndex(ctx, snap3, snap3.Index); err != nil {
		t.Fatalf("fullV4Store.ReplaceIndex: %v", err)
	}
	rawFullBytes, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatalf("ReadFile(full): %v", err)
	}
	decFullIdx, decFullSplit, err := dirc.DecodeSplit(rawFullBytes, dirc.DecodeOptions{
		Format: object.SHA1,
		File:   "index",
	})
	if err != nil || decFullSplit != nil || decFullIdx.StoredVersion() != 4 {
		t.Fatalf("expected standalone v4 index, got split=%+v err=%v", decFullSplit, err)
	}
	if gotShared := listSharedIndexNames(t, gitDir); !slices.Equal(gotShared, remainingShared) {
		t.Fatalf("SplitIndex=false modified existing sharedindex files: %v vs %v", gotShared, remainingShared)
	}

	// 6. Sparse `sdir` read expansion without rewriting disk, missing tree propagation, and expanded write (REQ-index-file-sparse-*).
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

	missingObjStore, err := gitdir.OpenIndex(ctx, sparseDir, object.SHA1, gitdir.IndexOptions{
		ObjectReader: newTestObjectStore(object.SHA1),
	})
	if err != nil {
		t.Fatalf("OpenIndex missingObjStore: %v", err)
	}
	defer func() { _ = missingObjStore.Close() }()
	if _, err := missingObjStore.ReadIndex(ctx); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("expected object.ErrNotFound for missing sparse tree, got %v", err)
	}

	sparseStore, err := gitdir.OpenIndex(ctx, sparseDir, object.SHA1, gitdir.IndexOptions{
		ObjectReader: objStore,
	})
	if err != nil {
		t.Fatalf("OpenIndex sparseStore: %v", err)
	}
	defer func() { _ = sparseStore.Close() }()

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
	diskBytesAfterWrite, err := os.ReadFile(sparseIndexPath)
	if err != nil {
		t.Fatalf("ReadFile after sparse write: %v", err)
	}
	decAfterWrite, _, err := dirc.DecodeSplit(diskBytesAfterWrite, dirc.DecodeOptions{
		Format: object.SHA1,
		File:   "index",
	})
	if err != nil {
		t.Fatalf("DecodeSplit after sparse write: %v", err)
	}
	if decAfterWrite.HasSparseDirs() || decAfterWrite.EntryCount() != 3 {
		t.Fatalf("expected on-disk index to be expanded without sdir, got HasSparseDirs=%v count=%d",
			decAfterWrite.HasSparseDirs(), decAfterWrite.EntryCount())
	}

	// 7. Digest-only `link` payload without bitmaps fails with ErrCorrupt carrying File="index".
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
	badBuf = append(badBuf, make([]byte, 20)...)
	if err := os.WriteFile(filepath.Join(corruptDir, "index"), badBuf, 0o644); err != nil {
		t.Fatalf("WriteFile badLink: %v", err)
	}
	corruptStore, err := gitdir.OpenIndex(ctx, corruptDir, object.SHA1, gitdir.DefaultIndexOptions())
	if err != nil {
		t.Fatalf("OpenIndex corruptStore: %v", err)
	}
	defer func() { _ = corruptStore.Close() }()
	_, err = corruptStore.ReadIndex(ctx)
	var ce *index.CorruptError
	if !errors.Is(err, index.ErrCorrupt) || !errors.As(err, &ce) || ce.File != "index" || ce.Offset != 12 {
		t.Fatalf("expected CorruptError{File: \"index\", Offset: 12}, got %+v (%v)", ce, err)
	}

	// 8. Late post-rename durability failure reports ErrOutcomeUnknown with RenameCompleted=true (REQ-index-file-late-failure).
	faultTree := &outcomeUnknownTree{Tree: filetree.NewMem(filetree.MemOptions{})}
	faultStore, err := gitdir.OpenIndexTree(ctx, faultTree, object.SHA1, gitdir.DefaultIndexOptions())
	if err != nil {
		t.Fatalf("OpenIndexTree faultStore: %v", err)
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

func TestGitdirStorePropertyRapid(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustGitdirTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustGitdirTestID(t, object.SHA1, "2222222222222222222222222222222222222222")

	rapid.Check(t, func(t *rapid.T) {
		memTree := filetree.NewMem(filetree.MemOptions{})
		split := rapid.Bool().Draw(t, "split")
		maxPct := rapid.SampledFrom([]int{0, 20, 50, 100}).Draw(t, "maxPct")
		ver := rapid.SampledFrom([]uint32{0, 2, 3, 4}).Draw(t, "ver")
		skipHash := rapid.Bool().Draw(t, "skipHash")

		store, err := gitdir.OpenIndexTree(ctx, memTree, object.SHA1, gitdir.IndexOptions{
			File: idxfile.Options{
				Version:         ver,
				SkipHash:        skipHash,
				SplitIndex:      split,
				MaxSplitPercent: maxPct,
				WriteCacheTree:  true,
			},
		})
		if err != nil {
			t.Fatalf("OpenIndexTree: %v", err)
		}
		defer func() { _ = store.Close() }()

		steps := rapid.IntRange(2, 6).Draw(t, "steps")
		for range steps {
			snap, rErr := store.ReadIndex(ctx)
			if rErr != nil {
				t.Fatalf("ReadIndex: %v", rErr)
			}
			next := snap.Index.Clone()
			path := rapid.SampledFrom([]string{"a.txt", "b/c.txt", "d/e/f.txt", "z.sh"}).Draw(t, "path")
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
			after, wErr := store.ReplaceIndex(ctx, snap, next)
			if wErr != nil {
				t.Fatalf("ReplaceIndex: %v", wErr)
			}
			if !after.Present || !after.Index.EqualValue(next) {
				t.Fatalf("ReplaceIndex snapshot mismatch")
			}
			verifySnap, vErr := store.ReadIndex(ctx)
			if vErr != nil {
				t.Fatalf("ReadIndex verify: %v", vErr)
			}
			if !verifySnap.Present || !verifySnap.Index.EqualValue(next) {
				t.Fatalf("persisted ReadIndex mismatch")
			}
		}
	})
}

type closeRecordingIndexTree struct {
	filetree.Tree
	closes atomic.Int32
}

func (r *closeRecordingIndexTree) Close() error {
	r.closes.Add(1)
	return r.Tree.Close()
}

func TestOpenIndexAndOpenIndexTreeValidationAndCrossModeOwnership(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	id1 := mustGitdirTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustGitdirTestID(t, object.SHA1, "2222222222222222222222222222222222222222")

	// 1. Nil context panics in both OpenIndex and OpenIndexTree.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from OpenIndex(nil, ...)")
			}
		}()
		_, _ = gitdir.OpenIndex(nil, "", object.FormatUnset, gitdir.DefaultIndexOptions()) //nolint:staticcheck // intentional nil-context check
	}()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from OpenIndexTree(nil, ...)")
			}
		}()
		_, _ = gitdir.OpenIndexTree(nil, nil, object.FormatUnset, gitdir.DefaultIndexOptions()) //nolint:staticcheck // intentional nil-context check
	}()

	// 2. Cancelled context precedes Format, GitDir/Tree, and Options validation.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := gitdir.OpenIndex(cancelledCtx, "", object.FormatUnset, gitdir.IndexOptions{File: idxfile.Options{Version: 99}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenIndex(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := gitdir.OpenIndexTree(cancelledCtx, nil, object.FormatUnset, gitdir.IndexOptions{File: idxfile.Options{Version: 99}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenIndexTree(cancelled) = %v, want context.Canceled", err)
	}

	// 3. Invalid Format, empty GitDir, nil Tree, and shared-field rejection.
	assertInvalidField := func(name string, err error, wantField string) {
		t.Helper()
		var invErr *index.InvalidOptionError
		if !errors.Is(err, index.ErrInvalidOption) || !errors.As(err, &invErr) || invErr.Field != wantField {
			t.Fatalf("%s: err = %v (%+v), want InvalidOptionError{Field: %q}", name, err, invErr, wantField)
		}
	}
	assertInvalidField("OpenIndex FormatUnset", func() error {
		_, err := gitdir.OpenIndex(ctx, t.TempDir(), object.FormatUnset, gitdir.DefaultIndexOptions())
		return err
	}(), "Format")
	assertInvalidField("OpenIndex empty GitDir", func() error {
		_, err := gitdir.OpenIndex(ctx, "", object.SHA1, gitdir.DefaultIndexOptions())
		return err
	}(), "GitDir")
	assertInvalidField("OpenIndexTree nil tree", func() error {
		_, err := gitdir.OpenIndexTree(ctx, nil, object.SHA1, gitdir.DefaultIndexOptions())
		return err
	}(), "Tree")

	// 4. Zero-value & nil *gitdir.IndexStore safety.
	var nilStore *gitdir.IndexStore
	zeroStore := &gitdir.IndexStore{}
	for _, zs := range []*gitdir.IndexStore{nilStore, zeroStore} {
		if zs.Format() != object.FormatUnset {
			t.Fatalf("Format() = %v, want FormatUnset", zs.Format())
		}
		if zs.IndexPath() != "index" {
			t.Fatalf("IndexPath() = %q, want index", zs.IndexPath())
		}
		if zs.WaitBound() != 0 {
			t.Fatalf("WaitBound() = %v, want 0", zs.WaitBound())
		}
		if zs.Validator() != nil || zs.UnwrapIndexStore() != nil {
			t.Fatalf("expected nil Validator and UnwrapIndexStore on uninitialized store")
		}
		if _, err := zs.ReadIndex(ctx); !errors.Is(err, index.ErrStorageFailure) {
			t.Fatalf("ReadIndex(uninitialized) = %v, want ErrStorageFailure", err)
		}
		if _, err := zs.LockIndex(ctx, 0); !errors.Is(err, index.ErrStorageFailure) {
			t.Fatalf("LockIndex(uninitialized) = %v, want ErrStorageFailure", err)
		}
		if _, err := zs.PruneSharedIndexes(ctx, time.Now()); !errors.Is(err, index.ErrStorageFailure) {
			t.Fatalf("PruneSharedIndexes(uninitialized) = %v, want ErrStorageFailure", err)
		}
		if err := zs.Close(); err != nil {
			t.Fatalf("Close(uninitialized) = %v, want nil", err)
		}
	}

	// 5. Cross-mode A: OpenIndex(gitDir) + IndexTree(memIdxRec) -> local split index in memIdxRec,
	// sharedindex.<hex> in OS gitDir, and Close() does NOT close borrowed memIdxRec.
	gitDirA := t.TempDir()
	memIdxRec := &closeRecordingIndexTree{Tree: filetree.NewMem(filetree.MemOptions{})}
	crossA, err := gitdir.OpenIndex(ctx, gitDirA, object.SHA1, gitdir.IndexOptions{
		IndexTree: memIdxRec,
		File: idxfile.Options{
			FileName:        "mem.index",
			SplitIndex:      true,
			MaxSplitPercent: 20,
		},
	})
	if err != nil {
		t.Fatalf("OpenIndex crossA: %v", err)
	}
	snapA0, err := crossA.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("crossA.ReadIndex(0): %v", err)
	}
	seedIdx := index.New(object.SHA1)
	for _, p := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"} {
		_ = seedIdx.Set(index.Entry{Path: p, Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	}
	snapA1, err := crossA.ReplaceIndex(ctx, snapA0, seedIdx)
	if err != nil {
		t.Fatalf("crossA.ReplaceIndex(seedIdx): %v", err)
	}
	nextIdx := snapA1.Index.Clone()
	_ = nextIdx.Set(index.Entry{Path: "c.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	if _, err := crossA.ReplaceIndex(ctx, snapA1, nextIdx); err != nil {
		t.Fatalf("crossA.ReplaceIndex(nextIdx): %v", err)
	}
	if sharedA := listSharedIndexNames(t, gitDirA); len(sharedA) != 1 {
		t.Fatalf("expected 1 sharedindex in OS gitDirA, got %v", sharedA)
	}
	if _, statErr := os.Stat(filepath.Join(gitDirA, "mem.index")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("mem.index must live in IndexTree, not OS gitDirA: %v", statErr)
	}
	if _, readErr := memIdxRec.ReadFile(ctx, "mem.index"); readErr != nil {
		t.Fatalf("expected mem.index in IndexTree: %v", readErr)
	}
	verifyA, err := crossA.ReadIndex(ctx)
	if err != nil || !verifyA.Index.EqualValue(nextIdx) {
		t.Fatalf("crossA.ReadIndex verify mismatch: err=%v", err)
	}
	if err := crossA.Close(); err != nil {
		t.Fatalf("crossA.Close: %v", err)
	}
	if got := memIdxRec.closes.Load(); got != 0 {
		t.Fatalf("crossA.Close closed borrowed IndexTree %d times, want 0", got)
	}

	// 6. Cross-mode B: OpenIndexTree(memSharedRec) + IndexDir(extOSDir) -> local split index on OS extOSDir,
	// sharedindex.<hex> in memSharedRec, and Close() does NOT close borrowed memSharedRec.
	extOSDir := t.TempDir()
	memSharedRec := &closeRecordingIndexTree{Tree: filetree.NewMem(filetree.MemOptions{})}
	crossB, err := gitdir.OpenIndexTree(ctx, memSharedRec, object.SHA1, gitdir.IndexOptions{
		IndexDir: extOSDir,
		File: idxfile.Options{
			FileName:        "ext.index",
			SplitIndex:      true,
			MaxSplitPercent: 20,
		},
	})
	if err != nil {
		t.Fatalf("OpenIndexTree crossB: %v", err)
	}
	snapB0, err := crossB.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("crossB.ReadIndex(0): %v", err)
	}
	snapB1, err := crossB.ReplaceIndex(ctx, snapB0, seedIdx)
	if err != nil {
		t.Fatalf("crossB.ReplaceIndex(seedIdx): %v", err)
	}
	if _, err := crossB.ReplaceIndex(ctx, snapB1, nextIdx); err != nil {
		t.Fatalf("crossB.ReplaceIndex(nextIdx): %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(extOSDir, "ext.index")); statErr != nil {
		t.Fatalf("expected ext.index in OS extOSDir: %v", statErr)
	}
	if sharedInExt := listSharedIndexNames(t, extOSDir); len(sharedInExt) != 0 {
		t.Fatalf("sharedindex must live in memSharedRec, not OS extOSDir: %v", sharedInExt)
	}
	memSharedEntries, err := memSharedRec.ReadDir(ctx, "")
	if err != nil {
		t.Fatalf("memSharedRec.ReadDir: %v", err)
	}
	sharedCount := 0
	for _, entry := range memSharedEntries {
		if len(entry.Name) > len("sharedindex.") && entry.Name[:len("sharedindex.")] == "sharedindex." {
			sharedCount++
		}
	}
	if sharedCount != 1 {
		t.Fatalf("expected 1 sharedindex in memSharedRec, got %d (%+v)", sharedCount, memSharedEntries)
	}
	verifyB, err := crossB.ReadIndex(ctx)
	if err != nil || !verifyB.Index.EqualValue(nextIdx) {
		t.Fatalf("crossB.ReadIndex verify mismatch: err=%v", err)
	}
	if err := crossB.Close(); err != nil {
		t.Fatalf("crossB.Close: %v", err)
	}
	if _, err := crossB.ReadIndex(ctx); !errors.Is(err, index.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed IndexStore.ReadIndex = %v, want ErrStorageFailure + fs.ErrClosed", err)
	}
	if _, err := crossB.LockIndex(ctx, 0); !errors.Is(err, index.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed IndexStore.LockIndex = %v, want ErrStorageFailure + fs.ErrClosed", err)
	}
	if got := memSharedRec.closes.Load(); got != 0 {
		t.Fatalf("crossB.Close closed borrowed shared tree %d times, want 0", got)
	}
}
