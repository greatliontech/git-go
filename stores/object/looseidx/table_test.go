package objlooseidx

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/translate"
	"pgregory.net/rapid"
)

func mustID(t testing.TB, format object.Format, b byte) object.ID {
	t.Helper()
	id, err := object.IDFromRawBytes(format, bytes.Repeat([]byte{b}, format.RawSize()))
	if err != nil {
		t.Fatalf("IDFromRawBytes: %v", err)
	}
	return id
}

func TestLooseObjectIdxTableBrick(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objectsDir := filepath.Join(t.TempDir(), "objects")
	if err := os.MkdirAll(objectsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	tbl, err := Open(ctx, objectsDir, object.SHA1, object.SHA256, DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	p1 := translate.Pair{StorageID: mustID(t, object.SHA1, 0x11), CompatID: mustID(t, object.SHA256, 0xa1)}
	p2 := translate.Pair{StorageID: mustID(t, object.SHA1, 0x22), CompatID: mustID(t, object.SHA256, 0xa2)}

	if err := tbl.PutPairs(ctx, p2, p1); err != nil {
		t.Fatalf("PutPairs: %v", err)
	}

	diskPairs, err := Read(objectsDir, object.SHA1, object.SHA256)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !slices.Equal(diskPairs, []translate.Pair{p1, p2}) {
		t.Fatalf("Read = %v, want [%v, %v]", diskPairs, p1, p2)
	}

	var scanned []translate.Pair
	if err := tbl.EachPair(ctx, func(p translate.Pair) error {
		scanned = append(scanned, p)
		return nil
	}); err != nil || !slices.Equal(scanned, []translate.Pair{p1, p2}) {
		t.Fatalf("EachPair = (%v, %v), want [%v, %v]", scanned, err, p1, p2)
	}

	if err := tbl.ReplaceAll(ctx, p1); err != nil {
		t.Fatalf("ReplaceAll: %v", err)
	}
	diskPairs, err = Read(objectsDir, object.SHA1, object.SHA256)
	if err != nil || !slices.Equal(diskPairs, []translate.Pair{p1}) {
		t.Fatalf("Read after ReplaceAll = (%v, %v), want [%v]", diskPairs, err, p1)
	}

	// Lock contention preserves external lock file and returns LockHeldError (without leaking lockfile.ErrLockHeld).
	lockPath := LockPath(objectsDir)
	if err := os.WriteFile(lockPath, []byte("held"), 0o600); err != nil {
		t.Fatalf("WriteFile lock: %v", err)
	}
	err = tbl.PutPairsWithWait(ctx, 15*time.Millisecond, p2)
	var lhe *object.LockHeldError
	if !errors.Is(err, object.ErrLockHeld) || !errors.As(err, &lhe) || lhe.Lock != lockPath {
		t.Fatalf("expected LockHeldError at %s, got %v", lockPath, err)
	}
	if errors.Is(err, lockfile.ErrLockHeld) {
		t.Fatalf("LockHeldError leaked lockfile.ErrLockHeld: %v", err)
	}
	gotLockContent, statErr := os.ReadFile(lockPath)
	if statErr != nil || string(gotLockContent) != "held" {
		t.Fatalf("external lock file was altered or deleted: (%q, %v)", string(gotLockContent), statErr)
	}
	_ = os.Remove(lockPath)
}

func TestLooseObjectIdxTableFaultsAndFence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objectsDir := filepath.Join(t.TempDir(), "objects")
	if err := os.MkdirAll(objectsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	tbl, err := Open(ctx, objectsDir, object.SHA1, object.SHA256, DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	idxPath := Path(objectsDir)
	lockPath := LockPath(objectsDir)
	p1 := translate.Pair{StorageID: mustID(t, object.SHA1, 0x12), CompatID: mustID(t, object.SHA256, 0x34)}

	// 1. Out-of-band lock replacement triggers broken-fence StorageFailureError on Commit without touching intruder.
	err = tbl.UpdateLocked(ctx, time.Second, func(_ context.Context, _ []translate.Pair) ([]translate.Pair, error) {
		if rmErr := os.Remove(lockPath); rmErr != nil {
			return nil, rmErr
		}
		if wrErr := os.WriteFile(lockPath, []byte("intruder"), 0o600); wrErr != nil {
			return nil, wrErr
		}
		return []translate.Pair{p1}, nil
	})
	var sfErr *object.StorageFailureError
	if !errors.Is(err, object.ErrStorageFailure) || !errors.As(err, &sfErr) || sfErr.Location != lockPath {
		t.Fatalf("broken-fence Commit err = %#v (%v), want StorageFailureError at %s", sfErr, err, lockPath)
	}
	if errors.Is(err, lockfile.ErrBrokenFence) || errors.Is(err, lockfile.ErrStorageFailure) {
		t.Fatalf("broken-fence error leaked lockfile sentinels: %v", err)
	}
	intruder, rdErr := os.ReadFile(lockPath)
	if rdErr != nil || string(intruder) != "intruder" {
		t.Fatalf("intruder lock file altered: %q (%v)", intruder, rdErr)
	}
	_ = os.Remove(lockPath)

	// 2. Pre-commit callback failure when directory is non-writable (non-root) reports lockPath, Cause, and PriorCause.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		priorBoom := errors.New("callback failure")
		err = tbl.UpdateLocked(ctx, time.Second, func(context.Context, []translate.Pair) ([]translate.Pair, error) {
			if chErr := os.Chmod(objectsDir, 0o555); chErr != nil {
				return nil, chErr
			}
			return nil, priorBoom
		})
		_ = os.Chmod(objectsDir, 0o755)
		if !errors.As(err, &sfErr) || sfErr.Location != lockPath || !errors.Is(err, os.ErrPermission) || !errors.Is(err, priorBoom) || !errors.Is(sfErr.Cause, os.ErrPermission) || !errors.Is(sfErr.PriorCause, priorBoom) {
			t.Fatalf("cleanup failure err = %#v (%v), want Location=%s, Cause=ErrPermission, PriorCause=priorBoom unwrapped", sfErr, err, lockPath)
		}
		_ = os.Remove(lockPath)
	}

	// 3. Real rename failure (directory obstructing idxPath) cleans up lock file, leaves memory table unchanged, and reports StorageFailureError at idxPath.
	err = tbl.UpdateLocked(ctx, time.Second, func(_ context.Context, _ []translate.Pair) ([]translate.Pair, error) {
		if mkErr := os.Mkdir(idxPath, 0o755); mkErr != nil {
			return nil, mkErr
		}
		return []translate.Pair{p1}, nil
	})
	_ = os.Remove(idxPath)
	if !errors.As(err, &sfErr) || sfErr.Location != idxPath {
		t.Fatalf("rename failure err = %#v (%v), want Location=%s", sfErr, err, idxPath)
	}
	if _, statErr := os.Stat(lockPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected lock file to be cleaned up after rename failure, got %v", statErr)
	}
	if memPairs, pErr := tbl.Pairs(ctx); pErr != nil || len(memPairs) != 0 {
		t.Fatalf("expected empty memory table after rename failure, got (%v, %v)", memPairs, pErr)
	}

	// 4. Post-rename directory sync failure reports OutcomeUnknownError naming idxPath.
	syncBoom := errors.New("fsync dir io error")
	tbl.syncDirFn = func(string) error { return syncBoom }
	err = tbl.Union(ctx, []translate.Pair{p1}, time.Second)
	var ouErr *object.OutcomeUnknownError
	if !errors.Is(err, object.ErrOutcomeUnknown) || !errors.As(err, &ouErr) || ouErr.Subject != idxPath || !ouErr.RenameCompleted {
		t.Fatalf("post-rename syncDir failure err = %#v (%v), want OutcomeUnknownError naming %s with RenameCompleted=true", ouErr, err, idxPath)
	}
}

func TestLooseObjectIdxTableRapidStateMachine(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objectsDir := filepath.Join(t.TempDir(), "objects")
		if err := os.MkdirAll(objectsDir, 0o755); err != nil {
			rt.Fatalf("MkdirAll: %v", err)
		}
		tbl, err := Open(ctx, objectsDir, object.SHA1, object.SHA256, DefaultOptions())
		if err != nil {
			rt.Fatalf("Open: %v", err)
		}
		model := make(map[object.ID]object.ID)
		steps := rapid.IntRange(1, 10).Draw(rt, "steps")
		for range steps {
			seed := rapid.ByteRange(1, 32).Draw(rt, "seed")
			sID := mustID(t, object.SHA1, seed)
			cID := mustID(t, object.SHA256, seed)
			if err := tbl.PutPairs(ctx, translate.Pair{StorageID: sID, CompatID: cID}); err != nil {
				rt.Fatalf("PutPairs: %v", err)
			}
			model[sID] = cID
			gotC, err := tbl.LookupStorage(ctx, sID)
			if err != nil || gotC != cID {
				rt.Fatalf("LookupStorage(%s) = (%s, %v), want %s", sID, gotC, err, cID)
			}
		}
		diskPairs, err := Read(objectsDir, object.SHA1, object.SHA256)
		if err != nil || len(diskPairs) != len(model) {
			rt.Fatalf("Read = (%v, %v), want %d pairs", diskPairs, err, len(model))
		}
	})
}

func TestLooseObjectIdxCompanionPID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	objectsDir := filepath.Join(t.TempDir(), "objects")
	if err := os.MkdirAll(objectsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	tbl, err := Open(ctx, objectsDir, object.SHA1, object.SHA256, Options{
		CompanionPID: 9191,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	pidPath, _ := lockfile.CompanionLockPath(LockPath(objectsDir))
	p1 := translate.Pair{
		StorageID: mustID(t, object.SHA1, 0x0a),
		CompatID:  mustID(t, object.SHA256, 0x0b),
	}

	// 1. Commit accompanies loose-object-idx.lock with loose-object-idx~pid.lock while held.
	var sawCommitPID string
	err = tbl.applyDiskLocked(ctx, time.Second, false, func(_ context.Context, _ []translate.Pair) ([]translate.Pair, error) {
		raw, rErr := os.ReadFile(pidPath)
		if rErr == nil {
			sawCommitPID = string(raw)
		}
		return []translate.Pair{p1}, nil
	})
	if err != nil {
		t.Fatalf("applyDiskLocked commit: %v", err)
	}
	if sawCommitPID != "pid 9191\n" {
		t.Fatalf("loose-object-idx~pid.lock while held = %q, want %q", sawCommitPID, "pid 9191\n")
	}
	if _, stErr := os.Lstat(pidPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("loose-object-idx~pid.lock survived commit: %v", stErr)
	}

	// 2. Rollback removes loose-object-idx~pid.lock when callback fails.
	abortErr := errors.New("abort update")
	var sawRollbackPID string
	err = tbl.applyDiskLocked(ctx, time.Second, false, func(_ context.Context, _ []translate.Pair) ([]translate.Pair, error) {
		raw, rErr := os.ReadFile(pidPath)
		if rErr == nil {
			sawRollbackPID = string(raw)
		}
		return nil, abortErr
	})
	if !errors.Is(err, abortErr) {
		t.Fatalf("applyDiskLocked abort = %v, want abortErr", err)
	}
	if sawRollbackPID != "pid 9191\n" {
		t.Fatalf("loose-object-idx~pid.lock before rollback = %q, want %q", sawRollbackPID, "pid 9191\n")
	}
	if _, stErr := os.Lstat(pidPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("loose-object-idx~pid.lock survived rollback: %v", stErr)
	}
}

func TestOpenFileAndReadFileCustomPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	customPath := filepath.Join(t.TempDir(), "custom-mappings.idx")

	if _, err := OpenFile(ctx, "", object.SHA1, object.SHA256, Options{}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("OpenFile(empty) = %v, want ErrStorageFailure", err)
	}
	if _, err := OpenFile(ctx, customPath, object.SHA1, object.SHA1, Options{}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("OpenFile(same format) = %v, want ErrFormatMismatch", err)
	}
	if pairs, err := ReadFile(customPath, object.SHA1, object.SHA256); err != nil || pairs != nil {
		t.Fatalf("ReadFile(absent) = (%v, %v), want (nil, nil)", pairs, err)
	}

	tbl, err := OpenFile(ctx, customPath, object.SHA1, object.SHA256, Options{})
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	p1 := translate.Pair{StorageID: mustID(t, object.SHA1, 0x41), CompatID: mustID(t, object.SHA256, 0x42)}
	p2 := translate.Pair{StorageID: mustID(t, object.SHA1, 0x51), CompatID: mustID(t, object.SHA256, 0x52)}
	if err := tbl.PutPairs(ctx, p1); err != nil {
		t.Fatalf("PutPairs(p1): %v", err)
	}

	// Reopening via OpenFile loads persisted pairs from customPath and merges subsequent writes cleanly.
	tbl2, err := OpenFile(ctx, customPath, object.SHA1, object.SHA256, Options{})
	if err != nil {
		t.Fatalf("reopen OpenFile: %v", err)
	}
	gotCompat, err := tbl2.LookupStorage(ctx, p1.StorageID)
	if err != nil || gotCompat != p1.CompatID {
		t.Fatalf("reopened LookupStorage(p1) = (%s, %v), want %s", gotCompat, err, p1.CompatID)
	}
	if err := tbl2.PutPairs(ctx, p2); err != nil {
		t.Fatalf("PutPairs(p2): %v", err)
	}
	diskPairs, err := ReadFile(customPath, object.SHA1, object.SHA256)
	if err != nil || !slices.Equal(diskPairs, []translate.Pair{p1, p2}) {
		t.Fatalf("ReadFile(customPath) = (%v, %v), want [%v, %v]", diskPairs, err, p1, p2)
	}

	// Zero LockTimeout performs an immediate non-waiting lock attempt (never waiting 10s).
	lockPath := customPath + ".lock"
	if err := os.WriteFile(lockPath, []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	err = tbl2.PutPairs(ctx, p1)
	elapsed := time.Since(t0)
	if !errors.Is(err, object.ErrLockHeld) || elapsed > time.Second {
		t.Fatalf("zero LockTimeout PutPairs = %v in %s, want immediate ErrLockHeld", err, elapsed)
	}
	_ = os.Remove(lockPath)
}

func TestOpenTreeAndReadTreeFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	memTree := filetree.NewMem(filetree.MemOptions{})
	osTree, err := filetree.OpenOS(t.TempDir(), filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer osTree.Close()

	for _, tr := range []filetree.Tree{memTree, osTree} {
		tbl, err := OpenTree(ctx, tr, object.SHA1, object.SHA256, Options{})
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		p1 := translate.Pair{StorageID: mustID(t, object.SHA1, 0x61), CompatID: mustID(t, object.SHA256, 0x62)}
		p2 := translate.Pair{StorageID: mustID(t, object.SHA1, 0x71), CompatID: mustID(t, object.SHA256, 0x72)}
		if err := tbl.PutPairs(ctx, p2, p1); err != nil {
			t.Fatalf("PutPairs(OpenTree): %v", err)
		}
		got, err := ReadTreeFile(ctx, tr, "loose-object-idx", object.SHA1, object.SHA256)
		if err != nil || !slices.Equal(got, []translate.Pair{p1, p2}) {
			t.Fatalf("ReadTreeFile = (%v, %v), want [%v, %v]", got, err, p1, p2)
		}
		held, err := tr.LockFile(ctx, "loose-object-idx", filetree.LockOptions{})
		if err != nil {
			t.Fatal(err)
		}
		lockErr := tbl.ReplaceAll(ctx, p1)
		if !errors.Is(lockErr, object.ErrLockHeld) || errors.Is(lockErr, filetree.ErrLockHeld) {
			t.Fatalf("ReplaceAll under held lock = %v, want ErrLockHeld without filetree.ErrLockHeld", lockErr)
		}
		_ = held.Rollback()
		if err := tbl.ReplaceAll(ctx, p1); err != nil {
			t.Fatalf("ReplaceAll(OpenTree): %v", err)
		}
	}
}

func TestOpenInitialLoadSkipInitialLoadAndNilContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objectsDir := filepath.Join(t.TempDir(), "objects")
	if err := os.MkdirAll(objectsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p1 := translate.Pair{StorageID: mustID(t, object.SHA1, 0x81), CompatID: mustID(t, object.SHA256, 0x82)}

	// Seed <objectsDir>/loose-object-idx with p1.
	seedTbl, err := Open(ctx, objectsDir, object.SHA1, object.SHA256, DefaultOptions())
	if err != nil {
		t.Fatalf("Open(seed): %v", err)
	}
	if err := seedTbl.PutPairs(ctx, p1); err != nil {
		t.Fatalf("PutPairs(seed): %v", err)
	}

	// Default Open loads existing on-disk pairs when verifiedInitialPairs is empty.
	reopened, err := Open(ctx, objectsDir, object.SHA1, object.SHA256, DefaultOptions())
	if err != nil {
		t.Fatalf("Open(reopen): %v", err)
	}
	if got, err := reopened.LookupStorage(ctx, p1.StorageID); err != nil || got != p1.CompatID {
		t.Fatalf("reopened.LookupStorage(p1) = (%s, %v), want %s", got, err, p1.CompatID)
	}

	// SkipInitialLoad: true starts empty without trusting unverified on-disk pairs.
	deferredOpts := DefaultOptions()
	deferredOpts.SkipInitialLoad = true
	deferred, err := Open(ctx, objectsDir, object.SHA1, object.SHA256, deferredOpts)
	if err != nil {
		t.Fatalf("Open(SkipInitialLoad): %v", err)
	}
	if _, err := deferred.LookupStorage(ctx, p1.StorageID); !errors.Is(err, translate.ErrUnmappedID) {
		t.Fatalf("deferred.LookupStorage(p1) = %v, want ErrUnmappedID", err)
	}

	// Same behavior on OpenTree over MemTree.
	memTree := filetree.NewMem(filetree.MemOptions{})
	seedTreeTbl, err := OpenTree(ctx, memTree, object.SHA1, object.SHA256, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := seedTreeTbl.PutPairs(ctx, p1); err != nil {
		t.Fatal(err)
	}
	reopenedTree, err := OpenTree(ctx, memTree, object.SHA1, object.SHA256, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reopenedTree.LookupStorage(ctx, p1.StorageID); err != nil || got != p1.CompatID {
		t.Fatalf("reopenedTree.LookupStorage(p1) = (%s, %v), want %s", got, err, p1.CompatID)
	}
	deferredTree, err := OpenTree(ctx, memTree, object.SHA1, object.SHA256, deferredOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deferredTree.LookupStorage(ctx, p1.StorageID); !errors.Is(err, translate.ErrUnmappedID) {
		t.Fatalf("deferredTree.LookupStorage(p1) = %v, want ErrUnmappedID", err)
	}

	// Nil context panics with "objlooseidx: " prefix on Open/OpenFile/OpenTree/OpenTreeFile.
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"Open", func() { _, _ = Open(nil, objectsDir, object.SHA1, object.SHA256, DefaultOptions()) }},
		{"OpenFile", func() { _, _ = OpenFile(nil, Path(objectsDir), object.SHA1, object.SHA256, DefaultOptions()) }},
		{"OpenTree", func() { _, _ = OpenTree(nil, memTree, object.SHA1, object.SHA256, DefaultOptions()) }},
		{"OpenTreeFile", func() {
			_, _ = OpenTreeFile(nil, memTree, "loose-object-idx", object.SHA1, object.SHA256, DefaultOptions())
		}},
	} {
		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("expected %s(nil) to panic", tc.name)
				}
				if msg, ok := r.(string); !ok || len(msg) < 13 || msg[:13] != "objlooseidx: " {
					t.Fatalf("%s(nil) panic = %#v, want objlooseidx: prefix", tc.name, r)
				}
			}()
			tc.fn()
		}()
	}
}

type commitOutcomeUnknownLock struct {
	filetree.FileLock
}

func (l *commitOutcomeUnknownLock) Commit() error {
	if err := l.FileLock.Commit(); err != nil {
		return err
	}
	return &filetree.OutcomeUnknownError{
		Path:            "loose-object-idx",
		RenameCompleted: true,
		Err:             errors.New("injected post-rename dir sync failure"),
	}
}

type commitOutcomeUnknownTree struct {
	filetree.Tree
	cancelAfterCommit func()
}

func (t *commitOutcomeUnknownTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	lk, err := t.Tree.LockFile(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	if t.cancelAfterCommit != nil {
		return &cancelOnCommitLock{FileLock: lk, onCommit: t.cancelAfterCommit}, nil
	}
	return &commitOutcomeUnknownLock{FileLock: lk}, nil
}

type cancelOnCommitLock struct {
	filetree.FileLock
	onCommit func()
}

func (l *cancelOnCommitLock) Commit() error {
	err := l.FileLock.Commit()
	if l.onCommit != nil {
		l.onCommit()
	}
	return err
}

func TestPostCommitCancelAndOutcomeUnknownKeepMemorySynchronized(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p1 := translate.Pair{StorageID: mustID(t, object.SHA1, 0x91), CompatID: mustID(t, object.SHA256, 0x92)}
	p2 := translate.Pair{StorageID: mustID(t, object.SHA1, 0xa1), CompatID: mustID(t, object.SHA256, 0xa2)}

	// 1. Canceling ctx immediately after treeLock.Commit() still updates in-memory MemoryTable.
	cCtx, cancel := context.WithCancel(ctx)
	mem1 := filetree.NewMem(filetree.MemOptions{})
	tr1 := &commitOutcomeUnknownTree{Tree: mem1, cancelAfterCommit: cancel}
	tbl1, err := OpenTree(ctx, tr1, object.SHA1, object.SHA256, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl1.PutPairs(cCtx, p1); err != nil {
		t.Fatalf("PutPairs with post-commit cancel: %v", err)
	}
	if got, err := tbl1.LookupStorage(ctx, p1.StorageID); err != nil || got != p1.CompatID {
		t.Fatalf("in-memory LookupStorage after post-commit cancel = (%s, %v), want %s", got, err, p1.CompatID)
	}

	// 2. OutcomeUnknownError{RenameCompleted: true} from treeLock.Commit() updates MemoryTable while returning ErrOutcomeUnknown.
	mem2 := filetree.NewMem(filetree.MemOptions{})
	tr2 := &commitOutcomeUnknownTree{Tree: mem2}
	tbl2, err := OpenTree(ctx, tr2, object.SHA1, object.SHA256, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	err = tbl2.PutPairs(ctx, p2)
	var oue *object.OutcomeUnknownError
	if !errors.As(err, &oue) || oue == nil || !oue.RenameCompleted {
		t.Fatalf("PutPairs with post-rename OutcomeUnknown = %v, want OutcomeUnknownError{RenameCompleted: true}", err)
	}
	if got, lErr := tbl2.LookupStorage(ctx, p2.StorageID); lErr != nil || got != p2.CompatID {
		t.Fatalf("in-memory LookupStorage after RenameCompleted OutcomeUnknown = (%s, %v), want %s", got, lErr, p2.CompatID)
	}
}

type cancelLooseIdxTree struct {
	filetree.Tree
	cancel func()
}

func (t *cancelLooseIdxTree) ReadFile(ctx context.Context, rel string) ([]byte, error) {
	if t.cancel != nil {
		t.cancel()
	}
	return t.Tree.ReadFile(ctx, rel)
}

func TestLooseIdxTreeMidFlightCancelWithoutStorageFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mem := filetree.NewMem(filetree.MemOptions{})
	s1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c1, _ := object.ParseID(object.SHA256, "1111111111111111111111111111111111111111111111111111111111111111")
	p1 := translate.Pair{StorageID: s1, CompatID: c1}

	seedTbl, err := OpenTree(ctx, mem, object.SHA1, object.SHA256, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := seedTbl.PutPairs(ctx, p1); err != nil {
		t.Fatal(err)
	}

	cctx, cancel := context.WithCancel(ctx)
	ct := &cancelLooseIdxTree{Tree: mem, cancel: cancel}
	_, err = OpenTree(cctx, ct, object.SHA1, object.SHA256, DefaultOptions())
	if !errors.Is(err, context.Canceled) || errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("OpenTree mid-flight cancel = %v, want context.Canceled without ErrStorageFailure", err)
	}

	tbl, err := OpenTree(ctx, ct, object.SHA1, object.SHA256, Options{SkipInitialLoad: true})
	if err != nil {
		t.Fatal(err)
	}
	cctx2, cancel2 := context.WithCancel(ctx)
	ct.cancel = cancel2
	err = tbl.ReplaceAll(cctx2, p1)
	if !errors.Is(err, context.Canceled) || errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("ReplaceAll mid-flight cancel = %v, want context.Canceled without ErrStorageFailure", err)
	}
}
